package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"guild.dev/server/pkg/harnesspb"
)

const (
	HarnessID = "prime-v2"
)

// HarnessServer implements guild.harness.v1.HarnessService by supervising
// prime-agent over loopback A2A and routing model/MCP traffic through loopback
// proxies with zero kagent dependencies.
type HarnessServer struct {
	harnesspb.UnimplementedHarnessServiceServer

	version    string
	logger     *slog.Logger
	modelProxy *modelContextProxy
	mcpProxy   *mcpHeaderProxy
	procMgr    *primeProcessManager
	turns      *turnStore
	occupancy  *occupancyTracker

	rootCtx    context.Context
	rootCancel context.CancelFunc

	cfgMu      sync.RWMutex
	configured bool
	sessionID  string
	modelRoute string
	a2aClient  *primeA2AClient

	// turnExecMu serializes active prime-agent turns so modelProxy turn state
	// and prime-agent session state never interleave across concurrent calls.
	turnExecMu sync.Mutex
}

func NewHarnessServer(cfg primeConfig, version string, logger *slog.Logger) (*HarnessServer, error) {
	cfg.normalize()
	if logger == nil {
		logger = slog.Default()
	}
	if version == "" {
		version = "dev"
	}

	modelProxy, err := newModelContextProxy("", "openai-completions")
	if err != nil {
		return nil, err
	}
	mcpProxy, err := newMCPHeaderProxy()
	if err != nil {
		_ = modelProxy.Close(context.Background())
		return nil, err
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	srv := &HarnessServer{
		version:    version,
		logger:     logger,
		modelProxy: modelProxy,
		mcpProxy:   mcpProxy,
		procMgr:    newPrimeProcessManager(cfg, logger, modelProxy, mcpProxy),
		turns:      newTurnStore(cfg.TurnsDir),
		occupancy:  newOccupancyTracker(),
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
	}

	if envWindow := envPositiveInt32("GUILD_MODEL_CONTEXT_WINDOW", envPositiveInt32("PRIME_CONTEXT_WINDOW", 0)); envWindow > 0 {
		srv.occupancy.configure(envWindow, "")
	}
	return srv, nil
}

// Close shuts down the managed prime-agent child process and loopback proxies.
func (s *HarnessServer) Close(ctx context.Context) {
	s.rootCancel()
	s.procMgr.Stop()
	_ = s.modelProxy.Close(ctx)
	_ = s.mcpProxy.Close(ctx)
}

// ReadyzHandler serves GET /readyz on port 8081 for Substrate's wakeup_probe.
// It returns 200 OK as soon as the gRPC listener is ready, before ConfigureSession.
func (s *HarnessServer) ReadyzHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.cfgMu.RLock()
		configured := s.configured
		s.cfgMu.RUnlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ready":      true,
			"harness_id": HarnessID,
			"configured": configured,
		})
	})
}

func (s *HarnessServer) capabilities() *harnesspb.CapabilitiesResponse {
	return &harnesspb.CapabilitiesResponse{
		HarnessId:           HarnessID,
		HarnessVersion:      s.version,
		SupportsThinking:    false,
		SupportsCompaction:  true,
		CompactionCommand:   DefaultCompactionCommand,
		SupportsSteering:    false,
		SupportsApprovals:   false,
		SupportsAskUser:     false,
		SupportsSubagents:   false,
		ContextWindowTokens: s.occupancy.contextLimitTokens(),
		SupportedProtocols: []string{
			"openai_chat",
			"openai_responses",
			"anthropic_messages",
		},
	}
}

func (s *HarnessServer) GetCapabilities(_ context.Context, _ *harnesspb.GetCapabilitiesRequest) (*harnesspb.CapabilitiesResponse, error) {
	return s.capabilities(), nil
}

