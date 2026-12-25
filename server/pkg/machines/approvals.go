package machines

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
)

// ApprovalStore claims single-use exact-call approvals atomically so every
// approved write, edit, or exec invocation can be dispatched at most once.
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

// ClaimTurnApproval consumes the single-use approval receipt for a paired-Machine
// tool call (machine_write, machine_edit, machine_exec) bound to the active Turn,
// Member, and exact canonical arguments hash (which includes root_id).
func (s *ApprovalStore) ClaimTurnApproval(ctx context.Context, scope *MachineCallScope, tool, hash string) (bool, error) {
	if s == nil || s.pool == nil || scope == nil || scope.ApprovalEventID == "" {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx, `UPDATE dispatch_approvals da SET consumed_at = now()
  FROM turn_commands tc, chats c
  WHERE da.request_event_id = $1 AND da.runtime_run_id = $2 AND da.org_id = $3 AND da.chat_id = $4
    AND da.tool_name = $5 AND da.arguments_hash = $6 AND da.approved AND da.consumed_at IS NULL
    AND tc.id::text = da.runtime_run_id AND tc.chat_id = da.chat_id AND tc.org_id = da.org_id
    AND tc.user_id = $7 AND tc.status = 'running' AND NOT tc.stop_requested
    AND c.id = tc.chat_id AND c.archived_at IS NULL AND c.deleted_at IS NULL`,
		scope.ApprovalEventID, scope.TurnID, scope.OrgID, scope.ChatID, tool, hash, scope.UserID)
	return tag.RowsAffected() == 1, err
}
