package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/hub"
)

type connectorAccess struct {
	pool      *pgxpool.Pool
	validator hub.SessionValidator
	tickets   *hub.TicketStore
	user      func(http.Handler) http.Handler
}

func (a connectorAccess) owns(r *http.Request, u *auth.User, c hub.ConnectorCredential) bool {
	var allowed bool
	err := a.pool.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM machines WHERE machine_id=$1 AND org_id=$2 AND user_id=$3 AND owner_kind=$4 AND session_hash=$5)`, c.MachineID, u.OrgID, u.ID, c.Scope, c.SessionHash).Scan(&allowed)
	return err == nil && allowed
}

func (a connectorAccess) issue(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	c := hub.ConnectorCredential{MachineID: r.PathValue("id"), SessionHash: crypto.SHA256HexString(strings.TrimSpace(raw)), Scope: r.URL.Query().Get("scope")}
	if u == nil || c.Scope != "member" {
		http.NotFound(w, r)
		return
	}
	tag, err := a.pool.Exec(r.Context(), `UPDATE machines SET session_hash=$4 WHERE machine_id=$1 AND org_id=$2 AND user_id=$3 AND owner_kind='member'`, c.MachineID, u.OrgID, u.ID, c.SessionHash)
	if err != nil || tag.RowsAffected() != 1 {
		http.NotFound(w, r)
		return
	}
	token, err := a.tickets.SignConnector(c)
	if err != nil {
		http.Error(w, "credential unavailable", 500)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"token": "gmc_" + token})
}

func connectorAllowed(r *http.Request, c hub.ConnectorCredential) bool {
	switch r.Pattern {
	case "POST /api/v1/ws/ticket":
		return true
	case "POST /api/v1/machines/{id}/telemetry":
		return r.PathValue("id") == c.MachineID
	case "GET /api/v1/skills/sync-payload", "GET /api/v1/tool_artifacts/{id}":
		return c.Scope == "member"
	case "GET /api/v1/registry/{kind}/{slug}/{version}/bundle":
		return c.Scope == "member" && r.PathValue("kind") == "skill"
	}
	return false
}

func (a connectorAccess) require(next http.Handler) http.Handler {
	member := a.user(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer gmc_")
		if !ok {
			member.ServeHTTP(w, r)
			return
		}
		c, err := a.tickets.VerifyConnector(raw)
		if err != nil || !connectorAllowed(r, c) {
			http.Error(w, "invalid connector credential", 401)
			return
		}
		u, exp, err := a.validator.ValidateSession(r.Context(), c.SessionHash)
		if err != nil || u == nil || !a.owns(r, u, c) {
			http.Error(w, "connector authorization expired", 401)
			return
		}
		if c.Scope == "org" && r.Pattern == "POST /api/v1/machines/{id}/telemetry" && time.Until(exp) < 29*24*time.Hour {
			_, err = a.pool.Exec(r.Context(), `UPDATE sessions SET expires_at=now()+interval '30 days' WHERE token_hash=$1 AND revoked_at IS NULL AND expires_at>now()`, c.SessionHash)
			if err != nil {
				http.Error(w, "connector refresh failed", 503)
				return
			}
		}
		if r.Pattern == "POST /api/v1/ws/ticket" {
			ticket := a.tickets.Mint(hub.TicketIdentity{User: u, SessionHash: c.SessionHash, ExpiresAt: exp, MachineID: c.MachineID, Surface: "machine"})
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"ticket": ticket})
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
	})
}
