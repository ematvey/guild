package harness

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/kagent"
)

type RecordedA2ACall struct {
	Target       string
	Method       string
	Text         string
	ContextID    string
	Extensions   []string
	Instructions string
	Metadata     map[string]any
}

type MockA2AServer struct {
	Srv *httptest.Server

	Mu              sync.Mutex
	Calls           []RecordedA2ACall
	Tasks           map[string]*kagent.A2ATask
	CanceledTasks   map[string]bool
	sessionSeq      int
	taskSeq         int
	HoldBlock       chan struct{}
	HoldStarted     chan struct{}
	UnattendedDeny  bool
	actorBySession  map[string]struct{ Namespace, Name string }
	cancelChans     map[string]chan struct{}
}

func NewMockA2AServer() *MockA2AServer {
	m := &MockA2AServer{
		Tasks:          make(map[string]*kagent.A2ATask),
		CanceledTasks:  make(map[string]bool),
		actorBySession: make(map[string]struct{ Namespace, Name string }),
		cancelChans:    make(map[string]chan struct{}),
	}
	m.Srv = httptest.NewServer(http.HandlerFunc(m.handle))
	return m
}

func (m *MockA2AServer) Close() { m.Srv.Close() }

func (m *MockA2AServer) RegisterActorSession(sessionID, namespace, name string) {
	m.Mu.Lock()
	m.actorBySession[sessionID] = struct{ Namespace, Name string }{Namespace: namespace, Name: name}
	m.Mu.Unlock()
}

