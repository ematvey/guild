package channels

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/runtime"
)

// SwarmDispatcher drives live execution for all SwarmInstances (direct and task-assigned).
type SwarmDispatcher interface {
	RunPendingPeers(orgID, instanceID string)
	DeliverLivePeerPost(ctx context.Context, orgID, instanceID string, post SwarmPost)
}

// WithPeerDelivery connects active swarm peers to the durable steering boundary
// used for live mid-turn message delivery.
func (d *AgentDispatcher) WithPeerDelivery(send func(context.Context, string, string) error) *AgentDispatcher {
	d.steerPeer = send
	return d
}

var swarmLogSanitizer = strings.NewReplacer("\r", "", "\n", " ")

// RunPendingPeers wakes all non-running, non-paused, non-retired peers with pending work on instanceID.
func (d *AgentDispatcher) RunPendingPeers(orgID, instanceID string) {
	if d == nil || d.store == nil || d.runner == nil || !crypto.IsUUID(instanceID) {
		return
	}
	ctx := context.Background()
	rows, err := d.store.pool.Query(ctx, `
		SELECT p.id::text
		FROM swarm_peers p
		JOIN swarm_instances i ON i.id = p.instance_id
		WHERE p.instance_id = $1 AND i.org_id = $2
		  AND p.pending_by IS NOT NULL
		  AND p.status NOT IN ('working', 'paused', 'done')
		  AND NOT i.paused AND i.ended_at IS NULL`,
		instanceID, orgID,
	)
	if err != nil {
		d.logger.Error("swarm pending peers", "instance_id", swarmLogSanitizer.Replace(instanceID), "err", err)
		return
	}
	peerIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return
	}
	for _, peerID := range peerIDs {
		pid := peerID
		go d.runSwarmPeer(orgID, instanceID, pid)
	}
}

// DeliverLivePeerPost delivers a newly posted swarm message to currently working
// target peers at the next durable step boundary when steering delivery is wired.
// On successful live delivery, it advances the peer's consumed watermark and
// clears redundant pending wakeups so the steered message is not replayed on
// the next turn.
func (d *AgentDispatcher) DeliverLivePeerPost(ctx context.Context, orgID, instanceID string, post SwarmPost) {
	if d == nil || d.store == nil || d.steerPeer == nil || !crypto.IsUUID(instanceID) {
		return
	}
	allPeers, err := d.store.listAllSwarmPeersTx(ctx, d.store.pool, instanceID)
	if err != nil || len(allPeers) == 0 {
		return
	}
	targetSet := map[string]struct{}{}
	if post.RecipientHandle != "" {
		targetSet[strings.ToLower(post.RecipientHandle)] = struct{}{}
	} else if len(post.AddressedHandles) > 0 {
		for _, h := range post.AddressedHandles {
			targetSet[strings.ToLower(h)] = struct{}{}
		}
	}
	for _, p := range allPeers {
		if p.Status != SwarmStatusWorking || p.ChatID == nil || !crypto.IsUUID(*p.ChatID) {
			continue
		}
		if post.SenderHandle != "" && strings.EqualFold(p.Handle, post.SenderHandle) {
			continue
		}
		if len(targetSet) > 0 {
			if _, ok := targetSet[strings.ToLower(p.Handle)]; !ok {
				continue
			}
		} else if post.RecipientHandle != "" {
			continue
		}

		// Collect the complete unseen intermediate backlog between this peer's
		// consumed cursor and post.ID so advancing consumed to post.ID never
		// discards intervening posts. Only advance consumed if the peer's turn
		// is durably admitted and the entire backlog was fetched and delivered.
		var b strings.Builder
		backlogComplete := true
		if post.ID > 0 {
			rows, qErr := d.store.pool.Query(ctx, `
				SELECT m.author, m.recipient_handle, m.body
				FROM swarm_posts m
				JOIN swarm_peers sp ON sp.instance_id = m.instance_id AND sp.id = $2::uuid
				WHERE m.instance_id = $1 AND m.topic = ''
				  AND NOT sp.admission_pending
				  AND m.id > sp.consumed AND m.id < $3
				  AND (
				    m.recipient_handle = ''
				    OR (m.recipient_handle <> '' AND (m.recipient_handle = sp.handle OR m.sender_handle = sp.handle))
				  )
				ORDER BY m.id ASC`,
				instanceID, p.ID, post.ID,
			)
			if qErr != nil {
				backlogComplete = false
			} else {
				for rows.Next() {
					var auth, recip, body string
					if sErr := rows.Scan(&auth, &recip, &body); sErr != nil {
						backlogComplete = false
						break
					}
					if recip != "" {
						fmt.Fprintf(&b, "[DM %s -> @%s]: %s\n", auth, recip, body)
					} else {
						fmt.Fprintf(&b, "Swarm message from %s: %s\n", auth, body)
					}
				}
				if rows.Err() != nil {
					backlogComplete = false
				}
				rows.Close()
			}
		}
		scope := "Swarm message"
		if post.RecipientHandle != "" {
			scope = "Direct message"
		}
		fmt.Fprintf(&b, "%s from %s: %s", scope, post.Author, post.Body)
		if err := d.steerPeer(ctx, *p.ChatID, b.String()); err == nil && post.ID > 0 && backlogComplete {
			// Advance consumed watermark (only if durably admitted) and clear
			// pending_by if no newer post already requires a follow-up turn.
			_, _ = d.store.pool.Exec(ctx, `
				UPDATE swarm_peers
				SET consumed = GREATEST(consumed, $3),
				    pending_by = CASE
				      WHEN EXISTS (
				        SELECT 1 FROM swarm_posts m
				        WHERE m.instance_id = $1 AND m.topic = '' AND m.id > $3
				          AND m.sender_handle <> swarm_peers.handle
				          AND (
				            m.recipient_handle = swarm_peers.handle
				            OR (m.recipient_handle = '' AND (swarm_peers.handle = ANY(m.addressed_handles) OR COALESCE(cardinality(m.addressed_handles), 0) = 0))
				          )
				      ) THEN pending_by
				      ELSE NULL
				    END,
				    updated_at = now()
				WHERE instance_id = $1 AND id = $2::uuid AND status = 'working' AND NOT admission_pending`,
				instanceID, p.ID, post.ID,
			)
		}
	}
}

