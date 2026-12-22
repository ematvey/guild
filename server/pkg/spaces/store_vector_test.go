package spaces

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

func TestSearchVectorQueryMatchesPartialHNSWIndex(t *testing.T) {
	scopePred := spaceScopePredicate("$5", "$7", "$9", "$10")

	q := searchVectorQuery(scopePred, 1024, true)
	if !strings.Contains(q, "AND c.embedding_dims = 1024") {
		t.Fatalf("expected literal embedding_dims = 1024 in searchVectorQuery:\n%s", q)
	}
	if !strings.Contains(q, "(c.embedding::vector(1024)) <=> $4::vector(1024)") {
		t.Fatalf("expected cast HNSW expression in searchVectorQuery:\n%s", q)
	}
	if !strings.Contains(q, "AND ($11::text = '' OR c.embedding_model = $11::text)") {
		t.Fatalf("expected embedding_model check in searchVectorQuery:\n%s", q)
	}

	// Without iterative_scan (pgvector < 0.8), keep uncast exact scan so filtered searches never underfill.
	qNoIter := searchVectorQuery(scopePred, 1024, false)
	if !strings.Contains(qNoIter, "c.embedding <=> $4::vector") || strings.Contains(qNoIter, "::vector(1024)") {
		t.Fatalf("expected uncast exact scan when useHNSWIndex=false:\n%s", qNoIter)
	}

	// Dimensions > 2000 fall back to uncast vector comparison (pgvector HNSW limit).
	qLarge := searchVectorQuery(scopePred, 3072, true)
	if !strings.Contains(qLarge, "AND c.embedding_dims = 3072") {
		t.Fatalf("expected literal embedding_dims = 3072 in large searchVectorQuery:\n%s", qLarge)
	}
	if !strings.Contains(qLarge, "c.embedding <=> $4::vector") || strings.Contains(qLarge, "::vector(3072)") {
		t.Fatalf("expected uncast vector comparison for dims > 2000:\n%s", qLarge)
	}
}

func TestPgvectorSupportsIterativeScan(t *testing.T) {
	cases := []struct {
		ver  string
		want bool
	}{
		{"0.8.0", true},
		{"0.8.7", true},
		{"0.8.0-rc1", true},
		{"0.9.0", true},
		{"1.0.0", true},
		{"0.7.4", false},
		{"0.6.0", false},
		{"", false},
		{"invalid", false},
	}
	for _, tc := range cases {
		if got := pgvectorSupportsIterativeScan(tc.ver); got != tc.want {
			t.Errorf("pgvectorSupportsIterativeScan(%q) = %v, want %v", tc.ver, got, tc.want)
		}
	}
}

