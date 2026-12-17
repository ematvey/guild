package threads

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/s3"
)

const (
	// MaxAttachmentBytes is the maximum size for a Thread attachment or staged hosted file (64 MiB).
	MaxAttachmentBytes = 64 * 1024 * 1024
	// HostedFilesPath is the internal Actor-authenticated files API base path.
	HostedFilesPath = "/api/v1/internal/hosted-files"
	// PreviewLinkTTLSeconds is the lifetime of a signed preview URL.
	PreviewLinkTTLSeconds = 600
	// PreviewCSP is the sandboxing CSP applied to signed inline previews.
	PreviewCSP = "sandbox allow-scripts allow-forms allow-popups allow-modals; default-src * data: blob: 'unsafe-inline' 'unsafe-eval'; frame-ancestors 'self'"
)

// HostedFileHeaders is the non-secret header hint replaced by Substrate with the Actor JWT.
var HostedFileHeaders = map[string]string{"Authorization": "actor"}

var reMIME = regexp.MustCompile(`^[a-zA-Z0-9!#$&^_.+-]+/[a-zA-Z0-9!#$&^_.+-]+$`)

// SafeFilename sanitizes a filename for object keys while preserving Unicode letters/digits.
func SafeFilename(name string) (string, bool) {
	var b strings.Builder
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	cleaned := b.String()
	if cleaned == "" || len(cleaned) > 128 || strings.HasPrefix(cleaned, ".") {
		return "", false
	}
	return cleaned, true
}

// SafeContentType validates a MIME type token pair without parameters.
func SafeContentType(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "application/octet-stream", nil
	}
	if idx := strings.IndexByte(v, ';'); idx >= 0 {
		v = strings.TrimSpace(v[:idx])
	}
	if len(v) > 128 || !reMIME.MatchString(v) {
		return "", ErrBadRequest("bad content type")
	}
	return strings.ToLower(v), nil
}

// ModalityOf classifies a MIME type into image, audio, video, or document.
func ModalityOf(contentType string) string {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	switch {
	case strings.HasPrefix(ct, "image/"):
		return "image"
	case strings.HasPrefix(ct, "audio/"):
		return "audio"
	case strings.HasPrefix(ct, "video/"):
		return "video"
	default:
		return "document"
	}
}

// IsTextual reports whether contentType (or filename extension) holds UTF-8 text.
func IsTextual(contentType, filename string) bool {
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if strings.HasPrefix(ct, "text/") || strings.HasSuffix(ct, "+json") || strings.HasSuffix(ct, "+xml") {
		return true
	}
	switch ct {
	case "application/json", "application/xml", "application/yaml", "application/x-yaml",
		"application/javascript", "application/toml", "application/sql", "application/x-sh",
		"application/x-ndjson", "application/xhtml+xml", "application/csv":
		return true
	}
	if filename != "" {
		if dot := strings.LastIndexByte(filename, '.'); dot >= 0 {
			switch strings.ToLower(filename[dot+1:]) {
			case "md", "txt", "json", "go", "rs", "py", "js", "ts", "tsx", "jsx", "toml",
				"yaml", "yml", "csv", "tsv", "log", "sh", "sql", "html", "css", "xml",
				"ini", "conf", "c", "h", "cpp", "java", "rb", "proto", "patch", "diff":
				return true
			}
		}
	}
	return false
}

// ContentDisposition builds an RFC 5987 Content-Disposition header value.
func ContentDisposition(filename, mode string) string {
	if mode != "inline" {
		mode = "attachment"
	}
	var ascii strings.Builder
	for _, r := range filename {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' {
			ascii.WriteRune(r)
		} else {
			ascii.WriteByte('_')
		}
	}
	return fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, mode, ascii.String(), url.PathEscape(filename))
}

// AttachmentObjectKey returns the canonical S3 key for a Thread attachment.
func AttachmentObjectKey(orgID, id, filename string) string {
	return fmt.Sprintf("attachments/%s/%s/%s", orgID, id, filename)
}

