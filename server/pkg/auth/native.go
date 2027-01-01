package auth

import (
	"context"
	"errors"
	"net/http"
	"net/mail"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/time/rate"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

type nativeInput struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	Active   *bool  `json:"active"`
	UserID   string `json:"user_id"`
}

func nativeHash(password string) (string, error) {
	if utf8.RuneCountInString(password) < 15 || len(password) > 72 {
		return "", errBadRequest("Use at least 15 characters and at most 72 bytes.")
	}
	b, err := bcrypt.GenerateFromPassword([]byte(password), 12)
	return string(b), err
}
func validEmail(email string) bool {
	a, err := mail.ParseAddress(email)
	return err == nil && a.Address == email && len(email) <= 254
}

// BootstrapNative only seeds an empty native administrator roster. Restarts never reset a password.
func (s *Store) BootstrapNative(ctx context.Context, org, email, password string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT id FROM orgs WHERE id=$1 FOR UPDATE", org); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE org_id=$1 AND active AND role='admin' AND identity_type='managed' AND NOT scim_managed AND password_hash LIKE '$2%')`, org).Scan(&exists); err != nil || exists {
			return err
		}
		email = strings.ToLower(strings.TrimSpace(email))
		if !validEmail(email) {
			return errors.New("set GUILD_NATIVE_ADMIN_EMAIL and GUILD_NATIVE_ADMIN_PASSWORD to seed a native administrator")
		}
		hash, err := nativeHash(password)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO users(id,org_id,email,password_hash,role,identity_type,display_name,onboarded_at) VALUES ($1,$2,$3,$4,'admin','managed','Guild Admin',now())`, crypto.UUIDv7(), org, email, hash)
		return err
	})
}

func (h *Handler) registerNativeRoutes(mux *http.ServeMux) {
	limiter := rate.NewLimiter(5, 12)
	mux.HandleFunc("POST /api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		if !limiter.Allow() {
			writeError(w, &APIError{Status: 429, Code: "rate_limited", Message: "Try again shortly."})
			return
		}
		h.nativeLogin(w, r)
	})
	for _, path := range []string{"POST /users", "PUT /users/{id}", "DELETE /users/{id}", "POST /teams", "PUT /teams/{id}", "DELETE /teams/{id}", "POST /teams/{id}/members", "DELETE /teams/{id}/members/{userId}"} {
		method, suffix, _ := strings.Cut(path, " ")
		mux.Handle(method+" /api/v1/admin"+suffix, h.RequireAdminSession(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.nativeMutation(w, r, path)
		})))
	}
}

func (h *Handler) nativeLogin(w http.ResponseWriter, r *http.Request) {
	var in nativeInput
	if err := decodeJSONBody(r, &in); err != nil {
		writeError(w, err)
		return
	}
	var id, hash string
	var generation int64
	err := h.store.pool.QueryRow(r.Context(), `SELECT id,password_hash,auth_generation FROM users WHERE org_id=(SELECT id FROM orgs ORDER BY created_at LIMIT 1) AND lower(email)=$1 AND identity_type='managed' AND NOT scim_managed AND active`, strings.ToLower(strings.TrimSpace(in.Email))).Scan(&id, &hash, &generation)
	if err != nil || !strings.HasPrefix(hash, "$2") {
		bcrypt.GenerateFromPassword([]byte("invalid"), 12)
		writeError(w, errUnauthorized("Invalid email or password."))
		return
	}
	if len(in.Password) > 72 || bcrypt.CompareHashAndPassword([]byte(hash), []byte(in.Password)) != nil {
		writeError(w, errUnauthorized("Invalid email or password."))
		return
	}
	token, err := h.store.CreateSessionForCredential(r.Context(), id, generation)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]string{"token": token})
}

func (h *Handler) nativeMutation(w http.ResponseWriter, r *http.Request, op string) {
	admin := UserFromContext(r.Context())
	if admin.IdentityType != "managed" || admin.SCIMManaged {
		writeError(w, errForbidden("Native administrator required."))
		return
	}
	var in nativeInput
	if r.Method != "DELETE" {
		if err := decodeJSONBody(r, &in); err != nil {
			writeError(w, err)
			return
		}
	}
	in.Name = strings.TrimSpace(in.Name)
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	id := r.PathValue("id")
	if id == "" {
		id = crypto.UUIDv7()
	}
	if r.Method == "DELETE" {
		in.UserID = r.PathValue("userId")
	}
	ctx := r.Context()
	org := admin.OrgID
	var hash string
	if op == "POST /users" || (op == "PUT /users/{id}" && in.Password != "") {
		var err error
		hash, err = nativeHash(in.Password)
		if err != nil {
			writeError(w, err)
			return
		}
	}
	err := db.WithTx(ctx, h.store.pool, func(tx pgx.Tx) error {
		// Serialize directory writes and recheck authority after acquiring the lock.
		if _, err := tx.Exec(ctx, "SELECT id FROM orgs WHERE id=$1 FOR UPDATE", org); err != nil {
			return err
		}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=$1 AND org_id=$2 AND active AND role='admin' AND auth_generation=$3)`, admin.ID, org, admin.AuthGeneration).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return errForbidden("Administrator access changed.")
		}
		exec := func(q string, args ...any) error {
			tag, err := tx.Exec(ctx, q, args...)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return errNotFound("No matching editable entry.")
			}
			return nil
		}
		var err error
		switch op {
		case "POST /users", "PUT /users/{id}", "DELETE /users/{id}":
			if in.Role != "" && in.Role != "admin" && in.Role != "member" {
				return errBadRequest("Unknown role.")
			}
			if op == "POST /users" {
				if !validEmail(in.Email) {
					return errBadRequest("Enter a valid email.")
				}
				if in.Role == "" {
					in.Role = "member"
				}
				err = exec(`INSERT INTO users(id,org_id,email,password_hash,role,identity_type,display_name) VALUES ($1,$2,$3,$4,$5,'managed',NULLIF($6,''))`, id, org, in.Email, hash, in.Role, in.Name)
			} else {
				if r.Method == "DELETE" {
					active := false
					in.Active = &active
				}
				if id == admin.ID && (in.Role == "member" || in.Active != nil && !*in.Active) {
					return errForbidden("You cannot disable or demote yourself.")
				}
				err = exec(`UPDATE users SET display_name=COALESCE(NULLIF($3,''),display_name), role=COALESCE(NULLIF($4,''),role),active=COALESCE($5,active),password_hash=COALESCE(NULLIF($6,''),password_hash), updated_at=now(),
 auth_generation=auth_generation+CASE WHEN $6<>'' OR $5 IS FALSE OR ($4<>'' AND $4<>role) THEN 1 ELSE 0 END
 WHERE org_id=$1 AND id=$2 AND identity_type='managed' AND NOT scim_managed`, org, id, in.Name, in.Role, in.Active, hash)
			}
			if err == nil {
				err = notifyMemberProfile(ctx, tx, org, id)
			}
		case "POST /teams", "PUT /teams/{id}":
			if in.Name == "" || len(in.Name) > 128 {
				return errBadRequest("Enter a team name of up to 128 bytes.")
			}
			if op == "POST /teams" {
				err = exec(`INSERT INTO teams(id,org_id,name) VALUES($1,$2,$3)`, id, org, in.Name)
			} else {
				err = exec(`UPDATE teams SET name=$3,updated_at=now() WHERE id=$1 AND org_id=$2 AND NOT scim_managed`, id, org, in.Name)
			}
		case "DELETE /teams/{id}":
			err = exec(`DELETE FROM teams WHERE id=$1 AND org_id=$2 AND NOT scim_managed`, id, org)
		case "POST /teams/{id}/members":
			err = exec(`INSERT INTO team_members(team_id,user_id) SELECT t.id,u.id FROM teams t JOIN users u ON u.org_id=t.org_id WHERE t.org_id=$1 AND t.id=$2 AND u.id=$3 AND u.active AND u.identity_type='managed' AND NOT u.scim_managed AND NOT t.scim_managed`, org, id, in.UserID)
		case "DELETE /teams/{id}/members/{userId}":
			err = exec(`DELETE FROM team_members m USING teams t WHERE t.org_id=$1 AND t.id=$2 AND m.team_id=t.id AND m.user_id=$3 AND NOT t.scim_managed`, org, id, in.UserID)
		}
		if err != nil {
			return err
		}
		if err = notifyTeamMembers(ctx, tx, org); err != nil {
			return err
		}
		return db.Notify(ctx, tx, "guild_admin_identity", `{"org_id":"`+org+`"}`)
	})
	if err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			err = errConflict("already_exists", "This entry already exists.")
		}
		writeError(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"id": id})
}
