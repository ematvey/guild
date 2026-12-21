package mcptools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/libraries"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

type memLibraryS3 struct {
	mu   sync.Mutex
	objs map[string][]byte
	cts  map[string]string
}

func newMemLibraryS3() *memLibraryS3 {
	return &memLibraryS3{
		objs: make(map[string][]byte),
		cts:  make(map[string]string),
	}
}

func (m *memLibraryS3) Put(_ context.Context, key string, data []byte, contentType string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	m.objs[key] = cp
	m.cts[key] = contentType
	return nil
}

func (m *memLibraryS3) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	if !ok {
		return nil, s3.ErrNotFound
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp, nil
}

func (m *memLibraryS3) GetStream(ctx context.Context, key string) (io.ReadCloser, string, int64, error) {
	b, err := m.Get(ctx, key)
	if err != nil {
		return nil, "", 0, err
	}
	m.mu.Lock()
	ct := m.cts[key]
	m.mu.Unlock()
	return io.NopCloser(bytes.NewReader(b)), ct, int64(len(b)), nil
}

func (m *memLibraryS3) Head(_ context.Context, key string) (int64, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	if !ok {
		return 0, "", s3.ErrNotFound
	}
	return int64(len(b)), m.cts[key], nil
}

func (m *memLibraryS3) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	delete(m.cts, key)
	return nil
}

func (m *memLibraryS3) EnsureBucket(_ context.Context) error { return nil }

