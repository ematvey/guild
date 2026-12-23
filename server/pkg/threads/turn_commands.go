package threads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/db"
)

// AcceptTurnCommand durably persists a Turn command before upstream dispatch.
// Retries with the same command ID and identical request payload return the existing row;
// reusing an ID for a different command returns 409 command_id_conflict.
func (s *Store) AcceptTurnCommand(
	ctx context.Context,
	commandID, orgID, userID, chatID string,
	request any,
	payload TurnPayload,
	stopAndSend bool,
) (*TurnCommand, error) {
	reqBytes, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("marshal turn request: %w", err)
	}

	var out TurnCommand
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var projID, machineID, machineLabel *string
		var archivedAt *time.Time
		err := tx.QueryRow(ctx,
			`SELECT project_id::text, machine_id, machine_label, archived_at
			 FROM chats WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL FOR UPDATE`,
			chatID, orgID,
		).Scan(&projID, &machineID, &machineLabel, &archivedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound("no such thread")
		}
		if err != nil {
			return err
		}
		if archivedAt != nil {
			return ErrConflict("chat_archived", "thread is archived — unarchive it to send")
		}
		if err := validateThreadAttachments(ctx, tx, orgID, chatID, payload.AttachmentIDs); err != nil {
			return err
		}

		if payload.ProjectID == nil {
			payload.ProjectID = projID
			payload.MachineID = machineID
			payload.MachineLabel = machineLabel
		}
		if stopAndSend {
			payload.SendMode = "stop_and_send"
		} else if payload.SendMode == "" {
			payload.SendMode = "queue"
		}
		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal turn payload: %w", err)
		}

		tag, err := tx.Exec(ctx,
			`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, stop_and_send)
			 VALUES ($1, $2, $3, $4, $5::jsonb, $6::jsonb, $7)
			 ON CONFLICT (id) DO NOTHING`,
			commandID, orgID, userID, chatID, string(reqBytes), string(payloadBytes), stopAndSend,
		)
		if err != nil {
			return err
		}

		if err := tx.QueryRow(ctx,
			`SELECT id::text, org_id::text, user_id::text, chat_id::text, position,
			        request, payload, status, invocation_id, kagent_task_id, stop_and_send,
			        created_at, finished_at
			 FROM turn_commands WHERE id = $1`,
			commandID,
		).Scan(
			&out.ID, &out.OrgID, &out.UserID, &out.ChatID, &out.Position,
			&out.Request, &out.Payload, &out.Status, &out.InvocationID, &out.KagentTaskID,
			&out.StopAndSend, &out.CreatedAt, &out.FinishedAt,
		); err != nil {
			return err
		}

		if out.OrgID != orgID || out.UserID != userID || out.ChatID != chatID || !jsonDeepEqual(out.Request, reqBytes) {
			return ErrConflict("command_id_conflict", "message ID was already used for a different command")
		}

		if stopAndSend && out.Status == "pending" {
			// Durably mark any active running kagent command on this chat for stop so
			// stop-and-send survives server restart.
			if _, err := tx.Exec(ctx,
				`UPDATE turn_commands
				 SET payload = payload || '{"kagent_stop_requested": true}'::jsonb
				 WHERE chat_id = $1 AND status = 'running' AND invocation_id LIKE 'kagent:%'`,
				chatID,
			); err != nil {
				return err
			}
		}

		if tag.RowsAffected() == 1 || out.Status == "pending" {
			if err := advanceStateSeqTx(ctx, tx, chatID); err != nil {
				return err
			}
			if err := db.Notify(ctx, tx, "guild_turn_queue", chatID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetTurnCommand fetches a TurnCommand by (commandID, chatID).
func (s *Store) GetTurnCommand(ctx context.Context, commandID, chatID string) (*TurnCommand, error) {
	var out TurnCommand
	err := s.pool.QueryRow(ctx,
		`SELECT id::text, org_id::text, user_id::text, chat_id::text, position,
		        request, payload, status, invocation_id, kagent_task_id, stop_and_send,
		        created_at, finished_at
		 FROM turn_commands WHERE id = $1 AND chat_id = $2`,
		commandID, chatID,
	).Scan(
		&out.ID, &out.OrgID, &out.UserID, &out.ChatID, &out.Position,
		&out.Request, &out.Payload, &out.Status, &out.InvocationID, &out.KagentTaskID,
		&out.StopAndSend, &out.CreatedAt, &out.FinishedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// AdmitNextKagent atomically claims the next pending kagent command for chatID.
// If any pending command has stop_and_send=true, the earliest such command wins;
// otherwise strict FIFO by position applies. Only one running kagent command may
// exist per chat at a time.
func (s *Store) AdmitNextKagent(ctx context.Context, chatID string) (*KagentCommand, error) {
	var admitted *KagentCommand
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var orgID, userID string
		var archivedAt, deletedAt *time.Time
		err := tx.QueryRow(ctx,
			`SELECT org_id::text, user_id::text, archived_at, deleted_at
			 FROM chats WHERE id = $1 FOR UPDATE`,
			chatID,
		).Scan(&orgID, &userID, &archivedAt, &deletedAt)
		if errors.Is(err, pgx.ErrNoRows) || archivedAt != nil || deletedAt != nil {
			return nil
		}
		if err != nil {
			return err
		}

		var hasRunning bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(
			   SELECT 1 FROM turn_commands
			   WHERE chat_id = $1 AND status = 'running' AND invocation_id LIKE 'kagent:%'
			 )`,
			chatID,
		).Scan(&hasRunning); err != nil {
			return err
		}
		if hasRunning {
			return nil
		}

		var cmd KagentCommand
		var payloadBytes []byte
		var projectCtxBytes []byte
		err = tx.QueryRow(ctx,
			`UPDATE turn_commands tc
			 SET status = 'running',
			     invocation_id = 'kagent:' || tc.position,
			     payload = (tc.payload - 'machine_binding')
			       || jsonb_build_object(
			         'kagent_target',
			         CASE
			           WHEN COALESCE((tc.payload->>'force_kagent_target')::boolean, false)
			             AND NULLIF(btrim(tc.payload->>'kagent_target'), '') IS NOT NULL
			           THEN btrim(tc.payload->>'kagent_target')
			           ELSE COALESCE(c.kagent_agent, tc.payload->>'kagent_target')
			         END
			       )
			       || COALESCE(
			         (SELECT jsonb_build_object(
			            'machine_binding',
			            jsonb_build_object(
			              'project_id', p.id::text,
			              'machine_id', p.machine_id,
			              'folder_path', p.folder
			            )
			          )
			          FROM projects p
			          WHERE p.id = COALESCE(NULLIF(tc.payload->>'project_id', '')::uuid, c.project_id)
			            AND p.org_id = tc.org_id
			            AND p.user_id = tc.user_id
			            AND p.machine_id <> ''
			            AND p.folder <> ''
			            AND p.archived_at IS NULL),
			         '{}'::jsonb
			       )
			 FROM chats c
			 WHERE c.id = $1 AND c.id = tc.chat_id
			   AND tc.id = (
			     SELECT q.id FROM turn_commands q
			     WHERE q.chat_id = $1 AND q.status = 'pending' AND q.payload ? 'kagent_target'
			     ORDER BY q.stop_and_send DESC, q.position ASC
			     LIMIT 1
			   )
			   AND tc.status = 'pending'
			 RETURNING tc.id::text, tc.chat_id::text, tc.org_id::text, tc.user_id::text,
			           tc.invocation_id, tc.kagent_task_id,
			           COALESCE(tc.payload->>'kagent_target', ''),
			           tc.created_at, tc.position, tc.stop_and_send,
			           COALESCE(tc.payload->>'user_message', ''),
			           tc.payload,
			           (SELECT jsonb_build_object(
			              'id', p.id::text,
			              'name', p.name,
			              'folder', CASE WHEN p.user_id = tc.user_id THEN p.folder ELSE '' END,
			              'machine', CASE WHEN p.user_id = tc.user_id THEN m.label ELSE NULL END
			            )
			            FROM projects p LEFT JOIN machines m ON m.machine_id = p.machine_id AND p.machine_id <> ''
			            WHERE p.id = COALESCE(NULLIF(tc.payload->>'project_id', '')::uuid, c.project_id)
			              AND p.org_id = tc.org_id
			              AND p.archived_at IS NULL
			              AND (
			                p.user_id = tc.user_id
			                OR p.visibility = 'org'
			                OR EXISTS (
			                  SELECT 1 FROM project_access g
			                  WHERE g.project_id = p.id AND (
			                    g.user_id = tc.user_id
			                    OR (g.team_id IS NOT NULL AND EXISTS (
			                      SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = tc.user_id
			                    ))
			                  )
			                )
			              ))`,
			chatID,
		).Scan(
			&cmd.ID, &cmd.ChatID, &cmd.OrgID, &cmd.UserID,
			&cmd.InvocationID, &cmd.KagentTaskID, &cmd.KagentTarget,
			&cmd.CreatedAt, &cmd.Position, &cmd.StopAndSend,
			&cmd.MemberText, &payloadBytes, &projectCtxBytes,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_ = json.Unmarshal(payloadBytes, &cmd.Payload)
		cmd.MachineBinding = cmd.Payload.MachineBinding
		if len(projectCtxBytes) > 0 {
			var pctx ProjectContext
			if json.Unmarshal(projectCtxBytes, &pctx) == nil && pctx.Name != "" {
				cmd.ProjectContext = &pctx
			}
		}

		if cmd.MachineBinding != nil {
			if _, err := tx.Exec(ctx,
				`UPDATE chats c
				 SET project_id = p.id,
				     machine_id = p.machine_id,
				     machine_label = m.label,
				     generating = true,
				     state_seq = GREATEST(
				       c.state_seq,
				       COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = c.id), 0)
				     ) + 1
				 FROM projects p
				 LEFT JOIN machines m ON m.machine_id = p.machine_id AND p.machine_id <> ''
				 WHERE c.id = $1 AND p.id = $2::uuid
				   AND p.org_id = c.org_id AND p.user_id = c.user_id AND p.archived_at IS NULL`,
				chatID, cmd.MachineBinding.ProjectID,
			); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx,
				`UPDATE chats
				 SET generating = true,
				     state_seq = GREATEST(
				       state_seq,
				       COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
				     ) + 1
				 WHERE id = $1`,
				chatID,
			); err != nil {
				return err
			}
		}
		if err := notifyChatStatusTx(ctx, tx, orgID, userID, chatID, true); err != nil {
			return err
		}
		if err := db.Notify(ctx, tx, "guild_turn_queue", chatID); err != nil {
			return err
		}
		admitted = &cmd
		return nil
	})
	return admitted, err
}

// MarkStopAndSend durably marks a pending queued command as stop_and_send=true
// and requests cancellation of any active running command on chatID.
// Returns the currently running command (if any) so the caller can issue CancelTask.
func (s *Store) MarkStopAndSend(ctx context.Context, chatID, messageID string) (running *KagentCommand, err error) {
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id = $1 FOR UPDATE`, chatID); err != nil {
			return err
		}
		var status string
		err := tx.QueryRow(ctx,
			`SELECT status FROM turn_commands WHERE id = $1 AND chat_id = $2 FOR UPDATE`,
			messageID, chatID,
		).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound("no such message")
		}
		if err != nil {
			return err
		}
		if status == "running" || status == "submitted" {
			return ErrConflict("already_placed", "message already placed — refresh to see it delivered")
		}
		if status != "pending" {
			return ErrConflict("already_settled", "message already settled")
		}

		if _, err := tx.Exec(ctx,
			`UPDATE turn_commands
			 SET stop_and_send = true,
			     payload = payload || '{"send_mode": "stop_and_send"}'::jsonb
			 WHERE id = $1 AND chat_id = $2 AND status = 'pending'`,
			messageID, chatID,
		); err != nil {
			return err
		}

		var cmd KagentCommand
		var payloadBytes []byte
		err = tx.QueryRow(ctx,
			`UPDATE turn_commands
			 SET payload = payload || '{"kagent_stop_requested": true}'::jsonb
			 WHERE chat_id = $1 AND status = 'running' AND invocation_id LIKE 'kagent:%'
			 RETURNING id::text, chat_id::text, org_id::text, user_id::text,
			           invocation_id, kagent_task_id, COALESCE(payload->>'kagent_target', ''),
			           created_at, position, stop_and_send, COALESCE(payload->>'user_message', ''), payload`,
			chatID,
		).Scan(
			&cmd.ID, &cmd.ChatID, &cmd.OrgID, &cmd.UserID,
			&cmd.InvocationID, &cmd.KagentTaskID, &cmd.KagentTarget,
			&cmd.CreatedAt, &cmd.Position, &cmd.StopAndSend, &cmd.MemberText, &payloadBytes,
		)
		if err == nil {
			_ = json.Unmarshal(payloadBytes, &cmd.Payload)
			cmd.MachineBinding = cmd.Payload.MachineBinding
			running = &cmd
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		if err := advanceStateSeqTx(ctx, tx, chatID); err != nil {
			return err
		}
		return db.Notify(ctx, tx, "guild_turn_queue", chatID)
	})
	return running, err
}

