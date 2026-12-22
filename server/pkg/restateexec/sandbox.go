package restateexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/sandboxpb"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/threads"
)

var sandboxTools = []agentloop.ToolDef{
	toolDefinition("exec", "Run a command in the isolated workspace.", `{"type":"object","properties":{"command":{"type":"string"},"workdir":{"type":"string"},"timeout_seconds":{"type":"integer"}},"required":["command"]}`),
	toolDefinition("read", "Read text from a workspace file.", `{"type":"object","properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"end_line":{"type":"integer"}},"required":["path"]}`),
	toolDefinition("write", "Write text to a workspace file.", `{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"},"append":{"type":"boolean"}},"required":["path","content"]}`),
	toolDefinition("edit", "Replace text in a workspace file.", `{"type":"object","properties":{"path":{"type":"string"},"old_text":{"type":"string"},"new_text":{"type":"string"},"replace_all":{"type":"boolean"}},"required":["path","old_text","new_text"]}`),
	toolDefinition("upload_file", "Export a generated workspace file as a downloadable Thread attachment.", `{"type":"object","properties":{"path":{"type":"string","description":"Workspace-relative file path"},"filename":{"type":"string"},"content_type":{"type":"string"}},"required":["path"]}`),
	toolDefinition("stage_attachment", "Copy a Thread attachment into the workspace.", `{"type":"object","properties":{"path":{"type":"string"},"attachment_id":{"type":"string"}},"required":["path","attachment_id"]}`),
}

type SandboxArtifactStore interface {
	StoreSandboxArtifact(context.Context, SubmitRequest, string, string, string, []byte) (agentloop.AttachmentRef, error)
}

type SubstrateSandboxManager struct {
	Artifacts SandboxArtifactStore
	Manager   substrate.Manager
	Template  substrate.TemplateSpec
	Hydrate   ScopedHydrator
	Stops     *StopRegistry
}

