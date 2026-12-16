package restateexec

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"guild.dev/server/pkg/agentloop"
)

// liveStream sends NDJSON frames and reads one NDJSON acknowledgement per frame.
// The server flushes each acknowledgement before waiting for more input.
type liveStream struct {
	ctx      context.Context
	body     io.ReadCloser
	cancel   context.CancelFunc
	writer   *io.PipeWriter
	response <-chan streamResponse
	ack      *json.Decoder
}

type streamResponse struct {
	body io.ReadCloser
	err  error
}

func (p *HTTPLivePublisher) open(ctx context.Context) (*liveStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	reader, writer := io.Pipe()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+"/internal/live-frame", reader)
	if err != nil {
		cancel()
		_ = reader.Close()
		_ = writer.Close()
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.Header.Set("Accept", "application/x-ndjson")
	req.Header.Set("X-Guild-Internal-Key", p.InternalKey)
	response := make(chan streamResponse)
	go func() {
		res, err := p.httpClient().Do(req)
		if err != nil {
			_ = reader.CloseWithError(err)
		} else if res.StatusCode/100 != 2 {
			err = fmt.Errorf("live stream returned HTTP %d", res.StatusCode)
			_ = reader.CloseWithError(err)
			_ = res.Body.Close()
		}
		result := streamResponse{err: err}
		if err == nil {
			result.body = res.Body
		}
		select {
		case response <- result:
		case <-ctx.Done():
			if result.body != nil {
				_ = result.body.Close()
			}
		}
	}()
	return &liveStream{ctx: ctx, cancel: cancel, writer: writer, response: response}, nil
}

func (s *liveStream) send(ctx context.Context, frame agentloop.LiveChunk) (liveAck, error) {
	// Closing the pipe also releases a blocked request-body writer.
	interrupt := func() { s.cancel(); _ = s.writer.Close() }
	timer := time.AfterFunc(2*time.Second, interrupt)
	done := context.AfterFunc(ctx, interrupt)
	defer timer.Stop()
	defer done()
	if err := json.NewEncoder(s.writer).Encode(frame); err != nil {
		return liveAck{}, err
	}
	if s.ack == nil {
		select {
		case res := <-s.response:
			if res.err != nil {
				return liveAck{}, res.err
			}
			s.body = res.body
			s.ack = json.NewDecoder(res.body)
		case <-s.ctx.Done():
			return liveAck{}, s.ctx.Err()
		}
	}
	var ack liveAck
	err := s.ack.Decode(&ack)
	return ack, err
}

func (s *liveStream) close() {
	s.cancel()
	_ = s.writer.Close()
	if s.body != nil {
		_ = s.body.Close()
	}
}