func (s *HarnessServer) ConfigureSession(ctx context.Context, req *harnesspb.ConfigureSessionRequest) (*harnesspb.ConfigureSessionResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if strings.TrimSpace(req.GetSessionId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	if strings.TrimSpace(req.GetModelRoute()) == "" {
		return nil, status.Error(codes.InvalidArgument, "model_route is required")
	}
	if strings.TrimSpace(req.GetGatewayBaseUrl()) == "" {
		return nil, status.Error(codes.InvalidArgument, "gateway_base_url is required")
	}

	s.turnExecMu.Lock()
	defer s.turnExecMu.Unlock()

	resumed, a2aClient, err := s.procMgr.applySessionConfig(ctx, req, s.turns.hasAnyPersistedTurns())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "configure prime session: %v", err)
	}

	s.occupancy.configure(req.GetMaxContextTokens(), req.GetModelRoute())

	s.cfgMu.Lock()
	s.configured = true
	s.sessionID = req.GetSessionId()
	s.modelRoute = req.GetModelRoute()
	s.a2aClient = a2aClient
	s.cfgMu.Unlock()

	return &harnesspb.ConfigureSessionResponse{
		Ok:                   true,
		ResumedExistingState: resumed,
		Capabilities:         s.capabilities(),
	}, nil
}

func (s *HarnessServer) RunTurn(stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame]) error {
	s.cfgMu.RLock()
	configured := s.configured
	sessionID := s.sessionID
	client := s.a2aClient
	s.cfgMu.RUnlock()

	if !configured || client == nil {
		return status.Error(codes.FailedPrecondition, "session_not_configured")
	}

	first, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return status.Error(codes.InvalidArgument, "opening ClientFrame is required")
		}
		return err
	}

	var (
		turnID         string
		resumeAfterSeq uint64
		startTurn      *harnesspb.StartTurn
		compactReq     *harnesspb.CompactSession
	)
	switch f := first.GetFrame().(type) {
	case *harnesspb.ClientFrame_StartTurn:
		startTurn = f.StartTurn
		if startTurn == nil || strings.TrimSpace(startTurn.GetTurnId()) == "" {
			return status.Error(codes.InvalidArgument, "start_turn.turn_id is required")
		}
		turnID = startTurn.GetTurnId()
		resumeAfterSeq = startTurn.GetResumeAfterSeq()
	case *harnesspb.ClientFrame_CompactSession:
		compactReq = f.CompactSession
		if compactReq == nil || strings.TrimSpace(compactReq.GetTurnId()) == "" {
			return status.Error(codes.InvalidArgument, "compact_session.turn_id is required")
		}
		turnID = compactReq.GetTurnId()
		resumeAfterSeq = compactReq.GetResumeAfterSeq()
	default:
		return status.Error(codes.InvalidArgument, "first ClientFrame must be StartTurn or CompactSession")
	}

	traceHdrs := extractTraceHeaders(stream.Context())
	rec, existed := s.turns.getOrCreate(turnID, sessionID)
	if !existed {
		// Launch execution detached from stream.Context() so network drops /
		// gRPC EOF never abort an in-flight Turn. Only explicit CancelTurn cancels.
		if compactReq != nil {
			go s.executeCompaction(rec, sessionID, client, compactReq, traceHdrs)
		} else {
			go s.executeTurn(rec, sessionID, client, startTurn, traceHdrs)
		}
	}

	// Listen for subsequent ClientFrames (such as CancelTurn) while streaming.
	// Stream EOF or disconnect exits this goroutine WITHOUT canceling the turn.
	stopRecv := make(chan struct{})
	go func() {
		defer close(stopRecv)
		for {
			cf, recvErr := stream.Recv()
			if recvErr != nil {
				return
			}
			switch f := cf.GetFrame().(type) {
			case *harnesspb.ClientFrame_CancelTurn:
				reason := ""
				if f.CancelTurn != nil {
					reason = f.CancelTurn.GetReason()
				}
				rec.requestCancel(reason)
			}
		}
	}()

	err = rec.stream(stream.Context(), resumeAfterSeq, stream.Send)
	if err != nil && errors.Is(err, context.Canceled) {
		return status.Error(codes.Canceled, err.Error())
	}
	return err
}