func TestSearchVectorUsesHNSWIndexAndHandlesMixedDims(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	store := NewStore(pool)
	if !store.HasVectorExtension(ctx) {
		t.Skip("pgvector extension not available in test Postgres")
	}

	// Seed an org, user, space, and two documents with different embedding dimensions (4 and 8).
	var orgID, userID string
	if err := pool.QueryRow(ctx, `INSERT INTO orgs (name) VALUES ('HNSW Org') RETURNING id::text`).Scan(&orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (org_id, email, display_name, role) VALUES ($1::uuid, 'alice@example.com', 'Alice', 'admin') RETURNING id::text`,
		orgID,
	).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	sp, err := store.Create(ctx, orgID, userID, "HNSW Space", "", VisibilityOrg, true)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	doc4, ver4, err := store.CreateDocumentVersion(ctx, CreateDocumentVersionInput{
		OrgID:       orgID,
		SpaceID:     sp.ID,
		Title:       "Dim4 Doc",
		Filename:    "dim4.md",
		ContentType: "text/markdown",
		FileExt:     ".md",
		IsMarkdown:  true,
		UserID:      userID,
	})
	if err != nil {
		t.Fatalf("CreateDocumentVersion(doc4): %v", err)
	}
	if err := store.ReplaceDocumentChunks(ctx, orgID, sp.ID, doc4.ID, ver4.ID, "", []ChunkDraft{
		{ChunkIndex: 0, Content: "alpha vector chunk", Embedding: []float32{1, 0, 0, 0}},
		{ChunkIndex: 1, Content: "beta vector chunk", Embedding: []float32{0, 1, 0, 0}},
	}, 1, "bge-test", 4); err != nil {
		t.Fatalf("ReplaceDocumentChunks(doc4): %v", err)
	}
	if err := store.EnsureVectorIndex(ctx, 4); err != nil {
		t.Fatalf("EnsureVectorIndex(4): %v", err)
	}

	doc8, ver8, err := store.CreateDocumentVersion(ctx, CreateDocumentVersionInput{
		OrgID:       orgID,
		SpaceID:     sp.ID,
		Title:       "Dim8 Doc",
		Filename:    "dim8.md",
		ContentType: "text/markdown",
		FileExt:     ".md",
		IsMarkdown:  true,
		UserID:      userID,
	})
	if err != nil {
		t.Fatalf("CreateDocumentVersion(doc8): %v", err)
	}
	if err := store.ReplaceDocumentChunks(ctx, orgID, sp.ID, doc8.ID, ver8.ID, "", []ChunkDraft{
		{ChunkIndex: 0, Content: "eight dim chunk", Embedding: []float32{1, 0, 0, 0, 0, 0, 0, 0}},
	}, 1, "other-embed", 8); err != nil {
		t.Fatalf("ReplaceDocumentChunks(doc8): %v", err)
	}

	// 1. Live vector search must succeed with mixed-dimension rows present and rank the closest 4-dim chunk first.
	res, err := store.Search(ctx, orgID, userID, true, SearchRequest{
		Query: "alpha",
		Mode:  "vector",
		Limit: 5,
	}, []float32{0.99, 0.01, 0, 0}, "bge-test")
	if err != nil {
		t.Fatalf("Search(vector, dim=4): %v", err)
	}
	if len(res.Hits) != 2 {
		t.Fatalf("expected 2 dim-4 hits, got %d: %+v", len(res.Hits), res.Hits)
	}
	if res.Hits[0].DocumentID != doc4.ID || res.Hits[0].ChunkIndex != 0 {
		t.Fatalf("expected doc4 chunk 0 ranked first, got doc=%s chunk=%d", res.Hits[0].DocumentID, res.Hits[0].ChunkIndex)
	}

	// 2. EXPLAIN with seqscan/bitmapscan/sort disabled must prove PostgreSQL can match space_chunks_embedding_hnsw_d4_idx.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin explain tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, setting := range []string{
		`SET LOCAL enable_seqscan = off`,
		`SET LOCAL enable_bitmapscan = off`,
		`SET LOCAL enable_sort = off`,
	} {
		if _, err := tx.Exec(ctx, setting); err != nil {
			t.Fatalf("%s: %v", setting, err)
		}
	}
	scopePred := spaceScopePredicate("$5", "$7", "$9", "$10")
	explainSQL := "EXPLAIN (FORMAT TEXT) " + searchVectorQuery(scopePred, 4, true)
	rows, err := tx.Query(ctx, explainSQL,
		orgID, true, userID, FormatVectorLiteral([]float32{1, 0, 0, 0}),
		uuidSliceArg(nil), uuidSliceArg(nil), uuidSliceArg(nil), 5, false, uuidSliceArg(nil), "bge-test",
	)
	if err != nil {
		t.Fatalf("EXPLAIN searchVectorQuery: %v", err)
	}
	var planLines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			t.Fatalf("scan explain: %v", err)
		}
		planLines = append(planLines, line)
	}
	rows.Close()
	plan := strings.Join(planLines, "\n")
	wantIdx := fmt.Sprintf("space_chunks_embedding_hnsw_d%d_idx", 4)
	if !strings.Contains(plan, wantIdx) {
		t.Fatalf("expected EXPLAIN plan to use HNSW index %q, got:\n%s", wantIdx, plan)
	}
}
