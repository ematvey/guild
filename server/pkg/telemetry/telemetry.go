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
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	scopeName            = "guild.genai"
	serviceName          = "guild"
	maxQueuedSpans       = 256
	maxConcurrentPost    = 8
	maxTracePayloadBytes = 64 << 10
)

// SpanInput captures a completed Run or operation span to export over OTLP/HTTP JSON.
type SpanInput struct {
	TraceID            string
	SpanID             string
	ParentSpanID       string
	RunID              string
	OperationName      string
	Name               string
	OrgID              string
	UserID             string
	UserEmail          string
	TeamID             string
	AgentID            string
	AgentName          string
	SessionID          string
	ThreadID           string
	KagentTaskID       string
	KagentSessionID    string
	RoutineID          string
	Trigger            string
	RootExecutionRole  string
	RootTrigger        string
	Status             string
	Failed             bool
	ErrorMessage       string
	Input              string
	Output             string
	RequestModel       string
	ResponseModel      string
	InputTokens        int64
	OutputTokens       int64
	CacheReadTokens    int64
	CacheWriteTokens   int64
	CostUSD            float64
	SystemInstructions string
	ToolDefinitions    string
	LangfuseInput      string
	LangfuseOutput     string
	ToolName           string
	ToolCallID         string
	ToolExecutor       string
	ToolArguments      string
	ToolResult         string
	ApprovalsOK        int
	ApprovalsDenied    int
	StartedAt          time.Time
	FinishedAt         time.Time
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

// TracePayloads reports whether payload content tracing is enabled on this emitter.
func (e *Emitter) TracePayloads() bool {
	return e != nil && e.tracePayloads
}

// Traceparent derives a deterministic W3C traceparent header from logical root and span IDs.
func Traceparent(rootID, spanID string) string {
	if rootID == "" {
		rootID = spanID
	}
	if spanID == "" {
		spanID = rootID
	}
	if rootID == "" {
		return ""
	}
	return "00-" + otlpID(rootID, 32) + "-" + otlpID(spanID, 16) + "-01"
}

// RunTraceparent derives a deterministic W3C traceparent header for a Run.
func (e *Emitter) RunTraceparent(rootID, runID string) string {
	if !e.Enabled() {
		return ""
	}
	return Traceparent(rootID, runID)
}

// RecordSpan encodes and queues a span for OTLP/HTTP JSON export.
func (e *Emitter) RecordSpan(in SpanInput) {
	if !e.Enabled() {
		return
	}
	op := in.OperationName
	if op == "" {
		if in.Name != "" {
			op = in.Name
		} else {
			op = "invoke_agent"
		}
	}
	if in.Name == "" {
		switch {
		case op == "chat" && in.RequestModel != "":
			in.Name = "chat " + in.RequestModel
		case op == "execute_tool" && in.ToolName != "":
			in.Name = "execute_tool " + in.ToolName
		default:
			in.Name = op
		}
	}
	if in.SpanID == "" {
		in.SpanID = in.TraceID
	}
	runID := in.RunID
	if runID == "" {
		runID = in.TraceID
	}
	if in.FinishedAt.IsZero() {
		in.FinishedAt = time.Now().UTC()
	}
	if in.StartedAt.IsZero() {
		in.StartedAt = in.FinishedAt
	}

	attrs := make([]otlpKV, 0, 32)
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
	addInt64 := func(k string, v int64) {
		if v > 0 {
			s := strconv.FormatInt(v, 10)
			attrs = append(attrs, otlpKV{Key: k, Value: otlpVal{IntValue: &s}})
		}
	}
	addFloat := func(k string, v float64) {
		if v > 0 {
			val := v
			attrs = append(attrs, otlpKV{Key: k, Value: otlpVal{DoubleValue: &val}})
		}
	}

	addStr("gen_ai.operation.name", op)
	addStr("gen_ai.agent.id", in.AgentID)
	addStr("gen_ai.agent.name", in.AgentName)
	addStr("gen_ai.conversation.id", in.SessionID)
	addStr("gen_ai.request.model", in.RequestModel)
	addStr("gen_ai.response.model", in.ResponseModel)
	addInt64("gen_ai.usage.input_tokens", in.InputTokens)
	addInt64("gen_ai.usage.output_tokens", in.OutputTokens)
	addInt64("gen_ai.usage.cache_read.input_tokens", in.CacheReadTokens)
	addInt64("gen_ai.usage.cache_creation.input_tokens", in.CacheWriteTokens)
	addFloat("guild.model.cost_usd", in.CostUSD)
	addStr("gen_ai.tool.name", in.ToolName)
	addStr("gen_ai.tool.call.id", in.ToolCallID)
	addStr("guild.tool.executor", in.ToolExecutor)
	if e.tracePayloads {
		if op == "invoke_agent" {
			addStr("gen_ai.input.messages", formatTurnMessageJSON("user", in.Input, maxTracePayloadBytes))
			addStr("gen_ai.output.messages", formatTurnMessageJSON("assistant", in.Output, maxTracePayloadBytes))
		} else {
			addStr("gen_ai.input.messages", boundUTF8(in.Input, maxTracePayloadBytes))
			addStr("gen_ai.output.messages", boundUTF8(in.Output, maxTracePayloadBytes))
		}
		addStr("gen_ai.system_instructions", boundUTF8(in.SystemInstructions, maxTracePayloadBytes))
		addStr("gen_ai.tool.definitions", boundUTF8(in.ToolDefinitions, maxTracePayloadBytes))
		addStr("langfuse.observation.input", boundUTF8(in.LangfuseInput, maxTracePayloadBytes))
		addStr("langfuse.observation.output", boundUTF8(in.LangfuseOutput, maxTracePayloadBytes))
		addStr("gen_ai.tool.call.arguments", boundUTF8(in.ToolArguments, maxTracePayloadBytes))
		addStr("gen_ai.tool.call.result", boundUTF8(in.ToolResult, maxTracePayloadBytes))
	}
	addStr("guild.org.id", in.OrgID)
	addStr("guild.team.id", in.TeamID)
	addStr("user.id", in.UserID)
	if e.includeUserEmail {
		addStr("user.email", in.UserEmail)
	}
	addStr("guild.run.id", runID)
	addStr("guild.thread.id", in.ThreadID)
	addStr("a2a.task.id", in.KagentTaskID)
	addStr("guild.kagent.session.id", in.KagentSessionID)
	addStr("guild.routine.id", in.RoutineID)
	addStr("guild.run.trigger", in.Trigger)
	addStr("guild.root_run.execution_role", in.RootExecutionRole)
	addStr("guild.root_run.trigger", in.RootTrigger)
	addStr("guild.run.status", in.Status)
	addInt("guild.approvals.approved", in.ApprovalsOK)
	addInt("guild.approvals.denied", in.ApprovalsDenied)
	if in.Failed {
		addStr("error.type", "operation_failed")
	}

	status := otlpStatus{Code: 0}
	if in.Failed {
		status.Code = 2
		status.Message = boundUTF8(in.ErrorMessage, 512)
	}
	kind := 1
	if op == "chat" {
		kind = 3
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
					Kind:              kind,
					StartTimeUnixNano: strconv.FormatInt(in.StartedAt.UnixNano(), 10),
					EndTimeUnixNano:   strconv.FormatInt(in.FinishedAt.UnixNano(), 10),
					Attributes:        attrs,
					Status:            status,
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

type turnTraceMessage struct {
	Role  string          `json:"role"`
	Parts []turnTracePart `json:"parts"`
}

type turnTracePart struct {
	Type    string `json:"type"`
	Content string `json:"content"`
}

func formatTurnMessageJSON(role, raw string, limit int) string {
	if raw == "" || limit <= 0 {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "[") && json.Valid([]byte(trimmed)) && len(trimmed) <= limit {
		return trimmed
	}
	text := raw
	for {
		encoded, err := json.Marshal([]turnTraceMessage{{
			Role:  role,
			Parts: []turnTracePart{{Type: "text", Content: text}},
		}})
		if err != nil {
			return ""
		}
		if len(encoded) <= limit {
			return string(encoded)
		}
		excess := len(encoded) - limit
		if excess < 64 {
			excess = 64
		}
		if len(text) <= excess {
			return ""
		}
		text = boundUTF8(text, len(text)-excess)
	}
}

func boundUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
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
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
}

type otlpKV struct {
	Key   string  `json:"key"`
	Value otlpVal `json:"value"`
}

type otlpVal struct {
	StringValue *string  `json:"stringValue,omitempty"`
	IntValue    *string  `json:"intValue,omitempty"`
	DoubleValue *float64 `json:"doubleValue,omitempty"`
}
