package mcptools

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/spaces"
)

// SpaceRefPrompt describes a Space, Project workspace, or SpaceDocument explicitly
// attached to a Turn via @-mention for prompt and search scoping.
type SpaceRefPrompt struct {
	Kind                string
	ID                  string
	Label               string
	ProjectID           string
	ProjectName         string
	ProjectDescription  string
	ProjectInstructions string
	ProjectFolder       string
	ProjectMachineLabel string
	ProjectDocCount     int
	IsCurrentProject    bool
}

func isSpaceTool(name string) bool {
	return name == "spaces_list" ||
		name == "spaces_search" ||
		name == "space_list_documents" ||
		name == "space_read_document" ||
		name == "space_create_document" ||
		name == "space_update_document" ||
		name == "space_create" ||
		name == "project_link_space"
}

func spaceViewer(a *ActorIdentity) spaces.Viewer {
	return spaces.Viewer{
		OrgID:  a.OrgID,
		UserID: a.UserID,
		Email:  a.Email,
		Role:   a.Role,
	}
}

func spaceToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "spaces_list",
			Description: "List Spaces accessible to the active Member (including the active Project's workspace Space, if any) with metadata, search scope, editability, and document counts.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:        "spaces_search",
			Description: "Search documents across accessible Spaces and the active Project workspace using hybrid full-text, semantic vector, and reranked retrieval. Returns ranked excerpts with deduplicated parent-section context, document metadata, page numbers, and /spaces/<space_id>/doc/<document_id> citation links.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"query"},
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Search query across accessible Space and Project workspace documents.",
					},
					"space_id": map[string]any{
						"type":        "string",
						"description": "Optional single Space ID (standalone or Project Space) to search.",
					},
					"space_ids": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional list of Space UUIDs (standalone Spaces or Project workspace Spaces) to scope search results.",
					},
					"document_ids": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional list of Document UUIDs to scope search results.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum hits to return (1-20, default 8).",
					},
				},
			},
		},
		{
			Name:        "space_list_documents",
			Description: "Browse folders and documents inside a Space or Project workspace, optionally at a specific folder path.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"space_id"},
				"properties": map[string]any{
					"space_id": map[string]any{
						"type":        "string",
						"description": "Space UUID (standalone Space or Project workspace).",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Optional folder path within the Space, e.g. '' or '/' for root, 'app' or 'app/app2' for a subfolder.",
					},
				},
			},
		},
		{
			Name:        "space_read_document",
			Description: "Read the converted Markdown content (or a specific chunk slice) of an accessible Space or Project workspace document.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"document_id"},
				"properties": map[string]any{
					"document_id": map[string]any{
						"type":        "string",
						"description": "The SpaceDocument UUID.",
					},
					"start_chunk": map[string]any{
						"type":        "integer",
						"description": "Optional 0-based starting chunk index.",
					},
					"end_chunk": map[string]any{
						"type":        "integer",
						"description": "Optional 0-based ending chunk index (inclusive).",
					},
					"max_chars": map[string]any{
						"type":        "integer",
						"description": "Maximum characters to return (default 16000, max 40000).",
					},
				},
			},
		},
		{
			Name:        "space_create_document",
			Description: "Create a new Markdown document inside a writable Space or Project workspace (requires agent_writable=true and edit access for the active Member).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"space_id", "title", "content"},
				"properties": map[string]any{
					"space_id": map[string]any{
						"type":        "string",
						"description": "Target Space UUID (standalone Space or Project workspace Space with agent_writable=true and edit access).",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Document title.",
					},
					"content": map[string]any{
						"type":        "string",
						"description": "Full Markdown document body.",
					},
					"filename": map[string]any{
						"type":        "string",
						"description": "Optional Markdown filename (defaults to '<title>.md').",
					},
					"folder_id": map[string]any{
						"type":        "string",
						"description": "Optional target folder UUID inside the Space.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Optional folder path inside the Space (e.g. 'specs/v2'); created automatically when folder_id is omitted.",
					},
					"note": map[string]any{
						"type":        "string",
						"description": "Optional version note (defaults to 'Created by agent').",
					},
				},
			},
		},
		{
			Name:        "space_update_document",
			Description: "Save a new immutable version of an existing Markdown document inside a writable Space or Project workspace (requires agent_writable=true and edit access for the active Member).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"space_id", "document_id", "content"},
				"properties": map[string]any{
					"space_id": map[string]any{
						"type":        "string",
						"description": "Target Space UUID (standalone Space or Project workspace Space with agent_writable=true and edit access).",
					},
					"document_id": map[string]any{
						"type":        "string",
						"description": "Target Markdown SpaceDocument UUID.",
					},
					"content": map[string]any{
						"type":        "string",
						"description": "Updated full Markdown document body.",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Optional updated document title.",
					},
					"note": map[string]any{
						"type":        "string",
						"description": "Optional version note (defaults to 'Updated by agent').",
					},
				},
			},
		},
		{
			Name:        "space_create",
			Description: "Create a new standalone Space (always requires member approval). When called inside a Project, links the new Space to the current Project by default unless link_to_project is false.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"name"},
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Display name for the new Space.",
					},
					"description": map[string]any{
						"type":        "string",
						"description": "Optional short description of what belongs in the Space.",
					},
					"link_to_project": map[string]any{
						"type":        "boolean",
						"description": "When inside a Project, link the newly created Space to that Project (defaults to true).",
					},
				},
			},
		},
		{
			Name:        "project_link_space",
			Description: "Link an existing accessible standalone Space to the current Project (always requires member approval). Linking does not widen the Space's sharing permissions.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"space_id"},
				"properties": map[string]any{
					"space_id": map[string]any{
						"type":        "string",
						"description": "UUID of the standalone Space to link to the current Project.",
					},
					"project_id": map[string]any{
						"type":        "string",
						"description": "Optional Project UUID (defaults to the active Thread's Project).",
					},
				},
			},
		},
	}
}

