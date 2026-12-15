package runtime

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/harnesspb"
)

// restorePendingHITL re-hydrates unresolved approval_request and question_request
// events from thread_events onto a recovered activeTurn after server restart so
// ResolveApproval / AnswerQuestion calls deliver responses to the reconnected
// harness stream instead of hanging forever. If a decision or answer was already
// committed durably before recovery attached, it is forwarded immediately.
func (r *Runtime) restorePendingHITL(turn *activeTurn) {
	if turn == nil || turn.cmd == nil || r.store == nil || r.store.Pool() == nil || !crypto.IsUUID(turn.cmd.ChatID) {
		return
	}
	ctx := turn.ctx
	chatID := turn.cmd.ChatID
	runID := turn.cmd.ID

	var userMsgSeq int64
	if crypto.IsUUID(runID) {
		_ = r.store.Pool().QueryRow(ctx, `
			SELECT COALESCE(MAX(seq), 0)
			FROM thread_events
			WHERE chat_id = $1::uuid AND id = $2::uuid
		`, chatID, runID).Scan(&userMsgSeq)
	}

	// Collect dispatch_approvals request_event_ids explicitly tied to this runID.
	turnApprovalIDs := make(map[string]bool)
	consumedApprovals := make(map[string]bool)
	if runID != "" {
		daRows, err := r.store.Pool().Query(ctx, `
			SELECT request_event_id::text, consumed_at IS NOT NULL
			FROM dispatch_approvals
			WHERE chat_id = $1::uuid AND runtime_run_id = $2
		`, chatID, runID)
		if err == nil {
			for daRows.Next() {
				var reqID string
				var consumed bool
				if daRows.Scan(&reqID, &consumed) == nil {
					turnApprovalIDs[reqID] = true
					if consumed {
						consumedApprovals[reqID] = true
					}
				}
			}
			daRows.Close()
		}
	}

	rows, err := r.store.Pool().Query(ctx, `
		SELECT id::text, seq, type, payload
		FROM thread_events
		WHERE chat_id = $1::uuid
		  AND seq > $2
		  AND type IN ('approval_request', 'approval_decision', 'question_request', 'question_answer')
		ORDER BY seq ASC
	`, chatID, userMsgSeq)
	if err != nil {
		return
	}
	defer rows.Close()

	type recoveredApprovalReq struct {
		evID       string
		seq        int64
		approvalID string
		callID     string
		toolName   string
		serverName string
		argsJSON   string
	}
	type recoveredApprovalDec struct {
		seq      int64
		approved bool
		expired  bool
		reason   string
	}
	type recoveredQuestionReq struct {
		evID       string
		seq        int64
		requestID  string
		questionID string
		items      []*harnesspb.QuestionItem
	}
	type recoveredQuestionAns struct {
		seq     int64
		answers [][]string
	}

	var approvalReqs []recoveredApprovalReq
	approvalDecs := make(map[string]recoveredApprovalDec)
	var questionReqs []recoveredQuestionReq
	questionAns := make(map[string]recoveredQuestionAns)

	for rows.Next() {
		var evID, evType string
		var seq int64
		var rawPayload []byte
		if err := rows.Scan(&evID, &seq, &evType, &rawPayload); err != nil {
			continue
		}
		switch evType {
		case "approval_request":
			var p struct {
				ApprovalID    string `json:"approval_id"`
				CallID        string `json:"call_id"`
				Name          string `json:"name"`
				ServerName    string `json:"server_name"`
				Arguments     string `json:"arguments"`
				SubagentRunID string `json:"subagent_run_id"`
			}
			if json.Unmarshal(rawPayload, &p) != nil {
				continue
			}
			if p.SubagentRunID != "" {
				continue
			}
			if userMsgSeq == 0 && !turnApprovalIDs[evID] {
				continue
			}
			callID := strings.TrimSpace(p.CallID)
			approvalID := strings.TrimSpace(p.ApprovalID)
			if callID == "" {
				callID = approvalID
			}
			if approvalID == "" {
				approvalID = callID
			}
			if callID == "" {
				continue
			}
			// Ignore approval requests explicitly namespaced to an earlier turn on the same chat.
			if strings.HasPrefix(callID, "runtime:") && runID != "" && !strings.HasPrefix(callID, "runtime:"+runID+":") {
				continue
			}
			approvalReqs = append(approvalReqs, recoveredApprovalReq{
				evID:       evID,
				seq:        seq,
				approvalID: approvalID,
				callID:     callID,
				toolName:   p.Name,
				serverName: p.ServerName,
				argsJSON:   p.Arguments,
			})

		case "approval_decision":
			var p struct {
				CallID   string `json:"call_id"`
				Approved bool   `json:"approved"`
				Expired  bool   `json:"expired"`
				Reason   string `json:"reason"`
			}
			if json.Unmarshal(rawPayload, &p) != nil || strings.TrimSpace(p.CallID) == "" {
				continue
			}
			approvalDecs[strings.TrimSpace(p.CallID)] = recoveredApprovalDec{
				seq:      seq,
				approved: p.Approved,
				expired:  p.Expired,
				reason:   p.Reason,
			}

		case "question_request":
			var p struct {
				RequestID  string `json:"request_id"`
				QuestionID string `json:"question_id"`
				Questions  []struct {
					Key         string `json:"key"`
					Header      string `json:"header"`
					Question    string `json:"question"`
					MultiSelect bool   `json:"multi_select"`
				} `json:"questions"`
			}
			if json.Unmarshal(rawPayload, &p) != nil || strings.TrimSpace(p.QuestionID) == "" {
				continue
			}
			qID := strings.TrimSpace(p.QuestionID)
			expectedEvID := RuntimeEventID("question:" + runID + ":" + qID)
			if evID != expectedEvID {
				continue
			}
			reqID := strings.TrimSpace(p.RequestID)
			if reqID == "" {
				reqID = evID
			}
			items := make([]*harnesspb.QuestionItem, 0, len(p.Questions))
			for _, qi := range p.Questions {
				items = append(items, &harnesspb.QuestionItem{
					Key:         qi.Key,
					Header:      qi.Header,
					Prompt:      qi.Question,
					MultiSelect: qi.MultiSelect,
				})
			}
			questionReqs = append(questionReqs, recoveredQuestionReq{
				evID:       evID,
				seq:        seq,
				requestID:  reqID,
				questionID: qID,
				items:      items,
			})

		case "question_answer":
			var p struct {
				RequestID string     `json:"request_id"`
				Answers   [][]string `json:"answers"`
			}
			if json.Unmarshal(rawPayload, &p) != nil || strings.TrimSpace(p.RequestID) == "" {
				continue
			}
			questionAns[strings.TrimSpace(p.RequestID)] = recoveredQuestionAns{
				seq:     seq,
				answers: p.Answers,
			}
		}
	}

	// Rehydrate approvals.
	for _, req := range approvalReqs {
		if dec, ok := approvalDecs[req.callID]; ok && dec.seq > req.seq {
			approved := dec.approved && !dec.expired
			if !consumedApprovals[req.evID] {
				_, _ = r.store.ResolveDispatchApproval(context.Background(), req.evID, approved, nil, dec.reason)
				if approved && !r.isServerConsumedApprovalTool(context.Background(), turn.cmd.OrgID, req.serverName, req.toolName) {
					_, _ = r.store.ClaimDispatchApproval(context.Background(), req.evID)
				}
			}
			// Always replay the resolved ApprovalDecision to the reconnected harness even
			// when consumed_at is already set: ClaimDispatchApproval commits before the
			// ClientFrame reaches the harness, and harnesses ignore duplicates for
			// already-resolved approval IDs cleanly.
			_ = turn.sendFrame(&harnesspb.ClientFrame{
				Frame: &harnesspb.ClientFrame_ApprovalDecision{
					ApprovalDecision: &harnesspb.ApprovalDecision{
						ApprovalId: req.approvalID,
						Approved:   approved,
						Reason:     dec.reason,
					},
				},
			})
			continue
		}

		if turn.hasPendingApproval(req.approvalID) || turn.hasPendingApproval(req.callID) {
			continue
		}
		pending := &pendingApproval{
			approvalID:     req.approvalID,
			callID:         req.callID,
			requestEventID: req.evID,
			toolName:       req.toolName,
			argsJSON:       req.argsJSON,
			ch:             make(chan recordedApprovalDecision, 1),
		}
		turn.registerApproval(pending)
		r.setLivePhase(chatID, runID, "waiting_approval")
		r.publishRunEvent(runID, RunStreamEvent{
			Event: "approval_request",
			Data: map[string]any{
				"approval_id": req.approvalID,
				"call_id":     req.callID,
				"tool_name":   req.toolName,
				"arguments":   req.argsJSON,
			},
		})

		reqCopy := req
		turn.waitersWG.Add(1)
		go func() {
			defer turn.waitersWG.Done()
			defer turn.unregisterApproval(pending)
			select {
			case dec := <-pending.ch:
				if r.store != nil {
					_, _ = r.store.ResolveDispatchApproval(context.Background(), reqCopy.evID, dec.Approved, nil, dec.Reason)
					if dec.Approved && strings.TrimSpace(dec.ModifiedArgsJSON) != "" {
						_, modHash := canonicalApprovalArgs(dec.ModifiedArgsJSON)
						_ = r.store.UpdateDispatchApprovalArgsHash(context.Background(), reqCopy.evID, modHash)
					}
					if dec.Approved && !r.isServerConsumedApprovalTool(context.Background(), turn.cmd.OrgID, reqCopy.serverName, reqCopy.toolName) {
						_, _ = r.store.ClaimDispatchApproval(context.Background(), reqCopy.evID)
					}
				}
				r.setLivePhase(chatID, runID, "working")
				_ = turn.sendFrame(&harnesspb.ClientFrame{
					Frame: &harnesspb.ClientFrame_ApprovalDecision{
						ApprovalDecision: &harnesspb.ApprovalDecision{
							ApprovalId:       reqCopy.approvalID,
							Approved:         dec.Approved,
							Reason:           dec.Reason,
							ModifiedArgsJson: dec.ModifiedArgsJSON,
						},
					},
				})
			case <-turn.ctx.Done():
				_ = turn.sendFrame(&harnesspb.ClientFrame{
					Frame: &harnesspb.ClientFrame_ApprovalDecision{
						ApprovalDecision: &harnesspb.ApprovalDecision{
							ApprovalId: reqCopy.approvalID,
							Approved:   false,
							Reason:     "turn_cancelled",
						},
					},
				})
			}
		}()
	}

	// Rehydrate questions.
	buildAnswerMap := func(items []*harnesspb.QuestionItem, answers [][]string) map[string]*harnesspb.AnswerList {
		ansMap := make(map[string]*harnesspb.AnswerList, len(answers))
		for i, vals := range answers {
			key := strconv.Itoa(i)
			if i < len(items) && strings.TrimSpace(items[i].GetKey()) != "" {
				key = items[i].GetKey()
			}
			ansMap[key] = &harnesspb.AnswerList{Values: vals}
		}
		return ansMap
	}

	for _, q := range questionReqs {
		if ans, ok := questionAns[q.requestID]; ok && ans.seq > q.seq {
			_ = turn.sendFrame(&harnesspb.ClientFrame{
				Frame: &harnesspb.ClientFrame_AskUserResponse{
					AskUserResponse: &harnesspb.AskUserResponse{
						QuestionId: q.questionID,
						Answers:    buildAnswerMap(q.items, ans.answers),
					},
				},
			})
			continue
		}

		if turn.hasPendingQuestion(q.questionID) || turn.hasPendingQuestion(q.requestID) {
			continue
		}
		pending := &pendingQuestion{
			questionID: q.questionID,
			requestID:  q.requestID,
			items:      q.items,
			ch:         make(chan [][]string, 1),
		}
		turn.registerQuestion(pending)
		r.setLivePhase(chatID, runID, "waiting_user")

		qCopy := q
		turn.waitersWG.Add(1)
		go func() {
			defer turn.waitersWG.Done()
			defer turn.unregisterQuestion(pending)
			select {
			case answers := <-pending.ch:
				r.setLivePhase(chatID, runID, "working")
				_ = turn.sendFrame(&harnesspb.ClientFrame{
					Frame: &harnesspb.ClientFrame_AskUserResponse{
						AskUserResponse: &harnesspb.AskUserResponse{
							QuestionId: qCopy.questionID,
							Answers:    buildAnswerMap(qCopy.items, answers),
						},
					},
				})
			case <-turn.ctx.Done():
				_ = turn.sendFrame(&harnesspb.ClientFrame{
					Frame: &harnesspb.ClientFrame_AskUserResponse{
						AskUserResponse: &harnesspb.AskUserResponse{
							QuestionId: qCopy.questionID,
							Dismissed:  true,
						},
					},
				})
			}
		}()
	}

	// Deliver any terminal subagent updates (e.g., orphaned children marked failed
	// during restart recovery) so a surviving parent harness blocked in sync
	// spawn_subagent unblocks and settles cleanly.
	if crypto.IsUUID(runID) {
		if subs, err := r.store.ListUndeliveredTerminalSubagentsByParentTurn(ctx, runID); err == nil {
			for i := range subs {
				r.sendRecoveredSubagentUpdateToTurn(ctx, turn, &subs[i])
			}
		}
	}
}

