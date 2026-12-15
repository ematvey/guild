package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"guild.dev/server/pkg/harnesspb"
)

const (
	sessionFileName   = "session.json"
	turnsDirName      = "turns"
	maxPersistedTurns = 32
)

// ContentPart represents a multimodal content segment in an OpenAI chat message.
type ContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *ImageURLPart `json:"image_url,omitempty"`
}

// ImageURLPart holds a data URL or HTTP URL for an image content part.
type ImageURLPart struct {
	URL string `json:"url"`
}

// LLMToolCall represents an OpenAI-compatible assistant tool call.
type LLMToolCall struct {
	ID       string          `json:"id"`
	Type     string          `json:"type"`
	Function LLMFunctionCall `json:"function"`
}

// LLMFunctionCall holds the tool name and JSON arguments string.
type LLMFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ChatMessage is one persisted message in the OpenAI-compatible conversation history.
// Provider-specific reasoning/thinking fields are intentionally excluded so replayed
// history remains accepted across all upstream model providers.
type ChatMessage struct {
	Role       string        `json:"role"`
	Text       string        `json:"text,omitempty"`
	Parts      []ContentPart `json:"parts,omitempty"`
	ToolCalls  []LLMToolCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Name       string        `json:"name,omitempty"`
}

// ToWireMap converts a ChatMessage into the OpenAI /chat/completions JSON shape.
func (m ChatMessage) ToWireMap() map[string]any {
	out := map[string]any{
		"role": m.Role,
	}
	if len(m.Parts) > 0 {
		out["content"] = m.Parts
	} else if m.Text != "" || len(m.ToolCalls) == 0 {
		out["content"] = m.Text
	}
	if len(m.ToolCalls) > 0 {
		out["tool_calls"] = m.ToolCalls
	}
	if m.ToolCallID != "" {
		out["tool_call_id"] = m.ToolCallID
	}
	if m.Name != "" {
		out["name"] = m.Name
	}
	return out
}

// PersistedMCPServer mirrors harnesspb.McpServerConfig for JSON persistence.
type PersistedMCPServer struct {
	Name                  string            `json:"name"`
	URL                   string            `json:"url"`
	Headers               map[string]string `json:"headers,omitempty"`
	ApprovalRequiredTools []string          `json:"approval_required_tools,omitempty"`
	AllowedTools          []string          `json:"allowed_tools,omitempty"`
}

// PersistedSubagentPolicy mirrors harnesspb.SubagentPolicyHint for JSON persistence.
type PersistedSubagentPolicy struct {
	Enabled         bool     `json:"enabled"`
	MaxDepth        int32    `json:"max_depth,omitempty"`
	CurrentDepth    int32    `json:"current_depth,omitempty"`
	MaxConcurrent   int32    `json:"max_concurrent,omitempty"`
	AllowedProfiles []string `json:"allowed_profiles,omitempty"`
}

// PersistedSession is the atomic JSON representation written to <dataDir>/session.json.
type PersistedSession struct {
	SessionID          string                   `json:"session_id"`
	ThreadID           string                   `json:"thread_id,omitempty"`
	OrgID              string                   `json:"org_id,omitempty"`
	ProfileSlug        string                   `json:"profile_slug,omitempty"`
	BaseSystemPrompt   string                   `json:"base_system_prompt,omitempty"`
	ModelRoute         string                   `json:"model_route,omitempty"`
	GatewayBaseURL     string                   `json:"gateway_base_url,omitempty"`
	ModelProtocol      int32                    `json:"model_protocol,omitempty"`
	MaxContextTokens   int32                    `json:"max_context_tokens,omitempty"`
	HostedFilesBaseURL string                   `json:"hosted_files_base_url,omitempty"`
	MCPServers         []PersistedMCPServer     `json:"mcp_servers,omitempty"`
	SubagentPolicy     *PersistedSubagentPolicy `json:"subagent_policy,omitempty"`
	Metadata           map[string]string        `json:"metadata,omitempty"`
	Messages           []ChatMessage            `json:"messages,omitempty"`
	ActivatedTools     []string                 `json:"activated_tools,omitempty"`
	LastOccupiedTokens int32                    `json:"last_occupied_tokens,omitempty"`
	CompactionCount    int                      `json:"compaction_count,omitempty"`
	UpdatedAt          time.Time                `json:"updated_at"`
}

// SessionStore manages atomic persistence of session.json and turn frame journals under dataDir.
type SessionStore struct {
	dataDir string
	mu      sync.Mutex
}

// NewSessionStore constructs a SessionStore rooted at dataDir.
func NewSessionStore(dataDir string) *SessionStore {
	return &SessionStore{dataDir: strings.TrimSpace(dataDir)}
}

