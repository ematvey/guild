package kagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"guild.dev/server/internal/config"
)

const titleSystemPrompt = "You name conversations. Reply with a title of 3 to 6 words in the language of the user's message. Return only the title: no quotes, no trailing punctuation, no explanation."

var reTitlePrefix = regexp.MustCompile(`(?i)^title\s*:\s*`)

// DeriveTitleFromMessage cleans and bounds a raw string into a concise Thread title.
func DeriveTitleFromMessage(raw string) string {
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		collapsed := strings.Join(strings.Fields(trimmed), " ")
		if utf8.RuneCountInString(collapsed) > 80 {
			runes := []rune(collapsed)
			return string(runes[:79]) + "…"
		}
		return collapsed
	}
	return ""
}

// CleanGeneratedTitle strips model wrappers, quotes, and trailing punctuation.
func CleanGeneratedTitle(raw string) string {
	var first string
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(line); t != "" {
			first = t
			break
		}
	}
	stripped := reTitlePrefix.ReplaceAllString(first, "")
	stripped = strings.Trim(stripped, "\"'`“”")
	stripped = strings.TrimRight(stripped, ".;:,")
	stripped = strings.TrimSpace(stripped)
	return DeriveTitleFromMessage(stripped)
}

// GenerateThreadTitle runs a bounded chat-completions call when titleCfg is configured,
// falling back to the first nonblank message line when unset.
func GenerateThreadTitle(ctx context.Context, firstMessage string, titleCfg *config.TitleModelConfig, httpClient *http.Client) (string, error) {
	if titleCfg == nil || strings.TrimSpace(titleCfg.URL) == "" || strings.TrimSpace(titleCfg.Model) == "" {
		return DeriveTitleFromMessage(firstMessage), nil
	}
	prompt := firstMessage
	if len(prompt) > 2000 {
		prompt = prompt[:2000]
	}
	body, _ := json.Marshal(map[string]any{
		"model": titleCfg.Model,
		"messages": []map[string]string{
			{"role": "system", "content": titleSystemPrompt},
			{"role": "user", "content": prompt},
		},
		"max_tokens": 256,
	})
	reqCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, titleCfg.URL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := httpClient
	if hc == nil {
		hc = &http.Client{Timeout: 12 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("title gateway returned HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return DeriveTitleFromMessage(firstMessage), nil
	}
	cleaned := CleanGeneratedTitle(parsed.Choices[0].Message.Content)
	if cleaned == "" {
		return DeriveTitleFromMessage(firstMessage), nil
	}
	return cleaned, nil
}
