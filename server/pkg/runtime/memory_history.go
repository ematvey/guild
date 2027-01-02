package runtime

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
)

// A historical revision is read only by an administrator reviewing this note.
// A cursor addresses older revisions without placing old content on the member socket.
type MemoryRevision struct {
	Revision  int64     `json:"revision"`
	Title     string    `json:"title"`
	Content   string    `json:"content"`
	UpdatedBy string    `json:"updated_by"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (s *Store) PreviousMemoryRevision(ctx context.Context, orgID, profileID, fileID string, before int64) (*MemoryRevision, error) {
	var v MemoryRevision
	err := s.pool.QueryRow(ctx, `SELECT r.revision,r.title,r.content,r.updated_by,r.updated_at
 FROM agent_memory_revisions r JOIN agent_memory_files f ON f.id=r.file_id
 WHERE f.org_id=$1 AND f.profile_id=$2 AND f.id=$3 AND ($4::bigint=0 OR r.revision<$4)
 ORDER BY r.revision DESC LIMIT 1`, orgID, profileID, fileID, before).Scan(&v.Revision, &v.Title, &v.Content, &v.UpdatedBy, &v.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (h *Handler) handlePreviousMemoryRevision(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil || user.Role != "admin" {
		writeErr(w, ErrForbidden("administrator required"))
		return
	}
	profile, file := r.PathValue("id"), r.PathValue("file")
	if !crypto.IsUUID(profile) || !crypto.IsUUID(file) {
		writeErr(w, ErrBadRequest("invalid profile or file"))
		return
	}
	var before int64
	if raw := r.URL.Query().Get("before"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			writeErr(w, ErrBadRequest("invalid revision cursor"))
			return
		}
		before = n
	}
	v, err := h.store.PreviousMemoryRevision(r.Context(), user.OrgID, profile, file, before)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"previous": v})
}

// UpdateReviewedMemory applies a reviewed correction only to the version the
// administrator opened. A concurrent dream, edit or deletion invalidates it.
func (s *Store) UpdateReviewedMemory(ctx context.Context, orgID, profileID, fileID, rawPath, content string, expected time.Time) (*AgentMemoryFile, error) {
	path, err := NormalizeMemoryPath(rawPath)
	if err != nil {
		return nil, err
	}
	if !crypto.IsUUID(fileID) || expected.IsZero() {
		return nil, ErrBadRequest("file and version required")
	}
	limit := MaxMemoryFileBytes
	if path == MemoryIndexPath {
		limit = MaxMemoryIndexBytes
	}
	content = strings.TrimSpace(content)
	if len(content) > limit {
		return nil, ErrBadRequest("the note exceeds its size limit")
	}
	var f AgentMemoryFile
	err = s.pool.QueryRow(ctx, `UPDATE agent_memory_files SET content=$6,updated_by='user',updated_at=clock_timestamp()
 WHERE org_id=$1 AND profile_id=$2 AND id=$3 AND path=$4 AND updated_at=$5
 RETURNING id::text,org_id::text,profile_id::text,path,title,content,revision,updated_by,created_at,updated_at`,
		orgID, profileID, fileID, path, expected, content).Scan(&f.ID, &f.OrgID, &f.ProfileID, &f.Path, &f.Title, &f.Content, &f.Revision, &f.UpdatedBy, &f.CreatedAt, &f.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConflict("memory_changed", "The note changed. Review the latest version before saving.")
	}
	if err != nil {
		return nil, err
	}
	if rev := s.bestEffortCommitProfileMemoryGit(ctx, f.OrgID, f.ProfileID, "user", "Review "+f.Path, map[string]string{f.Path: f.Content}, nil); rev != "" {
		f.Revision = rev
	}
	notifyProfileMemorySync(ctx, s.pool, f.OrgID, f.ProfileID)
	return &f, nil
}
