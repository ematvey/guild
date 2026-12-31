package restateexec

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"guild.dev/server/pkg/agentloop"
)

const (
	MachineDispatchPath   = "/internal/machine-dispatch"
	MachineToolsPath      = "/internal/machine-tool-definitions"
	GuildToolPath         = "/internal/guild-tool"
	GuildToolApprovalPath = "/internal/guild-tool-approval"
	GuildToolsPath        = "/internal/guild-tool-definitions"
	PromptSectionsPath           = "/internal/worker/prompt-sections"
	PersonalMCPPath              = "/internal/worker/personal-mcp"
	TurnEndedPath                = "/internal/turn-ended"
	ExternalHarnessRunPath       = "/internal/external-harness/run"
	ExternalHarnessSteerPath     = "/internal/external-harness/steer"
	ExternalHarnessSetOptionPath = "/internal/external-harness/set-option"
)

type GuildToolRequest struct {
	Turn SubmitRequest
	Call agentloop.ToolCall
}

type TurnEndedRequest struct {
	Turn   SubmitRequest
	Status string
}

type WorkerCallbacks struct{ URL, InternalKey string }

func (c WorkerCallbacks) Sections(ctx context.Context, turn SubmitRequest) (agentloop.PromptSections, error) {
	var sections agentloop.PromptSections
	err := postInternal(ctx, c.URL+PromptSectionsPath, c.InternalKey, turn, &sections)
	return sections, err
}

func (c WorkerCallbacks) WithPersonalMCP(bridge *agentloop.MCPBridge) *agentloop.MCPBridge {
	return bridge.WithPersonalMCP(c.URL+PersonalMCPPath, c.InternalKey)
}

type MachineCallbacks struct{ WorkerCallbacks }

func (c MachineCallbacks) Dispatch(ctx context.Context, req MachineDispatch) error {
	return postInternal(ctx, c.URL+MachineDispatchPath, c.InternalKey, req, nil)
}

func (c MachineCallbacks) ToolDefinitions(ctx context.Context, turn SubmitRequest) ([]agentloop.ToolDef, error) {
	var defs []agentloop.ToolDef
	err := postInternal(ctx, c.URL+MachineToolsPath, c.InternalKey, turn, &defs)
	return defs, err
}

func (c WorkerCallbacks) Execute(ctx context.Context, turn SubmitRequest, call agentloop.ToolCall) (agentloop.ToolResult, error) {
	var result agentloop.ToolResult
	err := postInternal(ctx, c.URL+GuildToolPath, c.InternalKey, GuildToolRequest{Turn: turn, Call: call}, &result)
	return result, err
}

func (c WorkerCallbacks) RequiresToolApproval(ctx context.Context, turn SubmitRequest, call agentloop.ToolCall) (ToolApprovalRequirement, error) {
	var req ToolApprovalRequirement
	err := postInternal(ctx, c.URL+GuildToolApprovalPath, c.InternalKey, GuildToolRequest{Turn: turn, Call: call}, &req)
	return req, err
}

func (c WorkerCallbacks) ToolDefinitions(ctx context.Context, turn SubmitRequest) ([]agentloop.ToolDef, error) {
	var defs []agentloop.ToolDef
	err := postInternal(ctx, c.URL+GuildToolsPath, c.InternalKey, turn, &defs)
	return defs, err
}

func (c WorkerCallbacks) OnTurnEnded(ctx context.Context, turn SubmitRequest, result TurnResult) {
	_ = postInternal(ctx, c.URL+TurnEndedPath, c.InternalKey, TurnEndedRequest{Turn: turn, Status: result.Status}, nil)
}

func (c WorkerCallbacks) RunExternalHarness(ctx context.Context, req ExternalHarnessRequest) (ExternalHarnessResult, error) {
	var result ExternalHarnessResult
	err := postInternalWithTimeout(ctx, c.URL+ExternalHarnessRunPath, c.InternalKey, req, &result, 0)
	return result, err
}

func (c WorkerCallbacks) SteerExternalHarness(ctx context.Context, req ExternalHarnessSteerRequest) error {
	return postInternal(ctx, c.URL+ExternalHarnessSteerPath, c.InternalKey, req, nil)
}

func (c WorkerCallbacks) SetExternalHarnessOption(ctx context.Context, req ExternalHarnessSetOptionRequest) error {
	return postInternal(ctx, c.URL+ExternalHarnessSetOptionPath, c.InternalKey, req, nil)
}

var defaultInternalHTTPClient = &http.Client{
	Transport:     http.DefaultTransport,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c *IngressClient) ResolveMachineResult(ctx context.Context, id string, result agentloop.ToolResult) error {
	payload, err := json.Marshal(result)
	if err != nil {
		return err
	}
	endpoint := c.url + "/restate/awakeables/" + url.PathEscape(id) + "/resolve"
	base := c.HTTPClient
	if base == nil {
		base = defaultInternalHTTPClient
	}
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			delay := time.Duration(100<<uint(attempt-1)) * time.Millisecond
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			cancel()
			return err
		}
		for k, vals := range c.Headers {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		_ = res.Body.Close()
		cancel()
		if res.StatusCode/100 == 2 {
			return nil
		}
		lastErr = fmt.Errorf("internal request returned HTTP %d", res.StatusCode)
		if res.StatusCode >= 400 && res.StatusCode < 500 && res.StatusCode != http.StatusTooManyRequests {
			return lastErr
		}
	}
	return lastErr
}

func postInternal(ctx context.Context, endpoint, key string, input, output any) error {
	return postInternalWithTimeout(ctx, endpoint, key, input, output, 35*time.Second)
}

func postInternalWithTimeout(ctx context.Context, endpoint, key string, input, output any, timeout time.Duration) error {
	payload, err := json.Marshal(input)
	if err != nil {
		return err
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("X-Guild-Internal-Key", key)
	}
	res, err := defaultInternalHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		if msg := extractInternalErrorMessage(body); msg != "" {
			return fmt.Errorf("internal request returned HTTP %d: %s", res.StatusCode, msg)
		}
		return fmt.Errorf("internal request returned HTTP %d", res.StatusCode)
	}
	if output == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(output)
}

func extractInternalErrorMessage(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}
	var envelope struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(trimmed, &envelope) != nil {
		return ""
	}
	if len(envelope.Error) > 0 {
		var errObj struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(envelope.Error, &errObj) == nil && strings.TrimSpace(errObj.Message) != "" {
			return strings.TrimSpace(errObj.Message)
		}
		var errStr string
		if json.Unmarshal(envelope.Error, &errStr) == nil && strings.TrimSpace(errStr) != "" {
			return strings.TrimSpace(errStr)
		}
	}
	if strings.TrimSpace(envelope.Message) != "" {
		return strings.TrimSpace(envelope.Message)
	}
	return ""
}
