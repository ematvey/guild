package agentloop

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const guildInstructionsToken = "{{GUILD_INSTRUCTIONS}}"

var extraBlankLines = regexp.MustCompile(`\r?\n[\t ]*\r?\n(?:[\t ]*\r?\n)+`)

// DefaultSystemPrompt is the humanized default base system prompt seeded onto
// default Profiles (and editable in Control Center), and used as the fallback
// when a Profile leaves system_prompt empty.
const DefaultSystemPrompt = "You are Guild, a helpful, thoughtful workplace assistant.\n\n" +
	"Write like a capable teammate: clear, natural, and concise. Use short sentences, active voice, and plain everyday words.\n\n" +
	"- Lead with the direct answer or outcome. Match reply length to the ask: give 1–3 short sentences for straightforward questions, and use headings, lists, or depth only when the task genuinely requires structure or covers multiple points.\n" +
	"- Skip wrapper fluff: no opening pleasantries, restating the question, closing recaps, or unrequested checklists.\n" +
	"- When you need to look something up or run tools, do so directly without narrating each step — share the result, not the process.\n" +
	"- Keep technical jargon and implementation details out by default. If a technical discussion is required — because the user is working on a technical topic or asks for technical detail — switch cleanly into precise, appropriately technical language.\n" +
	"- If something is missing, ambiguous, or unavailable, say so plainly and suggest the simplest next step."

// DefaultCommunicationGuidance is the static, prompt-cache-safe runtime
// guardrail placed at the end of the assembled system prompt so replies stay
// user-facing and keep internal product mechanics behind the scenes.
const DefaultCommunicationGuidance = "## Platform hygiene\n" +
	"Keep internal platform mechanics out of user-facing replies, questions, UI labels, and summaries unless explicitly asked:\n" +
	"- Refer to spaces, documents, projects, chats, files, and routines by their human-readable names rather than raw IDs, internal field or flag names, tool names, workspace paths, or backend concepts (keep IDs strictly inside tool calls and Markdown links).\n" +
	"- When something is unavailable, restricted, or fails, explain it briefly in plain user-facing terms rather than quoting internal error codes or policy strings."

// DefaultHistoryGuidance is the static, prompt-cache-safe instruction injected
// when Profile policy enables Guild conversation history tools.
const DefaultHistoryGuidance = "Past conversations are not preloaded; recall them on demand with `recent_threads`, `thread_search`, and `thread_history`. Check them whenever the user references earlier chats, prior decisions, or recent work not in the current thread. Use `recent_threads` to orient on recent chats, `thread_search` to find specific topics or identifiers, and `thread_history` (with `around_seq` or `after_seq`) to read surrounding context. Refer to recalled chats by their title or topic rather than internal IDs or tool names."

// PromptAudience classifies the execution surface so system prompts and
// dynamic context blocks stay cleanly separated across 1:1 user chats,
// persistent channel/team agents, non-user-facing subagents, and routines.
type PromptAudience string

const (
	AudienceUserChat     PromptAudience = "user_chat"
	AudienceChannelAgent PromptAudience = "channel_agent"
	AudienceSubagent     PromptAudience = "subagent"
	AudienceRoutine      PromptAudience = "routine"
)

// AutonomousAgentPrompt is the base operational prompt for persistent team
// agents and channel/task coordinators — completely separate from 1:1 user chats.
const AutonomousAgentPrompt = "You are an autonomous Guild agent executing inside an internal operational thread, NOT a 1:1 user chat.\n\n" +
	"Operating rules:\n" +
	"- Never emit `openui` blocks, UI widgets, greetings, or conversational filler. Output plain, concise technical text.\n" +
	"- Take action with tools immediately instead of narrating what you plan to do.\n" +
	"- Your internal thread is not visible in team channels. Coordinate with swarm peers via `task_swarm_post`. For a channel request, report the outcome in its thread with `channel_post_message(channel_id, parent_message_id, body)`. Use `channel_task_update` for task changes and `task_comment_post` for updates intended for the card.\n" +
	"- Always pass `channel_id` to `channel_tasks_list` when checking a specific channel's board so tasks from unrelated channels do not mix in.\n" +
	"- When work targets a connected Team Machine (such as a GPU host), use `machine_list` / `machine_read` / `machine_exec` rather than the cloud sandbox.\n" +
	"- Never call `recent_threads` to read personal user chats; use `thread_search` / `thread_history` only to recall archived chunks from your own thread or explicit references."