// StartAssignedSwarmInstance wakes an existing task-assigned SwarmInstance
// directly without needing its original template (which may have been deleted).
// Returns true when an existing populated instance handled the dispatch.
func (d *AgentDispatcher) StartAssignedSwarmInstance(ctx context.Context, ev TaskRunEvent, manual bool) bool {
	if d == nil || d.store == nil || d.runner == nil || ev.Task.SwarmInstanceID == nil || !crypto.IsUUID(*ev.Task.SwarmInstanceID) {
		return false
	}
	instanceID := strings.TrimSpace(*ev.Task.SwarmInstanceID)
	var handled, shouldRun bool
	err := db.WithTx(ctx, d.store.pool, func(tx pgx.Tx) error {
		var paused bool
		var endedAt *string
		if err := tx.QueryRow(ctx, `SELECT paused, ended_at::text FROM swarm_instances WHERE id=$1 AND org_id=$2 FOR UPDATE`, instanceID, ev.OrgID).Scan(&paused, &endedAt); err != nil {
			if err == pgx.ErrNoRows {
				return nil
			}
			return err
		}
		var existingPeers int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM swarm_peers WHERE instance_id=$1`, instanceID).Scan(&existingPeers); err != nil {
			return err
		}
		if existingPeers == 0 {
			return nil
		}
		handled = true
		if paused || endedAt != nil || !manual {
			return nil
		}
		if crypto.IsUUID(ev.CallerUserID) {
			if _, err := tx.Exec(ctx, `
				UPDATE swarm_peers
				SET pending_by = $2, pending_is_admin = $3,
				    updated_at = now()
				WHERE instance_id = $1 AND status NOT IN ('working', 'paused', 'done')`,
				instanceID, ev.CallerUserID, ev.CallerIsAdmin,
			); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET status='in_progress', updated_at=now() WHERE id=$1 AND status='queued'`, ev.Task.ID); err != nil {
				return err
			}
			shouldRun = true
		}
		return notifySwarmInstanceChanged(ctx, tx, ev.OrgID, instanceID)
	})
	if err != nil {
		d.logger.Warn("start assigned swarm instance failed", "task_id", ev.Task.ID, "instance_id", instanceID, "err", err)
		return false
	}
	if shouldRun {
		d.RunPendingPeers(ev.OrgID, instanceID)
	}
	return handled
}