type spaceListItem struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Description     string `json:"description"`
	Kind            string `json:"kind"`
	AutoSearch      bool   `json:"auto_search"`
	AgentWritable   bool   `json:"agent_writable"`
	LinkedToProject bool   `json:"linked_to_project,omitempty"`
	DocumentCount   int    `json:"document_count"`
	IndexingCount   int    `json:"indexing_count"`
}

func toSpaceListItem(r spaces.SpaceSummary) spaceListItem {
	return spaceListItem{
		ID:            r.ID,
		Name:          r.Name,
		Description:   r.Description,
		Kind:          r.Kind,
		AutoSearch:    r.AutoSearch,
		AgentWritable: r.AgentWritable,
		DocumentCount: r.DocumentCount,
		IndexingCount: r.IndexingCount,
	}
}

func (h *Handler) linkedProjectSpaceIDs(ctx context.Context, actor *ActorIdentity) map[string]bool {
	out := make(map[string]bool)
	if h == nil || h.deps.Projects == nil || actor == nil || !crypto.IsUUID(strings.TrimSpace(actor.ProjectID)) {
		return out
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	linked, err := h.deps.Projects.ListLinkedSpaces(ctx, actor.OrgID, strings.TrimSpace(actor.ProjectID), actor.UserID, isAdmin)
	if err != nil {
		return out
	}
	for _, ls := range linked {
		out[ls.SpaceID] = true
	}
	return out
}

func (h *Handler) callSpaceList(ctx context.Context, actor *ActorIdentity) map[string]any {
	if h.deps.Spaces == nil {
		return toolError("spaces service is not configured")
	}
	viewer := spaceViewer(actor)
	rows, err := h.deps.Spaces.ListVisible(ctx, viewer)
	if err != nil {
		return toolError(err.Error())
	}
	linkedIDs := h.linkedProjectSpaceIDs(ctx, actor)
	items := make([]spaceListItem, 0, len(rows)+1)
	seen := make(map[string]struct{}, len(rows)+1)

	if projSpaceID := strings.TrimSpace(actor.ProjectSpaceID); crypto.IsUUID(projSpaceID) {
		if projSpace, perr := h.deps.Spaces.GetSummary(ctx, viewer, projSpaceID); perr == nil && projSpace != nil {
			item := toSpaceListItem(*projSpace)
			item.LinkedToProject = true
			items = append(items, item)
			seen[projSpace.ID] = struct{}{}
		}
	}
	for _, r := range rows {
		if _, dup := seen[r.ID]; dup {
			continue
		}
		seen[r.ID] = struct{}{}
		item := toSpaceListItem(r)
		if linkedIDs[r.ID] {
			item.LinkedToProject = true
		}
		items = append(items, item)
	}
	return toolJSON(map[string]any{"spaces": items})
}

type spaceListFolderOut struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
}

type spaceListDocumentOut struct {
	ID         string  `json:"id"`
	Title      string  `json:"title"`
	Filename   string  `json:"filename"`
	FolderID   *string `json:"folder_id"`
	Path       string  `json:"path"`
	URL        string  `json:"url"`
	IsMarkdown bool    `json:"is_markdown"`
	Status     string  `json:"status"`
	ChunkCount int     `json:"chunk_count"`
	PageCount  int     `json:"page_count"`
	UpdatedAt  string  `json:"updated_at"`
}

func parseSpaceFolderPath(raw string) ([]string, string, error) {
	norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	norm = strings.Trim(norm, "/")
	if norm == "" {
		return nil, "", nil
	}
	parts := strings.Split(norm, "/")
	segs := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return nil, "", fmt.Errorf("path must not contain '..'")
		}
		if len([]rune(p)) > spaces.MaxFolderName {
			return nil, "", fmt.Errorf("folder name in path is too long")
		}
		segs = append(segs, p)
	}
	return segs, strings.Join(segs, "/"), nil
}