func (m *MockA2AServer) handle(w http.ResponseWriter, r *http.Request) {
	// Actor JWT resolution endpoint used by kagent.Client.ResolveAgentIdentity.
	if r.URL.Path == "/api/v1/agent-identity/resolve" {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		parts := strings.Split(tok, ".")
		if len(parts) < 2 {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		raw, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			http.Error(w, "bad claims", http.StatusUnauthorized)
			return
		}
		var claims struct {
			Sub       string `json:"sub"`
			SessionID string `json:"session_id"`
			Namespace string `json:"namespace"`
			Agent     string `json:"agent"`
		}
		_ = json.Unmarshal(raw, &claims)
		ns, name := claims.Namespace, claims.Agent
		if ns == "" || name == "" {
			m.Mu.Lock()
			if reg, ok := m.actorBySession[claims.SessionID]; ok {
				ns, name = reg.Namespace, reg.Name
			}
			m.Mu.Unlock()
		}
		if claims.SessionID == "" || ns == "" || name == "" {
			http.Error(w, "unknown session", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"agent":      map[string]string{"namespace": ns, "name": name},
			"session_id": claims.SessionID,
		})
		return
	}

	// Session name updates or session CRUD.
	if strings.HasPrefix(r.URL.Path, "/api/sessions") {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "sess-1"}})
		return
	}

	// A2A JSON-RPC endpoint: /agents/{namespace}/{name} or /api/a2a/{namespace}/{name}
	target := strings.TrimPrefix(r.URL.Path, "/api/a2a/")
	target = strings.TrimPrefix(target, "/agents/")
	target = strings.Trim(target, "/")

	var rpc struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      any             `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}

	switch rpc.Method {
	case "SendStreamingMessage", "message/send":
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(rpc.Params, &p)
		msg := p.Message
		text := ""
		if len(msg.Parts) > 0 {
			text = msg.Parts[0].Text
		}
		var instr string
		if ext, ok := msg.Metadata[kagent.ExtTurnInstructions].(map[string]any); ok {
			if s, ok := ext["instructions"].(string); ok {
				instr = s
			}
		}

		m.Mu.Lock()
		m.Calls = append(m.Calls, RecordedA2ACall{
			Target:       target,
			Method:       rpc.Method,
			Text:         text,
			ContextID:    msg.ContextID,
			Extensions:   append([]string(nil), msg.Extensions...),
			Instructions: instr,
			Metadata:     msg.Metadata,
		})

		ctxID := msg.ContextID
		if ctxID == "" {
			m.sessionSeq++
			ctxID = crypto.UUIDv7()
		}
		ns, name, _ := strings.Cut(target, "/")
		m.actorBySession[ctxID] = struct{ Namespace, Name string }{Namespace: ns, Name: name}

		// Handle manual compaction request.
		if _, isCompact := msg.Metadata[kagent.ExtManualCompaction]; isCompact {
			m.taskSeq++
			tid := fmt.Sprintf("task-compact-%d", m.taskSeq)
			task := &kagent.A2ATask{
				ID:        tid,
				ContextID: ctxID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{
					ArtifactID: "art-compact",
					Parts:      []kagent.A2APart{{Text: "Compacted session history."}},
				}},
				Metadata: map[string]any{
					kagent.ExtManualCompaction: map[string]any{
						"compacted": true,
						"summary":   "Compacted conversation cleanly",
					},
					kagent.ExtContextOccupancy: map[string]any{
						"occupied_tokens": 120,
						"context_limit":   200000,
						"session_id":      ctxID,
						"model":           "claude-sonnet-4",
					},
				},
			}
			m.Tasks[tid] = task
			m.Mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result":  task,
			})
			return
		}

		// Handle HITL resume (approval or ask_user).
		if hitl, ok := msg.Metadata[kagent.ExtHITL].(map[string]any); ok {
			replyText := "Routine completed after unattended denial."
			if hitl["type"] == "tool_approval_response" {
				if approvals, ok := hitl["approvals"].([]any); ok && len(approvals) > 0 {
					if first, ok := approvals[0].(map[string]any); ok {
						if approved, ok := first["approved"].(bool); ok {
							if !approved {
								m.UnattendedDeny = true
								if strings.HasPrefix(msg.TaskID, "task-browser-approval-") {
									replyText = "Browser approval denied."
								}
							} else if strings.HasPrefix(msg.TaskID, "task-browser-approval-") {
								replyText = "Browser approval granted: ticket ENG-42 updated."
							}
						}
					}
				}
			} else if hitl["type"] == "ask_user_response" && strings.HasPrefix(msg.TaskID, "task-browser-question-") {
				chosen := "unknown"
				if answers, ok := hitl["answers"].([]any); ok && len(answers) > 0 {
					if first, ok := answers[0].(map[string]any); ok {
						if arr, ok := first["answer"].([]any); ok && len(arr) > 0 {
							if s, ok := arr[0].(string); ok {
								chosen = s
							}
						}
					}
				}
				replyText = "Browser question answered: " + chosen
			}
			tid := msg.TaskID
			if tid == "" {
				m.taskSeq++
				tid = fmt.Sprintf("task-hitl-%d", m.taskSeq)
			}
			task := &kagent.A2ATask{
				ID:        tid,
				ContextID: ctxID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{
					ArtifactID: "art-hitl-done",
					Parts:      []kagent.A2APart{{Text: replyText}},
				}},
				Metadata: map[string]any{
					kagent.ExtUsage: map[string]any{
						"inputTokens":  50,
						"outputTokens": 25,
						"model":        "claude-sonnet-4",
					},
				},
			}
			m.Tasks[tid] = task
			m.Mu.Unlock()
			StreamSSE(w, kagent.A2AUpdate{Task: task})
			return
		}

		// Interactive browser E2E HITL approval pause.
		if strings.Contains(text, "TRIGGER_BROWSER_APPROVAL") {
			m.taskSeq++
			tid := fmt.Sprintf("task-browser-approval-%d", m.taskSeq)
			pauseTask := &kagent.A2ATask{
				ID:        tid,
				ContextID: ctxID,
				Status: kagent.A2ATaskStatus{
					State: "TASK_STATE_INPUT_REQUIRED",
					Message: &kagent.A2AMessage{
						MessageID: "browser-approve-msg-" + tid,
						Role:      "ROLE_AGENT",
						Metadata: map[string]any{
							kagent.ExtHITL: map[string]any{
								"type": "tool_approval_request",
								"tools": []map[string]any{{
									"id":   "call-browser-approve-1",
									"name": "update_ticket",
									"args": map[string]any{"ticket_id": "ENG-42", "status": "closed"},
								}},
							},
						},
					},
				},
			}
			m.Tasks[tid] = pauseTask
			m.Mu.Unlock()
			StreamSSE(w, kagent.A2AUpdate{Task: pauseTask})
			return
		}

		// Interactive browser E2E HITL ask_user question pause.
		if strings.Contains(text, "TRIGGER_BROWSER_QUESTION") {
			m.taskSeq++
			tid := fmt.Sprintf("task-browser-question-%d", m.taskSeq)
			pauseTask := &kagent.A2ATask{
				ID:        tid,
				ContextID: ctxID,
				Status: kagent.A2ATaskStatus{
					State: "TASK_STATE_INPUT_REQUIRED",
					Message: &kagent.A2AMessage{
						MessageID: "browser-question-msg-" + tid,
						Role:      "ROLE_AGENT",
						Metadata: map[string]any{
							kagent.ExtHITL: map[string]any{
								"type": "ask_user_request",
								"id":   "q-browser-1",
								"questions": []map[string]any{{
									"question": "Which environment should I deploy?",
									"choices":  []string{"Staging", "Sandbox"},
									"multiple": false,
								}},
							},
						},
					},
				},
			}
			m.Tasks[tid] = pauseTask
			m.Mu.Unlock()
			StreamSSE(w, kagent.A2AUpdate{Task: pauseTask})
			return
		}

		// Interactive browser E2E streaming turn that holds until CancelTask arrives.
		if strings.Contains(text, "TRIGGER_BROWSER_HOLD") {
			m.taskSeq++
			tid := fmt.Sprintf("task-browser-hold-%d", m.taskSeq)
			cancelCh := make(chan struct{})
			m.cancelChans[tid] = cancelCh
			workingTask := &kagent.A2ATask{
				ID:        tid,
				ContextID: ctxID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
			}
			m.Tasks[tid] = workingTask
			m.Mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			WriteSSEFrame(w, fl, kagent.A2AUpdate{Task: workingTask})
			WriteSSEFrame(w, fl, kagent.A2AUpdate{
				ArtifactUpdate: &kagent.A2AArtifactUpdate{
					TaskID:    tid,
					ContextID: ctxID,
					Append:    true,
					Artifact: kagent.A2AArtifact{
						ArtifactID: "stream-hold-1",
						Parts:      []kagent.A2APart{{Text: "Working on long browser task..."}},
					},
				},
			})
			select {
			case <-cancelCh:
			case <-r.Context().Done():
			case <-time.After(15 * time.Second):
			}
			m.Mu.Lock()
			canceled := m.CanceledTasks[tid]
			state := "TASK_STATE_COMPLETED"
			if canceled {
				state = "TASK_STATE_CANCELED"
			}
			doneTask := &kagent.A2ATask{
				ID:        tid,
				ContextID: ctxID,
				Status:    kagent.A2ATaskStatus{State: state},
			}
			m.Tasks[tid] = doneTask
			m.Mu.Unlock()
			WriteSSEFrame(w, fl, kagent.A2AUpdate{Task: doneTask})
			return
		}

		// Routine target pauses with HITL approval request first so we verify unattended auto-deny!
		if target == "kagent/routine-runner" {
			m.taskSeq++
			tid := fmt.Sprintf("task-routine-%d", m.taskSeq)
			pauseTask := &kagent.A2ATask{
				ID:        tid,
				ContextID: ctxID,
				Status: kagent.A2ATaskStatus{
					State: "TASK_STATE_INPUT_REQUIRED",
					Message: &kagent.A2AMessage{
						MessageID: "pause-msg-1",
						Role:      "ROLE_AGENT",
						Metadata: map[string]any{
							kagent.ExtHITL: map[string]any{
								"type": "tool_approval_request",
								"tools": []map[string]any{{
									"id":   "call-approve-1",
									"name": "delete_records",
									"args": map[string]any{"table": "staging"},
								}},
							},
						},
					},
				},
			}
			m.Tasks[tid] = pauseTask
			m.Mu.Unlock()
			StreamSSE(w, kagent.A2AUpdate{Task: pauseTask})
			return
		}

		// Long-running turn for Stop-and-send + Remove test.
		if strings.Contains(text, "HOLD_FOR_STOP_AND_SEND") {
			m.taskSeq++
			tid := fmt.Sprintf("task-hold-%d", m.taskSeq)
			holdCh := m.HoldBlock
			startedCh := m.HoldStarted
			workingTask := &kagent.A2ATask{
				ID:        tid,
				ContextID: ctxID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
			}
			m.Tasks[tid] = workingTask
			m.Mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			WriteSSEFrame(w, fl, kagent.A2AUpdate{Task: workingTask})
			if startedCh != nil {
				select {
				case <-startedCh:
				default:
					close(startedCh)
				}
			}
			select {
			case <-holdCh:
			case <-r.Context().Done():
			}
			m.Mu.Lock()
			canceled := m.CanceledTasks[tid]
			state := "TASK_STATE_COMPLETED"
			if canceled {
				state = "TASK_STATE_CANCELED"
			}
			doneTask := &kagent.A2ATask{
				ID:        tid,
				ContextID: ctxID,
				Status:    kagent.A2ATaskStatus{State: state},
			}
			m.Tasks[tid] = doneTask
			m.Mu.Unlock()
			WriteSSEFrame(w, fl, kagent.A2AUpdate{Task: doneTask})
			return
		}

		// Standard interactive turn: stream live delta + usage + context occupancy + final answer!
		m.taskSeq++
		tid := fmt.Sprintf("task-turn-%d", m.taskSeq)
		m.Mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		WriteSSEFrame(w, fl, kagent.A2AUpdate{
			StatusUpdate: &kagent.A2AStatusUpdate{
				TaskID:    tid,
				ContextID: ctxID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
			},
		})
		WriteSSEFrame(w, fl, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID:    tid,
				ContextID: ctxID,
				Append:    true,
				Artifact: kagent.A2AArtifact{
					ArtifactID: "stream-1",
					Parts:      []kagent.A2APart{{Text: "Hello "}},
				},
			},
		})
		WriteSSEFrame(w, fl, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID:    tid,
				ContextID: ctxID,
				Append:    true,
				Artifact: kagent.A2AArtifact{
					ArtifactID: "stream-1",
					Parts:      []kagent.A2APart{{Text: "from kagent!"}},
				},
			},
		})
		doneTask := &kagent.A2ATask{
			ID:        tid,
			ContextID: ctxID,
			Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
			Artifacts: []kagent.A2AArtifact{{
				ArtifactID: "final-1",
				Parts:      []kagent.A2APart{{Text: "Hello from kagent!"}},
			}},
			Metadata: map[string]any{
				kagent.ExtUsage: map[string]any{
					"inputTokens":  320,
					"outputTokens": 180,
					"model":        "claude-sonnet-4",
				},
				kagent.ExtContextOccupancy: map[string]any{
					"occupied_tokens": 14500,
					"context_limit":   200000,
					"session_id":      ctxID,
					"model":           "claude-sonnet-4",
				},
			},
		}
		m.Mu.Lock()
		m.Tasks[tid] = doneTask
		m.Mu.Unlock()
		WriteSSEFrame(w, fl, kagent.A2AUpdate{Task: doneTask})

	case "CancelTask", "tasks/cancel":
		var p struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rpc.Params, &p)
		m.Mu.Lock()
		m.CanceledTasks[p.ID] = true
		if ch, ok := m.cancelChans[p.ID]; ok {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
		if m.HoldBlock != nil {
			select {
			case <-m.HoldBlock:
			default:
				close(m.HoldBlock)
			}
		}
		task := m.Tasks[p.ID]
		if task != nil {
			cp := *task
			cp.Status.State = "TASK_STATE_CANCELED"
			m.Tasks[p.ID] = &cp
			task = &cp
		}
		m.Mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result":  task,
		})

	case "GetTask", "tasks/get":
		var p struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rpc.Params, &p)
		m.Mu.Lock()
		task := m.Tasks[p.ID]
		m.Mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result":  task,
		})

	default:
		http.Error(w, "unknown rpc method "+rpc.Method, http.StatusBadRequest)
	}
}

func StreamSSE(w http.ResponseWriter, update kagent.A2AUpdate) {
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	WriteSSEFrame(w, fl, update)
}

func WriteSSEFrame(w http.ResponseWriter, fl http.Flusher, update kagent.A2AUpdate) {
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "result": update})
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
	if fl != nil {
		fl.Flush()
	}
}

// newMockMCPServer serves an upstream MCP JSON-RPC 2.0 endpoint used both as
// the Gateway MCP (for Apps data functions) and as a Personal MCP upstream.
func NewMockMCPServer() (*httptest.Server, *int) {
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      any             `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]string{"name": "mock-mcp", "version": "1.0.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "crm_list_deals",
							"description": "List CRM deals by stage",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"stage": map[string]any{"type": "string"},
								},
							},
							"annotations": map[string]any{
								"guildClass":   "read",
								"readOnlyHint": true,
							},
						},
						{
							"name":        "crm_update_deal",
							"description": "Update a CRM deal status",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"deal_id": map[string]any{"type": "string"},
									"stage":   map[string]any{"type": "string"},
								},
							},
							"annotations": map[string]any{
								"guildClass": "write",
							},
						},
						{
							"name":        "echo_note",
							"description": "Echo a note from personal MCP",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"note": map[string]any{"type": "string"},
								},
							},
							"annotations": map[string]any{
								"readOnlyHint": true,
							},
						},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			mu.Lock()
			calls++
			c := calls
			mu.Unlock()
			out, _ := json.Marshal(map[string]any{
				"tool":       p.Name,
				"arguments":  p.Arguments,
				"call_count": c,
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": string(out)},
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32601, "message": "method not found"},
			})
		}
	}))
	return srv, &calls
}

func MakeTestActorJWT(audience, sessionID, namespace, agent string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	claimsBytes, _ := json.Marshal(map[string]any{
		"aud":        []string{audience},
		"session_id": sessionID,
		"namespace":  namespace,
		"agent":      agent,
	})
	payload := base64.RawURLEncoding.EncodeToString(claimsBytes)
	return hdr + "." + payload + ".sig"
}

func CallMCPJSONRPC(t *testing.T, url, bearer, method string, params any) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s (%s): %v", url, method, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s (%s): status=%d body=%s", url, method, resp.StatusCode, string(raw))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode MCP response (%s): %v raw=%s", method, err, string(raw))
	}
	return out
}

func WaitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

