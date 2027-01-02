package channels

import (
	"context"

	"guild.dev/server/pkg/runtime"
)

// Both direct and task-assigned swarm conversations run each peer in its own internal thread.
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
		if d.store != nil && d.store.pool != nil && meta["swarm_instance_id"] != "" {
			var summary string
			err := d.store.pool.QueryRow(ctx, `SELECT coalesce(string_agg(topic||' ('||n||')',', ' ORDER BY topic),'') FROM (
 SELECT s.topic,count(*)::text n FROM swarm_subscriptions s
 JOIN swarm_posts p ON p.instance_id=s.instance_id AND p.topic=s.topic
 JOIN swarm_instances i ON i.id=s.instance_id
 WHERE s.chat_id=$1 AND s.subscribed AND p.id>s.consumed AND p.author<>$2
   AND i.org_id=$3 AND i.id::text=$4
 GROUP BY s.topic) q`, chat, "@"+handle, org, meta["swarm_instance_id"]).Scan(&summary)
			if err == nil && summary != "" {
				prompt += "\nUnread swarm_channel channels: " + summary
			}
		}
	}
	return d.runner.RunProfile(runtime.WithSwarmProfile(ctx, profile), org, caller, slug, prompt, meta)
}
