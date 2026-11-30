package cortexdb

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	cortexdbroot "github.com/liliang-cn/cortexdb/v2"
)

func TestBrainStatsCountsTheStoresAndReadsTheFile(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "stats.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.SaveMemory(ctx, MemorySaveRequest{MemoryID: "m1", UserID: "u", Scope: "user", Content: "Mira owns the ledger service"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{MemoryID: "m2", UserID: "u", Scope: "user", Content: "orbit-api depends on Kafka"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "k1", Title: "Runbook", Content: "Restart the indexer before the ledger."}); err != nil {
		t.Fatal(err)
	}

	// Through the dispatcher, as the live view and a gRPC caller reach it.
	out, err := db.GraphRAGTools().Call(ctx, "brain_stats", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	s, ok := out.(*BrainStats)
	if !ok {
		t.Fatalf("brain_stats answered %T", out)
	}

	if s.Version != cortexdbroot.Version || s.Backend != "sqlite" {
		t.Errorf("version %q backend %q", s.Version, s.Backend)
	}
	if got := s.Records["memories"]; got != 2 {
		t.Errorf("memories = %d, want 2", got)
	}
	if got := s.Records["documents"]; got != 1 {
		t.Errorf("documents = %d, want 1", got)
	}
	if s.Records["chunks"] < 1 {
		t.Errorf("chunks = %d, want at least 1", s.Records["chunks"])
	}
	for _, kind := range []string{"nodes", "edges", "collections"} {
		if _, ok := s.Records[kind]; !ok {
			t.Errorf("records has no %q: %v", kind, s.Records)
		}
	}

	st := s.Storage
	if st.FileBytes <= 0 || st.PageSize <= 0 || st.PageCount <= 0 {
		t.Errorf("storage = %+v", st)
	}
	if st.TotalBytes != st.FileBytes+st.WALBytes {
		t.Errorf("total %d is not file %d + wal %d", st.TotalBytes, st.FileBytes, st.WALBytes)
	}

	p := s.Process
	if p.HeapAllocBytes == 0 || p.SysBytes < p.HeapInuseBytes || p.Goroutines <= 0 || p.GoVersion == "" {
		t.Errorf("process = %+v", p)
	}
	if s.UptimeSeconds <= 0 || s.CollectedAt.Before(s.StartedAt) {
		t.Errorf("uptime %v started %v collected %v", s.UptimeSeconds, s.StartedAt, s.CollectedAt)
	}
	if s.Vectors.Embedder {
		t.Error("a brain opened without an embedder reports one")
	}

	// The wire shape the view decodes.
	raw, _ := json.Marshal(s)
	var wire map[string]any
	_ = json.Unmarshal(raw, &wire)
	for _, key := range []string{"version", "backend", "uptime_seconds", "process", "storage", "records", "vectors"} {
		if _, ok := wire[key]; !ok {
			t.Errorf("wire has no %q", key)
		}
	}
}

func TestBrainStatsOfAStoreWithoutAFileCountsItsPages(t *testing.T) {
	db, err := Open(DefaultConfig(":memory:"))
	if err != nil {
		t.Skipf("in-memory store: %v", err)
	}
	defer db.Close()
	s, err := db.BrainStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.Storage.WALBytes != 0 || s.Storage.FileBytes != s.Storage.PageSize*s.Storage.PageCount || s.Storage.FileBytes <= 0 {
		t.Errorf("storage = %+v", s.Storage)
	}
}
