package channels

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/runtime"
)

// SwarmDispatchEvent wakes one specific member of a Task's Swarm Roster.
type SwarmDispatchEvent struct {
	OrgID          string
	TaskID         string
	MemberID       string
	CallerUserID   string
	CallerIsAdmin  bool
	ThreadTitle    string
	TriggerSummary string
	TriggerMessage *TaskComment
	// PostFinalText controls whether non-empty FinalText from the run is echoed
	// onto the swarm conversation automatically (true for human steering / initial brief;
	// false when the agent is expected to post explicitly via task_swarm_post).
	PostFinalText bool
}

// SwarmDispatcher is the minimal async wakeup interface used by HTTP handlers and MCP tools.
type SwarmDispatcher interface {
	DispatchSwarmMember(ctx context.Context, ev SwarmDispatchEvent)
	WakeSwarmPeersForMessage(ctx context.Context, orgID, taskID, callerUserID string, callerIsAdmin bool, msg TaskComment)
}

// DispatchSwarmMember runs one turn for a single Task Swarm member,
// resuming its existing inner chat_id when present, enforcing pause & turn-cap guardrails,
// and updating its live status on the Swarm Roster.
func (d *AgentDispatcher) DispatchSwarmMember(ctx context.Context, ev SwarmDispatchEvent) {
	if d == nil || d.store == nil || d.runner == nil {
		return
	}
	if !crypto.IsUUID(ev.TaskID) || !crypto.IsUUID(ev.MemberID) {
		return
	}

	swarm, err := d.store.GetTaskSwarmInternal(ctx, ev.OrgID, ev.TaskID)
	if err != nil {
		d.logger.Warn("swarm dispatch: load swarm failed", "task_id", ev.TaskID, "err", err)
		return
	}
	if swarm.Paused {
		d.logger.Info("swarm dispatch: skipped because swarm is paused", "task_id", ev.TaskID, "member_id", ev.MemberID)
		return
	}

	var member *TaskSwarmMember
	for i := range swarm.Members {
		if swarm.Members[i].ID == ev.MemberID {
			m := swarm.Members[i]
			member = &m
			break
		}
	}
	if member == nil {
		return
	}
	msg := ev.TriggerMessage
	if msg != nil && !msg.includesPeer(member.ID) {
		return
	}
	humanFollowup := member.SupervisorID == "" && msg != nil && msg.Kind == "comment" && msg.TaskID == ev.TaskID &&
		msg.AuthorUserID != nil && *msg.AuthorUserID == ev.CallerUserID && msg.AuthorProfileID == nil
	if member.Status == SwarmStatusPaused || (member.Status == SwarmStatusDone && !humanFollowup) {
		return
	}

	triggerNote := strings.TrimSpace(ev.TriggerSummary)
	if triggerNote == "" && ev.TriggerMessage != nil {
		sender := strings.TrimSpace(ev.TriggerMessage.AuthorLabel)
		if ev.TriggerMessage.SenderHandle != "" {
			sender = "@" + ev.TriggerMessage.SenderHandle
		}
		body := strings.TrimSpace(ev.TriggerMessage.Body)
		if runes := []rune(body); len(runes) > 200 {
			body = string(runes[:200]) + "..."
		}
		if sender != "" {
			triggerNote = fmt.Sprintf("Message from %s: %s", sender, body)
		} else {
			triggerNote = body
		}
	}

	task, err := d.store.GetTaskByID(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, ev.TaskID)
	if err != nil || task == nil {
		d.logger.Warn("swarm dispatch: load task failed", "task_id", ev.TaskID, "err", err)
		return
	}

	// Capture previous consumed-message watermark before claiming so resumed
	// turns send delta-only board updates without dropping messages that arrived
	// during the previous turn.
	var prevConsumedAt time.Time
	if member.LastConsumedMessageAt != nil {
		prevConsumedAt = *member.LastConsumedMessageAt
	}

	// Atomically claim the member for a turn via CAS so concurrent wakeups can
	// never double-dispatch. If the member is currently working, coalesce the
	// wakeup into pending_wakeup = TRUE; if it just finished between Claim and
	// MarkPending, retry Claim once.
	var requestAt *time.Time
	if humanFollowup {
		requestAt = &msg.CreatedAt
	}
	claimed, ok, claimErr := d.store.claimMemberTurn(ctx, ev.OrgID, ev.TaskID, member.ID, ev.CallerUserID, ev.CallerIsAdmin, requestAt)
	if claimErr != nil {
		d.logger.Warn("swarm dispatch: claim member failed", "task_id", ev.TaskID, "member_id", member.ID, "err", claimErr)
		return
	}
	if !ok {
		if msg != nil && d.deliverLive(ctx, ev.OrgID, task.ID, *member, *msg) {
			return
		}
		marked, markErr := d.store.MarkSwarmMemberPendingWakeupWithCaller(ctx, ev.OrgID, ev.TaskID, member.ID, triggerNote, ev.CallerUserID, ev.CallerIsAdmin)
		if markErr != nil {
			d.logger.Warn("swarm dispatch: mark pending wakeup failed", "task_id", ev.TaskID, "member_id", member.ID, "err", markErr)
			return
		}
		if marked {
			d.logger.Info("swarm dispatch: coalesced wakeup into pending_wakeup", "task_id", ev.TaskID, "member_id", member.ID, "handle", member.Handle)
			return
		}
		// Member may have transitioned out of 'working' right before MarkPending; retry Claim once.
		claimed, ok, claimErr = d.store.claimMemberTurn(ctx, ev.OrgID, ev.TaskID, member.ID, ev.CallerUserID, ev.CallerIsAdmin, requestAt)
		if claimErr != nil || !ok {
			if claimErr == nil && !ok {
				_, _ = d.store.MarkSwarmMemberPendingWakeupWithCaller(ctx, ev.OrgID, ev.TaskID, member.ID, triggerNote, ev.CallerUserID, ev.CallerIsAdmin)
			}
			return
		}
	}
	member = claimed

	runCtx, cancel := d.runContext(ctx)
	defer cancel()

	rebindSingleton := false
	existingChatID := ""
	if member.ChatID != nil {
		existingChatID = strings.TrimSpace(*member.ChatID)
	}
	if crypto.IsUUID(existingChatID) && !d.store.IsTaskOrgVisible(runCtx, ev.OrgID, task.ID) &&
		d.store.IsProfileSingletonChat(runCtx, ev.OrgID, member.ProfileID, existingChatID) {
		// Task visibility became restricted after the singleton profile ran it:
		// move this continuation into a fresh task-specific internal chat so
		// private instructions and results never leak into the shared singleton.
		rebindSingleton = true
		existingChatID = ""
	}
	isResumed := !rebindSingleton && existingChatID != "" && member.TurnCount > 1
	var (
		msgsToShow    []TaskComment
		hasMoreUnread bool
	)
	if isResumed && !prevConsumedAt.IsZero() {
		msgsToShow, hasMoreUnread, _ = d.store.ListSwarmMessagesAfterInternal(runCtx, ev.OrgID, ev.TaskID, member.ID, prevConsumedAt, 30)
	} else {
		msgsToShow, _ = d.store.ListSwarmMessagesInternal(runCtx, ev.OrgID, ev.TaskID, "", member.ID, true, 30)
	}

	var b strings.Builder
	if isResumed {
		if tk := strings.TrimSpace(task.TaskKey); tk != "" {
			fmt.Fprintf(&b, "Update on Task %s \"%s\" (Status: %s).\n", tk, task.Title, taskStatusDisplayLabel(task.Status))
		} else {
			fmt.Fprintf(&b, "Update on Task \"%s\" (Status: %s).\n", task.Title, taskStatusDisplayLabel(task.Status))
		}
	} else {
		if tk := strings.TrimSpace(task.TaskKey); tk != "" {
			fmt.Fprintf(&b, "You are @%s on Task %s \"%s\".\n", member.Handle, tk, task.Title)
			fmt.Fprintf(&b, "Task Key: %s\n", tk)
		} else {
			fmt.Fprintf(&b, "You are @%s on Task \"%s\".\n", member.Handle, task.Title)
		}
		fmt.Fprintf(&b, "Task ID: %s\nStatus: %s\n", task.ID, taskStatusDisplayLabel(task.Status))
		if task.SwarmInstanceSlug != "" {
			fmt.Fprintf(&b, "Swarm Instance: %s\n", task.SwarmInstanceSlug)
		}
		if desc := strings.TrimSpace(task.Description); desc != "" {
			fmt.Fprintf(&b, "Description:\n%s\n", desc)
		}
		if brief := strings.TrimSpace(member.Brief); brief != "" {
			fmt.Fprintf(&b, "\nYour brief:\n%s\n", brief)
		}
	}
	b.WriteString("\n" + sharedWorkInstructions + "\n")
	if msg != nil && msg.SwarmMessage && msg.AuthorUserID != nil && msg.Metadata["swarm_broadcast"] == true {
		b.WriteString("This human message is shared with the team. Only act if the request concerns you. Do not change task state on someone else's behalf. Your final text stays in your thread. Use task_swarm_post with broadcast=true only if you have a useful answer for the team. Skip acknowledgments and standing-by replies.\n")
	}
	if len(swarm.Members) > 0 {
		b.WriteString("\nSwarm Roster:\n")
		for _, m := range swarm.Members {
			modelInfo := m.ModelOverride
			if modelInfo == "" {
				modelInfo = m.ModelRoute
			}
			if m.Harness != "" {
				modelInfo = strings.TrimSpace(modelInfo + " · " + m.Harness)
			}
			fmt.Fprintf(&b, "- @%s (%s%s)\n", m.Handle, m.Status, func() string {
				if modelInfo != "" {
					return ", " + modelInfo
				}
				return ""
			}())
		}
	}
	maxConsumedAt := prevConsumedAt
	for _, c := range msgsToShow {
		if c.CreatedAt.After(maxConsumedAt) {
			maxConsumedAt = c.CreatedAt
		}
	}
	// Only advance to TriggerMessage when no earlier unread messages remain, so
	// a newer trigger can never jump the watermark past undelivered messages.
	if !hasMoreUnread && ev.TriggerMessage != nil && ev.TriggerMessage.CreatedAt.After(maxConsumedAt) {
		maxConsumedAt = ev.TriggerMessage.CreatedAt
	}
	shouldAdvanceConsumedAt := !maxConsumedAt.IsZero() && maxConsumedAt.After(prevConsumedAt)
	if len(msgsToShow) > 0 {
		if isResumed {
			b.WriteString("\nNew task and swarm messages since your last turn:\n")
		} else {
			b.WriteString("\nTask activity, swarm conversation & your DMs:\n")
		}
		for _, c := range msgsToShow {
			speaker := c.AuthorLabel
			if c.SenderHandle != "" {
				speaker = "@" + c.SenderHandle
			}
			if speaker == "" {
				speaker = "Member"
			}
			prefix := "[Card] "
			if c.SwarmMessage {
				prefix = "[Swarm] "
			}
			if c.RecipientHandle != "" {
				prefix = fmt.Sprintf("[DM to @%s] ", c.RecipientHandle)
			}
			if c.Kind == "event" {
				fmt.Fprintf(&b, "* %s %s\n", speaker, strings.TrimSpace(c.Body))
			} else {
				fmt.Fprintf(&b, "%s[%s]: %s\n", prefix, speaker, strings.TrimSpace(c.Body))
			}
		}
		if hasMoreUnread {
			b.WriteString("(More unread messages remain and will be delivered in the next turn; you can also call task_swarm_read.)\n")
		}
	}
	if member.DelegationID != "" {
		fmt.Fprintf(&b, "\nAssignment %s: %s\nUse task_swarm_assignment to read the contract and submit the result. Ending a turn leaves the assignment open.\n", member.DelegationID, member.Brief)
		if member.OutputContract != "" {
			fmt.Fprintf(&b, "Result JSON Schema: %s\n", member.OutputContract)
		}
		fmt.Fprintf(&b, "If the assignment tool is unavailable, submit your final result as a single JSON object with assignment_id %q and a result field matching the contract. Other replies leave the assignment open.\n", member.DelegationID)
	}
	if member.DecisionAnswer != "" && (ev.TriggerMessage == nil || ev.TriggerMessage.Body != member.DecisionAnswer) {
		fmt.Fprintf(&b, "\nHuman decision: %s\n", member.DecisionAnswer)
	}
	if member.Steering != "" {
		fmt.Fprintf(&b, "\nHuman steering instructions, in revision order:\n%s\n", member.Steering)
	}
	if trigger := strings.TrimSpace(ev.TriggerSummary); trigger != "" {
		fmt.Fprintf(&b, "\nTrigger:\n%s\n", trigger)
	}
	if ev.TriggerMessage != nil {
		sender := ev.TriggerMessage.AuthorLabel
		if ev.TriggerMessage.SenderHandle != "" {
			sender = "@" + ev.TriggerMessage.SenderHandle
		}
		if ev.TriggerMessage.RecipientHandle != "" {
			fmt.Fprintf(&b, "\nDirect message from %s to @%s:\n%s\n", sender, ev.TriggerMessage.RecipientHandle, strings.TrimSpace(ev.TriggerMessage.Body))
		} else {
			fmt.Fprintf(&b, "\nLatest message from %s:\n%s\n", sender, strings.TrimSpace(ev.TriggerMessage.Body))
		}
	}
	if !isResumed {
		b.WriteString("\nCoordination rules:\n")
		b.WriteString("- Humans can see targeted and broadcast swarm posts. Use task_comment_post(task_id, body) for updates intended for the task card.\n")
		b.WriteString("- Use task_swarm_read(task_id) and task_swarm_roster(task_id) to inspect peer updates.\n")
		b.WriteString("- Use task_swarm_spawn_worker to add a teammate, spawn_subagent for temporary help when available, and channel_task_update to report progress.\n")
		b.WriteString("- If no further action is needed, stay concise and do not spam the board.\n")
	}

	threadTitle := normalizeSwarmThreadTitle(ev.ThreadTitle)
	if threadTitle == "" {
		threadTitle = normalizeSwarmThreadTitle(member.ThreadTitle)
	}

	metadata := map[string]string{
		"source":           "task_swarm",
		"internal":         "true",
		"session_mode":     "per_task",
		"task_id":          task.ID,
		"swarm_member_id":  member.ID,
		"swarm_handle":     member.Handle,
		"swarm_turn_count": fmt.Sprintf("%d", member.TurnCount),
	}
	if shouldAdvanceConsumedAt {
		metadata["swarm_consumed_at"] = maxConsumedAt.UTC().Format(time.RFC3339Nano)
	}
	if hasMoreUnread {
		metadata["swarm_has_more_unread"] = "true"
	}
	if threadTitle != "" {
		metadata["thread_title"] = threadTitle
	}
	if rebindSingleton || existingChatID == "" {
		metadata["force_new_session"] = "true"
	} else if existingChatID != "" {
		metadata["chat_id"] = existingChatID
	}
	if member.DestinationMachine != "" {
		metadata["destination_machine"] = member.DestinationMachine
	}
	if member.WorktreeBase != "" {
		metadata["worktree_base"] = member.WorktreeBase
		if member.MachineID != "" {
			metadata["destination_machine"] = member.MachineID
		}
	}
	if member.ModelOverride != "" {
		metadata["model"] = member.ModelOverride
	}
	if task.ChannelID != nil && *task.ChannelID != "" {
		metadata["channel_id"] = *task.ChannelID
	}
	if task.ProjectID != nil && *task.ProjectID != "" {
		metadata["project_id"] = *task.ProjectID
	}
	if task.AssigneeType != nil && *task.AssigneeType == "swarm" && task.AssigneeID != nil && strings.TrimSpace(*task.AssigneeID) != "" {
		if agentSwarm, serr := d.store.GetAgentSwarm(runCtx, ev.OrgID, strings.TrimSpace(*task.AssigneeID)); serr == nil && agentSwarm != nil {
			metadata["swarm_id"] = agentSwarm.ID
			metadata["swarm_instance_slug"] = task.SwarmInstanceSlug
			if pool := strings.TrimSpace(agentSwarm.MachinePool); pool != "" {
				metadata["machine_pool"] = pool
			}
		}
	}

	runStartedAt := time.Now().UTC()
	res, err := d.runner.RunProfile(runtime.WithSwarmProfile(runCtx, member.ProfileID), ev.OrgID, ev.CallerUserID, member.ProfileSlug, b.String(), metadata)

	postCtx, postCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer postCancel()

	failed := false
	var replyBody string
	if err != nil {
		failed = true
		d.logger.Warn("swarm member run failed", "task_id", task.ID, "handle", member.Handle, "err", err)
		replyBody = fmt.Sprintf("@%s encountered an error: %s", member.Handle, conciseErr(err.Error()))
	} else if res.Status == "failed" || res.Status == "cancelled" {
		failed = true
		msg := strings.TrimSpace(res.ErrorMessage)
		if msg == "" {
			msg = "run " + res.Status
		}
		replyBody = fmt.Sprintf("@%s failed: %s", member.Handle, conciseErr(msg))
	} else {
		replyBody = strings.TrimSpace(res.FinalText)
	}

	// A tool-less harness can explicitly submit the same contract. Ordinary
	// progress text must never settle a delegation.
	var resultParent string
	var rejection error
	if !failed && member.DelegationID != "" && replyBody != "" {
		var envelope struct {
			ID     string          `json:"assignment_id"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal([]byte(replyBody), &envelope) == nil && envelope.ID == member.DelegationID && envelope.Result != nil {
			var value any
			if rejection = json.Unmarshal(envelope.Result, &value); rejection == nil {
				resultParent, rejection = d.store.submitDelegation(postCtx, ev.OrgID, task.ID, member.ID, member.DelegationID, value, &member.TurnCount)
			}
			replyBody = ""
		}
	}
	// Advance the consumed-message watermark only after RunProfile succeeded/ran
	// (idempotent with HeadlessAdapter.Start's post-Submit update; if server
	// restarted before durable admission, the watermark stays untouched so
	// recovery re-delivers the unread batch).
	if shouldAdvanceConsumedAt && err == nil {
		_ = d.store.AdvanceSwarmMemberConsumedAt(postCtx, ev.OrgID, ev.TaskID, member.ID, maxConsumedAt)
	}
	if hasMoreUnread && err == nil {
		_, _ = d.store.MarkSwarmMemberPendingWakeupWithCaller(postCtx, ev.OrgID, ev.TaskID, member.ID, "Remaining unread task and swarm messages & DMs", ev.CallerUserID, ev.CallerIsAdmin)
	}
	// Preserve done/paused status if the agent or a human changed it during the turn,
	// and atomically consume any coalesced pending_wakeup flag.
	nextStatus := SwarmStatusIdle
	if failed {
		nextStatus = SwarmStatusFailed
	}
	updatedMember, hadPendingWakeup, pendingNote, pendingCallerUserID, pendingCallerIsAdmin, uerr := d.store.CompleteSwarmMemberTurnWithCaller(postCtx, ev.OrgID, task.ID, member.ID, nextStatus, strings.TrimSpace(res.ChatID), member.TurnCount)
	if uerr != nil {
		d.logger.Warn("swarm member state update failed", "task_id", task.ID, "handle", member.Handle, "err", uerr)
		return
	}
	if threadTitle != "" && crypto.IsUUID(strings.TrimSpace(res.ChatID)) {
		if terr := d.store.SetSwarmChatThreadTitle(postCtx, ev.OrgID, strings.TrimSpace(res.ChatID), member.ID, member.Handle, threadTitle); terr != nil {
			d.logger.Warn("swarm member chat title update failed", "task_id", task.ID, "handle", member.Handle, "err", terr)
		}
	}

	if resultParent != "" && rejection == nil {
		go d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{OrgID: ev.OrgID, TaskID: task.ID, MemberID: resultParent, CallerUserID: ev.CallerUserID, CallerIsAdmin: ev.CallerIsAdmin, TriggerSummary: "Read and acknowledge the submitted result for " + member.DelegationID + " using task_swarm_assignment."})
		return
	}
	if rejection != nil && updatedMember.Status == SwarmStatusIdle {
		hadPendingWakeup = true
		pendingNote += "\nAssignment submission rejected: " + rejection.Error()
	}
	// Pausing or retiring a member cancels its runner. Only a Turn that
	// actually transitioned to failed owns a failure event and a retry.
	if failed && updatedMember.Status != SwarmStatusFailed {
		return
	}
	if updatedMember.Status == SwarmStatusDone && member.DelegationID != "" {
		return
	}
	if failed {
		d.store.RecordTaskEvent(postCtx, ev.OrgID, task.ID, nil, &member.ProfileID, member.Handle, replyBody)
		if member.SupervisorID != "" {
			if latestSwarm, serr := d.store.GetTaskSwarmInternal(postCtx, ev.OrgID, task.ID); serr == nil && !latestSwarm.Paused {
				for _, m := range latestSwarm.Members {
					if m.ID != member.SupervisorID || m.ID == member.ID {
						continue
					}
					if m.Status == SwarmStatusPaused || m.Status == SwarmStatusDone {
						break
					}
					parentID := m.ID
					trigger := fmt.Sprintf("Worker @%s failed (%s). Inspect the error, retry or delegate to another worker, or mark the task blocked if unrecoverable.", member.Handle, replyBody)
					go d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
						OrgID:          ev.OrgID,
						TaskID:         task.ID,
						MemberID:       parentID,
						CallerUserID:   ev.CallerUserID,
						CallerIsAdmin:  ev.CallerIsAdmin,
						TriggerSummary: trigger,
						PostFinalText:  false,
					})
					break
				}
			}
		}
		return
	}

	// When a worker finishes its turn, ensure the posted message wakes peers and also
	// notifies the Swarm Supervisor (even if the worker posted via task_swarm_post) unless
	// the worker already woke the Supervisor during this turn.
	var postedMsg *TaskComment
	if ev.PostFinalText && !d.store.HasAgentCommentSince(postCtx, ev.OrgID, task.ID, member.ProfileID, member.ID, runStartedAt) {
		bodyToPost := replyBody

		if bodyToPost != "" {
			if runes := []rune(bodyToPost); len(runes) > maxTaskCommentRunes-128 {
				head := string(runes[:(maxTaskCommentRunes-128)/3])
				tail := string(runes[len(runes)-(maxTaskCommentRunes-128)*2/3:])
				bodyToPost = fmt.Sprintf("%s\n\n... [%d chars omitted] ...\n\n%s", head, len(runes)-(maxTaskCommentRunes-128), tail)
			}
			posted, postErr := d.store.postParticipantReply(postCtx, ev.OrgID, task.ID, PostSwarmMessageInput{
				ProfileID:      member.ProfileID,
				ProfileLabel:   member.ProfileLabel,
				SenderMemberID: member.ID,
				SenderHandle:   member.Handle,
				ParentCommentID: func() string {
					if ev.TriggerMessage != nil && ev.TriggerMessage.SwarmMessage && ev.TriggerMessage.ParentCommentID != nil {
						return *ev.TriggerMessage.ParentCommentID
					}
					return ""
				}(),
				Body: bodyToPost,
			}, nil)
			if postErr != nil {
				d.logger.Warn("swarm member post reply failed; continuing to Supervisor wakeup", "task_id", task.ID, "handle", member.Handle, "err", postErr)
			} else {
				postedMsg = &posted
				d.WakeSwarmPeersForMessage(context.Background(), ev.OrgID, task.ID, ev.CallerUserID, ev.CallerIsAdmin, posted)
			}
		}
	}

	// Always notify the Swarm Supervisor when a worker finishes an initial spawn turn
	// or a follow-up turn delegated by the Supervisor, unless the worker already woke
	// the Supervisor.
	if member.SupervisorID != "" && member.DelegationID == "" {
		if latestSwarm, serr := d.store.GetTaskSwarmInternal(postCtx, ev.OrgID, task.ID); serr == nil && !latestSwarm.Paused {
			for _, m := range latestSwarm.Members {
				if m.ID != member.SupervisorID || m.ID == member.ID {
					continue
				}
				wokeBySupervisor := ev.TriggerMessage == nil ||
					(ev.TriggerMessage.SenderMemberID != nil && *ev.TriggerMessage.SenderMemberID == m.ID)
				if !wokeBySupervisor {
					break
				}
				if m.Status == SwarmStatusPaused || m.Status == SwarmStatusDone {
					break
				}
				if d.store.HasMemberWokenPeerSince(postCtx, ev.OrgID, task.ID, member.ID, m.ID, m.Handle, runStartedAt) {
					break // Already woken via @mention or DM in this turn.
				}
				parentID := m.ID
				trigger := fmt.Sprintf("@%s finished a turn. Review any new findings in the task conversation.", member.Handle)
				msgCopy := postedMsg
				if msgCopy == nil {
					msgCopy = d.store.LatestMemberCommentSince(postCtx, ev.OrgID, task.ID, member.ID, m.ID, runStartedAt)
				}
				go d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
					OrgID:          ev.OrgID,
					TaskID:         task.ID,
					MemberID:       parentID,
					CallerUserID:   ev.CallerUserID,
					CallerIsAdmin:  ev.CallerIsAdmin,
					TriggerSummary: trigger,
					TriggerMessage: msgCopy,
					PostFinalText:  false,
				})
				break
			}
		}
	}

	// If a wakeup arrived while this member was working, dispatch it immediately
	// now that the member is idle (unless the swarm is paused/retired).
	if hadPendingWakeup && updatedMember.Status == SwarmStatusIdle {
		if latestSwarm, serr := d.store.GetTaskSwarmInternal(postCtx, ev.OrgID, task.ID); serr == nil && !latestSwarm.Paused {
			summary := strings.TrimSpace(pendingNote)
			if summary == "" {
				summary = "New swarm updates arrived while your previous turn was running. Review the latest swarm conversation messages and continue."
			}
			wakeupCallerUserID := ev.CallerUserID
			wakeupCallerIsAdmin := ev.CallerIsAdmin
			if crypto.IsUUID(pendingCallerUserID) {
				wakeupCallerUserID = pendingCallerUserID
				wakeupCallerIsAdmin = pendingCallerIsAdmin
			}
			go d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
				OrgID:          ev.OrgID,
				TaskID:         task.ID,
				MemberID:       member.ID,
				CallerUserID:   wakeupCallerUserID,
				CallerIsAdmin:  wakeupCallerIsAdmin,
				TriggerSummary: summary,
				// Never auto-echo coalesced wakeup replies to the public board
				// because the coalesced trigger may include a private peer DM.
				PostFinalText: false,
			})
		}
	}
}

// stripMarkdownCode removes fenced code blocks (```...```) and inline code spans (`...`)
// from body so quoted @handles in narrative text or logs do not trigger mention wakeups.
func stripMarkdownCode(body string) string {
	if !strings.ContainsRune(body, '`') {
		return body
	}
	var b strings.Builder
	b.Grow(len(body))
	n := len(body)
	for i := 0; i < n; {
		if body[i] != '`' {
			b.WriteByte(body[i])
			i++
			continue
		}
		ticks := 0
		for i+ticks < n && body[i+ticks] == '`' {
			ticks++
		}
		if ticks >= 3 {
			// Fenced code block: advance until a closing fence of at least `ticks` backticks.
			j := i + ticks
			closed := false
			for j < n {
				if body[j] != '`' {
					j++
					continue
				}
				closeTicks := 0
				for j+closeTicks < n && body[j+closeTicks] == '`' {
					closeTicks++
				}
				if closeTicks >= ticks {
					b.WriteByte(' ')
					i = j + closeTicks
					closed = true
					break
				}
				j += closeTicks
			}
			if !closed {
				b.WriteByte(' ')
				break
			}
			continue
		}
		// Inline code span: look for a matching exact `ticks`-backtick delimiter.
		j := i + ticks
		closed := false
		for j < n {
			if body[j] != '`' {
				j++
				continue
			}
			closeTicks := 0
			for j+closeTicks < n && body[j+closeTicks] == '`' {
				closeTicks++
			}
			if closeTicks == ticks {
				b.WriteByte(' ')
				i = j + closeTicks
				closed = true
				break
			}
			j += closeTicks
		}
		if !closed {
			// Unmatched backtick(s): emit literally so following text is preserved.
			b.WriteString(body[i : i+ticks])
			i += ticks
		}
	}
	return b.String()
}

// WakeSwarmPeersForMessage wakes either the explicit DM recipient or any @handle-mentioned
// peer swarm members on a newly posted swarm message (never waking the sender).
func (d *AgentDispatcher) WakeSwarmPeersForMessage(ctx context.Context, orgID, taskID, callerUserID string, callerIsAdmin bool, msg TaskComment) {
	if d == nil || d.store == nil || d.runner == nil {
		return
	}
	swarm, err := d.store.GetTaskSwarmInternal(ctx, orgID, taskID)
	if err != nil || swarm.Paused || len(swarm.Members) == 0 {
		return
	}

	senderID := ""
	if msg.SenderMemberID != nil {
		senderID = *msg.SenderMemberID
	}

	body := stripMarkdownCode(msg.Body)
	for _, m := range swarm.Members {
		if m.ID == senderID || m.Status == SwarmStatusPaused || m.Status == SwarmStatusDone {
			continue
		}
		direct := msg.RecipientMemberID != nil || msg.RecipientHandle != ""
		if direct && (msg.RecipientMemberID == nil || *msg.RecipientMemberID != m.ID) {
			continue
		}
		_, targeted := msg.Metadata["swarm_targets"]
		if !msg.includesPeer(m.ID) {
			continue
		}
		broadcast := msg.Metadata["swarm_broadcast"] == true
		addressed := direct || targeted || broadcast || bodyMentionsToken(body, m.Handle)
		if !addressed && m.Status != SwarmStatusWorking {
			continue
		}
		go func(m TaskSwarmMember) {
			if !addressed {
				d.deliverLive(context.Background(), orgID, taskID, m, msg)
				return
			}
			d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{OrgID: orgID, TaskID: taskID, MemberID: m.ID, CallerUserID: callerUserID, CallerIsAdmin: callerIsAdmin, TriggerMessage: &msg, PostFinalText: !direct && !targeted && !broadcast})
		}(m)
	}

}

