package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	a2a "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

func TestPrimeExecutorCancelForwardsCancelTask(t *testing.T) {
	const primeTask = "prime-task-1"
	const primeContext = "prime-ctx-1"

	streamStarted := make(chan struct{})
	canceled := make(chan string, 1)
	var cancelOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "SendStreamingMessage":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			writeSSE := func(result any) {
				raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
				fmt.Fprintf(w, "data: %s\n\n", raw)
				flusher.Flush()
			}
			writeSSE(map[string]any{
				"task": map[string]any{
					"id":        primeTask,
					"contextId": primeContext,
					"status":    map[string]any{"state": "TASK_STATE_SUBMITTED"},
				},
			})
			writeSSE(map[string]any{
				"statusUpdate": map[string]any{
					"taskId":    primeTask,
					"contextId": primeContext,
					"status":    map[string]any{"state": "TASK_STATE_WORKING"},
				},
			})
			close(streamStarted)
			select {
			case <-canceled:
				writeSSE(map[string]any{
					"statusUpdate": map[string]any{
						"taskId":    primeTask,
						"contextId": primeContext,
						"status":    map[string]any{"state": "TASK_STATE_CANCELED"},
					},
				})
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		case "CancelTask":
			id, _ := req.Params["id"].(string)
			cancelOnce.Do(func() { canceled <- id })
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"id":        id,
					"contextId": primeContext,
					"status":    map[string]any{"state": "TASK_STATE_CANCELED"},
				},
			})
		default:
			http.Error(w, "unexpected method "+req.Method, http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	exec := &primeExecutor{url: srv.URL, token: "test-token"}
	ec := &a2asrv.ExecutorContext{
		TaskID:    "kagent-task-1",
		ContextID: "kagent-ctx-1",
		Message:   a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("run subagent")),
	}

	execDone := make(chan error, 1)
	go func() {
		for _, err := range exec.Execute(context.Background(), ec) {
			if err != nil {
				execDone <- err
				return
			}
		}
		execDone <- nil
	}()

	select {
	case <-streamStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for prime stream to start")
	}

	var gotCanceled bool
	for ev, err := range exec.Cancel(context.Background(), ec) {
		if err != nil {
			t.Fatalf("Cancel returned error: %v", err)
		}
		if status, ok := ev.(*a2a.TaskStatusUpdateEvent); ok && status.Status.State == a2a.TaskStateCanceled && status.TaskID == ec.TaskID {
			gotCanceled = true
		}
	}
	if !gotCanceled {
		t.Fatal("Cancel did not emit rewritten TASK_STATE_CANCELED")
	}

	select {
	case err := <-execDone:
		if err != nil {
			t.Fatalf("Execute returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for Execute to exit after Cancel")
	}
}

func TestPrimeExecutorCancelsUpstreamOnContextCancellation(t *testing.T) {
	const primeTask = "prime-task-2"
	const primeContext = "prime-ctx-2"

	workingReceived := make(chan struct{})
	canceled := make(chan string, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "SendStreamingMessage":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			writeSSE := func(result any) {
				raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
				fmt.Fprintf(w, "data: %s\n\n", raw)
				flusher.Flush()
			}
			writeSSE(map[string]any{
				"task": map[string]any{
					"id":        primeTask,
					"contextId": primeContext,
					"status":    map[string]any{"state": "TASK_STATE_SUBMITTED"},
				},
			})
			writeSSE(map[string]any{
				"statusUpdate": map[string]any{
					"taskId":    primeTask,
					"contextId": primeContext,
					"status":    map[string]any{"state": "TASK_STATE_WORKING"},
				},
			})
			<-r.Context().Done()
		case "CancelTask":
			id, _ := req.Params["id"].(string)
			canceled <- id
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"id":        id,
					"contextId": primeContext,
					"status":    map[string]any{"state": "TASK_STATE_CANCELED"},
				},
			})
		}
	}))
	defer srv.Close()

	exec := &primeExecutor{url: srv.URL, token: "test-token"}
	ec := &a2asrv.ExecutorContext{
		TaskID:    "kagent-task-2",
		ContextID: "kagent-ctx-2",
		Message:   a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("run subagent")),
	}
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev, err := range exec.Execute(ctx, ec) {
			if err != nil {
				return
			}
			if status, ok := ev.(*a2a.TaskStatusUpdateEvent); ok && status.Status.State == a2a.TaskStateWorking {
				close(workingReceived)
			}
		}
	}()

	select {
	case <-workingReceived:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for prime stream to enter WORKING")
	}
	cancel()

	select {
	case id := <-canceled:
		if id != primeTask {
			t.Fatalf("CancelTask id = %q, want %q", id, primeTask)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected upstream CancelTask when Execute context is canceled")
	}
	<-done
}