func (r *Runtime) buildRecoveredAsyncSubagentWakeup(ctx context.Context, sr *SubagentRunRow) (pendingAsyncWakeup, bool) {
	if sr == nil || sr.Mode != "async" || sr.Status == "cancelled" || sr.ParentChatID == "" {
		return pendingAsyncWakeup{}, false
	}
	var finalOutput, errText string
	if sr.ResultText != nil {
		finalOutput = *sr.ResultText
	}
	if sr.ErrorText != nil {
		errText = *sr.ErrorText
	}
	var (
		userID     string
		profileID  *string
		unattended bool
	)
	if sr.ParentTurnID != nil && *sr.ParentTurnID != "" {
		if u, pid, unatt, _, err := r.store.GetTurnCommandOrigin(ctx, *sr.ParentTurnID); err == nil {
			userID = u
			profileID = pid
			unattended = unatt
		}
	}
	if userID == "" || profileID == nil {
		if binding, err := r.store.GetChatBinding(ctx, sr.ParentChatID); err == nil && binding != nil {
			if userID == "" {
				userID = binding.UserID
			}
			if profileID == nil {
				profileID = binding.ProfileID
			}
		}
	}
	if userID == "" {
		return pendingAsyncWakeup{}, false
	}
	wakeupText := formatSubagentWakeupMessage(sr.Role, sr.ID, sr.Status, finalOutput, errText)
	subIDCopy := sr.ID
	return pendingAsyncWakeup{
		subagentRunID: sr.ID,
		parentChatID:  sr.ParentChatID,
		input: RuntimeTurnInput{
			CommandID:     RuntimeEventID("subagent-wakeup:" + sr.ID),
			OrgID:         sr.OrgID,
			UserID:        userID,
			ChatID:        sr.ParentChatID,
			Kind:          "subagent_result",
			ProfileID:     profileID,
			SubagentRunID: &subIDCopy,
			UserText:      wakeupText,
			Unattended:    unattended,
			Request: map[string]any{
				"kind":            "subagent_result",
				"subagent_run_id": sr.ID,
				"role":            sr.Role,
				"status":          sr.Status,
			},
		},
	}, true
}

