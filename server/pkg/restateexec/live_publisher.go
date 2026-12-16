package restateexec

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"guild.dev/server/pkg/agentloop"
)

type DirectLivePublisher func(context.Context, agentloop.LiveChunk) error

func (p DirectLivePublisher) Publish(ctx context.Context, c agentloop.LiveChunk) error {
	return p(ctx, c)
}

type HTTPLivePublisher struct {
	URL         string
	InternalKey string
	Client      *http.Client
}

type liveAck struct {
	NeedSnapshot bool `json:"need_snapshot"`
}

func (p *HTTPLivePublisher) httpClient() *http.Client {
	client := p.Client
	if client == nil {
		client = http.DefaultClient
	}
	safe := *client
	safe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &safe
}

func (p *HTTPLivePublisher) Publish(ctx context.Context, chunk agentloop.LiveChunk) error {
	payload, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+"/internal/live-frame", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Guild-Internal-Key", p.InternalKey)
	res, err := p.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("live frame returned HTTP %d", res.StatusCode)
	}
	return nil
}

// The batcher serializes writes. Snapshot requests are handed to a separate
// goroutine so Snapshot can acquire the batcher's lock after Publish returns.
type httpStepSink struct {
	transport        *HTTPLivePublisher
	stream           *liveStream
	needsSnapshot    atomic.Bool
	snapshotRequests chan context.Context
}

func (s *httpStepSink) Publish(ctx context.Context, frame agentloop.LiveChunk) error {
	switch {
	case frame.Kind == agentloop.LiveReset:
		s.needsSnapshot.Store(false)
	case frame.Kind == agentloop.LiveSnapshot:
		if !s.needsSnapshot.Load() {
			return nil
		}
	case s.needsSnapshot.Load():
		s.requestSnapshot(ctx)
		return nil
	}
	ack, err := s.send(ctx, frame)
	if err != nil {
		s.close()
		s.needsSnapshot.Store(true)
		if frame.Kind != agentloop.LiveSnapshot {
			s.requestSnapshot(ctx)
		}
		return err
	}
	if frame.Kind == agentloop.LiveSnapshot {
		s.needsSnapshot.Store(false)
	}
	if ack.NeedSnapshot && frame.Kind != agentloop.LiveSnapshot {
		s.needsSnapshot.Store(true)
		s.requestSnapshot(ctx)
	}
	return nil
}

func (s *httpStepSink) requestSnapshot(ctx context.Context) {
	select {
	case s.snapshotRequests <- ctx:
	default:
	}
}

func (s *httpStepSink) send(ctx context.Context, frame agentloop.LiveChunk) (liveAck, error) {
	if s.stream == nil {
		stream, err := s.transport.open(ctx)
		if err != nil {
			return liveAck{}, err
		}
		s.stream = stream
	}
	return s.stream.send(ctx, frame)
}

func (s *httpStepSink) close() {
	if s.stream != nil {
		s.stream.close()
		s.stream = nil
	}
}

func newStepPublisher(sink LivePublisher) (*agentloop.BatchingLivePublisher, func(context.Context)) {
	transport, ok := sink.(*HTTPLivePublisher)
	if !ok {
		batch := agentloop.NewBatchingLivePublisher(sink, 40*time.Millisecond)
		return batch, func(ctx context.Context) { _ = batch.Flush(ctx) }
	}
	return transport.NewStepPublisher()
}

// NewStepPublisher opens a batched live feed for one model step. The returned
// function flushes pending frames and closes the stream at the end of the step.
func (p *HTTPLivePublisher) NewStepPublisher() (*agentloop.BatchingLivePublisher, func(context.Context)) {
	step := &httpStepSink{transport: p, snapshotRequests: make(chan context.Context, 1)}
	batch := agentloop.NewBatchingLivePublisher(step, 40*time.Millisecond)
	stop, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		for {
			select {
			case ctx := <-step.snapshotRequests:
				if step.needsSnapshot.Load() {
					_ = batch.Snapshot(ctx)
				}
			case <-stop:
				return
			}
		}
	}()
	return batch, func(ctx context.Context) {
		_ = batch.Flush(ctx)
		close(stop)
		<-finished
		if step.needsSnapshot.Load() {
			_ = batch.Snapshot(ctx)
		}
		step.close()
	}
}

type stopEntry struct {
	ch        chan struct{}
	stopped   bool
	users     int
	expiresAt time.Time
}
type StopRegistry struct {
	mu      sync.Mutex
	entries map[string]*stopEntry
}

func NewStopRegistry() *StopRegistry { return &StopRegistry{entries: make(map[string]*stopEntry)} }

func (r *StopRegistry) entry(id string) *stopEntry {
	if r.entries == nil {
		r.entries = make(map[string]*stopEntry)
	}
	now := time.Now()
	for key, e := range r.entries {
		if e.users == 0 && !e.expiresAt.IsZero() && now.After(e.expiresAt) {
			delete(r.entries, key)
		}
	}
	entry := r.entries[id]
	if entry == nil {
		entry = &stopEntry{ch: make(chan struct{})}
		r.entries[id] = entry
	}
	return entry
}

func (r *StopRegistry) Watch(id string) (<-chan struct{}, func()) {
	r.mu.Lock()
	entry := r.entry(id)
	entry.users++
	r.mu.Unlock()
	return entry.ch, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		entry.users--
		if entry.users == 0 && !entry.stopped {
			delete(r.entries, id)
		}
	}
}

func (r *StopRegistry) Stop(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.entry(id)
	if !entry.stopped {
		close(entry.ch)
		entry.stopped = true
	}
	entry.expiresAt = time.Now().Add(time.Minute)
	return nil
}

func (r *StopRegistry) Handler(key string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if key == "" || subtle.ConstantTimeCompare([]byte(key), []byte(req.Header.Get("X-Guild-Internal-Key"))) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var input struct {
			TurnID string `json:"turn_id"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, req.Body, 4096)).Decode(&input) != nil || input.TurnID == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = r.Stop(req.Context(), input.TurnID)
		w.WriteHeader(http.StatusNoContent)
	}
}

type HTTPStopPublisher struct{ URL, InternalKey string }

func (p HTTPStopPublisher) Stop(ctx context.Context, id string) error {
	if _, err := url.ParseRequestURI(p.URL); err != nil {
		return err
	}
	body, err := json.Marshal(map[string]string{"turn_id": id})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+"/internal/turn-stop", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Guild-Internal-Key", p.InternalKey)
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return fmt.Errorf("turn stop returned HTTP %d", res.StatusCode)
	}
	return nil
}
