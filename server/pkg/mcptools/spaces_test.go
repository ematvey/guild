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
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/projects"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/spaces"
	"guild.dev/server/pkg/testutil"
)

type memSpaceS3 struct {
	mu   sync.Mutex
	objs map[string][]byte
	cts  map[string]string
}

func newMemSpaceS3() *memSpaceS3 {
	return &memSpaceS3{
		objs: make(map[string][]byte),
		cts:  make(map[string]string),
	}
}

func (m *memSpaceS3) Put(_ context.Context, key string, data []byte, contentType string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	m.objs[key] = cp
	m.cts[key] = contentType
	return nil
}

func (m *memSpaceS3) Get(_ context.Context, key string) ([]byte, error) {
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

func (m *memSpaceS3) GetStream(ctx context.Context, key string) (io.ReadCloser, string, int64, error) {
	b, err := m.Get(ctx, key)
	if err != nil {
		return nil, "", 0, err
	}
	m.mu.Lock()
	ct := m.cts[key]
	m.mu.Unlock()
	return io.NopCloser(bytes.NewReader(b)), ct, int64(len(b)), nil
}

func (m *memSpaceS3) Head(_ context.Context, key string) (int64, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	if !ok {
		return 0, "", s3.ErrNotFound
	}
	return int64(len(b)), m.cts[key], nil
}

func (m *memSpaceS3) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	delete(m.cts, key)
	return nil
}

func (m *memSpaceS3) EnsureBucket(_ context.Context) error { return nil }