func (h *Handler) callSpaceListDocuments(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Spaces == nil {
		return toolError("spaces service is not configured")
	}
	spaceID := strings.TrimSpace(strArg(args, "space_id"))
	if spaceID == "" {
		return toolError("space_id is required")
	}
	_, reqPath, err := parseSpaceFolderPath(strArg(args, "path"))
	if err != nil {
		return toolError("path: " + err.Error())
	}

	detail, err := h.deps.Spaces.GetDetail(ctx, spaceViewer(actor), spaceID)
	if err != nil {
		return toolError(err.Error())
	}

	folderByID := make(map[string]spaces.SpaceFolder, len(detail.Folders))
	for _, f := range detail.Folders {
		folderByID[f.ID] = f
	}
	folderPathByID := make(map[string]string, len(detail.Folders))
	var resolveFolderPath func(id string, visiting map[string]bool) string
	resolveFolderPath = func(id string, visiting map[string]bool) string {
		if p, ok := folderPathByID[id]; ok {
			return p
		}
		f, ok := folderByID[id]
		if !ok {
			return ""
		}
		name := strings.TrimSpace(f.Name)
		if f.ParentID == nil || strings.TrimSpace(*f.ParentID) == "" || visiting[id] {
			folderPathByID[id] = name
			return name
		}
		parentID := strings.TrimSpace(*f.ParentID)
		visiting[id] = true
		parentPath := resolveFolderPath(parentID, visiting)
		delete(visiting, id)
		if parentPath == "" {
			folderPathByID[id] = name
		} else {
			folderPathByID[id] = parentPath + "/" + name
		}
		return folderPathByID[id]
	}
	for _, f := range detail.Folders {
		resolveFolderPath(f.ID, make(map[string]bool))
	}

	targetFolderID := ""
	resolvedPath := ""
	if reqPath != "" {
		var foldMatchID, foldMatchPath string
		for _, f := range detail.Folders {
			p := folderPathByID[f.ID]
			if p == reqPath {
				targetFolderID = f.ID
				resolvedPath = p
				break
			}
			if foldMatchID == "" && strings.EqualFold(p, reqPath) {
				foldMatchID = f.ID
				foldMatchPath = p
			}
		}
		if targetFolderID == "" && foldMatchID != "" {
			targetFolderID = foldMatchID
			resolvedPath = foldMatchPath
		}
		if targetFolderID == "" {
			available := make([]string, 0, len(folderPathByID))
			for _, p := range folderPathByID {
				if p != "" {
					available = append(available, p)
				}
			}
			sort.Strings(available)
			if len(available) == 0 {
				return toolError(fmt.Sprintf("folder path %q not found in space %q; this space has no folders (use path=\"\" for root)", reqPath, detail.Space.Name))
			}
			return toolError(fmt.Sprintf("folder path %q not found in space %q; available folder paths: %s", reqPath, detail.Space.Name, strings.Join(available, ", ")))
		}
	}

	foldersOut := make([]spaceListFolderOut, 0)
	for _, f := range detail.Folders {
		parentID := ""
		if f.ParentID != nil {
			parentID = strings.TrimSpace(*f.ParentID)
		}
		if parentID != targetFolderID {
			continue
		}
		foldersOut = append(foldersOut, spaceListFolderOut{
			ID:   f.ID,
			Name: f.Name,
			Path: folderPathByID[f.ID],
		})
	}

	docsOut := make([]spaceListDocumentOut, 0)
	for _, doc := range detail.Documents {
		docFolderID := ""
		if doc.FolderID != nil {
			docFolderID = strings.TrimSpace(*doc.FolderID)
		}
		if docFolderID != targetFolderID {
			continue
		}
		docName := strings.TrimSpace(doc.Filename)
		if docName == "" {
			docName = doc.Title
		}
		docPath := docName
		if resolvedPath != "" {
			docPath = resolvedPath + "/" + docName
		}
		docsOut = append(docsOut, spaceListDocumentOut{
			ID:         doc.ID,
			Title:      doc.Title,
			Filename:   doc.Filename,
			FolderID:   doc.FolderID,
			Path:       docPath,
			URL:        spaceDocumentURL(detail.Space.ID, doc.ID),
			IsMarkdown: doc.IsMarkdown,
			Status:     string(doc.Status),
			ChunkCount: doc.ChunkCount,
			PageCount:  doc.PageCount,
			UpdatedAt:  doc.UpdatedAt,
		})
	}

	out := map[string]any{
		"space_id":   detail.Space.ID,
		"space_name": detail.Space.Name,
		"kind":       detail.Space.Kind,
		"path":       resolvedPath,
		"folders":    foldersOut,
		"documents":  docsOut,
	}
	if targetFolderID == "" {
		out["total_documents"] = len(detail.Documents)
	}
	return toolJSON(out)
}

const maxSearchParentContentChars = 4000

type spaceSearchHitOut struct {
	DocumentID       string             `json:"document_id"`
	SpaceID          string             `json:"space_id"`
	SpaceName        string             `json:"space_name"`
	Title            string             `json:"title"`
	Filename         string             `json:"filename"`
	URL              string             `json:"url"`
	HeadingPath      string             `json:"heading_path"`
	PageNumber       *int               `json:"page_number"`
	ChunkIndex       int                `json:"chunk_index"`
	ParentIndex      *int               `json:"parent_index,omitempty"`
	ParentContent    string             `json:"parent_content,omitempty"`
	ContextPrefix    string             `json:"context_prefix,omitempty"`
	BBoxes           []spaces.ChunkBBox `json:"bboxes,omitempty"`
	Snippet          string             `json:"snippet"`
	Content          string             `json:"content"`
	Score            float64            `json:"score"`
	RerankScore      *float64           `json:"rerank_score,omitempty"`
	MatchMode        string             `json:"match_mode"`
	CitationMarkdown string             `json:"citation_markdown"`
}

func trimParentContent(s string, maxChars int) string {
	s = strings.TrimSpace(s)
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	limit := maxChars - len("…")
	if limit <= 0 {
		return ""
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut]) + "…"
}

