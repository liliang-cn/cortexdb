package agentmem

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func TestAgentMemSearchByTypeHelpersAndLifecycleCoverage(t *testing.T) {
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "am_cov.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	st, err := New(db)
	if err != nil {
		t.Fatalf("agentmem.New: %v", err)
	}
	if st.Parent() != db {
		t.Fatalf("Parent() mismatch")
	}
	_ = st.SearchIsIndexed()
	if escaped := escapeLike(`100%_test\x`); escaped == "" {
		t.Errorf("expected non-empty escapeLike")
	}

	scope := Scope{Type: ScopeUser, ID: "u1"}
	if err := st.ConfigureBank(ctx, scope, &BankConfig{Mission: "Ship reliable code"}); err != nil {
		t.Fatalf("ConfigureBank: %v", err)
	}
	if err := st.AddMentalModel(ctx, &MentalModel{ID: "mm-1", Name: "db-choice", Content: "SQLite default, Postgres optional"}); err != nil {
		t.Fatalf("AddMentalModel: %v", err)
	}
	if err := st.SetContext(ctx, scope, ContextSlot("sprint"), "coverage-80"); err != nil {
		t.Fatalf("SetContext: %v", err)
	}

	mem := &Memory{
		ID:      "am-1",
		Type:    TypeFact,
		Content: "WAL mode avoids read/write lock contention in SQLite.",
		Scope:   scope,
	}
	if err := st.Save(ctx, mem); err != nil {
		t.Fatalf("Save: %v", err)
	}
	hits, err := st.SearchByType(ctx, TypeFact, 5)
	if err != nil || len(hits) == 0 {
		t.Fatalf("SearchByType: len=%d err=%v", len(hits), err)
	}
	if err := st.Archive(ctx, mem.ID, "done"); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	if err := st.Unarchive(ctx, mem.ID); err != nil {
		t.Fatalf("Unarchive: %v", err)
	}
	if err := st.AddRevision(ctx, mem.ID, "WAL + busy_timeout", "refined"); err != nil {
		t.Fatalf("AddRevision: %v", err)
	}
	if err := st.Delete(ctx, mem.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}
