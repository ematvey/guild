package mcptools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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