func (s *SessionStore) sessionPath() string {
	return filepath.Join(s.dataDir, sessionFileName)
}

func (s *SessionStore) turnsDir() string {
	return filepath.Join(s.dataDir, turnsDirName)
}

// LoadSession reads <dataDir>/session.json if it exists. Returns (nil, nil) if not found.
func (s *SessionStore) LoadSession() (*PersistedSession, error) {
	if s.dataDir == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := os.ReadFile(s.sessionPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read session.json: %w", err)
	}
	var state PersistedSession
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, fmt.Errorf("decode session.json: %w", err)
	}
	return &state, nil
}

// SaveSession atomically writes state to <dataDir>/session.json using write-sync-rename.
func (s *SessionStore) SaveSession(state *PersistedSession) error {
	if s.dataDir == "" || state == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	cp := *state
	cp.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(&cp, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal session.json: %w", err)
	}
	data = append(data, '\n')

	tmpFile, err := os.CreateTemp(s.dataDir, "session.json.tmp.*")
	if err != nil {
		return fmt.Errorf("create temp session file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp session file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp session file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp session file: %w", err)
	}
	if err := os.Rename(tmpPath, s.sessionPath()); err != nil {
		return fmt.Errorf("rename session.json: %w", err)
	}
	cleanup = false
	return nil
}

func sanitizeTurnFileName(turnID string) string {
	var b strings.Builder
	b.Grow(len(turnID))
	for _, r := range turnID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	safe := strings.Trim(b.String(), ".")
	if safe == "" {
		safe = "turn"
	}
	return safe + ".jsonl"
}

func sanitizeTurnCheckpointName(turnID string) string {
	base := strings.TrimSuffix(sanitizeTurnFileName(turnID), ".jsonl")
	return base + ".running.json"
}

type turnCheckpoint struct {
	TurnID    string `json:"turn_id"`
	Status    string `json:"status"`
	StartedAt string `json:"started_at"`
}

