package hub

import (
	"encoding/json"
	"fmt"
	"strings"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/threads"
)

// ServerFrame is a JSON text frame sent from the server to a WebSocket client.
// Every frame carries a `type` discriminator matching protocol/socket.schema.json.
type ServerFrame struct {
	Type string `json:"type"`

	// Machine / tool RPC fields
	ChatID    string          `json:"chat_id,omitempty"`
	CallID    string          `json:"call_id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments string          `json:"arguments,omitempty"`
	Workdir   string          `json:"workdir,omitempty"`
	Message   string          `json:"message,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	RequestID string          `json:"request_id,omitempty"`
	Op        string          `json:"op,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`

	// Thread list / single chat row / status
	Chats          []threads.ChatRow `json:"chats,omitempty"`
	Chat           *threads.ChatRow  `json:"chat,omitempty"`
	HasMore        *bool             `json:"has_more,omitempty"`
	ProjectHasMore []string          `json:"project_has_more,omitempty"`
	Generating     *bool             `json:"generating,omitempty"`

	// Thread events & thread state
	Seq                 *int64                   `json:"seq,omitempty"`
	Events              []threads.ThreadEventRow `json:"events,omitempty"`
	Text                *string                  `json:"text,omitempty"`
	Thinking            *string                  `json:"thinking,omitempty"`
	Phase               string                   `json:"phase,omitempty"`
	ProjectID           *string                  `json:"project_id,omitempty"`
	ProjectName         *string                  `json:"project_name,omitempty"`
	ProjectMachineLabel *string                  `json:"project_machine_label,omitempty"`
	HasMoreEvents       *bool                    `json:"has_more_events,omitempty"`
	Compacting          *bool                    `json:"compacting,omitempty"`
	CompactionAvailable *bool                    `json:"compaction_available,omitempty"`
	ApprovalMode        string                   `json:"approval_mode,omitempty"`
	Queue               []threads.QueuedInput    `json:"queue,omitempty"`

	// Live stream frame & org event
	GenerationID string          `json:"generation_id,omitempty"`
	MachineID    *string         `json:"machine_id,omitempty"`
	Event        json.RawMessage `json:"event,omitempty"`

	// Presence / workspace / domain lists
	Online               *bool           `json:"online,omitempty"`
	Nodes                json.RawMessage `json:"nodes,omitempty"`
	Projects             json.RawMessage `json:"projects,omitempty"`
	ArchivedProjects     json.RawMessage `json:"archived_projects,omitempty"`
	Machines             json.RawMessage `json:"machines,omitempty"`
	LogoURL              *string         `json:"logo_url,omitempty"`
	Telemetry            *bool           `json:"telemetry,omitempty"`
	RemoteImages         *string         `json:"remote_images,omitempty"`
	ServerVersion        *string         `json:"server_version,omitempty"`
	WebBundle            *string         `json:"web_bundle,omitempty"`
	AssistantOptions     json.RawMessage `json:"assistant_options,omitempty"`
	Agents               json.RawMessage `json:"agents,omitempty"`
	Run                  json.RawMessage `json:"run,omitempty"`
	Steps                json.RawMessage `json:"steps,omitempty"`
	Counts               json.RawMessage `json:"counts,omitempty"`
	RunID                string          `json:"run_id,omitempty"`
	Detail               json.RawMessage `json:"detail,omitempty"`
	Query                json.RawMessage `json:"query,omitempty"`
	Conversations        json.RawMessage `json:"conversations,omitempty"`
	Total                *int            `json:"total,omitempty"`
	AgentID              string          `json:"agent_id,omitempty"`
	Threads              json.RawMessage `json:"threads,omitempty"`
	Routines             json.RawMessage `json:"routines,omitempty"`
	Items                json.RawMessage `json:"items,omitempty"`
	Installs             json.RawMessage `json:"installs,omitempty"`
	Apps                 json.RawMessage `json:"apps,omitempty"`
	Spaces               json.RawMessage `json:"spaces,omitempty"`
	DeletedSpaces        json.RawMessage `json:"deleted_spaces,omitempty"`
	CanCreate            *bool           `json:"can_create,omitempty"`
	SpaceID              string          `json:"space_id,omitempty"`
	DocumentID           string          `json:"document_id,omitempty"`
	Kind                 string          `json:"kind,omitempty"`
	Status               string          `json:"status,omitempty"`
	Space                json.RawMessage `json:"space,omitempty"`
	Document             json.RawMessage `json:"document,omitempty"`
	Version              json.RawMessage `json:"version,omitempty"`
	Folders              json.RawMessage `json:"folders,omitempty"`
	Documents            json.RawMessage `json:"documents,omitempty"`
	Markdown             *string         `json:"markdown,omitempty"`
	Settings             json.RawMessage `json:"settings,omitempty"`
	ChannelID            string          `json:"channel_id,omitempty"`
	Channels             json.RawMessage `json:"channels,omitempty"`
	Channel              json.RawMessage `json:"channel,omitempty"`
	Messages             json.RawMessage `json:"messages,omitempty"`
	Tasks                json.RawMessage `json:"tasks,omitempty"`
	Mentions             json.RawMessage `json:"mentions,omitempty"`
	Resource             string          `json:"resource,omitempty"`
	EntityID             string          `json:"entity_id,omitempty"`
	Data                 json.RawMessage `json:"data,omitempty"`
	RequiredMissingCount *int            `json:"required_missing_count,omitempty"`
	Connections          json.RawMessage `json:"connections,omitempty"`
	MCPClients           json.RawMessage `json:"clients,omitempty"`
	Profiles             json.RawMessage `json:"profiles,omitempty"`
	Harnesses            json.RawMessage `json:"harnesses,omitempty"`
	Integrations         json.RawMessage `json:"integrations,omitempty"`
	Compliance           json.RawMessage `json:"compliance,omitempty"`
	Providers            json.RawMessage `json:"providers,omitempty"`
	Routes               json.RawMessage `json:"routes,omitempty"`
	SCIMTokens           json.RawMessage `json:"scim_tokens,omitempty"`
	Directory            json.RawMessage `json:"directory,omitempty"`
	SCIMBaseURL          string          `json:"scim_base_url,omitempty"`
	Tree                 json.RawMessage `json:"tree,omitempty"`
	User                 json.RawMessage `json:"user,omitempty"`

	// Context occupancy
	Tokens          *int    `json:"tokens,omitempty"`
	ContextLimit    *int    `json:"context_limit,omitempty"`
	SessionID       *string `json:"session_id,omitempty"`
	UsageModel      *string `json:"usage_model,omitempty"`
	UsageModelAlias *string `json:"usage_model_alias,omitempty"`

	// Extra preserves any additional raw fields during fixture round-trip.
	hasNullTokens  bool
	hasNullMachine bool
	hasNullDetail  bool
	hasNullPayload bool
	hasEmptyEvents bool
	hasEmptyChats  bool
	hasEmptyConvs  bool
}