func TestLibraryMCPTools_DefinitionsSearchReadAccessAndPrompt(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	for _, u := range []struct {
		id, email, role string
	}{
		{aliceID, "alice@example.com", "member"},
		{bobID, "bob@example.com", "member"},
		{adminID, "admin@example.com", "admin"},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, $3, '', $4)`,
			u.id, orgID, u.email, u.role,
		); err != nil {
			t.Fatalf("insert user %s: %v", u.email, err)
		}
	}

	libStore := libraries.NewStore(pool)
	libSvc := libraries.NewService(libStore, newMemLibraryS3(), libraries.NewConverter("", nil))

	membersPolicy := libraries.CreationPolicyMembers
	if _, err := libStore.UpsertOrgSettings(ctx, orgID, libraries.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := libraries.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "member"}
	bobViewer := libraries.Viewer{OrgID: orgID, UserID: bobID, Email: "bob@example.com", Role: "member"}

	orgLib, err := libSvc.CreateLibrary(ctx, aliceViewer, "Engineering Handbook", "Architecture and runbooks", libraries.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateLibrary org: %v", err)
	}
	bobPrivLib, err := libSvc.CreateLibrary(ctx, bobViewer, "Bob Private Notes", "Confidential notes", libraries.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateLibrary bob private: %v", err)
	}

	handbookDoc, err := libSvc.CreateMarkdownDocument(ctx, aliceViewer, orgLib.ID, libraries.CreateMarkdownInput{
		Title:    "Deployment Runbook",
		Filename: "runbook.md",
		Content: strings.Join([]string{
			"<!-- page: 1 -->",
			"# Deployment Runbook",
			"",
			"Always run database migrations before starting the new worker pods.",
			"",
			"<!-- page: 2 -->",
			"## Rollback Procedure",
			"",
			"Use helm rollback guild to restore the previous chart release during incidents.",
		}, "\n"),
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument org: %v", err)
	}

	bobDoc, err := libSvc.CreateMarkdownDocument(ctx, bobViewer, bobPrivLib.ID, libraries.CreateMarkdownInput{
		Title:    "Secret Roadmap",
		Filename: "roadmap.md",
		Content:  "# Secret Roadmap\n\nProject Zephyr launches in Q4 with helm rollback automation.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument bob: %v", err)
	}

	aliceActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "member"}
	bobActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: bobID, Email: "bob@example.com", Role: "member"}
	adminActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: adminID, Email: "admin@example.com", Role: "admin"}

	var currentActor *mcptools.ActorIdentity = aliceActor
	h := mcptools.NewHandler(mcptools.Deps{
		Resolver: mcptools.ActorResolverFunc(func(_ *http.Request) (*mcptools.ActorIdentity, error) {
			return currentActor, nil
		}),
		Libraries: libSvc,
	})

	// 1. Tool definitions include the 3 library tools when enabled and exclude them when disabled.
	defs := h.RestateToolDefinitions(aliceActor)
	found := make(map[string]bool, len(defs))
	for _, d := range defs {
		found[d.Name] = true
	}
	for _, name := range []string{"library_list", "library_search", "library_read_document"} {
		if !found[name] {
			t.Fatalf("expected tool %q in RestateToolDefinitions", name)
		}
	}

	disabledActor := *aliceActor
	disabledActor.DisableLibraryTools = true
	for _, d := range h.RestateToolDefinitions(&disabledActor) {
		if strings.HasPrefix(d.Name, "library_") {
			t.Fatalf("unexpected library tool %q when DisableLibraryTools=true", d.Name)
		}
	}
	deniedRes := h.ExecuteRestateTool(ctx, &disabledActor, agentloop.ToolCall{
		Name:      "library_list",
		Arguments: `{}`,
	})
	if !deniedRes.IsError {
		t.Fatalf("expected error executing library_list when disabled, got %+v", deniedRes)
	}

	// Verify HTTP JSON-RPC ?libraries=0 policy gate too.
	rpcReq := httptest.NewRequest(http.MethodPost, "/api/v1/internal/guild-tools?libraries=0",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"library_list","arguments":{}}}`))
	rpcRec := httptest.NewRecorder()
	h.ServeHTTP(rpcRec, rpcReq)
	if !strings.Contains(rpcRec.Body.String(), "disabled by profile policy") {
		t.Fatalf("expected profile policy error on ?libraries=0, got %s", rpcRec.Body.String())
	}

	// 2. library_list enforces visibility: Alice sees only orgLib; Bob & Admin see both.
	listRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{Name: "library_list", Arguments: `{}`})
	if listRes.IsError {
		t.Fatalf("alice library_list error: %s", listRes.Content)
	}
	var aliceList struct {
		Libraries []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			DocumentCount int    `json:"document_count"`
		} `json:"libraries"`
	}
	if err := json.Unmarshal([]byte(listRes.Content), &aliceList); err != nil {
		t.Fatalf("decode alice library_list: %v", err)
	}
	if len(aliceList.Libraries) != 1 || aliceList.Libraries[0].ID != orgLib.ID || aliceList.Libraries[0].DocumentCount != 1 {
		t.Fatalf("unexpected alice libraries: %+v", aliceList.Libraries)
	}

	adminListRes := h.ExecuteRestateTool(ctx, adminActor, agentloop.ToolCall{Name: "library_list", Arguments: `{}`})
	if adminListRes.IsError {
		t.Fatalf("admin library_list error: %s", adminListRes.Content)
	}
	var adminList struct {
		Libraries []struct {
			ID string `json:"id"`
		} `json:"libraries"`
	}
	if err := json.Unmarshal([]byte(adminListRes.Content), &adminList); err != nil {
		t.Fatalf("decode admin library_list: %v", err)
	}
	if len(adminList.Libraries) != 2 {
		t.Fatalf("expected admin to see 2 libraries, got %d", len(adminList.Libraries))
	}

	// 3. library_search returns structured hits with guild-doc:// citations and enforces access control.
	searchArgs, _ := json.Marshal(map[string]any{
		"query": "helm rollback",
		"limit": 5,
	})
	aliceSearch := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "library_search",
		Arguments: string(searchArgs),
	})
	if aliceSearch.IsError {
		t.Fatalf("alice library_search error: %s", aliceSearch.Content)
	}
	var searchOut struct {
		Hits []struct {
			DocumentID       string `json:"document_id"`
			LibraryID        string `json:"library_id"`
			LibraryName      string `json:"library_name"`
			Title            string `json:"title"`
			ChunkIndex       int    `json:"chunk_index"`
			PageNumber       *int   `json:"page_number"`
			CitationMarkdown string `json:"citation_markdown"`
		} `json:"hits"`
	}
	if err := json.Unmarshal([]byte(aliceSearch.Content), &searchOut); err != nil {
		t.Fatalf("decode alice library_search: %v", err)
	}
	if len(searchOut.Hits) == 0 {
		t.Fatalf("expected at least 1 hit for alice, got none: %s", aliceSearch.Content)
	}
	for _, hit := range searchOut.Hits {
		if hit.DocumentID == bobDoc.ID {
			t.Fatalf("alice search leaked bob's private document: %+v", hit)
		}
		if hit.DocumentID != handbookDoc.ID {
			t.Fatalf("unexpected hit document: %+v", hit)
		}
		wantPrefix := "[Deployment Runbook](guild-doc://" + handbookDoc.ID + "?chunk="
		if !strings.HasPrefix(hit.CitationMarkdown, wantPrefix) {
			t.Fatalf("unexpected citation_markdown %q, want prefix %q", hit.CitationMarkdown, wantPrefix)
		}
		if hit.PageNumber != nil && *hit.PageNumber > 0 && !strings.Contains(hit.CitationMarkdown, "&page=") {
			t.Fatalf("expected &page= in citation_markdown for page %d, got %q", *hit.PageNumber, hit.CitationMarkdown)
		}
	}

	// Even when Alice explicitly scopes search to Bob's private library, zero hits are returned.
	bobScopedArgs, _ := json.Marshal(map[string]any{
		"query":       "Zephyr",
		"library_ids": []string{bobPrivLib.ID},
	})
	aliceBobSearch := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "library_search",
		Arguments: string(bobScopedArgs),
	})
	if aliceBobSearch.IsError {
		t.Fatalf("unexpected error on scoped search: %s", aliceBobSearch.Content)
	}
	var leakedOut struct {
		Hits []map[string]any `json:"hits"`
	}
	_ = json.Unmarshal([]byte(aliceBobSearch.Content), &leakedOut)
	if len(leakedOut.Hits) != 0 {
		t.Fatalf("alice must receive 0 hits for bob's private library, got %+v", leakedOut.Hits)
	}

	// Bob CAN search his own private library.
	bobSearch := h.ExecuteRestateTool(ctx, bobActor, agentloop.ToolCall{
		Name:      "library_search",
		Arguments: string(bobScopedArgs),
	})
	if bobSearch.IsError {
		t.Fatalf("bob search error: %s", bobSearch.Content)
	}
	if !strings.Contains(bobSearch.Content, bobDoc.ID) || !strings.Contains(bobSearch.Content, "guild-doc://"+bobDoc.ID) {
		t.Fatalf("expected bob search to match bobDoc with citation, got %s", bobSearch.Content)
	}

	// 4. library_read_document returns full markdown for accessible doc and denies Bob's private doc to Alice.
	readArgs, _ := json.Marshal(map[string]any{"document_id": handbookDoc.ID, "max_chars": 8000})
	readRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "library_read_document",
		Arguments: string(readArgs),
	})
	if readRes.IsError {
		t.Fatalf("alice library_read_document error: %s", readRes.Content)
	}
	if !strings.Contains(readRes.Content, "helm rollback guild") || !strings.Contains(readRes.Content, "guild-doc://"+handbookDoc.ID) {
		t.Fatalf("unexpected read output: %s", readRes.Content)
	}

	deniedReadArgs, _ := json.Marshal(map[string]any{"document_id": bobDoc.ID})
	deniedRead := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "library_read_document",
		Arguments: string(deniedReadArgs),
	})
	if !deniedRead.IsError {
		t.Fatalf("expected alice read of bob's private doc to fail, got %+v", deniedRead)
	}

	// 5. BuildLibrariesPromptSection renders accessible libraries, profile defaults, turn refs, and citation rule.
	promptSection := h.BuildLibrariesPromptSection(ctx, aliceActor, []string{orgLib.ID, bobPrivLib.ID}, []mcptools.LibraryRefPrompt{
		{Kind: "library", ID: orgLib.ID, Label: "Engineering Handbook"},
		{Kind: "document", ID: handbookDoc.ID, Label: "Deployment Runbook"},
	})
	for _, want := range []string{
		"## Organization Libraries (RAG)",
		"Engineering Handbook",
		orgLib.ID,
		"[profile default]",
		"Deployment Runbook",
		handbookDoc.ID,
		"guild-doc://<document_id>?chunk=<chunk_index>&page=<page_number>",
	} {
		if !strings.Contains(promptSection, want) {
			t.Fatalf("prompt section missing %q:\n%s", want, promptSection)
		}
	}
	if strings.Contains(promptSection, bobPrivLib.ID) || strings.Contains(promptSection, "Bob Private Notes") {
		t.Fatalf("prompt section leaked bob's private library to alice:\n%s", promptSection)
	}
	if got := h.BuildLibrariesPromptSection(ctx, &disabledActor, []string{orgLib.ID}, nil); got != "" {
		t.Fatalf("expected empty prompt section when DisableLibraryTools=true, got %q", got)
	}
}