func (r *Runtime) sendRecoveredSubagentUpdateToTurn(ctx context.Context, parentTurn *activeTurn, sr *SubagentRunRow) {
	if parentTurn == nil || sr == nil {
		return
	}
	var finalOutput, errText string
	if sr.ResultText != nil {
		finalOutput = *sr.ResultText
	}
	if sr.ErrorText != nil {
		errText = *sr.ErrorText
	}
	summary := truncateRunes(strings.TrimSpace(finalOutput), 300)
	if summary == "" && errText != "" {
		summary = truncateRunes(errText, 300)
	}
	update := &harnesspb.SubagentUpdate{
		SubagentRunId: sr.ID,
		Role:          sr.Role,
		Status:        subagentStatusToProto(sr.Status),
		Terminal:      true,
		Summary:       summary,
		FinalOutput:   finalOutput,
		ErrorMessage:  errText,
	}
	// For async subagents, track unconsumed wakeups on the reattached parent turn so if
	// the parent settles without consuming the live SubagentUpdate, flushUnconsumedAsyncWakeups
	// automatically enqueues the durable subagent_result wakeup command.
	if sr.Mode == "async" && sr.Status != "cancelled" {
		if wakeup, ok := r.buildRecoveredAsyncSubagentWakeup(ctx, sr); ok {
			if parentTurn.trackAsyncWakeup(wakeup) {
				if err := parentTurn.sendFrame(&harnesspb.ClientFrame{
					Frame: &harnesspb.ClientFrame_SubagentUpdate{
						SubagentUpdate: update,
					},
				}); err == nil {
					return
				}
				if !parentTurn.untrackAsyncWakeup(sr.ID) {
					return
				}
			}
			r.deliverAsyncSubagentWakeup(ctx, wakeup)
			return
		}
	}
	if err := parentTurn.sendFrame(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_SubagentUpdate{
			SubagentUpdate: update,
		},
	}); err == nil {
		_, _ = r.store.MarkSubagentDelivered(ctx, sr.ID)
	}
}