func (c TaskComment) includesPeer(id string) bool {
	targets, targeted := c.Metadata["swarm_targets"].(map[string]any)
	return !targeted || targets[id] != nil
}

// Explicit handles win. A unique opening name also supports "lead, why ..."
// for a roster containing handles such as team-lead-1 and team-builder-1.
func humanSwarmTargets(body string, members []TaskSwarmMember) []TaskSwarmMember {
	if matches := matchSwarmMembersInBody(body, members); len(matches) > 0 {
		return matches
	}
	words := strings.Fields(strings.ToLower(body))
	if len(words) == 0 {
		return nil
	}
	first := strings.TrimPrefix(strings.TrimRight(words[0], ",:!?"), "@")
	if first == "" {
		return nil
	}
	var found []TaskSwarmMember
	for _, m := range members {
		name := strings.ToLower(m.Handle)
		base := name
		if i := strings.LastIndexByte(name, '-'); i > 0 {
			if _, err := strconv.Atoi(name[i+1:]); err == nil {
				base = name[:i]
			}
		}
		if first == name || first == base || strings.HasSuffix(base, "-"+first) || strings.HasSuffix(name, "-"+first) {
			found = append(found, m)
		}
	}
	if len(found) == 1 {
		return found
	}
	return nil
}

// Addressing is public. Private messages never enter the shared snapshot.
func addressedHandles(body, sender string, members []TaskSwarmMember) []string {
	var handles []string
	for _, member := range matchSwarmMembersInBody(body, members) {
		if !strings.EqualFold(sender, member.Handle) {
			handles = append(handles, member.Handle)
		}
	}
	return handles
}

