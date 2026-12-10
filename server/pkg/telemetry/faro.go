package telemetry

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	faroMaxBodyBytes = 1024 * 1024
	faroTimeout      = 5 * time.Second
)

// FaroHandler returns an unauthenticated fire-and-forget proxy for POST /faro/collect.
// Unreachable upstreams or an empty faroURL answer 202 Accepted so clients never surface
// telemetry errors.
func FaroHandler(faroURL string, client *http.Client) http.Handler {
	upstream := strings.TrimSpace(faroURL)
	if client == nil {
		client = &http.Client{Timeout: faroTimeout}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		limited := http.MaxBytesReader(w, r.Body, faroMaxBodyBytes)
		body, err := io.ReadAll(limited)
		if err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		if upstream == "" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), faroTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream, bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode <= 599 {
			w.WriteHeader(resp.StatusCode)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
}
