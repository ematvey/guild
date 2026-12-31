package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/machines"
)

func (a connectorAccess) enrollTeam(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var in machines.TeamEnrollment
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid enrollment request", http.StatusBadRequest)
		return
	}
	in.MachineID = strings.TrimSpace(in.MachineID)
	if in.MachineID == "" {
		in.MachineID = crypto.UUIDv7()
	}
	ctx := r.Context()
	var token string
	err := db.WithTx(ctx, a.pool, func(tx pgx.Tx) error {
		userID, generation, err := machines.RedeemTeamEnrollmentTx(ctx, tx, in)
		if err != nil {
			return err
		}
		hash, err := auth.CreateConnectorSessionTx(ctx, tx, userID, generation)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE machines SET session_hash=$2 WHERE machine_id=$1`, in.MachineID, hash); err != nil {
			return err
		}
		token, err = a.tickets.SignConnector(hub.ConnectorCredential{MachineID: in.MachineID, Scope: "org", SessionHash: hash})
		return err
	})
	if err != nil {
		var api *machines.APIError
		if errors.As(err, &api) {
			http.Error(w, api.Message, api.Status)
			return
		}
		http.Error(w, "enrollment unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"machine_id": in.MachineID, "token": "gmc_" + token})
}