func (s *HarnessServer) ResumeStream(req *harnesspb.ResumeStreamRequest, stream grpc.ServerStreamingServer[harnesspb.ServerFrame]) error {
	if req == nil || strings.TrimSpace(req.GetTurnId()) == "" {
		return status.Error(codes.InvalidArgument, "turn_id is required")
	}
	rec, ok := s.turns.get(req.GetTurnId())
	if !ok {
		return status.Errorf(codes.NotFound, "turn %q not found", req.GetTurnId())
	}
	err := rec.stream(stream.Context(), req.GetAfterSeq(), stream.Send)
	if err != nil && errors.Is(err, context.Canceled) {
		return status.Error(codes.Canceled, err.Error())
	}
	return err
}

func (s *HarnessServer) executeTurn(
	rec *turnRecord,
	sessionID string,
	client *primeA2AClient,
	start *harnesspb.StartTurn,
	traceHdrs traceHeaders,
) {
	defer rec.finish()

	turnCtx, cancelTurn := context.WithCancel(s.rootCtx)
	defer cancelTurn()

	rec.setCancelHandlers(cancelTurn, func(primeID string) {
		if err := client.CancelTask(context.WithoutCancel(s.rootCtx), primeID); err != nil {
			s.logger.Warn("cancel prime-agent task failed", "prime_task_id", primeID, "error", err)
		}
	})

	s.turnExecMu.Lock()
	defer s.turnExecMu.Unlock()

	if rec.isCancelRequested() || turnCtx.Err() != nil {
		rec.emit(&harnesspb.ServerFrame{
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status: harnesspb.TurnStatus_TURN_STATUS_CANCELLED,
				},
			},
		})
		return
	}

	rec.emit(&harnesspb.ServerFrame{
		Event: &harnesspb.ServerFrame_PhaseChanged{
			PhaseChanged: &harnesspb.PhaseChanged{
				Phase: harnesspb.TurnPhase_TURN_PHASE_STARTING,
			},
		},
	})

	mTurn := &modelTurn{
		turnInstructions: start.GetTurnInstructions(),
		trace:            traceHdrs,
		onUsage: func(u modelUsage) {
			rec.emit(&harnesspb.ServerFrame{
				Event: &harnesspb.ServerFrame_UsageReport{
					UsageReport: &harnesspb.UsageReport{
						InputTokens:     u.InputTokens,
						OutputTokens:    u.OutputTokens,
						CachedTokens:    u.CachedTokens,
						ReasoningTokens: u.ReasoningTokens,
						Model:           u.Model,
					},
				},
			})
			occ := s.occupancy.record(sessionID, u.OccupiedTokens, u.Model)
			rec.emit(&harnesspb.ServerFrame{
				Event: &harnesspb.ServerFrame_ContextOccupancy{
					ContextOccupancy: occ,
				},
			})
		},
	}
	s.modelProxy.SetTurn(mTurn)
	defer s.modelProxy.ClearTurn(mTurn)

	s.mcpProxy.SetTrace(&traceHdrs)
	defer s.mcpProxy.ClearTrace(&traceHdrs)

	prompt := buildUserMessageText(start)

	var (
		workingEmitted bool
		stepNum        = 1
		partID         = "p1"
		stepHasText    bool
		finalText      strings.Builder
		artifactText   = map[string]string{}
		lastState      string
		lastErrorMsg   string
	)

	emitWorking := func(detail string) {
		if !workingEmitted || detail != "" {
			workingEmitted = true
			rec.emit(&harnesspb.ServerFrame{
				Event: &harnesspb.ServerFrame_PhaseChanged{
					PhaseChanged: &harnesspb.PhaseChanged{
						Phase:  harnesspb.TurnPhase_TURN_PHASE_WORKING,
						Detail: detail,
					},
				},
			})
		}
	}

	commitStepBeforeTool := func() {
		if !stepHasText {
			return
		}
		rec.emit(&harnesspb.ServerFrame{
			Event: &harnesspb.ServerFrame_StepCommit{
				StepCommit: &harnesspb.StepCommit{
					StepId: fmt.Sprintf("step-%d", stepNum),
					Reason: "before_tools",
				},
			},
		})
		stepNum++
		partID = fmt.Sprintf("p%d", stepNum)
		stepHasText = false
		finalText.Reset()
	}

	var primeTaskID string
	streamErr := client.SendStreamingMessage(turnCtx, sessionID, start.GetMessageId(), prompt, func(ev primeA2AEvent) error {
		if ev.TaskID != "" {
			primeTaskID = ev.TaskID
			rec.setPrimeTaskID(ev.TaskID)
		}
		if ev.State != "" {
			lastState = ev.State
			switch ev.State {
			case "TASK_STATE_WORKING":
				emitWorking(ev.StatusDetail)
			case "TASK_STATE_FAILED", "TASK_STATE_REJECTED":
				if ev.StatusDetail != "" {
					lastErrorMsg = ev.StatusDetail
				}
			}
		}

		for _, part := range ev.Parts {
			switch part.Kind {
			case "text":
				if part.Text == "" {
					continue
				}
				// Ignore status-only failure text already captured above when terminal.
				if ev.Terminal && (ev.State == "TASK_STATE_FAILED" || ev.State == "TASK_STATE_REJECTED") {
					continue
				}
				emitWorking("")
				delta := computeTextDelta(artifactText, ev.ArtifactID, part.Text, ev.Append)
				if delta != "" {
					stepHasText = true
					finalText.WriteString(delta)
					rec.emit(&harnesspb.ServerFrame{
						Event: &harnesspb.ServerFrame_TextDelta{
							TextDelta: &harnesspb.TextDelta{
								PartId: partID,
								Delta:  delta,
							},
						},
					})
				}

			case "data":
				if started, completed, ok := parseToolPart(part); ok {
					emitWorking("")
					if started != nil {
						commitStepBeforeTool()
						rec.emit(&harnesspb.ServerFrame{
							Event: &harnesspb.ServerFrame_ToolCallStarted{
								ToolCallStarted: started,
							},
						})
					}
					if completed != nil {
						rec.emit(&harnesspb.ServerFrame{
							Event: &harnesspb.ServerFrame_ToolCallCompleted{
								ToolCallCompleted: completed,
							},
						})
					}
				}

			case "file":
				if part.File != nil {
					emitWorking("")
					rec.emit(&harnesspb.ServerFrame{
						Event: &harnesspb.ServerFrame_ArtifactEmitted{
							ArtifactEmitted: &harnesspb.ArtifactEmitted{
								Artifact: &harnesspb.ArtifactRef{
									ArtifactId:  cmp.Or(ev.ArtifactID, part.File.Name),
									Filename:    part.File.Name,
									ContentType: part.File.MimeType,
									SizeBytes:   part.File.Size,
									DownloadUrl: part.File.URI,
								},
							},
						},
					})
				}
			}
		}
		return nil
	})

	// Wait for any in-flight model proxy response observations to flush
	// UsageReport and ContextOccupancy before emitting TurnCompleted.
	mTurn.waitInFlight()

	// If the SSE stream closed cleanly before observing a terminal A2A state
	// (e.g. truncated after TASK_STATE_SUBMITTED or TASK_STATE_WORKING), query
	// GetTask once to reconcile the true backend state and fail closed if still non-terminal.
	if streamErr == nil && !rec.isCancelRequested() && !isTerminalA2AState(lastState) && primeTaskID != "" {
		if taskEv, gerr := client.GetTask(turnCtx, primeTaskID); gerr == nil && taskEv != nil {
			if taskEv.State != "" {
				lastState = taskEv.State
			}
			if taskEv.StatusDetail != "" && lastErrorMsg == "" {
				lastErrorMsg = taskEv.StatusDetail
			}
			if finalText.Len() == 0 {
				for _, part := range taskEv.Parts {
					if part.Kind == "text" && part.Text != "" {
						finalText.WriteString(part.Text)
					}
				}
			}
		}
	}

	switch {
	case rec.isCancelRequested() || lastState == "TASK_STATE_CANCELED":
		rec.emit(&harnesspb.ServerFrame{
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_CANCELLED,
					FinalText: finalText.String(),
				},
			},
		})
	case streamErr != nil:
		rec.emit(&harnesspb.ServerFrame{
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
					FinalText:    finalText.String(),
					ErrorCode:    "prime_stream_error",
					ErrorMessage: streamErr.Error(),
				},
			},
		})
	case lastState == "TASK_STATE_FAILED" || lastState == "TASK_STATE_REJECTED":
		rec.emit(&harnesspb.ServerFrame{
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
					FinalText:    finalText.String(),
					ErrorCode:    "prime_task_failed",
					ErrorMessage: cmp.Or(lastErrorMsg, "prime-agent task failed"),
				},
			},
		})
	case lastState == "TASK_STATE_COMPLETED":
		rec.emit(&harnesspb.ServerFrame{
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: finalText.String(),
				},
			},
		})
	default:
		rec.emit(&harnesspb.ServerFrame{
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
					FinalText:    finalText.String(),
					ErrorCode:    "stream_closed_before_completion",
					ErrorMessage: fmt.Sprintf("prime-agent stream ended before reaching a terminal state (last state: %q)", lastState),
				},
			},
		})
	}
}