// MarshalJSON encodes ServerFrame preserving protocol-required fields (including explicit nulls/empty arrays).
func (f ServerFrame) MarshalJSON() ([]byte, error) {
	type Alias ServerFrame
	raw, err := json.Marshal(Alias(f))
	if err != nil {
		return nil, err
	}
	if !f.hasNullTokens && !f.hasNullMachine && !f.hasNullDetail && !f.hasNullPayload &&
		!f.hasEmptyEvents && !f.hasEmptyChats && !f.hasEmptyConvs &&
		f.Type != "thread_state" && f.Type != "context_usage" && f.Type != "live_frame" &&
		f.Type != "thread_list" && f.Type != "archived_thread_list" && f.Type != "thread_events" &&
		f.Type != "activity_run" && f.Type != "activity_list" && f.Type != "activity_conversation" &&
		f.Type != "routine_list" && f.Type != "agent_list" && f.Type != "space_list" && f.Type != "space_event" && f.Type != "channel_list" && f.Type != "channel_state" && f.Type != "channel_messages" && f.Type != "channel_tasks" && f.Type != "channel_mentions" && f.Type != "member_connections" && f.Type != "profiles" && f.Type != "admin_profiles" && f.Type != "harnesses" && f.Type != "admin_integrations" && f.Type != "admin_compliance" && f.Type != "admin_llm_config" && f.Type != "admin_identity" {
		return raw, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	switch f.Type {
	case "thread_state":
		if len(f.Events) == 0 {
			m["events"] = json.RawMessage("[]")
		}
		if f.Text == nil {
			m["text"] = json.RawMessage(`""`)
		}
		if f.Thinking == nil {
			m["thinking"] = json.RawMessage(`""`)
		}
		if f.Generating == nil {
			m["generating"] = json.RawMessage("false")
		}
		if f.HasMoreEvents == nil {
			m["has_more_events"] = json.RawMessage("false")
		}
	case "thread_events":
		if len(f.Events) == 0 {
			m["events"] = json.RawMessage("[]")
		}
	case "thread_list", "archived_thread_list":
		if len(f.Chats) == 0 {
			m["chats"] = json.RawMessage("[]")
		}
	case "context_usage":
		delete(m, "session_id")
		if _, ok := m["tokens"]; !ok {
			m["tokens"] = json.RawMessage("null")
		}
		if _, ok := m["usage_model"]; !ok {
			m["usage_model"] = json.RawMessage("null")
		}
		if _, ok := m["usage_model_alias"]; !ok {
			m["usage_model_alias"] = json.RawMessage("null")
		}
	case "live_frame":
		if _, ok := m["machine_id"]; !ok && f.hasNullMachine {
			m["machine_id"] = json.RawMessage("null")
		}
	case "activity_run":
		if _, ok := m["counts"]; !ok {
			m["counts"] = json.RawMessage("null")
		}
	case "activity_list":
		if _, ok := m["conversations"]; !ok {
			m["conversations"] = json.RawMessage("[]")
		}
		if _, ok := m["total"]; !ok {
			m["total"] = json.RawMessage("0")
		}
	case "activity_conversation":
		if _, ok := m["detail"]; !ok {
			m["detail"] = json.RawMessage("null")
		}
	case "routine_list":
		if _, ok := m["routines"]; !ok {
			m["routines"] = json.RawMessage("[]")
		}
	case "agent_list":
		if _, ok := m["agents"]; !ok {
			m["agents"] = json.RawMessage("[]")
		}
	case "space_list":
		if _, ok := m["spaces"]; !ok {
			m["spaces"] = json.RawMessage("[]")
		}
		if f.CanCreate != nil {
			if *f.CanCreate {
				m["can_create"] = json.RawMessage("true")
			} else {
				m["can_create"] = json.RawMessage("false")
			}
		}
	case "space_event":
		if _, ok := m["space_id"]; !ok {
			m["space_id"] = json.RawMessage(`""`)
		}
	case "channel_list":
		if _, ok := m["channels"]; !ok {
			m["channels"] = json.RawMessage("[]")
		}
	case "channel_state":
		if _, ok := m["messages"]; !ok {
			m["messages"] = json.RawMessage("[]")
		}
		if f.HasMore == nil {
			m["has_more"] = json.RawMessage("false")
		}
	case "channel_messages":
		if _, ok := m["messages"]; !ok {
			m["messages"] = json.RawMessage("[]")
		}
	case "channel_tasks":
		if f.ChannelID == "" {
			m["channel_id"] = json.RawMessage("null")
		}
		if _, ok := m["tasks"]; !ok {
			m["tasks"] = json.RawMessage("[]")
		}
	case "channel_mentions":
		if _, ok := m["mentions"]; !ok {
			m["mentions"] = json.RawMessage("[]")
		}
	case "member_connections":
		if _, ok := m["required_missing_count"]; !ok {
			m["required_missing_count"] = json.RawMessage("0")
		}
		if _, ok := m["connections"]; !ok {
			m["connections"] = json.RawMessage("[]")
		}
	case "profiles", "admin_profiles":
		if _, ok := m["profiles"]; !ok {
			m["profiles"] = json.RawMessage("[]")
		}
	case "harnesses":
		if _, ok := m["harnesses"]; !ok {
			m["harnesses"] = json.RawMessage("[]")
		}
	case "admin_integrations":
		if _, ok := m["integrations"]; !ok {
			m["integrations"] = json.RawMessage("[]")
		}
	case "admin_compliance":
		if _, ok := m["compliance"]; !ok {
			m["compliance"] = json.RawMessage("{}")
		}
	case "admin_llm_config":
		if _, ok := m["providers"]; !ok {
			m["providers"] = json.RawMessage("[]")
		}
		if _, ok := m["routes"]; !ok {
			m["routes"] = json.RawMessage("[]")
		}
	case "admin_identity":
		if _, ok := m["providers"]; !ok {
			m["providers"] = json.RawMessage("[]")
		}
		if _, ok := m["scim_tokens"]; !ok {
			m["scim_tokens"] = json.RawMessage("[]")
		}
		if _, ok := m["scim_base_url"]; !ok {
			m["scim_base_url"] = json.RawMessage(`""`)
		}
	}
	if f.hasNullPayload {
		if _, ok := m["payload"]; !ok {
			m["payload"] = json.RawMessage("null")
		}
	}
	if f.hasNullDetail {
		if _, ok := m["detail"]; !ok {
			m["detail"] = json.RawMessage("null")
		}
	}
	return json.Marshal(m)
}

// UnmarshalJSON decodes ServerFrame while tracking explicit nulls needed for exact round-tripping.
func (f *ServerFrame) UnmarshalJSON(data []byte) error {
	type Alias ServerFrame
	var a Alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*f = ServerFrame(a)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err == nil {
		if v, ok := raw["tokens"]; ok && string(v) == "null" {
			f.hasNullTokens = true
		}
		if v, ok := raw["machine_id"]; ok && string(v) == "null" {
			f.hasNullMachine = true
		}
		if v, ok := raw["detail"]; ok && string(v) == "null" {
			f.hasNullDetail = true
		}
		if v, ok := raw["payload"]; ok && string(v) == "null" {
			f.hasNullPayload = true
		}
		if v, ok := raw["events"]; ok && string(v) == "[]" {
			f.hasEmptyEvents = true
		}
		if v, ok := raw["chats"]; ok && string(v) == "[]" {
			f.hasEmptyChats = true
		}
		if v, ok := raw["conversations"]; ok && string(v) == "[]" {
			f.hasEmptyConvs = true
		}
	}
	return nil
}

// StreamEvent represents a streaming delta event inside a live_frame ServerFrame.
type StreamEvent struct {
	Type           string          `json:"type"`
	Content        string          `json:"content,omitempty"`
	Phase          string          `json:"phase,omitempty"`
	MessageID      string          `json:"message_id,omitempty"`
	CostUSD        *float64        `json:"cost_usd,omitempty"`
	TokensIn       *int64          `json:"tokens_in,omitempty"`
	TokensOut      *int64          `json:"tokens_out,omitempty"`
	Code           string          `json:"code,omitempty"`
	Message        string          `json:"message,omitempty"`
	Index          *int            `json:"index,omitempty"`
	ID             string          `json:"id,omitempty"`
	Name           string          `json:"name,omitempty"`
	ArgumentsDelta string          `json:"arguments_delta,omitempty"`
	Call           json.RawMessage `json:"call,omitempty"`
	CallID         string          `json:"call_id,omitempty"`
	Arguments      string          `json:"arguments,omitempty"`
	Executor       string          `json:"executor,omitempty"`
	Kind           string          `json:"kind,omitempty"`
	IsError        *bool           `json:"is_error,omitempty"`
	Approved       *bool           `json:"approved,omitempty"`
	Reason         string          `json:"reason,omitempty"`
}

type streamDoneEvent struct {
	Type      string  `json:"type"`
	MessageID string  `json:"message_id"`
	CostUSD   float64 `json:"cost_usd"`
	TokensIn  int64   `json:"tokens_in"`
	TokensOut int64   `json:"tokens_out"`
}

// MarshalJSON ensures StreamEvent{Type: "done"} always emits every required
// StreamDone field (message_id, cost_usd, tokens_in, tokens_out) while leaving
// all other StreamEvent variants unchanged.
func (e StreamEvent) MarshalJSON() ([]byte, error) {
	if e.Type == "done" {
		out := streamDoneEvent{
			Type:      "done",
			MessageID: e.MessageID,
		}
		if e.CostUSD != nil {
			out.CostUSD = *e.CostUSD
		}
		if e.TokensIn != nil && *e.TokensIn > 0 {
			out.TokensIn = *e.TokensIn
		}
		if e.TokensOut != nil && *e.TokensOut > 0 {
			out.TokensOut = *e.TokensOut
		}
		return json.Marshal(out)
	}
	type alias StreamEvent
	return json.Marshal(alias(e))
}

// ActivityListQuery describes an Activity conversation list subscription in a sync frame.
type ActivityListQuery struct {
	Period     string `json:"period"`
	Query      string `json:"query"`
	Background bool   `json:"background"`
	AgentID    string `json:"agent_id,omitempty"`
	Limit      int    `json:"limit"`
}

// ParseActivityListQuery decodes and validates raw JSON into an ActivityListQuery.
// Returns (nil, nil) when raw is empty or JSON null.
func ParseActivityListQuery(raw json.RawMessage) (*ActivityListQuery, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var q ActivityListQuery
	if err := json.Unmarshal(raw, &q); err != nil {
		return nil, fmt.Errorf("invalid sync activity_list")
	}
	switch q.Period {
	case "24h", "7d", "30d":
	default:
		return nil, fmt.Errorf("invalid sync activity_list period")
	}
	if len(q.Query) > 256 {
		return nil, fmt.Errorf("invalid sync activity_list query length")
	}
	if q.Limit < 1 || q.Limit > 5000 {
		return nil, fmt.Errorf("invalid sync activity_list limit")
	}
	if q.AgentID != "" && !isValidActivityAgentFilter(q.AgentID) {
		return nil, fmt.Errorf("invalid sync activity_list agent_id")
	}
	return &q, nil
}

func isValidActivityAgentFilter(s string) bool {
	if crypto.IsUUID(s) {
		return true
	}
	ns, name, ok := strings.Cut(s, "/")
	if !ok || ns == "" || name == "" || strings.Contains(name, "/") {
		return false
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	return len(s) <= 256
}

// ClientFrame is a JSON text frame sent from a client or paired Machine to the server.
type ClientFrame struct {
	Type           string          `json:"type"`
	ChatID         *string         `json:"chat_id,omitempty"`
	ChannelID      *string         `json:"channel_id,omitempty"`
	RunID          *string         `json:"run_id,omitempty"`
	ActivityChatID *string         `json:"activity_chat_id,omitempty"`
	ActivityList   json.RawMessage `json:"activity_list,omitempty"`
	RequestID      string          `json:"request_id,omitempty"`
	OK             *bool           `json:"ok,omitempty"`
	Payload        json.RawMessage `json:"payload,omitempty"`
	Error          string          `json:"error,omitempty"`
	CallID         string          `json:"call_id,omitempty"`
	Content        string          `json:"content,omitempty"`
	IsError        *bool           `json:"is_error,omitempty"`
	Meta           json.RawMessage `json:"meta,omitempty"`
	Images         []string        `json:"images,omitempty"`
}

// DeferredUntilSync classifies every ServerFrame tag for the sync_begin..sync_done gate.
// True means the frame describes live change and is held until sync_done drains the buffer.
var DeferredUntilSync = map[string]bool{
	"hello":                     false,
	"displaced":                 false,
	"auth_required":             false,
	"tool_dispatch":             false,
	"tool_cancel":               false,
	"harness_control":           false,
	"error":                     true,
	"machine_request":           false,
	"thread_list":               false,
	"chat_status":               true,
	"thread_events":             false,
	"sync_begin":                false,
	"thread_state":              false,
	"sync_done":                 false,
	"pong":                      false,
	"live_frame":                true,
	"org_event":                 true,
	"subagent_tree":             true,
	"machine_status":            false,
	"archived_thread_list":      false,
	"project_list":              false,
	"machine_list":              false,
	"workspace_identity":        false,
	"member_profile":            false,
	"profiles":                  false,
	"admin_profiles":            false,
	"harnesses":                 false,
	"admin_integrations":        false,
	"admin_compliance":          false,
	"admin_llm_config":          false,
	"admin_identity":            false,
	"agent_list":                false,
	"agent_run":                 false,
	"activity_run":              false,
	"activity_run_unavailable":  false,
	"activity_conversation":     false,
	"activity_list":             false,
	"activity_list_unavailable": false,
	"agent_threads":             false,
	"agent_routines":            false,
	"routine_list":              false,
	"skill_catalog":             false,
	"app_list":                  false,
	"space_list":                false,
	"space_event":               false,
	"channel_list":              false,
	"channel_state":             false,
	"channel_messages":          true,
	"channel_tasks":             true,
	"channel_mentions":          true,
	"workspace_sync":            true,
	"member_connections":        false,
	"mcp_server_clients":        false,
	"chat_tree":                 true,
	"chat_row":                  false,
	"chat_deleted":              false,
	"context_usage":             true,
}

// IsDeferredUntilSync reports whether frameType is held while a sync bracket is open.
func IsDeferredUntilSync(frameType string) bool {
	return DeferredUntilSync[frameType]
}

// ParseClientFrame validates and decodes an untrusted client JSON frame.
// Returns (nil, error) on unknown tags or malformed required fields.
func ParseClientFrame(data []byte) (*ClientFrame, error) {
	var f ClientFrame
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	switch f.Type {
	case "ping":
		return &f, nil
	case "sync":
		if f.ChatID != nil && *f.ChatID != "" && !crypto.IsUUID(*f.ChatID) {
			return nil, fmt.Errorf("invalid sync chat_id")
		}
		if f.ChannelID != nil && *f.ChannelID != "" && !crypto.IsUUID(*f.ChannelID) {
			return nil, fmt.Errorf("invalid sync channel_id")
		}
		if f.RunID != nil && *f.RunID != "" && !crypto.IsUUID(*f.RunID) {
			return nil, fmt.Errorf("invalid sync run_id")
		}
		if f.ActivityChatID != nil && *f.ActivityChatID != "" && !crypto.IsUUID(*f.ActivityChatID) {
			return nil, fmt.Errorf("invalid sync activity_chat_id")
		}
		if _, err := ParseActivityListQuery(f.ActivityList); err != nil {
			return nil, err
		}
		return &f, nil
	case "read":
		if f.ChatID == nil || !crypto.IsUUID(*f.ChatID) {
			return nil, fmt.Errorf("invalid read chat_id")
		}
		return &f, nil
	case "machine_response":
		if f.RequestID == "" || f.OK == nil {
			return nil, fmt.Errorf("invalid machine_response")
		}
		return &f, nil
	case "harness_event":
		if f.RequestID == "" {
			return nil, fmt.Errorf("invalid harness_event")
		}
		return &f, nil
	case "tool_result":
		if f.ChatID == nil || !crypto.IsUUID(*f.ChatID) || f.CallID == "" || f.IsError == nil {
			return nil, fmt.Errorf("invalid tool_result")
		}
		return &f, nil
	default:
		return nil, fmt.Errorf("unknown client frame type %q", f.Type)
	}
}

// SerializeServerFrame encodes a ServerFrame to JSON bytes.
func SerializeServerFrame(frame ServerFrame) ([]byte, error) {
	return json.Marshal(frame)
}

// ThreadStateFrame converts a threads.ThreadStateCapture into a ServerFrame.
func ThreadStateFrame(c *threads.ThreadStateCapture) ServerFrame {
	seq := c.Seq
	txt := c.Text
	think := c.Thinking
	gen := c.Generating
	hasMore := c.HasMoreEvents
	compacting := c.Compacting
	compAvail := c.CompactionAvailable
	events := c.Events
	if events == nil {
		events = make([]threads.ThreadEventRow, 0)
	}
	f := ServerFrame{
		Type:                "thread_state",
		ChatID:              c.ChatID,
		Seq:                 &seq,
		Events:              events,
		Text:                &txt,
		Thinking:            &think,
		Generating:          &gen,
		Phase:               c.Phase,
		ProjectID:           c.ProjectID,
		ProjectName:         c.ProjectName,
		ProjectMachineLabel: c.ProjectMachineLabel,
		HasMoreEvents:       &hasMore,
		Compacting:          &compacting,
		CompactionAvailable: &compAvail,
		ApprovalMode:        c.ApprovalMode,
		Queue:               c.Queue,
	}
	return f
}

// ContextUsageFrame builds a context_usage ServerFrame.
func ContextUsageFrame(chatID string, tokens, limit *int, sessionID, model *string) ServerFrame {
	f := ServerFrame{
		Type:         "context_usage",
		ChatID:       chatID,
		Tokens:       tokens,
		ContextLimit: limit,
		SessionID:    sessionID,
		UsageModel:   model,
	}
	if tokens == nil {
		f.hasNullTokens = true
	}
	return f
}

// BoolPtr returns a pointer to b.
func BoolPtr(b bool) *bool { return &b }

// Int64Ptr returns a pointer to n.
func Int64Ptr(n int64) *int64 { return &n }

// StrPtr returns a pointer to s.
func StrPtr(s string) *string { return &s }
