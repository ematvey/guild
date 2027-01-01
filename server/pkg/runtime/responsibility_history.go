package runtime

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
)

type ResponsibilityChange struct {
	Revision  int64     `json:"revision"`
	ChangedAt time.Time `json:"changed_at"`
	Summary   string    `json:"summary"`
}

// History is an immutable page opened on demand. Live state comes from profile and routine snapshots.
func (s *Store) ResponsibilityHistory(ctx context.Context, org, profile, member string, before int64) ([]ResponsibilityChange, error) {
	rows, err := s.pool.Query(ctx, `SELECT c.revision,c.changed_at,c.summary FROM responsibility_changes c
 JOIN profiles p ON p.id=c.profile_id JOIN users u ON u.org_id=p.org_id
 WHERE p.org_id=$1 AND p.id=$2 AND u.id=$3 AND u.active
 AND (c.owner_id=u.id OR (c.owner_id IS NULL AND u.role='admin'))
 AND ($4::bigint=0 OR c.revision<$4) ORDER BY c.revision DESC LIMIT 25`, org, profile, member, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	changes := []ResponsibilityChange{}
	for rows.Next() {
		var c ResponsibilityChange
		if err := rows.Scan(&c.Revision, &c.ChangedAt, &c.Summary); err != nil {
			return nil, err
		}
		changes = append(changes, c)
	}
	return changes, rows.Err()
}

func (h *Handler) handleResponsibilityHistory(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	var before int64
	if raw := r.URL.Query().Get("before"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			writeErr(w, ErrBadRequest("invalid revision cursor"))
			return
		}
		before = n
	}
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid profile id"))
		return
	}
	changes, err := h.store.ResponsibilityHistory(r.Context(), user.OrgID, id, user.ID, before)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, changes)
}