// StartAssignedSwarm ensures all participants of an assigned swarm template are
// registered in swarm_peers on task.SwarmInstanceID, posts the opening brief
// when starting fresh, and dispatches pending peers.
func (d *AgentDispatcher) StartAssignedSwarm(ctx context.Context, ev TaskRunEvent, swarm AgentSwarm, manual bool) bool {
	if d == nil || d.store == nil || d.runner == nil || len(swarm.ParticipantProfileIDs) < 2 {
		return false
	}
	instanceID, err := d.store.EnsureTaskSwarmInstance(ctx, ev.OrgID, ev.Task.ID, &swarm)
	if err != nil || !crypto.IsUUID(instanceID) {
		d.logger.Warn("start assigned swarm: ensure instance failed", "task_id", ev.Task.ID, "err", err)
		return false
	}

	var shouldRun bool
	err = db.WithTx(ctx, d.store.pool, func(tx pgx.Tx) error {
		var paused bool
		var endedAt *string
		if err := tx.QueryRow(ctx, `SELECT paused, ended_at::text FROM swarm_instances WHERE id=$1 AND org_id=$2 FOR UPDATE`, instanceID, ev.OrgID).Scan(&paused, &endedAt); err != nil {
			return err
		}
		if paused || endedAt != nil {
			return nil
		}
		var existingPeers int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM swarm_peers WHERE instance_id=$1`, instanceID).Scan(&existingPeers); err != nil {
			return err
		}
		if existingPeers > 0 {
			if !manual {
				return nil
			}
			// Manual re-run wakes all active non-paused, non-retired peers.
			if crypto.IsUUID(ev.CallerUserID) {
				if _, err := tx.Exec(ctx, `
					UPDATE swarm_peers
					SET pending_by = $2, pending_is_admin = $3,
					    updated_at = now()
					WHERE instance_id = $1 AND status NOT IN ('working', 'paused', 'done')`,
					instanceID, ev.CallerUserID, ev.CallerIsAdmin,
				); err != nil {
					return err
				}
				shouldRun = true
			}
			return notifySwarmInstanceChanged(ctx, tx, ev.OrgID, instanceID)
		}

		if len(swarm.Participants) != len(swarm.ParticipantProfileIDs) {
			return errBadRequest("missing swarm participant profile")
		}
		if _, err := tx.Exec(ctx, `
			UPDATE swarm_instances
			SET label = COALESCE(NULLIF(label, ''), NULLIF($2, ''), slug),
			    instructions = CASE WHEN instructions = '' THEN $3 ELSE instructions END,
			    machine_pool = CASE WHEN machine_pool = '' THEN $4 ELSE machine_pool END,
			    updated_at = now()
			WHERE id = $1 AND org_id = $5`,
			instanceID, swarm.Label, swarm.Instructions, swarm.MachinePool, ev.OrgID,
		); err != nil {
			return err
		}
		participantSlugs := make([]string, len(swarm.Participants))
		for i, p := range swarm.Participants {
			participantSlugs[i] = p.Slug
		}
		bases := swarmPeerBaseHandles(participantSlugs, swarm.Slug)
		counts := map[string]int{}
		rtStore := runtime.NewStore(d.store.pool)
		for i, p := range swarm.Participants {
			base := bases[i]
			counts[base]++
			handle := fmt.Sprintf("%s-%d", base, counts[base])
			cloned, cErr := rtStore.CloneProfileForSwarmInstance(ctx, tx, ev.OrgID, instanceID, p.ID, handle)
			if cErr != nil {
				return cErr
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO swarm_peers(instance_id, handle, profile_id, status, brief, pending_by, pending_is_admin, last_activity_at)
				VALUES($1, $2, $3, 'idle', '', NULLIF($4,'')::uuid, $5, now())
				ON CONFLICT (instance_id, handle) DO NOTHING`,
				instanceID, handle, cloned.ID, ev.CallerUserID, ev.CallerIsAdmin,
			); err != nil {
				return err
			}
		}

		// Transition queued task to in_progress on initial swarm launch.
		if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET status='in_progress', updated_at=now() WHERE id=$1 AND status='queued'`, ev.Task.ID); err != nil {
			return err
		}

		// Record the opening task brief in swarm_posts so every peer has shared context.
		opening := strings.TrimSpace(ev.Task.Title)
		if desc := strings.TrimSpace(ev.Task.Description); desc != "" {
			opening += "\n\n" + desc
		}
		var author string
		if crypto.IsUUID(ev.CallerUserID) {
			_ = tx.QueryRow(ctx, `SELECT COALESCE(NULLIF(display_name,''),email) FROM users WHERE id=$1 AND org_id=$2`, ev.CallerUserID, ev.OrgID).Scan(&author)
		}
		if author == "" {
			author = "Task brief"
		}
		var authorUID *string
		if crypto.IsUUID(ev.CallerUserID) {
			uid := ev.CallerUserID
			authorUID = &uid
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO swarm_posts(instance_id, author, author_user_id, addressed_handles, body)
			VALUES($1, $2, $3, ARRAY[]::text[], $4)`,
			instanceID, author, authorUID, opening,
		); err != nil {
			return err
		}
		shouldRun = true
		return notifySwarmInstanceChanged(ctx, tx, ev.OrgID, instanceID)
	})
	if err != nil {
		d.logger.Warn("start assigned swarm failed", "task_id", ev.Task.ID, "err", err)
		return false
	}
	if shouldRun {
		d.RunPendingPeers(ev.OrgID, instanceID)
	}
	return shouldRun
}

