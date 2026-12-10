package telemetry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	scopeName         = "guild.genai"
	serviceName       = "guild"
	maxQueuedSpans    = 256
	maxConcurrentPost = 8
)

// SpanInput captures a completed Run or operation span to export over OTLP/HTTP JSON.
type SpanInput struct {
	TraceID         string
	SpanID          string
	ParentSpanID    string
	Name            string
	OrgID           string
	UserID          string
	UserEmail       string
	TeamID          string
	AgentID         string
	AgentName       string
	SessionID       string
	ThreadID        string
	KagentTaskID    string
	KagentSessionID string
	RoutineID       string
	Trigger         string
	Status          string
	Failed          bool
	Input           string
	Output          string
	ApprovalsOK     int
	ApprovalsDenied int
	StartedAt       time.Time
	FinishedAt      time.Time
}

// Emitter asynchronously exports OTLP/HTTP JSON spans under the guild.genai scope.
type Emitter struct {
	endpoint         string
	tracePayloads    bool
	includeUserEmail bool
	httpClient       *http.Client
	logger           *slog.Logger

	mu     sync.RWMutex
	closed bool
	queue  chan []byte
	wg     sync.WaitGroup
	once   sync.Once
}

// NewEmitter constructs an always-on OTLP trace emitter. When endpoint is empty,
// RecordSpan is a fast no-op.
func NewEmitter(endpoint string, tracePayloads, includeUserEmail bool, logger *slog.Logger) *Emitter {
	if logger == nil {
		logger = slog.Default()
	}
	e := &Emitter{
		endpoint:         endpoint,
		tracePayloads:    tracePayloads,
		includeUserEmail: includeUserEmail,
		httpClient: &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		logger: logger,
		queue:  make(chan []byte, maxQueuedSpans),
	}
	if endpoint != "" {
		for i := 0; i < maxConcurrentPost; i++ {
			e.wg.Add(1)
			go e.worker()
		}
	}
	return e
}

// Enabled reports whether an OTLP endpoint is configured.
func (e *Emitter) Enabled() bool {
	return e != nil && e.endpoint != ""
}

// RunTraceparent derives a deterministic W3C traceparent header for a Run.
func (e *Emitter) RunTraceparent(rootID, runID string) string {
	if !e.Enabled() {
		return ""
	}
	if rootID == "" {
		rootID = runID
	}
	return "00-" + otlpID(rootID, 32) + "-" + otlpID(runID, 16) + "-01"
}

