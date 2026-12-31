package mcptools

import (
	"context"
	"strings"

	"guild.dev/server/pkg/runtime"
)

// AgentMemoryService exposes a single Agent Profile's built-in personal memory
// store (MEMORY.md + topic notes) to its own MCP tool calls.
type AgentMemoryService interface {
	ListAgentMemoryFiles(ctx context.Context, profileID string) ([]runtime.AgentMemoryFile, error)
	GetAgentMemoryFile(ctx context.Context, profileID, path string) (*runtime.AgentMemoryFile, error)
	UpsertAgentMemoryFile(ctx context.Context, orgID, profileID, path, title, content, updatedBy string) (*runtime.AgentMemoryFile, error)
	DeleteAgentMemoryFile(ctx context.Context, profileID, path string) error
}

func agentMemoryToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "memory_list",
			Description: "List all files in your personal Agent Memory (MEMORY.md index and topic notes).",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "memory_read",
			Description: "Read one Markdown file from your personal Agent Memory by filename (e.g. 'MEMORY.md' or 'environment.md').",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"path"},
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "Memory filename (e.g. 'environment.md')"},
				},
			},
		},
		{
			Name:        "memory_write",
			Description: "Create or update a file in your personal Agent Memory. Keep MEMORY.md concise (<=4 KB) as an index, and put details in focused topic files (e.g. 'environment.md', 'experiments.md'). Only record durable facts, preferences, or gotchas.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"path", "content"},
				"properties": map[string]any{
					"path":    map[string]any{"type": "string", "description": "Flat markdown filename (e.g. 'MEMORY.md' or 'experiments.md')"},
					"title":   map[string]any{"type": "string", "description": "Optional human-readable title"},
					"content": map[string]any{"type": "string", "description": "Full Markdown content of the memory note"},
				},
			},
		},
		{
			Name:        "memory_delete",
			Description: "Delete an obsolete topic file from your personal Agent Memory.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"path"},
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "Memory filename to delete"},
				},
			},
		},
	}
}

func (h *Handler) callMemoryList(ctx context.Context, actor *ActorIdentity) map[string]any {
	if h.deps.AgentMemory == nil || strings.TrimSpace(actor.ProfileID) == "" {
		return toolError("agent memory is not available for this session")
	}
	files, err := h.deps.AgentMemory.ListAgentMemoryFiles(ctx, actor.ProfileID)
	if err != nil {
		return toolError(err.Error())
	}
	type summary struct {
		Path      string `json:"path"`
		Title     string `json:"title"`
		Bytes     int    `json:"bytes"`
		UpdatedBy string `json:"updated_by"`
		UpdatedAt string `json:"updated_at"`
	}
	out := make([]summary, 0, len(files))
	for _, f := range files {
		out = append(out, summary{
			Path:      f.Path,
			Title:     f.Title,
			Bytes:     len(f.Content),
			UpdatedBy: f.UpdatedBy,
			UpdatedAt: f.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		})
	}
	return toolJSON(map[string]any{"files": out})
}

func (h *Handler) callMemoryRead(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.AgentMemory == nil || strings.TrimSpace(actor.ProfileID) == "" {
		return toolError("agent memory is not available for this session")
	}
	path := strArg(args, "path")
	if path == "" {
		return toolError("path is required")
	}
	f, err := h.deps.AgentMemory.GetAgentMemoryFile(ctx, actor.ProfileID, path)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(f)
}

type sharedMemoryWriteGuard interface {
	IsChatEligibleForSharedMemory(ctx context.Context, orgID, profileID, chatID string) bool
}

func (h *Handler) callMemoryWrite(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.AgentMemory == nil || strings.TrimSpace(actor.ProfileID) == "" {
		return toolError("agent memory is not available for this session")
	}
	if guard, ok := h.deps.AgentMemory.(sharedMemoryWriteGuard); ok {
		if !guard.IsChatEligibleForSharedMemory(ctx, actor.OrgID, actor.ProfileID, actor.ChatID) {
			return toolError("shared profile memory cannot be modified from a personal chat or restricted channel/project context")
		}
	}
	path := strArg(args, "path")
	content := strArg(args, "content")
	title := strArg(args, "title")
	if path == "" {
		return toolError("path is required")
	}
	f, err := h.deps.AgentMemory.UpsertAgentMemoryFile(ctx, actor.OrgID, actor.ProfileID, path, title, content, "agent")
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{"saved": true, "path": f.Path, "bytes": len(f.Content)})
}

func (h *Handler) callMemoryDelete(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.AgentMemory == nil || strings.TrimSpace(actor.ProfileID) == "" {
		return toolError("agent memory is not available for this session")
	}
	if guard, ok := h.deps.AgentMemory.(sharedMemoryWriteGuard); ok {
		if !guard.IsChatEligibleForSharedMemory(ctx, actor.OrgID, actor.ProfileID, actor.ChatID) {
			return toolError("shared profile memory cannot be modified from a personal chat or restricted channel/project context")
		}
	}
	path := strArg(args, "path")
	if path == "" {
		return toolError("path is required")
	}
	if err := h.deps.AgentMemory.DeleteAgentMemoryFile(ctx, actor.ProfileID, path); err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{"deleted": true, "path": path})
}
