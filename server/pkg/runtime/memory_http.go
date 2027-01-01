package runtime

import (
	"encoding/json"
	"net/http"
	"time"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
)

// WithDreamer attaches the decoupled Dreaming engine to the runtime HTTP handler.
func (h *Handler) WithDreamer(d *Dreamer) *Handler {
	h.dreamer = d
	return h
}

func (h *Handler) handleGetProfileMemory(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid profile id"))
		return
	}
	profile, err := h.store.GetProfile(r.Context(), user.OrgID, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if user.Role != "admin" {
		if !profile.AvailableInWork {
			writeErr(w, ErrForbidden("profile is not available"))
			return
		}
		var userTeams []string
		if resolved, rErr := h.store.ResolvePrincipal(r.Context(), user.OrgID, user.ID); rErr == nil && resolved != nil {
			userTeams = resolved.Teams
		}
		if !userAllowedForProfile(user.Role, userTeams, profile.AllowedTeams) {
			writeErr(w, ErrForbidden("not authorized to view this agent's memory"))
			return
		}
	}
	files, err := h.store.ListAgentMemoryFiles(r.Context(), profile.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	runs, err := h.store.ListAgentDreamRuns(r.Context(), profile.ID, 10)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"profile_id":           profile.ID,
		"dream_enabled":        profile.DreamEnabled,
		"dream_interval_hours": profile.DreamIntervalHours,
		"dream_min_events":     profile.DreamMinEvents,
		"last_dream_at":        profile.LastDreamAt,
		"files":                files,
		"dream_runs":           runs,
	})
}

func (h *Handler) handleUpsertProfileMemoryFile(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid profile id"))
		return
	}
	profile, err := h.store.GetProfile(r.Context(), user.OrgID, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	var body struct {
		Path     string    `json:"path"`
		FileID   string    `json:"file_id"`
		Expected time.Time `json:"expected_updated_at"`
		Title    string    `json:"title"`
		Content  string    `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	var file *AgentMemoryFile
	if body.FileID != "" || !body.Expected.IsZero() {
		file, err = h.store.UpdateReviewedMemory(r.Context(), user.OrgID, profile.ID, body.FileID, body.Path, body.Content, body.Expected)
	} else {
		file, err = h.store.UpsertAgentMemoryFile(r.Context(), user.OrgID, profile.ID, body.Path, body.Title, body.Content, "user")
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, file)
}

func (h *Handler) handleDeleteProfileMemoryFile(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid profile id"))
		return
	}
	profile, err := h.store.GetProfile(r.Context(), user.OrgID, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	path := r.PathValue("path")
	if err := h.store.DeleteAgentMemoryFile(r.Context(), profile.ID, path); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (h *Handler) handleTriggerProfileDream(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	if h.dreamer == nil {
		writeErr(w, ErrBadRequest("memory consolidation is not enabled on this server"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid profile id"))
		return
	}
	run, err := h.dreamer.RunDream(r.Context(), user.OrgID, id, "manual")
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}