// RecordSpan encodes and queues a span for OTLP/HTTP JSON export.
func (e *Emitter) RecordSpan(in SpanInput) {
	if !e.Enabled() {
		return
	}
	if in.Name == "" {
		in.Name = "invoke_agent"
	}
	if in.SpanID == "" {
		in.SpanID = in.TraceID
	}
	if in.FinishedAt.IsZero() {
		in.FinishedAt = time.Now().UTC()
	}

	attrs := make([]otlpKV, 0, 20)
	addStr := func(k, v string) {
		if v != "" {
			attrs = append(attrs, otlpKV{Key: k, Value: otlpVal{StringValue: &v}})
		}
	}
	addInt := func(k string, v int) {
		if v > 0 {
			s := strconv.Itoa(v)
			attrs = append(attrs, otlpKV{Key: k, Value: otlpVal{IntValue: &s}})
		}
	}

	addStr("gen_ai.operation.name", in.Name)
	addStr("gen_ai.agent.id", in.AgentID)
	addStr("gen_ai.agent.name", in.AgentName)
	addStr("gen_ai.conversation.id", in.SessionID)
	if e.tracePayloads {
		addStr("gen_ai.input.messages", in.Input)
		addStr("gen_ai.output.messages", in.Output)
	}
	addStr("guild.org.id", in.OrgID)
	addStr("guild.team.id", in.TeamID)
	addStr("user.id", in.UserID)
	if e.includeUserEmail {
		addStr("user.email", in.UserEmail)
	}
	addStr("guild.run.id", in.TraceID)
	addStr("guild.thread.id", in.ThreadID)
	addStr("a2a.task.id", in.KagentTaskID)
	addStr("guild.kagent.session.id", in.KagentSessionID)
	addStr("guild.routine.id", in.RoutineID)
	addStr("guild.run.trigger", in.Trigger)
	addStr("guild.run.status", in.Status)
	addInt("guild.approvals.approved", in.ApprovalsOK)
	addInt("guild.approvals.denied", in.ApprovalsDenied)
	if in.Failed {
		addStr("error.type", "operation_failed")
	}

	statusCode := 0
	if in.Failed {
		statusCode = 2
	}
	parentID := ""
	if in.ParentSpanID != "" {
		parentID = otlpID(in.ParentSpanID, 16)
	}
	svc := serviceName
	payload := otlpExportRequest{
		ResourceSpans: []otlpResourceSpan{{
			Resource: otlpResource{
				Attributes: []otlpKV{{Key: "service.name", Value: otlpVal{StringValue: &svc}}},
			},
			ScopeSpans: []otlpScopeSpan{{
				Scope: otlpScope{Name: scopeName},
				Spans: []otlpSpan{{
					TraceID:           otlpID(in.TraceID, 32),
					SpanID:            otlpID(in.SpanID, 16),
					ParentSpanID:      parentID,
					Name:              in.Name,
					Kind:              1,
					StartTimeUnixNano: strconv.FormatInt(in.StartedAt.UnixNano(), 10),
					EndTimeUnixNano:   strconv.FormatInt(in.FinishedAt.UnixNano(), 10),
					Attributes:        attrs,
					Status:            otlpStatus{Code: statusCode},
				}},
			}},
		}},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	e.mu.RLock()
	if !e.closed {
		select {
		case e.queue <- raw:
		default:
			e.logger.Warn("OTLP trace export queue full")
		}
	}
	e.mu.RUnlock()
}

// Drain flushes pending spans until completion or ctx deadline.
func (e *Emitter) Drain(ctx context.Context) {
	if !e.Enabled() {
		return
	}
	e.once.Do(func() {
		e.mu.Lock()
		e.closed = true
		close(e.queue)
		e.mu.Unlock()
	})
	done := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (e *Emitter) worker() {
	defer e.wg.Done()
	for body := range e.queue {
		req, err := http.NewRequest(http.MethodPost, e.endpoint, bytes.NewReader(body))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := e.httpClient.Do(req)
		if err != nil {
			e.logger.Warn("OTLP trace export failed", "err", err)
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			e.logger.Warn("OTLP trace export returned non-2xx", "status", resp.StatusCode)
		}
	}
}

func otlpID(value string, hexLen int) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:hexLen]
}

type otlpExportRequest struct {
	ResourceSpans []otlpResourceSpan `json:"resourceSpans"`
}

type otlpResourceSpan struct {
	Resource   otlpResource    `json:"resource"`
	ScopeSpans []otlpScopeSpan `json:"scopeSpans"`
}

type otlpResource struct {
	Attributes []otlpKV `json:"attributes"`
}

type otlpScopeSpan struct {
	Scope otlpScope  `json:"scope"`
	Spans []otlpSpan `json:"spans"`
}

type otlpScope struct {
	Name string `json:"name"`
}

type otlpSpan struct {
	TraceID           string     `json:"traceId"`
	SpanID            string     `json:"spanId"`
	ParentSpanID      string     `json:"parentSpanId,omitempty"`
	Name              string     `json:"name"`
	Kind              int        `json:"kind"`
	StartTimeUnixNano string     `json:"startTimeUnixNano"`
	EndTimeUnixNano   string     `json:"endTimeUnixNano"`
	Attributes        []otlpKV   `json:"attributes"`
	Status            otlpStatus `json:"status"`
}

type otlpStatus struct {
	Code int `json:"code"`
}

type otlpKV struct {
	Key   string  `json:"key"`
	Value otlpVal `json:"value"`
}

type otlpVal struct {
	StringValue *string `json:"stringValue,omitempty"`
	IntValue    *string `json:"intValue,omitempty"`
}
