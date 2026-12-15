package main

import (
	"bytes"
	"compress/gzip"
	"go.opentelemetry.io/otel"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestPrimeChatTraceKeepsMessagesAndStreamingToolName(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = provider.Shutdown(t.Context()) })
	_, span := provider.Tracer("prime-test").Start(t.Context(), "model")
	input := `{"model":"fixture","messages":[{"role":"system","content":"` + strings.Repeat("x", 2048) + `"},{"role":"user","content":"fixture question"}]}`
	traceChatInput(span, []byte(input), 512)
	stream := `data: {"choices":[{"delta":{"content":"hello ", "tool_calls":[{"index":0,"id":"first","function":{"name":"fixture_tool","arguments":"{"}}]}}]}
data: {"choices":[{"delta":{"content":"world", "tool_calls":[{"index":0,"function":{"name":"","arguments":"}"}}]}}]}
data: {"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7}}
data: [DONE]
`
	traceChatOutput(span, []byte(stream), 512)
	span.End()
	observations := exporter.GetSpans()
	if len(observations) != 1 {
		t.Fatalf("got %d spans", len(observations))
	}
	attributes := map[string]string{}
	for _, attr := range observations[0].Attributes {
		attributes[string(attr.Key)] = attr.Value.Emit()
	}
	if got := attributes["langfuse.observation.input"]; !strings.Contains(got, "fixture question") || strings.Contains(got, strings.Repeat("x", 100)) {
		t.Fatalf("input did not preserve the recent message within the limit: %s", got)
	}
	if got := attributes["langfuse.observation.output"]; !strings.Contains(got, "hello world") || !strings.Contains(got, "fixture_tool") {
		t.Fatalf("missing streamed output or tool name: %s", got)
	}
	if attributes["gen_ai.usage.input_tokens"] != "11" || attributes["gen_ai.usage.output_tokens"] != "7" {
		t.Fatal("missing reported token usage")
	}
}

func TestPrimeChatTraceHandlesCompressedResponse(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(t.Context()) })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept-Encoding"); got != "identity" {
			t.Errorf("Accept-Encoding = %q", got)
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "text/event-stream")
		writer := gzip.NewWriter(w)
		_, _ = io.WriteString(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"compressed fixture reply\"}}]}\n\ndata: [DONE]\n\n")
		_ = writer.Close()
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"fixture"}`))
	request.Header.Set("Accept-Encoding", "gzip, br")
	response := httptest.NewRecorder()
	traceChatRequest(response, request, httputil.NewSingleHostReverseProxy(target), 8192, nil)
	if response.Header().Get("Content-Encoding") != "gzip" || !bytes.Contains(decodeChatCapture(response.Body.Bytes(), 8192), []byte("compressed fixture reply")) {
		t.Fatal("proxy did not preserve compressed upstream bytes")
	}
	for _, span := range exporter.GetSpans() {
		for _, attr := range span.Attributes {
			if string(attr.Key) == "langfuse.observation.output" && strings.Contains(attr.Value.AsString(), "compressed fixture reply") {
				return
			}
		}
	}
	t.Fatal("missing decoded reply in the model span")
}

func TestPrimeFinalReplyFillsMissingModelOutput(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = provider.Shutdown(t.Context()) })
	_, span := provider.Tracer("prime-test").Start(t.Context(), "chat")
	turn := &modelTurn{}
	turn.awaitModelOutput(span, 8192)
	turn.finishModel("final Prime reply", 8192)
	turn.finishModel("duplicate", 8192)
	rows := exporter.GetSpans()
	if len(rows) != 1 {
		t.Fatalf("got %d spans", len(rows))
	}
	for _, attr := range rows[0].Attributes {
		if string(attr.Key) == "langfuse.observation.output" && strings.Contains(attr.Value.AsString(), "final Prime reply") {
			return
		}
	}
	t.Fatal("final reply was not captured")
}
