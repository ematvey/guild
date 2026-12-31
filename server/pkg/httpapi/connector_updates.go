package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/connectorrelease"
	"guild.dev/server/pkg/hub"
)

func registerConnectorUpdates(mux *http.ServeMux, pool *pgxpool.Pool, live *hub.LiveHub, requireSession func(http.Handler) http.Handler) {
	if dir := os.Getenv("GUILD_RUNNER_RELEASE_DIR"); dir != "" {
		mux.Handle("GET /api/v1/connector-releases/{platform}/{artifact}", connectorArtifact(dir))
	}
	handler := requireSession(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := auth.UserFromContext(r.Context())
		if u == nil {
			http.Error(w, "authentication required", 401)
			return
		}
		id := r.PathValue("id")
		var owner string
		// Only the personal owner or an organization administrator for a Team
		// Machine can select a release. Bind the live slot to the recorded owner.
		err := pool.QueryRow(r.Context(), `SELECT user_id::text FROM machines WHERE machine_id=$1 AND org_id=$2 AND user_id IS NOT NULL AND ((owner_kind='member' AND user_id=$3) OR (owner_kind='org' AND $4))`, id, u.OrgID, u.ID, u.Role == "admin").Scan(&owner)
		if errors.Is(err, pgx.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, "machine lookup failed", 500)
			return
		}
		op := "connector.status"
		var body struct {
			Version string `json:"version"`
		}
		if r.Method == http.MethodPost {
			op = "connector.update"
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			dec.DisallowUnknownFields()
			if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || (body.Version != "latest" && connectorrelease.Sequence(body.Version) == 0) {
				http.Error(w, "expected latest or a positive release number", 400)
				return
			}
		}
		result, err := live.MachineRequestForUser(r.Context(), id, u.OrgID, owner, op, body, 10*time.Second)
		if err != nil {
			http.Error(w, "machine offline or connector request rejected", 503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
		}
		_, _ = w.Write(result)
	}))
	mux.Handle("GET /api/v1/machines/{id}/connector", handler)
	mux.Handle("POST /api/v1/machines/{id}/connector", handler)
}

var releasePath = regexp.MustCompile(`^[a-z0-9]+-[a-z0-9]+/(latest\.json|[1-9][0-9]*\.(json|bin))$`)

func connectorArtifact(dir string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("platform") + "/" + r.PathValue("artifact")
		if !releasePath.MatchString(name) {
			http.NotFound(w, r)
			return
		}
		f, err := os.OpenInRoot(dir, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeContent(w, r, name, st.ModTime(), f)
	})
}