func (h *Handler) callSpaceSearch(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Spaces == nil {
		return toolError("spaces service is not configured")
	}
	query := strings.TrimSpace(strArg(args, "query"))
	if query == "" {
		return toolError("query is required")
	}
	spaceIDs, err := strSliceArg(args, "space_ids")
	if err != nil {
		return toolError("space_ids: " + err.Error())
	}
	if singleSpaceID := strings.TrimSpace(strArg(args, "space_id")); singleSpaceID != "" {
		seen := make(map[string]struct{}, len(spaceIDs)+1)
		dedup := make([]string, 0, len(spaceIDs)+1)
		for _, id := range spaceIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			dedup = append(dedup, id)
		}
		if _, dup := seen[singleSpaceID]; !dup {
			dedup = append(dedup, singleSpaceID)
		}
		spaceIDs = dedup
	}
	documentIDs, err := strSliceArg(args, "document_ids")
	if err != nil {
		return toolError("document_ids: " + err.Error())
	}
	limit := 8
	if v, ok := int64Arg(args, "limit"); ok {
		if v <= 0 {
			limit = 8
		} else if v > 20 {
			limit = 20
		} else {
			limit = int(v)
		}
	}

	req := spaces.SearchRequest{
		Query:       query,
		SpaceIDs:    spaceIDs,
		DocumentIDs: documentIDs,
		Limit:       limit,
	}
	if len(spaceIDs) == 0 && len(documentIDs) == 0 {
		req.AutoSearchOnly = true
		if projSpaceID := strings.TrimSpace(actor.ProjectSpaceID); crypto.IsUUID(projSpaceID) {
			req.ProjectSpaceID = projSpaceID
		}
		seen := make(map[string]struct{}, len(actor.SpaceRefs)+4)
		for id := range h.linkedProjectSpaceIDs(ctx, actor) {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			req.IncludeSpaceIDs = append(req.IncludeSpaceIDs, id)
		}
		if len(actor.SpaceRefs) > 0 {
			for _, ref := range actor.SpaceRefs {
				if strings.ToLower(strings.TrimSpace(ref.Kind)) != "space" {
					continue
				}
				id := strings.TrimSpace(ref.ID)
				if !crypto.IsUUID(id) {
					continue
				}
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
				req.IncludeSpaceIDs = append(req.IncludeSpaceIDs, id)
			}
		}
	}

	resp, err := h.deps.Spaces.Search(ctx, spaceViewer(actor), req)
	if err != nil {
		return toolError(err.Error())
	}
	type parentKey struct {
		docID       string
		parentIndex int
	}
	seenParents := make(map[parentKey]bool, len(resp.Hits))
	hits := make([]spaceSearchHitOut, 0, len(resp.Hits))
	for _, hit := range resp.Hits {
		out := spaceSearchHitOut{
			DocumentID:       hit.DocumentID,
			SpaceID:          hit.SpaceID,
			SpaceName:        hit.SpaceName,
			Title:            hit.Title,
			Filename:         hit.Filename,
			URL:              spaceDocumentURL(hit.SpaceID, hit.DocumentID),
			HeadingPath:      hit.HeadingPath,
			PageNumber:       hit.PageNumber,
			ChunkIndex:       hit.ChunkIndex,
			ContextPrefix:    strings.TrimSpace(hit.ContextPrefix),
			Snippet:          hit.Snippet,
			Content:          hit.Content,
			Score:            hit.Score,
			RerankScore:      hit.RerankScore,
			MatchMode:        hit.MatchMode,
			CitationMarkdown: formatDocumentCitation(hit.Title, hit.SpaceID, hit.DocumentID, &hit.ChunkIndex, hit.PageNumber),
		}
		if len(hit.BBoxes) > 0 {
			out.BBoxes = hit.BBoxes
		}
		if hit.ParentIndex >= 0 {
			pi := hit.ParentIndex
			out.ParentIndex = &pi
			if strings.TrimSpace(hit.ParentContent) != "" {
				pk := parentKey{docID: hit.DocumentID, parentIndex: hit.ParentIndex}
				if !seenParents[pk] {
					seenParents[pk] = true
					out.ParentContent = trimParentContent(hit.ParentContent, maxSearchParentContentChars)
				}
			}
		}
		hits = append(hits, out)
	}
	return toolJSON(map[string]any{
		"query": resp.Query,
		"mode":  resp.Mode,
		"total": resp.Total,
		"hits":  hits,
	})
}

func (h *Handler) callSpaceReadDocument(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Spaces == nil {
		return toolError("spaces service is not configured")
	}
	docID := strings.TrimSpace(strArg(args, "document_id"))
	if docID == "" {
		return toolError("document_id is required")
	}
	var startChunk, endChunk *int
	if v, ok := int64Arg(args, "start_chunk"); ok {
		if v < 0 {
			return toolError("start_chunk must be >= 0")
		}
		iv := int(v)
		startChunk = &iv
	}
	if v, ok := int64Arg(args, "end_chunk"); ok {
		if v < 0 {
			return toolError("end_chunk must be >= 0")
		}
		iv := int(v)
		endChunk = &iv
	}
	maxChars := 16000
	if v, ok := int64Arg(args, "max_chars"); ok && v > 0 {
		maxChars = int(v)
		if maxChars > 40000 {
			maxChars = 40000
		}
	}
	viewer := spaceViewer(actor)
	res, err := h.deps.Spaces.ReadDocumentMarkdown(ctx, viewer.OrgID, viewer.UserID, viewer.IsAdmin(), docID, startChunk, endChunk, maxChars)
	if err != nil {
		return toolError(err.Error())
	}
	var citedChunk *int
	if startChunk != nil || endChunk != nil {
		sc := res.StartChunk
		citedChunk = &sc
	}
	return toolJSON(map[string]any{
		"document_id":       res.DocumentID,
		"space_id":          res.SpaceID,
		"space_name":        res.SpaceName,
		"title":             res.Title,
		"filename":          res.Filename,
		"url":               spaceDocumentURL(res.SpaceID, res.DocumentID),
		"version_num":       res.VersionNum,
		"total_chunks":      res.ChunkCount,
		"chunk_count":       res.ChunkCount,
		"page_count":        res.PageCount,
		"start_chunk":       res.StartChunk,
		"end_chunk":         res.EndChunk,
		"content":           res.Content,
		"truncated":         res.Truncated,
		"citation_markdown": formatDocumentCitation(res.Title, res.SpaceID, res.DocumentID, citedChunk, nil),
	})
}