// RequestStop marks any active running kagent command on chatID as stop-requested
// and returns it so the runtime can cancel the upstream Task.
func (s *Store) RequestStop(ctx context.Context, chatID string) (*KagentCommand, error) {
	var running *KagentCommand
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id = $1 FOR UPDATE`, chatID); err != nil {
			return err
		}
		var cmd KagentCommand
		var payloadBytes []byte
		err := tx.QueryRow(ctx,
			`UPDATE turn_commands
			 SET payload = payload || '{"kagent_stop_requested": true}'::jsonb
			 WHERE chat_id = $1 AND status = 'running' AND invocation_id LIKE 'kagent:%'
			 RETURNING id::text, chat_id::text, org_id::text, user_id::text,
			           invocation_id, kagent_task_id, COALESCE(payload->>'kagent_target', ''),
			           created_at, position, stop_and_send, COALESCE(payload->>'user_message', ''), payload`,
			chatID,
		).Scan(
			&cmd.ID, &cmd.ChatID, &cmd.OrgID, &cmd.UserID,
			&cmd.InvocationID, &cmd.KagentTaskID, &cmd.KagentTarget,
			&cmd.CreatedAt, &cmd.Position, &cmd.StopAndSend, &cmd.MemberText, &payloadBytes,
		)
		if err == nil {
			_ = json.Unmarshal(payloadBytes, &cmd.Payload)
			cmd.MachineBinding = cmd.Payload.MachineBinding
			running = &cmd
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := advanceStateSeqTx(ctx, tx, chatID); err != nil {
			return err
		}
		return nil
	})
	return running, err
}

// WithdrawPending removes (cancels) a pending queued command before placement.
func (s *Store) WithdrawPending(ctx context.Context, chatID, messageID string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id = $1 FOR UPDATE`, chatID); err != nil {
			return err
		}
		var status string
		err := tx.QueryRow(ctx,
			`SELECT status FROM turn_commands WHERE id = $1 AND chat_id = $2 FOR UPDATE`,
			messageID, chatID,
		).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound("no such message")
		}
		if err != nil {
			return err
		}
		if status == "running" || status == "submitted" {
			return ErrConflict("already_placed", "message already placed — refresh to see it delivered")
		}
		if status != "pending" {
			return ErrConflict("already_settled", "message already settled")
		}
		if _, err := tx.Exec(ctx,
			`UPDATE turn_commands SET status = 'cancelled', finished_at = COALESCE(finished_at, now())
			 WHERE id = $1 AND chat_id = $2 AND status = 'pending'`,
			messageID, chatID,
		); err != nil {
			return err
		}
		if err := advanceStateSeqTx(ctx, tx, chatID); err != nil {
			return err
		}
		return db.Notify(ctx, tx, "guild_turn_queue", chatID)
	})
}

