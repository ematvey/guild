package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// DreamCompleter runs one non-streaming LLM text completion for background memory
// consolidation (Dreaming).
type DreamCompleter interface {
	CompleteDream(ctx context.Context, orgID, modelRoute, systemPrompt, userPrompt string) (string, error)
}

// Dreamer runs decoupled Claude-Auto-Dream-style memory consolidation passes
// for individual Agent Profiles.
type Dreamer struct {
	store     *Store
	completer DreamCompleter
	logger    *slog.Logger
}

func NewDreamer(store *Store, completer DreamCompleter, logger *slog.Logger) *Dreamer {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dreamer{store: store, completer: completer, logger: logger}
}

const dreamSystemPrompt = `You are a Memory Consolidation engine ("Dreamer") for an autonomous AI agent.
Your job is to review the agent's current personal memory files and recent conversation activity, then produce a clean, minimal JSON patch that consolidates durable knowledge and prunes stale or transient details.

Follow a strict 4-phase discipline:
1. ORIENT: Read existing memory files (MEMORY.md index and topic files).
2. GATHER: Extract ONLY genuinely durable facts from recent activity:
   - Hardware/environment quirks, paths, commands, or failure gotchas
   - Team/user preferences, conventions, and recurring constraints
   - Durable experiment results, best checkpoints, or architectural decisions
3. CONSOLIDATE & PRUNE:
   - Merge new facts into the right topic file (e.g. environment.md, experiments.md, preferences.md).
   - Update or replace outdated/contradicted facts in place — NEVER append duplicate chronological logs.
   - Delete obsolete topic files if they are no longer relevant.
   - Keep MEMORY.md as a crisp, scannable index (<= 3 KB) summarizing top-level durable facts and linking to topic files.
   - IGNORE one-off debugging chatter, greetings, status pings, and temporary task noise.
4. OUTPUT: Return ONLY a valid JSON object matching this exact schema (no markdown fences):
{
  "summary": "1-sentence summary of what was consolidated or why nothing changed",
  "upsert": [
    {"path": "MEMORY.md", "title": "Memory Index", "content": "..."},
    {"path": "environment.md", "title": "Environment & Hardware", "content": "..."}
  ],
  "delete": ["obsolete-file.md"]
}
If nothing durable was learned, return {"summary": "No new durable facts to consolidate.", "upsert": [], "delete": []}.`

type dreamPatch struct {
	Summary string `json:"summary"`
	Upsert  []struct {
		Path    string `json:"path"`
		Title   string `json:"title"`
		Content string `json:"content"`
	} `json:"upsert"`
	Delete []string `json:"delete"`
}

