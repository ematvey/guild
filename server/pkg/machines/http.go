package machines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"guild.dev/server/pkg/db"
)

const notifyWorkspaceSyncChannel = "guild_workspace_sync"

func notifyTeamExecutorsSync(ctx context.Context, exec db.Querier, orgID, machineID string) {
	if orgID == "" {
		return
	}
	payload := map[string]any{
		"org_id":   orgID,
		"resource": "team_executors",
	}
	if machineID != "" {
		payload["entity_id"] = machineID
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = db.Notify(ctx, exec, notifyWorkspaceSyncChannel, string(raw))
}

// Caller identifies the authenticated Member making a machines request.
type Caller struct {
	OrgID   string
	UserID  string
	IsAdmin bool
}

// CallerLookup resolves the authenticated caller from a request context.
type CallerLookup func(ctx context.Context) (Caller, bool)

// MachineHub provides live online presence and socket displacement for paired Machines.
type MachineHub interface {
	IsMachineOnline(machineID string) bool
	DisplaceMachine(machineID string)
}

// SessionRevoker revokes the login session a Machine paired with upon deauthorization.
type SessionRevoker interface {
	RevokeSessionHash(ctx context.Context, sessionHash string) error
}

// Handler exposes /api/v1/machines registry and remote folder browse endpoints.
type Handler struct {
	store               *Store
	hub                 MachineHub
	dispatcher          *Dispatcher
	sessions            SessionRevoker
	alertPoster         ChannelAlertPoster
	runnerSigningSecret string
	requireUser         func(http.Handler) http.Handler
	caller      CallerLookup
}

// WithAlertPoster configures automatic channel alerting when a Team Machine's
// external harness transitions into or out of a bad state (expired / out_of_usage / rate_limited).
func (h *Handler) WithAlertPoster(poster ChannelAlertPoster) *Handler {
	h.alertPoster = poster
	return h
}

// NewHandler creates a machines Handler.
func NewHandler(
	store *Store,
	hub MachineHub,
	dispatcher *Dispatcher,
	sessions SessionRevoker,
	requireUser func(http.Handler) http.Handler,
	caller CallerLookup,
) *Handler {
	return &Handler{
		store:       store,
		hub:         hub,
		dispatcher:  dispatcher,
		sessions:    sessions,
		requireUser: requireUser,
		caller:      caller,
	}
}

// WithRunnerSigningSecret sets the HMAC signing secret used to mint and verify
// machine-scoped runner credentials returned by POST /api/v1/org/executors/enroll.
func (h *Handler) WithRunnerSigningSecret(secret string) *Handler {
	h.runnerSigningSecret = secret
	return h
}

// RegisterRoutes attaches all /api/v1/machines routes.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/machines", h.requireUser(http.HandlerFunc(h.handleList)))
	mux.Handle("POST /api/v1/machines", h.requireUser(http.HandlerFunc(h.handleCreate)))
	mux.Handle("GET /api/v1/machines/{id}", h.requireUser(http.HandlerFunc(h.handleGet)))
	mux.Handle("PATCH /api/v1/machines/{id}", h.requireUser(http.HandlerFunc(h.handleUpdate)))
	mux.Handle("DELETE /api/v1/machines/{id}", h.requireUser(http.HandlerFunc(h.handleDelete)))
	mux.Handle("POST /api/v1/machines/{id}/roots", h.requireUser(http.HandlerFunc(h.handleAddRoot)))
	mux.Handle("DELETE /api/v1/machines/{id}/roots/{rootId}", h.requireUser(http.HandlerFunc(h.handleRemoveRoot)))
	mux.Handle("POST /api/v1/machines/{id}/fs", h.requireUser(http.HandlerFunc(h.handleFS)))
	telemetryHandler := http.HandlerFunc(h.handleReportTelemetry)
	mux.Handle("POST /api/v1/machines/{id}/telemetry", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.runnerSigningSecret != "" {
			if orgID, machineID, ok := VerifyRunnerToken(h.runnerSigningSecret, r.Header.Get("Authorization")); ok {
				if machineID != strings.TrimSpace(r.PathValue("id")) {
					writeError(w, errForbidden("runner credential is restricted to its enrolled machine"))
					return
				}
				h.handleReportTelemetryForOrgMachine(w, r, orgID, machineID)
				return
			}
		}
		h.requireUser(telemetryHandler).ServeHTTP(w, r)
	}))
	mux.HandleFunc("POST /api/v1/org/executors/enroll", h.handleEnrollTeamExecutor)
}

