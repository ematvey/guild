package channels

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"guild.dev/server/pkg/crypto"
)

// RegisterSwarmRoutes attaches top-level /api/v1/swarms CRUD endpoints.
func (h *Handler) RegisterSwarmRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/swarms", h.requireUser(http.HandlerFunc(h.handleListSwarms)))
	mux.Handle("POST /api/v1/swarms", h.requireUser(http.HandlerFunc(h.handleCreateSwarm)))
	mux.Handle("GET /api/v1/swarms/{swarmID}", h.requireUser(http.HandlerFunc(h.handleGetSwarm)))
	mux.Handle("PATCH /api/v1/swarms/{swarmID}", h.requireUser(http.HandlerFunc(h.handleUpdateSwarm)))
	mux.Handle("DELETE /api/v1/swarms/{swarmID}", h.requireUser(http.HandlerFunc(h.handleDeleteSwarm)))
}

func (h *Handler) handleListSwarms(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	swarms, err := h.store.ListAgentSwarms(r.Context(), c.OrgID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"swarms": swarms})
}

func (h *Handler) handleCreateSwarm(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	if !c.IsAdmin {
		writeError(w, errForbidden("only organization admins can manage agent swarms"))
		return
	}
	var body CreateAgentSwarmInput
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	if body.LeadProfileID != nil {
		if pid := strings.TrimSpace(*body.LeadProfileID); pid != "" {
			if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, pid, ""); err != nil {
				writeError(w, err)
				return
			}
		}
	}
	for _, raw := range body.ParticipantProfileIDs {
		if pid := strings.TrimSpace(raw); pid != "" {
			if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, pid, ""); err != nil {
				writeError(w, err)
				return
			}
		}
	}
	created, err := h.store.CreateAgentSwarm(r.Context(), c.OrgID, c.UserID, body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"swarm": created})
}

func (h *Handler) handleGetSwarm(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	swarmID := r.PathValue("swarmID")
	var (
		sw  *AgentSwarm
		err error
	)
	if crypto.IsUUID(swarmID) {
		sw, err = h.store.GetAgentSwarm(r.Context(), c.OrgID, swarmID)
	} else {
		sw, err = h.store.GetAgentSwarmBySlug(r.Context(), c.OrgID, swarmID)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"swarm": sw})
}

func (h *Handler) handleUpdateSwarm(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	if !c.IsAdmin {
		writeError(w, errForbidden("only organization admins can manage agent swarms"))
		return
	}
	swarmID := r.PathValue("swarmID")
	if !crypto.IsUUID(swarmID) {
		writeError(w, errBadRequest("invalid swarm id"))
		return
	}
	if r.Body == nil {
		writeError(w, errBadRequest("expected JSON body"))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, errBadRequest("invalid JSON body"))
		return
	}
	var body UpdateAgentSwarmInput
	if err := json.Unmarshal(raw, &body); err != nil {
		writeError(w, errBadRequest("invalid JSON body"))
		return
	}
	// Detect explicit `"lead_profile_id": null` so clearing the lead via JSON null is rejected.
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err == nil {
		if val, present := rawMap["lead_profile_id"]; present && bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
			body.ClearLeadProfile = true
		}
	}

	if !body.ClearLeadProfile && body.LeadProfileID != nil {
		if pid := strings.TrimSpace(*body.LeadProfileID); pid != "" {
			if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, pid, ""); err != nil {
				writeError(w, err)
				return
			}
		}
	}
	if body.ParticipantProfileIDs != nil {
		for _, raw := range *body.ParticipantProfileIDs {
			if pid := strings.TrimSpace(raw); pid != "" {
				if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, pid, ""); err != nil {
					writeError(w, err)
					return
				}
			}
		}
	}

	updated, err := h.store.UpdateAgentSwarm(r.Context(), c.OrgID, swarmID, body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"swarm": updated})
}

func (h *Handler) handleDeleteSwarm(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	if !c.IsAdmin {
		writeError(w, errForbidden("only organization admins can manage agent swarms"))
		return
	}
	swarmID := r.PathValue("swarmID")
	if !crypto.IsUUID(swarmID) {
		writeError(w, errBadRequest("invalid swarm id"))
		return
	}
	if err := h.store.DeleteAgentSwarm(r.Context(), c.OrgID, swarmID); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