func TestSpaceMCPTools_DefinitionsSearchReadAccessAndPrompt(t *testing.T) {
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

	spaceStore := spaces.NewStore(pool)
	spaceSvc := spaces.NewService(spaceStore, newMemSpaceS3(), spaces.NewConverter("", nil))

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := spaceStore.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "member"}
	bobViewer := spaces.Viewer{OrgID: orgID, UserID: bobID, Email: "bob@example.com", Role: "member"}

	orgSpace, err := spaceSvc.CreateSpace(ctx, aliceViewer, "Engineering Handbook", "Architecture and runbooks", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace org: %v", err)
	}
	bobPrivSpace, err := spaceSvc.CreateSpace(ctx, bobViewer, "Bob Private Notes", "Confidential notes", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace bob private: %v", err)
	}

	handbookDoc, err := spaceSvc.CreateMarkdownDocument(ctx, aliceViewer, orgSpace.ID, spaces.CreateMarkdownInput{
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

	bobDoc, err := spaceSvc.CreateMarkdownDocument(ctx, bobViewer, bobPrivSpace.ID, spaces.CreateMarkdownInput{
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
		Spaces: spaceSvc,
	})

	// 1. Tool definitions include the space tools when enabled and exclude them when disabled.
	defs := h.RestateToolDefinitions(aliceActor)
	found := make(map[string]bool, len(defs))
	for _, d := range defs {
		found[d.Name] = true
	}
	for _, name := range []string{"spaces_list", "spaces_search", "space_list_documents", "space_read_document", "space_create_document", "space_update_document"} {
		if !found[name] {
			t.Fatalf("expected tool %q in RestateToolDefinitions", name)
		}
	}

	disabledActor := *aliceActor
	disabledActor.DisableSpaceTools = true
	for _, d := range h.RestateToolDefinitions(&disabledActor) {
		if strings.HasPrefix(d.Name, "space_") || strings.HasPrefix(d.Name, "spaces_") {
			t.Fatalf("unexpected space tool %q when DisableSpaceTools=true", d.Name)
		}
	}
	deniedRes := h.ExecuteRestateTool(ctx, &disabledActor, agentloop.ToolCall{
		Name:      "spaces_list",
		Arguments: `{}`,
	})
	if !deniedRes.IsError {
		t.Fatalf("expected error executing spaces_list when disabled, got %+v", deniedRes)
	}

	// Verify HTTP JSON-RPC ?spaces=0 policy gate too.
	rpcReq := httptest.NewRequest(http.MethodPost, "/api/v1/internal/guild-tools?spaces=0",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"spaces_list","arguments":{}}}`))
	rpcRec := httptest.NewRecorder()
	h.ServeHTTP(rpcRec, rpcReq)
	if !strings.Contains(rpcRec.Body.String(), "disabled by profile policy") {
		t.Fatalf("expected profile policy error on ?spaces=0, got %s", rpcRec.Body.String())
	}

	// 2. spaces_list enforces visibility: Alice sees only orgSpace; Bob & Admin see both.
	listRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{Name: "spaces_list", Arguments: `{}`})
	if listRes.IsError {
		t.Fatalf("alice spaces_list error: %s", listRes.Content)
	}
	var aliceList struct {
		Spaces []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			Kind          string `json:"kind"`
			DocumentCount int    `json:"document_count"`
		} `json:"spaces"`
	}
	if err := json.Unmarshal([]byte(listRes.Content), &aliceList); err != nil {
		t.Fatalf("decode alice spaces_list: %v", err)
	}
	if len(aliceList.Spaces) != 1 || aliceList.Spaces[0].ID != orgSpace.ID || aliceList.Spaces[0].DocumentCount != 1 || aliceList.Spaces[0].Kind != spaces.KindStandalone {
		t.Fatalf("unexpected alice spaces: %+v", aliceList.Spaces)
	}

	adminListRes := h.ExecuteRestateTool(ctx, adminActor, agentloop.ToolCall{Name: "spaces_list", Arguments: `{}`})
	if adminListRes.IsError {
		t.Fatalf("admin spaces_list error: %s", adminListRes.Content)
	}
	var adminList struct {
		Spaces []struct {
			ID string `json:"id"`
		} `json:"spaces"`
	}
	if err := json.Unmarshal([]byte(adminListRes.Content), &adminList); err != nil {
		t.Fatalf("decode admin spaces_list: %v", err)
	}
	if len(adminList.Spaces) != 2 {
		t.Fatalf("expected admin to see 2 spaces, got %d", len(adminList.Spaces))
	}

	// 3. spaces_search returns structured hits with /spaces/<sid>/doc/<did> citations and enforces access control.
	searchArgs, _ := json.Marshal(map[string]any{
		"query": "helm rollback",
		"limit": 5,
	})
	aliceSearch := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "spaces_search",
		Arguments: string(searchArgs),
	})
	if aliceSearch.IsError {
		t.Fatalf("alice spaces_search error: %s", aliceSearch.Content)
	}
	var searchOut struct {
		Hits []struct {
			DocumentID       string `json:"document_id"`
			SpaceID          string `json:"space_id"`
			SpaceName        string `json:"space_name"`
			Title            string `json:"title"`
			URL              string `json:"url"`
			ChunkIndex       int    `json:"chunk_index"`
			PageNumber       *int   `json:"page_number"`
			CitationMarkdown string `json:"citation_markdown"`
		} `json:"hits"`
	}
	if err := json.Unmarshal([]byte(aliceSearch.Content), &searchOut); err != nil {
		t.Fatalf("decode alice spaces_search: %v", err)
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
		wantURL := "/spaces/" + orgSpace.ID + "/doc/" + handbookDoc.ID
		if hit.URL != wantURL {
			t.Fatalf("unexpected hit url %q, want %q", hit.URL, wantURL)
		}
		wantPrefix := "[Deployment Runbook](" + wantURL + "?chunk="
		if !strings.HasPrefix(hit.CitationMarkdown, wantPrefix) {
			t.Fatalf("unexpected citation_markdown %q, want prefix %q", hit.CitationMarkdown, wantPrefix)
		}
		if hit.PageNumber != nil && *hit.PageNumber > 0 && !strings.Contains(hit.CitationMarkdown, "&page=") {
			t.Fatalf("expected &page= in citation_markdown for page %d, got %q", *hit.PageNumber, hit.CitationMarkdown)
		}
	}

	// Even when Alice explicitly scopes search to Bob's private space, zero hits are returned.
	bobScopedArgs, _ := json.Marshal(map[string]any{
		"query":     "Zephyr",
		"space_ids": []string{bobPrivSpace.ID},
	})
	aliceBobSearch := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "spaces_search",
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
		t.Fatalf("alice must receive 0 hits for bob's private space, got %+v", leakedOut.Hits)
	}

	// Bob CAN search his own private space.
	bobSearch := h.ExecuteRestateTool(ctx, bobActor, agentloop.ToolCall{
		Name:      "spaces_search",
		Arguments: string(bobScopedArgs),
	})
	if bobSearch.IsError {
		t.Fatalf("bob search error: %s", bobSearch.Content)
	}
	bobDocURL := "/spaces/" + bobPrivSpace.ID + "/doc/" + bobDoc.ID
	if !strings.Contains(bobSearch.Content, bobDoc.ID) || !strings.Contains(bobSearch.Content, bobDocURL) {
		t.Fatalf("expected bob search to match bobDoc with citation url %s, got %s", bobDocURL, bobSearch.Content)
	}

	// 4. space_read_document returns full markdown for accessible doc and denies Bob's private doc to Alice.
	readArgs, _ := json.Marshal(map[string]any{"document_id": handbookDoc.ID, "max_chars": 8000})
	readRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "space_read_document",
		Arguments: string(readArgs),
	})
	if readRes.IsError {
		t.Fatalf("alice space_read_document error: %s", readRes.Content)
	}
	handbookURL := "/spaces/" + orgSpace.ID + "/doc/" + handbookDoc.ID
	if !strings.Contains(readRes.Content, "helm rollback guild") ||
		!strings.Contains(readRes.Content, `"url":"`+handbookURL+`"`) ||
		!strings.Contains(readRes.Content, `"[Deployment Runbook](`+handbookURL+`)"`) {
		t.Fatalf("unexpected read output: %s", readRes.Content)
	}

	deniedReadArgs, _ := json.Marshal(map[string]any{"document_id": bobDoc.ID})
	deniedRead := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "space_read_document",
		Arguments: string(deniedReadArgs),
	})
	if !deniedRead.IsError {
		t.Fatalf("expected alice read of bob's private doc to fail, got %+v", deniedRead)
	}

	// 5. BuildSpacesPromptSection renders accessible spaces, profile defaults, turn refs (including Projects), and citation rule.
	promptSection := h.BuildSpacesPromptSection(ctx, aliceActor, []string{orgSpace.ID, bobPrivSpace.ID}, []mcptools.SpaceRefPrompt{
		{Kind: "space", ID: orgSpace.ID, Label: "Engineering Handbook"},
		{Kind: "document", ID: handbookDoc.ID, Label: "Deployment Runbook"},
		{
			Kind:                "space",
			ID:                  "11111111-1111-4111-8111-111111111111",
			Label:               "Patents",
			ProjectID:           "22222222-2222-4222-8222-222222222222",
			ProjectName:         "Patents",
			ProjectDescription:  "Patent filings and prior art notes",
			ProjectInstructions: "Cite claim numbers verbatim.",
			ProjectFolder:       "/home/user/patents",
			ProjectMachineLabel: "WORKSTATION-A",
			ProjectDocCount:     3,
			IsCurrentProject:    false,
		},
	})
	for _, want := range []string{
		"## Spaces",
		"`spaces_list`",
		"`spaces_search`",
		"`space_list_documents`",
		"Engineering Handbook",
		orgSpace.ID,
		"[profile default]",
		"Deployment Runbook",
		handbookDoc.ID,
		"- Project: **Patents** (project workspace Space `11111111-1111-4111-8111-111111111111`, 3 documents)",
		"Description: Patent filings and prior art notes",
		"Project instructions: Cite claim numbers verbatim.",
		"Local folder: `/home/user/patents` on `WORKSTATION-A`",
		"`machine_list` / `machine_read` / `machine_exec`",
		"[Document Title](/spaces/<space_id>/doc/<document_id>)",
		"?chunk=<chunk_index>",
	} {
		if !strings.Contains(promptSection, want) {
			t.Fatalf("prompt section missing %q:\n%s", want, promptSection)
		}
	}
	if strings.Contains(promptSection, bobPrivSpace.ID) || strings.Contains(promptSection, "Bob Private Notes") {
		t.Fatalf("prompt section leaked bob's private space to alice:\n%s", promptSection)
	}
	if got := h.BuildSpacesPromptSection(ctx, &disabledActor, []string{orgSpace.ID}, nil); got != "" {
		t.Fatalf("expected empty prompt section when DisableSpaceTools=true, got %q", got)
	}
}

type stubSpaceReranker struct{}

func (stubSpaceReranker) Rerank(_ context.Context, _, _, _, _ string, documents []string, _ int) ([]spaces.RerankResult, error) {
	out := make([]spaces.RerankResult, len(documents))
	for i := range documents {
		out[i] = spaces.RerankResult{
			Index:          i,
			RelevanceScore: 0.95 - float64(i)*0.05,
		}
	}
	return out, nil
}

type stubSpaceCompleter struct{}

func (stubSpaceCompleter) CompleteText(_ context.Context, _, _, _, _, _ string, _ int) (string, error) {
	return "Contextual summary for failover documentation.", nil
}

func TestSpaceSearch_ParentChildDeduplicationRerankContextBBoxesAndCitations(t *testing.T) {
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

	spaceStore := spaces.NewStore(pool)
	spaceSvc := spaces.NewService(spaceStore, newMemSpaceS3(), spaces.NewConverter("", nil)).
		WithReranker(stubSpaceReranker{}).
		WithTextCompleter(stubSpaceCompleter{})

	rerankRoute := "bge-reranker"
	contextRoute := "context-helper"
	if _, err := spaceStore.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		RerankModelRoute:  &rerankRoute,
		ContextModelRoute: &contextRoute,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	viewer := spaces.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}
	sp, err := spaceSvc.CreateSpace(ctx, viewer, "Reliability Playbooks", "Failover procedures", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}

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

	doc, err := spaceSvc.CreateMarkdownDocument(ctx, viewer, sp.ID, spaces.CreateMarkdownInput{
		Title:    "Cluster Failover Guide",
		Filename: "failover.md",
		Content:  section1.String() + "\n" + section2,
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument: %v", err)
	}

	var chunk0ID string
	var parentZeroCount int
	if err := pool.QueryRow(ctx,
		`SELECT id::text FROM space_chunks WHERE document_id = $1::uuid AND chunk_index = 0`,
		doc.ID,
	).Scan(&chunk0ID); err != nil {
		t.Fatalf("query chunk 0: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM space_chunks WHERE document_id = $1::uuid AND parent_index = 0`,
		doc.ID,
	).Scan(&parentZeroCount); err != nil {
		t.Fatalf("count parent 0 chunks: %v", err)
	}
	if parentZeroCount < 2 {
		t.Fatalf("expected >= 2 child chunks sharing parent_index=0, got %d", parentZeroCount)
	}

	if _, err := pool.Exec(ctx,
		`UPDATE space_chunks SET bboxes = '[{"page":2,"l":0.1,"t":0.2,"r":0.85,"b":0.35}]'::jsonb WHERE id = $1::uuid`,
		chunk0ID,
	); err != nil {
		t.Fatalf("seed bboxes: %v", err)
	}

	actor := &mcptools.ActorIdentity{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}
	h := mcptools.NewHandler(mcptools.Deps{Spaces: spaceSvc})

	var searchDesc string
	for _, def := range h.RestateToolDefinitions(actor) {
		if def.Name == "spaces_search" {
			searchDesc = def.Description
		}
	}
	for _, want := range []string{"reranked", "parent-section", "page"} {
		if !strings.Contains(strings.ToLower(searchDesc), want) {
			t.Fatalf("expected spaces_search description to mention %q, got %q", want, searchDesc)
		}
	}

	argsJSON, _ := json.Marshal(map[string]any{
		"query": "aurora-failover",
		"limit": 10,
	})
	res := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{
		Name:      "spaces_search",
		Arguments: string(argsJSON),
	})
	if res.IsError {
		t.Fatalf("spaces_search error: %s", res.Content)
	}

	var parsed struct {
		Hits []struct {
			DocumentID       string             `json:"document_id"`
			ChunkIndex       int                `json:"chunk_index"`
			PageNumber       *int               `json:"page_number"`
			ParentIndex      *int               `json:"parent_index"`
			ParentContent    string             `json:"parent_content"`
			ContextPrefix    string             `json:"context_prefix"`
			BBoxes           []spaces.ChunkBBox `json:"bboxes"`
			Content          string             `json:"content"`
			Snippet          string             `json:"snippet"`
			RerankScore      *float64           `json:"rerank_score"`
			CitationMarkdown string             `json:"citation_markdown"`
		} `json:"hits"`
	}
	if err := json.Unmarshal([]byte(res.Content), &parsed); err != nil {
		t.Fatalf("decode spaces_search response: %v", err)
	}
	var rawResp struct {
		Hits []map[string]any `json:"hits"`
	}
	if err := json.Unmarshal([]byte(res.Content), &rawResp); err != nil {
		t.Fatalf("decode raw spaces_search response: %v", err)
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
			wantCite := fmt.Sprintf("[Cluster Failover Guide](/spaces/%s/doc/%s?chunk=%d&page=%d)", sp.ID, doc.ID, hit.ChunkIndex, *hit.PageNumber)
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

func TestSpaceMCPTools_AutoSearchFilteringAndPromptTag(t *testing.T) {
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

	spaceStore := spaces.NewStore(pool)
	spaceSvc := spaces.NewService(spaceStore, newMemSpaceS3(), spaces.NewConverter("", nil))
	viewer := spaces.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}

	autoSpace, err := spaceSvc.CreateSpace(ctx, viewer, "Active Docs", "Always searched", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace auto: %v", err)
	}
	archiveSpace, err := spaceSvc.CreateSpace(ctx, viewer, "Legacy Archive", "Historical notes", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace archive: %v", err)
	}
	falseVal := false
	if _, err := spaceSvc.UpdateSpace(ctx, viewer, archiveSpace.ID, spaces.UpdateSpaceInput{
		AutoSearch: &falseVal,
	}); err != nil {
		t.Fatalf("UpdateSpace auto_search=false: %v", err)
	}

	autoDoc, err := spaceSvc.CreateMarkdownDocument(ctx, viewer, autoSpace.ID, spaces.CreateMarkdownInput{
		Title:   "Current Protocol",
		Content: "# Current Protocol\n\nQuantum telemetry calibration uses phase-locked sampling.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument auto: %v", err)
	}
	archiveDoc, err := spaceSvc.CreateMarkdownDocument(ctx, viewer, archiveSpace.ID, spaces.CreateMarkdownInput{
		Title:   "Deprecated Protocol",
		Content: "# Deprecated Protocol\n\nQuantum telemetry calibration originally used legacy polling.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument archive: %v", err)
	}

	actor := &mcptools.ActorIdentity{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}
	h := mcptools.NewHandler(mcptools.Deps{Spaces: spaceSvc})

	// 1. Unscoped spaces_search excludes auto_search=false space.
	unscopedArgs, _ := json.Marshal(map[string]any{"query": "Quantum telemetry calibration"})
	unscopedRes := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{
		Name:      "spaces_search",
		Arguments: string(unscopedArgs),
	})
	if unscopedRes.IsError {
		t.Fatalf("unscoped spaces_search error: %s", unscopedRes.Content)
	}
	if !strings.Contains(unscopedRes.Content, autoDoc.ID) {
		t.Fatalf("expected autoDoc (%s) in unscoped search, got: %s", autoDoc.ID, unscopedRes.Content)
	}
	if strings.Contains(unscopedRes.Content, archiveDoc.ID) {
		t.Fatalf("expected auto_search=false archiveDoc (%s) excluded from unscoped search, got: %s", archiveDoc.ID, unscopedRes.Content)
	}

	// 2. Explicitly passing archiveSpace in space_ids includes archiveDoc.
	scopedArgs, _ := json.Marshal(map[string]any{
		"query":     "Quantum telemetry calibration",
		"space_ids": []string{archiveSpace.ID},
	})
	scopedRes := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{
		Name:      "spaces_search",
		Arguments: string(scopedArgs),
	})
	if scopedRes.IsError {
		t.Fatalf("scoped spaces_search error: %s", scopedRes.Content)
	}
	if !strings.Contains(scopedRes.Content, archiveDoc.ID) {
		t.Fatalf("expected archiveDoc (%s) in explicitly scoped search, got: %s", archiveDoc.ID, scopedRes.Content)
	}

	// 3. When archiveSpace is @-tagged via actor.SpaceRefs, unscoped spaces_search includes it too!
	taggedActor := *actor
	taggedActor.SpaceRefs = []mcptools.SpaceRefPrompt{{Kind: "space", ID: archiveSpace.ID, Label: "Legacy Archive"}}
	taggedRes := h.ExecuteRestateTool(ctx, &taggedActor, agentloop.ToolCall{
		Name:      "spaces_search",
		Arguments: string(unscopedArgs),
	})
	if taggedRes.IsError {
		t.Fatalf("tagged unscoped spaces_search error: %s", taggedRes.Content)
	}
	if !strings.Contains(taggedRes.Content, archiveDoc.ID) || !strings.Contains(taggedRes.Content, autoDoc.ID) {
		t.Fatalf("expected both autoDoc and @-tagged archiveDoc in unscoped search, got: %s", taggedRes.Content)
	}

	// 4. BuildSpacesPromptSection tags auto_search=false space as on-demand.
	prompt := h.BuildSpacesPromptSection(ctx, actor, nil, nil)
	if !strings.Contains(prompt, "(on-demand; pass space_ids to search)") {
		t.Fatalf("expected prompt section to tag on-demand space:\n%s", prompt)
	}
	for _, line := range strings.Split(prompt, "\n") {
		if strings.Contains(line, "Active Docs") && strings.Contains(line, "on-demand") {
			t.Fatalf("auto_search=true space should not be tagged on-demand: %q", line)
		}
		if strings.Contains(line, "Legacy Archive") && !strings.Contains(line, "(on-demand; pass space_ids to search)") {
			t.Fatalf("auto_search=false space missing on-demand tag: %q", line)
		}
	}
}