// CancelAllPending cancels all pending queued commands for chatID (e.g., on archive).
func (s *Store) CancelAllPending(ctx context.Context, chatID string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id = $1 FOR UPDATE`, chatID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE turn_commands SET status = 'cancelled', finished_at = COALESCE(finished_at, now())
			 WHERE chat_id = $1 AND status IN ('pending', 'submitted')`,
			chatID,
		); err != nil {
			return err
		}
		if err := advanceStateSeqTx(ctx, tx, chatID); err != nil {
			return err
		}
		return db.Notify(ctx, tx, "guild_turn_queue", chatID)
	})
}

// FinishCommandTx marks a running Turn command terminal, updates chats.generating, and emits NOTIFY
// inside an existing transaction. Returns true if this call transitioned the command from running to terminal.
func FinishCommandTx(ctx context.Context, tx pgx.Tx, chatID, orgID, userID, commandID, invocationID, terminalStatus string) (bool, error) {
	if terminalStatus != "completed" && terminalStatus != "failed" && terminalStatus != "cancelled" {
		terminalStatus = "completed"
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id = $1 FOR UPDATE`, chatID); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx,
		`UPDATE turn_commands
		 SET status = $3, finished_at = COALESCE(finished_at, now())
		 WHERE id = $1 AND invocation_id = $2 AND finished_at IS NULL`,
		commandID, invocationID, terminalStatus,
	)
	if err != nil {
		return false, err
	}
	transitioned := tag.RowsAffected() == 1
	if !transitioned {
		return false, nil
	}
	var stillRunning bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM turn_commands WHERE chat_id = $1 AND status = 'running' AND finished_at IS NULL)`,
		chatID,
	).Scan(&stillRunning); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE chats
		 SET generating = $2,
		     state_seq = GREATEST(
		       state_seq,
		       COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
		     ) + 1
		 WHERE id = $1`,
		chatID, stillRunning,
	); err != nil {
		return false, err
	}
	if err := notifyChatStatusSettledTx(ctx, tx, orgID, userID, chatID, stillRunning, commandID); err != nil {
		return false, err
	}
	if err := db.Notify(ctx, tx, "guild_turn_queue", chatID); err != nil {
		return false, err
	}
	return true, nil
}

// FinishCommand marks a running Turn command terminal, updates chats.generating, and emits NOTIFY.
// Returns true if this call transitioned the command from running to terminal (single-settlement guarantee).
func (s *Store) FinishCommand(ctx context.Context, chatID, orgID, userID, commandID, invocationID, terminalStatus string) (bool, error) {
	var transitioned bool
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var txErr error
		transitioned, txErr = FinishCommandTx(ctx, tx, chatID, orgID, userID, commandID, invocationID, terminalStatus)
		return txErr
	})
	return transitioned, err
}

// ActiveKagentCommands returns all currently running kagent Turn commands (optionally filtered by chatID).
func (s *Store) ActiveKagentCommands(ctx context.Context, chatID string) ([]KagentCommand, error) {
	var rows pgx.Rows
	var err error
	if chatID != "" {
		rows, err = s.pool.Query(ctx,
			`SELECT tc.id::text, tc.chat_id::text, tc.org_id::text, tc.user_id::text,
			        tc.invocation_id, tc.kagent_task_id, COALESCE(tc.payload->>'kagent_target', ''),
			        tc.created_at, tc.position, tc.stop_and_send,
			        COALESCE(tc.payload->>'user_message', ''), tc.payload
			 FROM turn_commands tc
			 WHERE tc.status = 'running' AND tc.invocation_id LIKE 'kagent:%' AND tc.chat_id = $1
			 ORDER BY tc.position ASC`,
			chatID,
		)
	} else {
		rows, err = s.pool.Query(ctx,
			`SELECT tc.id::text, tc.chat_id::text, tc.org_id::text, tc.user_id::text,
			        tc.invocation_id, tc.kagent_task_id, COALESCE(tc.payload->>'kagent_target', ''),
			        tc.created_at, tc.position, tc.stop_and_send,
			        COALESCE(tc.payload->>'user_message', ''), tc.payload
			 FROM turn_commands tc
			 WHERE tc.status = 'running' AND tc.invocation_id LIKE 'kagent:%'
			 ORDER BY tc.position ASC`,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]KagentCommand, 0)
	for rows.Next() {
		var cmd KagentCommand
		var payloadBytes []byte
		if err := rows.Scan(
			&cmd.ID, &cmd.ChatID, &cmd.OrgID, &cmd.UserID,
			&cmd.InvocationID, &cmd.KagentTaskID, &cmd.KagentTarget,
			&cmd.CreatedAt, &cmd.Position, &cmd.StopAndSend,
			&cmd.MemberText, &payloadBytes,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(payloadBytes, &cmd.Payload)
		cmd.MachineBinding = cmd.Payload.MachineBinding
		out = append(out, cmd)
	}
	return out, rows.Err()
}

// QueuedKagentChats lists chat IDs that have pending kagent turn commands.
func (s *Store) QueuedKagentChats(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT chat_id::text FROM turn_commands
		 WHERE status = 'pending' AND payload ? 'kagent_target'`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ActiveMemberForSession resolves the active running Turn scope for a verified Substrate Actor
// (via actor_bindings / chats.active_actor_uid / chat_id) or legacy session binding.
func (s *Store) ActiveMemberForSession(ctx context.Context, sessionID, namespace, agentName string) (*HostedFileScope, error) {
	fullTarget := namespace + "/" + agentName
	var scope HostedFileScope
	var payloadBytes []byte
	err := s.pool.QueryRow(ctx,
		`SELECT c.org_id::text, c.user_id::text, c.id::text, tc.id::text, tc.payload
		 FROM chats c
		 JOIN turn_commands tc ON tc.chat_id = c.id
		 WHERE c.deleted_at IS NULL
		   AND tc.status = 'running'
		   AND (tc.invocation_id LIKE 'inv_%' OR tc.invocation_id LIKE 'runtime:%' OR tc.invocation_id LIKE 'kagent:%' OR tc.runtime_run_id IS NOT NULL)
		   AND (
		     (c.id::text = $1 AND (
		       c.active_actor_name = $3
		       OR EXISTS (
		         SELECT 1 FROM actor_bindings ab
		         WHERE ab.chat_id = c.id AND ab.atespace = $4 AND ab.actor_name = $3 AND ab.revoked_at IS NULL
		       )
		     ))
		     OR (c.active_actor_uid = $1 AND c.active_actor_name = $3)
		     OR (c.kagent_session_id = $1 AND (c.kagent_agent = $2 OR c.kagent_agent = $3))
		     OR (
		       COALESCE((tc.payload->>'force_kagent_target')::boolean, false)
		       AND tc.payload->>'kagent_session_id' = $1
		       AND (tc.payload->>'kagent_target' = $2 OR tc.payload->>'kagent_target' = $3)
		     )
		   )
		 ORDER BY tc.position DESC LIMIT 1`,
		sessionID, fullTarget, agentName, namespace,
	).Scan(&scope.OrgID, &scope.UserID, &scope.ChatID, &scope.CommandID, &payloadBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p TurnPayload
	_ = json.Unmarshal(payloadBytes, &p)
	scope.AttachmentIDs = p.AttachmentIDs
	if p.AgentID != "" {
		scope.AuthorID = p.AgentID
	} else {
		scope.AuthorID = scope.UserID
	}
	return &scope, nil
}

func jsonDeepEqual(a, b []byte) bool {
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}
