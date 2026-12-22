package agentloop

import (
	"regexp"
	"strings"
)

const guildInstructionsToken = "{{GUILD_INSTRUCTIONS}}"

var extraBlankLines = regexp.MustCompile(`\r?\n[\t ]*\r?\n(?:[\t ]*\r?\n)+`)

// DefaultCommunicationGuidance is the static, prompt-cache-safe instruction
// injected on every turn so assistant replies stay user-facing and never leak
// internal IDs, schema fields, tool names, or backend details.
const DefaultCommunicationGuidance = "## Response style\n" +
	"Write for the user in plain, natural product language. Never disclose internal or technical implementation details in user-facing replies, questions, UI labels, or summaries unless the user explicitly asks for them:\n" +
	"- Never include internal UUIDs or IDs (space IDs, document IDs, chat/thread IDs, project IDs, run IDs, tool call IDs, etc.) in visible prose — refer to spaces, documents, projects, chats, and tasks by their human-readable names (keeping IDs strictly inside tool calls and Markdown links).\n" +
	"- Never mention raw schema/API field names, flags, or enum values (such as `agent_writable`, `auto_search`, `space_id`, `document_id`, `chunk_index`, `kind='project'`, or `NO_REPLY`) — describe capabilities naturally (for example, \"editable\" instead of `agent_writable`).\n" +
	"- Never mention internal tool names, MCP server names, sandbox paths (such as `/data/workspace`), system prompt instructions, or backend infrastructure (such as Restate, NATS, Substrate, PostgreSQL, S3, or gateway internals).\n" +
	"- Keep tool calls, search queries, and internal lookup mechanics behind the scenes; share only the clear outcome."

// DefaultHistoryGuidance is the static, prompt-cache-safe instruction injected
// when Profile policy enables Guild conversation history tools.
const DefaultHistoryGuidance = "Past conversations are not preloaded; recall them on demand with `recent_threads`, `thread_search`, and `thread_history`. Check them whenever the user references earlier chats, prior decisions, or recent work not in the current thread. Use `recent_threads` to orient on recent chats, `thread_search` to find specific topics or identifiers, and `thread_history` (with `around_seq` or `after_seq`) to read surrounding context. Refer to recalled chats by their title or topic rather than internal IDs or tool names."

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
}

func AssembleSystemPrompt(base string, sections PromptSections) string {
	var blocks []string
	for _, section := range []string{
		sections.CommunicationGuidance,
		sections.SkillsCatalog,
		sections.SpacesCatalog,
		sections.OpenUIGuidance,
		sections.HistoryGuidance,
		sections.MachineInstructions,
		sections.SandboxGuidance,
		sections.RoutineGuidance,
		sections.DeferredTools,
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