func (s *HarnessServer) executeCompaction(
	rec *turnRecord,
	sessionID string,
	client *primeA2AClient,
	compactReq *harnesspb.CompactSession,
	traceHdrs traceHeaders,
) {
	defer rec.finish()

	turnCtx, cancelTurn := context.WithCancel(s.rootCtx)
	defer cancelTurn()

	rec.setCancelHandlers(cancelTurn, func(primeID string) {
		if err := client.CancelTask(context.WithoutCancel(s.rootCtx), primeID); err != nil {
			s.logger.Warn("cancel prime-agent compaction task failed", "prime_task_id", primeID, "error", err)
		}
	})

	s.turnExecMu.Lock()
	defer s.turnExecMu.Unlock()

	cmd := strings.TrimSpace(compactReq.GetCommand())
	if cmd == "" {
		cmd = DefaultCompactionCommand
	}
	if cmd != DefaultCompactionCommand {
		res := compactionResult{
			Compacted: false,
			Reason:    fmt.Sprintf("unrecognized compaction command %q (expected %q)", cmd, DefaultCompactionCommand),
		}
		rec.emit(&harnesspb.ServerFrame{
			Event: &harnesspb.ServerFrame_CompactionCompleted{
				CompactionCompleted: res.toProto(),
			},
		})
		rec.emit(&harnesspb.ServerFrame{
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
				},
			},
		})
		return
	}

	rec.emit(&harnesspb.ServerFrame{
		Event: &harnesspb.ServerFrame_PhaseChanged{
			PhaseChanged: &harnesspb.PhaseChanged{
				Phase:  harnesspb.TurnPhase_TURN_PHASE_COMPACTING,
				Detail: "Compacting session context",
			},
		},
	})

	var priorOccupied int
	if prev, ok := s.occupancy.get(sessionID); ok {
		priorOccupied = int(prev.GetOccupiedTokens())
	}

	// Compaction forwards the literal /compact command with NO per-turn
	// prompt enrichment, while still observing usage for before/after metrics.
	mTurn := &modelTurn{
		turnInstructions: "",
		trace:            traceHdrs,
		onUsage: func(u modelUsage) {
			rec.emit(&harnesspb.ServerFrame{
				Event: &harnesspb.ServerFrame_UsageReport{
					UsageReport: &harnesspb.UsageReport{
						InputTokens:     u.InputTokens,
						OutputTokens:    u.OutputTokens,
						CachedTokens:    u.CachedTokens,
						ReasoningTokens: u.ReasoningTokens,
						Model:           u.Model,
					},
				},
			})
		},
	}
	s.modelProxy.SetTurn(mTurn)
	defer s.modelProxy.ClearTurn(mTurn)

	s.mcpProxy.SetTrace(&traceHdrs)
	defer s.mcpProxy.ClearTrace(&traceHdrs)

	var (
		answer       strings.Builder
		artifactText = map[string]string{}
		upstreamMeta map[string]any
		lastState    = "TASK_STATE_COMPLETED"
	)

	streamErr := client.SendStreamingMessage(turnCtx, sessionID, "compact-"+compactReq.GetTurnId(), cmd, func(ev primeA2AEvent) error {
		if ev.TaskID != "" {
			rec.setPrimeTaskID(ev.TaskID)
		}
		if ev.State != "" {
			lastState = ev.State
		}
		if ev.Metadata != nil {
			if _, ok := ev.Metadata[manualCompactionMetadataKey]; ok {
				upstreamMeta = ev.Metadata
			}
		}
		for _, part := range ev.Parts {
			if part.Kind == "text" && part.Text != "" {
				delta := computeTextDelta(artifactText, ev.ArtifactID, part.Text, ev.Append)
				if delta != "" {
					answer.WriteString(delta)
				}
			}
		}
		return nil
	})

	mTurn.waitInFlight()

	if rec.isCancelRequested() || lastState == "TASK_STATE_CANCELED" {
		rec.emit(&harnesspb.ServerFrame{
			Event: &harnesspb.ServerFrame_CompactionCompleted{
				CompactionCompleted: &harnesspb.CompactionCompleted{
					Compacted: false,
					Reason:    "compaction cancelled",
				},
			},
		})
		rec.emit(&harnesspb.ServerFrame{
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status: harnesspb.TurnStatus_TURN_STATUS_CANCELLED,
				},
			},
		})
		return
	}

	var proxyIn, proxyOut int
	var modelName string
	if u, ok := mTurn.latestUsage(); ok {
		proxyIn = int(u.InputTokens)
		proxyOut = int(u.OutputTokens)
		modelName = u.Model
	}

	res := evaluatePrimeCompaction(lastState, answer.String(), upstreamMeta, priorOccupied, proxyIn, proxyOut, streamErr)
	if res.Compacted {
		occ := s.occupancy.record(sessionID, clampInt32(res.AfterTokens), modelName)
		rec.emit(&harnesspb.ServerFrame{
			Event: &harnesspb.ServerFrame_ContextOccupancy{
				ContextOccupancy: occ,
			},
		})
	}
	rec.emit(&harnesspb.ServerFrame{
		Event: &harnesspb.ServerFrame_CompactionCompleted{
			CompactionCompleted: res.toProto(),
		},
	})
	rec.emit(&harnesspb.ServerFrame{
		Event: &harnesspb.ServerFrame_TurnCompleted{
			TurnCompleted: &harnesspb.TurnCompleted{
				Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
				FinalText: answer.String(),
			},
		},
	})
}

