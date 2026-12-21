package mcptools

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"guild.dev/server/pkg/libraries"
)

// LibraryRefPrompt describes a Library or LibraryDocument explicitly attached
// to a Turn via @-mention for prompt scoping.
type LibraryRefPrompt struct {
	Kind  string
	ID    string
	Label string
}

func isLibraryTool(name string) bool {
	return name == "library_list" ||
		name == "library_search" ||
		name == "library_read_document" ||
		name == "library_create_document" ||
		name == "library_update_document"
}

func libraryViewer(a *ActorIdentity) libraries.Viewer {
	return libraries.Viewer{
		OrgID:  a.OrgID,
		UserID: a.UserID,
		Email:  a.Email,
		Role:   a.Role,
	}
}

func libraryToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "library_list",
			Description: "List organization Libraries accessible to the active Member (id, name, description, auto_search, agent_writable, document_count, indexing_count).",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:        "library_search",
			Description: "Search documents across accessible organization Libraries using hybrid full-text, semantic vector, and reranked retrieval. Returns ranked excerpts with deduplicated parent-section context, document metadata, page numbers, and guild-doc:// citation links.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"query"},
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Search query across accessible Library documents.",
					},
					"library_ids": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional list of Library UUIDs to scope search results.",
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
			Name:        "library_read_document",
			Description: "Read the converted Markdown content (or a specific chunk slice) of an accessible Library document.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"document_id"},
				"properties": map[string]any{
					"document_id": map[string]any{
						"type":        "string",
						"description": "The LibraryDocument UUID.",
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
			Name:        "library_create_document",
			Description: "Create a new Markdown document inside a Library that has 'Allow agents to write' enabled and where the active Member holds edit access.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"library_id", "title", "content"},
				"properties": map[string]any{
					"library_id": map[string]any{
						"type":        "string",
						"description": "Target Library UUID (must have agent_writable=true and edit access).",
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
						"description": "Optional target folder UUID inside the Library.",
					},
					"note": map[string]any{
						"type":        "string",
						"description": "Optional version note (defaults to 'Created by agent').",
					},
				},
			},
		},
		{
			Name:        "library_update_document",
			Description: "Save a new immutable version of an existing Markdown document inside a Library that has 'Allow agents to write' enabled and where the active Member holds edit access.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"library_id", "document_id", "content"},
				"properties": map[string]any{
					"library_id": map[string]any{
						"type":        "string",
						"description": "Target Library UUID (must have agent_writable=true and edit access).",
					},
					"document_id": map[string]any{
						"type":        "string",
						"description": "Target Markdown LibraryDocument UUID.",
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
	}
}

type libraryListItem struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	AutoSearch    bool   `json:"auto_search"`
	AgentWritable bool   `json:"agent_writable"`
	DocumentCount int    `json:"document_count"`
	IndexingCount int    `json:"indexing_count"`
}

func (h *Handler) callLibraryList(ctx context.Context, actor *ActorIdentity) map[string]any {
	if h.deps.Libraries == nil {
		return toolError("libraries service is not configured")
	}
	rows, err := h.deps.Libraries.ListVisible(ctx, libraryViewer(actor))
	if err != nil {
		return toolError(err.Error())
	}
	items := make([]libraryListItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, libraryListItem{
			ID:            r.ID,
			Name:          r.Name,
			Description:   r.Description,
			AutoSearch:    r.AutoSearch,
			AgentWritable: r.AgentWritable,
			DocumentCount: r.DocumentCount,
			IndexingCount: r.IndexingCount,
		})
	}
	return toolJSON(map[string]any{"libraries": items})
}

const maxSearchParentContentChars = 4000

