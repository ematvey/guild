package channels

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
)

// A responsibility never grants access to the underlying Task.
func (s *Store) validateResponsibility(ctx context.Context, orgID string, task *ChannelTask) error {
	for _, id := range []*string{task.OwnerUserID, task.ReviewerUserID} {
		if id == nil {
			continue
		}
		if err := s.checkResponsibleMember(ctx, orgID, *id, task); err != nil {
			if responsibilityDenied(err) {
				return errBadRequest("Owner and reviewer must be active Members with write access to this task")
			}
			return err
		}
	}
	return nil
}

func responsibilityDenied(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.Status >= 400 && api.Status < 500
}

func (s *Store) checkResponsibleMember(ctx context.Context, orgID, id string, task *ChannelTask) error {
	if !crypto.IsUUID(id) {
		return errBadRequest("invalid responsible member")
	}
	var admin bool
	err := s.pool.QueryRow(ctx, `SELECT role = 'admin' FROM users WHERE id=$1 AND org_id=$2 AND active`, id, orgID).Scan(&admin)
	if errors.Is(err, pgx.ErrNoRows) {
		return errBadRequest("unknown responsible member")
	}
	if err != nil {
		return err
	}
	return s.CheckTaskWritePermission(ctx, orgID, id, admin, task)
}

func checkReviewer(userID string, agent bool, reviewer *string) error {
	if reviewer != nil && (*reviewer != userID || agent) {
		return errForbidden("Only the designated reviewer can approve or request changes")
	}
	return nil
}
