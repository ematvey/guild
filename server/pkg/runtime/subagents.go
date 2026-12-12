package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/threads"
)

func (r *Runtime) emitSubagentEvent(ev SubagentEvent) {
	if r.subagentSink != nil {
		r.subagentSink.OnSubagentEvent(ev)
	}
}

func (r *Runtime) handleSpawnSubagent(parentTurn *activeTurn, req *harnesspb.SpawnSubagentRequest) bool {
	if parentTurn == nil || req == nil {
		return true
	}
	reqID := strings.TrimSpace(req.GetRequestId())
	if reqID == "" {
		reqID = crypto.UUIDv7()
	}

	reject := func(msg string) {
		_ = parentTurn.sendFrame(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_SubagentSpawned{
				SubagentSpawned: &harnesspb.SubagentSpawned{
					RequestId:    reqID,
					Accepted:     false,
					ErrorMessage: msg,
				},
			},
		})
	}

	if parentTurn.profile == nil {
		reject("parent profile is unavailable")
		return true
	}
	policy := parentTurn.profile.SubagentPolicy.Normalized()
	if !policy.Enabled {
		reject("subagents are disabled by profile policy")
		return true
	}

	effectiveMaxDepth := policy.MaxDepth
	if parentTurn.maxDepth > 0 && parentTurn.maxDepth < effectiveMaxDepth {
		effectiveMaxDepth = parentTurn.maxDepth
	}
	if effectiveMaxDepth > HardMaxSubagentDepth {
		effectiveMaxDepth = HardMaxSubagentDepth
	}
	nextDepth := parentTurn.depth + 1
	if nextDepth > effectiveMaxDepth {
		reject(fmt.Sprintf("subagent max depth %d exceeded", effectiveMaxDepth))
		return true
	}

	rootChatID := parentTurn.rootParentChatID
	if rootChatID == "" {
		rootChatID = parentTurn.cmd.ChatID
	}

	rootTurnID := parentTurn.rootParentTurnID
	if rootTurnID == "" && parentTurn.subagentRunID == "" {
		rootTurnID = parentTurn.cmd.ID
	}
	if rootTurnID == "" && parentTurn.subagentRunID != "" {
		resolved, rerr := r.store.ResolveRootParentTurnID(parentTurn.ctx, parentTurn.subagentRunID)
		if rerr != nil {
			if parentTurn.ctx.Err() != nil {
				return false
			}
			reject(fmt.Sprintf("resolve root parent turn: %v", rerr))
			return true
		}
		rootTurnID = resolved
	}

	effectiveMaxConcurrent := policy.MaxConcurrent
	if parentTurn.maxConcurrent > 0 && parentTurn.maxConcurrent < effectiveMaxConcurrent {
		effectiveMaxConcurrent = parentTurn.maxConcurrent
	}

	effectiveMaxTotal := policy.MaxTotalPerTurn
	if parentTurn.maxTotalPerTurn > 0 && parentTurn.maxTotalPerTurn < effectiveMaxTotal {
		effectiveMaxTotal = parentTurn.maxTotalPerTurn
	}

	// Resolve target Profile (defaulting to parent Profile unless overridden).
	targetProfile := parentTurn.profile
	if override := strings.TrimSpace(req.GetProfileOverride()); override != "" && override != parentTurn.profile.Slug {
		if len(policy.AllowedProfiles) > 0 && !slices.Contains(policy.AllowedProfiles, override) {
			reject(fmt.Sprintf("profile_override %q is not permitted by subagent_policy", override))
			return true
		}
		p, perr := r.store.GetProfileBySlug(parentTurn.ctx, parentTurn.cmd.OrgID, override)
		if perr != nil || p == nil {
			if parentTurn.ctx.Err() != nil {
				return false
			}
			reject(fmt.Sprintf("profile_override %q not found", override))
			return true
		}
		if !principalSatisfiesRoles(parentTurn.principal, p.AllowedRoles) {
			reject(fmt.Sprintf("caller is not authorized for profile %q", override))
			return true
		}
		targetProfile = p
	}

	targetHarness, err := r.store.GetHarnessByID(parentTurn.ctx, targetProfile.HarnessID)
	if err != nil {
		if parentTurn.ctx.Err() != nil {
			return false
		}
		reject(fmt.Sprintf("resolve subagent harness: %v", err))
		return true
	}

	// Strict narrowing of tool_allowlist, union of tool_denylist, and monotonic intersection
	// of tool-surface switches: child can never widen parent's privileges, un-deny a tool,
	// or re-enable a tool surface disabled by an ancestor Profile.
	targetIncludeHistory := targetProfile.MCPPolicy.IncludeGuildHistoryTools == nil || *targetProfile.MCPPolicy.IncludeGuildHistoryTools
	targetIncludeMachine := targetProfile.MCPPolicy.IncludeMachineTools == nil || *targetProfile.MCPPolicy.IncludeMachineTools
	targetIncludeApps := targetProfile.MCPPolicy.IncludeAppTools == nil || *targetProfile.MCPPolicy.IncludeAppTools
	effectiveIncludeHistory := parentTurn.includeGuildHistoryTools && targetIncludeHistory
	effectiveIncludeMachine := parentTurn.includeMachineTools && targetIncludeMachine
	effectiveIncludeApps := parentTurn.includeAppTools && targetIncludeApps

	var surfaceDenylist []string
	if !effectiveIncludeHistory {
		surfaceDenylist = append(surfaceDenylist, "thread_history", "thread_search")
	}
	if !effectiveIncludeApps {
		surfaceDenylist = append(surfaceDenylist,
			"app_list", "app_get", "app_publish", "app_update", "app_share", "app_call_function",
		)
	}
	if !effectiveIncludeMachine {
		surfaceDenylist = append(surfaceDenylist,
			"project_status", "project_read", "project_write", "project_edit", "project_exec",
			"guild-machine:*", "guild-machine-write:*",
		)
	}

	targetAllowlist, targetDenylist := effectiveMCPToolPolicy(targetProfile.MCPPolicy)
	effectiveAllowlist := narrowToolAllowlist(parentTurn.toolAllowlist, targetAllowlist, req.GetToolAllowlist())
	effectiveDenylist := mergeToolDenylist(parentTurn.toolDenylist, targetDenylist, surfaceDenylist)

	modeStr := "sync"
	if req.GetMode() == harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC {
		modeStr = "async"
	}

	modelRoute := strings.TrimSpace(req.GetModelOverride())
	if modelRoute == "" {
		modelRoute = strings.TrimSpace(policy.DefaultModelRoute)
	}
	if modelRoute == "" {
		modelRoute = targetProfile.ModelRoute
	}

	role := strings.TrimSpace(req.GetRole())
	if role == "" {
		role = "Subagent"
	}

	var parentTurnPtr, parentSubPtr *string
	if parentTurn.subagentRunID != "" {
		ps := parentTurn.subagentRunID
		parentSubPtr = &ps
	} else if crypto.IsUUID(parentTurn.cmd.ID) {
		pt := parentTurn.cmd.ID
		parentTurnPtr = &pt
	}
	profID := targetProfile.ID
	reqIDCopy := reqID

	// 1. Atomically reserve quota and idempotently insert subagent_runs row in one transaction.
	subRun, inserted, err := r.store.ReserveSubagentRun(parentTurn.ctx, SubagentRunRow{
		OrgID:            parentTurn.cmd.OrgID,
		ParentChatID:     rootChatID,
		ParentTurnID:     parentTurnPtr,
		ParentSubagentID: parentSubPtr,
		ProfileID:        &profID,
		RequestID:        &reqIDCopy,
		Role:             role,
		Prompt:           req.GetPrompt(),
		Mode:             modeStr,
		Depth:            nextDepth,
		Status:           "spawning",
		ModelRoute:       modelRoute,
		ToolAllowlist:    effectiveAllowlist,
		ToolDenylist:     effectiveDenylist,
	}, rootTurnID, effectiveMaxConcurrent, effectiveMaxTotal)
	if err != nil {
		if parentTurn.ctx.Err() != nil {
			return false
		}
		reject(err.Error())
		return true
	}
	if !inserted {
		// Reconnected parent stream replayed an already-accepted SpawnSubagentRequest.
		childChat := ""
		if subRun.ChildChatID != nil {
			childChat = *subRun.ChildChatID
		}
		_ = parentTurn.sendFrame(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_SubagentSpawned{
				SubagentSpawned: &harnesspb.SubagentSpawned{
					RequestId:     reqID,
					Accepted:      true,
					SubagentRunId: subRun.ID,
					ChildChatId:   childChat,
				},
			},
		})
		return true
	}

	// Register a cancellable provisioning placeholder BEFORE creating the child chat
	// or provisioning the Substrate Actor so CancelSubagent cancels in-flight
	// provisioning immediately and waits until teardown completes.
	provCtx, provCancel := context.WithCancel(parentTurn.ctx)
	provTurn := &activeTurn{
		cmd: &AdmittedTurn{
			ID:     subRun.ID,
			OrgID:  parentTurn.cmd.OrgID,
			UserID: parentTurn.cmd.UserID,
		},
		ctx:              provCtx,
		cancel:           provCancel,
		doneCh:           make(chan struct{}),
		subagentRunID:    subRun.ID,
		rootParentChatID: rootChatID,
		rootParentTurnID: rootTurnID,
	}
	provTurn.provisioning.Store(true)
	r.activeMu.Lock()
	r.activeSubagents[subRun.ID] = provTurn
	r.activeMu.Unlock()

	handedOff := false
	defer func() {
		provCancel()
		if !handedOff {
			r.activeMu.Lock()
			if r.activeSubagents[subRun.ID] == provTurn {
				delete(r.activeSubagents, subRun.ID)
			}
			r.activeMu.Unlock()
		}
		close(provTurn.doneCh)
	}()

	isProvisionCancelled := func() bool {
		if provTurn.cancelRequested.Load() || provCtx.Err() != nil {
			return true
		}
		checkCtx, checkCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer checkCancel()
		if cur, gerr := r.store.GetSubagentRun(checkCtx, subRun.ID); gerr == nil && cur != nil && cur.Status == "cancelled" {
			return true
		}
		return false
	}

	cleanupProvisioning := func(childChatID, actorUID, atespace, actorName string, chatBound bool, cancelled bool, errMsg string) {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		if actorUID != "" {
			_ = r.store.RevokeActorBinding(cleanCtx, actorUID)
		}
		_ = r.store.RevokeActorBindingsBySubagent(cleanCtx, subRun.ID)
		if chatBound && childChatID != "" {
			_ = r.store.ClearChatActor(cleanCtx, childChatID)
		}
		if atespace != "" && actorName != "" {
			_ = r.subMgr.DeleteActor(cleanCtx, atespace, actorName)
		}
		status := "failed"
		if cancelled {
			status = "cancelled"
			if errMsg == "" {
				errMsg = "cancelled"
			}
		}
		_ = r.store.CompleteSubagentRun(cleanCtx, subRun.ID, status, "", errMsg, nil)
	}

	// 2. Create linked child Thread row in chats so child events use the standard thread_events pipeline.
	childChatID, err := r.store.CreateChildChat(
		provCtx,
		parentTurn.cmd.OrgID,
		parentTurn.cmd.UserID,
		rootChatID,
		subRun.ID,
		targetProfile.ID,
		role,
	)
	if err != nil {
		cancelled := isProvisionCancelled()
		cleanupProvisioning("", "", "", "", false, cancelled, err.Error())
		if cancelled {
			reject("subagent cancelled during provisioning")
		} else {
			reject(fmt.Sprintf("create child thread: %v", err))
		}
		return true
	}

	// 3. Provision dedicated ephemeral Substrate Actor ("sub-<uuid>", DisableGoldenSnapshot=true).
	if err := r.ensureAtespace(provCtx); err != nil {
		cancelled := isProvisionCancelled()
		cleanupProvisioning(childChatID, "", "", "", false, cancelled, err.Error())
		if cancelled {
			reject("subagent cancelled during provisioning")
		} else {
			reject(fmt.Sprintf("ensure subagent atespace: %v", err))
		}
		return true
	}
	tmplSpec := r.buildTemplateSpec(targetHarness, targetProfile, true)
	tmplName, err := r.subMgr.EnsureActorTemplate(provCtx, tmplSpec)
	if err != nil {
		cancelled := isProvisionCancelled()
		cleanupProvisioning(childChatID, "", "", "", false, cancelled, err.Error())
		if cancelled {
			reject("subagent cancelled during provisioning")
		} else {
			reject(fmt.Sprintf("ensure subagent template: %v", err))
		}
		return true
	}
	egressPolicy, err := r.buildEgressPolicy(targetProfile)
	if err != nil {
		cancelled := isProvisionCancelled()
		cleanupProvisioning(childChatID, "", "", "", false, cancelled, err.Error())
		if cancelled {
			reject("subagent cancelled during provisioning")
		} else {
			reject(fmt.Sprintf("build subagent egress policy: %v", err))
		}
		return true
	}
	subEgressHash := egressPolicyHash(egressPolicy)

	var userPtr *string
	if crypto.IsUUID(parentTurn.principal.UserID) {
		u := parentTurn.principal.UserID
		userPtr = &u
	}
	subIDCopy := subRun.ID
	childChatCopy := childChatID
	profIDCopy := targetProfile.ID

	var createdActorUID, createdAtespace, createdActorName string
	var chatBound bool
	handle, err := r.subMgr.ProvisionActor(provCtx, substrate.ActorSpec{
		Atespace:     r.cfg.Atespace,
		NamePrefix:   "sub",
		TemplateName: tmplName,
		EgressPolicy: egressPolicy,
		OnCreated: func(cbCtx context.Context, h *substrate.ActorHandle) error {
			if provTurn.cancelRequested.Load() || provCtx.Err() != nil {
				return context.Canceled
			}
			if _, cerr := r.store.CreateActorBinding(cbCtx, ActorBindingRow{
				ActorUID:         h.UID,
				Atespace:         h.Atespace,
				ActorName:        h.Name,
				OrgID:            parentTurn.cmd.OrgID,
				UserID:           userPtr,
				PrincipalKind:    parentTurn.principal.PrincipalKind,
				Email:            parentTurn.principal.Email,
				Role:             parentTurn.principal.Role,
				OIDCRoles:        parentTurn.principal.OIDCRoles,
				ChatID:           &childChatCopy,
				SubagentRunID:    &subIDCopy,
				ProfileID:        &profIDCopy,
				ToolAllowlist:    effectiveAllowlist,
				ToolDenylist:     effectiveDenylist,
				EgressPolicyHash: subEgressHash,
			}); cerr != nil {
				return cerr
			}
			createdActorUID = h.UID
			createdAtespace = h.Atespace
			createdActorName = h.Name
			if cerr := r.store.BindChatActor(cbCtx, childChatID, targetProfile.ID, h.UID, h.Name); cerr != nil {
				return cerr
			}
			chatBound = true
			return r.store.UpdateSubagentActor(cbCtx, subRun.ID, childChatID, h.UID, h.Name)
		},
	})
	if err != nil {
		cancelled := isProvisionCancelled()
		cleanupProvisioning(childChatID, createdActorUID, createdAtespace, createdActorName, chatBound, cancelled, err.Error())
		if cancelled {
			reject("subagent cancelled during provisioning")
		} else {
			reject(fmt.Sprintf("provision subagent actor: %v", err))
		}
		return true
	}

	// Re-check cancellation durably (DB + in-memory flag) before handing off to execution.
	// If cancelled while ProvisionActor was finishing, tear down the newly provisioned
	// Actor and revoke its credentials cleanly instead of launching execution.
	timeoutSec := int(req.GetTimeoutSeconds())
	if timeoutSec <= 0 {
		timeoutSec = policy.DefaultTimeoutSeconds
	}
	if timeoutSec > policy.MaxTimeoutSeconds {
		timeoutSec = policy.MaxTimeoutSeconds
	}
	timeout := time.Duration(timeoutSec) * time.Second

	dbCancelled := isProvisionCancelled()
	if dbCancelled {
		cleanupProvisioning(childChatID, handle.UID, handle.Atespace, handle.Name, true, true, "cancelled")
		reject("subagent cancelled during provisioning")
		return true
	}

	// Construct childTurn and atomically swap out the provisioning placeholder under activeMu
	// while re-checking provTurn.cancelRequested so there is zero race window between
	// provisioning and runSubagentExecution.
	baseCtx := r.ctx
	if subRun.Mode == "sync" {
		baseCtx = parentTurn.ctx
	}
	subCtx, subCancel := context.WithTimeout(baseCtx, timeout)
	childCmdID := crypto.UUIDv7()
	unattended := subRun.Mode == "async" || parentTurn.cmd.Unattended || policy.SyncApprovalMode != "bubble_to_parent"

	var parentProjectCtx *threads.ProjectContext
	var parentMachineBinding *threads.MachineBinding
	if effectiveIncludeMachine && parentTurn != nil && parentTurn.cmd != nil {
		parentProjectCtx = parentTurn.cmd.ProjectContext
		parentMachineBinding = parentTurn.cmd.MachineBinding
	}
	childCmd := &AdmittedTurn{
		ID:             childCmdID,
		ChatID:         childChatID,
		OrgID:          subRun.OrgID,
		UserID:         parentTurn.cmd.UserID,
		InvocationID:   "runtime:" + childCmdID,
		RuntimeRunID:   childCmdID,
		Kind:           "user_message",
		SubagentRunID:  &subIDCopy,
		CreatedAt:      time.Now().UTC(),
		MemberText:     subRun.Prompt,
		Unattended:     unattended,
		ProjectContext: parentProjectCtx,
		MachineBinding: parentMachineBinding,
	}
	effectiveApprovalRequired := mergeToolDenylist(parentTurn.approvalRequiredTools, targetProfile.MCPPolicy.ApprovalRequiredTools)
	childTurn := &activeTurn{
		cmd:                      childCmd,
		profile:                  targetProfile,
		harness:                  targetHarness,
		principal:                parentTurn.principal,
		actorUID:                 handle.UID,
		actorName:                handle.Name,
		depth:                    subRun.Depth,
		rootParentChatID:         subRun.ParentChatID,
		rootParentTurnID:         rootTurnID,
		maxDepth:                 effectiveMaxDepth,
		maxConcurrent:            effectiveMaxConcurrent,
		maxTotalPerTurn:          effectiveMaxTotal,
		subagentRunID:            subRun.ID,
		toolAllowlist:            effectiveAllowlist,
		toolDenylist:             effectiveDenylist,
		approvalRequiredTools:    effectiveApprovalRequired,
		includeGuildHistoryTools: effectiveIncludeHistory,
		includeMachineTools:      effectiveIncludeMachine,
		includeAppTools:          effectiveIncludeApps,
		ctx:                      subCtx,
		cancel:                   subCancel,
		doneCh:                   make(chan struct{}),
	}

	r.activeMu.Lock()
	if provTurn.cancelRequested.Load() || provCtx.Err() != nil {
		r.activeMu.Unlock()
		subCancel()
		cleanupProvisioning(childChatID, handle.UID, handle.Atespace, handle.Name, true, true, "cancelled")
		reject("subagent cancelled during provisioning")
		return true
	}
	r.activeSubagents[subRun.ID] = childTurn
	r.activeByChat[childChatID] = childTurn
	handedOff = true
	r.activeMu.Unlock()

	// 4. Acknowledge SpawnSubagentRequest immediately back to parent stream!
	_ = parentTurn.sendFrame(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_SubagentSpawned{
			SubagentSpawned: &harnesspb.SubagentSpawned{
				RequestId:     reqID,
				Accepted:      true,
				SubagentRunId: subRun.ID,
				ChildChatId:   childChatID,
			},
		},
	})
	r.emitSubagentEvent(SubagentEvent{
		Type:             "subagent_started",
		ParentChatID:     rootChatID,
		SubagentRunID:    subRun.ID,
		ChildChatID:      childChatID,
		ParentSubagentID: parentTurn.subagentRunID,
		Role:             role,
		Mode:             modeStr,
		Depth:            nextDepth,
		Status:           "running",
	})
	r.publishRunEvent(parentTurn.cmd.ID, RunStreamEvent{
		Event: "subagent_update",
		Data: map[string]any{
			"subagent_run_id": subRun.ID,
			"child_chat_id":   childChatID,
			"role":            role,
			"mode":            modeStr,
			"status":          "running",
		},
	})

	// 5. Launch child subagent execution asynchronously (SYNC parents wait on SubagentUpdate).
	r.spawn(func() {
		r.runSubagentExecution(
			parentTurn,
			childTurn,
			subRun,
			childChatID,
			targetProfile,
			targetHarness,
			handle,
			modelRoute,
			effectiveAllowlist,
			effectiveDenylist,
			policy,
		)
	})
	return true
}

