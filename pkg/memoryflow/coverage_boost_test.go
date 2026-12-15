package memoryflow

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMemoryflowMCPAndToolboxAndOptionsCoverage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "mf.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Config Save/Load round-trip + error branch.
	cfgPath := filepath.Join(t.TempDir(), "memoryflow.json")
	cfg := DefaultProjectConfig("cortexdb")
	if err := SaveConfig(cfgPath, cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	loaded, err := LoadConfig(cfgPath)
	if err != nil || loaded.Project != "cortexdb" {
		t.Fatalf("LoadConfig: cfg=%+v err=%v", loaded, err)
	}
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Errorf("expected error loading missing config")
	}

	// Exercise Service options & New().
	svc, err := New(
		db,
		nil,
		nil,
		WithPromotionPolicy(DefaultPromotionPolicy{}),
		WithPlanner(nil),
		WithExtractor(nil),
		WithRecallStrategy(nil),
		WithConventions(cfg.Conventions),
		WithProjectConfig(cfg),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := NewToolbox(nil); err == nil {
		t.Errorf("expected error for NewToolbox(nil)")
	}
	tb, err := NewToolbox(svc)
	if err != nil {
		t.Fatalf("NewToolbox: %v", err)
	}

	// Exercise Toolbox.Call across all registered tools + malformed JSON + unknown tool.
	if _, err := tb.Call(ctx, "unknown_tool", json.RawMessage(`{}`)); err == nil {
		t.Errorf("expected error for unknown tool")
	}
	for _, def := range tb.Definitions() {
		if _, err := tb.Call(ctx, def.Name, json.RawMessage(`{bad`)); err == nil {
			t.Errorf("expected decode error for %s", def.Name)
		}
	}

	callTool := func(name string, payload any) {
		t.Helper()
		raw, _ := json.Marshal(payload)
		if _, err := tb.Call(ctx, name, raw); err != nil {
			t.Fatalf("Toolbox.Call(%s): %v", name, err)
		}
	}

	callTool("memoryflow_resolve_taxonomy", map[string]any{
		"taxonomy": map[string]any{"wing": "engineering", "room": "backend"},
		"hint":     map[string]any{"path": "pkg/core/store.go"},
	})
	tr1 := map[string]any{
		"session_id": "sess-1",
		"user_id":    "u1",
		"turns": []map[string]any{
			{"role": "user", "content": "Decision: always run go test -race before pushing."},
			{"role": "assistant", "content": "Noted. We will run race tests before every push."},
		},
	}
	callTool("memoryflow_ingest_transcript", map[string]any{"transcript": tr1})
	callTool("memoryflow_list_episodes", map[string]any{"user_id": "u1", "limit": 10})
	callTool("memoryflow_get_transcript", map[string]any{"session_id": "sess-1"})
	callTool("memoryflow_recall", map[string]any{"query": "race tests", "user_id": "u1", "session_id": "sess-1"})
	callTool("memoryflow_wake_up_layers", map[string]any{
		"identity": "engineer",
		"recall":   map[string]any{"query": "race tests", "user_id": "u1", "session_id": "sess-1"},
	})
	callTool("memoryflow_append_diary", map[string]any{
		"user_id":    "u1",
		"session_id": "sess-1",
		"content":    "Completed coverage improvements for core and graph packages.",
	})
	callTool("memoryflow_list_diary", map[string]any{"user_id": "u1", "session_id": "sess-1", "limit": 10})
	callTool("memoryflow_prepare_reply", map[string]any{
		"identity": "engineer",
		"recall":   map[string]any{"user_id": "u1", "session_id": "sess-1", "query": "Should we run race tests?"},
	})
	callTool("memoryflow_apply_memory_edits", map[string]any{
		"user_id": "u1",
		"dry_run": true,
		"edits": []map[string]any{
			{"op": "add", "content": "Keep coverage above 80%."},
		},
	})
	callTool("memoryflow_close_session", map[string]any{
		"transcript": tr1,
		"promote":    true,
	})

	// Exercise Service.NewMCPServer over in-memory transport for every registered tool.
	server, err := svc.NewMCPServer(MCPServerOptions{})
	if err != nil {
		t.Fatalf("NewMCPServer: %v", err)
	}
	serverT, clientT := mcp.NewInMemoryTransports()
	errCh := make(chan error, 1)
	go func() { errCh <- server.Run(ctx, serverT) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "mf-test", Version: "v1"}, nil)
	session, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	trMCP := map[string]any{
		"session_id": "sess-mcp",
		"user_id":    "u1",
		"turns":      []map[string]any{{"role": "user", "content": "We prefer SQLite WAL mode."}},
	}
	mcpCalls := []struct {
		name string
		args map[string]any
	}{
		{"memoryflow_resolve_taxonomy", map[string]any{"taxonomy": map[string]any{"wing": "eng"}}},
		{"memoryflow_ingest_transcript", map[string]any{"transcript": trMCP}},
		{"memoryflow_list_episodes", map[string]any{"user_id": "u1", "limit": 5}},
		{"memoryflow_get_transcript", map[string]any{"session_id": "sess-mcp"}},
		{"memoryflow_recall", map[string]any{"query": "WAL mode", "user_id": "u1", "session_id": "sess-mcp"}},
		{"memoryflow_wake_up_layers", map[string]any{"recall": map[string]any{"user_id": "u1", "session_id": "sess-mcp", "query": "WAL"}}},
		{"memoryflow_append_diary", map[string]any{"user_id": "u1", "session_id": "sess-mcp", "content": "MCP diary test."}},
		{"memoryflow_list_diary", map[string]any{"user_id": "u1", "session_id": "sess-mcp", "limit": 5}},
		{"memoryflow_prepare_reply", map[string]any{"recall": map[string]any{"user_id": "u1", "session_id": "sess-mcp", "query": "WAL mode?"}}},
		{"memoryflow_apply_memory_edits", map[string]any{"user_id": "u1", "dry_run": true, "edits": []map[string]any{}}},
		{"memoryflow_close_session", map[string]any{"transcript": trMCP, "promote": true}},
	}
	for _, mc := range mcpCalls {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: mc.name, Arguments: mc.args})
		if err != nil || res.IsError {
			t.Errorf("MCP tool %s failed: err=%v res=%+v", mc.name, err, res)
		}
	}

	// Helpers coverage: joinTranscriptContent, classifySentence, normalizePromotionKind, fallbackTurnsFromContent, buildExchanges.
	tr := Transcript{
		SessionID: "s-helper",
		Turns:     []TranscriptTurn{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "hello"}},
	}
	_ = joinTranscriptContent(tr)
	for _, s := range []string{"We decided to use Go.", "Always run tests.", "User prefers dark mode.", "Random note."} {
		_, _ = classifySentence(s)
	}
	for _, k := range []string{"decision", "preference", "rule", "fact", "other", ""} {
		_ = normalizePromotionKind(PromotionCandidate{Kind: PromotionKind(k), Content: "sample"})
	}
	_ = fallbackTurnsFromContent("user: hello\nassistant: world")
	_ = buildExchanges(tr)

	cancel()
	<-errCh
}
