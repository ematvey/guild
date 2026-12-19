package agentloop

import (
	"regexp"
	"strings"
)

const guildInstructionsToken = "{{GUILD_INSTRUCTIONS}}"

var extraBlankLines = regexp.MustCompile(`\r?\n[\t ]*\r?\n(?:[\t ]*\r?\n)+`)

// DefaultHistoryGuidance is the static, prompt-cache-safe instruction injected
// when Profile policy enables Guild conversation history tools.
const DefaultHistoryGuidance = "Past conversations are not preloaded; recall them on demand with `recent_threads`, `thread_search`, and `thread_history`. Check them whenever the user references earlier chats, prior decisions, or recent work not in the current thread. Use `recent_threads` to orient on recent chats, `thread_search` to find specific topics or identifiers, and `thread_history` (with `around_seq` or `after_seq`) to read surrounding context."

type PromptSections struct {
	SkillsCatalog       string
	LibrariesCatalog    string
	OpenUIGuidance      string
	HistoryGuidance     string
	MachineInstructions string
	SandboxGuidance     string
	RoutineGuidance     string
	DeferredTools       string
}

func AssembleSystemPrompt(base string, sections PromptSections) string {
	var blocks []string
	for _, section := range []string{
		sections.SkillsCatalog,
		sections.LibrariesCatalog,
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
