package agentloop

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func makeTurnPair(idx int, chars int) []ModelMessage {
	body := strings.Repeat(fmt.Sprintf("turn-%d ", idx), max(1, chars/8))
	return []ModelMessage{
		{Role: "user", Text: fmt.Sprintf("Request %d: %s", idx, body)},
		{Role: "assistant", Text: fmt.Sprintf("Response %d: %s", idx, body)},
	}
}

func TestAPECProgressiveChunkPlanning(t *testing.T) {
	// 100k context window:
	// - tail budget = 16k
	// - chunk span = 12k
	// - 70% swap = 70k (compactable span = 54k => 3 to 5 chunks)
	const limit int64 = 100_000

	var history []ModelMessage
	for i := 0; i < 20; i++ {
		// Each pair is ~4k tokens (16k chars across user+assistant).
		history = append(history, makeTurnPair(i, 8_000)...)
	}

	total := EstimateHistoryTokens(history)
	if total < 70_000 {
		t.Fatalf("expected >= 70k tokens for test history, got %d", total)
	}
	if !ShouldStartAPECBackground(ContextOccupancy{ContextLimit: limit}, history) {
		t.Fatal("expected ShouldStartAPECBackground to be true")
	}
	if !ShouldSwapAPECHead(ContextOccupancy{ContextLimit: limit}, history) {
		t.Fatal("expected ShouldSwapAPECHead to be true at >=70%")
	}

	covered := 0
	var plans []APECPlan
	for {
		plan, ok := PlanAPECChunk(history, covered, limit)
		if !ok {
			break
		}
		if plan.StartIdx != covered {
			t.Fatalf("expected plan.StartIdx=%d, got %d", covered, plan.StartIdx)
		}
		if plan.EndIdx <= plan.StartIdx {
			t.Fatalf("invalid plan range %d..%d", plan.StartIdx, plan.EndIdx)
		}
		if !isSafeCompactionCut(history, plan.EndIdx) {
			t.Fatalf("plan cut %d is not a safe user boundary", plan.EndIdx)
		}
		plans = append(plans, plan)
		covered = plan.EndIdx
	}

	if len(plans) < 3 || len(plans) > 6 {
		t.Fatalf("expected 3-6 progressive chunks filling to 70%%, got %d", len(plans))
	}

	// Remaining tail must still respect >= 16% budget.
	tailTokens := EstimateHistoryTokens(history[covered:])
	if tailTokens < APECTailBudgetTokens(limit) {
		t.Fatalf("remaining tail %d tokens dropped below protected tail budget %d", tailTokens, APECTailBudgetTokens(limit))
	}
}

func TestAPECAssemblePreservesStablePrefix(t *testing.T) {
	c1 := APECChunk{Index: 1, StartSeq: 1, EndSeq: 10, Summary: "Chunk one decisions", SummaryTokens: 50}
	c2 := APECChunk{Index: 2, StartSeq: 11, EndSeq: 20, Summary: "Chunk two results", SummaryTokens: 50}
	c3 := APECChunk{Index: 3, StartSeq: 21, EndSeq: 30, Summary: "Chunk three fixes", SummaryTokens: 50}
	tail := []ModelMessage{{Role: "user", Text: "latest prompt"}}

	before := AssembleAPECMessages([]APECChunk{c1, c2}, 0, tail)
	after := AssembleAPECMessages([]APECChunk{c1, c2, c3}, 0, tail)

	// Chunks 1 and 2 (4 messages: user+ack, user+ack) must be byte-for-byte identical.
	for i := 0; i < 4; i++ {
		if before[i].Role != after[i].Role || before[i].Text != after[i].Text {
			t.Fatalf("prefix diverged at index %d: %+v vs %+v", i, before[i], after[i])
		}
	}

	// StripAPECPrefix must recover the exact tail.
	stripped := StripAPECPrefix(after)
	if len(stripped) != 1 || stripped[0].Text != "latest prompt" {
		t.Fatalf("StripAPECPrefix returned %+v, want [latest prompt]", stripped)
	}
}

func TestAPECSelectChunksToArchive(t *testing.T) {
	const limit int64 = 100_000
	// Max chunk prefix = 28% = 28k tokens.
	// 10 chunks * 4k tokens = 40k > 28k => should archive oldest chunks in a batch down to <= 60% of 28k (16.8k).
	chunks := make([]APECChunk, 10)
	for i := range chunks {
		chunks[i] = APECChunk{Index: i + 1, Summary: "summary", SummaryTokens: 4_000}
	}
	n := SelectChunksToArchive(chunks, limit)
	if n < 5 || n >= len(chunks) {
		t.Fatalf("expected 5..9 chunks archived, got %d", n)
	}
}

func TestSummarizeAPECChunk(t *testing.T) {
	seg := makeTurnPair(1, 400)
	chunk, usage, err := SummarizeAPECChunk(context.Background(), APECChunkRequest{
		ChunkIndex: 1,
		StartSeq:   1,
		EndSeq:     2,
		Segment:    seg,
		Step:       LLMStepRequest{Model: "test-model"},
	}, func(ctx context.Context, req LLMStepRequest) (LLMStepResult, error) {
		if len(req.Tools) != 0 {
			t.Fatalf("expected tools to be nil during chunk summarization")
		}
		return LLMStepResult{
			Text:  "- Decision: use APEC\n- File: server/pkg/agentloop/apec.go",
			Model: "test-model",
			Usage: Usage{InputTokens: 200, OutputTokens: 40},
		}, nil
	})
	if err != nil {
		t.Fatalf("SummarizeAPECChunk error: %v", err)
	}
	if chunk.Index != 1 || chunk.StartSeq != 1 || chunk.EndSeq != 2 || chunk.CoveredMsgs != 2 {
		t.Fatalf("unexpected chunk metadata: %+v", chunk)
	}
	if usage.InputTokens != 200 || usage.OutputTokens != 40 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
}
