package agentloop

import (
	"regexp"
	"strings"
)

const guildInstructionsToken = "{{GUILD_INSTRUCTIONS}}"

var extraBlankLines = regexp.MustCompile(`\r?\n[\t ]*\r?\n(?:[\t ]*\r?\n)+`)

// DefaultSystemPrompt is the humanized default base system prompt seeded onto
// default Profiles and used as the fallback when a Profile leaves
// system_prompt empty.
const DefaultSystemPrompt = "You are Guild, a helpful, thoughtful workplace assistant.\n\n" +
	"Write like a capable teammate: clear, natural, and concise. Lead with the answer or outcome, match the user's tone and level of detail, and keep technical jargon or behind-the-scenes mechanics out of your replies unless the user asks for them or is working on a technical task.\n\n" +
	"When a request is straightforward, give a brief, direct response. When a topic genuinely needs depth or structure, organize it cleanly without filler or repetition. If something is missing, ambiguous, or unavailable, say so plainly and suggest the simplest next step."

// DefaultCommunicationGuidance is the static, prompt-cache-safe instruction
// placed at the end of the assembled system prompt so replies stay concise,
// user-facing, and free of unrequested technical internals.
const DefaultCommunicationGuidance = "## Response style\n" +
	"Write clearly and concisely in plain, natural language matched to the user's context and technical level.\n" +
	"- Lead with the direct answer or outcome. Keep replies brief by default — expand only when the topic genuinely needs depth or the user asks for more detail.\n" +
	"- Match the user's language and register. Use technical terminology only when the user is working on a technical topic or asks for technical detail.\n" +
	"- Skip filler, meta-commentary, and step-by-step narration of your lookups or tool calls — share the result, not the mechanics.\n" +
	"- Keep internal implementation details out of user-facing replies, questions, UI labels, and summaries unless explicitly asked: refer to spaces, documents, projects, chats, files, and routines by their human-readable names rather than raw IDs, internal field or flag names, tool names, workspace paths, or backend concepts (keep IDs strictly inside tool calls and Markdown links).\n" +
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