const errSpaceReadOnlyForAgents = "space is read-only for agents; enable 'Allow agents to write' in space settings"

func (h *Handler) requireAgentWritableSpace(ctx context.Context, viewer spaces.Viewer, spaceID string) (*spaces.SpaceSummary, string) {
	sp, err := h.deps.Spaces.GetSummary(ctx, viewer, spaceID)
	if err != nil {
		return nil, err.Error()
	}
	if !sp.AgentWritable {
		return nil, errSpaceReadOnlyForAgents
	}
	if !sp.CanEdit {
		return nil, "you do not have permission to edit this space"
	}
	return sp, ""
}

func (h *Handler) callSpaceCreateDocument(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Spaces == nil {
		return toolError("spaces service is not configured")
	}
	spaceID := strings.TrimSpace(strArg(args, "space_id"))
	if spaceID == "" {
		return toolError("space_id is required")
	}
	title := strings.TrimSpace(strArg(args, "title"))
	if title == "" {
		return toolError("title is required")
	}
	rawContent, hasContent := args["content"]
	content, ok := rawContent.(string)
	if !hasContent || !ok {
		return toolError("content is required")
	}

	viewer := spaceViewer(actor)
	sp, denyMsg := h.requireAgentWritableSpace(ctx, viewer, spaceID)
	if denyMsg != "" {
		return toolError(denyMsg)
	}

	note := strings.TrimSpace(strArg(args, "note"))
	if note == "" {
		note = "Created by agent"
	}
	var folderID *string
	if rawFolder := strings.TrimSpace(strArg(args, "folder_id")); rawFolder != "" {
		folderID = &rawFolder
	} else if rawPath := strings.TrimSpace(strArg(args, "path")); rawPath != "" {
		segs, _, err := parseSpaceFolderPath(rawPath)
		if err != nil {
			return toolError("path: " + err.Error())
		}
		if len(segs) > 0 {
			ensuredID, err := h.deps.Spaces.EnsureFolderPath(ctx, viewer.OrgID, spaceID, viewer.UserID, nil, segs)
			if err != nil {
				return toolError(err.Error())
			}
			folderID = ensuredID
		}
	}

	doc, err := h.deps.Spaces.CreateMarkdownDocument(ctx, viewer, spaceID, spaces.CreateMarkdownInput{
		FolderID: folderID,
		Title:    title,
		Filename: strings.TrimSpace(strArg(args, "filename")),
		Content:  content,
		Note:     note,
	})
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"document_id":       doc.ID,
		"space_id":          doc.SpaceID,
		"space_name":        sp.Name,
		"folder_id":         doc.FolderID,
		"title":             doc.Title,
		"filename":          doc.Filename,
		"url":               spaceDocumentURL(doc.SpaceID, doc.ID),
		"version_num":       doc.CurrentVersionNum,
		"status":            doc.Status,
		"citation_markdown": formatDocumentCitation(doc.Title, doc.SpaceID, doc.ID, nil, nil),
	})
}

func (h *Handler) callSpaceUpdateDocument(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Spaces == nil {
		return toolError("spaces service is not configured")
	}
	spaceID := strings.TrimSpace(strArg(args, "space_id"))
	if spaceID == "" {
		return toolError("space_id is required")
	}
	docID := strings.TrimSpace(strArg(args, "document_id"))
	if docID == "" {
		return toolError("document_id is required")
	}
	rawContent, hasContent := args["content"]
	content, ok := rawContent.(string)
	if !hasContent || !ok {
		return toolError("content is required")
	}

	viewer := spaceViewer(actor)
	sp, denyMsg := h.requireAgentWritableSpace(ctx, viewer, spaceID)
	if denyMsg != "" {
		return toolError(denyMsg)
	}

	newTitle := strings.TrimSpace(strArg(args, "title"))
	if newTitle != "" {
		detail, err := h.deps.Spaces.GetDocumentDetail(ctx, viewer, spaceID, docID)
		if err != nil {
			return toolError(err.Error())
		}
		if !detail.Document.IsMarkdown {
			return toolError("inline content editing is only supported for Markdown documents")
		}
		if newTitle != detail.Document.Title {
			if _, err := h.deps.Spaces.UpdateDocumentMeta(ctx, viewer, spaceID, docID, spaces.UpdateDocumentMetaInput{
				Title: &newTitle,
			}); err != nil {
				return toolError(err.Error())
			}
		}
	}

	note := strings.TrimSpace(strArg(args, "note"))
	if note == "" {
		note = "Updated by agent"
	}

	doc, err := h.deps.Spaces.SaveMarkdownContent(ctx, viewer, spaceID, docID, spaces.SaveMarkdownInput{
		Content:  content,
		Note:     note,
		Coalesce: false,
	})
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"document_id":       doc.ID,
		"space_id":          doc.SpaceID,
		"space_name":        sp.Name,
		"title":             doc.Title,
		"filename":          doc.Filename,
		"url":               spaceDocumentURL(doc.SpaceID, doc.ID),
		"version_num":       doc.CurrentVersionNum,
		"status":            doc.Status,
		"citation_markdown": formatDocumentCitation(doc.Title, doc.SpaceID, doc.ID, nil, nil),
	})
}