// ToolArtifactObjectKey returns the canonical S3 key for a tool artifact.
func ToolArtifactObjectKey(orgID, id, filename string) string {
	return fmt.Sprintf("tool_artifacts/%s/%s/%s", orgID, id, filename)
}

// HostedFileURL builds the Actor-reachable hosted-files URL for listing, downloading, or uploading.
func HostedFileURL(origin, id string) string {
	origin = strings.TrimRight(strings.TrimSpace(origin), "/")
	if origin == "" {
		return ""
	}
	if id == "" {
		return origin + HostedFilesPath
	}
	return origin + HostedFilesPath + "/" + url.PathEscape(id)
}

// CreateUserAttachment persists a Member-uploaded attachment row in PostgreSQL.
func (s *Store) CreateUserAttachment(
	ctx context.Context,
	id, orgID, chatID, authorID, filename, contentType string,
	sizeBytes int64,
	objectKey string,
) (*AttachmentRow, error) {
	var row AttachmentRow
	var createdAt time.Time
	err := s.pool.QueryRow(ctx,
		`INSERT INTO attachments
		   (id, org_id, chat_id, filename, content_type, size_bytes, object_key, author_kind, author_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, 'user', $8)
		 RETURNING id::text, org_id::text, chat_id::text, filename, content_type, size_bytes,
		           object_key, author_kind, author_id::text, event_id::text, hosted_command_id::text, created_at`,
		id, orgID, chatID, filename, contentType, sizeBytes, objectKey, authorID,
	).Scan(
		&row.ID, &row.OrgID, &row.ChatID, &row.Filename, &row.ContentType, &row.SizeBytes,
		&row.ObjectKey, &row.AuthorKind, &row.AuthorID, &row.EventID, &row.HostedCommandID, &createdAt,
	)
	if err != nil {
		return nil, err
	}
	row.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	return &row, nil
}

