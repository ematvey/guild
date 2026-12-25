package threads

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/db"
)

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

// ActiveMemberForSession resolves the active running Turn scope for a verified Substrate Actor
// (via actor_bindings / chats.active_actor_uid / chat_id).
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
