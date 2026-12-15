package liveview

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/rpcserver"
)

func TestLiveviewRemoteSourceAndServerHelpersCoverage(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "lv_remote.db")
	db, err := cortexdb.Open(cortexdb.DefaultConfig(dbPath))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
		MemoryID: "lv-m1",
		Role:     "fact",
		Content:  "Alice owns checkout-service which depends on payments-db.",
		Entities: []cortexdb.ToolEntityInput{
			{Name: "Alice", Type: "person"},
			{Name: "checkout-service", Type: "service"},
			{Name: "payments-db", Type: "database"},
		},
		Relations: []cortexdb.ToolRelationInput{
			{From: "Alice", To: "checkout-service", Type: "owns"},
			{From: "checkout-service", To: "payments-db", Type: "depends_on"},
		},
	}); err != nil {
		t.Fatalf("SaveMemory: %v", err)
	}
	if _, err := db.SaveKnowledge(ctx, cortexdb.KnowledgeSaveRequest{
		KnowledgeID: "lv-k1",
		Title:       "Service Runbook",
		Content:     "Restart checkout-service if payments-db saturates.",
	}); err != nil {
		t.Fatalf("SaveKnowledge: %v", err)
	}

	// Spin up an in-process gRPC server.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	grpcSrv := rpcserver.New(db, rpcserver.Options{DBPath: dbPath})
	go func() { _ = grpcSrv.Serve(ln) }()
	defer grpcSrv.Stop()

	addr := ln.Addr().String()

	// 1. OpenSource local & remote + PortFromEnv + Current/CurrentFor.
	t.Setenv("CORTEXDB_REMOTE", "")
	t.Setenv("CORTEXDB_PATH", dbPath)
	t.Setenv("CORTEXDB_GRPC_TOKEN", "")
	localSrc, err := OpenSource(ctx)
	if err != nil {
		t.Fatalf("OpenSource local: %v", err)
	}
	if _, _, err := localSrc.Read(ctx); err != nil {
		t.Fatalf("localSrc.Read: %v", err)
	}
	_ = localSrc.Close()

	t.Setenv("CORTEXDB_REMOTE", addr)
	t.Setenv("CORTEXDB_LIVE_PORT", "18080")
	if PortFromEnv() != 18080 {
		t.Errorf("expected PortFromEnv()=18080, got %d", PortFromEnv())
	}
	t.Setenv("CORTEXDB_LIVE_PORT", "not-a-number")
	_ = PortFromEnv()

	remSrc, err := OpenSource(ctx)
	if err != nil {
		t.Fatalf("OpenSource remote: %v", err)
	}
	defer func() { _ = remSrc.Close() }()

	// 2. Exercise every RemoteSource hook against the live gRPC server.
	nodes, edges, err := remSrc.Read(ctx)
	if err != nil || len(nodes) == 0 {
		t.Fatalf("RemoteSource.Read: nodes=%d edges=%d err=%v", len(nodes), len(edges), err)
	}
	if _, _, err := remSrc.Changes(ctx, 0); err != nil {
		t.Logf("RemoteSource.Changes: %v", err)
	}
	if _, err := remSrc.ChangeLog(ctx, cortexdb.ChangesSinceRequest{After: 0, Limit: 10}); err != nil {
		t.Logf("RemoteSource.ChangeLog: %v", err)
	}
	if _, err := remSrc.Contract(ctx); err != nil {
		t.Fatalf("RemoteSource.Contract: %v", err)
	}
	if _, err := remSrc.Ontology(ctx, OntologyQuery{}); err != nil {
		t.Logf("RemoteSource.Ontology: %v", err)
	}
	if _, err := remSrc.Draft(ctx, OntologyDraftQuery{}); err != nil {
		t.Logf("RemoteSource.Draft: %v", err)
	}
	if len(nodes) > 0 {
		_, _ = remSrc.Record(ctx, nodes[0].ID)
	}
	if _, err := remSrc.Call(ctx, "brain_stats", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("RemoteSource.Call(brain_stats): %v", err)
	}
	// Disallowed write tool must be refused by read-only remoteCaller.
	if _, err := remSrc.Call(ctx, "memory_delete", json.RawMessage(`{"memory_id":"x"}`)); err == nil {
		t.Errorf("expected remoteCaller to refuse write tool")
	}

	// 3. Server helpers & HTTP routes on remote-backed server.
	sv, err := New(ctx, remSrc, time.Hour, true)
	if err != nil {
		t.Fatalf("liveview.New: %v", err)
	}
	defer func() { _ = sv.Close() }()

	_ = sv.Snapshot()
	if sv.SourceName() == "" || !sv.WatchesCalls() {
		t.Errorf("unexpected SourceName=%q WatchesCalls=%v", sv.SourceName(), sv.WatchesCalls())
	}
	_ = Current()
	_ = CurrentFor("nonexistent")

	for _, path := range []string{
		"/api/graph",
		"/api/contract",
		"/api/changes",
		"/api/ontology",
		"/api/recalls/stats",
		"/api/library",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		sv.Handler().ServeHTTP(rec, req)
		if rec.Code >= 500 {
			t.Logf("GET %s -> %d", path, rec.Code)
		}
	}

	// Helper unit coverage.
	_ = trimNodePrefix("entity:alice")
	_ = trimNodePrefix("alice")
	_ = shortTerm("http://example.org/Alice")
	_ = shortTerm("plain")
	_ = firstText("", "  ", "picked")
}