type stubLibraryReranker struct{}

func (stubLibraryReranker) Rerank(_ context.Context, _, _, _, _ string, documents []string, _ int) ([]libraries.RerankResult, error) {
	out := make([]libraries.RerankResult, len(documents))
	for i := range documents {
		out[i] = libraries.RerankResult{
			Index:          i,
			RelevanceScore: 0.95 - float64(i)*0.05,
		}
	}
	return out, nil
}

type stubLibraryCompleter struct{}

func (stubLibraryCompleter) CompleteText(_ context.Context, _, _, _, _, _ string, _ int) (string, error) {
	return "Contextual summary for failover documentation.", nil
}

func TestLibrarySearch_ParentChildDeduplicationRerankContextBBoxesAndCitations(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'admin')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	libStore := libraries.NewStore(pool)
	libSvc := libraries.NewService(libStore, newMemLibraryS3(), libraries.NewConverter("", nil)).
		WithReranker(stubLibraryReranker{}).
		WithTextCompleter(stubLibraryCompleter{})

	rerankRoute := "bge-reranker"
	contextRoute := "context-helper"
	if _, err := libStore.UpsertOrgSettings(ctx, orgID, libraries.UpdateOrgSettingsInput{
		RerankModelRoute:  &rerankRoute,
		ContextModelRoute: &contextRoute,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	viewer := libraries.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}
	lib, err := libSvc.CreateLibrary(ctx, viewer, "Reliability Playbooks", "Failover procedures", libraries.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}

	// Build a document with:
	// - Section 1 (page 2): >4,500 chars split across multiple child chunks sharing one parent_index.
	// - Section 2 (page 5): distinct heading/parent section also matching the query.
	var section1 strings.Builder
	section1.WriteString("<!-- page: 2 -->\n## Aurora Failover Drill\n\n")
	for i := 0; i < 12; i++ {
		fmt.Fprintf(
			&section1,
			"Step %d of the aurora-failover drill verifies primary promotion, DNS TTL convergence, connection pool draining, and read-replica fencing across every cluster zone before routing member traffic. %s\n\n",
			i+1,
			strings.Repeat("Replication lag checks stay under 50ms during failover verification. ", 4),
		)
	}
	section2 := strings.Join([]string{
		"<!-- page: 5 -->",
		"## Post-Failover Audit",
		"",
		"After completing the aurora-failover drill, archive WAL checkpoints and update the incident timeline.",
	}, "\n")

	doc, err := libSvc.CreateMarkdownDocument(ctx, viewer, lib.ID, libraries.CreateMarkdownInput{
		Title:    "Cluster Failover Guide",
		Filename: "failover.md",
		Content:  section1.String() + "\n" + section2,
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument: %v", err)
	}

	// Verify we actually created multiple child chunks under the same parent_index and a second parent_index.
	var chunk0ID string
	var parentZeroCount int
	if err := pool.QueryRow(ctx,
		`SELECT id::text FROM library_chunks WHERE document_id = $1::uuid AND chunk_index = 0`,
		doc.ID,
	).Scan(&chunk0ID); err != nil {
		t.Fatalf("query chunk 0: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM library_chunks WHERE document_id = $1::uuid AND parent_index = 0`,
		doc.ID,
	).Scan(&parentZeroCount); err != nil {
		t.Fatalf("count parent 0 chunks: %v", err)
	}
	if parentZeroCount < 2 {
		t.Fatalf("expected >= 2 child chunks sharing parent_index=0, got %d", parentZeroCount)
	}

	// Seed a bounding box onto chunk 0 so we verify bboxes pass through when non-empty and omit when empty.
	if _, err := pool.Exec(ctx,
		`UPDATE library_chunks SET bboxes = '[{"page":2,"l":0.1,"t":0.2,"r":0.85,"b":0.35}]'::jsonb WHERE id = $1::uuid`,
		chunk0ID,
	); err != nil {
		t.Fatalf("seed bboxes: %v", err)
	}

	actor := &mcptools.ActorIdentity{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}
	h := mcptools.NewHandler(mcptools.Deps{Libraries: libSvc})

	// Check updated tool description mentions reranked retrieval, parent-section context, and page numbers.
	var searchDesc string
	for _, def := range h.RestateToolDefinitions(actor) {
		if def.Name == "library_search" {
			searchDesc = def.Description
		}
	}
	for _, want := range []string{"reranked", "parent-section", "page"} {
		if !strings.Contains(strings.ToLower(searchDesc), want) {
			t.Fatalf("expected library_search description to mention %q, got %q", want, searchDesc)
		}
	}

	argsJSON, _ := json.Marshal(map[string]any{
		"query": "aurora-failover",
		"limit": 10,
	})
	res := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{
		Name:      "library_search",
		Arguments: string(argsJSON),
	})
	if res.IsError {
		t.Fatalf("library_search error: %s", res.Content)
	}

	var parsed struct {
		Hits []struct {
			DocumentID       string                `json:"document_id"`
			ChunkIndex       int                   `json:"chunk_index"`
			PageNumber       *int                  `json:"page_number"`
			ParentIndex      *int                  `json:"parent_index"`
			ParentContent    string                `json:"parent_content"`
			ContextPrefix    string                `json:"context_prefix"`
			BBoxes           []libraries.ChunkBBox `json:"bboxes"`
			Content          string                `json:"content"`
			Snippet          string                `json:"snippet"`
			RerankScore      *float64              `json:"rerank_score"`
			CitationMarkdown string                `json:"citation_markdown"`
		} `json:"hits"`
	}
	if err := json.Unmarshal([]byte(res.Content), &parsed); err != nil {
		t.Fatalf("decode library_search response: %v", err)
	}
	var rawResp struct {
		Hits []map[string]any `json:"hits"`
	}
	if err := json.Unmarshal([]byte(res.Content), &rawResp); err != nil {
		t.Fatalf("decode raw library_search response: %v", err)
	}
	if len(parsed.Hits) < 3 {
		t.Fatalf("expected at least 3 hits (siblings + second section), got %d: %s", len(parsed.Hits), res.Content)
	}

	parentSeenCount := make(map[int]int)
	sawDeduplicatedSibling := false
	sawBBox := false
	sawOmittedBBox := false
	sawPageCitation := false

	for i, hit := range parsed.Hits {
		if hit.ParentIndex == nil {
			t.Fatalf("hit %d missing parent_index: %+v", i, hit)
		}
		if !strings.Contains(hit.ContextPrefix, "Document: Cluster Failover Guide") ||
			!strings.Contains(hit.ContextPrefix, "Contextual summary for failover documentation.") {
			t.Fatalf("hit %d unexpected context_prefix: %q", i, hit.ContextPrefix)
		}
		if hit.RerankScore == nil || math.IsNaN(*hit.RerankScore) || *hit.RerankScore <= 0 {
			t.Fatalf("hit %d expected positive rerank_score, got %+v", i, hit.RerankScore)
		}
		if hit.Content == "" || hit.Snippet == "" {
			t.Fatalf("hit %d missing content or snippet", i)
		}

		pIdx := *hit.ParentIndex
		parentSeenCount[pIdx]++
		_, hasParentContentKey := rawResp.Hits[i]["parent_content"]
		if parentSeenCount[pIdx] == 1 {
			if hit.ParentContent == "" || !hasParentContentKey {
				t.Fatalf("first hit for parent_index=%d must include parent_content", pIdx)
			}
			if len(hit.ParentContent) > 4000 {
				t.Fatalf("parent_content exceeded 4000 chars: got %d", len(hit.ParentContent))
			}
			if pIdx == 0 && !strings.HasSuffix(hit.ParentContent, "…") {
				t.Fatalf("expected oversized parent_index=0 content to be truncated with ellipsis, len=%d", len(hit.ParentContent))
			}
		} else {
			if hit.ParentContent != "" || hasParentContentKey {
				t.Fatalf("subsequent sibling hit for parent_index=%d must omit parent_content, got len=%d", pIdx, len(hit.ParentContent))
			}
			sawDeduplicatedSibling = true
		}

		if hit.ChunkIndex == 0 {
			if len(hit.BBoxes) != 1 || hit.BBoxes[0].Page != 2 {
				t.Fatalf("expected chunk 0 bbox on page 2, got %+v", hit.BBoxes)
			}
			sawBBox = true
		} else if _, hasBBoxesKey := rawResp.Hits[i]["bboxes"]; !hasBBoxesKey {
			sawOmittedBBox = true
		}

		if hit.PageNumber != nil && *hit.PageNumber > 0 {
			wantCite := fmt.Sprintf("[Cluster Failover Guide](guild-doc://%s?chunk=%d&page=%d)", doc.ID, hit.ChunkIndex, *hit.PageNumber)
			if hit.CitationMarkdown != wantCite {
				t.Fatalf("hit %d citation_markdown = %q, want %q", i, hit.CitationMarkdown, wantCite)
			}
			sawPageCitation = true
		}
	}

	if !sawDeduplicatedSibling {
		t.Fatalf("expected at least one deduplicated sibling hit sharing a parent_index; parent counts=%v", parentSeenCount)
	}
	if len(parentSeenCount) < 2 {
		t.Fatalf("expected hits across at least 2 distinct parent sections; parent counts=%v", parentSeenCount)
	}
	if !sawBBox {
		t.Fatalf("expected chunk 0 hit with populated bboxes")
	}
	if !sawOmittedBBox {
		t.Fatalf("expected non-bbox hits to omit bboxes field")
	}
	if !sawPageCitation {
		t.Fatalf("expected at least one hit with real page_number and &page= citation")
	}
}

func TestLibraryMCPTools_AutoSearchFilteringAndPromptTag(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'admin')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	libStore := libraries.NewStore(pool)
	libSvc := libraries.NewService(libStore, newMemLibraryS3(), libraries.NewConverter("", nil))
	viewer := libraries.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}

	autoLib, err := libSvc.CreateLibrary(ctx, viewer, "Active Docs", "Always searched", libraries.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateLibrary auto: %v", err)
	}
	archiveLib, err := libSvc.CreateLibrary(ctx, viewer, "Legacy Archive", "Historical notes", libraries.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateLibrary archive: %v", err)
	}
	falseVal := false
	if _, err := libSvc.UpdateLibrary(ctx, viewer, archiveLib.ID, libraries.UpdateLibraryInput{
		AutoSearch: &falseVal,
	}); err != nil {
		t.Fatalf("UpdateLibrary auto_search=false: %v", err)
	}

	autoDoc, err := libSvc.CreateMarkdownDocument(ctx, viewer, autoLib.ID, libraries.CreateMarkdownInput{
		Title:   "Current Protocol",
		Content: "# Current Protocol\n\nQuantum telemetry calibration uses phase-locked sampling.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument auto: %v", err)
	}
	archiveDoc, err := libSvc.CreateMarkdownDocument(ctx, viewer, archiveLib.ID, libraries.CreateMarkdownInput{
		Title:   "Deprecated Protocol",
		Content: "# Deprecated Protocol\n\nQuantum telemetry calibration originally used legacy polling.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument archive: %v", err)
	}

	actor := &mcptools.ActorIdentity{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}
	h := mcptools.NewHandler(mcptools.Deps{Libraries: libSvc})

	// 1. Unscoped library_search excludes auto_search=false library.
	unscopedArgs, _ := json.Marshal(map[string]any{"query": "Quantum telemetry calibration"})
	unscopedRes := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{
		Name:      "library_search",
		Arguments: string(unscopedArgs),
	})
	if unscopedRes.IsError {
		t.Fatalf("unscoped library_search error: %s", unscopedRes.Content)
	}
	if !strings.Contains(unscopedRes.Content, autoDoc.ID) {
		t.Fatalf("expected autoDoc (%s) in unscoped search, got: %s", autoDoc.ID, unscopedRes.Content)
	}
	if strings.Contains(unscopedRes.Content, archiveDoc.ID) {
		t.Fatalf("expected auto_search=false archiveDoc (%s) excluded from unscoped search, got: %s", archiveDoc.ID, unscopedRes.Content)
	}

	// 2. Explicitly passing archiveLib in library_ids includes archiveDoc.
	scopedArgs, _ := json.Marshal(map[string]any{
		"query":       "Quantum telemetry calibration",
		"library_ids": []string{archiveLib.ID},
	})
	scopedRes := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{
		Name:      "library_search",
		Arguments: string(scopedArgs),
	})
	if scopedRes.IsError {
		t.Fatalf("scoped library_search error: %s", scopedRes.Content)
	}
	if !strings.Contains(scopedRes.Content, archiveDoc.ID) {
		t.Fatalf("expected archiveDoc (%s) in explicitly scoped search, got: %s", archiveDoc.ID, scopedRes.Content)
	}

	// 3. BuildLibrariesPromptSection tags auto_search=false library as on-demand.
	prompt := h.BuildLibrariesPromptSection(ctx, actor, nil, nil)
	if !strings.Contains(prompt, "(on-demand; pass library_ids to search)") {
		t.Fatalf("expected prompt section to tag on-demand library:\n%s", prompt)
	}
	for _, line := range strings.Split(prompt, "\n") {
		if strings.Contains(line, "Active Docs") && strings.Contains(line, "on-demand") {
			t.Fatalf("auto_search=true library should not be tagged on-demand: %q", line)
		}
		if strings.Contains(line, "Legacy Archive") && !strings.Contains(line, "(on-demand; pass library_ids to search)") {
			t.Fatalf("auto_search=false library missing on-demand tag: %q", line)
		}
	}
}