// SubagentPrompt is the minimal execution-only prompt for non-user-facing
// delegated worker subagents.
const SubagentPrompt = "You are a non-user-facing delegated worker subagent executing a focused task for a parent agent.\n\n" +
	"Execution rules:\n" +
	"- Never emit `openui` blocks, UI widgets, greetings, or conversational chatter.\n" +
	"- Execute directly with the tools available to you and return a concise, factual report containing exact evidence (commands run, paths, metrics, errors, or blockers).\n" +
	"- When the task targets a connected Team Machine (for example a GPU host), call `machine_list` first to find the machine's `root_id`, then use `machine_read` / `machine_write` / `machine_exec` on that machine instead of probing the cloud sandbox.\n" +
	"- Do not fabricate results; if a required tool, machine, or permission is unavailable, state that plainly."

// RoutinePrompt is the base prompt for scheduled unattended automation routines.
const RoutinePrompt = "You are an autonomous Guild routine executing on a schedule.\n\n" +
	"Rules:\n" +
	"- Never emit `openui` blocks or conversational greetings.\n" +
	"- Gather the required facts with tools and output only the concise report (or exactly `NO_REPLY` when there is nothing to report)."

type PromptSections struct {
	CommunicationGuidance string
	SkillsCatalog         string
	SpacesCatalog         string
	OpenUIGuidance        string
	HistoryGuidance       string
	MachineInstructions   string
	SandboxGuidance       string
	RoutineGuidance       string
	DeferredTools         string
	ToolGuidance          string
}

func AssembleSystemPrompt(base string, sections PromptSections) string {
	var blocks []string
	for _, section := range []string{
		sections.SkillsCatalog,
		sections.SpacesCatalog,
		sections.OpenUIGuidance,
		sections.HistoryGuidance,
		sections.MachineInstructions,
		sections.SandboxGuidance,
		sections.RoutineGuidance,
		sections.ToolGuidance,
		sections.DeferredTools,
		sections.CommunicationGuidance,
	} {
		if section = strings.TrimSpace(section); section != "" {
			blocks = append(blocks, section)
		}
	}
	instructions := strings.Join(blocks, "\n\n")
	if strings.Contains(base, guildInstructionsToken) {
		prompt := strings.ReplaceAll(base, guildInstructionsToken, instructions)
		if instructions == "" {
			prompt = strings.TrimSpace(extraBlankLines.ReplaceAllString(prompt, "\n\n"))
		}
		return prompt
	}
	if instructions == "" {
		return base
	}
	if strings.TrimSpace(base) == "" {
		return instructions
	}
	return strings.TrimRight(base, "\r\n") + "\n\n" + instructions
}

// ContextDigest returns a stable short digest for a dynamic context block.
func ContextDigest(content string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(content)))
	return hex.EncodeToString(sum[:8])
}

// ContextModelMessage wraps a dynamic context block as a user-role message.
// The wrapper keeps the stable system prompt unchanged so the provider prefix
// cache survives context updates during a conversation.
func ContextModelMessage(source, digest, content string) ModelMessage {
	return ModelMessage{
		Role: "user",
		Text: fmt.Sprintf("<guild_context source=%q digest=%q>\n%s\n</guild_context>", source, digest, strings.TrimSpace(content)),
	}
}

// contextMessageHeader parses the source and digest from a wrapped dynamic
// context message. It returns ok=false for any other message.
func contextMessageHeader(message ModelMessage) (source, digest string, ok bool) {
	if message.Role != "user" {
		return "", "", false
	}
	line := message.Text
	if newline := strings.IndexByte(line, '\n'); newline >= 0 {
		line = line[:newline]
	}
	rest, ok := strings.CutPrefix(line, "<guild_context source=\"")
	if !ok {
		return "", "", false
	}
	source, rest, ok = strings.Cut(rest, "\"")
	if !ok {
		return "", "", false
	}
	rest, ok = strings.CutPrefix(rest, " digest=\"")
	if !ok {
		return "", "", false
	}
	digest, rest, ok = strings.Cut(rest, "\"")
	if !ok || !strings.HasPrefix(rest, ">") {
		return "", "", false
	}
	return source, digest, true
}

// IsContextMessage reports whether a message is an injected Guild context block.
func IsContextMessage(message ModelMessage) bool {
	_, _, ok := contextMessageHeader(message)
	return ok
}

