package spaces

import (
	"strings"
	"testing"
)

func TestSearchVectorQueryIncludesEmbeddingModelFilter(t *testing.T) {
	q := searchVectorQuery(spaceScopePredicate("$6", "$8", "$10", "$11"))
	if !strings.Contains(q, "AND c.embedding_dims = $5") {
		t.Fatalf("expected embedding_dims check in searchVectorQuery:\n%s", q)
	}
	if !strings.Contains(q, "AND ($12::text = '' OR c.embedding_model = $12::text)") {
		t.Fatalf("expected embedding_model check in searchVectorQuery:\n%s", q)
	}
}