func TestSpaceMCPTools_AgentWritableDoubleGateAndVersioning(t *testing.T) {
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

	spaceStore := spaces.NewStore(pool)
	spaceSvc := spaces.NewService(spaceStore, newMemSpaceS3(), spaces.NewConverter("", nil))
	adminViewer := spaces.Viewer{OrgID: orgID, UserID: adminID, Email: "admin@example.com", Role: "admin"}

	sp, err := spaceSvc.CreateSpace(ctx, adminViewer, "Ops Wiki", "Operational runbooks", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_access (space_id, user_id, level) VALUES ($1, $2, 'edit')`,
		sp.ID, editorID,
	); err != nil {
		t.Fatalf("grant editor: %v", err)
	}

	seedDoc, err := spaceSvc.CreateMarkdownDocument(ctx, adminViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Seed Runbook",
		Content: "# Seed Runbook\n\nInitial version.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument seed: %v", err)
	}

	adminActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: adminID, Email: "admin@example.com", Role: "admin"}
	editorActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: editorID, Email: "editor@example.com", Role: "member"}
	readerActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: readerID, Email: "reader@example.com", Role: "member"}

	h := mcptools.NewHandler(mcptools.Deps{Spaces: spaceSvc})

	// ToolPolicy.Allows covers both write tools under DisableSpaceTools.
	disabledPolicy := agentloop.ToolPolicy{DisableSpaceTools: true}
	for _, toolName := range []string{"space_create_document", "space_update_document"} {
		if disabledPolicy.Allows("guild-tools", toolName) {
			t.Fatalf("ToolPolicy with DisableSpaceTools=true must deny %s", toolName)
		}
	}

	// Definitions include both write tools when enabled.
	defs := h.RestateToolDefinitions(adminActor)
	seenDefs := make(map[string]bool, len(defs))
	for _, d := range defs {
		seenDefs[d.Name] = true
	}
	for _, name := range []string{"space_create_document", "space_update_document"} {
		if !seenDefs[name] {
			t.Fatalf("expected %q in RestateToolDefinitions", name)
		}
	}

	// 1. Gate 1: When agent_writable == false (default), BOTH tools FAIL even for org admin.
	createArgs, _ := json.Marshal(map[string]any{
		"space_id": sp.ID,
		"title":    "Blocked Doc",
		"content":  "# Blocked",
	})
	res := h.ExecuteRestateTool(ctx, adminActor, agentloop.ToolCall{
		Name:      "space_create_document",
		Arguments: string(createArgs),
	})
	if !res.IsError || !strings.Contains(res.Content, "space is read-only for agents") {
		t.Fatalf("expected agent_writable=false create error for admin, got %+v", res)
	}

	updateArgs, _ := json.Marshal(map[string]any{
		"space_id":    sp.ID,
		"document_id": seedDoc.ID,
		"content":     "# Updated Blocked",
	})
	res = h.ExecuteRestateTool(ctx, adminActor, agentloop.ToolCall{
		Name:      "space_update_document",
		Arguments: string(updateArgs),
	})
	if !res.IsError || !strings.Contains(res.Content, "space is read-only for agents") {
		t.Fatalf("expected agent_writable=false update error for admin, got %+v", res)
	}

	// Enable agent_writable on the space.
	trueVal := true
	if _, err := spaceSvc.UpdateSpace(ctx, adminViewer, sp.ID, spaces.UpdateSpaceInput{
		AgentWritable: &trueVal,
	}); err != nil {
		t.Fatalf("enable agent_writable: %v", err)
	}

	// 2. Gate 2: When agent_writable == true, reader (read-only org visibility) STILL FAILS both tools.
	res = h.ExecuteRestateTool(ctx, readerActor, agentloop.ToolCall{
		Name:      "space_create_document",
		Arguments: string(createArgs),
	})
	if !res.IsError || !strings.Contains(res.Content, "permission to edit") {
		t.Fatalf("expected permission error for read-only member create, got %+v", res)
	}
	res = h.ExecuteRestateTool(ctx, readerActor, agentloop.ToolCall{
		Name:      "space_update_document",
		Arguments: string(updateArgs),
	})
	if !res.IsError || !strings.Contains(res.Content, "permission to edit") {
		t.Fatalf("expected permission error for read-only member update, got %+v", res)
	}

	// Prompt annotates (editable) for editor but NOT for reader.
	editorPrompt := h.BuildSpacesPromptSection(ctx, editorActor, nil, nil)
	if !strings.Contains(editorPrompt, "(editable)") {
		t.Fatalf("expected (editable) in editor prompt:\n%s", editorPrompt)
	}
	readerPrompt := h.BuildSpacesPromptSection(ctx, readerActor, nil, nil)
	if strings.Contains(readerPrompt, "(editable)") {
		t.Fatalf("did not expect (editable) in read-only member prompt:\n%s", readerPrompt)
	}

	// spaces_list exposes agent_writable=true.
	listRes := h.ExecuteRestateTool(ctx, editorActor, agentloop.ToolCall{Name: "spaces_list", Arguments: `{}`})
	if listRes.IsError || !strings.Contains(listRes.Content, `"agent_writable":true`) {
		t.Fatalf("expected agent_writable=true in spaces_list output: %+v", listRes)
	}

	// 3. Both gates satisfied (agent_writable=true AND editor has edit access): create & update SUCCEED with immutable versions.
	createOKArgs, _ := json.Marshal(map[string]any{
		"space_id": sp.ID,
		"title":    "Incident Checklist",
		"content":  "# Incident Checklist\n\nStep 1: Verify alerts.",
	})
	createRes := h.ExecuteRestateTool(ctx, editorActor, agentloop.ToolCall{
		Name:      "space_create_document",
		Arguments: string(createOKArgs),
	})
	if createRes.IsError {
		t.Fatalf("editor space_create_document failed: %s", createRes.Content)
	}
	var createdOut struct {
		DocumentID       string `json:"document_id"`
		VersionNum       int    `json:"version_num"`
		Title            string `json:"title"`
		URL              string `json:"url"`
		CitationMarkdown string `json:"citation_markdown"`
	}
	if err := json.Unmarshal([]byte(createRes.Content), &createdOut); err != nil {
		t.Fatalf("decode create output: %v", err)
	}
	wantCreateURL := "/spaces/" + sp.ID + "/doc/" + createdOut.DocumentID
	if createdOut.DocumentID == "" || createdOut.VersionNum != 1 || createdOut.Title != "Incident Checklist" ||
		createdOut.URL != wantCreateURL || createdOut.CitationMarkdown != "[Incident Checklist]("+wantCreateURL+")" {
		t.Fatalf("unexpected create output: %+v", createdOut)
	}

	// Immediate update by the same editor MUST create immutable v2 (Coalesce: false) and update title.
	updateOKArgs, _ := json.Marshal(map[string]any{
		"space_id":    sp.ID,
		"document_id": createdOut.DocumentID,
		"title":       "Incident Checklist v2",
		"content":     "# Incident Checklist v2\n\nStep 1: Verify alerts.\nStep 2: Page on-call.",
	})
	updateRes := h.ExecuteRestateTool(ctx, editorActor, agentloop.ToolCall{
		Name:      "space_update_document",
		Arguments: string(updateOKArgs),
	})
	if updateRes.IsError {
		t.Fatalf("editor space_update_document failed: %s", updateRes.Content)
	}
	var updatedOut struct {
		DocumentID       string `json:"document_id"`
		VersionNum       int    `json:"version_num"`
		Title            string `json:"title"`
		URL              string `json:"url"`
		CitationMarkdown string `json:"citation_markdown"`
	}
	if err := json.Unmarshal([]byte(updateRes.Content), &updatedOut); err != nil {
		t.Fatalf("decode update output: %v", err)
	}
	if updatedOut.VersionNum != 2 || updatedOut.Title != "Incident Checklist v2" ||
		updatedOut.URL != wantCreateURL || updatedOut.CitationMarkdown != "[Incident Checklist v2]("+wantCreateURL+")" {
		t.Fatalf("expected immutable v2 with updated title and url, got %+v", updatedOut)
	}

	detail, err := spaceSvc.GetDocumentDetail(ctx, adminViewer, sp.ID, createdOut.DocumentID)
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

func TestSpaceMCPTools_ProjectWorkspaceSpaceIntegration(t *testing.T) {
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
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	spaceStore := spaces.NewStore(pool)
	spaceSvc := spaces.NewService(spaceStore, newMemSpaceS3(), spaces.NewConverter("", nil))
	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}

	// Create a private, agent-writable, on-demand standalone Space and link it to the project at creation time.
	linkedSpace, err := spaceSvc.CreateSpace(ctx, aliceViewer, "Q3 Cloud Launch Docs", "", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	autoOff := false
	writableOn := true
	if _, err := spaceSvc.UpdateSpace(ctx, aliceViewer, linkedSpace.ID, spaces.UpdateSpaceInput{
		AutoSearch:    &autoOff,
		AgentWritable: &writableOn,
	}); err != nil {
		t.Fatalf("UpdateSpace: %v", err)
	}

	projStore := projects.NewStore(pool)
	proj, err := projStore.CreateWithOptions(ctx, orgID, aliceID, projects.CreateOptions{
		Name:     "Q3 Cloud Launch",
		SpaceIDs: []string{linkedSpace.ID},
	})
	if err != nil {
		t.Fatalf("Create cloud project: %v", err)
	}
	if proj.SpaceID != nil {
		t.Fatalf("expected nil legacy space_id, got %+v", proj.SpaceID)
	}
	projSpaceID := linkedSpace.ID

	h := mcptools.NewHandler(mcptools.Deps{Spaces: spaceSvc, Projects: projStore})

	aliceBoundActor := &mcptools.ActorIdentity{
		OrgID:     orgID,
		UserID:    aliceID,
		Email:     "alice@example.com",
		Role:      "member",
		ProjectID: proj.ID,
	}
	aliceUnboundActor := &mcptools.ActorIdentity{
		OrgID:  orgID,
		UserID: aliceID,
		Email:  "alice@example.com",
		Role:   "member",
	}

	// 1. Bound turn's spaces_list includes the linked standalone Space marked linked_to_project=true and agent_writable=true.
	listRes := h.ExecuteRestateTool(ctx, aliceBoundActor, agentloop.ToolCall{Name: "spaces_list", Arguments: `{}`})
	if listRes.IsError {
		t.Fatalf("bound spaces_list error: %s", listRes.Content)
	}
	var listOut struct {
		Spaces []struct {
			ID              string `json:"id"`
			Name            string `json:"name"`
			Kind            string `json:"kind"`
			AgentWritable   bool   `json:"agent_writable"`
			LinkedToProject bool   `json:"linked_to_project"`
		} `json:"spaces"`
	}
	if err := json.Unmarshal([]byte(listRes.Content), &listOut); err != nil {
		t.Fatalf("decode spaces_list: %v", err)
	}
	if len(listOut.Spaces) != 1 || listOut.Spaces[0].ID != projSpaceID || listOut.Spaces[0].Kind != spaces.KindStandalone || !listOut.Spaces[0].AgentWritable || !listOut.Spaces[0].LinkedToProject {
		t.Fatalf("expected linked standalone space in bound spaces_list, got %+v", listOut.Spaces)
	}

	// 2. Agent can create & update Markdown docs directly in the linked Space.
	createArgs, _ := json.Marshal(map[string]any{
		"space_id": projSpaceID,
		"title":    "Launch Brief",
		"content":  "# Launch Brief\n\nTarget region is eu-central with canary rollout at 10 percent.",
	})
	createRes := h.ExecuteRestateTool(ctx, aliceBoundActor, agentloop.ToolCall{
		Name:      "space_create_document",
		Arguments: string(createArgs),
	})
	if createRes.IsError {
		t.Fatalf("project space_create_document failed: %s", createRes.Content)
	}
	var createdDoc struct {
		DocumentID string `json:"document_id"`
		SpaceID    string `json:"space_id"`
		URL        string `json:"url"`
	}
	if err := json.Unmarshal([]byte(createRes.Content), &createdDoc); err != nil {
		t.Fatalf("decode created project doc: %v", err)
	}
	if createdDoc.DocumentID == "" || createdDoc.SpaceID != projSpaceID || createdDoc.URL != "/spaces/"+projSpaceID+"/doc/"+createdDoc.DocumentID {
		t.Fatalf("unexpected created project doc: %+v", createdDoc)
	}

	// 3. Unscoped spaces_search on the bound Turn automatically searches the linked Space (even though auto_search=false),
	//    while an unbound Turn does NOT return it in unscoped search.
	searchArgs, _ := json.Marshal(map[string]any{"query": "canary rollout eu-central"})
	boundSearch := h.ExecuteRestateTool(ctx, aliceBoundActor, agentloop.ToolCall{
		Name:      "spaces_search",
		Arguments: string(searchArgs),
	})
	if boundSearch.IsError {
		t.Fatalf("bound spaces_search failed: %s", boundSearch.Content)
	}
	if !strings.Contains(boundSearch.Content, createdDoc.DocumentID) {
		t.Fatalf("expected bound unscoped spaces_search to find linked doc %s, got: %s", createdDoc.DocumentID, boundSearch.Content)
	}

	unboundSearch := h.ExecuteRestateTool(ctx, aliceUnboundActor, agentloop.ToolCall{
		Name:      "spaces_search",
		Arguments: string(searchArgs),
	})
	if unboundSearch.IsError {
		t.Fatalf("unbound spaces_search failed: %s", unboundSearch.Content)
	}
	if strings.Contains(unboundSearch.Content, createdDoc.DocumentID) {
		t.Fatalf("unbound unscoped spaces_search must not auto-search on-demand doc %s: %s", createdDoc.DocumentID, unboundSearch.Content)
	}

	// 4. Prompt section clearly highlights Linked Spaces for this Project, browsing guidance, and writability.
	prompt := h.BuildSpacesPromptSection(ctx, aliceBoundActor, nil, nil)
	for _, want := range []string{
		"Linked Spaces for this Project",
		"Q3 Cloud Launch Docs",
		projSpaceID,
		"[linked to project]",
		"(editable)",
		"space_list_documents",
		"/data/workspace",
		"space_create_document",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("bound prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestSpaceMCPTools_ListDocumentsAndCreateWithPath(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	for _, u := range []struct {
		id, email, role string
	}{
		{aliceID, "alice@example.com", "admin"},
		{bobID, "bob@example.com", "member"},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, $3, '', $4)`,
			u.id, orgID, u.email, u.role,
		); err != nil {
			t.Fatalf("insert user %s: %v", u.email, err)
		}
	}

	spaceStore := spaces.NewStore(pool)
	spaceSvc := spaces.NewService(spaceStore, newMemSpaceS3(), spaces.NewConverter("", nil))
	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}

	sp, err := spaceSvc.CreateSpace(ctx, aliceViewer, "Product Specs", "Specs and architecture", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	trueVal := true
	if _, err := spaceSvc.UpdateSpace(ctx, aliceViewer, sp.ID, spaces.UpdateSpaceInput{
		AgentWritable: &trueVal,
	}); err != nil {
		t.Fatalf("enable agent_writable: %v", err)
	}

	rootDoc, err := spaceSvc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:    "Overview",
		Filename: "overview.md",
		Content:  "# Overview\n\nTop-level index.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument root: %v", err)
	}

	h := mcptools.NewHandler(mcptools.Deps{Spaces: spaceSvc})
	aliceActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}
	bobActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: bobID, Email: "bob@example.com", Role: "member"}

	// 1. space_create_document with nested path automatically creates folders ("specs/v2").
	createNestedArgs, _ := json.Marshal(map[string]any{
		"space_id": sp.ID,
		"path":     "/specs/v2/",
		"title":    "API Contract",
		"filename": "api-contract.md",
		"content":  "# API Contract\n\nEndpoints for v2.",
	})
	createRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "space_create_document",
		Arguments: string(createNestedArgs),
	})
	if createRes.IsError {
		t.Fatalf("space_create_document with path failed: %s", createRes.Content)
	}
	var createdNested struct {
		DocumentID string  `json:"document_id"`
		SpaceID    string  `json:"space_id"`
		FolderID   *string `json:"folder_id"`
		URL        string  `json:"url"`
	}
	if err := json.Unmarshal([]byte(createRes.Content), &createdNested); err != nil {
		t.Fatalf("decode nested create: %v", err)
	}
	if createdNested.DocumentID == "" || createdNested.FolderID == nil || *createdNested.FolderID == "" {
		t.Fatalf("expected created nested doc to have folder_id, got %+v", createdNested)
	}
	if createdNested.URL != "/spaces/"+sp.ID+"/doc/"+createdNested.DocumentID {
		t.Fatalf("unexpected url: %s", createdNested.URL)
	}

	// Create a second doc in "specs" so we have folders + documents at multiple levels.
	createSpecsArgs, _ := json.Marshal(map[string]any{
		"space_id": sp.ID,
		"path":     "specs",
		"title":    "Specs Index",
		"filename": "index.md",
		"content":  "# Specs Index\n\nAll specs.",
	})
	createSpecsRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "space_create_document",
		Arguments: string(createSpecsArgs),
	})
	if createSpecsRes.IsError {
		t.Fatalf("space_create_document in specs failed: %s", createSpecsRes.Content)
	}

	type listDocumentsResp struct {
		SpaceID        string `json:"space_id"`
		SpaceName      string `json:"space_name"`
		Path           string `json:"path"`
		TotalDocuments *int   `json:"total_documents"`
		Folders        []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Path string `json:"path"`
		} `json:"folders"`
		Documents []struct {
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
		} `json:"documents"`
	}

	// 2. Root listing (path="" and path="/") returns direct child folders, root docs, and total_documents=3.
	for _, rootPath := range []string{"", "/"} {
		args, _ := json.Marshal(map[string]any{"space_id": sp.ID, "path": rootPath})
		res := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
			Name:      "space_list_documents",
			Arguments: string(args),
		})
		if res.IsError {
			t.Fatalf("space_list_documents(%q) error: %s", rootPath, res.Content)
		}
		var out listDocumentsResp
		if err := json.Unmarshal([]byte(res.Content), &out); err != nil {
			t.Fatalf("decode root listing: %v", err)
		}
		if out.Path != "" || out.TotalDocuments == nil || *out.TotalDocuments != 3 {
			t.Fatalf("expected root path=\"\" and total_documents=3, got path=%q total=%v", out.Path, out.TotalDocuments)
		}
		if len(out.Folders) != 1 || out.Folders[0].Name != "specs" || out.Folders[0].Path != "specs" {
			t.Fatalf("expected 1 root folder 'specs', got %+v", out.Folders)
		}
		if len(out.Documents) != 1 || out.Documents[0].ID != rootDoc.ID || out.Documents[0].Path != "overview.md" ||
			out.Documents[0].URL != "/spaces/"+sp.ID+"/doc/"+rootDoc.ID || !out.Documents[0].IsMarkdown {
			t.Fatalf("unexpected root documents: %+v", out.Documents)
		}
	}

	// 3. Nested folder listing with case-insensitive path ("SPECS/V2") resolves cleanly.
	nestedArgs, _ := json.Marshal(map[string]any{"space_id": sp.ID, "path": "SPECS/V2"})
	nestedRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "space_list_documents",
		Arguments: string(nestedArgs),
	})
	if nestedRes.IsError {
		t.Fatalf("space_list_documents(SPECS/V2) error: %s", nestedRes.Content)
	}
	var nestedOut listDocumentsResp
	if err := json.Unmarshal([]byte(nestedRes.Content), &nestedOut); err != nil {
		t.Fatalf("decode nested listing: %v", err)
	}
	if nestedOut.Path != "specs/v2" || nestedOut.TotalDocuments != nil {
		t.Fatalf("expected canonical path 'specs/v2' and omitted total_documents, got path=%q total=%v", nestedOut.Path, nestedOut.TotalDocuments)
	}
	if len(nestedOut.Folders) != 0 {
		t.Fatalf("expected 0 child folders inside specs/v2, got %+v", nestedOut.Folders)
	}
	if len(nestedOut.Documents) != 1 || nestedOut.Documents[0].ID != createdNested.DocumentID ||
		nestedOut.Documents[0].Path != "specs/v2/api-contract.md" ||
		nestedOut.Documents[0].URL != "/spaces/"+sp.ID+"/doc/"+createdNested.DocumentID {
		t.Fatalf("unexpected nested documents: %+v", nestedOut.Documents)
	}

	// 4. Intermediate folder listing ("specs") returns both child folder ("specs/v2") and document ("specs/index.md").
	midArgs, _ := json.Marshal(map[string]any{"space_id": sp.ID, "path": "/specs/"})
	midRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "space_list_documents",
		Arguments: string(midArgs),
	})
	if midRes.IsError {
		t.Fatalf("space_list_documents(/specs/) error: %s", midRes.Content)
	}
	var midOut listDocumentsResp
	if err := json.Unmarshal([]byte(midRes.Content), &midOut); err != nil {
		t.Fatalf("decode mid listing: %v", err)
	}
	if len(midOut.Folders) != 1 || midOut.Folders[0].Path != "specs/v2" ||
		len(midOut.Documents) != 1 || midOut.Documents[0].Path != "specs/index.md" {
		t.Fatalf("unexpected mid folder listing: %+v", midOut)
	}

	// 5. Invalid path returns a helpful error naming the missing path and listing available folder paths.
	badArgs, _ := json.Marshal(map[string]any{"space_id": sp.ID, "path": "specs/nonexistent"})
	badRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "space_list_documents",
		Arguments: string(badArgs),
	})
	if !badRes.IsError {
		t.Fatalf("expected error for missing path, got %+v", badRes)
	}
	for _, want := range []string{"specs/nonexistent", "specs", "specs/v2"} {
		if !strings.Contains(badRes.Content, want) {
			t.Fatalf("expected missing-path error to mention %q, got %q", want, badRes.Content)
		}
	}

	// 6. Access control: Bob cannot browse Alice's private space.
	bobArgs, _ := json.Marshal(map[string]any{"space_id": sp.ID})
	bobRes := h.ExecuteRestateTool(ctx, bobActor, agentloop.ToolCall{
		Name:      "space_list_documents",
		Arguments: string(bobArgs),
	})
	if !bobRes.IsError {
		t.Fatalf("expected bob access to alice's private space to fail, got %+v", bobRes)
	}
}