// StageHostedAttachment idempotently uploads and registers an Agent-produced output file
// for an active hosted Turn. Calling it repeatedly with identical (commandID, filename,
// contentType, bytes) returns the existing attachment row without duplicating objects.
func (s *Store) StageHostedAttachment(
	ctx context.Context,
	objects s3.Store,
	scope HostedFileScope,
	rawFilename, rawContentType string,
	data []byte,
) (*AttachmentRow, error) {
	filename, ok := SafeFilename(rawFilename)
	if !ok {
		return nil, ErrBadRequest("bad filename")
	}
	if len(data) > MaxAttachmentBytes {
		return nil, ErrBadRequest("attachment is too large")
	}
	contentType, err := SafeContentType(rawContentType)
	if err != nil {
		return nil, err
	}
	cmdUUID, err := uuid.Parse(scope.CommandID)
	if err != nil {
		return nil, ErrBadRequest("invalid command id")
	}
	digest := crypto.SHA256Hex(data)
	dedupName, _ := json.Marshal([]string{filename, contentType, digest})
	attID := crypto.UUIDv5(cmdUUID, string(dedupName))
	objectKey := AttachmentObjectKey(scope.OrgID, attID, filename)

	var out AttachmentRow
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx,
			`SELECT status FROM turn_commands
			 WHERE id = $1 AND chat_id = $2 AND org_id = $3
			   AND (invocation_id LIKE 'inv_%' OR invocation_id LIKE 'runtime:%' OR invocation_id LIKE 'kagent:%' OR runtime_run_id IS NOT NULL)
			 FOR UPDATE`,
			scope.CommandID, scope.ChatID, scope.OrgID,
		).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound("no active Turn")
		}
		if err != nil {
			return err
		}

		// Idempotent dedup: return existing staged file if already persisted for this command.
		var createdAt time.Time
		err = tx.QueryRow(ctx,
			`SELECT id::text, org_id::text, chat_id::text, filename, content_type, size_bytes,
			        object_key, author_kind, author_id::text, event_id::text, hosted_command_id::text, created_at
			 FROM attachments WHERE id = $1 AND hosted_command_id = $2`,
			attID, scope.CommandID,
		).Scan(
			&out.ID, &out.OrgID, &out.ChatID, &out.Filename, &out.ContentType, &out.SizeBytes,
			&out.ObjectKey, &out.AuthorKind, &out.AuthorID, &out.EventID, &out.HostedCommandID, &createdAt,
		)
		if err == nil {
			out.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		var settled bool
		runtimeResultID := RuntimeEventID("result:" + scope.CommandID)
		legacyResultID := KagentEventID("result:" + scope.CommandID)
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM thread_events WHERE id IN ($1, $2))`, runtimeResultID, legacyResultID).Scan(&settled); err != nil {
			return err
		}
		if status != "running" || settled {
			return ErrConflict("hosted_files_closed", "This Turn has finished accepting files")
		}

		if err := objects.Put(ctx, objectKey, data, contentType); err != nil {
			return ErrInternal("object store write failed: " + err.Error())
		}

		if err := tx.QueryRow(ctx,
			`INSERT INTO attachments
			   (id, org_id, chat_id, filename, content_type, size_bytes, object_key,
			    author_kind, author_id, hosted_command_id)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, 'agent', $8, $9)
			 RETURNING id::text, org_id::text, chat_id::text, filename, content_type, size_bytes,
			           object_key, author_kind, author_id::text, event_id::text, hosted_command_id::text, created_at`,
			attID, scope.OrgID, scope.ChatID, filename, contentType, int64(len(data)),
			objectKey, scope.AuthorID, scope.CommandID,
		).Scan(
			&out.ID, &out.OrgID, &out.ChatID, &out.Filename, &out.ContentType, &out.SizeBytes,
			&out.ObjectKey, &out.AuthorKind, &out.AuthorID, &out.EventID, &out.HostedCommandID, &createdAt,
		); err != nil {
			return err
		}
		out.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// HostedFilesForCommand lists all staged output files uploaded during commandID.
func (s *Store) HostedFilesForCommand(ctx context.Context, chatID, commandID string) ([]AttachmentRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, org_id::text, chat_id::text, filename, content_type, size_bytes,
		        object_key, author_kind, author_id::text, event_id::text, hosted_command_id::text, created_at
		 FROM attachments
		 WHERE chat_id = $1 AND hosted_command_id = $2
		 ORDER BY created_at ASC, id ASC`,
		chatID, commandID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAttachments(rows)
}

// PublishHostedFilesTx binds staged Agent output files to the completing assistant_message event.
func PublishHostedFilesTx(ctx context.Context, tx pgx.Tx, chatID, commandID, eventID string, attachmentIDs []string) error {
	if len(attachmentIDs) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx,
		`UPDATE attachments SET event_id = $3
		 WHERE chat_id = $1 AND hosted_command_id = $2
		   AND id = ANY($4::uuid[]) AND event_id IS NULL`,
		chatID, commandID, eventID, attachmentIDs,
	)
	return err
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func validateThreadAttachments(ctx context.Context, q queryRower, orgID, chatID string, attachmentIDs []string) error {
	if len(attachmentIDs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(attachmentIDs))
	unique := make([]string, 0, len(attachmentIDs))
	for _, raw := range attachmentIDs {
		if !crypto.IsUUID(raw) {
			return ErrBadRequest("invalid attachment_id")
		}
		id := strings.ToLower(raw)
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	var count int
	if err := q.QueryRow(ctx,
		`SELECT COUNT(*) FROM attachments WHERE org_id = $1 AND chat_id = $2 AND id = ANY($3::uuid[])`,
		orgID, chatID, unique,
	).Scan(&count); err != nil {
		return err
	}
	if count != len(unique) {
		return ErrNotFound("no such attachment")
	}
	return nil
}

// ValidateThreadAttachments checks that every requested attachment UUID exists
// on (orgID, chatID). Duplicate IDs are deduplicated before verifying the count.
func (s *Store) ValidateThreadAttachments(ctx context.Context, orgID, chatID string, attachmentIDs []string) error {
	return validateThreadAttachments(ctx, s.pool, orgID, chatID, attachmentIDs)
}

// ListAttachments returns all current and earlier attachments on a Thread.
func (s *Store) ListAttachments(ctx context.Context, orgID, chatID string) ([]AttachmentRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, org_id::text, chat_id::text, filename, content_type, size_bytes,
		        object_key, author_kind, author_id::text, event_id::text, hosted_command_id::text, created_at
		 FROM attachments WHERE org_id = $1 AND chat_id = $2 ORDER BY created_at ASC`,
		orgID, chatID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAttachments(rows)
}

// GetAttachment loads one attachment scoped to orgID.
func (s *Store) GetAttachment(ctx context.Context, orgID, id string) (*AttachmentRow, error) {
	var row AttachmentRow
	var createdAt time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT id::text, org_id::text, chat_id::text, filename, content_type, size_bytes,
		        object_key, author_kind, author_id::text, event_id::text, hosted_command_id::text, created_at
		 FROM attachments WHERE org_id = $1 AND id = $2`,
		orgID, id,
	).Scan(
		&row.ID, &row.OrgID, &row.ChatID, &row.Filename, &row.ContentType, &row.SizeBytes,
		&row.ObjectKey, &row.AuthorKind, &row.AuthorID, &row.EventID, &row.HostedCommandID, &createdAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such attachment")
	}
	if err != nil {
		return nil, err
	}
	row.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	return &row, nil
}