// matchSwarmMembersInBody returns swarm members whose @handle is explicitly mentioned in body.
func matchSwarmMembersInBody(body string, members []TaskSwarmMember) []TaskSwarmMember {
	strippedBody := stripMarkdownCode(body)
	if !strings.Contains(strippedBody, "@") || len(members) == 0 {
		return nil
	}
	var out []TaskSwarmMember
	seen := make(map[string]struct{})
	for _, m := range members {
		if _, dup := seen[m.ID]; dup {
			continue
		}
		if bodyMentionsToken(strippedBody, m.Handle) {
			seen[m.ID] = struct{}{}
			out = append(out, m)
		}
	}
	return out
}

// WithPeerDelivery connects active members to the same durable step boundary
// used for steering. Idle members read the timeline on their next turn.
func (d *AgentDispatcher) WithPeerDelivery(send func(context.Context, string, string) error) *AgentDispatcher {
	d.steerPeer = send
	return d
}

func (d *AgentDispatcher) deliverLive(ctx context.Context, org, task string, m TaskSwarmMember, msg TaskComment) bool {
	if d.steerPeer == nil || m.Status != SwarmStatusWorking || m.ChatID == nil || msg.TaskID != task || msg.Kind != "comment" {
		return false
	}
	if msg.RecipientMemberID != nil && *msg.RecipientMemberID != m.ID || msg.RecipientHandle != "" && msg.RecipientMemberID == nil {
		return false
	}
	if !msg.includesPeer(m.ID) {
		return false
	}
	if msg.SenderMemberID != nil && *msg.SenderMemberID == m.ID {
		return false
	}
	if d.store.IsProfileSingletonChat(ctx, org, m.ProfileID, *m.ChatID) {
		return false
	}
	sender := msg.AuthorLabel
	if msg.SenderHandle != "" {
		sender = "@" + msg.SenderHandle
	}
	scope := "Task message"
	if msg.RecipientMemberID != nil {
		scope = "Direct message"
	}
	text := fmt.Sprintf("%s from %s [%s]: %s", scope, sender, msg.ID, msg.Body)
	return d.steerPeer(ctx, *m.ChatID, text) == nil
}
