package channels

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"guild.dev/server/pkg/crypto"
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
	// onto the Task Message Board automatically (true for human steering / initial brief;
	// false when the agent is expected to post explicitly via task_swarm_post).
	PostFinalText bool
}

// SwarmDispatcher is the minimal async wakeup interface used by HTTP handlers and MCP tools.
type SwarmDispatcher interface {
	DispatchSwarmMember(ctx context.Context, ev SwarmDispatchEvent)
	WakeSwarmPeersForMessage(ctx context.Context, orgID, taskID, callerUserID string, callerIsAdmin bool, msg TaskComment)
}

// DispatchSwarmMember runs one turn for a single Task Swarm member (Lead or Worker),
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
	if member.Status == SwarmStatusPaused || member.Status == SwarmStatusDone {
		return
	}

	if swarm.MaxTurns > 0 && swarm.TotalTurns >= swarm.MaxTurns {
		d.store.RecordTaskEvent(ctx, ev.OrgID, ev.TaskID, nil, &member.ProfileID, member.Handle,
			fmt.Sprintf("paused swarm after reaching turn limit (%d)", swarm.MaxTurns))
		_, _ = d.store.UpdateSwarmMemberState(ctx, ev.OrgID, ev.TaskID, member.ID, SwarmStatusPaused, "", false)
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
	if isClosedTaskStatus(task.Status) {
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
	claimed, ok, claimErr := d.store.ClaimSwarmMemberForTurnWithCaller(ctx, ev.OrgID, ev.TaskID, member.ID, ev.CallerUserID, ev.CallerIsAdmin)
	if claimErr != nil {
		d.logger.Warn("swarm dispatch: claim member failed", "task_id", ev.TaskID, "member_id", member.ID, "err", claimErr)
		return
	}
	if !ok {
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
		claimed, ok, claimErr = d.store.ClaimSwarmMemberForTurnWithCaller(ctx, ev.OrgID, ev.TaskID, member.ID, ev.CallerUserID, ev.CallerIsAdmin)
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
		msgsToShow     []TaskComment
		hasMoreUnread  bool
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
			fmt.Fprintf(&b, "You are @%s (%s) on Task %s \"%s\".\n", member.Handle, member.Role, tk, task.Title)
			fmt.Fprintf(&b, "Task Key: %s\n", tk)
		} else {
			fmt.Fprintf(&b, "You are @%s (%s) on Task \"%s\".\n", member.Handle, member.Role, task.Title)
		}
		fmt.Fprintf(&b, "Task ID: %s\nStatus: %s\n", task.ID, taskStatusDisplayLabel(task.Status))
		if desc := strings.TrimSpace(task.Description); desc != "" {
			fmt.Fprintf(&b, "Description:\n%s\n", desc)
		}
		if brief := strings.TrimSpace(member.Brief); brief != "" {
			fmt.Fprintf(&b, "\nYour brief:\n%s\n", brief)
		}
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
			fmt.Fprintf(&b, "- @%s (%s, %s%s)\n", m.Handle, m.Role, m.Status, func() string {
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
			b.WriteString("\nNew board messages & DMs since your last turn:\n")
		} else {
			b.WriteString("\nTask Message Board & your DMs:\n")
		}
		for _, c := range msgsToShow {
			speaker := c.AuthorLabel
			if c.SenderHandle != "" {
				speaker = "@" + c.SenderHandle
			}
			if speaker == "" {
				speaker = "Member"
			}
			prefix := ""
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
		b.WriteString("- Use task_swarm_post(task_id, body) to share findings on the Task Message Board, or pass to_handle to DM a peer directly.\n")
		b.WriteString("- Use task_swarm_read(task_id) and task_swarm_roster(task_id) to inspect peer updates.\n")
		if member.Role == SwarmRoleLead {
			b.WriteString("- As Lead, you may spawn workers with task_swarm_spawn_worker(task_id, profile_slug, handle, brief, title) and call channel_task_update(task_id, status) to move the task to blocked, needs_review, or done when converged.\n")
		} else {
			b.WriteString("- Share dead ends or blockers early with peers via DM or board post, and submit your assignment with task_swarm_assignment when complete. For unassigned work use task_swarm_set_status.\n")
		}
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
	if rebindSingleton {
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
			if pool := strings.TrimSpace(agentSwarm.MachinePool); pool != "" {
				metadata["machine_pool"] = pool
			}
		}
	}

	runStartedAt := time.Now().UTC()
	res, err := d.runner.RunProfile(runCtx, ev.OrgID, ev.CallerUserID, member.ProfileSlug, b.String(), metadata)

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
		_, _ = d.store.MarkSwarmMemberPendingWakeupWithCaller(postCtx, ev.OrgID, ev.TaskID, member.ID, "Remaining unread board messages & DMs", ev.CallerUserID, ev.CallerIsAdmin)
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

	// If this member is the Lead and the task has no chat_id yet (or we rebound
	// away from a shared singleton chat because task visibility became restricted),
	// bind the task's execution thread to the new chat.
	if member.Role == SwarmRoleLead && strings.TrimSpace(res.ChatID) != "" && crypto.IsUUID(res.ChatID) && (task.ChatID == nil || *task.ChatID == "" || rebindSingleton) {
		cid := strings.TrimSpace(res.ChatID)
		_, _ = d.store.UpdateTaskByID(postCtx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, task.ID, UpdateTaskPatch{
			ChatID:            &cid,
			ActorProfileID:    member.ProfileID,
			ActorProfileLabel: member.ProfileLabel,
		})
	}

	if resultParent != "" && rejection == nil {
		go d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{OrgID: ev.OrgID, TaskID: task.ID, MemberID: resultParent, CallerUserID: ev.CallerUserID, CallerIsAdmin: ev.CallerIsAdmin, TriggerSummary: "Read and acknowledge the submitted result for " + member.DelegationID + " using task_swarm_assignment."})
		return
	}
	if rejection != nil && updatedMember.Status == SwarmStatusIdle {
		hadPendingWakeup = true
		pendingNote += "\nAssignment submission rejected: " + rejection.Error()
	}
	if updatedMember.Status == SwarmStatusDone && member.DelegationID != "" {
		return
	}
	if failed {
		d.store.RecordTaskEvent(postCtx, ev.OrgID, task.ID, nil, &member.ProfileID, member.Handle, replyBody)
		// Wake the Swarm Lead on worker failure so recoverable worker errors never
		// silently deadlock the swarm (SRS-46a).
		if member.Role != SwarmRoleLead {
			latestClosed := false
			if d.store.pool != nil {
				var curStatus string
				if qerr := d.store.pool.QueryRow(postCtx, `SELECT status FROM channel_tasks WHERE id = $1::uuid AND org_id = $2::uuid`, task.ID, ev.OrgID).Scan(&curStatus); qerr == nil {
					latestClosed = isClosedTaskStatus(curStatus)
				}
			}
			if !latestClosed {
				if latestSwarm, serr := d.store.GetTaskSwarmInternal(postCtx, ev.OrgID, task.ID); serr == nil && !latestSwarm.Paused {
					if latestSwarm.MaxTurns <= 0 || latestSwarm.TotalTurns < latestSwarm.MaxTurns {
						for _, m := range latestSwarm.Members {
							if (member.SupervisorID != "" && m.ID != member.SupervisorID) || (member.SupervisorID == "" && m.Role != SwarmRoleLead) || m.ID == member.ID {
								continue
							}
							if m.Status == SwarmStatusPaused || m.Status == SwarmStatusDone {
								break
							}
							leadID := m.ID
							trigger := fmt.Sprintf("Worker @%s failed (%s). Inspect the error, retry or delegate to another worker, or mark the task blocked if unrecoverable.", member.Handle, replyBody)
							go d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
								OrgID:          ev.OrgID,
								TaskID:         task.ID,
								MemberID:       leadID,
								CallerUserID:   ev.CallerUserID,
								CallerIsAdmin:  ev.CallerIsAdmin,
								TriggerSummary: trigger,
								PostFinalText:  false,
							})
							break
						}
					}
				}
			}
		}
		return
	}

	// When a worker finishes its turn, ensure the posted message wakes peers and also
	// notifies the Swarm Lead (even if the worker posted via task_swarm_post) unless
	// the worker already woke the Lead during this turn.
	var postedMsg *TaskComment
	if ev.PostFinalText && !d.store.HasAgentCommentSince(postCtx, ev.OrgID, task.ID, member.ProfileID, member.ID, runStartedAt) {
		bodyToPost := replyBody
		if bodyToPost == "" && member.Role != SwarmRoleLead {
			bodyToPost = fmt.Sprintf("@%s finished its turn without posting a text summary.", member.Handle)
		}
		if bodyToPost != "" {
			if runes := []rune(bodyToPost); len(runes) > maxTaskCommentRunes-128 {
				head := string(runes[:(maxTaskCommentRunes-128)/3])
				tail := string(runes[len(runes)-(maxTaskCommentRunes-128)*2/3:])
				bodyToPost = fmt.Sprintf("%s\n\n... [%d chars omitted] ...\n\n%s", head, len(runes)-(maxTaskCommentRunes-128), tail)
			}
			posted, postErr := d.store.PostSwarmMessage(postCtx, ev.OrgID, task.ID, PostSwarmMessageInput{
				ProfileID:      member.ProfileID,
				ProfileLabel:   member.ProfileLabel,
				SenderMemberID: member.ID,
				SenderHandle:   member.Handle,
				ParentCommentID: func() string {
					if ev.TriggerMessage != nil && ev.TriggerMessage.ParentCommentID != nil {
						return *ev.TriggerMessage.ParentCommentID
					}
					return ""
				}(),
				Body: bodyToPost,
			})
			if postErr != nil {
				d.logger.Warn("swarm member post reply failed; continuing to Lead wakeup", "task_id", task.ID, "handle", member.Handle, "err", postErr)
			} else {
				postedMsg = &posted
				d.WakeSwarmPeersForMessage(context.Background(), ev.OrgID, task.ID, ev.CallerUserID, ev.CallerIsAdmin, posted)
			}
		}
	}

	latestTaskClosed := false
	if d.store.pool != nil {
		var curStatus string
		if qerr := d.store.pool.QueryRow(postCtx, `SELECT status FROM channel_tasks WHERE id = $1::uuid AND org_id = $2::uuid`, task.ID, ev.OrgID).Scan(&curStatus); qerr == nil {
			latestTaskClosed = isClosedTaskStatus(curStatus)
		}
	}

	// Always notify the Swarm Lead when a worker finishes an initial spawn turn
	// or a follow-up turn delegated by the Lead, unless the worker already woke
	// the Lead or the task is closed / at max turns.
	if member.Role != SwarmRoleLead && member.DelegationID == "" && !latestTaskClosed {
		if latestSwarm, serr := d.store.GetTaskSwarmInternal(postCtx, ev.OrgID, task.ID); serr == nil && !latestSwarm.Paused {
			if latestSwarm.MaxTurns <= 0 || latestSwarm.TotalTurns < latestSwarm.MaxTurns {
				for _, m := range latestSwarm.Members {
					if (member.SupervisorID != "" && m.ID != member.SupervisorID) || (member.SupervisorID == "" && m.Role != SwarmRoleLead) || m.ID == member.ID {
						continue
					}
					wokeByLead := ev.TriggerMessage == nil ||
						(ev.TriggerMessage.SenderMemberID != nil && *ev.TriggerMessage.SenderMemberID == m.ID)
					if !wokeByLead {
						break
					}
					if m.Status == SwarmStatusPaused || m.Status == SwarmStatusDone {
						break
					}
					if d.store.HasMemberWokenPeerSince(postCtx, ev.OrgID, task.ID, member.ID, m.ID, m.Handle, runStartedAt) {
						break // Already woken via @mention or DM in this turn.
					}
					leadID := m.ID
					trigger := fmt.Sprintf("Worker @%s completed its turn. Review its findings on the Task Message Board, delegate verification if needed, or update task status (blocked / needs_review / done).", member.Handle)
					msgCopy := postedMsg
					if msgCopy == nil {
						msgCopy = d.store.LatestMemberCommentSince(postCtx, ev.OrgID, task.ID, member.ID, m.ID, runStartedAt)
					}
					go d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
						OrgID:          ev.OrgID,
						TaskID:         task.ID,
						MemberID:       leadID,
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
	}

	// If a wakeup arrived while this member was working, dispatch it immediately
	// now that the member is idle (unless the task is terminal or swarm is paused/retired).
	if hadPendingWakeup && updatedMember.Status == SwarmStatusIdle && !latestTaskClosed {
		if latestSwarm, serr := d.store.GetTaskSwarmInternal(postCtx, ev.OrgID, task.ID); serr == nil && !latestSwarm.Paused {
			if latestSwarm.MaxTurns <= 0 || latestSwarm.TotalTurns < latestSwarm.MaxTurns {
				summary := strings.TrimSpace(pendingNote)
				if summary == "" {
					summary = "New swarm updates arrived while your previous turn was running. Review the latest Task Message Board messages and continue."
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
}

// isClosedTaskStatus reports whether a task is in a terminal/closed state
// where swarm peer wakeups should be suppressed.
func isClosedTaskStatus(status string) bool {
	switch normalizeBoardStatusSlug(status) {
	case "done", "blocked", "cancelled":
		return true
	default:
		return false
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
	if d.store.pool != nil && crypto.IsUUID(taskID) && crypto.IsUUID(orgID) {
		var taskStatus string
		if err := d.store.pool.QueryRow(ctx, `SELECT status FROM channel_tasks WHERE id = $1::uuid AND org_id = $2::uuid`, taskID, orgID).Scan(&taskStatus); err == nil {
			if isClosedTaskStatus(taskStatus) {
				return
			}
		}
	}
	swarm, err := d.store.GetTaskSwarmInternal(ctx, orgID, taskID)
	if err != nil || swarm.Paused || len(swarm.Members) == 0 {
		return
	}
	if swarm.MaxTurns > 0 && swarm.TotalTurns >= swarm.MaxTurns {
		return
	}

	senderID := ""
	if msg.SenderMemberID != nil {
		senderID = *msg.SenderMemberID
	}

	// Case 1: Direct peer-to-peer DM wakes only the recipient.
	// Never auto-echo DM replies onto the public board; the recipient uses
	// task_swarm_post(recipient=...) for private replies or public posts explicitly.
	if msg.RecipientMemberID != nil && *msg.RecipientMemberID != "" {
		targetID := *msg.RecipientMemberID
		if targetID == senderID {
			return
		}
		msgCopy := msg
		go d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
			OrgID:          orgID,
			TaskID:         taskID,
			MemberID:       targetID,
			CallerUserID:   callerUserID,
			CallerIsAdmin:  callerIsAdmin,
			TriggerMessage: &msgCopy,
			PostFinalText:  false,
		})
		return
	}

	// Case 2: Public board post wakes any explicitly @handle-mentioned peer swarm members,
	// ignoring @handles that only appear inside inline code backticks or fenced code blocks.
	strippedBody := stripMarkdownCode(msg.Body)
	if !strings.Contains(strippedBody, "@") {
		return
	}
	seen := make(map[string]struct{})
	for _, m := range swarm.Members {
		if m.ID == senderID || m.Status == SwarmStatusPaused || m.Status == SwarmStatusDone {
			continue
		}
		if _, dup := seen[m.ID]; dup {
			continue
		}
		if bodyMentionsToken(strippedBody, m.Handle) {
			seen[m.ID] = struct{}{}
			msgCopy := msg
			targetID := m.ID
			go d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
				OrgID:          orgID,
				TaskID:         taskID,
				MemberID:       targetID,
				CallerUserID:   callerUserID,
				CallerIsAdmin:  callerIsAdmin,
				TriggerMessage: &msgCopy,
				PostFinalText:  m.Role != SwarmRoleLead,
			})
		}
	}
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
