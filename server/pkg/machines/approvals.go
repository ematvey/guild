package machines

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
)

// ApprovalClaim identifies the exact paired-Machine tool invocation whose approval
// must be claimed before write/edit/exec dispatch.
type ApprovalClaim struct {
	OrgID      string
	UserID     string
	ChatID     string
	ProjectID  string
	MachineID  string
	FolderPath string
	TaskID     string
	Tool       string
	Args       string // canonical sorted JSON
	ArgsHash   string // sha256 hex of Args (computed automatically when empty)
}

// ApprovalStore claims exact-call approvals atomically so every approved write/exec
// invocation can be dispatched at most once and only for the approved Project and arguments.
type ApprovalStore struct {
	pool *pgxpool.Pool
}

// NewApprovalStore creates an ApprovalStore backed by PostgreSQL.
func NewApprovalStore(pool *pgxpool.Pool) *ApprovalStore {
	return &ApprovalStore{pool: pool}
}

// CanonicalJSON marshals v as deterministic JSON with recursively sorted object keys.
func CanonicalJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var generic any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := writeCanonical(&buf, generic); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func writeCanonical(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := json.Marshal(k)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			if err := writeCanonical(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
		return nil
	case []any:
		buf.WriteByte('[')
		for i, item := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	default:
		b, err := json.Marshal(val)
		if err != nil {
			return err
		}
		buf.Write(b)
		return nil
	}
}

// ArgsHash returns the canonical sorted JSON representation of args and its lowercase
// SHA-256 hex digest.
func ArgsHash(args any) (canonical string, hash string, err error) {
	canonical, err = CanonicalJSON(args)
	if err != nil {
		return "", "", err
	}
	return canonical, crypto.SHA256HexString(canonical), nil
}

