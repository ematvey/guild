package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEmitterExportsOTLPJSON(t *testing.T) {
	var mu sync.Mutex
	var received []otlpExportRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req otlpExportRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, req)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	emitter := NewEmitter(srv.URL, false, false, nil)
	now := time.Now().UTC()
	emitter.RecordSpan(SpanInput{
		TraceID:    "run-1",
		OrgID:      "org-1",
		UserID:     "user-1",
		UserEmail:  "alice@example.com",
		Input:      "secret prompt",
		Output:     "secret answer",
		StartedAt:  now.Add(-time.Second),
		FinishedAt: now,
	})
	emitter.Drain(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 {
		t.Fatalf("expected 1 OTLP export, got %d", len(received))
	}
	scope := received[0].ResourceSpans[0].ScopeSpans[0]
	if scope.Scope.Name != "guild.genai" {
		t.Fatalf("unexpected scope: %q", scope.Scope.Name)
	}
	for _, kv := range scope.Spans[0].Attributes {
		if kv.Key == "gen_ai.input.messages" || kv.Key == "gen_ai.output.messages" || kv.Key == "user.email" {
			t.Fatalf("expected %s to be redacted/omitted", kv.Key)
		}
	}
}

func TestFaroHandler(t *testing.T) {
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer upstream.Close()

	h := FaroHandler(upstream.URL, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/faro/collect", strings.NewReader(`{"events":[]}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || gotBody != `{"events":[]}` {
		t.Fatalf("unexpected faro forward: status=%d body=%q", rec.Code, gotBody)
	}

	// Disabled URL accepts and drops with 202.
	hDisabled := FaroHandler("", nil)
	rec2 := httptest.NewRecorder()
	hDisabled.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/faro/collect", bytes.NewReader([]byte(`{}`))))
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("expected 202 when disabled, got %d", rec2.Code)
	}
}
