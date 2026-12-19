package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

const (
	WorkPrefix    = "/api/v1/work"
	ControlPrefix = "/api/v1/control"
)

// Surface identifies which client surface originated an API request.
type Surface string

const (
	SurfaceDefault Surface = ""
	SurfaceWork    Surface = "work"
	SurfaceControl Surface = "control"
)

type surfaceKey struct{}

// SurfaceFromContext returns the request's resolved surface.
func SurfaceFromContext(ctx context.Context) Surface {
	s, _ := ctx.Value(surfaceKey{}).(Surface)
	return s
}

var (
	reSharedIdentity       = regexp.MustCompile(`^/(?:auth/(?:logout|refresh|me|providers|oidc/(?:status|login|callback)|saml/(?:metadata|login|acs))|ws/ticket)$`)
	reControlAdminBypass   = regexp.MustCompile(`^/(?:auth/(?:logout|refresh|me|providers|oidc/(?:status|login|callback)|saml/(?:metadata|login|acs))|health|ws|org/logo|orgs/[^/]+/logo|updates/latest\.json|mcp/oauth/callback)$`)
	reControlSignedPage       = regexp.MustCompile(`^/apps/[^/]+/page$`)
	reControlSignedPreview    = regexp.MustCompile(`^/(?:attachments|tool_artifacts)/[^/]+$`)
	reControlSignedLibraryDoc = regexp.MustCompile(`^/(?:libraries/[^/]+/documents/[^/]+/original|library_documents/[^/]+/original)$`)
	reSharedCommon            = regexp.MustCompile(`^/(?:orgs/[^/]+/logo$|org/logo$|org$|access(?:/|$)|apps(?:/|$)|libraries(?:/|$)|library_documents(?:/|$)|health$|updates/latest\.json$)`)
	reWorkOnly             = regexp.MustCompile(`^/(?:threads|profiles|subagents|runs|attachments|tool_artifacts|api-keys|models|projects|machines|sidebar|releases|push|me|preview_link|mcp|routines|connections|ws)(?:/|$)`)
	reWorkAuth             = regexp.MustCompile(`^/auth/(?:pair|pairing-tokens)(?:/|$)`)
	reControlOnly          = regexp.MustCompile(`^/(?:admin|activity|usage|api-keys|mcp|registry|events|org|runs|agents|skills|gateway|ws)(?:/|$)`)
	reControlRead          = regexp.MustCompile(`^/(?:threads|attachments|tool_artifacts|preview_link)(?:/|$)`)
	reSkillsPath           = regexp.MustCompile(`^/skills(?:/|$)`)
	reWorkSkillDeny        = regexp.MustCompile(`^/skills/(?:activity|teams)$`)
	reWorkSkillWrite       = regexp.MustCompile(`/(?:install|pin)$`)
	reWorkAgentThreads     = regexp.MustCompile(`^/agents/[^/]+/threads$`)
	reWorkAgentTurns       = regexp.MustCompile(`^/agents/[^/]+/turns$`)
)

func allowWorkRoute(method, suffix string) bool {
	if reSharedIdentity.MatchString(suffix) || reSharedCommon.MatchString(suffix) || reWorkOnly.MatchString(suffix) || reWorkAuth.MatchString(suffix) {
		return true
	}
	if reWorkAgentThreads.MatchString(suffix) && (method == http.MethodGet || method == http.MethodHead || method == http.MethodPost) {
		return true
	}
	if reWorkAgentTurns.MatchString(suffix) && method == http.MethodPost {
		return true
	}
	if reSkillsPath.MatchString(suffix) {
		read := method == http.MethodGet || method == http.MethodHead
		if read && !reWorkSkillDeny.MatchString(suffix) {
			return true
		}
		if reWorkSkillWrite.MatchString(suffix) {
			return true
		}
	}
	return false
}

func allowControlRoute(method, suffix string) bool {
	if reSharedIdentity.MatchString(suffix) || reSharedCommon.MatchString(suffix) || reControlOnly.MatchString(suffix) {
		return true
	}
	read := method == http.MethodGet || method == http.MethodHead
	if read && reControlRead.MatchString(suffix) {
		return true
	}
	return false
}

// surfaceMiddleware rewrites /api/v1/work/* and /api/v1/control/* to /api/v1/* after
// enforcing each surface's route allowlist, enforces admin-only access for Control Center,
// and enforces x-guild-client-surface: guild.
func surfaceMiddleware(next http.Handler, requireAdmin func(http.Handler) http.Handler) http.Handler {
	adminNext := next
	if requireAdmin != nil {
		adminNext = requireAdmin(next)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path

		if strings.HasPrefix(p, WorkPrefix+"/") {
			suffix := strings.TrimPrefix(p, WorkPrefix)
			if !allowWorkRoute(r.Method, suffix) {
				WriteError(w, http.StatusNotFound, "not_found", "no such route")
				return
			}
			r2 := r.Clone(context.WithValue(r.Context(), surfaceKey{}, SurfaceWork))
			r2.URL.Path = "/api/v1" + suffix
			next.ServeHTTP(w, r2)
			return
		}

		if strings.HasPrefix(p, ControlPrefix+"/") {
			suffix := strings.TrimPrefix(p, ControlPrefix)
			if !allowControlRoute(r.Method, suffix) {
				WriteError(w, http.StatusNotFound, "not_found", "no such route")
				return
			}
			r2 := r.Clone(context.WithValue(r.Context(), surfaceKey{}, SurfaceControl))
			r2.URL.Path = "/api/v1" + suffix
			if reControlAdminBypass.MatchString(suffix) ||
				(r.Method == http.MethodGet && reControlSignedPage.MatchString(suffix) && r.URL.Query().Get("sig") != "") ||
				(r.Method == http.MethodGet && reControlSignedPreview.MatchString(suffix) && r.URL.Query().Get("preview") != "") ||
				(r.Method == http.MethodGet && reControlSignedLibraryDoc.MatchString(suffix) && r.URL.Query().Get("token") != "") {
				next.ServeHTTP(w, r2)
				return
			}
			adminNext.ServeHTTP(w, r2)
			return
		}

		if strings.HasPrefix(p, "/api/v1/") && r.Header.Get("X-Guild-Client-Surface") == "guild" {
			suffix := strings.TrimPrefix(p, "/api/v1")
			if !allowWorkRoute(r.Method, suffix) {
				WriteError(w, http.StatusNotFound, "not_found", "no such route")
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), surfaceKey{}, SurfaceWork)))
			return
		}

		next.ServeHTTP(w, r)
	})
}

var allowedCORSOrigins = map[string]struct{}{
	"tauri://localhost":       {},
	"http://tauri.localhost":  {},
	"https://tauri.localhost": {},
	"http://localhost:1420":   {},
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		_, allowed := allowedCORSOrigins[origin]
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			if allowed {
				setCORSHeaders(w, origin)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if allowed {
			setCORSHeaders(w, origin)
		}
		next.ServeHTTP(w, r)
	})
}

func setCORSHeaders(w http.ResponseWriter, origin string) {
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Access-Control-Allow-Methods", "*")
	w.Header().Set("Access-Control-Allow-Headers", "*")
	w.Header().Set("Vary", "Origin")
}

// WriteJSON writes a JSON response with status.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// WriteError writes the uniform Guild JSON error envelope {"error":{"code":...,"message":...}}.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	WriteJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}