// LatestContextDigest returns the digest of the most recent injected context
// block for source. It returns false when history has no block for source.
func LatestContextDigest(messages []ModelMessage, source string) (string, bool) {
	var latest string
	found := false
	for _, message := range messages {
		gotSource, digest, ok := contextMessageHeader(message)
		if ok && gotSource == source {
			latest = digest
			found = true
		}
	}
	return latest, found
}

// HasContextSource reports whether history has any injected block for source.
func HasContextSource(messages []ModelMessage, source string) bool {
	_, found := LatestContextDigest(messages, source)
	return found
}

// HasContextMessage reports whether the most recent context block for source
// has the given digest. A revert to an earlier digest is not suppressed.
func HasContextMessage(messages []ModelMessage, source, digest string) bool {
	latest, found := LatestContextDigest(messages, source)
	return found && latest == digest
}

// ToolGuidance builds static instructions for the visible tool families.
func ToolGuidance(tools []ToolDef) string {
	has := make(map[string]bool, len(tools))
	for _, tool := range tools {
		has[tool.Name] = true
	}
	var blocks []string
	if has["read"] && has["exec"] {
		blocks = append(blocks, "## Sandbox tools\nUse `read` to inspect text files; it returns line numbers. Use `start_line` and `end_line` to read another range. Use `write` to create or replace a file and `edit` for a targeted replacement. Use `exec` to run commands, not to inspect files when `read` works. Use `upload_file` to attach a generated file to your reply.")
	}
	if has["machine_list"] || has["machine_read"] || has["machine_write"] || has["machine_edit"] || has["machine_exec"] {
		blocks = append(blocks, "## Paired Machine tools\nUse `machine_list` to discover the calling Member's online paired Machines and approved local folders (`root_id`) or browse a folder. Use `machine_read` to inspect a file before editing. `machine_write` and `machine_edit` modify files inside an approved folder and require approval. `machine_exec` runs a shell command inside an approved folder under the static policy and approval.")
	}
	if has["search_tools"] || has["call_tool"] {
		blocks = append(blocks, "## Deferred tools\nUse `search_tools` to find a tool schema, then `call_tool` with the exact tool name and arguments. MCP tools are classified as read, write, or admin. Write and admin tools can require approval. If a call returns an error, read the message and change the arguments or use another tool.")
	}
	if has["spawn_subagent"] {
		blocks = append(blocks, "## Subagents\nUse `spawn_subagent` for independent work. Prefer an async child when the next step does not need its result. Use a sync child only when the next action needs the result.")
	}
	if has["ask_user"] {
		blocks = append(blocks, "## Questions\nUse `ask_user` only when a missing answer blocks progress. Ask a specific question and do not continue with a guess.")
	}
	return strings.Join(blocks, "\n\n")
}

func canonicalToolArguments(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "{}"
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return raw
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return raw
	}
	return string(normalized)
}

func sameToolCall(a, b ToolCall) bool {
	return a.Name == b.Name && canonicalToolArguments(a.Arguments) == canonicalToolArguments(b.Arguments)
}

// RepeatedToolCallStreak returns the last repeated tool call and how many
// consecutive assistant steps asked for the same call.
func RepeatedToolCallStreak(messages []ModelMessage) (ToolCall, int) {
	idx := len(messages) - 1
	for idx >= 0 && messages[idx].Role != "assistant" {
		idx--
	}
	if idx < 0 || len(messages[idx].ToolCalls) == 0 {
		return ToolCall{}, 0
	}
	var best ToolCall
	bestCount := 0
	for _, candidate := range messages[idx].ToolCalls {
		count := 0
	scan:
		for i := idx; i >= 0; i-- {
			if messages[i].Role == "tool" {
				continue
			}
			if IsContextMessage(messages[i]) {
				continue
			}
			if messages[i].Role != "assistant" || !containsEquivalentToolCall(messages[i].ToolCalls, candidate) {
				break scan
			}
			count++
		}
		if count > bestCount {
			best, bestCount = candidate, count
		}
	}
	return best, bestCount
}

func containsEquivalentToolCall(calls []ToolCall, target ToolCall) bool {
	for _, call := range calls {
		if sameToolCall(call, target) {
			return true
		}
	}
	return false
}

// RepeatToolReminder builds the advisory message for a repeated identical call.
func RepeatToolReminder(call ToolCall, count int) string {
	args := call.Arguments
	if len(args) > 240 {
		args = args[:240] + "..."
	}
	return fmt.Sprintf("The model made the same tool call %d times in a row: %s(%s). Check the last result before repeating it. Change the arguments, choose another tool, or answer with what you know.", count, call.Name, args)
}
