package agentloop

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// BatchingLivePublisher batches the deltas for one step attempt. Call Flush
// before leaving the attempt and Snapshot after the downstream transport reconnects.
type BatchingLivePublisher struct {
	mu                  sync.Mutex
	sink                LivePublisher
	interval            time.Duration
	timer               *time.Timer
	generation          uint64
	frame               LiveChunk
	seq                 uint64
	phase               string
	pending             []LiveChunk
	accumulatedText     strings.Builder
	accumulatedThinking strings.Builder
}

func NewBatchingLivePublisher(sink LivePublisher, interval time.Duration) *BatchingLivePublisher {
	if sink == nil {
		sink = NoopLivePublisher{}
	}
	if interval <= 0 {
		interval = 40 * time.Millisecond
	}
	return &BatchingLivePublisher{sink: sink, interval: interval}
}

func (p *BatchingLivePublisher) Publish(ctx context.Context, chunk LiveChunk) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch chunk.Kind {
	case LiveReset:
		p.cancelTimer()
		p.pending = nil
		p.accumulatedText.Reset()
		p.accumulatedThinking.Reset()
		p.seq = 0
		p.phase = chunk.Phase
		p.frame = LiveChunk{ChatID: chunk.ChatID, TurnID: chunk.TurnID, Step: chunk.Step}
	case LivePhase:
		p.phase = chunk.Phase
		if p.frame.ChatID == "" {
			p.frame.ChatID = chunk.ChatID
		}
		if p.frame.TurnID == "" {
			p.frame.TurnID = chunk.TurnID
		}
		if chunk.Step > 0 {
			p.frame.Step = chunk.Step
		}
		return errors.Join(p.flush(ctx), p.send(ctx, chunk))
	case LiveDelta, LiveThinkingDelta:
		p.accumulatedText.WriteString(chunk.Content)
		p.accumulatedThinking.WriteString(chunk.Thinking)
		if n := len(p.pending); n != 0 && p.pending[n-1].Kind == chunk.Kind {
			p.pending[n-1].Content += chunk.Content
			p.pending[n-1].Thinking += chunk.Thinking
		} else {
			p.pending = append(p.pending, chunk)
		}
		if p.timer == nil {
			generation := p.generation
			p.timer = time.AfterFunc(p.interval, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				if generation == p.generation {
					_ = p.flush(ctx)
				}
			})
		}
		return nil
	default:
		return errors.Join(p.flush(ctx), p.send(ctx, chunk))
	}
	return p.send(ctx, chunk)
}

func (p *BatchingLivePublisher) Flush(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.flush(ctx)
}

func (p *BatchingLivePublisher) Snapshot(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cancelTimer()
	p.pending = nil
	frame := p.frame
	frame.Kind = LiveSnapshot
	frame.Content = p.accumulatedText.String()
	frame.Thinking = p.accumulatedThinking.String()
	frame.Phase = p.phase
	return p.send(ctx, frame)
}

func (p *BatchingLivePublisher) cancelTimer() {
	p.generation++
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
}

func (p *BatchingLivePublisher) flush(ctx context.Context) error {
	p.cancelTimer()
	pending := p.pending
	p.pending = nil
	var err error
	for _, chunk := range pending {
		err = errors.Join(err, p.send(ctx, chunk))
	}
	return err
}

func (p *BatchingLivePublisher) send(ctx context.Context, chunk LiveChunk) error {
	p.seq++
	chunk.Seq = p.seq
	return p.sink.Publish(ctx, chunk)
}
