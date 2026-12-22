package agentloop

import (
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
		sections.SkillsCatalog,
		sections.SpacesCatalog,
		sections.OpenUIGuidance,
		sections.HistoryGuidance,
		sections.MachineInstructions,
		sections.SandboxGuidance,
		sections.RoutineGuidance,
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