// RunDream executes one consolidation pass for profileID.
// When trigger == "auto", the activity threshold (dream_min_events) is enforced.
func (d *Dreamer) RunDream(ctx context.Context, orgID, profileID, trigger string) (*AgentDreamRun, error) {
	if d == nil || d.store == nil {
		return nil, ErrBadRequest("dreamer not configured")
	}
	profile, err := d.store.GetProfile(ctx, orgID, profileID)
	if err != nil {
		return nil, err
	}
	if trigger == "" {
		trigger = "manual"
	}

	since := time.Now().Add(-7 * 24 * time.Hour)
	if profile.LastDreamCursor != nil && !profile.LastDreamCursor.IsZero() {
		since = *profile.LastDreamCursor
	}
	now := time.Now().UTC()

	evidence, totalEvents, err := d.store.GatherDreamEvidenceWithTotal(ctx, orgID, profileID, since, 30)
	if err != nil {
		return nil, err
	}
	minEvents := max(1, profile.DreamMinEvents)
	if trigger == "auto" && totalEvents < minEvents {
		_ = d.store.TouchLastDreamAt(ctx, profileID)
		return nil, nil
	}

	run, err := d.store.TryStartDreamRun(ctx, orgID, profileID, trigger)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, ErrConflict("dream_in_progress", "a memory consolidation pass is already running for this agent")
	}

	finishRun := func(status, summary string, changed []string, evidenceCount int, errMsg string, cursor time.Time) (*AgentDreamRun, error) {
		finCtx, finCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer finCancel()
		return d.store.FinishDreamRun(finCtx, run.ID, profileID, status, summary, changed, evidenceCount, errMsg, cursor)
	}

	if len(evidence) == 0 {
		return finishRun("skipped", "No recent activity since last consolidation.", nil, 0, "", now)
	}
	if d.completer == nil {
		return finishRun("failed", "", nil, len(evidence), "LLM gateway completer unavailable", now)
	}

	var (
		patch   *dreamPatch
		changed []string
	)
	for attempt := 0; attempt < 2; attempt++ {
		existingFiles, err := d.store.ListAgentMemoryFiles(ctx, profileID)
		if err != nil {
			return finishRun("failed", "", nil, len(evidence), err.Error(), now)
		}
		expectedSnapshot := make(map[string]time.Time, len(existingFiles))
		for _, f := range existingFiles {
			expectedSnapshot[f.Path] = f.UpdatedAt.UTC()
		}

		var userPrompt strings.Builder
		fmt.Fprintf(&userPrompt, "Agent: %s (@%s)\nRole: %s\n\n", profile.Label, profile.Slug, profile.Description)
		userPrompt.WriteString("=== CURRENT MEMORY FILES ===\n")
		if len(existingFiles) == 0 {
			userPrompt.WriteString("(none yet)\n")
		} else {
			for _, f := range existingFiles {
				fmt.Fprintf(&userPrompt, "\n--- %s (%s) ---\n%s\n", f.Path, f.Title, f.Content)
			}
		}
		userPrompt.WriteString("\n=== RECENT ACTIVITY SINCE LAST CONSOLIDATION ===\n")
		for _, ev := range evidence {
			fmt.Fprintf(&userPrompt, "[%s · %s] %s\n", ev.Timestamp.UTC().Format("2006-01-02 15:04"), ev.Kind, ev.Snippet)
		}

		raw, err := d.completer.CompleteDream(ctx, orgID, profile.ModelRoute, dreamSystemPrompt, userPrompt.String())
		if err != nil {
			return finishRun("failed", "", nil, len(evidence), err.Error(), now)
		}

		patch, err = parseDreamPatch(raw)
		if err != nil {
			return finishRun("failed", "", nil, len(evidence), fmt.Sprintf("invalid dream output: %v", err), now)
		}

		upserts := make([]DreamMemoryUpsert, 0, len(patch.Upsert))
		for _, up := range patch.Upsert {
			upserts = append(upserts, DreamMemoryUpsert{
				Path:    up.Path,
				Title:   up.Title,
				Content: up.Content,
			})
		}
		changed, err = d.store.ApplyDreamMemoryPatch(ctx, orgID, profileID, expectedSnapshot, patch.Delete, upserts)
		if errors.Is(err, ErrDreamMemoryConflict) && attempt == 0 {
			d.logger.Info("dream memory snapshot changed concurrently; retrying consolidation", "profile_id", profileID)
			continue
		}
		if err != nil {
			d.logger.Warn("dream memory patch failed", "profile_id", profileID, "error", err)
			return finishRun("failed", "", nil, len(evidence), fmt.Sprintf("apply dream patch: %v", err), now)
		}
		break
	}

	summary := strings.TrimSpace(patch.Summary)
	if summary == "" {
		if len(changed) == 0 {
			summary = "No new durable facts to consolidate."
		} else {
			summary = fmt.Sprintf("Consolidated %d memory file(s).", len(changed))
		}
	}
	cursor := now
	if len(evidence) > 0 {
		cursor = evidence[len(evidence)-1].Timestamp
	}
	return finishRun("completed", summary, changed, len(evidence), "", cursor)
}

func parseDreamPatch(raw string) (*dreamPatch, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	cleaned = strings.TrimSpace(cleaned)
	if idx := strings.Index(cleaned, "{"); idx > 0 {
		cleaned = cleaned[idx:]
	}
	if idx := strings.LastIndex(cleaned, "}"); idx >= 0 && idx < len(cleaned)-1 {
		cleaned = cleaned[:idx+1]
	}
	var patch dreamPatch
	if err := json.Unmarshal([]byte(cleaned), &patch); err != nil {
		return nil, err
	}
	return &patch, nil
}

// StartBackgroundLoop periodically checks for dream_enabled profiles whose time
// and activity gates are met and runs consolidation in the background.
func (d *Dreamer) StartBackgroundLoop(ctx context.Context) {
	if d == nil || d.store == nil || d.completer == nil {
		return
	}
	ticker := time.NewTicker(15 * time.Minute)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.runDueOnce(ctx)
			}
		}
	}()
}

func (d *Dreamer) runDueOnce(ctx context.Context) {
	profiles, err := d.store.ListProfilesDueForAutoDream(ctx)
	if err != nil {
		d.logger.Warn("dream scheduler query failed", "error", err)
		return
	}
	for _, p := range profiles {
		runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		res, err := d.RunDream(runCtx, p.OrgID, p.ID, "auto")
		cancel()
		if err != nil {
			d.logger.Warn("auto-dream failed", "profile", p.Slug, "error", err)
		} else if res != nil {
			d.logger.Info("auto-dream completed", "profile", p.Slug, "status", res.Status, "changed", res.FilesChanged)
		}
	}
}
