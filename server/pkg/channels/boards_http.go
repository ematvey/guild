package channels

import (
	"net/http"
	"strings"
)

// RegisterBoardRoutes attaches top-level /api/v1/boards CRUD, task, and status endpoints.
func (h *Handler) RegisterBoardRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/boards", h.requireUser(http.HandlerFunc(h.handleListBoards)))
	mux.Handle("POST /api/v1/boards", h.requireUser(http.HandlerFunc(h.handleCreateBoard)))
	mux.Handle("GET /api/v1/boards/{boardID}", h.requireUser(http.HandlerFunc(h.handleGetBoard)))
	mux.Handle("PATCH /api/v1/boards/{boardID}", h.requireUser(http.HandlerFunc(h.handleUpdateBoard)))
	mux.Handle("DELETE /api/v1/boards/{boardID}", h.requireUser(http.HandlerFunc(h.handleDeleteBoard)))
	mux.Handle("GET /api/v1/boards/{boardID}/tasks", h.requireUser(http.HandlerFunc(h.handleListTasksForBoard)))
	mux.Handle("POST /api/v1/boards/{boardID}/tasks", h.requireUser(http.HandlerFunc(h.handleCreateTaskForBoard)))
	mux.Handle("GET /api/v1/boards/{boardID}/statuses", h.requireUser(http.HandlerFunc(h.handleListStatusesForBoard)))
	mux.Handle("PUT /api/v1/boards/{boardID}/statuses/{slug}", h.requireUser(http.HandlerFunc(h.handleUpsertStatusForBoard)))
	mux.Handle("DELETE /api/v1/boards/{boardID}/statuses/{slug}", h.requireUser(http.HandlerFunc(h.handleDeleteStatusForBoard)))
}

func (h *Handler) handleListBoards(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	filterProfileID := strings.TrimSpace(r.URL.Query().Get("profile_id"))
	boards, err := h.store.ListBoards(r.Context(), c.OrgID, filterProfileID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"boards": boards})
}

func (h *Handler) handleCreateBoard(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	if !c.IsAdmin {
		writeError(w, errForbidden("only organization admins can manage boards"))
		return
	}
	var body CreateBoardInput
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	for _, raw := range body.MemberProfileIDs {
		if pid := strings.TrimSpace(raw); pid != "" {
			if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, pid, ""); err != nil {
				writeError(w, err)
				return
			}
		}
	}
	created, err := h.store.CreateBoard(r.Context(), c.OrgID, c.UserID, body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"board": created})
}

func (h *Handler) handleGetBoard(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	boardID := strings.TrimSpace(r.PathValue("boardID"))
	board, err := h.store.GetBoard(r.Context(), c.OrgID, boardID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"board": board})
}

func (h *Handler) handleUpdateBoard(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	if !c.IsAdmin {
		writeError(w, errForbidden("only organization admins can manage boards"))
		return
	}
	boardID := strings.TrimSpace(r.PathValue("boardID"))
	var body UpdateBoardInput
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	if body.MemberProfileIDs != nil {
		for _, raw := range *body.MemberProfileIDs {
			if pid := strings.TrimSpace(raw); pid != "" {
				if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, pid, ""); err != nil {
					writeError(w, err)
					return
				}
			}
		}
	}
	updated, err := h.store.UpdateBoard(r.Context(), c.OrgID, boardID, body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"board": updated})
}

func (h *Handler) handleDeleteBoard(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	if !c.IsAdmin {
		writeError(w, errForbidden("only organization admins can manage boards"))
		return
	}
	boardID := strings.TrimSpace(r.PathValue("boardID"))
	if err := h.store.DeleteBoard(r.Context(), c.OrgID, boardID); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleListTasksForBoard(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	boardIDOrKey := strings.TrimSpace(r.PathValue("boardID"))
	board, err := h.store.GetBoard(r.Context(), c.OrgID, boardIDOrKey)
	if err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	filter := ListTasksFilter{
		BoardID:     board.ID,
		Status:      strings.TrimSpace(q.Get("status")),
		AssigneeID:  strings.TrimSpace(q.Get("assignee_id")),
		Mine:        parseQueryBool(q.Get("mine")),
		NeedsReview: parseQueryBool(q.Get("needs_review")),
	}
	tasks, err := h.store.ListVisibleTasks(r.Context(), c.OrgID, c.UserID, c.IsAdmin, filter)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

func (h *Handler) handleCreateTaskForBoard(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	boardIDOrKey := strings.TrimSpace(r.PathValue("boardID"))
	board, err := h.store.GetBoard(r.Context(), c.OrgID, boardIDOrKey)
	if err != nil {
		writeError(w, err)
		return
	}
	var in CreateTaskInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, err)
		return
	}
	bid := board.ID
	in.BoardID = &bid
	task, err := h.store.CreateTask(r.Context(), c.OrgID, c.UserID, c.IsAdmin, "", in)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"task": task})
}

func (h *Handler) handleListStatusesForBoard(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	boardIDOrKey := strings.TrimSpace(r.PathValue("boardID"))
	board, err := h.store.GetBoard(r.Context(), c.OrgID, boardIDOrKey)
	if err != nil {
		writeError(w, err)
		return
	}
	statuses, err := h.store.ListBoardStatusesByBoard(r.Context(), c.OrgID, board.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"statuses": statuses})
}

func (h *Handler) handleUpsertStatusForBoard(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	if !c.IsAdmin {
		writeError(w, errForbidden("only organization admins can manage board statuses"))
		return
	}
	boardIDOrKey := strings.TrimSpace(r.PathValue("boardID"))
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		writeError(w, errBadRequest("invalid status slug"))
		return
	}
	board, err := h.store.GetBoard(r.Context(), c.OrgID, boardIDOrKey)
	if err != nil {
		writeError(w, err)
		return
	}
	var in UpsertBoardStatusInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, err)
		return
	}
	in.Slug = slug
	if err := h.store.ValidateBoardStatusProfiles(r.Context(), c.OrgID, c.UserID, c.IsAdmin, in); err != nil {
		writeError(w, err)
		return
	}
	st, err := h.store.UpsertBoardStatusForBoard(r.Context(), c.OrgID, board.ID, in)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": st})
}

func (h *Handler) handleDeleteStatusForBoard(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	if !c.IsAdmin {
		writeError(w, errForbidden("only organization admins can manage board statuses"))
		return
	}
	boardIDOrKey := strings.TrimSpace(r.PathValue("boardID"))
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		writeError(w, errBadRequest("invalid status slug"))
		return
	}
	board, err := h.store.GetBoard(r.Context(), c.OrgID, boardIDOrKey)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := h.store.DeleteBoardStatusForBoard(r.Context(), c.OrgID, board.ID, slug); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
