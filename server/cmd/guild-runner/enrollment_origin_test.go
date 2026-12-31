package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestEnrollmentOrigin(t *testing.T) {
	var redirected atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Store(true) }))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/guild/api/v1/org/executors/enroll" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	client := origin.Client()
	for _, raw := range []string{"file:///tmp", "https://user@example.test", "https://example.test?query", origin.URL + "/guild"} {
		if _, _, err := enrollRunner(context.Background(), client, raw, "test-code", "team-a", "team", nil, false); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	if redirected.Load() {
		t.Fatal("enrollment followed a redirect")
	}
}
