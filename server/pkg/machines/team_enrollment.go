package machines

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
)

type EnrollRootInput struct {
	Folder        string `json:"folder"`
	Label         string `json:"label,omitempty"`
	IsolationMode string `json:"isolation_mode,omitempty"`
}

// TeamEnrollment carries host identity and approved folders. Authority,
// ownership and scheduling policy come exclusively from the issued code.
type TeamEnrollment struct {
	Code      string            `json:"code"`
	MachineID string            `json:"machine_id"`
	Label     string            `json:"label"`
	Roots     []EnrollRootInput `json:"roots"`
}

var teamMachineID = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*$`)
var absoluteRoot = regexp.MustCompile(`^(/|[A-Za-z]:[\\/]|\\\\[^\\]+\\[^\\]+)`)

// RedeemTeamEnrollmentTx inserts a fresh org Machine and consumes the code
// together with its connector session. A collision never adopts a Machine.
func RedeemTeamEnrollmentTx(ctx context.Context, tx pgx.Tx, in TeamEnrollment) (string, int64, error) {
	if !teamMachineID.MatchString(in.MachineID) || strings.ContainsRune(in.Label, 0) {
		return "", 0, errBadRequest("invalid Machine identity")
	}
	for i, root := range in.Roots {
		folder := strings.TrimSpace(root.Folder)
		if root.IsolationMode == "" {
			in.Roots[i].IsolationMode = "shared"
		} else if root.IsolationMode != "shared" && root.IsolationMode != "worktree" {
			return "", 0, errBadRequest("invalid root isolation mode")
		}
		if !absoluteRoot.MatchString(folder) || strings.ContainsRune(folder, 0) || len(folder) > 1024 {
			return "", 0, errBadRequest("invalid root folder")
		}
		in.Roots[i].Folder = folder
	}
	var orgID, userID, pool string
	var generation int64
	var teams []string
	var channels bool
	err := tx.QueryRow(ctx, `UPDATE pairing_tokens p SET used_at=now()
        FROM users u WHERE p.secret_hash=$1 AND p.owner_kind='org'
          AND p.used_at IS NULL AND p.expires_at > now()
          AND u.id=p.user_id AND u.org_id=p.org_id AND u.active AND u.role='admin'
          AND p.auth_generation=u.auth_generation
        RETURNING p.org_id::text,p.user_id::text,p.auth_generation,p.pool,p.allowed_teams,p.allow_channels`,
		crypto.SHA256HexString(strings.TrimSpace(in.Code))).Scan(&orgID, &userID, &generation, &pool, &teams, &channels)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, errUnauthorized("invalid or expired enrollment code")
	}
	if err != nil {
		return "", 0, err
	}
	label := truncateUTF8(strings.TrimSpace(in.Label), 120)
	if label == "" {
		label = in.MachineID
	}
	tag, err := tx.Exec(ctx, `INSERT INTO machines(machine_id,org_id,user_id,owner_kind,label,device_name,pool,allowed_teams,allow_channels)
        VALUES($1,$2,$3,'org',$4,$4,$5,$6,$7) ON CONFLICT (machine_id) DO NOTHING`, in.MachineID, orgID, userID, label, pool, teams, channels)
	if err != nil {
		return "", 0, err
	}
	if tag.RowsAffected() != 1 {
		return "", 0, errConflict("machine_exists", "Machine ID already registered")
	}
	for _, root := range in.Roots {
		label := strings.TrimSpace(root.Label)
		if label == "" {
			label = defaultRootLabel(root.Folder)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO machine_roots(org_id,machine_id,label,folder,isolation_mode)
            VALUES($1,$2,$3,$4,$5) ON CONFLICT (org_id,machine_id,folder) WHERE user_id IS NULL DO NOTHING`, orgID, in.MachineID, truncateUTF8(label, 120), root.Folder, root.IsolationMode); err != nil {
			return "", 0, err
		}
	}
	notifyTeamExecutorsSync(ctx, tx, orgID, in.MachineID)
	return userID, generation, nil
}