// RegisterAdminRoutes attaches admin-only /api/v1/org/executors routes for Team Executors.
func (h *Handler) RegisterAdminRoutes(mux *http.ServeMux, requireAdmin func(http.Handler) http.Handler) {
	mux.Handle("GET /api/v1/org/executors", requireAdmin(http.HandlerFunc(h.handleListTeamExecutors)))
	mux.Handle("POST /api/v1/org/executors", requireAdmin(http.HandlerFunc(h.handleRegisterTeamExecutor)))
	mux.Handle("POST /api/v1/org/executors/enrollment-tokens", requireAdmin(http.HandlerFunc(h.handleCreateTeamEnrollmentToken)))
	mux.Handle("PATCH /api/v1/org/executors/{id}", requireAdmin(http.HandlerFunc(h.handleUpdateTeamExecutor)))
	mux.Handle("DELETE /api/v1/org/executors/{id}", requireAdmin(http.HandlerFunc(h.handleDeleteTeamExecutor)))
}

func (h *Handler) handleList(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	rows, err := h.store.ListForUser(r.Context(), c.OrgID, c.UserID)
	if err != nil {
		writeError(w, err)
		return
	}
	for i := range rows {
		if h.hub != nil {
			rows[i].Online = h.hub.IsMachineOnline(rows[i].MachineID)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Online != rows[j].Online {
			return rows[i].Online
		}
		return rows[i].LastSeenAt > rows[j].LastSeenAt
	})
	out := make([]MachineInfo, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.ToInfo())
	}
	writeJSON(w, http.StatusOK, map[string]any{"machines": out})
}