// deliverRecoveredSubagentUpdate delivers a terminal SubagentUpdate immediately if
// the originating parent turn is already attached to its harness stream, or enqueues a
// durable async wakeup when an async child's parent turn has already settled.
func (r *Runtime) deliverRecoveredSubagentUpdate(ctx context.Context, sr *SubagentRunRow) {
	if sr == nil || sr.DeliveredAt != nil {
		return
	}
	if sr.ParentTurnID != nil && *sr.ParentTurnID != "" {
		r.activeMu.RLock()
		parentTurn := r.activeByRunID[*sr.ParentTurnID]
		r.activeMu.RUnlock()
		if parentTurn != nil {
			r.sendRecoveredSubagentUpdateToTurn(ctx, parentTurn, sr)
			return
		}
		// If the parent turn is still running (about to reattach during Recover step 2),
		// let restorePendingHITL deliver the update to the reattached parent stream.
		if _, _, _, parentStatus, err := r.store.GetTurnCommandOrigin(ctx, *sr.ParentTurnID); err == nil && parentStatus == "running" {
			return
		}
	}
	if sr.Mode == "async" && sr.Status != "cancelled" {
		if wakeup, ok := r.buildRecoveredAsyncSubagentWakeup(ctx, sr); ok {
			r.deliverAsyncSubagentWakeup(ctx, wakeup)
		}
	}
}