// Claim atomically claims one unused, non-expired, approved approval_request bound
// to the exact {org_id, user_id, chat_id, project_id, machine_id, folder_path, tool, args_hash}
// and active Turn's immutable machine_binding. Returns true iff a fresh claim was won.
func (s *ApprovalStore) Claim(ctx context.Context, claim ApprovalClaim) (bool, error) {
	if claim.OrgID == "" || claim.UserID == "" || claim.ChatID == "" ||
		claim.ProjectID == "" || claim.MachineID == "" || claim.FolderPath == "" ||
		claim.Tool == "" {
		return false, nil
	}
	argsHash := claim.ArgsHash
	if argsHash == "" && claim.Args != "" {
		argsHash = crypto.SHA256HexString(claim.Args)
	}
	if argsHash == "" && claim.Args == "" {
		return false, nil
	}

	tag, err := s.pool.Exec(ctx,
		`INSERT INTO dispatch_approvals (
		   request_event_id, org_id, chat_id, runtime_run_id, tool_name, arguments_hash, approved, consumed_at
		 )
		 SELECT req.id, c.org_id, c.id, NULLIF($10::text, ''), $5::text, $7::text, true, now()
		 FROM thread_events req
		 JOIN thread_events decision
		   ON decision.chat_id = req.chat_id
		  AND decision.type = 'approval_decision'
		  AND decision.payload->>'call_id' = req.payload->>'call_id'
		  AND decision.seq > req.seq
		 JOIN chats c ON c.id = req.chat_id
		 JOIN projects p
		   ON p.id = $4::uuid
		  AND p.org_id = c.org_id
		  AND p.user_id = c.user_id
		  AND p.machine_id = $8::text
		  AND p.folder = $9::text
		  AND p.machine_id <> ''
		  AND p.folder <> ''
		  AND p.archived_at IS NULL
		 JOIN machines m
		   ON m.machine_id = p.machine_id
		  AND m.org_id = p.org_id
		  AND m.user_id = p.user_id
		 LEFT JOIN dispatch_approvals existing_da
		   ON existing_da.request_event_id = req.id
		 WHERE req.chat_id = $3::uuid
		   AND c.org_id = $1::uuid
		   AND c.user_id = $2::uuid
		   AND c.archived_at IS NULL
		   AND c.deleted_at IS NULL
		   AND req.type = 'approval_request'
		   AND req.payload->>'name' = $5::text
		   AND (
		     ($6::text <> '' AND req.payload->>'arguments' = $6::text)
		     OR ($7::text <> '' AND req.payload->>'args_hash' = $7::text)
		   )
		   AND req.payload->>'project_id' = $4::text
		   AND req.payload->>'machine_id' = $8::text
		   AND req.payload->>'folder_path' = $9::text
		   AND decision.payload->>'approved' = 'true'
		   AND COALESCE(decision.payload->>'expired', 'false') = 'false'
		   AND (
		     $10::text = ''
		     OR COALESCE(existing_da.runtime_run_id, '') = $10::text
		     OR starts_with(req.payload->>'call_id', 'kagent:' || $10::text || ':')
		     OR starts_with(req.payload->>'call_id', 'runtime:' || $10::text || ':')
		   )
		   AND EXISTS (
		     SELECT 1 FROM turn_commands tc
		     WHERE tc.chat_id = c.id
		       AND tc.status IN ('running', 'submitted')
		       AND tc.org_id = c.org_id
		       AND tc.user_id = c.user_id
		       AND ($10::text = '' OR COALESCE(tc.runtime_run_id, tc.kagent_task_id, '') = $10::text)
		       AND (
		         tc.payload->'machine_binding' = jsonb_build_object(
		           'project_id', p.id::text,
		           'machine_id', p.machine_id,
		           'folder_path', p.folder
		         )
		         OR tc.payload->'machine_binding' = jsonb_build_array(
		           p.id::text, p.machine_id, p.folder
		         )
		       )
		   )
		   AND (existing_da.request_event_id IS NULL OR existing_da.consumed_at IS NULL)
		 ORDER BY req.seq ASC
		 LIMIT 1
		 ON CONFLICT (request_event_id) DO UPDATE
		   SET approved = true,
		       consumed_at = now()
		   WHERE dispatch_approvals.consumed_at IS NULL`,
		claim.OrgID, claim.UserID, claim.ChatID, claim.ProjectID,
		claim.Tool, claim.Args, argsHash, claim.MachineID, claim.FolderPath, claim.TaskID,
	)
	if err != nil {
		return false, fmt.Errorf("claim machine dispatch approval: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// claimRestate consumes the receipt for the exact active Turn, Project and tool arguments.
func (s *ApprovalStore) claimRestate(ctx context.Context, b *ActiveProjectBinding, tool, hash string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE dispatch_approvals da SET consumed_at=now()
  FROM turn_commands tc, projects p, chats c
  WHERE da.request_event_id=$1 AND da.runtime_run_id=$2 AND da.org_id=$3 AND da.chat_id=$4
    AND da.tool_name=$5 AND da.arguments_hash=$6 AND da.approved AND da.consumed_at IS NULL
    AND tc.id::text=da.runtime_run_id AND tc.chat_id=da.chat_id AND tc.org_id=da.org_id
    AND tc.user_id=$7 AND tc.status='running' AND NOT tc.stop_requested
    AND c.id=tc.chat_id AND c.archived_at IS NULL AND c.deleted_at IS NULL
    AND p.id=$8 AND p.org_id=tc.org_id AND p.user_id=tc.user_id AND p.archived_at IS NULL
    AND p.machine_id=$9 AND p.folder=$10 AND p.machine_id <> '' AND p.folder <> ''
    AND tc.payload->'machine_binding'=jsonb_build_object('project_id',p.id::text,'machine_id',p.machine_id,'folder_path',p.folder)`,
		b.approvalEventID, b.TaskID, b.OrgID, b.ChatID, tool, hash, b.UserID, b.ProjectID, b.MachineID, b.Folder)
	return tag.RowsAffected() == 1, err
}

// claimRestateDynamic consumes the single-use approval receipt for a dynamic
// paired-Machine tool call (machine_write, machine_edit, machine_exec) bound to
// the active Turn, Member, and exact canonical arguments hash (which includes root_id).
func (s *ApprovalStore) claimRestateDynamic(ctx context.Context, b *ActiveProjectBinding, tool, hash string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE dispatch_approvals da SET consumed_at=now()
  FROM turn_commands tc, chats c
  WHERE da.request_event_id=$1 AND da.runtime_run_id=$2 AND da.org_id=$3 AND da.chat_id=$4
    AND da.tool_name=$5 AND da.arguments_hash=$6 AND da.approved AND da.consumed_at IS NULL
    AND tc.id::text=da.runtime_run_id AND tc.chat_id=da.chat_id AND tc.org_id=da.org_id
    AND tc.user_id=$7 AND tc.status='running' AND NOT tc.stop_requested
    AND c.id=tc.chat_id AND c.archived_at IS NULL AND c.deleted_at IS NULL`,
		b.approvalEventID, b.TaskID, b.OrgID, b.ChatID, tool, hash, b.UserID)
	return tag.RowsAffected() == 1, err
}