func (h *Handler) handleCreate(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	var body struct {
		MachineID           string  `json:"machine_id"`
		Label               *string `json:"label"`
		HardwareFingerprint *string `json:"hardware_fingerprint"`
		OS                  *string `json:"os"`
		OSVersion           *string `json:"os_version"`
		AppVersion          *string `json:"app_version"`
		LastIP              *string `json:"last_ip"`
		SessionHash         *string `json:"session_hash"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	out, err := h.store.UpsertConnected(r.Context(), UpsertInput{
		OrgID:               c.OrgID,
		UserID:              c.UserID,
		MachineID:           body.MachineID,
		Label:               body.Label,
		HardwareFingerprint: body.HardwareFingerprint,
		OS:                  body.OS,
		OSVersion:           body.OSVersion,
		AppVersion:          body.AppVersion,
		LastIP:              body.LastIP,
		SessionHash:         body.SessionHash,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if out.AdoptedFrom != nil && h.hub != nil {
		h.hub.DisplaceMachine(*out.AdoptedFrom)
	}
	if h.hub != nil {
		out.Row.Online = h.hub.IsMachineOnline(out.Row.MachineID)
	}
	writeJSON(w, http.StatusOK, out.Row.ToInfo())
}

func (h *Handler) handleGet(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	machineID := strings.TrimSpace(r.PathValue("id"))
	if machineID == "" {
		writeError(w, errBadRequest("invalid machine id"))
		return
	}
	row, err := h.store.Get(r.Context(), c.OrgID, c.UserID, machineID)
	if err != nil {
		writeError(w, err)
		return
	}
	if h.hub != nil {
		row.Online = h.hub.IsMachineOnline(row.MachineID)
	}
	writeJSON(w, http.StatusOK, row.ToInfo())
}

func (h *Handler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	machineID := strings.TrimSpace(r.PathValue("id"))
	if machineID == "" {
		writeError(w, errBadRequest("invalid machine id"))
		return
	}
	var body struct {
		Label      *string `json:"label"`
		OS         *string `json:"os"`
		OSVersion  *string `json:"os_version"`
		AppVersion *string `json:"app_version"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	updated, err := h.store.Update(r.Context(), c.OrgID, c.UserID, machineID, UpdatePatch{
		Label:      body.Label,
		OS:         body.OS,
		OSVersion:  body.OSVersion,
		AppVersion: body.AppVersion,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if h.hub != nil {
		updated.Online = h.hub.IsMachineOnline(updated.MachineID)
	}
	writeJSON(w, http.StatusOK, updated.ToInfo())
}

func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	machineID := strings.TrimSpace(r.PathValue("id"))
	if machineID == "" {
		writeError(w, errBadRequest("invalid machine id"))
		return
	}
	res, err := h.store.Deauthorize(r.Context(), c.OrgID, c.UserID, machineID)
	if err != nil {
		writeError(w, err)
		return
	}
	switch res.Kind {
	case DeauthorizeMissing:
		writeError(w, errNotFound("no such machine"))
		return
	case DeauthorizeBlocked:
		writeError(w, errConflict(
			"machine_has_projects",
			fmt.Sprintf("this machine has projects bound to it: %s — delete them first", strings.Join(res.Projects, ", ")),
		))
		return
	case DeauthorizeRemoved:
		if h.hub != nil {
			h.hub.DisplaceMachine(machineID)
		}
		if res.SessionHash != nil && *res.SessionHash != "" && h.sessions != nil {
			_ = h.sessions.RevokeSessionHash(r.Context(), *res.SessionHash)
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (h *Handler) handleAddRoot(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	machineID := strings.TrimSpace(r.PathValue("id"))
	if machineID == "" {
		writeError(w, errBadRequest("invalid machine id"))
		return
	}
	var body struct {
		Folder string `json:"folder"`
		Label  string `json:"label"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	root, err := h.store.AddRoot(r.Context(), c.OrgID, c.UserID, machineID, body.Folder, body.Label)
	if err != nil {
		writeError(w, err)
		return
	}
	row, err := h.store.Get(r.Context(), c.OrgID, c.UserID, machineID)
	if err != nil {
		writeError(w, err)
		return
	}
	if h.hub != nil {
		row.Online = h.hub.IsMachineOnline(row.MachineID)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"root":    root,
		"machine": row.ToInfo(),
	})
}

func (h *Handler) handleRemoveRoot(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	machineID := strings.TrimSpace(r.PathValue("id"))
	rootID := strings.TrimSpace(r.PathValue("rootId"))
	if machineID == "" || rootID == "" {
		writeError(w, errBadRequest("invalid machine or root id"))
		return
	}
	if err := h.store.RemoveRoot(r.Context(), c.OrgID, c.UserID, machineID, rootID); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleFS(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	machineID := strings.TrimSpace(r.PathValue("id"))
	if machineID == "" {
		writeError(w, errBadRequest("invalid machine id"))
		return
	}
	if _, err := h.store.Get(r.Context(), c.OrgID, c.UserID, machineID); err != nil {
		writeError(w, err)
		return
	}
	var body struct {
		Op      string `json:"op"`
		Payload any    `json:"payload"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	if body.Op != "fs_list" && body.Op != "fs_home" {
		writeError(w, errBadRequest("unknown op"))
		return
	}
	val, err := h.dispatcher.MachineRequest(r.Context(), machineID, c.OrgID, body.Op, body.Payload, 10*time.Second)
	if err != nil {
		if errors.Is(err, ErrMachineOffline) {
			writeError(w, &APIError{Status: http.StatusServiceUnavailable, Code: "machine_offline", Message: "machine offline"})
			return
		}
		if errors.Is(err, ErrMachineTimeout) {
			writeError(w, &APIError{Status: http.StatusGatewayTimeout, Code: "machine_timeout", Message: "machine did not answer"})
			return
		}
		writeError(w, errInternal(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": val})
}

func (h *Handler) handleListTeamExecutors(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	rows, err := h.store.ListTeamExecutors(r.Context(), c.OrgID)
	if err != nil {
		writeError(w, err)
		return
	}
	for i := range rows {
		if h.hub != nil {
			rows[i].Online = h.hub.IsMachineOnline(rows[i].MachineID)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Online != rows[j].Online {
			return rows[i].Online
		}
		return rows[i].LastSeenAt > rows[j].LastSeenAt
	})
	writeJSON(w, http.StatusOK, map[string]any{"executors": rows})
}

func (h *Handler) handleCreateTeamEnrollmentToken(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	var body struct {
		Pool          string   `json:"pool"`
		AllowedTeams  []string `json:"allowed_teams"`
		AllowChannels bool     `json:"allow_channels"`
		TTLMinutes    int      `json:"ttl_minutes"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	tok, err := h.store.CreateTeamEnrollmentToken(
		r.Context(),
		c.OrgID,
		c.UserID,
		body.Pool,
		body.AllowedTeams,
		body.AllowChannels,
		body.TTLMinutes,
	)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, tok)
}

func (h *Handler) handleEnrollTeamExecutor(w http.ResponseWriter, r *http.Request) {
	if h.runnerSigningSecret == "" {
		writeError(w, errInternal("runner enrollment is not configured"))
		return
	}
	var body struct {
		Code      string            `json:"code"`
		Token     string            `json:"token"`
		MachineID string            `json:"machine_id"`
		Label     string            `json:"label"`
		Pool      string            `json:"pool"`
		Roots     []EnrollRootInput `json:"roots"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	secret := strings.TrimSpace(body.Code)
	if secret == "" {
		secret = strings.TrimSpace(body.Token)
	}
	exec, err := h.store.RedeemTeamEnrollmentToken(r.Context(), secret, body.MachineID, body.Label, body.Pool, body.Roots)
	if err != nil {
		writeError(w, err)
		return
	}
	runnerTok, err := MintRunnerToken(h.runnerSigningSecret, exec.OrgID, exec.MachineID)
	if err != nil {
		writeError(w, errInternal("failed to mint runner credential"))
		return
	}
	notifyTeamExecutorsSync(r.Context(), h.store.pool, exec.OrgID, exec.MachineID)
	writeJSON(w, http.StatusCreated, map[string]any{
		"token":      runnerTok,
		"machine_id": exec.MachineID,
		"executor":   exec,
	})
}

func (h *Handler) handleRegisterTeamExecutor(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	var body struct {
		MachineID         string   `json:"machine_id"`
		Label             string   `json:"label"`
		Pool              string   `json:"pool"`
		AllowedTeams      []string `json:"allowed_teams"`
		AllowChannels     bool     `json:"allow_channels"`
		MaxConcurrentRuns int      `json:"max_concurrent_runs"`
		ExecPolicyName    string   `json:"exec_policy_name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	exec, err := h.store.RegisterTeamExecutor(r.Context(), c.OrgID, c.UserID, RegisterTeamExecutorInput{
		MachineID:         body.MachineID,
		Label:             body.Label,
		Pool:              body.Pool,
		AllowedTeams:      body.AllowedTeams,
		AllowChannels:     body.AllowChannels,
		MaxConcurrentRuns: body.MaxConcurrentRuns,
		ExecPolicyName:    body.ExecPolicyName,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if h.hub != nil {
		exec.Online = h.hub.IsMachineOnline(exec.MachineID)
	}
	notifyTeamExecutorsSync(r.Context(), h.store.pool, c.OrgID, exec.MachineID)
	writeJSON(w, http.StatusCreated, exec)
}

func (h *Handler) handleUpdateTeamExecutor(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	machineID := strings.TrimSpace(r.PathValue("id"))
	if machineID == "" {
		writeError(w, errBadRequest("invalid executor id"))
		return
	}
	var body struct {
		Label             *string   `json:"label"`
		Pool              *string   `json:"pool"`
		AllowedTeams      *[]string `json:"allowed_teams"`
		AllowChannels     *bool     `json:"allow_channels"`
		MaxConcurrentRuns *int      `json:"max_concurrent_runs"`
		ExecPolicyName    *string   `json:"exec_policy_name"`
		AlertChannelID    *string   `json:"alert_channel_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	updated, err := h.store.UpdateTeamExecutor(r.Context(), c.OrgID, machineID, TeamExecutorPatch{
		Label:             body.Label,
		Pool:              body.Pool,
		AllowedTeams:      body.AllowedTeams,
		AllowChannels:     body.AllowChannels,
		MaxConcurrentRuns: body.MaxConcurrentRuns,
		ExecPolicyName:    body.ExecPolicyName,
		AlertChannelID:    body.AlertChannelID,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if h.hub != nil {
		updated.Online = h.hub.IsMachineOnline(updated.MachineID)
	}
	notifyTeamExecutorsSync(r.Context(), h.store.pool, c.OrgID, updated.MachineID)
	writeJSON(w, http.StatusOK, updated)
}

func (h *Handler) handleDeleteTeamExecutor(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	machineID := strings.TrimSpace(r.PathValue("id"))
	if machineID == "" {
		writeError(w, errBadRequest("invalid executor id"))
		return
	}
	if err := h.store.DeleteTeamExecutor(r.Context(), c.OrgID, machineID); err != nil {
		writeError(w, err)
		return
	}
	if h.hub != nil {
		h.hub.DisplaceMachine(machineID)
	}
	notifyTeamExecutorsSync(r.Context(), h.store.pool, c.OrgID, machineID)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleReportTelemetry(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	machineID := strings.TrimSpace(r.PathValue("id"))
	if machineID == "" {
		writeError(w, errBadRequest("invalid machine id"))
		return
	}
	if !c.IsAdmin {
		row, err := h.store.Get(r.Context(), c.OrgID, c.UserID, machineID)
		if err != nil {
			writeError(w, err)
			return
		}
		if row == nil || row.UserID != c.UserID {
			writeError(w, errForbidden("not authorized to report telemetry for this machine"))
			return
		}
	}
	h.handleReportTelemetryForOrgMachine(w, r, c.OrgID, machineID)
}

func (h *Handler) handleReportTelemetryForOrgMachine(w http.ResponseWriter, r *http.Request, orgID, machineID string) {
	var body struct {
		Telemetry MachineTelemetry `json:"telemetry"`
		Harnesses []HarnessHealth  `json:"harnesses"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	transitions, err := h.store.RecordTelemetry(r.Context(), orgID, machineID, body.Telemetry, body.Harnesses, h.alertPoster)
	if err != nil {
		writeError(w, err)
		return
	}
	notifyTeamExecutorsSync(r.Context(), h.store.pool, orgID, machineID)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"transitions": transitions,
	})
}

func decodeJSON(r *http.Request, out any) error {
	if r.Body == nil {
		return errBadRequest("expected JSON body")
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(out); err != nil {
		return errBadRequest("invalid JSON body")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	var apiErr *APIError
	if e, ok := err.(*APIError); ok {
		apiErr = e
	} else {
		apiErr = errInternal("internal server error")
	}
	writeJSON(w, apiErr.Status, map[string]any{
		"error": map[string]string{
			"code":    apiErr.Code,
			"message": apiErr.Message,
		},
	})
}
