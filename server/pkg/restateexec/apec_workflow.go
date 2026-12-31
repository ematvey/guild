package restateexec

import (
	"context"
	"errors"
	"fmt"

	"github.com/restatedev/sdk-go"
	"guild.dev/server/pkg/agentloop"
)

const apecService = "APECCompactionWorkflow"

// APECStore persists immutable append-only APEC chunks and supports
// long-horizon chunk archiving (never merging summaries).
type APECStore interface {
	SaveAPECChunk(ctx context.Context, orgID, chatID string, chunk agentloop.APECChunk) (agentloop.APECChunk, error)
	ListAPECChunks(ctx context.Context, chatID string) (active []agentloop.APECChunk, archivedCount int, err error)
	ArchiveAPECChunks(ctx context.Context, chatID string, chunkIndices []int) error
}

// APECCheckpointStore persists the mounted APEC prefix and evicted raw-message
// boundary so cold hydration restores only mounted chunks and the uncovered tail.
type APECCheckpointStore interface {
	SaveAPECCheckpoint(ctx context.Context, chatID, turnID string, cp APECCheckpoint) error
	ClearAPECCheckpoint(ctx context.Context, chatID string) error
}

// APECBackgroundRequest schedules one off-critical-path immutable chunk compaction.
type APECBackgroundRequest struct {
	Turn       SubmitRequest            `json:"turn"`
	ChunkIndex int                      `json:"chunk_index"`
	Generation int64                    `json:"generation,omitempty"`
	StartSeq   int64                    `json:"start_seq"`
	EndSeq     int64                    `json:"end_seq"`
	Segment    []agentloop.ModelMessage `json:"segment"`
	Model      string                   `json:"model"`
	Protocol   agentloop.LLMProtocol    `json:"protocol"`
}

// APECBackgroundTrigger is sent from TurnWorkflow to ChatSession after a step
// when the thread crosses ~30% context utilization.
type APECBackgroundTrigger struct {
	Turn         SubmitRequest            `json:"turn"`
	Messages     []agentloop.ModelMessage `json:"messages"`
	ContextLimit int64                    `json:"context_limit"`
	Model        string                   `json:"model"`
	Protocol     agentloop.LLMProtocol    `json:"protocol"`
}

// APECSwapRequest asks ChatSession to atomically mount ready APEC chunks onto
// the stable prefix when the active thread reaches ~70% context utilization.
type APECSwapRequest struct {
	Messages     []agentloop.ModelMessage `json:"messages"`
	ContextLimit int64                    `json:"context_limit"`
}

// APECSwapResult returns the swapped prompt history (with [Chunks 1..K] intact).
type APECSwapResult struct {
	Swapped       bool                     `json:"swapped"`
	Messages      []agentloop.ModelMessage `json:"messages,omitempty"`
	TokensAfter   int64                    `json:"tokens_after,omitempty"`
	ArchivedCount int                      `json:"archived_count,omitempty"`
}

// PassiveEventInput appends a wake:false FYI event to a persistent thread's
// history without triggering a new Turn.
type PassiveEventInput struct {
	ID      string `json:"id"`
	Source  string `json:"source,omitempty"`
	Content string `json:"content"`
}

// APECCompactionWorkflow runs progressive background chunk summarization off the
// critical turn path, persists the immutable chunk, registers it on ChatSession,
// and optionally feeds the async Space Curator.
type APECCompactionWorkflow struct{ deps Deps }

func (w *APECCompactionWorkflow) Run(ctx restate.WorkflowContext, in APECBackgroundRequest) (agentloop.APECChunk, error) {
	if w.deps.LLM == nil {
		return agentloop.APECChunk{}, badRequest("model gateway is unavailable", 503)
	}
	if len(in.Segment) == 0 {
		return agentloop.APECChunk{}, nil
	}
	chunk, err := restate.Run(ctx, func(rc restate.RunContext) (agentloop.APECChunk, error) {
		settings, err := w.deps.Store.Settings(rc, in.Turn)
		if err != nil {
			return agentloop.APECChunk{}, err
		}
		model := in.Model
		if model == "" {
			model = settings.Model
		}
		protocol := in.Protocol
		if protocol == "" {
			protocol = settings.Protocol
		}
		req := agentloop.APECChunkRequest{
			ChunkIndex: in.ChunkIndex,
			StartSeq:   in.StartSeq,
			EndSeq:     in.EndSeq,
			Segment:    in.Segment,
			Step: agentloop.LLMStepRequest{
				ChatID:   in.Turn.ChatID,
				TurnID:   in.Turn.MessageID,
				Model:    model,
				Protocol: protocol,
			},
		}
		res, _, err := agentloop.SummarizeAPECChunk(rc, req, func(c context.Context, callStep agentloop.LLMStepRequest) (agentloop.LLMStepResult, error) {
			auth, authErr := w.deps.auth(c, in.Turn, settings)
			if authErr != nil {
				return agentloop.LLMStepResult{}, authErr
			}
			return w.deps.llm(in.Turn).Step(c, callStep, auth, nil, nil)
		})
		if errors.Is(err, agentloop.ErrEmptyCompactionSummary) || errors.Is(err, agentloop.ErrTruncatedCompactionSummary) {
			return res, restate.ToTerminalError(err)
		}
		return res, terminal(err)
	}, restate.WithName(fmt.Sprintf("apec-summarize-chunk-%d", in.ChunkIndex)), restate.WithMaxRetryAttempts(3))
	if err != nil {
		restate.ObjectSend(ctx, chatService, in.Turn.ChatID, "FailAPECChunk").Send(APECChunkFailure{
			Generation: in.Generation,
			ChunkIndex: in.ChunkIndex,
			StartIdx:   int(in.StartSeq - 1),
			EndIdx:     int(in.EndSeq),
		})
		return agentloop.APECChunk{}, err
	}

	if store, ok := w.deps.Store.(APECStore); ok {
		saved, saveErr := restate.Run(ctx, func(rc restate.RunContext) (agentloop.APECChunk, error) {
			return store.SaveAPECChunk(rc, in.Turn.OrgID, in.Turn.ChatID, chunk)
		}, restate.WithName(fmt.Sprintf("apec-save-chunk-%d", in.ChunkIndex)), restate.WithMaxRetryAttempts(3))
		if saveErr != nil {
			restate.ObjectSend(ctx, chatService, in.Turn.ChatID, "FailAPECChunk").Send(APECChunkFailure{
				Generation: in.Generation,
				ChunkIndex: in.ChunkIndex,
				StartIdx:   int(in.StartSeq - 1),
				EndIdx:     int(in.EndSeq),
			})
			return agentloop.APECChunk{}, saveErr
		}
		chunk = saved
	}

	chunk.Generation = in.Generation
	restate.ObjectSend(ctx, chatService, in.Turn.ChatID, "RegisterAPECChunk").Send(chunk)
	return chunk, nil
}