func TestSpaceMCPTools_SearchSingularSpaceID(t *testing.T) {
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

	spaceStore := spaces.NewStore(pool)
	spaceSvc := spaces.NewService(spaceStore, newMemSpaceS3(), spaces.NewConverter("", nil))
	projStore := projects.NewStore(pool)

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}
	standalone, err := spaceSvc.CreateSpace(ctx, aliceViewer, "Company Docs", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	standaloneDoc, err := spaceSvc.CreateMarkdownDocument(ctx, aliceViewer, standalone.ID, spaces.CreateMarkdownInput{
		Title:   "Standalone Pulsar Note",
		Content: "# Standalone\n\nShared pulsar telemetry metric in standalone space.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument standalone: %v", err)
	}

	projSpace, err := spaceSvc.CreateSpace(ctx, aliceViewer, "Pulsar Project Docs", "", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace pulsar: %v", err)
	}
	if _, err := projStore.CreateWithOptions(ctx, orgID, aliceID, projects.CreateOptions{
		Name:     "Pulsar Project",
		SpaceIDs: []string{projSpace.ID},
		IsAdmin:  true,
	}); err != nil {
		t.Fatalf("Create project: %v", err)
	}
	projSpaceID := projSpace.ID
	projDoc, err := spaceSvc.CreateMarkdownDocument(ctx, aliceViewer, projSpaceID, spaces.CreateMarkdownInput{
		Title:   "Project Pulsar Spec",
		Content: "# Project\n\nShared pulsar telemetry metric inside project space.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument project: %v", err)
	}

	h := mcptools.NewHandler(mcptools.Deps{Spaces: spaceSvc})
	aliceActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}

	// 1. Verify spaces_search schema declares optional singular space_id string parameter.
	var foundSpaceIDProp bool
	for _, def := range h.RestateToolDefinitions(aliceActor) {
		if def.Name == "spaces_search" {
			var schema struct {
				Properties map[string]map[string]any `json:"properties"`
			}
			if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
				t.Fatalf("unmarshal spaces_search InputSchema: %v", err)
			}
			if spProp, ok := schema.Properties["space_id"]; ok && spProp["type"] == "string" {
				foundSpaceIDProp = true
			}
		}
	}
	if !foundSpaceIDProp {
		t.Fatalf("spaces_search tool schema missing space_id string property")
	}

	// 2. Singular space_id targeting the Project Space returns ONLY the Project Space doc.
	projArgs, _ := json.Marshal(map[string]any{
		"query":    "pulsar telemetry",
		"space_id": projSpaceID,
	})
	projRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "spaces_search",
		Arguments: string(projArgs),
	})
	if projRes.IsError {
		t.Fatalf("spaces_search(space_id=project) error: %s", projRes.Content)
	}
	var out struct {
		Hits []struct {
			DocumentID string `json:"document_id"`
			SpaceID    string `json:"space_id"`
		} `json:"hits"`
	}
	if err := json.Unmarshal([]byte(projRes.Content), &out); err != nil {
		t.Fatalf("decode project search: %v", err)
	}
	if len(out.Hits) != 1 || out.Hits[0].DocumentID != projDoc.ID || out.Hits[0].SpaceID != projSpaceID {
		t.Fatalf("expected only project doc hit for space_id=%s, got %+v", projSpaceID, out.Hits)
	}

	// 3. Singular space_id combined with space_ids deduplicates and searches the union.
	unionArgs, _ := json.Marshal(map[string]any{
		"query":     "pulsar telemetry",
		"space_id":  projSpaceID,
		"space_ids": []string{standalone.ID, projSpaceID},
	})
	unionRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "spaces_search",
		Arguments: string(unionArgs),
	})
	if unionRes.IsError {
		t.Fatalf("spaces_search(space_id+space_ids) error: %s", unionRes.Content)
	}
	out.Hits = nil
	if err := json.Unmarshal([]byte(unionRes.Content), &out); err != nil {
		t.Fatalf("decode union search: %v", err)
	}
	if len(out.Hits) != 2 {
		t.Fatalf("expected 2 hits across union of space_id and space_ids, got %d: %+v", len(out.Hits), out.Hits)
	}
	gotDocs := map[string]bool{}
	for _, hit := range out.Hits {
		gotDocs[hit.DocumentID] = true
	}
	if !gotDocs[standaloneDoc.ID] || !gotDocs[projDoc.ID] {
		t.Fatalf("union search missing expected docs: got %+v", gotDocs)
	}
}