func extractTraceHeaders(ctx context.Context) traceHeaders {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return traceHeaders{}
	}
	var out traceHeaders
	if vals := md.Get("traceparent"); len(vals) > 0 {
		out.Traceparent = strings.TrimSpace(vals[0])
	}
	if vals := md.Get("tracestate"); len(vals) > 0 {
		out.Tracestate = strings.TrimSpace(vals[0])
	}
	if vals := md.Get("x-guild-run-id"); len(vals) > 0 {
		out.RunID = strings.TrimSpace(vals[0])
	}
	return out
}

func buildUserMessageText(start *harnesspb.StartTurn) string {
	text := start.GetUserText()
	attachments := start.GetAttachments()
	if len(attachments) == 0 {
		return text
	}
	var b strings.Builder
	b.WriteString(text)
	b.WriteString("\n\n[Attached files]")
	for _, att := range attachments {
		if att == nil {
			continue
		}
		fmt.Fprintf(&b, "\n- %s (%s, %d bytes)", att.GetFilename(), att.GetContentType(), att.GetSizeBytes())
		if att.GetDownloadUrl() != "" {
			fmt.Fprintf(&b, " url=%s", att.GetDownloadUrl())
		}
		if excerpt := strings.TrimSpace(att.GetTextExcerpt()); excerpt != "" {
			fmt.Fprintf(&b, "\n  excerpt: %s", excerpt)
		}
	}
	return b.String()
}

