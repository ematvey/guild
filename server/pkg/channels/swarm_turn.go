package channels

import (
	"context"

	"guild.dev/server/pkg/runtime"
)

// Both direct and task conversations run each peer in its own internal thread.
// The caller supplies the already-authorized profile and conversation bindings.
func (d *AgentDispatcher) runSwarmTurn(ctx context.Context, org, caller, profile, slug, handle, chat, prompt string, meta map[string]string) (HeadlessRunResult, error) {
	meta["source"] = "task_swarm"
	meta["internal"] = "true"
	meta["session_mode"] = "per_task"
	meta["swarm_handle"] = handle
	if chat == "" {
		meta["force_new_session"] = "true"
	} else {
		meta["chat_id"] = chat
	}
	return d.runner.RunProfile(runtime.WithSwarmProfile(ctx, profile), org, caller, slug, prompt, meta)
}
