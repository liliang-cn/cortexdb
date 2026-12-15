package chunkset

import (
	"context"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

func TestChunksetWithJSONAndPredicate(t *testing.T) {
	base := context.Background()
	if got := JSON(base); got != "" {
		t.Fatalf("expected empty JSON for plain context, got %q", got)
	}
	if got := JSON(With(base, nil)); got != "[]" {
		t.Fatalf("expected [] for nil ids, got %q", got)
	}
	if got := JSON(With(base, []string{"c1", "c2"})); got != `["c1","c2"]` {
		t.Fatalf("unexpected JSON: %q", got)
	}
	if p := Predicate(sqldialect.SQLite, "e.id"); !strings.Contains(p, "json_each") {
		t.Fatalf("unexpected sqlite predicate: %q", p)
	}
	if p := Predicate(sqldialect.Postgres, "e.id"); !strings.Contains(p, "jsonb_array_elements_text") {
		t.Fatalf("unexpected postgres predicate: %q", p)
	}
}
