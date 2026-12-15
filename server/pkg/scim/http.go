package scim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	maxBodyBytes     = 2 * 1024 * 1024 // 2 MiB
	defaultPageCount = 100
)

type authContextKey struct{}

type scimAuthContext struct {
	OrgID   string
	TokenID string
}

// Handler serves the RFC 7643/7644 SCIM 2.0 provisioning endpoints under /scim/v2/.
type Handler struct {
	store        *Store
	publicOrigin func() string
	logger       *slog.Logger
}

// NewHandler constructs a SCIM 2.0 HTTP handler backed by store.
func NewHandler(store *Store, publicOrigin func() string, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		store:        store,
		publicOrigin: publicOrigin,
		logger:       logger,
	}
}

// RegisterRoutes mounts all /scim/v2/* routes onto mux, each protected by SCIM
// org-scoped bearer token authentication.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	// Discovery endpoints (RFC 7644 §4)
	mux.Handle("GET /scim/v2/ServiceProviderConfig", h.withAuth(h.handleServiceProviderConfig))
	mux.Handle("GET /scim/v2/ResourceTypes", h.withAuth(h.handleListResourceTypes))
	mux.Handle("GET /scim/v2/ResourceTypes/{id}", h.withAuth(h.handleGetResourceType))
	mux.Handle("GET /scim/v2/Schemas", h.withAuth(h.handleListSchemas))
	mux.Handle("GET /scim/v2/Schemas/{id}", h.withAuth(h.handleGetSchema))

	// User provisioning endpoints (RFC 7644 §3)
	mux.Handle("GET /scim/v2/Users", h.withAuth(h.handleListUsers))
	mux.Handle("POST /scim/v2/Users", h.withAuth(h.handleCreateUser))
	mux.Handle("GET /scim/v2/Users/{id}", h.withAuth(h.handleGetUser))
	mux.Handle("PUT /scim/v2/Users/{id}", h.withAuth(h.handleReplaceUser))
	mux.Handle("PATCH /scim/v2/Users/{id}", h.withAuth(h.handlePatchUser))
	mux.Handle("DELETE /scim/v2/Users/{id}", h.withAuth(h.handleDeleteUser))

	// Group provisioning endpoints (RFC 7644 §3)
	mux.Handle("GET /scim/v2/Groups", h.withAuth(h.handleListGroups))
	mux.Handle("POST /scim/v2/Groups", h.withAuth(h.handleCreateGroup))
	mux.Handle("GET /scim/v2/Groups/{id}", h.withAuth(h.handleGetGroup))
	mux.Handle("PUT /scim/v2/Groups/{id}", h.withAuth(h.handleReplaceGroup))
	mux.Handle("PATCH /scim/v2/Groups/{id}", h.withAuth(h.handlePatchGroup))
	mux.Handle("DELETE /scim/v2/Groups/{id}", h.withAuth(h.handleDeleteGroup))
}

// ---------------------------------------------------------------------------
// Auth Middleware
// ---------------------------------------------------------------------------