func (r *Runtime) persistRunningSubagentCommand(
	ctx context.Context,
	childCmd *AdmittedTurn,
	profile *ProfileRow,
	subRun *SubagentRunRow,
	principal PrincipalInfo,
) error {
	if r.store == nil || r.store.pool == nil || childCmd == nil {
		return nil
	}
	reqBytes, err := json.Marshal(map[string]any{
		"content":         childCmd.MemberText,
		"subagent_run_id": subRun.ID,
		"role":            subRun.Role,
	})
	if err != nil {
		return err
	}
	var projectIDPtr, machineIDPtr, machineLabelPtr *string
	if childCmd.MachineBinding != nil {
		if pid := strings.TrimSpace(childCmd.MachineBinding.ProjectID); pid != "" {
			projectIDPtr = &pid
		}
		if mid := strings.TrimSpace(childCmd.MachineBinding.MachineID); mid != "" {
			machineIDPtr = &mid
		}
	}
	if childCmd.ProjectContext != nil {
		if projectIDPtr == nil && strings.TrimSpace(childCmd.ProjectContext.ID) != "" {
			pid := strings.TrimSpace(childCmd.ProjectContext.ID)
			projectIDPtr = &pid
		}
		if childCmd.ProjectContext.Machine != nil && strings.TrimSpace(*childCmd.ProjectContext.Machine) != "" {
			lbl := strings.TrimSpace(*childCmd.ProjectContext.Machine)
			machineLabelPtr = &lbl
		}
	}
	payloadBytes, err := json.Marshal(runtimeTurnPayload{
		UserMessage:    childCmd.MemberText,
		ProjectID:      projectIDPtr,
		MachineID:      machineIDPtr,
		MachineLabel:   machineLabelPtr,
		MachineBinding: childCmd.MachineBinding,
		Unattended:     childCmd.Unattended,
		PrincipalKind:  principal.PrincipalKind,
		PrincipalRole:  principal.Role,
		PrincipalEmail: principal.Email,
		OIDCRoles:      principal.OIDCRoles,
	})
	if err != nil {
		return err
	}
	var profileID *string
	if profile != nil && crypto.IsUUID(profile.ID) {
		pid := profile.ID
		profileID = &pid
	}
	return db.WithTx(ctx, r.store.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id = $1::uuid FOR UPDATE`, childCmd.ChatID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO turn_commands (
				id, org_id, user_id, chat_id, request, payload, status,
				invocation_id, runtime_run_id, stop_and_send, kind, profile_id, subagent_run_id
			)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::jsonb, $6::jsonb, 'running',
			        $7, $8, false, 'user_message', $9::uuid, $10::uuid)
			ON CONFLICT (id) DO NOTHING
		`, childCmd.ID, childCmd.OrgID, childCmd.UserID, childCmd.ChatID, string(reqBytes), string(payloadBytes),
			childCmd.InvocationID, childCmd.RuntimeRunID, profileID, subRun.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE chats
			SET generating = true,
			    state_seq = GREATEST(
			      state_seq,
			      COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
			    ) + 1
			WHERE id = $1::uuid
		`, childCmd.ChatID)
		return err
	})
}

func (r *Runtime) runSubagentExecution(
	parentTurn *activeTurn,
	childTurn *activeTurn,
	subRun *SubagentRunRow,
	childChatID string,
	profile *ProfileRow,
	harness *HarnessRow,
	handle *substrate.ActorHandle,
	modelRoute string,
	toolAllowlist []string,
	toolDenylist []string,
	parentPolicy SubagentPolicy,
) {
	subCtx := childTurn.ctx
	subCancel := childTurn.cancel
	defer subCancel()

	subRunID := subRun.ID
	childCmd := childTurn.cmd
	childCmdID := childCmd.ID
	unattended := childCmd.Unattended

	// Cleanup helpers executed once BEFORE delivering SubagentUpdate to parent (and as defer safety net).
	var finishCmdOnce sync.Once
	finishChildCommand := func(status string) {
		finishCmdOnce.Do(func() {
			if r.threadsStore == nil {
				return
			}
			term := status
			if term == "timed_out" {
				term = "failed"
			}
			if term != "completed" && term != "failed" && term != "cancelled" {
				term = "failed"
			}
			finishCtx, finishCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer finishCancel()
			_, _ = r.threadsStore.FinishCommand(finishCtx, childChatID, subRun.OrgID, parentTurn.cmd.UserID, childCmdID, childCmd.InvocationID, term)
		})
	}

	var cleanupOnce sync.Once
	cleanupActor := func() {
		cleanupOnce.Do(func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cleanupCancel()
			_ = r.store.RevokeActorBindingsBySubagent(cleanupCtx, subRunID)
			_ = r.subMgr.DeleteActor(cleanupCtx, handle.Atespace, handle.Name)
		})
	}

	// Always guarantee terminal cleanup before signaling doneCh.
	// Cancel subCtx BEFORE waiting on HITL goroutines so pending approval/question
	// waiters unblock cleanly if the harness stream disconnects mid-pause.
	defer func() {
		subCancel()
		childTurn.waitersWG.Wait()
		finishChildCommand("failed")
		cleanupActor()
		r.activeMu.Lock()
		if r.activeSubagents[subRunID] == childTurn {
			delete(r.activeSubagents, subRunID)
		}
		if r.activeByChat[childChatID] == childTurn {
			delete(r.activeByChat, childChatID)
		}
		r.activeMu.Unlock()
		close(childTurn.doneCh)
		r.flushUnconsumedAsyncWakeups(childTurn)
	}()

	// If CancelSubagent raced right after handoff, settle cancelled immediately without
	// dialing the harness or executing any tools.
	if childTurn.cancelRequested.Load() || subCtx.Err() != nil {
		cleanupActor()
		r.finalizeSubagent(parentTurn, subRun, childCmd, childChatID, profile, harness, handle, "cancelled", "", "cancelled", nil, usageAccumulator{})
		return
	}

	// Persist a running turn_commands row on childChatID so ActiveMemberForSession and
	// hosted-file staging/uploads work seamlessly while the child subagent is running.
	if err := r.persistRunningSubagentCommand(subCtx, childCmd, profile, subRun, parentTurn.principal); err != nil {
		cleanupActor()
		r.finalizeSubagent(parentTurn, subRun, childCmd, childChatID, profile, harness, handle, "failed", "", fmt.Sprintf("persist subagent turn command: %v", err), nil, usageAccumulator{})
		return
	}

	// Project child subagent start into the Activity run ledger (agent_runs).
	_ = r.projectAgentRun(subCtx, childCmd, profile.ID, handle.UID, &subRunID, nil)

	// Persist initial user_message prompt on child Thread.
	r.persistUserMessage(subCtx, childCmd, nil)
	childTurnNum := r.nextTurnNumber(subCtx, childChatID)

	// Dial child Actor and ConfigureSession.
	client, dialCtx, err := r.subMgr.DialHarness(subCtx, handle.Atespace, handle.Name)
	if err != nil {
		finishChildCommand("failed")
		cleanupActor()
		r.finalizeSubagent(parentTurn, subRun, childCmd, childChatID, profile, harness, handle, "failed", "", fmt.Sprintf("dial subagent harness: %v", err), nil, usageAccumulator{})
		return
	}
	dialCtx = r.withTraceMetadata(dialCtx, childCmdID)

	childProfileCopy := *profile
	if modelRoute != "" {
		childProfileCopy.ModelRoute = modelRoute
	}
	// toolAllowlist, toolDenylist, approvalRequiredTools, and surface switches already
	// incorporate parent + targetProfile.MCPPolicy (including Mode and Integrations) +
	// spawn request narrowing.
	childProfileCopy.MCPPolicy.Mode = ""
	childProfileCopy.MCPPolicy.Integrations = nil
	childProfileCopy.MCPPolicy.ToolAllowlist = append([]string(nil), toolAllowlist...)
	childProfileCopy.MCPPolicy.ToolDenylist = append([]string(nil), toolDenylist...)
	childProfileCopy.MCPPolicy.ApprovalRequiredTools = append([]string(nil), childTurn.approvalRequiredTools...)
	incHist := childTurn.includeGuildHistoryTools
	incMach := childTurn.includeMachineTools
	incApps := childTurn.includeAppTools
	childProfileCopy.MCPPolicy.IncludeGuildHistoryTools = &incHist
	childProfileCopy.MCPPolicy.IncludeMachineTools = &incMach
	childProfileCopy.MCPPolicy.IncludeAppTools = &incApps
	cfgReq, err := r.buildConfigureSessionRequest(subCtx, subRun.OrgID, childChatID, handle.UID, &childProfileCopy, harness, subRun.Depth)
	if err != nil {
		finishChildCommand("failed")
		cleanupActor()
		r.finalizeSubagent(parentTurn, subRun, childCmd, childChatID, profile, harness, handle, "failed", "", fmt.Sprintf("configure subagent session: %v", err), nil, usageAccumulator{})
		return
	}
	if _, err := client.ConfigureSession(dialCtx, cfgReq); err != nil {
		finishChildCommand("failed")
		cleanupActor()
		r.finalizeSubagent(parentTurn, subRun, childCmd, childChatID, profile, harness, handle, "failed", "", fmt.Sprintf("configure subagent session: %v", err), nil, usageAccumulator{})
		return
	}

	// Execute the child Profile's effective on_session_start recall hooks before
	// starting the child turn so memory recall and fail-closed admission gates apply.
	var memoryContext string
	if hooksCfg := r.effectiveHooksConfig(subCtx, subRun.OrgID, profile); hooksCfg != nil && len(hooksCfg.HooksForEvent(HookEventSessionStart)) > 0 {
		var hookErr error
		memoryContext, hookErr = r.hookRunner.RunRecallHooks(subCtx, hooksCfg, HookEventSessionStart, HookInput{
			OrgID:         subRun.OrgID,
			ThreadID:      childChatID,
			TurnID:        childCmdID,
			ProfileSlug:   profile.Slug,
			SubagentRunID: subRunID,
			Role:          subRun.Role,
			Principal:     parentTurn.principal,
			UserText:      subRun.Prompt,
			Metadata: map[string]string{
				"subagent_run_id": subRunID,
				"subagent_role":   subRun.Role,
				"parent_chat_id":  subRun.ParentChatID,
			},
		})
		if hookErr != nil {
			finishChildCommand("failed")
			cleanupActor()
			r.finalizeSubagent(parentTurn, subRun, childCmd, childChatID, profile, harness, handle, "failed", "", hookErr.Error(), nil, usageAccumulator{})
			return
		}
	}

	stream, err := client.RunTurn(dialCtx)
	if err != nil {
		finishChildCommand("failed")
		cleanupActor()
		r.finalizeSubagent(parentTurn, subRun, childCmd, childChatID, profile, harness, handle, "failed", "", fmt.Sprintf("open subagent stream: %v", err), nil, usageAccumulator{})
		return
	}
	childTurn.setStream(stream)

	turnInstructions := r.assembleTurnInstructions(subCtx, childCmd, memoryContext)
	uploadURL := ""
	if r.cfg.HostedFilesBaseURL != "" {
		uploadURL = strings.TrimRight(r.cfg.HostedFilesBaseURL, "/") + "/" + url.PathEscape(childCmdID)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:           childCmdID,
				MessageId:        childCmdID,
				UserText:         subRun.Prompt,
				TurnInstructions: turnInstructions,
				Unattended:       unattended,
				UploadUrl:        uploadURL,
				Metadata: map[string]string{
					"subagent_run_id": subRunID,
					"subagent_role":   subRun.Role,
					"parent_chat_id":  subRun.ParentChatID,
				},
			},
		},
	}); err != nil {
		finishChildCommand("failed")
		cleanupActor()
		r.finalizeSubagent(parentTurn, subRun, childCmd, childChatID, profile, harness, handle, "failed", "", fmt.Sprintf("send subagent StartTurn: %v", err), nil, usageAccumulator{})
		return
	}

	var (
		usage           usageAccumulator
		currentText     strings.Builder
		currentThinking strings.Builder
		toolNames       = make(map[string]string)
		toolSteps       = make(map[string]int)
		artifacts       []*harnesspb.ArtifactRef
		completed       *harnesspb.TurnCompleted
		stepIndex       = 0
		maxStep         = 0
		recvErr         error
	)

	for {
		frame, err := stream.Recv()
		if err != nil {
			if completed != nil {
				break
			}
			if errors.Is(err, io.EOF) {
				recvErr = fmt.Errorf("subagent harness stream closed before completion: %w", err)
			} else {
				recvErr = err
			}
			break
		}

		switch ev := frame.GetEvent().(type) {
		case *harnesspb.ServerFrame_PhaseChanged:
			r.handleSubagentConsumedDetail(childTurn, ev.PhaseChanged.GetDetail())
			phase := TurnPhaseString(ev.PhaseChanged.GetPhase())
			if phase != "" {
				r.setLivePhase(childChatID, childCmdID, phase)
				r.emitSubagentEvent(SubagentEvent{
					Type:          "subagent_progress",
					ParentChatID:  subRun.ParentChatID,
					SubagentRunID: subRunID,
					ChildChatID:   childChatID,
					Status:        "running",
					Phase:         phase,
				})
			}

		case *harnesspb.ServerFrame_TextDelta:
			delta := ev.TextDelta.GetDelta()
			if delta != "" {
				currentText.WriteString(delta)
				r.appendLiveDelta(childChatID, childCmdID, "delta", delta)
				r.emitSubagentEvent(SubagentEvent{
					Type:          "subagent_delta",
					ParentChatID:  subRun.ParentChatID,
					SubagentRunID: subRunID,
					ChildChatID:   childChatID,
					DeltaKind:     "delta",
					Delta:         delta,
				})
			}

		case *harnesspb.ServerFrame_ThinkingDelta:
			delta := ev.ThinkingDelta.GetDelta()
			if delta != "" {
				currentThinking.WriteString(delta)
				r.appendLiveDelta(childChatID, childCmdID, "thinking_delta", delta)
				r.emitSubagentEvent(SubagentEvent{
					Type:          "subagent_delta",
					ParentChatID:  subRun.ParentChatID,
					SubagentRunID: subRunID,
					ChildChatID:   childChatID,
					DeltaKind:     "thinking_delta",
					Delta:         delta,
				})
			}

		case *harnesspb.ServerFrame_StepCommit:
			stepIndex++
			if stepIndex > maxStep {
				maxStep = stepIndex
			}
			stepID := ev.StepCommit.GetStepId()
			if stepID == "" {
				stepID = fmt.Sprintf("step-%d", stepIndex)
			}
			if err := r.persistStepMessage(subCtx, childCmd, childTurnNum, stepIndex, stepID, currentThinking.String(), currentText.String()); err != nil {
				r.logger.Warn("failed to persist child step_commit event", "child_chat_id", childChatID, "subagent_run_id", subRunID, "err", err)
			}
			currentText.Reset()
			currentThinking.Reset()
			r.resetLiveTextBuffers(childChatID, childCmdID)

		case *harnesspb.ServerFrame_ToolCallStarted:
			tc := ev.ToolCallStarted
			toolNames[tc.GetCallId()] = tc.GetToolName()
			toolStep := stepIndex
			if toolStep == 0 {
				toolStep = 1
			}
			if toolStep > maxStep {
				maxStep = toolStep
			}
			toolSteps[tc.GetCallId()] = toolStep
			argsJSON := canonicalArgsJSON(tc.GetArgumentsJson())
			if err := r.persistToolCallStarted(subCtx, childCmd, childTurnNum, toolStep, tc.GetCallId(), tc.GetToolName(), argsJSON); err != nil {
				r.logger.Warn("failed to persist child tool_call started event", "child_chat_id", childChatID, "subagent_run_id", subRunID, "call_id", tc.GetCallId(), "err", err)
			}
			if r.streamSink != nil {
				r.streamSink.OnLiveToolStarted(childChatID, childCmdID, tc.GetCallId(), tc.GetToolName(), argsJSON, toolExecutorFor(tc.GetToolName()))
			}
			r.emitSubagentEvent(SubagentEvent{
				Type:          "subagent_progress",
				ParentChatID:  subRun.ParentChatID,
				SubagentRunID: subRunID,
				ChildChatID:   childChatID,
				Status:        "running",
				ActiveTool:    tc.GetToolName(),
			})

		case *harnesspb.ServerFrame_ToolCallCompleted:
			tc := ev.ToolCallCompleted
			name := toolNames[tc.GetCallId()]
			toolStep := toolSteps[tc.GetCallId()]
			if toolStep == 0 {
				toolStep = stepIndex
				if toolStep == 0 {
					toolStep = 1
				}
			}
			if err := r.persistToolCallCompleted(subCtx, childCmd, childTurnNum, toolStep, tc.GetCallId(), name, tc.GetResultSummary(), tc.GetIsError()); err != nil {
				r.logger.Warn("failed to persist child tool_call completed event", "child_chat_id", childChatID, "subagent_run_id", subRunID, "call_id", tc.GetCallId(), "err", err)
			}
			if r.streamSink != nil {
				r.streamSink.OnLiveToolCompleted(childChatID, childCmdID, tc.GetCallId(), name, tc.GetResultSummary(), tc.GetIsError())
			}

		case *harnesspb.ServerFrame_ApprovalRequest:
			surfaceChat := childChatID
			if !unattended && subRun.Mode == "sync" && parentPolicy.SyncApprovalMode == "bubble_to_parent" {
				surfaceChat = subRun.ParentChatID
				_ = r.store.UpdateSubagentStatus(subCtx, subRunID, "waiting_approval")
			}
			r.handleApprovalRequest(childTurn, ev.ApprovalRequest, surfaceChat, subRun.Role)

		case *harnesspb.ServerFrame_AskUserRequest:
			r.handleAskUserRequest(childTurn, ev.AskUserRequest)

		case *harnesspb.ServerFrame_SpawnSubagentRequest:
			r.handleSpawnSubagent(childTurn, ev.SpawnSubagentRequest)

		case *harnesspb.ServerFrame_SteerSubagentRequest:
			r.handleHarnessSteerSubagent(subCtx, childTurn, ev.SteerSubagentRequest)

		case *harnesspb.ServerFrame_CancelSubagentRequest:
			r.handleHarnessCancelSubagent(subCtx, childTurn, ev.CancelSubagentRequest)

		case *harnesspb.ServerFrame_UsageReport:
			usage.add(ev.UsageReport)

		case *harnesspb.ServerFrame_ArtifactEmitted:
			if art := ev.ArtifactEmitted.GetArtifact(); art != nil {
				artifacts = append(artifacts, art)
			}

		case *harnesspb.ServerFrame_TurnCompleted:
			completed = ev.TurnCompleted
		}

		if completed != nil {
			break
		}
	}

	r.clearLiveBuffers(childChatID)

	finalStatus := "completed"
	finalOutput := currentText.String()
	errText := ""

	if completed != nil {
		if completed.GetFinalText() != "" {
			finalOutput = completed.GetFinalText()
		}
		switch completed.GetStatus() {
		case harnesspb.TurnStatus_TURN_STATUS_CANCELLED:
			finalStatus = "cancelled"
			errText = completed.GetErrorMessage()
		case harnesspb.TurnStatus_TURN_STATUS_FAILED:
			finalStatus = "failed"
			errText = completed.GetErrorMessage()
			if errText == "" {
				errText = "subagent turn failed"
			}
		}
	} else if errors.Is(subCtx.Err(), context.DeadlineExceeded) {
		finalStatus = "timed_out"
		errText = "subagent execution timed out"
	} else if childTurn.cancelRequested.Load() || errors.Is(subCtx.Err(), context.Canceled) {
		finalStatus = "cancelled"
		errText = "subagent cancelled"
	} else if recvErr != nil {
		finalStatus = "failed"
		errText = recvErr.Error()
	} else {
		finalStatus = "failed"
		errText = "subagent harness stream closed without TurnCompleted"
	}

	// Persist final assistant_message (and publish any staged hosted output files) on child Thread transcript.
	settleCtx := context.Background()
	var stagedFiles []threads.AttachmentRow
	if r.threadsStore != nil {
		stagedFiles, _ = r.threadsStore.HostedFilesForCommand(settleCtx, childChatID, childCmdID)
	}
	outputChips := make([]threads.MessageAttachment, 0, len(stagedFiles))
	outputIDs := make([]string, 0, len(stagedFiles))
	for _, f := range stagedFiles {
		outputIDs = append(outputIDs, f.ID)
		outputChips = append(outputChips, threads.MessageAttachment{
			ID:          f.ID,
			Filename:    f.Filename,
			ContentType: f.ContentType,
			SizeBytes:   f.SizeBytes,
			Modality:    threads.ModalityOf(f.ContentType),
		})
	}
	if r.threadsStore != nil && (finalOutput != "" || len(outputChips) > 0 || errText != "") {
		evID := RuntimeEventID("subagent-result:" + subRunID)
		if finalStatus == "failed" && finalOutput == "" && len(outputChips) == 0 {
			_, _, _ = r.threadsStore.AppendEvent(settleCtx, childChatID, evID, "turn_error", map[string]any{
				"type":    "turn_error",
				"message": errText,
			})
		} else {
			blocks := []map[string]any{}
			if currentThinking.Len() > 0 {
				blocks = append(blocks, map[string]any{"type": "reasoning", "text": currentThinking.String()})
			}
			if finalOutput != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": finalOutput})
			}
			finalStep := 0
			if maxStep > 0 {
				finalStep = maxStep + 1
			}
			ev := map[string]any{
				"type":   "assistant_message",
				"turn":   childTurnNum,
				"step":   finalStep,
				"blocks": blocks,
				"model":  usage.Model,
			}
			if errText != "" {
				ev["error"] = errText
			}
			if len(outputChips) > 0 {
				ev["attachments"] = outputChips
			}
			evBytes, _ := json.Marshal(ev)
			if err := db.WithTx(settleCtx, r.store.Pool(), func(tx pgx.Tx) error {
				if _, _, err := threads.AppendEventTx(settleCtx, tx, childChatID, evID, "assistant_message", evBytes); err != nil {
					return err
				}
				if len(outputIDs) > 0 {
					if err := threads.PublishHostedFilesTx(settleCtx, tx, childChatID, childCmdID, evID, outputIDs); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				r.logger.Error("persist subagent assistant_message failed", "subagent_run_id", subRunID, "child_chat_id", childChatID, "err", err)
			}
		}
	}

	// Cascade cancellation to grandchildren if this child ended non-successfully.
	if finalStatus != "completed" {
		r.cancelChildSubagentsRecursive(context.Background(), subRunID, "parent_subagent_"+finalStatus)
	}

	// Close child turn_commands row, revoke actor_bindings, and destroy ephemeral child Actor
	// BEFORE delivering terminal update to parent.
	finishChildCommand(finalStatus)
	cleanupActor()
	r.finalizeSubagent(parentTurn, subRun, childCmd, childChatID, profile, harness, handle, finalStatus, finalOutput, errText, artifacts, usage)
}

func (r *Runtime) finalizeSubagent(
	parentTurn *activeTurn,
	subRun *SubagentRunRow,
	childCmd *AdmittedTurn,
	childChatID string,
	profile *ProfileRow,
	_ *HarnessRow,
	handle *substrate.ActorHandle,
	finalStatus, finalOutput, errText string,
	artifacts []*harnesspb.ArtifactRef,
	usage usageAccumulator,
) {
	ctx := context.Background()
	var usageBytes json.RawMessage
	var usageMap map[string]any
	if usage.Known {
		usageMap = map[string]any{
			"input_tokens":     usage.InputTokens,
			"output_tokens":    usage.OutputTokens,
			"cached_tokens":    usage.CachedTokens,
			"reasoning_tokens": usage.ReasoningTokens,
			"model":            usage.Model,
			"cost_micros":      usage.CostMicros,
		}
		usageBytes, _ = json.Marshal(usageMap)
	}

	// 1. Update subagent_runs row terminally and project into the Activity run ledger (agent_runs).
	_ = r.store.CompleteSubagentRun(ctx, subRun.ID, finalStatus, finalOutput, errText, usageBytes)
	if childCmd != nil {
		runStatus := "failed"
		failed := true
		switch finalStatus {
		case "completed":
			runStatus = "succeeded"
			failed = false
		case "cancelled":
			runStatus = "cancelled"
			failed = false
		}
		actorUID := ""
		if handle != nil {
			actorUID = handle.UID
		}
		profileID := ""
		if profile != nil {
			profileID = profile.ID
		}
		subID := subRun.ID
		outcome := turnOutcome{
			Status:       finalStatus,
			RunStatus:    runStatus,
			FinalText:    finalOutput,
			ErrorMessage: errText,
			Failed:       failed,
		}
		if err := db.WithTx(ctx, r.store.Pool(), func(tx pgx.Tx) error {
			return r.projectAgentRunTx(ctx, tx, childCmd, profileID, actorUID, &subID, &outcome, usage.totalTokens())
		}); err != nil {
			r.logger.Error("project subagent agent_runs failed", "subagent_run_id", subRun.ID, "child_chat_id", childChatID, "err", err)
		}
	}

	summary := truncateRunes(strings.TrimSpace(finalOutput), 300)
	if summary == "" && errText != "" {
		summary = truncateRunes(errText, 300)
	}

	// 2. Emit Hub / SSE notifications.
	r.emitSubagentEvent(SubagentEvent{
		Type:          "subagent_completed",
		ParentChatID:  subRun.ParentChatID,
		SubagentRunID: subRun.ID,
		ChildChatID:   childChatID,
		Role:          subRun.Role,
		Mode:          subRun.Mode,
		Depth:         subRun.Depth,
		Status:        finalStatus,
		Summary:       summary,
		ErrorMessage:  errText,
		Usage:         usageMap,
	})
	if parentTurn != nil {
		r.publishRunEvent(parentTurn.cmd.ID, RunStreamEvent{
			Event: "subagent_update",
			Data: map[string]any{
				"subagent_run_id": subRun.ID,
				"role":            subRun.Role,
				"status":          finalStatus,
				"terminal":        true,
				"summary":         summary,
				"error_message":   errText,
			},
		})
	}

	// 3. Fire on_subagent_complete MCP lifecycle hooks asynchronously.
	if hooksCfg := r.effectiveHooksConfig(ctx, subRun.OrgID, profile); hooksCfg != nil {
		r.hookRunner.RunRetainHooks(ctx, hooksCfg, HookEventSubagentComplete, HookInput{
			OrgID:         subRun.OrgID,
			ThreadID:      subRun.ParentChatID,
			TurnID:        subRun.ID,
			ProfileSlug:   profile.Slug,
			SubagentRunID: subRun.ID,
			Role:          subRun.Role,
			Principal:     parentTurn.principal,
			UserText:      subRun.Prompt,
			FinalText:     finalOutput,
			Status:        finalStatus,
			ErrorMessage:  errText,
		})
	}

	// 4. Deliver SubagentUpdate to parent stream OR enqueue idle parent wakeup TurnCommand!
	pbStatus := subagentStatusToProto(finalStatus)
	update := &harnesspb.SubagentUpdate{
		SubagentRunId: subRun.ID,
		Role:          subRun.Role,
		Status:        pbStatus,
		Terminal:      true,
		Summary:       summary,
		FinalOutput:   finalOutput,
		ErrorMessage:  errText,
		Artifacts:     artifacts,
		Usage:         usage.toProto(),
	}

	// Check whether the immediate parent Turn is still actively streaming.
	if subRun.Mode != "async" {
		if parentTurn != nil && parentTurn.ctx.Err() == nil {
			select {
			case <-parentTurn.doneCh:
			default:
				if err := parentTurn.sendFrame(&harnesspb.ClientFrame{
					Frame: &harnesspb.ClientFrame_SubagentUpdate{
						SubagentUpdate: update,
					},
				}); err == nil {
					_, _ = r.store.MarkSubagentDelivered(ctx, subRun.ID)
				}
			}
		}
		return
	}

	if finalStatus == "cancelled" {
		return
	}

	wakeupText := formatSubagentWakeupMessage(subRun.Role, subRun.ID, finalStatus, finalOutput, errText)
	subIDCopy := subRun.ID
	wakeup := pendingAsyncWakeup{
		subagentRunID: subRun.ID,
		parentChatID:  subRun.ParentChatID,
		input: RuntimeTurnInput{
			CommandID:     RuntimeEventID("subagent-wakeup:" + subRun.ID),
			OrgID:         subRun.OrgID,
			UserID:        parentTurn.cmd.UserID,
			ChatID:        subRun.ParentChatID,
			Kind:          "subagent_result",
			ProfileID:     parentTurn.cmd.ProfileID,
			SubagentRunID: &subIDCopy,
			UserText:      wakeupText,
			Unattended:    parentTurn.cmd.Unattended,
			Request: map[string]any{
				"kind":            "subagent_result",
				"subagent_run_id": subRun.ID,
				"role":            subRun.Role,
				"status":          finalStatus,
			},
		},
	}

	// For ASYNC children, do NOT mark delivered_at merely because stream.Send succeeded:
	// the parent harness may already be past its final pendingInjectionReason check.
	// Track the wakeup on parentTurn until the harness emits a subagent_consumed ack;
	// if parentTurn settles without consuming it, flushUnconsumedAsyncWakeups enqueues
	// the durable wakeup TurnCommand automatically.
	if parentTurn != nil && parentTurn.trackAsyncWakeup(wakeup) {
		if err := parentTurn.sendFrame(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_SubagentUpdate{
				SubagentUpdate: update,
			},
		}); err == nil {
			return
		}
		// Send failed before parent closed; if still tracked (not yet flushed), deliver durably now.
		if !parentTurn.untrackAsyncWakeup(subRun.ID) {
			return
		}
	}

	r.deliverAsyncSubagentWakeup(ctx, wakeup)
}

func (r *Runtime) handleSubagentConsumedDetail(turn *activeTurn, detail string) {
	if !strings.HasPrefix(detail, "subagent_consumed:") {
		return
	}
	raw := strings.TrimPrefix(detail, "subagent_consumed:")
	for _, part := range strings.Split(raw, ",") {
		subID := strings.TrimSpace(part)
		if subID == "" {
			continue
		}
		if turn != nil {
			turn.untrackAsyncWakeup(subID)
		}
		if r.store != nil {
			_, _ = r.store.MarkSubagentDelivered(context.Background(), subID)
		}
	}
}

func (r *Runtime) flushUnconsumedAsyncWakeups(turn *activeTurn) {
	if turn == nil {
		return
	}
	pending := turn.closeAndDrainAsyncWakeups()
	for _, w := range pending {
		r.deliverAsyncSubagentWakeup(context.Background(), w)
	}
}

func (r *Runtime) deliverAsyncSubagentWakeup(ctx context.Context, w pendingAsyncWakeup) {
	_, delivered, err := r.store.DeliverAsyncSubagentWakeup(ctx, w.subagentRunID, w.input)
	if err != nil {
		r.logger.Warn("atomic async subagent wakeup delivery failed", "subagent_run_id", w.subagentRunID, "parent_chat_id", w.parentChatID, "err", err)
	} else if delivered {
		r.drainAsync(w.parentChatID)
	}
}

// SteerSubagent sends a mid-turn SteerTurn frame directly into an active child subagent's stream
// and journals the steering guidance into the child thread's durable transcript.
func (r *Runtime) SteerSubagent(ctx context.Context, subagentRunID, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return ErrBadRequest("steer text is required")
	}
	r.activeMu.RLock()
	sub := r.activeSubagents[subagentRunID]
	r.activeMu.RUnlock()
	if sub == nil {
		return ErrConflict("subagent_not_running", "subagent is not currently running")
	}
	steerID := crypto.UUIDv7()
	if err := sub.sendFrame(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_SteerTurn{
			SteerTurn: &harnesspb.SteerTurn{
				SteerId: steerID,
				Text:    text,
			},
		},
	}); err != nil {
		return err
	}
	if sub.cmd != nil && sub.cmd.ChatID != "" {
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := r.persistSteeringMessage(persistCtx, sub.cmd.ChatID, steerID, text); err != nil {
			return fmt.Errorf("persist subagent steering message: %w", err)
		}
	}
	return nil
}

// CancelSubagent recursively cancels subagentRunID and all of its active descendants.
func (r *Runtime) CancelSubagent(ctx context.Context, subagentRunID, reason string) error {
	if strings.TrimSpace(reason) == "" {
		reason = "cancelled"
	}
	r.cancelChildSubagentsRecursive(ctx, subagentRunID, reason)

	r.activeMu.RLock()
	sub := r.activeSubagents[subagentRunID]
	r.activeMu.RUnlock()
	if sub == nil {
		// Still ensure DB status and binding are clean if it was spawning/lingering.
		_ = r.store.CompleteSubagentRun(ctx, subagentRunID, "cancelled", "", reason, nil)
		_ = r.store.RevokeActorBindingsBySubagent(ctx, subagentRunID)
		return nil
	}
	wasProvisioning := sub.provisioning.Load()
	if err := r.cancelActiveTurn(ctx, sub, reason); err != nil {
		return err
	}
	// If CancelSubagent raced right as provisioning handed off to childTurn,
	// cancel the handed-off childTurn as well before reporting stopped.
	if wasProvisioning {
		r.activeMu.RLock()
		next := r.activeSubagents[subagentRunID]
		r.activeMu.RUnlock()
		if next != nil && next != sub {
			return r.cancelActiveTurn(ctx, next, reason)
		}
	}
	return nil
}

func (r *Runtime) cancelChildSubagentsRecursive(ctx context.Context, parentSubagentID, reason string) {
	children, err := r.store.ListActiveChildSubagentRuns(ctx, parentSubagentID)
	if err != nil {
		return
	}
	for _, ch := range children {
		_ = r.CancelSubagent(ctx, ch.ID, reason)
	}
}

// CancelSubagentsForChat unconditionally cancels all active subagents belonging to parentChatID.
func (r *Runtime) CancelSubagentsForChat(ctx context.Context, parentChatID, reason string) {
	active, err := r.store.ListActiveSubagentRunsByParentChat(ctx, parentChatID)
	if err != nil || len(active) == 0 {
		return
	}
	for _, sub := range active {
		_ = r.CancelSubagent(ctx, sub.ID, reason)
	}
}

func subagentStatusToProto(s string) harnesspb.SubagentStatus {
	switch s {
	case "running":
		return harnesspb.SubagentStatus_SUBAGENT_STATUS_RUNNING
	case "waiting_approval":
		return harnesspb.SubagentStatus_SUBAGENT_STATUS_WAITING_APPROVAL
	case "completed":
		return harnesspb.SubagentStatus_SUBAGENT_STATUS_COMPLETED
	case "failed":
		return harnesspb.SubagentStatus_SUBAGENT_STATUS_FAILED
	case "cancelled":
		return harnesspb.SubagentStatus_SUBAGENT_STATUS_CANCELLED
	case "timed_out":
		return harnesspb.SubagentStatus_SUBAGENT_STATUS_TIMED_OUT
	default:
		return harnesspb.SubagentStatus_SUBAGENT_STATUS_UNSPECIFIED
	}
}

func formatSubagentWakeupMessage(role, runID, status, finalOutput, errText string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Subagent %q (%s) finished with status: %s]\n", role, runID, status)
	if strings.TrimSpace(finalOutput) != "" {
		b.WriteString(strings.TrimSpace(finalOutput))
	} else if strings.TrimSpace(errText) != "" {
		b.WriteString("Error: ")
		b.WriteString(strings.TrimSpace(errText))
	}
	return b.String()
}

func principalSatisfiesRoles(p PrincipalInfo, allowedRoles []string) bool {
	if len(allowedRoles) == 0 || p.Role == "admin" {
		return true
	}
	for _, req := range allowedRoles {
		if slices.Contains(p.OIDCRoles, req) {
			return true
		}
	}
	return false
}

// DenyAllToolAllowlistSentinel is persisted on actor_bindings.tool_allowlist and
// subagent_runs.tool_allowlist whenever allowlist narrowing produces an empty
// intersection, preserving fail-closed deny-all semantics instead of widening to
// an empty (unrestricted) allowlist.
const DenyAllToolAllowlistSentinel = "__guild_deny_all__"

func callerChatID(caller *activeTurn) string {
	if caller == nil || caller.cmd == nil {
		return ""
	}
	return caller.cmd.ChatID
}

func callerSubagentID(caller *activeTurn) string {
	if caller == nil {
		return ""
	}
	return caller.subagentRunID
}

// authorizeHarnessSubagentControl verifies that a harness-supplied subagent_run_id
// belongs to the caller's organization, owning member, and thread/subagent tree before
// forwarding steer or cancel controls.
func (r *Runtime) authorizeHarnessSubagentControl(ctx context.Context, caller *activeTurn, subagentRunID string) error {
	if caller == nil || caller.cmd == nil {
		return ErrForbidden("caller turn context is unavailable")
	}
	subagentRunID = strings.TrimSpace(subagentRunID)
	if !crypto.IsUUID(subagentRunID) {
		return ErrBadRequest("invalid subagent_run_id")
	}
	callerRootChatID := caller.rootParentChatID
	if callerRootChatID == "" {
		callerRootChatID = caller.cmd.ChatID
	}

	// Fast check against in-memory active subagents if present.
	r.activeMu.RLock()
	activeTarget := r.activeSubagents[subagentRunID]
	r.activeMu.RUnlock()
	if activeTarget != nil {
		if activeTarget.cmd == nil ||
			activeTarget.cmd.OrgID != caller.cmd.OrgID ||
			activeTarget.cmd.UserID != caller.cmd.UserID ||
			activeTarget.rootParentChatID != callerRootChatID {
			return ErrForbidden("subagent does not belong to caller thread tree")
		}
	}

	// Authoritative check against persisted subagent_runs and owning thread bindings
	// (covers both active subagents and DB-backed spawning/lingering rows).
	subRun, err := r.store.GetSubagentRun(ctx, subagentRunID)
	if err != nil {
		return err
	}
	if subRun.OrgID != caller.cmd.OrgID || subRun.ParentChatID != callerRootChatID {
		return ErrForbidden("subagent does not belong to caller thread tree")
	}
	parentBinding, err := r.store.GetChatBinding(ctx, subRun.ParentChatID)
	if err != nil || parentBinding == nil {
		return ErrForbidden("subagent parent thread unavailable")
	}
	if parentBinding.OrgID != caller.cmd.OrgID || parentBinding.UserID != caller.cmd.UserID {
		return ErrForbidden("subagent does not belong to caller member")
	}
	if subRun.ChildChatID != nil && *subRun.ChildChatID != "" {
		childBinding, err := r.store.GetChatBinding(ctx, *subRun.ChildChatID)
		if err != nil || childBinding == nil || childBinding.OrgID != caller.cmd.OrgID || childBinding.UserID != caller.cmd.UserID {
			return ErrForbidden("subagent child thread does not belong to caller member")
		}
	}

	// When the caller is itself a subagent, require strict descendant ancestry via
	// parent_subagent_id so sibling or ancestor subagents cannot be controlled.
	if caller.subagentRunID != "" {
		if subRun.ID == caller.subagentRunID {
			return ErrForbidden("subagent cannot control itself")
		}
		cur := subRun
		isDescendant := false
		visited := map[string]struct{}{cur.ID: {}}
		for cur.ParentSubagentID != nil && *cur.ParentSubagentID != "" {
			parentID := *cur.ParentSubagentID
			if parentID == caller.subagentRunID {
				isDescendant = true
				break
			}
			if _, seen := visited[parentID]; seen {
				break
			}
			visited[parentID] = struct{}{}
			next, err := r.store.GetSubagentRun(ctx, parentID)
			if err != nil || next == nil || next.OrgID != caller.cmd.OrgID || next.ParentChatID != callerRootChatID {
				break
			}
			cur = next
		}
		if !isDescendant {
			return ErrForbidden("subagent is not a descendant of caller subagent")
		}
	}

	return nil
}

func (r *Runtime) handleHarnessSteerSubagent(ctx context.Context, caller *activeTurn, req *harnesspb.SteerSubagentRequest) {
	if req == nil {
		return
	}
	subID := strings.TrimSpace(req.GetSubagentRunId())
	if err := r.authorizeHarnessSubagentControl(ctx, caller, subID); err != nil {
		r.logger.Warn("rejected unauthorized harness steer_subagent request",
			"caller_chat_id", callerChatID(caller),
			"caller_subagent_id", callerSubagentID(caller),
			"target_subagent_id", subID,
			"err", err,
		)
		return
	}
	if err := r.SteerSubagent(ctx, subID, req.GetText()); err != nil {
		r.logger.Warn("harness steer_subagent failed",
			"caller_chat_id", callerChatID(caller),
			"caller_subagent_id", callerSubagentID(caller),
			"target_subagent_id", subID,
			"err", err,
		)
	}
}

func (r *Runtime) handleHarnessCancelSubagent(ctx context.Context, caller *activeTurn, req *harnesspb.CancelSubagentRequest) {
	if req == nil {
		return
	}
	subID := strings.TrimSpace(req.GetSubagentRunId())
	if err := r.authorizeHarnessSubagentControl(ctx, caller, subID); err != nil {
		r.logger.Warn("rejected unauthorized harness cancel_subagent request",
			"caller_chat_id", callerChatID(caller),
			"caller_subagent_id", callerSubagentID(caller),
			"target_subagent_id", subID,
			"err", err,
		)
		return
	}
	if err := r.CancelSubagent(ctx, subID, req.GetReason()); err != nil {
		r.logger.Warn("harness cancel_subagent failed",
			"caller_chat_id", callerChatID(caller),
			"caller_subagent_id", callerSubagentID(caller),
			"target_subagent_id", subID,
			"err", err,
		)
	}
}

func isDenyAllToolAllowlist(allowlist []string) bool {
	for _, entry := range allowlist {
		if strings.TrimSpace(entry) == DenyAllToolAllowlistSentinel {
			return true
		}
	}
	return false
}

// narrowToolAllowlist computes the strict pattern-aware intersection across non-empty
// allowlist layers so a child subagent can never widen privileges beyond its parent or
// target profile while honoring wildcard and separator-normalized patterns matching
// gateway.ToolAllowedByAllowlist.
// If any input layer contains DenyAllToolAllowlistSentinel or intersecting non-empty layers
// produces an empty set, it returns []string{DenyAllToolAllowlistSentinel} instead of an
// empty slice (which would otherwise be interpreted as unrestricted).
func narrowToolAllowlist(layers ...[]string) []string {
	var result []string
	initialized := false
	for _, layer := range layers {
		clean := cleanNonEmpty(layer)
		if len(clean) == 0 {
			continue
		}
		if slices.Contains(clean, DenyAllToolAllowlistSentinel) {
			return []string{DenyAllToolAllowlistSentinel}
		}
		if !initialized {
			result = dedupeSorted(clean)
			initialized = true
			continue
		}
		var next []string
		for _, a := range result {
			for _, b := range clean {
				if inter, ok := intersectToolPatterns(a, b); ok {
					next = append(next, inter)
				}
			}
		}
		result = dedupeSorted(next)
	}
	if !initialized {
		return nil
	}
	if len(result) == 0 {
		return []string{DenyAllToolAllowlistSentinel}
	}
	return result
}

func parseSlugWildcardPattern(p string) (string, bool) {
	for _, suffix := range []string{":*", "__*", ".*", "_*", "/*"} {
		if strings.HasSuffix(p, suffix) {
			slug := strings.TrimSuffix(p, suffix)
			if slug != "" {
				return slug, true
			}
		}
	}
	return "", false
}

func parseExplicitQualifiedPattern(p string) (string, string, bool) {
	for _, sep := range []string{"__", ".", ":", "/"} {
		if idx := strings.Index(p, sep); idx > 0 {
			slug := p[:idx]
			tool := p[idx+len(sep):]
			if slug != "" && tool != "" && tool != "*" {
				return slug, tool, true
			}
		}
	}
	return "", "", false
}

func intersectToolPatterns(a, b string) (string, bool) {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return "", false
	}
	if a == "*" {
		return b, true
	}
	if b == "*" {
		return a, true
	}
	if a == b {
		return a, true
	}

	wildA, isWildA := parseSlugWildcardPattern(a)
	wildB, isWildB := parseSlugWildcardPattern(b)
	if isWildA && isWildB {
		if wildA == wildB {
			return wildA + ":*", true
		}
		return "", false
	}
	if isWildA {
		return intersectSlugWildcardWithConcrete(wildA, b)
	}
	if isWildB {
		return intersectSlugWildcardWithConcrete(wildB, a)
	}

	slugA, toolA, isQualA := parseExplicitQualifiedPattern(a)
	slugB, toolB, isQualB := parseExplicitQualifiedPattern(b)
	if isQualA && isQualB {
		if slugA == slugB && toolA == toolB {
			return slugA + ":" + toolA, true
		}
		return "", false
	}
	if isQualA {
		if b == slugA+"_"+toolA || b == toolA {
			return slugA + ":" + toolA, true
		}
		return "", false
	}
	if isQualB {
		if a == slugB+"_"+toolB || a == toolB {
			return slugB + ":" + toolB, true
		}
		return "", false
	}

	// Both a and b have no explicit separator and no wildcard (e.g. "docs_list_items" vs "list_items").
	// Qualify with ":" so the intersection matches ONLY (<slug>, <tool>) and never a literal raw tool
	// named "<slug>_<tool>" on another integration (which the bare pattern did not authorize).
	if strings.HasSuffix(a, "_"+b) && len(a) > len(b)+1 {
		slug := strings.TrimSuffix(a, "_"+b)
		if slug != "" && !strings.HasSuffix(slug, "_") {
			return slug + ":" + b, true
		}
	}
	if strings.HasSuffix(b, "_"+a) && len(b) > len(a)+1 {
		slug := strings.TrimSuffix(b, "_"+a)
		if slug != "" && !strings.HasSuffix(slug, "_") {
			return slug + ":" + a, true
		}
	}
	return "", false
}

func intersectSlugWildcardWithConcrete(slugW, concrete string) (string, bool) {
	if slugQ, toolQ, isQual := parseExplicitQualifiedPattern(concrete); isQual {
		if slugW == slugQ {
			return slugQ + ":" + toolQ, true
		}
		return "", false
	}
	if strings.HasPrefix(concrete, slugW+"_") && len(concrete) > len(slugW)+1 {
		return slugW + ":" + strings.TrimPrefix(concrete, slugW+"_"), true
	}
	// Raw un-namespaced tool name narrowed under slugW wildcard -> bind strictly to slugW:concrete.
	return slugW + ":" + concrete, true
}

func dedupeSorted(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// mergeToolDenylist computes the sorted deduplicated union of denylist layers
// so child subagents always inherit parent and profile denials.
func mergeToolDenylist(layers ...[]string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, layer := range layers {
		for _, raw := range layer {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			if _, dup := seen[s]; dup {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

func cleanNonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}
