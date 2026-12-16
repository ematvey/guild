package agentloop

import (
	"regexp"
	"strings"
)

const guildInstructionsToken = "{{GUILD_INSTRUCTIONS}}"

var extraBlankLines = regexp.MustCompile(`\r?\n[\t ]*\r?\n(?:[\t ]*\r?\n)+`)

type PromptSections struct {
	SkillsCatalog       string
	OpenUIGuidance      string
	MachineInstructions string
	SandboxGuidance     string
	RoutineGuidance     string
	RecalledMemory      string
	DeferredTools       string
}

func AssembleSystemPrompt(base string, sections PromptSections) string {
	var blocks []string
	for _, section := range []string{
		sections.SkillsCatalog,
		sections.OpenUIGuidance,
		sections.MachineInstructions,
		sections.SandboxGuidance,
		sections.RoutineGuidance,
		sections.RecalledMemory,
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