func computeTextDelta(seen map[string]string, artifactID, incoming string, isAppend bool) string {
	key := artifactID
	if isAppend {
		seen[key] += incoming
		return incoming
	}
	prev := seen[key]
	if prev == "" {
		seen[key] = incoming
		return incoming
	}
	if incoming == prev {
		return ""
	}
	if strings.HasPrefix(incoming, prev) {
		seen[key] = incoming
		return incoming[len(prev):]
	}
	seen[key] = incoming
	return incoming
}

func parseToolPart(part primeA2APart) (*harnesspb.ToolCallStarted, *harnesspb.ToolCallCompleted, bool) {
	if part.Data == nil {
		return nil, nil, false
	}
	kind := strings.ToLower(strings.TrimSpace(firstString(
		stringFromMap(part.Data, "type", "kind", "event"),
		stringFromMap(part.Metadata, "adk_type", "type", "kind"),
	)))

	switch kind {
	case "tool_call", "function_call", "tool_use", "tool_call_started":
		callID := stringFromMap(part.Data, "call_id", "id", "tool_call_id")
		toolName := stringFromMap(part.Data, "tool_name", "name")
		serverName := stringFromMap(part.Data, "server_name", "server")
		argsJSON := extractJSONStringField(part.Data, "arguments_json", "arguments", "args", "input")
		return &harnesspb.ToolCallStarted{
			CallId:        callID,
			ToolName:      toolName,
			ServerName:    serverName,
			ArgumentsJson: argsJSON,
		}, nil, true

	case "tool_result", "function_response", "tool_call_completed":
		callID := stringFromMap(part.Data, "call_id", "id", "tool_call_id")
		isError := boolFromMap(part.Data, "is_error", "error_flag")
		if errStr := stringFromMap(part.Data, "error"); errStr != "" {
			isError = true
		}
		summary := extractSummaryField(part.Data, "result_summary", "result", "output", "response", "content", "error")
		durMs := int64FromMap(part.Data, "duration_ms")
		return nil, &harnesspb.ToolCallCompleted{
			CallId:        callID,
			IsError:       isError,
			ResultSummary: summary,
			DurationMs:    durMs,
		}, true
	default:
		return nil, nil, false
	}
}

func firstString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func stringFromMap(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			if s, ok := raw.(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func boolFromMap(m map[string]any, keys ...string) bool {
	if m == nil {
		return false
	}
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			if b, ok := raw.(bool); ok {
				return b
			}
		}
	}
	return false
}

func int64FromMap(m map[string]any, keys ...string) int64 {
	if m == nil {
		return 0
	}
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			switch v := raw.(type) {
			case float64:
				return int64(v)
			case int64:
				return v
			case int:
				return int64(v)
			}
		}
	}
	return 0
}

func extractJSONStringField(m map[string]any, keys ...string) string {
	if m == nil {
		return "{}"
	}
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		if s, ok := raw.(string); ok {
			if strings.TrimSpace(s) == "" {
				continue
			}
			return s
		}
		if encoded, err := json.Marshal(raw); err == nil {
			return string(encoded)
		}
	}
	return "{}"
}

func extractSummaryField(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		if s, ok := raw.(string); ok {
			return s
		}
		if encoded, err := json.Marshal(raw); err == nil {
			return string(encoded)
		}
	}
	return ""
}