func TestSpaceReadDocument_ChunkZeroDistinctFromOmitted(t *testing.T) {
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

	spaceStore := spaces.NewStore(pool)
	spaceSvc := spaces.NewService(spaceStore, newMemSpaceS3(), spaces.NewConverter("", nil))
	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}

	sp, err := spaceSvc.CreateSpace(ctx, aliceViewer, "Handbook", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	doc, err := spaceSvc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Chunked Handbook",
		Content: "# Zero\n\nAlpha chunk zero.\n\n## One\n\nBeta chunk one.\n\n## Two\n\nGamma chunk two.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument: %v", err)
	}
	if doc.CurrentVersionID == nil {
		t.Fatalf("expected current_version_id")
	}
	if err := spaceStore.ReplaceDocumentChunks(ctx, orgID, sp.ID, doc.ID, *doc.CurrentVersionID, doc.SHA256, []spaces.ChunkDraft{
		{ChunkIndex: 0, HeadingPath: "Zero", Content: "Alpha chunk zero."},
		{ChunkIndex: 1, HeadingPath: "One", Content: "Beta chunk one."},
		{ChunkIndex: 2, HeadingPath: "Two", Content: "Gamma chunk two."},
	}, 1, "", 0); err != nil {
		t.Fatalf("ReplaceDocumentChunks: %v", err)
	}

	h := mcptools.NewHandler(mcptools.Deps{Spaces: spaceSvc})
	aliceActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}

	// Explicit start_chunk: 0, end_chunk: 0 must return ONLY chunk 0 with end_chunk == 0.
	zeroArgs, _ := json.Marshal(map[string]any{
		"document_id": doc.ID,
		"start_chunk": 0,
		"end_chunk":   0,
	})
	zeroRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "space_read_document",
		Arguments: string(zeroArgs),
	})
	if zeroRes.IsError {
		t.Fatalf("space_read_document(0,0) error: %s", zeroRes.Content)
	}
	var out struct {
		StartChunk       int    `json:"start_chunk"`
		EndChunk         int    `json:"end_chunk"`
		Content          string `json:"content"`
		URL              string `json:"url"`
		CitationMarkdown string `json:"citation_markdown"`
	}
	if err := json.Unmarshal([]byte(zeroRes.Content), &out); err != nil {
		t.Fatalf("decode space_read_document(0,0): %v", err)
	}
	if out.StartChunk != 0 || out.EndChunk != 0 {
		t.Fatalf("expected start_chunk=0 end_chunk=0, got %d..%d", out.StartChunk, out.EndChunk)
	}
	if !strings.Contains(out.Content, "Alpha chunk zero.") || strings.Contains(out.Content, "Beta chunk one.") {
		t.Fatalf("expected only chunk 0 content, got %q", out.Content)
	}
	if out.CitationMarkdown != "["+doc.Title+"]("+out.URL+"?chunk=0)" {
		t.Fatalf("expected explicit chunk-range read to include ?chunk=0, got %q", out.CitationMarkdown)
	}

	// Omitted start_chunk and end_chunk returns full document (end_chunk == 2) and omits ?chunk= in citation.
	fullArgs, _ := json.Marshal(map[string]any{
		"document_id": doc.ID,
	})
	fullRes := h.ExecuteRestateTool(ctx, aliceActor, agentloop.ToolCall{
		Name:      "space_read_document",
		Arguments: string(fullArgs),
	})
	if fullRes.IsError {
		t.Fatalf("space_read_document(full) error: %s", fullRes.Content)
	}
	out = struct {
		StartChunk       int    `json:"start_chunk"`
		EndChunk         int    `json:"end_chunk"`
		Content          string `json:"content"`
		URL              string `json:"url"`
		CitationMarkdown string `json:"citation_markdown"`
	}{}
	if err := json.Unmarshal([]byte(fullRes.Content), &out); err != nil {
		t.Fatalf("decode space_read_document(full): %v", err)
	}
	if out.StartChunk != 0 || out.EndChunk != 2 {
		t.Fatalf("expected full doc start_chunk=0 end_chunk=2, got %d..%d", out.StartChunk, out.EndChunk)
	}
	if !strings.Contains(out.Content, "Alpha chunk zero.") || !strings.Contains(out.Content, "Gamma chunk two.") {
		t.Fatalf("expected full document content, got %q", out.Content)
	}
	if out.CitationMarkdown != "["+doc.Title+"]("+out.URL+")" {
		t.Fatalf("expected full-document read citation to omit ?chunk=, got %q", out.CitationMarkdown)
	}
}

