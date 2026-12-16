package restateexec

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"guild.dev/server/pkg/agentloop"
)

const (
	MachineDispatchPath   = "/internal/machine-dispatch"
	MachineToolsPath      = "/internal/machine-tool-definitions"
	GuildToolPath         = "/internal/guild-tool"
	GuildToolApprovalPath = "/internal/guild-tool-approval"
	GuildToolsPath        = "/internal/guild-tool-definitions"
	PromptSectionsPath    = "/internal/worker/prompt-sections"
	PersonalMCPPath       = "/internal/worker/personal-mcp"
	TurnEndedPath         = "/internal/turn-ended"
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

func (c WorkerCallbacks) RequiresToolApproval(ctx context.Context, turn SubmitRequest, call agentloop.ToolCall) (bool, error) {
	var required bool
	err := postInternal(ctx, c.URL+GuildToolApprovalPath, c.InternalKey, GuildToolRequest{Turn: turn, Call: call}, &required)
	return required, err
}

func (c WorkerCallbacks) ToolDefinitions(ctx context.Context, turn SubmitRequest) ([]agentloop.ToolDef, error) {
	var defs []agentloop.ToolDef
	err := postInternal(ctx, c.URL+GuildToolsPath, c.InternalKey, turn, &defs)
	return defs, err
}

func (c WorkerCallbacks) OnTurnEnded(ctx context.Context, turn SubmitRequest, result TurnResult) {
	_ = postInternal(ctx, c.URL+TurnEndedPath, c.InternalKey, TurnEndedRequest{Turn: turn, Status: result.Status}, nil)
}

func (c *IngressClient) ResolveMachineResult(ctx context.Context, id string, result agentloop.ToolResult) error {
	return postInternal(ctx, c.url+"/restate/awakeables/"+url.PathEscape(id)+"/resolve", "", result, nil)
}

func postInternal(ctx context.Context, endpoint, key string, input, output any) error {
	payload, err := json.Marshal(input)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("X-Guild-Internal-Key", key)
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("internal request returned HTTP %d", res.StatusCode)
	}
	if output == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(output)
}
