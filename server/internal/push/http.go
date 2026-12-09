package push

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/auth"
)

// Handler serves Web Push VAPID key and subscription management endpoints.
type Handler struct {
	pool     *pgxpool.Pool
	store    *Store
	notifier *Notifier
	// AllowAnyHTTPS permits any https:// endpoint (used in tests).
	AllowAnyHTTPS bool
}

// NewHandler creates a push HTTP Handler.
func NewHandler(pool *pgxpool.Pool, store *Store, notifier *Notifier) *Handler {
	return &Handler{pool: pool, store: store, notifier: notifier}
}

// RegisterRoutes registers Web Push HTTP endpoints on mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	wrap := func(fn http.HandlerFunc) http.Handler {
		if requireUser == nil {
			return fn
		}
		return requireUser(fn)
	}
	mux.Handle("GET /api/v1/push/vapid-key", wrap(h.handleVAPIDKey))
	mux.Handle("GET /api/v1/push/config", wrap(h.handleVAPIDKey))
	mux.Handle("GET /api/v1/push/subscriptions", wrap(h.handleList))
	mux.Handle("POST /api/v1/push/subscriptions", wrap(h.handleSubscribe))
	mux.Handle("POST /api/v1/push/subscribe", wrap(h.handleSubscribe))
	mux.Handle("DELETE /api/v1/push/subscriptions", wrap(h.handleUnsubscribe))
	mux.Handle("POST /api/v1/push/unsubscribe", wrap(h.handleUnsubscribe))
	mux.Handle("POST /api/v1/push/test", wrap(h.handleTest))
}

func (h *Handler) handleVAPIDKey(w http.ResponseWriter, r *http.Request) {
	if auth.UserFromContext(r.Context()) == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	keys, err := LoadOrCreateVAPIDKeys(r.Context(), h.pool)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "failed to load push key")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"public_key": keys.PublicKey})
}

func (h *Handler) handleSubscribe(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	var body struct {
		DeviceID string `json:"device_id"`
		Endpoint string `json:"endpoint"`
		Platform string `json:"platform"`
		Keys     *struct {
			P256DH string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid json body")
		return
	}
	if body.DeviceID == "" || len(body.DeviceID) > 200 {
		writeErr(w, http.StatusBadRequest, "bad_request", "device_id must be a non-empty string")
		return
	}
	if body.Endpoint == "" || len(body.Endpoint) > 2000 {
		writeErr(w, http.StatusBadRequest, "bad_request", "endpoint must be a non-empty string")
		return
	}
	if !h.validEndpoint(body.Endpoint) {
		writeErr(w, http.StatusBadRequest, "bad_request", "endpoint must be an https URL on a known push service")
		return
	}
	if body.Keys == nil || body.Keys.P256DH == "" || len(body.Keys.P256DH) > 200 || body.Keys.Auth == "" || len(body.Keys.Auth) > 200 {
		writeErr(w, http.StatusBadRequest, "bad_request", "keys must be an object with p256dh and auth")
		return
	}
	var ua *string
	if rawUA := r.Header.Get("User-Agent"); rawUA != "" {
		if len(rawUA) > 400 {
			rawUA = rawUA[:400]
		}
		ua = &rawUA
	}
	row, err := h.store.Upsert(r.Context(), user.OrgID, user.ID, SubscriptionInput{
		DeviceID:  body.DeviceID,
		Endpoint:  body.Endpoint,
		P256DH:    body.Keys.P256DH,
		Auth:      body.Keys.Auth,
		Platform:  body.Platform,
		UserAgent: ua,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "failed to save subscription")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": row.ID})
}

func (h *Handler) handleUnsubscribe(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	endpoint := strings.TrimSpace(r.URL.Query().Get("endpoint"))
	if endpoint == "" && r.Body != nil {
		var body struct {
			Endpoint string `json:"endpoint"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			endpoint = strings.TrimSpace(body.Endpoint)
		}
	}
	if endpoint == "" || len(endpoint) > 2000 {
		writeErr(w, http.StatusBadRequest, "bad_request", "endpoint must be a non-empty string")
		return
	}
	removed, err := h.store.Remove(r.Context(), user.ID, endpoint)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "failed to remove subscription")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": removed})
}

func (h *Handler) handleList(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	rows, err := h.store.ForUser(r.Context(), user.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "failed to list subscriptions")
		return
	}
	summaries := make([]SubscriptionSummary, 0, len(rows))
	for _, row := range rows {
		summaries = append(summaries, SubscriptionSummary{
			DeviceID:   row.DeviceID,
			Platform:   row.Platform,
			CreatedAt:  row.CreatedAt,
			LastSeenAt: row.LastSeenAt,
			LastError:  row.LastError,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"subscriptions": summaries})
}

func (h *Handler) handleTest(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if h.notifier == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "delivered": 0})
		return
	}
	delivered, err := h.notifier.Test(r.Context(), user.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "failed to send test notification")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "delivered": delivered})
}

func (h *Handler) validEndpoint(endpoint string) bool {
	if h.AllowAnyHTTPS {
		return strings.HasPrefix(endpoint, "https://") || strings.HasPrefix(endpoint, "http://127.0.0.1") || strings.HasPrefix(endpoint, "http://localhost")
	}
	return IsPushServiceEndpoint(endpoint)
}

// DefaultSenderFactory returns a lazy Sender factory backed by PostgreSQL VAPID keys.
func DefaultSenderFactory(pool *pgxpool.Pool, apiURL string) func(context.Context) (Sender, error) {
	return func(ctx context.Context) (Sender, error) {
		keys, err := LoadOrCreateVAPIDKeys(ctx, pool)
		if err != nil {
			return nil, err
		}
		return &HTTPSender{
			Keys:    keys,
			Subject: Subject(apiURL),
		}, nil
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}