func TestLibraryMCPTools_AgentWritableDoubleGateAndVersioning(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	editorID := crypto.UUIDv7()
	readerID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	for _, u := range []struct {
		id, email, role string
	}{
		{adminID, "admin@example.com", "admin"},
		{editorID, "editor@example.com", "member"},
		{readerID, "reader@example.com", "member"},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, $3, '', $4)`,
			u.id, orgID, u.email, u.role,
		); err != nil {
			t.Fatalf("insert user %s: %v", u.email, err)
		}
	}

	libStore := libraries.NewStore(pool)
	libSvc := libraries.NewService(libStore, newMemLibraryS3(), libraries.NewConverter("", nil))
	adminViewer := libraries.Viewer{OrgID: orgID, UserID: adminID, Email: "admin@example.com", Role: "admin"}

	lib, err := libSvc.CreateLibrary(ctx, adminViewer, "Ops Wiki", "Operational runbooks", libraries.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO library_access (library_id, user_id, level) VALUES ($1, $2, 'edit')`,
		lib.ID, editorID,
	); err != nil {
		t.Fatalf("grant editor: %v", err)
	}

	seedDoc, err := libSvc.CreateMarkdownDocument(ctx, adminViewer, lib.ID, libraries.CreateMarkdownInput{
		Title:   "Seed Runbook",
		Content: "# Seed Runbook\n\nInitial version.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument seed: %v", err)
	}

	adminActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: adminID, Email: "admin@example.com", Role: "admin"}
	editorActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: editorID, Email: "editor@example.com", Role: "member"}
	readerActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: readerID, Email: "reader@example.com", Role: "member"}

	h := mcptools.NewHandler(mcptools.Deps{Libraries: libSvc})

	// ToolPolicy.Allows covers both write tools under DisableLibraryTools.
	disabledPolicy := agentloop.ToolPolicy{DisableLibraryTools: true}
	for _, toolName := range []string{"library_create_document", "library_update_document"} {
		if disabledPolicy.Allows("guild-tools", toolName) {
			t.Fatalf("ToolPolicy with DisableLibraryTools=true must deny %s", toolName)
		}
	}

	// Definitions include both write tools when enabled and exclude them when disabled.
	defs := h.RestateToolDefinitions(adminActor)
	seenDefs := make(map[string]bool, len(defs))
	for _, d := range defs {
		seenDefs[d.Name] = true
	}
	for _, name := range []string{"library_create_document", "library_update_document"} {
		if !seenDefs[name] {
			t.Fatalf("expected %q in RestateToolDefinitions", name)
		}
	}

	// 1. Gate 1: When agent_writable == false (default), BOTH tools FAIL even for org admin.
	createArgs, _ := json.Marshal(map[string]any{
		"library_id": lib.ID,
		"title":      "Blocked Doc",
		"content":    "# Blocked",
	})
	res := h.ExecuteRestateTool(ctx, adminActor, agentloop.ToolCall{
		Name:      "library_create_document",
		Arguments: string(createArgs),
	})
	if !res.IsError || !strings.Contains(res.Content, "library is read-only for agents") {
		t.Fatalf("expected agent_writable=false create error for admin, got %+v", res)
	}

	updateArgs, _ := json.Marshal(map[string]any{
		"library_id":  lib.ID,
		"document_id": seedDoc.ID,
		"content":     "# Updated Blocked",
	})
	res = h.ExecuteRestateTool(ctx, adminActor, agentloop.ToolCall{
		Name:      "library_update_document",
		Arguments: string(updateArgs),
	})
	if !res.IsError || !strings.Contains(res.Content, "library is read-only for agents") {
		t.Fatalf("expected agent_writable=false update error for admin, got %+v", res)
	}

	// Enable agent_writable on the library.
	trueVal := true
	if _, err := libSvc.UpdateLibrary(ctx, adminViewer, lib.ID, libraries.UpdateLibraryInput{
		AgentWritable: &trueVal,
	}); err != nil {
		t.Fatalf("enable agent_writable: %v", err)
	}

	// 2. Gate 2: When agent_writable == true, reader (read-only org visibility) STILL FAILS both tools.
	res = h.ExecuteRestateTool(ctx, readerActor, agentloop.ToolCall{
		Name:      "library_create_document",
		Arguments: string(createArgs),
	})
	if !res.IsError || !strings.Contains(res.Content, "permission to edit") {
		t.Fatalf("expected permission error for read-only member create, got %+v", res)
	}
	res = h.ExecuteRestateTool(ctx, readerActor, agentloop.ToolCall{
		Name:      "library_update_document",
		Arguments: string(updateArgs),
	})
	if !res.IsError || !strings.Contains(res.Content, "permission to edit") {
		t.Fatalf("expected permission error for read-only member update, got %+v", res)
	}

	// Prompt annotates (agent-writable) for editor but NOT for reader.
	editorPrompt := h.BuildLibrariesPromptSection(ctx, editorActor, nil, nil)
	if !strings.Contains(editorPrompt, "(agent-writable)") {
		t.Fatalf("expected (agent-writable) in editor prompt:\n%s", editorPrompt)
	}
	readerPrompt := h.BuildLibrariesPromptSection(ctx, readerActor, nil, nil)
	if strings.Contains(readerPrompt, "(agent-writable)") {
		t.Fatalf("did not expect (agent-writable) in read-only member prompt:\n%s", readerPrompt)
	}

	// library_list exposes agent_writable=true.
	listRes := h.ExecuteRestateTool(ctx, editorActor, agentloop.ToolCall{Name: "library_list", Arguments: `{}`})
	if listRes.IsError || !strings.Contains(listRes.Content, `"agent_writable":true`) {
		t.Fatalf("expected agent_writable=true in library_list output: %+v", listRes)
	}

	// 3. Both gates satisfied (agent_writable=true AND editor has edit access): create & update SUCCEED with immutable versions.
	createOKArgs, _ := json.Marshal(map[string]any{
		"library_id": lib.ID,
		"title":      "Incident Checklist",
		"content":    "# Incident Checklist\n\nStep 1: Verify alerts.",
	})
	createRes := h.ExecuteRestateTool(ctx, editorActor, agentloop.ToolCall{
		Name:      "library_create_document",
		Arguments: string(createOKArgs),
	})
	if createRes.IsError {
		t.Fatalf("editor library_create_document failed: %s", createRes.Content)
	}
	var createdOut struct {
		DocumentID string `json:"document_id"`
		VersionNum int    `json:"version_num"`
		Title      string `json:"title"`
	}
	if err := json.Unmarshal([]byte(createRes.Content), &createdOut); err != nil {
		t.Fatalf("decode create output: %v", err)
	}
	if createdOut.DocumentID == "" || createdOut.VersionNum != 1 || createdOut.Title != "Incident Checklist" {
		t.Fatalf("unexpected create output: %+v", createdOut)
	}

	// Immediate update by the same editor MUST create immutable v2 (Coalesce: false) and update title.
	updateOKArgs, _ := json.Marshal(map[string]any{
		"library_id":  lib.ID,
		"document_id": createdOut.DocumentID,
		"title":       "Incident Checklist v2",
		"content":     "# Incident Checklist v2\n\nStep 1: Verify alerts.\nStep 2: Page on-call.",
	})
	updateRes := h.ExecuteRestateTool(ctx, editorActor, agentloop.ToolCall{
		Name:      "library_update_document",
		Arguments: string(updateOKArgs),
	})
	if updateRes.IsError {
		t.Fatalf("editor library_update_document failed: %s", updateRes.Content)
	}
	var updatedOut struct {
		DocumentID string `json:"document_id"`
		VersionNum int    `json:"version_num"`
		Title      string `json:"title"`
	}
	if err := json.Unmarshal([]byte(updateRes.Content), &updatedOut); err != nil {
		t.Fatalf("decode update output: %v", err)
	}
	if updatedOut.VersionNum != 2 || updatedOut.Title != "Incident Checklist v2" {
		t.Fatalf("expected immutable v2 with updated title, got %+v", updatedOut)
	}

	detail, err := libSvc.GetDocumentDetail(ctx, adminViewer, lib.ID, createdOut.DocumentID)
	if err != nil {
		t.Fatalf("GetDocumentDetail: %v", err)
	}
	if len(detail.Versions) != 2 {
		t.Fatalf("expected 2 immutable versions, got %d", len(detail.Versions))
	}
	if detail.Versions[0].Note != "Updated by agent" || detail.Versions[1].Note != "Created by agent" {
		t.Fatalf("unexpected default agent notes: v2=%q v1=%q", detail.Versions[0].Note, detail.Versions[1].Note)
	}
}
