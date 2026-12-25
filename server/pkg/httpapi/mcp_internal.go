package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/skills"
)

type mcpSkillsSource interface {
	ListPublishedSkills(ctx context.Context, orgID, userID string) ([]skills.PublishedSkill, error)
	ReadPublishedSkillFile(ctx context.Context, orgID, userID, slug, path string) ([]byte, string, error)
}

type mcpInternalHandler struct {
	key     string
	tools   *mcptools.Handler
	skills  mcpSkillsSource
	resolve func(r *http.Request) (*mcptools.ActorIdentity, bool)
	logger  *slog.Logger
}

func newMCPInternalHandler(
	key string,
	tools *mcptools.Handler,
	skillsSource mcpSkillsSource,
	resolve func(r *http.Request) (*mcptools.ActorIdentity, bool),
	logger *slog.Logger,
) *mcpInternalHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &mcpInternalHandler{key: key, tools: tools, skills: skillsSource, resolve: resolve, logger: logger}
}

func internalActorResolver(store *auth.Store) func(r *http.Request) (*mcptools.ActorIdentity, bool) {
	return func(r *http.Request) (*mcptools.ActorIdentity, bool) {
		orgID := strings.TrimSpace(r.Header.Get("X-Guild-Org-ID"))
		userID := strings.TrimSpace(r.Header.Get("X-Guild-User-ID"))
		if store == nil || orgID == "" || userID == "" {
			return nil, false
		}
		u, err := store.GetUser(r.Context(), userID)
		if err != nil || u == nil || !u.Active || u.OrgID != orgID {
			return nil, false
		}
		email := strings.TrimSpace(r.Header.Get("X-Guild-User-Email"))
		if email == "" {
			email = u.Email
		}
		role := strings.TrimSpace(r.Header.Get("X-Guild-User-Role"))
		if role == "" {
			role = u.Role
		}
		label := strings.TrimSpace(email)
		if u.DisplayName != nil && strings.TrimSpace(*u.DisplayName) != "" {
			label = strings.TrimSpace(*u.DisplayName)
		}
		if label == "" {
			label = u.ID
		}
		return &mcptools.ActorIdentity{
			OrgID:    u.OrgID,
			UserID:   u.ID,
			Role:     role,
			Email:    email,
			Label:    label,
			External: true,
		}, true
	}
}

func (h *mcpInternalHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /internal/mcp/guild-tools", h.handleGuildTools)
	mux.HandleFunc("GET /internal/mcp/skills", h.handleSkills)
	mux.HandleFunc("GET /internal/mcp/skills/file", h.handleSkillFile)
}

func (h *mcpInternalHandler) authorizeInternal(w http.ResponseWriter, r *http.Request) bool {
	if h.key == "" || !crypto.ConstantTimeEqual(strings.TrimSpace(r.Header.Get("X-Guild-Internal-Key")), h.key) {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid internal credentials")
		return false
	}
	return true
}

func (h *mcpInternalHandler) currentActor(w http.ResponseWriter, r *http.Request) (*mcptools.ActorIdentity, bool) {
	if h.resolve == nil {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid caller identity")
		return nil, false
	}
	actor, ok := h.resolve(r)
	if !ok || actor == nil || actor.OrgID == "" || actor.UserID == "" {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid caller identity")
		return nil, false
	}
	return actor, true
}

func (h *mcpInternalHandler) handleGuildTools(w http.ResponseWriter, r *http.Request) {
	if !h.authorizeInternal(w, r) {
		return
	}
	actor, ok := h.currentActor(w, r)
	if !ok {
		return
	}
	if h.tools == nil {
		WriteError(w, http.StatusServiceUnavailable, "unavailable", "Guild tools are not configured")
		return
	}
	h.tools.ServeExternal(w, r, actor)
}

func (h *mcpInternalHandler) handleSkills(w http.ResponseWriter, r *http.Request) {
	if !h.authorizeInternal(w, r) {
		return
	}
	actor, ok := h.currentActor(w, r)
	if !ok {
		return
	}
	if h.skills == nil {
		WriteError(w, http.StatusServiceUnavailable, "unavailable", "Skills are not configured")
		return
	}
	items, err := h.skills.ListPublishedSkills(r.Context(), actor.OrgID, actor.UserID)
	if err != nil {
		h.logger.Error("internal mcp skills list failed", "error", err)
		WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}
	if items == nil {
		items = []skills.PublishedSkill{}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"skills": items})
}

func (h *mcpInternalHandler) handleSkillFile(w http.ResponseWriter, r *http.Request) {
	if !h.authorizeInternal(w, r) {
		return
	}
	actor, ok := h.currentActor(w, r)
	if !ok {
		return
	}
	if h.skills == nil {
		WriteError(w, http.StatusServiceUnavailable, "unavailable", "Skills are not configured")
		return
	}
	slug := strings.TrimSpace(r.URL.Query().Get("slug"))
	filePath := strings.TrimSpace(r.URL.Query().Get("path"))
	if slug == "" || filePath == "" {
		WriteError(w, http.StatusNotFound, "not_found", "no such skill file")
		return
	}
	data, contentType, err := h.skills.ReadPublishedSkillFile(r.Context(), actor.OrgID, actor.UserID, slug, filePath)
	if err != nil {
		var apiErr *skills.APIError
		if errors.As(err, &apiErr) && apiErr.HTTPStatus() == http.StatusNotFound {
			WriteError(w, http.StatusNotFound, "not_found", "no such skill file")
			return
		}
		h.logger.Error("internal mcp skill file read failed", "error", err)
		WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