func (m *SubstrateSandboxManager) Ensure(ctx context.Context, in TurnInput, current SandboxRef) (SandboxRef, error) {
	spec := m.Template
	spec.IncludeMITMTrustBundle = in.EgressProfile.IncludeMITMCert || len(in.EgressProfile.HTTPSAllowlist) > 0
	space := spec.Atespace
	template, err := m.Manager.EnsureActorTemplate(ctx, spec)
	if err != nil {
		return SandboxRef{}, err
	}
	var rules []*ateapi.EgressRule
	if hosts := canonicalEgressHosts(in.EgressProfile.HTTPSAllowlist); len(hosts) > 0 {
		rules = append(rules, substrate.NewHTTPSRule(hosts))
	}
	if hosts := canonicalEgressHosts(in.EgressProfile.TLSAllowlist); len(hosts) > 0 {
		rules = append(rules, substrate.NewTLSPassthroughRule(hosts))
	}
	egress, err := substrate.BuildSandboxEgressPolicy(space, rules)
	if err != nil {
		return SandboxRef{}, err
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(egress)
	if err != nil {
		return SandboxRef{}, err
	}
	hash := crypto.SHA256Hex(encoded)
	if current.ActorName != "" && current.TemplateHash == template && current.EgressHash == hash && current.Ephemeral == in.Ephemeral {
		actor, err := m.Manager.GetActor(ctx, space, current.ActorName)
		if err != nil {
			if !isGRPCNotFound(err) {
				return current, err
			}
			actor = nil
		}
		if actor != nil && actor.UID == current.ActorUID && actor.TemplateName == template {
			if actor.State == ateapi.ActorState_ACTOR_STATE_RUNNING {
				return current, nil
			}
			_, err = m.Manager.ResumeActor(ctx, space, current.ActorName)
			return current, err
		}
	}

	actor, err := m.Manager.ProvisionActor(ctx, substrate.ActorSpec{Atespace: space, NamePrefix: "sandbox", TemplateName: template, EgressPolicy: egress})
	if err != nil {
		return SandboxRef{}, err
	}
	return SandboxRef{ActorName: actor.Name, ActorUID: actor.UID, TemplateHash: template, EgressHash: hash, Ephemeral: in.Ephemeral}, nil
}

func isGRPCNotFound(err error) bool {
	if err == nil {
		return false
	}
	var grpcErr interface{ GRPCStatus() *status.Status }
	if errors.As(err, &grpcErr) {
		return grpcErr.GRPCStatus().Code() == codes.NotFound
	}
	return status.Code(err) == codes.NotFound
}

func canonicalEgressHosts(hosts []string) []string {
	normalized := make([]string, len(hosts))
	for i, host := range hosts {
		normalized[i] = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	}
	slices.Sort(normalized)
	return slices.Compact(normalized)
}

func (m *SubstrateSandboxManager) Suspend(ctx context.Context, ref SandboxRef) error {
	return m.Manager.SuspendActor(ctx, m.Template.Atespace, ref.ActorName, false)
}
func (m *SubstrateSandboxManager) Delete(ctx context.Context, ref SandboxRef) error {
	return m.Manager.DeleteActor(ctx, m.Template.Atespace, ref.ActorName)
}

func (m *SubstrateSandboxManager) WriteWorkspaceFile(ctx context.Context, ref SandboxRef, relativePath, content, idempotencyKey string) error {
	if ref.ActorName == "" {
		return errors.New("sandbox actor is unavailable")
	}
	client, err := m.Manager.DialSandbox(ctx, m.Template.Atespace, ref.ActorName)
	if err != nil {
		return err
	}
	_, err = client.WriteFile(ctx, &sandboxpb.WriteFileRequest{
		Path:           relativePath,
		Content:        content,
		IdempotencyKey: idempotencyKey,
	})
	return err
}

func (m *SubstrateSandboxManager) Execute(ctx context.Context, in SubmitRequest, ref SandboxRef, call agentloop.ToolCall, key string) (agentloop.ToolResult, error) {
	client, err := m.Manager.DialSandbox(ctx, m.Template.Atespace, ref.ActorName)
	if err != nil {
		return agentloop.ToolResult{}, err
	}
	switch call.Name {
	case "exec":
		req := new(sandboxpb.ExecRequest)
		return sandboxRPC(call, req, func(req *sandboxpb.ExecRequest) (proto.Message, error) {
			req.IdempotencyKey = key
			if m.Stops == nil {
				return client.Exec(ctx, req)
			}
			stop, release := m.Stops.Watch(in.MessageID)
			defer release()
			done := make(chan struct{})
			defer close(done)
			go func() {
				select {
				case <-stop:
					_ = m.CancelExec(context.WithoutCancel(ctx), ref, key)
				case <-done:
				}
			}()
			return client.Exec(ctx, req)
		})
	case "read":
		return sandboxRPC(call, new(sandboxpb.ReadFileRequest), func(req *sandboxpb.ReadFileRequest) (proto.Message, error) { return client.ReadFile(ctx, req) })
	case "write":
		return sandboxRPC(call, new(sandboxpb.WriteFileRequest), func(req *sandboxpb.WriteFileRequest) (proto.Message, error) {
			req.IdempotencyKey = key
			return client.WriteFile(ctx, req)
		})
	case "edit":
		return sandboxRPC(call, new(sandboxpb.EditFileRequest), func(req *sandboxpb.EditFileRequest) (proto.Message, error) {
			req.IdempotencyKey = key
			return client.EditFile(ctx, req)
		})
	case "upload_file":
		return m.uploadFile(ctx, client, in, call, key)
	case "stage_attachment":
		var args struct {
			AttachmentID string `json:"attachment_id"`
			Path         string `json:"path"`
		}
		if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil || args.AttachmentID == "" || strings.TrimSpace(args.Path) == "" || m.Hydrate == nil {
			return toolError("attachment is unavailable"), nil
		}
		data, contentType, err := m.Hydrate(ctx, in, args.AttachmentID)
		if err != nil {
			return agentloop.ToolResult{}, err
		}
		request := &sandboxpb.StageFileRequest{RelativePath: args.Path, Data: data, ContentType: contentType}
		response, err := client.StageFile(ctx, request)
		return sandboxResult(request, response, err)
	default:
		return toolError("unknown sandbox tool"), nil
	}
}

func (m *SubstrateSandboxManager) uploadFile(ctx context.Context, client sandboxpb.SandboxServiceClient, in SubmitRequest, call agentloop.ToolCall, key string) (agentloop.ToolResult, error) {
	var args struct {
		Path        string `json:"path"`
		Filename    string `json:"filename"`
		ContentType string `json:"content_type"`
	}
	if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil || !filepath.IsLocal(strings.TrimSpace(args.Path)) {
		return toolError("upload_file requires a workspace-relative path"), nil
	}
	if m.Artifacts == nil {
		return toolError("attachment storage is unavailable"), nil
	}
	artifact, err := client.ReadArtifact(ctx, &sandboxpb.ReadArtifactRequest{Path: args.Path, MaxBytes: threads.MaxAttachmentBytes})
	if err != nil {
		return agentloop.ToolResult{}, err
	}
	if args.Filename == "" {
		args.Filename = artifact.GetFilename()
	}
	if args.ContentType == "" {
		args.ContentType = artifact.GetContentType()
	}
	ref, err := m.Artifacts.StoreSandboxArtifact(ctx, in, key, args.Filename, args.ContentType, artifact.GetData())
	if err != nil {
		return agentloop.ToolResult{}, err
	}
	raw, err := json.Marshal(map[string]any{
		"attachment_id": ref.ID, "filename": ref.Filename, "content_type": ref.ContentType,
		"size_bytes": ref.SizeBytes, "download_url": "/api/v1/attachments/" + ref.ID,
	})
	return agentloop.ToolResult{Content: string(raw), Attachments: []agentloop.AttachmentRef{ref}}, err
}

func sandboxRPC[T proto.Message](call agentloop.ToolCall, request T, rpc func(T) (proto.Message, error)) (agentloop.ToolResult, error) {
	if err := protojson.Unmarshal([]byte(call.Arguments), request); err != nil {
		return agentloop.ToolResult{}, &agentloop.PermanentError{Err: fmt.Errorf("Error: invalid arguments for %s: %w. Check the argument schema and retry.", call.Name, err)}
	}
	response, err := rpc(request)
	return sandboxResult(request, response, err)
}

func sandboxResult(request, response proto.Message, err error) (agentloop.ToolResult, error) {
	if err != nil {
		return agentloop.ToolResult{}, err
	}
	if response == nil {
		return agentloop.ToolResult{}, fmt.Errorf("empty sandbox response")
	}
	switch resp := response.(type) {
	case *sandboxpb.ExecResponse:
		var b strings.Builder
		if resp.GetStdout() != "" {
			b.WriteString(resp.GetStdout())
			if !strings.HasSuffix(resp.GetStdout(), "\n") {
				b.WriteByte('\n')
			}
		}
		if resp.GetStderr() != "" {
			b.WriteString("[stderr]\n")
			b.WriteString(resp.GetStderr())
			if !strings.HasSuffix(resp.GetStderr(), "\n") {
				b.WriteByte('\n')
			}
		}
		if resp.GetTimedOut() {
			b.WriteString("[timed out]\n")
		}
		if resp.GetInterrupted() {
			b.WriteString("[interrupted]\n")
		}
		if resp.GetTruncated() {
			b.WriteString("[output truncated]\n")
		}
		if msg := resp.GetErrorMessage(); msg != "" {
			b.WriteString("[error] " + msg + "\n")
		}
		fmt.Fprintf(&b, "[exit code: %d]\n", resp.GetExitCode())
		return agentloop.ToolResult{Content: b.String(), IsError: resp.GetExitCode() != 0 || resp.GetErrorMessage() != "" || resp.GetTimedOut() || resp.GetInterrupted()}, nil
	case *sandboxpb.ReadFileResponse:
		var req *sandboxpb.ReadFileRequest
		if r, ok := request.(*sandboxpb.ReadFileRequest); ok {
			req = r
		}
		path := ""
		start := int64(1)
		if req != nil {
			path = req.GetPath()
			start = max(int64(1), int64(req.GetStartLine()))
		}
		content := strings.TrimSuffix(resp.GetContent(), "\n")
		var lines []string
		if content != "" {
			lines = strings.Split(content, "\n")
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%s\n", path)
		for i, line := range lines {
			fmt.Fprintf(&b, "%d: %s\n", start+int64(i), line)
		}
		shownEnd := start + int64(len(lines)) - 1
		if shownEnd < start {
			shownEnd = start - 1
		}
		total := resp.GetTotalLines()
		if resp.GetTruncated() || shownEnd < total {
			next := shownEnd + 1
			if next < 1 {
				next = 1
			}
			fmt.Fprintf(&b, "Showing lines %d-%d of %d. Use read(path=%q, start_line=%d) to continue.\n", start, shownEnd, total, path, next)
		} else {
			fmt.Fprintf(&b, "End of file (lines %d-%d of %d).\n", start, shownEnd, total)
		}
		return agentloop.ToolResult{Content: b.String()}, nil
	case *sandboxpb.WriteFileResponse:
		return agentloop.ToolResult{Content: fmt.Sprintf("Wrote %d bytes to %s.", resp.GetBytesWritten(), resp.GetResolvedPath())}, nil
	case *sandboxpb.EditFileResponse:
		return agentloop.ToolResult{Content: fmt.Sprintf("Replaced %d occurrence(s) in %s.", resp.GetReplacements(), resp.GetResolvedPath())}, nil
	case *sandboxpb.StageFileResponse:
		return agentloop.ToolResult{Content: fmt.Sprintf("Staged %d bytes at %s.", resp.GetBytesWritten(), resp.GetResolvedPath())}, nil
	}
	raw, err := protojson.Marshal(response)
	if err != nil {
		return agentloop.ToolResult{}, err
	}
	return agentloop.ToolResult{Content: string(raw)}, nil
}

func (m *SubstrateSandboxManager) CancelExec(ctx context.Context, ref SandboxRef, key string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	client, err := m.Manager.DialSandbox(ctx, m.Template.Atespace, ref.ActorName)
	if err != nil {
		return err
	}
	_, err = client.CancelExec(ctx, &sandboxpb.CancelExecRequest{IdempotencyKey: key})
	return err
}
