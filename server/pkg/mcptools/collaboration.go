package mcptools

import (
	"context"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"strings"
)

func collaborationTool() toolDefinition {
	props := map[string]any{
		"action":     map[string]any{"type": "string", "enum": []string{"choose_collaboration", "work_list", "work_create", "work_claim", "work_transfer", "work_complete", "list_artifacts", "publish_artifact", "dispute_artifact", "resolve_dispute"}},
		"revision":   map[string]any{"type": "integer"},
		"depends_on": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"kind":       map[string]any{"type": "string", "enum": []string{"artifact", "fact", "decision"}},
	}
	for _, key := range []string{"task_id", "id", "title", "body", "target", "artifact_id", "evidence"} {
		props[key] = map[string]any{"type": "string"}
	}
	return toolDefinition{Name: "task_swarm_collaborate", Description: "Shared Task work and evidence. For adaptive interaction the Lead may choose_collaboration before spawning. Set target to independent, collaborative, adversarial, pipeline, shared_workspace or independent_check, and body to the reason. work_create(title,body,depends_on IDs), work_claim(id), work_transfer(id,target handle), work_complete(id,body result). Notify peers via task_swarm_post. publish_artifact(kind,title,body,evidence) adds a document, fact or decision. To revise include artifact_id and revision. dispute_artifact(artifact_id,revision,body,evidence) challenges a claim. Lead uses resolve_dispute(id of dispute,revision of current artifact,body,evidence). Read work_list and list_artifacts for current IDs and revisions. Resolve all disputes and complete shared work before review.", InputSchema: map[string]any{"type": "object", "required": []string{"task_id", "action"}, "properties": props}}
}

type collaborationStore interface {
	ChooseCollaboration(context.Context, string, string, string, channels.CollaborationInput) (any, error)
	CollaborateWork(context.Context, string, string, string, channels.CollaborationInput) (any, error)
	CollaborateArtifacts(context.Context, string, string, string, channels.CollaborationInput) (any, error)
}

func (h *Handler) callCollaboration(ctx context.Context, a *ActorIdentity, args map[string]any) map[string]any {
	s, ok := h.deps.TaskSwarm.(collaborationStore)
	task := strArg(args, "task_id")
	if !ok || !crypto.IsUUID(task) {
		return toolError("valid swarm task required")
	}
	m, err := h.authorizeTaskSwarmAccess(ctx, a, task, true)
	if err != nil || m == nil {
		return toolError("a bound swarm member is required")
	}
	rev, _ := int64Arg(args, "revision")
	deps, err := strSliceArg(args, "depends_on")
	if err != nil {
		return toolError(err.Error())
	}
	in := channels.CollaborationInput{Action: strArg(args, "action"), ID: strArg(args, "id"), Title: strArg(args, "title"), Body: strArg(args, "body"), Target: strArg(args, "target"), ArtifactID: strArg(args, "artifact_id"), Kind: strArg(args, "kind"), Evidence: strArg(args, "evidence"), Revision: rev, DependsOn: deps}
	var out any
	if in.Action == "choose_collaboration" {
		out, err = s.ChooseCollaboration(ctx, a.OrgID, task, m.ID, in)
	} else if strings.HasPrefix(in.Action, "work_") {
		out, err = s.CollaborateWork(ctx, a.OrgID, task, m.ID, in)
	} else {
		out, err = s.CollaborateArtifacts(ctx, a.OrgID, task, m.ID, in)
	}
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(out)
}