func (h *Handler) withAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawToken, ok := parseBearerToken(r.Header.Get("Authorization"))
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="scim"`)
			writeSCIMError(w, http.StatusUnauthorized, "", "missing or invalid Authorization bearer token")
			return
		}
		orgID, tokenID, err := h.store.AuthenticateToken(r.Context(), rawToken)
		if err != nil {
			if errors.Is(err, ErrUnauthorized) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="scim", error="invalid_token"`)
				writeSCIMError(w, http.StatusUnauthorized, "", err.Error())
				return
			}
			h.logger.Error("scim token authentication failed", "error", err)
			writeSCIMError(w, http.StatusInternalServerError, "", "authentication failed")
			return
		}
		ctx := context.WithValue(r.Context(), authContextKey{}, scimAuthContext{
			OrgID:   orgID,
			TokenID: tokenID,
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func parseBearerToken(header string) (string, bool) {
	header = strings.TrimSpace(header)
	if len(header) < 7 || !strings.EqualFold(header[:7], "Bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(header[7:])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func orgIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(authContextKey{}).(scimAuthContext)
	return v.OrgID
}

// ---------------------------------------------------------------------------
// Discovery Handlers
// ---------------------------------------------------------------------------

func (h *Handler) handleServiceProviderConfig(w http.ResponseWriter, r *http.Request) {
	origin := h.originFor(r)
	cfg := map[string]any{
		"schemas":          []string{SchemaServiceProviderConfig},
		"documentationUri": "https://datatracker.ietf.org/doc/html/rfc7644",
		"patch":            map[string]any{"supported": true},
		"bulk": map[string]any{
			"supported":      false,
			"maxOperations":  0,
			"maxPayloadSize": 0,
		},
		"filter": map[string]any{
			"supported":  true,
			"maxResults": maxPageCount,
		},
		"changePassword": map[string]any{"supported": false},
		"sort":           map[string]any{"supported": false},
		"etag":           map[string]any{"supported": false},
		"authenticationSchemes": []map[string]any{
			{
				"type":        "oauthbearertoken",
				"name":        "OAuth Bearer Token",
				"description": "Authentication scheme using the OAuth Bearer Token Standard (RFC 6750)",
				"specUri":     "https://datatracker.ietf.org/doc/html/rfc6750",
				"primary":     true,
			},
		},
		"meta": Meta{
			ResourceType: "ServiceProviderConfig",
			Location:     origin + "/scim/v2/ServiceProviderConfig",
		},
	}
	writeSCIMJSON(w, http.StatusOK, cfg)
}

func (h *Handler) resourceTypes(origin string) []map[string]any {
	return []map[string]any{
		{
			"schemas":     []string{SchemaResourceType},
			"id":          "User",
			"name":        "User",
			"endpoint":    "/Users",
			"description": "User Account",
			"schema":      SchemaUser,
			"schemaExtensions": []map[string]any{
				{
					"schema":   SchemaEnterpriseUser,
					"required": false,
				},
			},
			"meta": Meta{
				ResourceType: "ResourceType",
				Location:     origin + "/scim/v2/ResourceTypes/User",
			},
		},
		{
			"schemas":     []string{SchemaResourceType},
			"id":          "Group",
			"name":        "Group",
			"endpoint":    "/Groups",
			"description": "Group (Guild Team)",
			"schema":      SchemaGroup,
			"meta": Meta{
				ResourceType: "ResourceType",
				Location:     origin + "/scim/v2/ResourceTypes/Group",
			},
		},
	}
}

func (h *Handler) handleListResourceTypes(w http.ResponseWriter, r *http.Request) {
	rts := h.resourceTypes(h.originFor(r))
	resources := make([]any, len(rts))
	for i := range rts {
		resources[i] = rts[i]
	}
	writeSCIMJSON(w, http.StatusOK, ListResponse{
		Schemas:      []string{SchemaListResponse},
		TotalResults: len(resources),
		StartIndex:   1,
		ItemsPerPage: len(resources),
		Resources:    resources,
	})
}

func (h *Handler) handleGetResourceType(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	for _, rt := range h.resourceTypes(h.originFor(r)) {
		if s, _ := rt["id"].(string); strings.EqualFold(s, id) {
			writeSCIMJSON(w, http.StatusOK, rt)
			return
		}
	}
	writeSCIMError(w, http.StatusNotFound, "", "resource type not found")
}

func (h *Handler) schemas(origin string) []map[string]any {
	return []map[string]any{
		{
			"schemas":     []string{SchemaSchema},
			"id":          SchemaUser,
			"name":        "User",
			"description": "User Account",
			"attributes": []map[string]any{
				{"name": "userName", "type": "string", "multiValued": false, "required": true, "caseExact": false, "mutability": "readWrite", "returned": "default", "uniqueness": "server"},
				{"name": "externalId", "type": "string", "multiValued": false, "required": false, "caseExact": true, "mutability": "readWrite", "returned": "default", "uniqueness": "server"},
				{
					"name": "name", "type": "complex", "multiValued": false, "required": false, "mutability": "readWrite", "returned": "default",
					"subAttributes": []map[string]any{
						{"name": "formatted", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readWrite", "returned": "default"},
						{"name": "familyName", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readWrite", "returned": "default"},
						{"name": "givenName", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readWrite", "returned": "default"},
					},
				},
				{"name": "displayName", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readWrite", "returned": "default"},
				{"name": "title", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readWrite", "returned": "default"},
				{"name": "active", "type": "boolean", "multiValued": false, "required": false, "mutability": "readWrite", "returned": "default"},
				{
					"name": "emails", "type": "complex", "multiValued": true, "required": false, "mutability": "readWrite", "returned": "default",
					"subAttributes": []map[string]any{
						{"name": "value", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readWrite", "returned": "default"},
						{"name": "type", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readWrite", "returned": "default"},
						{"name": "primary", "type": "boolean", "multiValued": false, "required": false, "mutability": "readWrite", "returned": "default"},
					},
				},
				{
					"name": "photos", "type": "complex", "multiValued": true, "required": false, "mutability": "readWrite", "returned": "default",
					"subAttributes": []map[string]any{
						{"name": "value", "type": "reference", "multiValued": false, "required": false, "caseExact": true, "mutability": "readWrite", "returned": "default"},
						{"name": "type", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readWrite", "returned": "default"},
						{"name": "primary", "type": "boolean", "multiValued": false, "required": false, "mutability": "readWrite", "returned": "default"},
					},
				},
				{
					"name": "groups", "type": "complex", "multiValued": true, "required": false, "mutability": "readOnly", "returned": "default",
					"subAttributes": []map[string]any{
						{"name": "value", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readOnly", "returned": "default"},
						{"name": "$ref", "type": "reference", "multiValued": false, "required": false, "caseExact": true, "mutability": "readOnly", "returned": "default"},
						{"name": "display", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readOnly", "returned": "default"},
						{"name": "type", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readOnly", "returned": "default"},
					},
				},
			},
			"meta": Meta{
				ResourceType: "Schema",
				Location:     origin + "/scim/v2/Schemas/" + SchemaUser,
			},
		},
		{
			"schemas":     []string{SchemaSchema},
			"id":          SchemaEnterpriseUser,
			"name":        "EnterpriseUser",
			"description": "Enterprise User Extension",
			"attributes": []map[string]any{
				{"name": "department", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readWrite", "returned": "default"},
			},
			"meta": Meta{
				ResourceType: "Schema",
				Location:     origin + "/scim/v2/Schemas/" + SchemaEnterpriseUser,
			},
		},
		{
			"schemas":     []string{SchemaSchema},
			"id":          SchemaGroup,
			"name":        "Group",
			"description": "Group",
			"attributes": []map[string]any{
				{"name": "displayName", "type": "string", "multiValued": false, "required": true, "caseExact": false, "mutability": "readWrite", "returned": "default", "uniqueness": "server"},
				{"name": "externalId", "type": "string", "multiValued": false, "required": false, "caseExact": true, "mutability": "readWrite", "returned": "default", "uniqueness": "server"},
				{
					"name": "members", "type": "complex", "multiValued": true, "required": false, "mutability": "readWrite", "returned": "default",
					"subAttributes": []map[string]any{
						{"name": "value", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "immutable", "returned": "default"},
						{"name": "$ref", "type": "reference", "multiValued": false, "required": false, "caseExact": true, "mutability": "immutable", "returned": "default"},
						{"name": "display", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readOnly", "returned": "default"},
						{"name": "type", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "immutable", "returned": "default"},
					},
				},
			},
			"meta": Meta{
				ResourceType: "Schema",
				Location:     origin + "/scim/v2/Schemas/" + SchemaGroup,
			},
		},
	}
}

func (h *Handler) handleListSchemas(w http.ResponseWriter, r *http.Request) {
	ss := h.schemas(h.originFor(r))
	resources := make([]any, len(ss))
	for i := range ss {
		resources[i] = ss[i]
	}
	writeSCIMJSON(w, http.StatusOK, ListResponse{
		Schemas:      []string{SchemaListResponse},
		TotalResults: len(resources),
		StartIndex:   1,
		ItemsPerPage: len(resources),
		Resources:    resources,
	})
}

func (h *Handler) handleGetSchema(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	for _, s := range h.schemas(h.originFor(r)) {
		if sid, _ := s["id"].(string); strings.EqualFold(sid, id) {
			writeSCIMJSON(w, http.StatusOK, s)
			return
		}
	}
	writeSCIMError(w, http.StatusNotFound, "", "schema not found")
}

// ---------------------------------------------------------------------------
// User Handlers
// ---------------------------------------------------------------------------

func (h *Handler) handleListUsers(w http.ResponseWriter, r *http.Request) {
	orgID := orgIDFromContext(r.Context())
	startIndex, count, err := parsePagination(r)
	if err != nil {
		h.writeError(w, err)
		return
	}
	filter := r.URL.Query().Get("filter")

	users, total, err := h.store.ListUsers(r.Context(), orgID, filter, startIndex, count)
	if err != nil {
		h.writeError(w, err)
		return
	}

	origin := h.originFor(r)
	resources := make([]any, len(users))
	for i := range users {
		resources[i] = userRecordToResource(users[i], origin)
	}
	writeSCIMJSON(w, http.StatusOK, ListResponse{
		Schemas:      []string{SchemaListResponse},
		TotalResults: total,
		StartIndex:   startIndex,
		ItemsPerPage: len(resources),
		Resources:    resources,
	})
}

func (h *Handler) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	orgID := orgIDFromContext(r.Context())
	var req UserResource
	if err := decodeSCIMBody(w, r, &req); err != nil {
		h.writeError(w, err)
		return
	}

	rec, err := h.store.CreateUser(r.Context(), orgID, userResourceToInput(req))
	if err != nil {
		h.writeError(w, err)
		return
	}
	origin := h.originFor(r)
	res := userRecordToResource(*rec, origin)
	w.Header().Set("Location", res.Meta.Location)
	writeSCIMJSON(w, http.StatusCreated, res)
}

func (h *Handler) handleGetUser(w http.ResponseWriter, r *http.Request) {
	orgID := orgIDFromContext(r.Context())
	userID := r.PathValue("id")

	rec, err := h.store.GetUser(r.Context(), orgID, userID)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeSCIMJSON(w, http.StatusOK, userRecordToResource(*rec, h.originFor(r)))
}

func (h *Handler) handleReplaceUser(w http.ResponseWriter, r *http.Request) {
	orgID := orgIDFromContext(r.Context())
	userID := r.PathValue("id")
	var req UserResource
	if err := decodeSCIMBody(w, r, &req); err != nil {
		h.writeError(w, err)
		return
	}

	rec, err := h.store.ReplaceUser(r.Context(), orgID, userID, userResourceToInput(req))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeSCIMJSON(w, http.StatusOK, userRecordToResource(*rec, h.originFor(r)))
}

func (h *Handler) handlePatchUser(w http.ResponseWriter, r *http.Request) {
	orgID := orgIDFromContext(r.Context())
	userID := r.PathValue("id")
	var req PatchOpRequest
	if err := decodeSCIMBody(w, r, &req); err != nil {
		h.writeError(w, err)
		return
	}

	rec, err := h.store.PatchUser(r.Context(), orgID, userID, req.Operations)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeSCIMJSON(w, http.StatusOK, userRecordToResource(*rec, h.originFor(r)))
}

func (h *Handler) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	orgID := orgIDFromContext(r.Context())
	userID := r.PathValue("id")

	if err := h.store.DeleteUser(r.Context(), orgID, userID); err != nil {
		h.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Group Handlers
// ---------------------------------------------------------------------------

func (h *Handler) handleListGroups(w http.ResponseWriter, r *http.Request) {
	orgID := orgIDFromContext(r.Context())
	startIndex, count, err := parsePagination(r)
	if err != nil {
		h.writeError(w, err)
		return
	}
	filter := r.URL.Query().Get("filter")

	groups, total, err := h.store.ListGroups(r.Context(), orgID, filter, startIndex, count)
	if err != nil {
		h.writeError(w, err)
		return
	}

	origin := h.originFor(r)
	resources := make([]any, len(groups))
	for i := range groups {
		resources[i] = groupRecordToResource(groups[i], origin)
	}
	writeSCIMJSON(w, http.StatusOK, ListResponse{
		Schemas:      []string{SchemaListResponse},
		TotalResults: total,
		StartIndex:   startIndex,
		ItemsPerPage: len(resources),
		Resources:    resources,
	})
}

func (h *Handler) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	orgID := orgIDFromContext(r.Context())
	var req GroupResource
	if err := decodeSCIMBody(w, r, &req); err != nil {
		h.writeError(w, err)
		return
	}

	rec, err := h.store.CreateGroup(r.Context(), orgID, groupResourceToInput(req))
	if err != nil {
		h.writeError(w, err)
		return
	}
	res := groupRecordToResource(*rec, h.originFor(r))
	w.Header().Set("Location", res.Meta.Location)
	writeSCIMJSON(w, http.StatusCreated, res)
}

func (h *Handler) handleGetGroup(w http.ResponseWriter, r *http.Request) {
	orgID := orgIDFromContext(r.Context())
	groupID := r.PathValue("id")

	rec, err := h.store.GetGroup(r.Context(), orgID, groupID)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeSCIMJSON(w, http.StatusOK, groupRecordToResource(*rec, h.originFor(r)))
}

func (h *Handler) handleReplaceGroup(w http.ResponseWriter, r *http.Request) {
	orgID := orgIDFromContext(r.Context())
	groupID := r.PathValue("id")
	var req GroupResource
	if err := decodeSCIMBody(w, r, &req); err != nil {
		h.writeError(w, err)
		return
	}

	rec, err := h.store.ReplaceGroup(r.Context(), orgID, groupID, groupResourceToInput(req))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeSCIMJSON(w, http.StatusOK, groupRecordToResource(*rec, h.originFor(r)))
}

func (h *Handler) handlePatchGroup(w http.ResponseWriter, r *http.Request) {
	orgID := orgIDFromContext(r.Context())
	groupID := r.PathValue("id")
	var req PatchOpRequest
	if err := decodeSCIMBody(w, r, &req); err != nil {
		h.writeError(w, err)
		return
	}

	rec, err := h.store.PatchGroup(r.Context(), orgID, groupID, req.Operations)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeSCIMJSON(w, http.StatusOK, groupRecordToResource(*rec, h.originFor(r)))
}

func (h *Handler) handleDeleteGroup(w http.ResponseWriter, r *http.Request) {
	orgID := orgIDFromContext(r.Context())
	groupID := r.PathValue("id")

	if err := h.store.DeleteGroup(r.Context(), orgID, groupID); err != nil {
		h.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Mapping & Wire Helpers
// ---------------------------------------------------------------------------

func userResourceToInput(req UserResource) UserInput {
	email := strings.TrimSpace(req.UserName)
	if email == "" {
		email = pickPrimaryMultiVal(req.Emails, "work")
	}

	var displayName *string
	if strings.TrimSpace(req.DisplayName) != "" {
		displayName = trimOptStr(req.DisplayName)
	} else if req.Name != nil && strings.TrimSpace(req.Name.Formatted) != "" {
		displayName = trimOptStr(req.Name.Formatted)
	}

	var givenName, familyName *string
	if req.Name != nil {
		givenName = trimOptStr(req.Name.GivenName)
		familyName = trimOptStr(req.Name.FamilyName)
	}

	var avatarURL *string
	if photo := pickPrimaryMultiVal(req.Photos, "photo"); photo != "" {
		avatarURL = &photo
	}

	var department *string
	if req.EnterpriseUser != nil {
		department = trimOptStr(req.EnterpriseUser.Department)
	}

	return UserInput{
		Email:       email,
		ExternalID:  trimOptStr(req.ExternalID),
		DisplayName: displayName,
		GivenName:   givenName,
		FamilyName:  familyName,
		Title:       trimOptStr(req.Title),
		Department:  department,
		AvatarURL:   avatarURL,
		Active:      req.Active,
	}
}

func userRecordToResource(rec UserRecord, origin string) UserResource {
	active := rec.Active
	schemas := []string{SchemaUser}
	var ent *EnterpriseUser
	if rec.Department != nil && *rec.Department != "" {
		schemas = append(schemas, SchemaEnterpriseUser)
		ent = &EnterpriseUser{Department: *rec.Department}
	}

	res := UserResource{
		Schemas:        schemas,
		ID:             rec.ID,
		UserName:       rec.Email,
		Active:         &active,
		Emails:         []MultiValuedAttr{{Value: rec.Email, Type: "work", Primary: true}},
		EnterpriseUser: ent,
		Meta: &Meta{
			ResourceType: "User",
			Created:      rec.CreatedAt.UTC().Format(time.RFC3339),
			LastModified: rec.UpdatedAt.UTC().Format(time.RFC3339),
			Location:     origin + "/scim/v2/Users/" + rec.ID,
		},
	}

	if rec.ExternalID != nil {
		res.ExternalID = *rec.ExternalID
	}
	if rec.DisplayName != nil {
		res.DisplayName = *rec.DisplayName
	}
	if rec.Title != nil {
		res.Title = *rec.Title
	}
	if rec.AvatarURL != nil && *rec.AvatarURL != "" {
		res.Photos = []MultiValuedAttr{{Value: *rec.AvatarURL, Type: "photo", Primary: true}}
	}

	given := ""
	if rec.GivenName != nil {
		given = *rec.GivenName
	}
	family := ""
	if rec.FamilyName != nil {
		family = *rec.FamilyName
	}
	formatted := res.DisplayName
	if formatted == "" {
		formatted = strings.TrimSpace(given + " " + family)
	}
	if given != "" || family != "" || formatted != "" {
		res.Name = &Name{
			Formatted:  formatted,
			GivenName:  given,
			FamilyName: family,
		}
	}

	if len(rec.Groups) > 0 {
		res.Groups = make([]UserGroupRef, len(rec.Groups))
		for i, g := range rec.Groups {
			res.Groups[i] = UserGroupRef{
				Value:   g.ID,
				Ref:     origin + "/scim/v2/Groups/" + g.ID,
				Display: g.Name,
				Type:    "direct",
			}
		}
	}
	return res
}

func groupResourceToInput(req GroupResource) GroupInput {
	memberIDs := make([]string, 0, len(req.Members))
	for _, m := range req.Members {
		memberIDs = append(memberIDs, m.Value)
	}
	return GroupInput{
		DisplayName: req.DisplayName,
		ExternalID:  trimOptStr(req.ExternalID),
		MemberIDs:   memberIDs,
	}
}

func groupRecordToResource(rec GroupRecord, origin string) GroupResource {
	members := make([]GroupMember, len(rec.Members))
	for i, m := range rec.Members {
		members[i] = GroupMember{
			Value:   m.UserID,
			Ref:     origin + "/scim/v2/Users/" + m.UserID,
			Display: m.Display,
			Type:    "User",
		}
	}
	res := GroupResource{
		Schemas:     []string{SchemaGroup},
		ID:          rec.ID,
		DisplayName: rec.DisplayName,
		Members:     members,
		Meta: &Meta{
			ResourceType: "Group",
			Created:      rec.CreatedAt.UTC().Format(time.RFC3339),
			LastModified: rec.UpdatedAt.UTC().Format(time.RFC3339),
			Location:     origin + "/scim/v2/Groups/" + rec.ID,
		},
	}
	if rec.ExternalID != nil {
		res.ExternalID = *rec.ExternalID
	}
	return res
}

func (h *Handler) originFor(r *http.Request) string {
	if h.publicOrigin != nil {
		if o := strings.TrimRight(strings.TrimSpace(h.publicOrigin()), "/"); o != "" {
			return o
		}
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		scheme = "https"
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		host = "localhost"
	}
	return scheme + "://" + host
}

func parsePagination(r *http.Request) (startIndex, count int, err error) {
	startIndex = 1
	count = defaultPageCount

	if raw := strings.TrimSpace(r.URL.Query().Get("startIndex")); raw != "" {
		v, perr := strconv.Atoi(raw)
		if perr != nil {
			return 0, 0, errInvalidValue("startIndex must be an integer")
		}
		if v < 1 {
			v = 1
		}
		startIndex = v
	}

	if raw := strings.TrimSpace(r.URL.Query().Get("count")); raw != "" {
		v, perr := strconv.Atoi(raw)
		if perr != nil {
			return 0, 0, errInvalidValue("count must be an integer")
		}
		if v < 0 {
			v = 0
		}
		if v > maxPageCount {
			v = maxPageCount
		}
		count = v
	}
	return startIndex, count, nil
}

func decodeSCIMBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return newSCIMError(http.StatusRequestEntityTooLarge, ErrorTypeInvalidSyntax, "request body exceeds maximum allowed size", ErrInvalidSyntax)
		}
		if errors.Is(err, io.EOF) {
			return errInvalidSyntax("request body must not be empty")
		}
		return errInvalidSyntax(fmt.Sprintf("invalid JSON request body: %v", err))
	}
	return nil
}

func (h *Handler) writeError(w http.ResponseWriter, err error) {
	var scimErr *Error
	if errors.As(err, &scimErr) {
		writeSCIMError(w, scimErr.Status, scimErr.SCIMType, scimErr.Detail)
		return
	}
	switch {
	case errors.Is(err, ErrNotFound):
		writeSCIMError(w, http.StatusNotFound, "", err.Error())
	case errors.Is(err, ErrConflict):
		writeSCIMError(w, http.StatusConflict, ErrorTypeUniqueness, err.Error())
	case errors.Is(err, ErrInvalidFilter):
		writeSCIMError(w, http.StatusBadRequest, ErrorTypeInvalidFilter, err.Error())
	case errors.Is(err, ErrInvalidValue):
		writeSCIMError(w, http.StatusBadRequest, ErrorTypeInvalidValue, err.Error())
	case errors.Is(err, ErrInvalidSyntax):
		writeSCIMError(w, http.StatusBadRequest, ErrorTypeInvalidSyntax, err.Error())
	case errors.Is(err, ErrInvalidPath):
		writeSCIMError(w, http.StatusBadRequest, ErrorTypeInvalidPath, err.Error())
	case errors.Is(err, ErrUnauthorized):
		writeSCIMError(w, http.StatusUnauthorized, "", err.Error())
	default:
		h.logger.Error("scim internal error", "error", err)
		writeSCIMError(w, http.StatusInternalServerError, "", "internal server error")
	}
}

func writeSCIMError(w http.ResponseWriter, status int, scimType, detail string) {
	writeSCIMJSON(w, status, NewErrorResponse(status, scimType, detail))
}

func writeSCIMJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", ContentType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
