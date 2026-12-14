package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/scim"
)

const maxSCIMTokenNameLen = 120

func registerSCIMAdminRoutes(
	apiMux *http.ServeMux,
	scimStore *scim.Store,
	cfg *config.Config,
	requireAdmin func(http.Handler) http.Handler,
	onChange func(ctx context.Context, orgID string),
) {
	if scimStore == nil {
		return
	}

	apiMux.Handle("GET /api/v1/admin/scim/tokens", requireAdmin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := auth.UserFromContext(r.Context())
		if user == nil {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		tokens, err := scimStore.ListTokens(r.Context(), user.OrgID)
		if err != nil {
			WriteError(w, http.StatusInternalServerError, "internal", "failed to list scim tokens")
			return
		}
		if tokens == nil {
			tokens = []scim.SCIMToken{}
		}
		WriteJSON(w, http.StatusOK, map[string]any{
			"tokens":        tokens,
			"scim_base_url": scimBaseURL(cfg, r),
		})
	})))

	apiMux.Handle("POST /api/v1/admin/scim/tokens", requireAdmin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := auth.UserFromContext(r.Context())
		if user == nil {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		if r.Body == nil {
			WriteError(w, http.StatusBadRequest, "bad_request", "expected JSON body")
			return
		}
		var body struct {
			Name          string `json:"name"`
			ExpiresInDays *int   `json:"expires_in_days"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
			WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
			return
		}
		name := strings.TrimSpace(body.Name)
		if name == "" {
			WriteError(w, http.StatusBadRequest, "bad_request", "name is required")
			return
		}
		if len(name) > maxSCIMTokenNameLen {
			WriteError(w, http.StatusBadRequest, "bad_request", "name must be at most 120 characters")
			return
		}

		var expiresAt *time.Time
		if body.ExpiresInDays != nil {
			if *body.ExpiresInDays < 0 {
				WriteError(w, http.StatusBadRequest, "bad_request", "expires_in_days must be non-negative")
				return
			}
			if *body.ExpiresInDays > 0 {
				exp := time.Now().UTC().Add(time.Duration(*body.ExpiresInDays) * 24 * time.Hour)
				expiresAt = &exp
			}
		}

		createdBy := user.ID
		created, err := scimStore.CreateToken(r.Context(), user.OrgID, name, &createdBy, expiresAt)
		if err != nil {
			if errors.Is(err, scim.ErrInvalidValue) {
				WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
				return
			}
			WriteError(w, http.StatusInternalServerError, "internal", "failed to create scim token")
			return
		}
		if onChange != nil {
			onChange(r.Context(), user.OrgID)
		}
		WriteJSON(w, http.StatusCreated, map[string]any{
			"token":         created,
			"scim_base_url": scimBaseURL(cfg, r),
		})
	})))

	apiMux.Handle("DELETE /api/v1/admin/scim/tokens/{id}", requireAdmin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := auth.UserFromContext(r.Context())
		if user == nil {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id := r.PathValue("id")
		if err := scimStore.RevokeToken(r.Context(), user.OrgID, id); err != nil {
			if errors.Is(err, scim.ErrNotFound) {
				WriteError(w, http.StatusNotFound, "not_found", "scim token not found")
				return
			}
			WriteError(w, http.StatusInternalServerError, "internal", "failed to revoke scim token")
			return
		}
		if onChange != nil {
			onChange(r.Context(), user.OrgID)
		}
		WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})))
}

func scimBaseURL(cfg *config.Config, r *http.Request) string {
	if cfg != nil {
		if origin := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/"); origin != "" {
			return origin + "/scim/v2"
		}
	}
	scheme := "http"
	if r != nil && (r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")) {
		scheme = "https"
	}
	host := "localhost"
	if r != nil && strings.TrimSpace(r.Host) != "" {
		host = strings.TrimSpace(r.Host)
	}
	return scheme + "://" + host + "/scim/v2"
}

func writeSCIMNotFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", scim.ContentType)
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(scim.NewErrorResponse(http.StatusNotFound, "", "scim endpoint not found"))
}