func (h *Handler) callSpaceCreate(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Spaces == nil {
		return toolError("spaces service is not configured")
	}
	name := strings.TrimSpace(strArg(args, "name"))
	if name == "" {
		return toolError("name is required")
	}
	description := strings.TrimSpace(strArg(args, "description"))
	viewer := spaceViewer(actor)

	created, err := h.deps.Spaces.CreateSpace(ctx, viewer, name, description, spaces.VisibilityPrivate)
	if err != nil {
		return toolError(err.Error())
	}
	// Enable agent_writable on a Space explicitly approved for agent creation so
	// the agent can immediately author documents inside it.
	writable := true
	if updated, uerr := h.deps.Spaces.UpdateSpace(ctx, viewer, created.ID, spaces.UpdateSpaceInput{
		AgentWritable: &writable,
	}); uerr == nil && updated != nil {
		created = updated
	}

	linkToProject := true
	if raw, ok := args["link_to_project"].(bool); ok {
		linkToProject = raw
	}
	var linkedProjectID string
	if linkToProject && h.deps.Projects != nil && crypto.IsUUID(strings.TrimSpace(actor.ProjectID)) {
		pid := strings.TrimSpace(actor.ProjectID)
		if _, lerr := h.deps.Projects.LinkSpace(ctx, actor.OrgID, pid, created.ID, actor.UserID, viewer.IsAdmin()); lerr == nil {
			linkedProjectID = pid
		}
	}

	out := map[string]any{
		"space_id":       created.ID,
		"name":           created.Name,
		"description":    created.Description,
		"visibility":     created.Visibility,
		"agent_writable": created.AgentWritable,
		"url":            fmt.Sprintf("/spaces/%s", created.ID),
	}
	if linkedProjectID != "" {
		out["linked_project_id"] = linkedProjectID
	}
	return toolJSON(out)
}

func (h *Handler) callProjectLinkSpace(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Projects == nil {
		return toolError("projects store is not configured")
	}
	spaceID := strings.TrimSpace(strArg(args, "space_id"))
	if !crypto.IsUUID(spaceID) {
		return toolError("valid space_id is required")
	}
	projectID := strings.TrimSpace(strArg(args, "project_id"))
	if projectID == "" {
		projectID = strings.TrimSpace(actor.ProjectID)
	}
	if !crypto.IsUUID(projectID) {
		return toolError("no active Project to link this Space to; pass project_id or run inside a Project thread")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	linked, err := h.deps.Projects.LinkSpace(ctx, actor.OrgID, projectID, spaceID, actor.UserID, isAdmin)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"project_id":            projectID,
		"space_id":              linked.SpaceID,
		"name":                  linked.Name,
		"visibility":            linked.Visibility,
		"can_edit":              linked.CanEdit,
		"agent_writable":        linked.AgentWritable,
		"missing_members_count": linked.MissingMembersCount,
		"missing_org_wide":      linked.MissingOrgWide,
		"url":                   fmt.Sprintf("/spaces/%s", linked.SpaceID),
	})
}

func spaceDocumentURL(spaceID, docID string) string {
	return fmt.Sprintf("/spaces/%s/doc/%s", spaceID, docID)
}

func formatDocumentCitation(title, spaceID, docID string, chunkIndex *int, pageNumber *int) string {
	label := strings.TrimSpace(strings.NewReplacer("[", "(", "]", ")", "\r", " ", "\n", " ").Replace(title))
	if label == "" {
		label = "Document"
	}
	uri := spaceDocumentURL(spaceID, docID)
	var params []string
	if chunkIndex != nil && *chunkIndex >= 0 {
		params = append(params, fmt.Sprintf("chunk=%d", *chunkIndex))
	}
	if pageNumber != nil && *pageNumber > 0 {
		params = append(params, fmt.Sprintf("page=%d", *pageNumber))
	}
	if len(params) > 0 {
		uri = uri + "?" + strings.Join(params, "&")
	}
	return fmt.Sprintf("[%s](%s)", label, uri)
}

func strSliceArg(args map[string]any, key string) ([]string, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return nil, nil
	}
	switch typed := raw.(type) {
	case []string:
		out := make([]string, 0, len(typed))
		for _, s := range typed {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out, nil
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("must be an array of strings")
			}
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("must be an array of strings")
	}
}

