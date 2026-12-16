package restateexec

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/threads"
)

type IngressClient struct {
	client     *ingress.Client
	url        string
	HTTPClient *http.Client
	Headers    http.Header
}

func NewIngressClient(url string, opts ...ingress.ClientOption) *IngressClient {
	url = strings.TrimRight(url, "/")
	shared := &http.Client{
		Transport:     http.DefaultTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	allOpts := append([]ingress.ClientOption{ingress.WithHttpClient(shared)}, opts...)
	return &IngressClient{client: ingress.NewClient(url, allOpts...), url: url, HTTPClient: shared, Headers: http.Header{}}
}
func (c *IngressClient) Submit(ctx context.Context, chat string, in SubmitRequest) (threads.TurnCommand, error) {
	return ingress.Object[SubmitRequest, threads.TurnCommand](c.client, chatService, chat, "Submit").Request(ctx, in)
}
func (c *IngressClient) State(ctx context.Context, chat string) (ChatState, error) {
	return ingress.Object[restate.Void, ChatState](c.client, chatService, chat, "GetState").Request(ctx, restate.Void{})
}
func (c *IngressClient) WithdrawQueued(ctx context.Context, chat, id string) error {
	return objectCommand(ctx, c, chatService, chat, "WithdrawQueued", id)
}
func objectCommand[I any](ctx context.Context, c *IngressClient, service, key, method string, input I) error {
	_, err := ingress.Object[I, restate.Void](c.client, service, key, method).Request(ctx, input)
	return err
}

type TurnRuntimeAdapter struct {
	Ingress       *IngressClient
	Store         *PGStore
	LiveView      func(string) threads.LiveBuffers
	SubscribeLive func(string) (agentloop.LiveChunk, <-chan agentloop.LiveChunk, func())
	SyncChatTitle func(string)
}

func (c *IngressClient) TurnStatus(ctx context.Context, turn string) (TurnStatus, error) {
	return ingress.Workflow[restate.Void, TurnStatus](c.client, turnService, turn, "GetStatus").Request(ctx, restate.Void{})
}
func (c *IngressClient) TurnResult(ctx context.Context, turn string) (TurnResult, error) {
	return ingress.WorkflowHandle[TurnResult](c.client, turnService, turn).Attach(ctx)
}

func (a *TurnRuntimeAdapter) Submit(ctx context.Context, org, user, chat string, req threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
	id := req.MessageID
	if id == "" {
		id = req.UserMessageID
	}
	if id == "" {
		id = crypto.UUIDv7()
	}
	if !crypto.IsUUID(id) {
		return nil, threads.ErrBadRequest("invalid message ID")
	}
	text := req.Content
	if text == "" {
		text = req.Text
	}
	if text == "" {
		for _, msg := range req.Messages {
			if msg.Role == "user" {
				text = msg.Content
			}
		}
	}
	var profileID *string
	if req.KagentAgent != "" && a.Store != nil {
		profile, err := a.Store.Runtime.GetProfileBySlug(ctx, org, req.KagentAgent)
		if err != nil {
			return nil, err
		}
		if profile != nil {
			profileID = &profile.ID
		}
	}
	in := SubmitRequest{ProfileID: profileID, MessageID: id, OrgID: org, UserID: user, ChatID: chat, Text: text, AttachmentIDs: req.AttachmentIDs,
		Mode: req.SendMode, ProjectID: req.ProjectID, Unattended: req.Unattended}
	result, err := a.Ingress.Submit(ctx, chat, in)
	return &result, apiError(err)
}
func apiError(err error) error {
	var response ingress.Error
	if errors.As(err, &response) {
		code := int(response.Code())
		if code >= 400 && code < 500 {
			return &threads.APIError{Status: code, Code: strings.ReplaceAll(strings.ToLower(http.StatusText(code)), " ", "_"), Message: response.Message()}
		}
	}
	return err
}
func (a *TurnRuntimeAdapter) Stop(ctx context.Context, _, _, chat string) error {
	return apiError(objectCommand(ctx, a.Ingress, chatService, chat, "RequestStop", ""))
}
func (a *TurnRuntimeAdapter) EndSession(ctx context.Context, orgID, userID, chatID, reason string) {
	if a == nil || a.Ingress == nil || !crypto.IsUUID(chatID) {
		return
	}
	req := SessionEndRequest{OrgID: orgID, UserID: userID, Reason: reason}
	if a.Store != nil && a.Store.Pool != nil {
		_ = a.Store.Pool.QueryRow(ctx,
			`SELECT COALESCE(active_actor_name,''), COALESCE(active_actor_uid,'') FROM chats WHERE id=$1 AND org_id=$2`,
			chatID, orgID,
		).Scan(&req.ActorName, &req.ActorUID)
	}
	_, _ = ingress.ObjectSend[SessionEndRequest](a.Ingress.client, chatService, chatID, "EndSession").Send(ctx, req)
}
func (a *TurnRuntimeAdapter) StopAndSend(ctx context.Context, _, _, chat, id string) error {
	return apiError(objectCommand(ctx, a.Ingress, chatService, chat, "StopAndSend", id))
}
func (a *TurnRuntimeAdapter) Steer(ctx context.Context, chat string, in SteerInput) error {
	return apiError(objectCommand(ctx, a.Ingress, chatService, chat, "EnqueueSteer", in))
}
func (a *TurnRuntimeAdapter) RecordApproval(ctx context.Context, chat, call string, approved bool) error {
	if a.Store == nil {
		return a.resolve(ctx, chat, ApprovalDecision{call, approved})
	}
	exists, err := a.Store.Threads.HasApprovalRequest(ctx, chat, call)
	if err != nil {
		return err
	}
	if !exists {
		return threads.ErrNotFound("approval request is unavailable")
	}
	_, _, err = a.Store.Threads.SettleApproval(ctx, chat, call, func(generating bool) threads.ApprovalDecision {
		return threads.ApprovalDecision{CallID: call, Approved: approved && generating, Expired: !generating}
	})
	return err
}
func (a *TurnRuntimeAdapter) ResolveApproval(ctx context.Context, chat, call string) error {
	if a.Store == nil {
		return nil
	}
	decision, err := a.Store.Threads.LatestApprovalDecision(ctx, chat, call)
	if err != nil {
		return err
	}
	if decision == nil {
		return threads.ErrNotFound("approval decision is unavailable")
	}
	if decision.Expired {
		return nil
	}
	return a.resolve(ctx, chat, ApprovalDecision{call, decision.Approved})
}
func (a *TurnRuntimeAdapter) resolve(ctx context.Context, chat string, decision ApprovalDecision) error {
	var turn string
	var err error
	if a.Store != nil {
		turn, err = a.Store.approvalTurn(ctx, chat, decision.CallID)
		if err != nil {
			return err
		}
	}
	if turn == "" {
		state, err := a.Ingress.State(ctx, chat)
		if err != nil {
			return apiError(err)
		}
		turn = state.ActiveTurnID
	}
	if turn == "" {
		return threads.ErrConflict("turn_unavailable", "turn is no longer running")
	}
	_, err = ingress.Workflow[ApprovalDecision, restate.Void](a.Ingress.client, turnService, turn, "ResolveApproval").Request(ctx, decision)
	return apiError(err)
}
func (a *TurnRuntimeAdapter) AnswerQuestion(ctx context.Context, chat, id string, answers [][]string) error {
	if a.Store != nil {
		exists, err := a.Store.hasQuestionRequest(ctx, chat, id)
		if err != nil {
			return err
		}
		if !exists {
			return threads.ErrNotFound("question request is unavailable")
		}
	}
	state, err := a.Ingress.State(ctx, chat)
	if err != nil {
		return apiError(err)
	}
	if state.ActiveTurnID == "" {
		return threads.ErrConflict("turn_unavailable", "turn is no longer running")
	}
	_, err = ingress.Workflow[QuestionAnswer, restate.Void](a.Ingress.client, turnService, state.ActiveTurnID, "AnswerQuestion").Request(ctx, QuestionAnswer{id, answers})
	return apiError(err)
}
func (a *TurnRuntimeAdapter) Compact(ctx context.Context, org, user, chat string) (*threads.CompactionResult, error) {
	in := SubmitRequest{MessageID: crypto.UUIDv7(), OrgID: org, UserID: user, ChatID: chat}
	cmd, err := ingress.Object[SubmitRequest, threads.TurnCommand](a.Ingress.client, chatService, chat, "StartCompaction").Request(ctx, in)
	if err != nil {
		return nil, apiError(err)
	}
	return &threads.CompactionResult{OK: true, Status: "running", TaskID: cmd.ID}, nil
}
func (a *TurnRuntimeAdapter) CompactionStatus(ctx context.Context, chat, id string) (*threads.CompactionResult, error) {
	if a.Store != nil {
		result, err := a.Store.Runtime.LookupCompactionEvent(ctx, chat, eventID(id, 0, "manual"), id)
		if result != nil || err != nil {
			return result, err
		}
		cmd, err := a.Store.Threads.GetTurnCommand(ctx, id, chat)
		if err != nil {
			return nil, err
		}
		if cmd == nil || cmd.ChatID != chat {
			return nil, threads.ErrNotFound("compaction is unavailable")
		}
		if cmd.Status == "pending" || cmd.Status == "running" {
			return &threads.CompactionResult{OK: true, Status: "running", TaskID: id}, nil
		}
	}
	handle := ingress.WorkflowHandle[threads.CompactionResult](a.Ingress.client, compactService, id)
	result, err := handle.Output(ctx)
	var pending *ingress.InvocationNotReadyError
	if errors.As(err, &pending) {
		return &threads.CompactionResult{OK: true, Status: "running", TaskID: id}, nil
	}
	return &result, apiError(err)
}
func (a *TurnRuntimeAdapter) CompactionAvailable(ctx context.Context, chat string) bool {
	if a == nil || a.Store == nil {
		return false
	}
	return a.Store.CompactionAvailable(ctx, chat)
}
func (a *TurnRuntimeAdapter) IsCompacting(ctx context.Context, chat string) bool {
	if a == nil || a.Store == nil {
		return false
	}
	return a.Store.IsCompacting(ctx, chat)
}

func (a *TurnRuntimeAdapter) WithdrawQueued(ctx context.Context, chat, message string) error {
	return apiError(a.Ingress.WithdrawQueued(ctx, chat, message))
}

func (a *TurnRuntimeAdapter) SyncTitle(chat string) {
	if a.SyncChatTitle != nil {
		a.SyncChatTitle(chat)
	}
}
func (a *TurnRuntimeAdapter) LiveBuffers(chat string) threads.LiveBuffers {
	if a.LiveView != nil {
		return a.LiveView(chat)
	}
	return threads.LiveBuffers{}
}
func (a *TurnRuntimeAdapter) ListSubagents(ctx context.Context, chat string) ([]runtime.SubagentRunRow, error) {
	if a.Store == nil {
		return nil, threads.ErrInternal("subagent store is unavailable")
	}
	return a.Store.Runtime.ListSubagentRunsByParentChat(ctx, chat)
}
func (a *TurnRuntimeAdapter) CancelSubagent(ctx context.Context, id, _ string) error {
	if a.Store == nil {
		return threads.ErrInternal("subagent store is unavailable")
	}
	child, err := a.Store.Runtime.GetSubagentRun(ctx, id)
	if err != nil {
		return err
	}
	if child == nil || child.ChildChatID == nil {
		return threads.ErrNotFound("subagent is unavailable")
	}
	return apiError(objectCommand(ctx, a.Ingress, chatService, *child.ChildChatID, "CancelRun", eventID(id, "child-turn")))
}
func (a *TurnRuntimeAdapter) SyncRoutine(ctx context.Context, r routines.Routine) error {
	return objectCommand(ctx, a.Ingress, schedulerService, r.ID, "SyncSchedule", r)
}
func (a *TurnRuntimeAdapter) RunRoutineNow(ctx context.Context, id, occurrence string) (string, error) {
	return ingress.Object[string, string](a.Ingress.client, schedulerService, id, "RunNow").Request(ctx, occurrence)
}
func (a *TurnRuntimeAdapter) DeleteRoutine(ctx context.Context, id string) error {
	return objectCommand(ctx, a.Ingress, schedulerService, id, "Delete", restate.Void{})
}
func (a *TurnRuntimeAdapter) BootstrapRoutines(ctx context.Context) error {
	if a.Store == nil {
		return threads.ErrInternal("routine store is unavailable")
	}
	routines, err := a.Store.ActiveRoutines(ctx)
	if err != nil {
		return err
	}
	var syncErr error
	for _, r := range routines {
		if err := ctx.Err(); err != nil {
			return errors.Join(syncErr, err)
		}
		syncErr = errors.Join(syncErr, objectCommand(ctx, a.Ingress, schedulerService, r.ID, "BootstrapSchedule", r))
	}
	return syncErr
}

var _ threads.TurnRuntime = (*TurnRuntimeAdapter)(nil)
