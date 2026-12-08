package main

import (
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