// SaveTurnRunningCheckpoint atomically writes an on-disk running checkpoint for turnID
// before turn execution starts so a harness crash/restart mid-turn is distinguishable
// from a fresh execution and never replays side-effecting tool calls.
func (s *SessionStore) SaveTurnRunningCheckpoint(turnID string) error {
	if s.dataDir == "" || turnID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	dir := s.turnsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create turns dir: %w", err)
	}
	raw, err := json.Marshal(turnCheckpoint{
		TurnID:    turnID,
		Status:    "running",
		StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, "running.tmp.*")
	if err != nil {
		return fmt.Errorf("create temp turn checkpoint: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmpFile.Write(raw); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	dest := filepath.Join(dir, sanitizeTurnCheckpointName(turnID))
	if err := os.Rename(tmpPath, dest); err != nil {
		return fmt.Errorf("rename turn checkpoint: %w", err)
	}
	cleanup = false
	return nil
}

// HasTurnRunningCheckpoint reports whether turnID has an unresolved on-disk running checkpoint.
func (s *SessionStore) HasTurnRunningCheckpoint(turnID string) (bool, error) {
	if s.dataDir == "" || turnID == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	path := filepath.Join(s.turnsDir(), sanitizeTurnCheckpointName(turnID))
	_, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// SaveTurnJournal atomically persists all frames for turnID under <dataDir>/turns/<turn_id>.jsonl.
func (s *SessionStore) SaveTurnJournal(turnID string, frames []*harnesspb.ServerFrame) error {
	if s.dataDir == "" || turnID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	dir := s.turnsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create turns dir: %w", err)
	}

	tmpFile, err := os.CreateTemp(dir, "turn.tmp.*")
	if err != nil {
		return fmt.Errorf("create temp turn journal: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	marshaler := protojson.MarshalOptions{UseProtoNames: true}
	bw := bufio.NewWriter(tmpFile)
	for _, f := range frames {
		line, err := marshaler.Marshal(f)
		if err != nil {
			_ = tmpFile.Close()
			return fmt.Errorf("marshal frame seq %d: %w", f.GetSeq(), err)
		}
		if _, err := bw.Write(line); err != nil {
			_ = tmpFile.Close()
			return err
		}
		if err := bw.WriteByte('\n'); err != nil {
			_ = tmpFile.Close()
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	dest := filepath.Join(dir, sanitizeTurnFileName(turnID))
	if err := os.Rename(tmpPath, dest); err != nil {
		return fmt.Errorf("rename turn journal: %w", err)
	}
	cleanup = false
	_ = os.Remove(filepath.Join(dir, sanitizeTurnCheckpointName(turnID)))

	s.pruneTurnsLocked(dir)
	return nil
}

// LoadTurnJournal loads persisted ServerFrames for turnID from <dataDir>/turns/.
// Returns (nil, nil) if no journal exists for turnID.
func (s *SessionStore) LoadTurnJournal(turnID string) ([]*harnesspb.ServerFrame, error) {
	if s.dataDir == "" || turnID == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	path := filepath.Join(s.turnsDir(), sanitizeTurnFileName(turnID))
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open turn journal: %w", err)
	}
	defer f.Close()

	unmarshaler := protojson.UnmarshalOptions{DiscardUnknown: true}
	var frames []*harnesspb.ServerFrame
	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			frame := new(harnesspb.ServerFrame)
			if uerr := unmarshaler.Unmarshal([]byte(trimmed), frame); uerr != nil {
				return nil, fmt.Errorf("decode turn journal frame: %w", uerr)
			}
			frames = append(frames, frame)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}
	return frames, nil
}

func (s *SessionStore) pruneTurnsLocked(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= maxPersistedTurns {
		return
	}
	type fileInfo struct {
		name    string
		modTime time.Time
	}
	var files []fileInfo
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if info, err := e.Info(); err == nil {
			files = append(files, fileInfo{name: e.Name(), modTime: info.ModTime()})
		}
	}
	if len(files) <= maxPersistedTurns {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.Before(files[j].modTime)
	})
	for _, old := range files[:len(files)-maxPersistedTurns] {
		_ = os.Remove(filepath.Join(dir, old.name))
	}
}

func persistedFromConfig(req *harnesspb.ConfigureSessionRequest) *PersistedSession {
	ps := &PersistedSession{
		SessionID:          req.GetSessionId(),
		ThreadID:           req.GetThreadId(),
		OrgID:              req.GetOrgId(),
		ProfileSlug:        req.GetProfileSlug(),
		BaseSystemPrompt:   req.GetBaseSystemPrompt(),
		ModelRoute:         req.GetModelRoute(),
		GatewayBaseURL:     req.GetGatewayBaseUrl(),
		ModelProtocol:      int32(req.GetModelProtocol()),
		MaxContextTokens:   req.GetMaxContextTokens(),
		HostedFilesBaseURL: req.GetHostedFilesBaseUrl(),
	}
	if len(req.GetMetadata()) > 0 {
		ps.Metadata = make(map[string]string, len(req.GetMetadata()))
		for k, v := range req.GetMetadata() {
			ps.Metadata[k] = v
		}
	}
	if sp := req.GetSubagentPolicy(); sp != nil {
		ps.SubagentPolicy = &PersistedSubagentPolicy{
			Enabled:         sp.GetEnabled(),
			MaxDepth:        sp.GetMaxDepth(),
			CurrentDepth:    sp.GetCurrentDepth(),
			MaxConcurrent:   sp.GetMaxConcurrent(),
			AllowedProfiles: append([]string(nil), sp.GetAllowedProfiles()...),
		}
	}
	for _, srv := range req.GetMcpServers() {
		item := PersistedMCPServer{
			Name:                  srv.GetName(),
			URL:                   srv.GetUrl(),
			ApprovalRequiredTools: append([]string(nil), srv.GetApprovalRequiredTools()...),
			AllowedTools:          append([]string(nil), srv.GetAllowedTools()...),
		}
		if len(srv.GetHeaders()) > 0 {
			item.Headers = make(map[string]string, len(srv.GetHeaders()))
			for k, v := range srv.GetHeaders() {
				item.Headers[k] = v
			}
		}
		ps.MCPServers = append(ps.MCPServers, item)
	}
	return ps
}

func (p *PersistedSubagentPolicy) toProto() *harnesspb.SubagentPolicyHint {
	if p == nil {
		return nil
	}
	return &harnesspb.SubagentPolicyHint{
		Enabled:         p.Enabled,
		MaxDepth:        p.MaxDepth,
		CurrentDepth:    p.CurrentDepth,
		MaxConcurrent:   p.MaxConcurrent,
		AllowedProfiles: append([]string(nil), p.AllowedProfiles...),
	}
}

func persistedMCPServersToProto(servers []PersistedMCPServer) []*harnesspb.McpServerConfig {
	out := make([]*harnesspb.McpServerConfig, 0, len(servers))
	for _, s := range servers {
		cfg := &harnesspb.McpServerConfig{
			Name:                  s.Name,
			Url:                   s.URL,
			ApprovalRequiredTools: append([]string(nil), s.ApprovalRequiredTools...),
			AllowedTools:          append([]string(nil), s.AllowedTools...),
		}
		if len(s.Headers) > 0 {
			cfg.Headers = make(map[string]string, len(s.Headers))
			for k, v := range s.Headers {
				cfg.Headers[k] = v
			}
		}
		out = append(out, cfg)
	}
	return out
}