// BuildSpacesPromptSection builds a concise "## Spaces & Project Workspace" prompt
// section listing the bound Project's workspace Space (if any), accessible standalone Spaces,
// Profile default Spaces, turn-attached @-references, and inline citation/write rules.
func (h *Handler) BuildSpacesPromptSection(
	ctx context.Context,
	actor *ActorIdentity,
	defaultSpaceIDs []string,
	refs []SpaceRefPrompt,
) string {
	if h == nil || h.deps.Spaces == nil || actor == nil || actor.DisableSpaceTools {
		return ""
	}
	if len(refs) == 0 && len(actor.SpaceRefs) > 0 {
		refs = actor.SpaceRefs
	}
	viewer := spaceViewer(actor)
	standaloneSpaces, err := h.deps.Spaces.ListVisible(ctx, viewer)
	if err != nil {
		standaloneSpaces = nil
	}

	var projSpace *spaces.SpaceSummary
	if projSpaceID := strings.TrimSpace(actor.ProjectSpaceID); crypto.IsUUID(projSpaceID) {
		if ps, perr := h.deps.Spaces.GetSummary(ctx, viewer, projSpaceID); perr == nil && ps != nil {
			projSpace = ps
		}
	}

	linkedSpaceIDs := h.linkedProjectSpaceIDs(ctx, actor)
	var linkedSpaces []spaces.SpaceSummary
	var otherStandalone []spaces.SpaceSummary
	for _, sp := range standaloneSpaces {
		if linkedSpaceIDs[sp.ID] {
			linkedSpaces = append(linkedSpaces, sp)
		} else {
			otherStandalone = append(otherStandalone, sp)
		}
	}

	if projSpace == nil && len(standaloneSpaces) == 0 && len(refs) == 0 {
		return ""
	}

	defaultSet := make(map[string]bool, len(defaultSpaceIDs))
	for _, id := range defaultSpaceIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			defaultSet[trimmed] = true
		}
	}
	visibleByID := make(map[string]spaces.SpaceSummary, len(standaloneSpaces)+1)
	if projSpace != nil {
		visibleByID[projSpace.ID] = *projSpace
	}
	var visibleDefaults []string
	for _, sp := range standaloneSpaces {
		visibleByID[sp.ID] = sp
		if defaultSet[sp.ID] {
			visibleDefaults = append(visibleDefaults, fmt.Sprintf("%s (`%s`)", sanitizePromptLine(sp.Name, 80), sp.ID))
		}
	}

	var b strings.Builder
	b.WriteString("## Spaces & Project Workspace\n")
	b.WriteString("You can browse, search, read, and (where editable) author Markdown documents across Spaces and Project workspaces using `spaces_list`, `spaces_search`, `space_list_documents`, `space_read_document`, `space_create_document`, and `space_update_document`.\n")
	b.WriteString("Use `space_list_documents(space_id)` (with optional `path`) to browse folders and documents in a Space or Project workspace instead of guessing search queries or running shell `ls` on `/data/workspace`.\n")
	if crypto.IsUUID(strings.TrimSpace(actor.ProjectID)) {
		b.WriteString("Inside a Project, you may read and search any accessible Space freely. Prefer authoring new documents in a Space linked to this Project; if you want to write to an unlinked Space, call `project_link_space(space_id)` first to ask the member to link it, or call `space_create(name, description)` to create and link a new Space (both require member approval).\n")
	} else {
		b.WriteString("You can create a new standalone Space with `space_create(name, description)` (requires member approval).\n")
	}

	if len(linkedSpaces) > 0 {
		b.WriteString("\nLinked Spaces for this Project (included automatically in unscoped `spaces_search`):\n")
		for _, sp := range linkedSpaces {
			name := sanitizePromptLine(sp.Name, 80)
			desc := sanitizePromptLine(sp.Description, 120)
			writableTag := "(read-only)"
			if sp.AgentWritable && sp.CanEdit {
				writableTag = "(editable)"
			}
			docWord := "documents"
			if sp.DocumentCount == 1 {
				docWord = "document"
			}
			if desc != "" {
				fmt.Fprintf(&b, "- **%s** (`%s`, %d %s) [linked to project] %s — %s\n", name, sp.ID, sp.DocumentCount, docWord, writableTag, desc)
			} else {
				fmt.Fprintf(&b, "- **%s** (`%s`, %d %s) [linked to project] %s\n", name, sp.ID, sp.DocumentCount, docWord, writableTag)
			}
		}
	}

	if projSpace != nil {
		name := sanitizePromptLine(projSpace.Name, 80)
		docWord := "documents"
		if projSpace.DocumentCount == 1 {
			docWord = "document"
		}
		writableTag := "(read-only)"
		if projSpace.AgentWritable && projSpace.CanEdit {
			writableTag = "(editable)"
		}
		b.WriteString("\nCurrent Project workspace Space:\n")
		fmt.Fprintf(&b, "- **%s** (`%s`, %d %s) [project workspace] %s — this Project's documents live in this Space; use `space_list_documents(space_id: \"%s\")` to browse them (not shell `ls` on `/data/workspace`), and unscoped `spaces_search` automatically includes this Space", name, projSpace.ID, projSpace.DocumentCount, docWord, writableTag, projSpace.ID)
		if projSpace.AgentWritable && projSpace.CanEdit {
			b.WriteString("; you may create or update Markdown documents here with `space_create_document` / `space_update_document`")
		}
		b.WriteString(".\n")
	}

	if len(otherStandalone) > 0 {
		b.WriteString("\nAccessible Spaces:\n")
		const maxListed = 25
		shown := min(len(otherStandalone), maxListed)
		for _, sp := range otherStandalone[:shown] {
			name := sanitizePromptLine(sp.Name, 80)
			desc := sanitizePromptLine(sp.Description, 120)
			var tags []string
			if defaultSet[sp.ID] {
				tags = append(tags, "[profile default]")
			}
			if !sp.AutoSearch {
				tags = append(tags, "(on-demand; pass space_ids to search)")
			}
			if sp.AgentWritable && sp.CanEdit {
				tags = append(tags, "(editable)")
			}
			tag := ""
			if len(tags) > 0 {
				tag = " " + strings.Join(tags, " ")
			}
			docWord := "documents"
			if sp.DocumentCount == 1 {
				docWord = "document"
			}
			if desc != "" {
				fmt.Fprintf(&b, "- **%s** (`%s`, %d %s)%s — %s\n", name, sp.ID, sp.DocumentCount, docWord, tag, desc)
			} else {
				fmt.Fprintf(&b, "- **%s** (`%s`, %d %s)%s\n", name, sp.ID, sp.DocumentCount, docWord, tag)
			}
		}
		if len(otherStandalone) > maxListed {
			fmt.Fprintf(&b, "- … and %d more (call `spaces_list` to view all)\n", len(otherStandalone)-maxListed)
		}
	}

	if len(visibleDefaults) > 0 {
		fmt.Fprintf(&b, "\nProfile default Spaces (prioritize searching these first unless the user asks for another scope): %s.\n", strings.Join(visibleDefaults, ", "))
	}

	if len(refs) > 0 {
		b.WriteString("\nAttached references for this turn (prioritize these when searching or reading):\n")
		for _, ref := range refs {
			kind := strings.ToLower(strings.TrimSpace(ref.Kind))
			id := strings.TrimSpace(ref.ID)
			if id == "" {
				continue
			}
			label := sanitizePromptLine(ref.Label, 120)
			if kind == "space" && strings.TrimSpace(ref.ProjectID) != "" {
				projName := sanitizePromptLine(ref.ProjectName, 80)
				if projName == "" {
					projName = label
				}
				if projName == "" {
					projName = id
				}
				docWord := "documents"
				if ref.ProjectDocCount == 1 {
					docWord = "document"
				}
				fmt.Fprintf(&b, "- Project: **%s** (project workspace Space `%s`, %d %s) — scope `spaces_search` with `space_ids: [\"%s\"]` or browse with `space_list_documents(space_id: \"%s\")`\n", projName, id, ref.ProjectDocCount, docWord, id, id)
				if desc := sanitizePromptLine(ref.ProjectDescription, 200); desc != "" {
					fmt.Fprintf(&b, "  - Description: %s\n", desc)
				}
				if instr := sanitizePromptLine(ref.ProjectInstructions, 400); instr != "" {
					fmt.Fprintf(&b, "  - Project instructions: %s\n", instr)
				}
				if folder := sanitizePromptLine(ref.ProjectFolder, 160); folder != "" {
					machine := sanitizePromptLine(ref.ProjectMachineLabel, 80)
					if machine != "" {
						fmt.Fprintf(&b, "  - Local folder: `%s` on `%s`", folder, machine)
					} else {
						fmt.Fprintf(&b, "  - Local folder: `%s`", folder)
					}
					if !ref.IsCurrentProject {
						b.WriteString(" (if this Machine is online and this folder is listed under Paired Machines & Approved Folders, you can inspect or run tools in it with `machine_list` / `machine_read` / `machine_exec` using its `root_id`; otherwise inspect its Project workspace documents)")
					}
					b.WriteString("\n")
				}
			} else if kind == "space" {
				if sp, ok := visibleByID[id]; ok && label == "" {
					label = sanitizePromptLine(sp.Name, 80)
				}
				if label != "" {
					fmt.Fprintf(&b, "- Space: %s (`%s`) — scope `spaces_search` with `space_ids: [\"%s\"]` or browse with `space_list_documents`\n", label, id, id)
				} else {
					fmt.Fprintf(&b, "- Space: `%s` — scope `spaces_search` with `space_ids: [\"%s\"]` or browse with `space_list_documents`\n", id, id)
				}
			} else {
				if label != "" {
					fmt.Fprintf(&b, "- Document: %s (`%s`) — scope `spaces_search` with `document_ids: [\"%s\"]` or read with `space_read_document`\n", label, id, id)
				} else {
					fmt.Fprintf(&b, "- Document: `%s` — scope `spaces_search` with `document_ids: [\"%s\"]` or read with `space_read_document`\n", id, id)
				}
			}
		}
	}

	b.WriteString("\nCitation & presentation rules:\n- When referencing a whole Space or Project workspace document (e.g. after listing, reading, creating, or updating it), link it as [Document Title](/spaces/<space_id>/doc/<document_id>) without a `chunk` parameter.\n- Only append `?chunk=<chunk_index>` (and `&page=<page_number>` when > 0) when citing a specific passage returned by `spaces_search` or a targeted chunk-range `space_read_document` call.\n- Refer to Spaces, Project workspaces, and documents by their display names in replies — keep raw IDs strictly inside tool calls and Markdown citation links.")
	return b.String()
}

func sanitizePromptLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if maxRunes > 0 && len(runes) > maxRunes {
		return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
	}
	return s
}