type librarySearchHitOut struct {
	DocumentID       string                `json:"document_id"`
	LibraryID        string                `json:"library_id"`
	LibraryName      string                `json:"library_name"`
	Title            string                `json:"title"`
	Filename         string                `json:"filename"`
	HeadingPath      string                `json:"heading_path"`
	PageNumber       *int                  `json:"page_number"`
	ChunkIndex       int                   `json:"chunk_index"`
	ParentIndex      *int                  `json:"parent_index,omitempty"`
	ParentContent    string                `json:"parent_content,omitempty"`
	ContextPrefix    string                `json:"context_prefix,omitempty"`
	BBoxes           []libraries.ChunkBBox `json:"bboxes,omitempty"`
	Snippet          string                `json:"snippet"`
	Content          string                `json:"content"`
	Score            float64               `json:"score"`
	RerankScore      *float64              `json:"rerank_score,omitempty"`
	MatchMode        string                `json:"match_mode"`
	CitationMarkdown string                `json:"citation_markdown"`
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

func (h *Handler) callLibrarySearch(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Libraries == nil {
		return toolError("libraries service is not configured")
	}
	query := strings.TrimSpace(strArg(args, "query"))
	if query == "" {
		return toolError("query is required")
	}
	libraryIDs, err := strSliceArg(args, "library_ids")
	if err != nil {
		return toolError("library_ids: " + err.Error())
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
	resp, err := h.deps.Libraries.Search(ctx, libraryViewer(actor), libraries.SearchRequest{
		Query:          query,
		LibraryIDs:     libraryIDs,
		DocumentIDs:    documentIDs,
		Limit:          limit,
		AutoSearchOnly: len(libraryIDs) == 0 && len(documentIDs) == 0,
	})
	if err != nil {
		return toolError(err.Error())
	}
	type parentKey struct {
		docID       string
		parentIndex int
	}
	seenParents := make(map[parentKey]bool, len(resp.Hits))
	hits := make([]librarySearchHitOut, 0, len(resp.Hits))
	for _, hit := range resp.Hits {
		out := librarySearchHitOut{
			DocumentID:       hit.DocumentID,
			LibraryID:        hit.LibraryID,
			LibraryName:      hit.LibraryName,
			Title:            hit.Title,
			Filename:         hit.Filename,
			HeadingPath:      hit.HeadingPath,
			PageNumber:       hit.PageNumber,
			ChunkIndex:       hit.ChunkIndex,
			ContextPrefix:    strings.TrimSpace(hit.ContextPrefix),
			Snippet:          hit.Snippet,
			Content:          hit.Content,
			Score:            hit.Score,
			RerankScore:      hit.RerankScore,
			MatchMode:        hit.MatchMode,
			CitationMarkdown: formatDocumentCitation(hit.Title, hit.DocumentID, hit.ChunkIndex, hit.PageNumber),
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

func (h *Handler) callLibraryReadDocument(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Libraries == nil {
		return toolError("libraries service is not configured")
	}
	docID := strings.TrimSpace(strArg(args, "document_id"))
	if docID == "" {
		return toolError("document_id is required")
	}
	startChunk := 0
	endChunk := 0
	if v, ok := int64Arg(args, "start_chunk"); ok && v >= 0 {
		startChunk = int(v)
	}
	if v, ok := int64Arg(args, "end_chunk"); ok && v >= 0 {
		endChunk = int(v)
	}
	maxChars := 16000
	if v, ok := int64Arg(args, "max_chars"); ok && v > 0 {
		maxChars = int(v)
		if maxChars > 40000 {
			maxChars = 40000
		}
	}
	viewer := libraryViewer(actor)
	res, err := h.deps.Libraries.ReadDocumentMarkdown(ctx, viewer.OrgID, viewer.UserID, viewer.IsAdmin(), docID, startChunk, endChunk, maxChars)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"document_id":       res.DocumentID,
		"library_id":        res.LibraryID,
		"library_name":      res.LibraryName,
		"title":             res.Title,
		"filename":          res.Filename,
		"version_num":       res.VersionNum,
		"total_chunks":      res.ChunkCount,
		"chunk_count":       res.ChunkCount,
		"page_count":        res.PageCount,
		"start_chunk":       res.StartChunk,
		"end_chunk":         res.EndChunk,
		"content":           res.Content,
		"truncated":         res.Truncated,
		"citation_markdown": formatDocumentCitation(res.Title, res.DocumentID, res.StartChunk, nil),
	})
}

const errLibraryReadOnlyForAgents = "library is read-only for agents; enable 'Allow agents to write' in library settings"

func (h *Handler) requireAgentWritableLibrary(ctx context.Context, viewer libraries.Viewer, libraryID string) (*libraries.LibrarySummary, string) {
	lib, err := h.deps.Libraries.GetSummary(ctx, viewer, libraryID)
	if err != nil {
		return nil, err.Error()
	}
	if !lib.AgentWritable {
		return nil, errLibraryReadOnlyForAgents
	}
	if !lib.CanEdit {
		return nil, "you do not have permission to edit this library"
	}
	return lib, ""
}

func (h *Handler) callLibraryCreateDocument(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Libraries == nil {
		return toolError("libraries service is not configured")
	}
	libraryID := strings.TrimSpace(strArg(args, "library_id"))
	if libraryID == "" {
		return toolError("library_id is required")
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

	viewer := libraryViewer(actor)
	lib, denyMsg := h.requireAgentWritableLibrary(ctx, viewer, libraryID)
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
	}

	doc, err := h.deps.Libraries.CreateMarkdownDocument(ctx, viewer, libraryID, libraries.CreateMarkdownInput{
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
		"library_id":        doc.LibraryID,
		"library_name":      lib.Name,
		"title":             doc.Title,
		"filename":          doc.Filename,
		"version_num":       doc.CurrentVersionNum,
		"status":            doc.Status,
		"citation_markdown": formatDocumentCitation(doc.Title, doc.ID, 0, nil),
	})
}

func (h *Handler) callLibraryUpdateDocument(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Libraries == nil {
		return toolError("libraries service is not configured")
	}
	libraryID := strings.TrimSpace(strArg(args, "library_id"))
	if libraryID == "" {
		return toolError("library_id is required")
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

	viewer := libraryViewer(actor)
	lib, denyMsg := h.requireAgentWritableLibrary(ctx, viewer, libraryID)
	if denyMsg != "" {
		return toolError(denyMsg)
	}

	newTitle := strings.TrimSpace(strArg(args, "title"))
	if newTitle != "" {
		detail, err := h.deps.Libraries.GetDocumentDetail(ctx, viewer, libraryID, docID)
		if err != nil {
			return toolError(err.Error())
		}
		if !detail.Document.IsMarkdown {
			return toolError("inline content editing is only supported for Markdown documents")
		}
		if newTitle != detail.Document.Title {
			if _, err := h.deps.Libraries.UpdateDocumentMeta(ctx, viewer, libraryID, docID, libraries.UpdateDocumentMetaInput{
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

	doc, err := h.deps.Libraries.SaveMarkdownContent(ctx, viewer, libraryID, docID, libraries.SaveMarkdownInput{
		Content:  content,
		Note:     note,
		Coalesce: false,
	})
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"document_id":       doc.ID,
		"library_id":        doc.LibraryID,
		"library_name":      lib.Name,
		"title":             doc.Title,
		"filename":          doc.Filename,
		"version_num":       doc.CurrentVersionNum,
		"status":            doc.Status,
		"citation_markdown": formatDocumentCitation(doc.Title, doc.ID, 0, nil),
	})
}

func formatDocumentCitation(title, docID string, chunkIndex int, pageNumber *int) string {
	label := strings.TrimSpace(strings.NewReplacer("[", "(", "]", ")", "\r", " ", "\n", " ").Replace(title))
	if label == "" {
		label = "Document"
	}
	uri := fmt.Sprintf("guild-doc://%s?chunk=%d", docID, chunkIndex)
	if pageNumber != nil && *pageNumber > 0 {
		uri = fmt.Sprintf("%s&page=%d", uri, *pageNumber)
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

// BuildLibrariesPromptSection builds a concise "## Organization Libraries (RAG)" prompt
// section listing accessible Libraries, highlighting Profile default libraries and
// turn-attached @-references, and stating inline citation rules.
func (h *Handler) BuildLibrariesPromptSection(
	ctx context.Context,
	actor *ActorIdentity,
	defaultLibraryIDs []string,
	refs []LibraryRefPrompt,
) string {
	if h == nil || h.deps.Libraries == nil || actor == nil || actor.DisableLibraryTools {
		return ""
	}
	libs, err := h.deps.Libraries.ListVisible(ctx, libraryViewer(actor))
	if err != nil {
		libs = nil
	}
	if len(libs) == 0 && len(refs) == 0 {
		return ""
	}

	defaultSet := make(map[string]bool, len(defaultLibraryIDs))
	for _, id := range defaultLibraryIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			defaultSet[trimmed] = true
		}
	}
	visibleByID := make(map[string]libraries.LibrarySummary, len(libs))
	var visibleDefaults []string
	for _, lib := range libs {
		visibleByID[lib.ID] = lib
		if defaultSet[lib.ID] {
			visibleDefaults = append(visibleDefaults, fmt.Sprintf("%s (`%s`)", sanitizePromptLine(lib.Name, 80), lib.ID))
		}
	}

	var b strings.Builder
	b.WriteString("## Organization Libraries (RAG)\n")
	b.WriteString("You can search and read organization knowledge libraries using `library_list`, `library_search`, and `library_read_document`.\n")

	if len(libs) > 0 {
		b.WriteString("\nAccessible libraries:\n")
		const maxListed = 25
		shown := min(len(libs), maxListed)
		for _, lib := range libs[:shown] {
			name := sanitizePromptLine(lib.Name, 80)
			desc := sanitizePromptLine(lib.Description, 120)
			var tags []string
			if defaultSet[lib.ID] {
				tags = append(tags, "[profile default]")
			}
			if !lib.AutoSearch {
				tags = append(tags, "(on-demand; pass library_ids to search)")
			}
			if lib.AgentWritable && lib.CanEdit {
				tags = append(tags, "(agent-writable)")
			}
			tag := ""
			if len(tags) > 0 {
				tag = " " + strings.Join(tags, " ")
			}
			docWord := "documents"
			if lib.DocumentCount == 1 {
				docWord = "document"
			}
			if desc != "" {
				fmt.Fprintf(&b, "- **%s** (`%s`, %d %s)%s — %s\n", name, lib.ID, lib.DocumentCount, docWord, tag, desc)
			} else {
				fmt.Fprintf(&b, "- **%s** (`%s`, %d %s)%s\n", name, lib.ID, lib.DocumentCount, docWord, tag)
			}
		}
		if len(libs) > maxListed {
			fmt.Fprintf(&b, "- … and %d more (call `library_list` to view all)\n", len(libs)-maxListed)
		}
	}

	if len(visibleDefaults) > 0 {
		fmt.Fprintf(&b, "\nProfile default libraries (prioritize searching these first unless the user asks for another scope): %s.\n", strings.Join(visibleDefaults, ", "))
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
			if kind == "library" {
				if lib, ok := visibleByID[id]; ok && label == "" {
					label = sanitizePromptLine(lib.Name, 80)
				}
				if label != "" {
					fmt.Fprintf(&b, "- Library: %s (`%s`) — scope `library_search` with `library_ids: [\"%s\"]`\n", label, id, id)
				} else {
					fmt.Fprintf(&b, "- Library: `%s` — scope `library_search` with `library_ids: [\"%s\"]`\n", id, id)
				}
			} else {
				if label != "" {
					fmt.Fprintf(&b, "- Document: %s (`%s`) — scope `library_search` with `document_ids: [\"%s\"]` or read with `library_read_document`\n", label, id, id)
				} else {
					fmt.Fprintf(&b, "- Document: `%s` — scope `library_search` with `document_ids: [\"%s\"]` or read with `library_read_document`\n", id, id)
				}
			}
		}
	}

	b.WriteString("\nCitation rule:\nWhen using information from a library document, cite it inline using a Markdown link in the exact format [Document Title](guild-doc://<document_id>?chunk=<chunk_index>&page=<page_number>) (omit page if 0).")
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