// GetAttachmentByID loads one attachment by ID alone (used only after preview signature verification).
func (s *Store) GetAttachmentByID(ctx context.Context, id string) (*AttachmentRow, error) {
	var row AttachmentRow
	var createdAt time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT id::text, org_id::text, chat_id::text, filename, content_type, size_bytes,
		        object_key, author_kind, author_id::text, event_id::text, hosted_command_id::text, created_at
		 FROM attachments WHERE id = $1`,
		id,
	).Scan(
		&row.ID, &row.OrgID, &row.ChatID, &row.Filename, &row.ContentType, &row.SizeBytes,
		&row.ObjectKey, &row.AuthorKind, &row.AuthorID, &row.EventID, &row.HostedCommandID, &createdAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such attachment")
	}
	if err != nil {
		return nil, err
	}
	row.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	return &row, nil
}

func scanAttachments(rows pgx.Rows) ([]AttachmentRow, error) {
	out := make([]AttachmentRow, 0)
	for rows.Next() {
		var r AttachmentRow
		var createdAt time.Time
		if err := rows.Scan(
			&r.ID, &r.OrgID, &r.ChatID, &r.Filename, &r.ContentType, &r.SizeBytes,
			&r.ObjectKey, &r.AuthorKind, &r.AuthorID, &r.EventID, &r.HostedCommandID, &createdAt,
		); err != nil {
			return nil, err
		}
		r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		out = append(out, r)
	}
	return out, rows.Err()
}

// CreateToolArtifact inserts a tool artifact metadata row in PostgreSQL.
func (s *Store) CreateToolArtifact(
	ctx context.Context,
	id, orgID, chatID, filename, contentType string,
	sizeBytes int64,
	objectKey, toolName, callID string,
) (*ToolArtifactRow, error) {
	var row ToolArtifactRow
	var createdAt time.Time
	err := s.pool.QueryRow(ctx,
		`INSERT INTO tool_artifacts
		   (id, org_id, chat_id, filename, content_type, size_bytes, object_key, tool_name, call_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 RETURNING id::text, org_id::text, chat_id::text, filename, content_type, size_bytes,
		           object_key, tool_name, call_id, created_at`,
		id, orgID, chatID, filename, contentType, sizeBytes, objectKey, toolName, callID,
	).Scan(
		&row.ID, &row.OrgID, &row.ChatID, &row.Filename, &row.ContentType, &row.SizeBytes,
		&row.ObjectKey, &row.ToolName, &row.CallID, &createdAt,
	)
	if err != nil {
		return nil, err
	}
	row.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	return &row, nil
}

// ListToolArtifacts returns all tool artifacts for chatID.
func (s *Store) ListToolArtifacts(ctx context.Context, orgID, chatID string) ([]ToolArtifactRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, org_id::text, chat_id::text, filename, content_type, size_bytes,
		        object_key, tool_name, call_id, created_at
		 FROM tool_artifacts WHERE org_id = $1 AND chat_id = $2 ORDER BY created_at ASC`,
		orgID, chatID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ToolArtifactRow, 0)
	for rows.Next() {
		var r ToolArtifactRow
		var createdAt time.Time
		if err := rows.Scan(
			&r.ID, &r.OrgID, &r.ChatID, &r.Filename, &r.ContentType, &r.SizeBytes,
			&r.ObjectKey, &r.ToolName, &r.CallID, &createdAt,
		); err != nil {
			return nil, err
		}
		r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetToolArtifact loads a tool artifact scoped to orgID.
func (s *Store) GetToolArtifact(ctx context.Context, orgID, id string) (*ToolArtifactRow, error) {
	var row ToolArtifactRow
	var createdAt time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT id::text, org_id::text, chat_id::text, filename, content_type, size_bytes,
		        object_key, tool_name, call_id, created_at
		 FROM tool_artifacts WHERE org_id = $1 AND id = $2`,
		orgID, id,
	).Scan(
		&row.ID, &row.OrgID, &row.ChatID, &row.Filename, &row.ContentType, &row.SizeBytes,
		&row.ObjectKey, &row.ToolName, &row.CallID, &createdAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such tool artifact")
	}
	if err != nil {
		return nil, err
	}
	row.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	return &row, nil
}

// GetToolArtifactByID loads a tool artifact by ID alone (used after preview signature check).
func (s *Store) GetToolArtifactByID(ctx context.Context, id string) (*ToolArtifactRow, error) {
	var row ToolArtifactRow
	var createdAt time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT id::text, org_id::text, chat_id::text, filename, content_type, size_bytes,
		        object_key, tool_name, call_id, created_at
		 FROM tool_artifacts WHERE id = $1`,
		id,
	).Scan(
		&row.ID, &row.OrgID, &row.ChatID, &row.Filename, &row.ContentType, &row.SizeBytes,
		&row.ObjectKey, &row.ToolName, &row.CallID, &createdAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such tool artifact")
	}
	if err != nil {
		return nil, err
	}
	row.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	return &row, nil
}

// PreviewLinkPath mints a signed preview URL path for kind ("attachment" or "artifact").
func PreviewLinkPath(secret, kind, id string, now time.Time) string {
	exp := now.Unix() + PreviewLinkTTLSeconds
	sig := previewSignature(secret, kind, id, exp)
	base := "/api/v1/attachments/" + id
	if kind == "artifact" || kind == "tool_artifact" {
		kind = "artifact"
		base = "/api/v1/tool_artifacts/" + id
		sig = previewSignature(secret, kind, id, exp)
	}
	return fmt.Sprintf("%s?inline=1&preview=%d.%s", base, exp, sig)
}

// VerifyPreviewLink validates a `?preview=exp.sig` parameter against secret and clock.
func VerifyPreviewLink(secret, kind, id, value string, now time.Time) error {
	if kind == "tool_artifact" {
		kind = "artifact"
	}
	parts := strings.SplitN(value, ".", 2)
	if len(parts) != 2 {
		return ErrUnauthorized("bad preview link")
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return ErrUnauthorized("bad preview link")
	}
	if exp < now.Unix() {
		return ErrUnauthorized("preview link expired")
	}
	expected := previewSignature(secret, kind, id, exp)
	if !crypto.ConstantTimeEqual(expected, parts[1]) {
		return ErrUnauthorized("bad preview link")
	}
	return nil
}

func previewSignature(secret, kind, id string, exp int64) string {
	mac := crypto.HMACSHA256([]byte(secret), []byte(fmt.Sprintf("preview:%s:%s:%d", kind, id, exp)))
	return hex.EncodeToString(mac)
}