type swarmTaskContext struct {
	Task     *ChannelTask
	CanWrite bool
}

func (d *AgentDispatcher) loadLinkedTaskContext(ctx context.Context, orgID, callerUserID string, callerIsAdmin bool, taskID string) *swarmTaskContext {
	if !crypto.IsUUID(taskID) || !crypto.IsUUID(callerUserID) {
		return nil
	}
	task, err := d.store.GetTaskByID(ctx, orgID, callerUserID, callerIsAdmin, taskID)
	if err != nil || task == nil {
		return nil
	}
	canWrite := d.store.CheckTaskWritePermission(ctx, orgID, callerUserID, callerIsAdmin, task) == nil
	return &swarmTaskContext{Task: task, CanWrite: canWrite}
}

func (d *AgentDispatcher) runSwarmPeer(orgID, instanceID, peerID string) {
	ctx := context.Background()
	var (
		handle, caller, profileID, slug, instructions, pool, chat, teamID, ownerUserID, taskID, brief, modelOverride, pendingNote, instanceSlug string
		assigned, callerIsAdmin, initial                                                                                                        bool
		turnCount                                                                                                                               int
		seq                                                                                                                                     int64
		updates                                                                                                                                 []SwarmPost
	)
	err := db.WithTx(ctx, d.store.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT p.handle, p.pending_by::text, p.pending_is_admin, p.profile_id::text, f.slug,
			       i.instructions, COALESCE(NULLIF(f.machine_pool, ''), i.machine_pool), COALESCE(p.chat_id::text, ''), COALESCE(i.team_id::text, ''),
			       COALESCE(i.owner_user_id::text, ''), COALESCE(i.task_id::text, ''), i.assigned, i.slug,
			       COALESCE(p.brief, ''), COALESCE(p.model_override, ''), COALESCE(p.pending_note, ''),
			       p.turn_count + 1,
			       COALESCE((SELECT json_agg(json_build_object(
			         'id', m.id, 'author', m.author, 'sender_handle', m.sender_handle,
			         'recipient_handle', m.recipient_handle, 'addressed_handles', m.addressed_handles,
			         'body', m.body, 'created_at', m.created_at
			       ) ORDER BY m.id)
			       FROM swarm_posts m
			       WHERE m.instance_id = i.id AND m.topic = '' AND m.id > p.consumed
			         AND (
			           m.recipient_handle = ''
			           OR (m.recipient_handle <> '' AND (m.recipient_handle = p.handle OR m.sender_handle = p.handle))
			         )), '[]'::json),
			       COALESCE((SELECT max(id) FROM swarm_posts WHERE instance_id = i.id AND topic = ''), 0),
			       (p.consumed = 0)
			FROM swarm_peers p
			JOIN swarm_instances i ON i.id = p.instance_id
			JOIN profiles f ON f.id = p.profile_id
			WHERE p.instance_id = $1 AND p.id = $2::uuid AND i.org_id = $3
			  AND p.status NOT IN ('working', 'paused', 'done')
			  AND p.pending_by IS NOT NULL
			  AND NOT i.paused AND i.ended_at IS NULL
			  AND f.org_id = $3
			FOR UPDATE OF p`,
			instanceID, peerID, orgID,
		).Scan(
			&handle, &caller, &callerIsAdmin, &profileID, &slug,
			&instructions, &pool, &chat, &teamID,
			&ownerUserID, &taskID, &assigned, &instanceSlug,
			&brief, &modelOverride, &pendingNote,
			&turnCount, &updates, &seq, &initial,
		)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE swarm_peers
			SET status = 'working',
			    running = true,
			    pending_by = NULL,
			    pending_note = '',
			    pending_is_admin = false,
			    active_caller_user_id = $3::uuid,
			    active_caller_is_admin = $4,
			    admission_pending = true,
			    turn_count = turn_count + 1,
			    turn_started_at = now(),
			    last_activity_at = now(),
			    last_failed = false,
			    status_reason = '',
			    updated_at = now()
			WHERE instance_id = $1 AND id = $2::uuid`,
			instanceID, peerID, caller, callerIsAdmin,
		); err != nil {
			return err
		}
		return notifySwarmInstanceChanged(ctx, tx, orgID, instanceID)
	})
	if err != nil {
		if err != pgx.ErrNoRows {
			d.logger.Warn("claim swarm peer", "instance_id", swarmLogSanitizer.Replace(instanceID), "peer_id", swarmLogSanitizer.Replace(peerID), "err", err)
		}
		return
	}

	// Build bounded roster summary for prompt context (never dump unbounded dormant rosters).
	allPeers, _ := d.store.listAllSwarmPeersTx(ctx, d.store.pool, instanceID)
	visiblePeers, _, dormantCount := SelectVisibleSwarmPeers(allPeers, DefaultActiveIdlePeerWindow, false)

	// Narrow optional Task bridge: inject Task summary & card-writing rights if linked & readable.
	taskCtx := d.loadLinkedTaskContext(ctx, orgID, caller, callerIsAdmin, taskID)

	prompt := buildSwarmPeerPrompt(handle, visiblePeers, dormantCount, instructions, brief, pendingNote, taskCtx, updates, initial)

	meta := map[string]string{
		"swarm_instance_id":   instanceID,
		"swarm_instance_slug": instanceSlug,
		"swarm_peer_id":       peerID,
		"swarm_turn_count":    fmt.Sprintf("%d", turnCount),
		"swarm_consumed_seq":  fmt.Sprintf("%d", seq),
	}
	if pool != "" {
		meta["machine_pool"] = pool
	}
	if modelOverride != "" {
		meta["model"] = modelOverride
	}
	if assigned && taskCtx != nil && taskCtx.Task != nil {
		meta["task_id"] = taskCtx.Task.ID
		if taskCtx.Task.ChannelID != nil && *taskCtx.Task.ChannelID != "" {
			meta["channel_id"] = *taskCtx.Task.ChannelID
		}
		if taskCtx.Task.ProjectID != nil && *taskCtx.Task.ProjectID != "" {
			meta["project_id"] = *taskCtx.Task.ProjectID
		}
	}

	// Verify caller still has authorization to execute this participant.
	canExecute := false
	if assigned {
		canExecute = taskCtx != nil && d.store.CanUserAccessProfile(ctx, orgID, caller, callerIsAdmin, profileID, "") == nil
	} else if ownerUserID != "" {
		canExecute = ownerUserID == caller && d.store.CanUserAccessProfile(ctx, orgID, caller, callerIsAdmin, profileID, "") == nil
	} else {
		canExecute = d.store.inTeam(ctx, orgID, caller, teamID) && d.store.CanUserAccessProfile(ctx, orgID, caller, callerIsAdmin, profileID, "") == nil
	}

	body := "The sender no longer has access to this participant."
	failed := true
	statusReason := "Access unavailable"
	if canExecute {
		runCtx, cancel := d.runContext(ctx)
		res, runErr := d.runSwarmTurn(runCtx, orgID, caller, profileID, slug, handle, chat, prompt, meta)
		cancel()
		if crypto.IsUUID(res.ChatID) {
			chat = res.ChatID
		}
		body = swarmReply(res.FinalText)
		if runErr != nil || res.Status == "failed" || res.Status == "cancelled" {
			body = ""
			failed = true
			if runErr != nil {
				statusReason = conciseErr(runErr.Error())
			} else if msg := strings.TrimSpace(res.ErrorMessage); msg != "" {
				statusReason = conciseErr(msg)
			} else {
				statusReason = "Turn did not complete"
			}
		} else {
			failed = false
			statusReason = ""
		}
	}

	var posted *SwarmPost
	err = db.WithTx(ctx, d.store.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM swarm_instances WHERE id=$1 FOR UPDATE`, instanceID); err != nil {
			return err
		}
		var curStatus, curHandle, curProfileID string
		var curTurn int
		if err := tx.QueryRow(ctx, `SELECT status, turn_count, handle, profile_id::text FROM swarm_peers WHERE instance_id=$1 AND id=$2::uuid FOR UPDATE`, instanceID, peerID).Scan(&curStatus, &curTurn, &curHandle, &curProfileID); err != nil {
			return err
		}
		if curTurn != turnCount {
			return nil
		}
		nextStatus := SwarmStatusIdle
		if failed {
			nextStatus = SwarmStatusFailed
		}
		// Preserve paused/done if changed mid-turn.
		if curStatus == SwarmStatusPaused || curStatus == SwarmStatusDone {
			nextStatus = curStatus
			if curStatus == SwarmStatusPaused {
				statusReason = "Paused"
			} else {
				statusReason = "Stopped"
			}
			failed = false
		}
		if _, err := tx.Exec(ctx, `
			UPDATE swarm_peers
			SET status = $3,
			    running = false,
			    chat_id = COALESCE(NULLIF($4,'')::uuid, chat_id),
			    consumed = GREATEST(consumed, $5),
			    turn_started_at = NULL,
			    last_activity_at = now(),
			    last_failed = $6,
			    status_reason = $7,
			    admission_pending = false,
			    updated_at = now()
			WHERE instance_id = $1 AND id = $2::uuid`,
			instanceID, peerID, nextStatus, chat, seq, failed, statusReason,
		); err != nil {
			return err
		}
		if body != "" && nextStatus == SwarmStatusIdle {
			profPtr := curProfileID
			if profPtr == "" {
				profPtr = profileID
			}
			p, err := postToPeersTx(ctx, tx, instanceID, "@"+curHandle, nil, &profPtr, curHandle, body, caller, callerIsAdmin, false)
			if err != nil {
				return err
			}
			posted = &p
		}
		return notifySwarmInstanceChanged(ctx, tx, orgID, instanceID)
	})
	if err != nil {
		d.logger.Error("complete swarm peer", "instance_id", swarmLogSanitizer.Replace(instanceID), "peer_id", swarmLogSanitizer.Replace(peerID), "err", err)
		return
	}
	if posted != nil {
		d.DeliverLivePeerPost(ctx, orgID, instanceID, *posted)
	}
	d.RunPendingPeers(orgID, instanceID)
}

func buildSwarmPeerPrompt(
	handle string,
	visiblePeers []SwarmPeer,
	dormantCount int,
	instructions string,
	brief string,
	pendingNote string,
	taskCtx *swarmTaskContext,
	updates []SwarmPost,
	initial bool,
) string {
	var b strings.Builder
	handles := make([]string, 0, len(visiblePeers))
	for _, p := range visiblePeers {
		handles = append(handles, p.Handle)
	}
	fmt.Fprintf(&b, "You are @%s in a swarm conversation.\n", handle)
	if len(visiblePeers) > 0 {
		b.WriteString("Active participants:\n")
		for _, p := range visiblePeers {
			info := p.ModelOverride
			if info == "" {
				info = p.ModelRoute
			}
			if p.Harness != "" {
				info = strings.TrimSpace(info + " · " + p.Harness)
			}
			if info != "" {
				fmt.Fprintf(&b, "- @%s (%s, %s)\n", p.Handle, p.Status, info)
			} else {
				fmt.Fprintf(&b, "- @%s (%s)\n", p.Handle, p.Status)
			}
		}
		if dormantCount > 0 {
			fmt.Fprintf(&b, "+ %d older idle peers (call swarm_roster(include_dormant=true) to list all; addressing any @handle wakes them).\n", dormantCount)
		}
	}
	fmt.Fprintf(&b, "Your final reply is shared with the conversation. Address a peer by @handle or use swarm_post to wake them.\n%s\n%s\n", swarmMessageGuidance, sharedConversationGuidance)
	if trimmed := strings.TrimSpace(instructions); trimmed != "" {
		fmt.Fprintf(&b, "\nSwarm instructions:\n%s\n", trimmed)
	}
	if trimmed := strings.TrimSpace(brief); trimmed != "" && trimmed != strings.TrimSpace(instructions) {
		fmt.Fprintf(&b, "\nYour brief:\n%s\n", trimmed)
	}

	// Narrow optional Task bridge: inject Task summary and explicit card-writing rights.
	if taskCtx != nil && taskCtx.Task != nil {
		t := taskCtx.Task
		b.WriteString("\nLinked Task:\n")
		if tk := strings.TrimSpace(t.TaskKey); tk != "" {
			fmt.Fprintf(&b, "- Task: %s \"%s\" (ID: %s, Status: %s)\n", tk, t.Title, t.ID, taskStatusDisplayLabel(t.Status))
		} else {
			fmt.Fprintf(&b, "- Task: \"%s\" (ID: %s, Status: %s)\n", t.Title, t.ID, taskStatusDisplayLabel(t.Status))
		}
		if initial {
			if desc := strings.TrimSpace(t.Description); desc != "" {
				fmt.Fprintf(&b, "- Brief:\n%s\n", desc)
			}
		}
		if taskCtx.CanWrite {
			b.WriteString("- Card rights: writable. Use existing Task MCP tools (`channel_task_update`, `task_comment_post`) for card status changes and card updates; do not duplicate internal swarm chatter onto the card.\n")
		} else {
			b.WriteString("- Card rights: read-only for the current caller. Do not attempt to mutate the Task card.\n")
		}
	}

	if note := strings.TrimSpace(pendingNote); note != "" && !initial {
		fmt.Fprintf(&b, "\nNote: %s\n", note)
	}

	if len(updates) > 0 {
		b.WriteString("\nNew messages:\n")
		for index, post := range updates {
			if post.RecipientHandle != "" {
				fmt.Fprintf(&b, "[DM %s -> @%s]: %s\n", post.Author, post.RecipientHandle, post.Body)
				continue
			}
			isAgent := post.SenderHandle != ""
			targets := post.AddressedHandles
			if !isAgent && targets == nil && !(initial && index == 0) {
				targets = addressedPeerHandles(post.Body, "", visiblePeers)
			}
			if isAgent {
				fmt.Fprintf(&b, "%s (agent, to %s): %s\n", post.Author, swarmAudience(targets), post.Body)
			} else {
				fmt.Fprintf(&b, "Sender: %s (human)\nAudience: %s\nMessage:\n%s\n", post.Author, swarmAudience(targets), post.Body)
			}
		}
	}
	return b.String()
}