func TestSpaceMCPTools_ExcludeSoftDeleted(t *testing.T) {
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

	spaceStore := spaces.NewStore(pool)
	spaceSvc := spaces.NewService(spaceStore, newMemSpaceS3(), spaces.NewConverter("", nil))
	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}

	sp1, err := spaceSvc.CreateSpace(ctx, aliceViewer, "Active Space", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace sp1: %v", err)
	}
	sp2, err := spaceSvc.CreateSpace(ctx, aliceViewer, "Trashed Space", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace sp2: %v", err)
	}
	trueVal := true
	if _, err := spaceSvc.UpdateSpace(ctx, aliceViewer, sp1.ID, spaces.UpdateSpaceInput{AgentWritable: &trueVal}); err != nil {
		t.Fatalf("UpdateSpace sp1: %v", err)
	}
	if _, err := spaceSvc.UpdateSpace(ctx, aliceViewer, sp2.ID, spaces.UpdateSpaceInput{AgentWritable: &trueVal}); err != nil {
		t.Fatalf("UpdateSpace sp2: %v", err)
	}

	activeDoc, err := spaceSvc.CreateMarkdownDocument(ctx, aliceViewer, sp1.ID, spaces.CreateMarkdownInput{
		Title:   "Active Doc",
		Content: "# Active\n\nActive keyword_delta_771.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument activeDoc: %v", err)
	}
	trashedDoc, err := spaceSvc.CreateMarkdownDocument(ctx, aliceViewer, sp1.ID, spaces.CreateMarkdownInput{
		Title:   "Trashed Doc",
		Content: "# Trashed\n\nTrashed keyword_gamma_882.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument trashedDoc: %v", err)
	}
	if _, err := spaceSvc.CreateMarkdownDocument(ctx, aliceViewer, sp2.ID, spaces.CreateMarkdownInput{
		Title:   "Doc In Trashed Space",
		Content: "# Hidden\n\nHidden keyword_omega_993.",
	}); err != nil {
		t.Fatalf("CreateMarkdownDocument sp2: %v", err)
	}

	// Soft-delete trashedDoc and sp2.
	if err := spaceSvc.DeleteDocument(ctx, aliceViewer, sp1.ID, trashedDoc.ID, false); err != nil {
		t.Fatalf("DeleteDocument(soft): %v", err)
	}
	if err := spaceSvc.DeleteSpace(ctx, aliceViewer, sp2.ID, false); err != nil {
		t.Fatalf("DeleteSpace(soft): %v", err)
	}

	h := mcptools.NewHandler(mcptools.Deps{Spaces: spaceSvc})
	actor := &mcptools.ActorIdentity{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "admin"}

	// spaces_list returns only sp1 with document_count == 1.
	listRes := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{Name: "spaces_list", Arguments: `{}`})
	if listRes.IsError {
		t.Fatalf("spaces_list error: %s", listRes.Content)
	}
	var listOut struct {
		Spaces []struct {
			ID            string `json:"id"`
			DocumentCount int    `json:"document_count"`
		} `json:"spaces"`
	}
	if err := json.Unmarshal([]byte(listRes.Content), &listOut); err != nil {
		t.Fatalf("decode spaces_list: %v", err)
	}
	if len(listOut.Spaces) != 1 || listOut.Spaces[0].ID != sp1.ID || listOut.Spaces[0].DocumentCount != 1 {
		t.Fatalf("expected only active space with 1 active doc, got %+v", listOut.Spaces)
	}

	// space_list_documents on sp1 returns only activeDoc; on sp2 returns error.
	ls1Args, _ := json.Marshal(map[string]any{"space_id": sp1.ID})
	ls1Res := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{Name: "space_list_documents", Arguments: string(ls1Args)})
	if ls1Res.IsError {
		t.Fatalf("space_list_documents(sp1) error: %s", ls1Res.Content)
	}
	if !strings.Contains(ls1Res.Content, activeDoc.ID) || strings.Contains(ls1Res.Content, trashedDoc.ID) {
		t.Fatalf("space_list_documents leaked trashed doc: %s", ls1Res.Content)
	}

	ls2Args, _ := json.Marshal(map[string]any{"space_id": sp2.ID})
	ls2Res := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{Name: "space_list_documents", Arguments: string(ls2Args)})
	if !ls2Res.IsError {
		t.Fatalf("expected error listing trashed space sp2, got %s", ls2Res.Content)
	}

	// spaces_search excludes both trashedDoc and sp2.
	for _, kw := range []string{"keyword_gamma_882", "keyword_omega_993"} {
		sArgs, _ := json.Marshal(map[string]any{"query": kw})
		sRes := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{Name: "spaces_search", Arguments: string(sArgs)})
		if sRes.IsError {
			t.Fatalf("spaces_search(%s) error: %s", kw, sRes.Content)
		}
		var sOut struct {
			Hits []any `json:"hits"`
		}
		if err := json.Unmarshal([]byte(sRes.Content), &sOut); err != nil {
			t.Fatalf("decode spaces_search: %v", err)
		}
		if len(sOut.Hits) != 0 {
			t.Fatalf("expected 0 hits for trashed keyword %q, got %d", kw, len(sOut.Hits))
		}
	}

	// space_read_document and space_update_document reject trashedDoc; space_create_document rejects trashed sp2.
	readTrashedArgs, _ := json.Marshal(map[string]any{"document_id": trashedDoc.ID})
	if res := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{Name: "space_read_document", Arguments: string(readTrashedArgs)}); !res.IsError {
		t.Fatalf("expected error reading trashed doc, got %s", res.Content)
	}
	updTrashedArgs, _ := json.Marshal(map[string]any{"space_id": sp1.ID, "document_id": trashedDoc.ID, "content": "# Nope"})
	if res := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{Name: "space_update_document", Arguments: string(updTrashedArgs)}); !res.IsError {
		t.Fatalf("expected error updating trashed doc, got %s", res.Content)
	}
	createTrashedArgs, _ := json.Marshal(map[string]any{"space_id": sp2.ID, "title": "Nope", "content": "# Nope"})
	if res := h.ExecuteRestateTool(ctx, actor, agentloop.ToolCall{Name: "space_create_document", Arguments: string(createTrashedArgs)}); !res.IsError {
		t.Fatalf("expected error creating doc in trashed space, got %s", res.Content)
	}
}
