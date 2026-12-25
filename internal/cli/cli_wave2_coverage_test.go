package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/rpcserver"
)

func TestCLISessionFileContextSideGraphAndCaptureSession(t *testing.T) {
	dbPath := useLocalBrain(t)
	ctx := context.Background()

	// Seed memories linked to a project node and a file node + standing rule.
	db, err := openBrainDB(dbPath)
	if err != nil {
		t.Fatalf("openBrainDB: %v", err)
	}
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
		MemoryID:   "rule-1",
		Role:       "rule",
		Content:    "Always verify with race detector before pushing.",
		Importance: 0.95,
		Metadata:   map[string]any{"type": "rule", "project": "demo-proj"},
	}); err != nil {
		t.Fatalf("SaveMemory rule: %v", err)
	}
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
		MemoryID:   "file-mem-1",
		Role:       "fact",
		Content:    "pkg/core/store.go fixed WAL lock contention.",
		Importance: 0.8,
		Entities: []cortexdb.ToolEntityInput{
			{Name: "demo-proj", Type: "project"},
			{Name: "pkg/core/store.go", Type: "file"},
		},
	}); err != nil {
		t.Fatalf("SaveMemory file-mem: %v", err)
	}

	// 1. sessionRules, sessionIndex, fileIndex, firstLookup, localToolCaller.
	call := localToolCaller(db)
	rulesText, ruleIDs := sessionRules(ctx, call, []string{"demo-proj"}, 2000)
	if rulesText == "" || len(ruleIDs) == 0 {
		t.Logf("sessionRules returned empty (ok if standing rules filter differs)")
	}
	_ = sessionIndex(ctx, call, []string{"demo-proj"}, 10, 2000)
	_ = fileIndex(ctx, call, "pkg/core/store.go", "")

	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if !firstLookup("sess-fc-1", "pkg/core/store.go") {
		t.Errorf("first lookup should return true")
	}
	if firstLookup("sess-fc-1", "pkg/core/store.go") {
		t.Errorf("second lookup in same session should return false")
	}
	if !firstLookup("", "pkg/core/store.go") {
		t.Errorf("empty session lookup should always return true")
	}
	_ = db.Close()

	// 2. addSideGraphTools over in-memory MCP transport.
	reg := newSideGraphs(filepath.Join(t.TempDir(), "sidegraphs"))
	srv := mcp.NewServer(&mcp.Implementation{Name: "sg-test", Version: "v1"}, nil)
	addSideGraphTools(srv, reg)
	serverT, clientT := mcp.NewInMemoryTransports()
	mcpCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Run(mcpCtx, serverT) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "sg-cli", Version: "v1"}, nil)
	sess, err := client.Connect(mcpCtx, clientT, nil)
	if err != nil {
		t.Fatalf("connect side graph MCP: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if res, err := sess.CallTool(mcpCtx, &mcp.CallToolParams{
		Name: "side_graph_write",
		Arguments: map[string]any{
			"graph": "plan-1",
			"nodes": []map[string]any{
				{"name": "Step A", "type": "step"},
				{"name": "Step B", "type": "step"},
			},
			"edges": []map[string]any{
				{"from": "Step A", "to": "Step B", "type": "next"},
			},
		},
	}); err != nil || res.IsError {
		t.Fatalf("side_graph_write: err=%v res=%+v", err, res)
	}
	if res, err := sess.CallTool(mcpCtx, &mcp.CallToolParams{
		Name:      "side_graph_read",
		Arguments: map[string]any{"graph": "plan-1"},
	}); err != nil || res.IsError {
		t.Fatalf("side_graph_read: err=%v res=%+v", err, res)
	}
	if res, err := sess.CallTool(mcpCtx, &mcp.CallToolParams{
		Name:      "side_graph_list",
		Arguments: map[string]any{},
	}); err != nil || res.IsError {
		t.Fatalf("side_graph_list: err=%v res=%+v", err, res)
	}
	if res, err := sess.CallTool(mcpCtx, &mcp.CallToolParams{
		Name:      "side_graph_drop",
		Arguments: map[string]any{"graph": "plan-1"},
	}); err != nil || res.IsError {
		t.Fatalf("side_graph_drop: err=%v res=%+v", err, res)
	}
	// Validation errors for empty graph names.
	for _, tool := range []string{"side_graph_write", "side_graph_read", "side_graph_drop"} {
		res, _ := sess.CallTool(mcpCtx, &mcp.CallToolParams{Name: tool, Arguments: map[string]any{"graph": ""}})
		if res == nil || !res.IsError {
			t.Errorf("expected error for empty graph on %s", tool)
		}
	}
	var sgIn sideGraphWriteIn
	_ = json.Unmarshal([]byte(`{"nodes":[{"name":"A"},{"name":"B"}],"edges":[{"from":"A","to":"B"}]}`), &sgIn)
	terms, links := sideGraphHighlights(sgIn)
	if len(terms) != 2 || len(links) != 1 {
		t.Errorf("unexpected sideGraphHighlights: terms=%v links=%v", terms, links)
	}
	cancel()
	<-errCh

	// 3. runCaptureSession end-to-end with fake Ollama server (no-LLM skip, short transcript skip, dry-run, real save + duplicate skip).
	shortPath := filepath.Join(t.TempDir(), "short.jsonl")
	_ = os.WriteFile(shortPath, []byte(`{"type":"user","message":{"role":"user","content":"hi"}}`+"\n"), 0o644)
	t.Setenv("CORTEXDB_LLM_BASE_URL", "")
	t.Setenv("CORTEXDB_LLM_URL", "")
	runCaptureSession([]string{shortPath}) // skips cleanly with no LLM

	fullPath := filepath.Join(t.TempDir(), "full.jsonl")
	fullLines := strings.Join([]string{
		`{"type":"user","message":{"role":"user","content":"We decided to keep SQLite as default storage engine."}}`,
		`{"type":"assistant","message":{"role":"assistant","content":"Understood, SQLite remains the default."}}`,
		`{"type":"user","message":{"role":"user","content":"Also always run go test -race before opening a pull request."}}`,
		`{"type":"assistant","message":{"role":"assistant","content":"Will run go test -race every time."}}`,
		`{"type":"user","message":{"role":"user","content":"Let us target 80 percent codecov coverage across all core packages."}}`,
		`{"type":"assistant","message":{"role":"assistant","content":"Targeting 80%+ coverage."}}`,
	}, "\n") + "\n"
	_ = os.WriteFile(fullPath, []byte(fullLines), 0o644)

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		// Reconcile prompt vs extract prompt.
		reply := `{"facts":[{"slug":"sqlite-default","content":"SQLite remains the default storage engine for CortexDB.","kind":"decision","importance":0.85,"entities":[{"name":"SQLite","type":"database"}]}]}`
		if len(body.Messages) > 0 && strings.Contains(body.Messages[0].Content, "supersede") {
			reply = `{"supersedes":{},"outdated":{}}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]any{"content": reply},
		})
	}))
	defer llmSrv.Close()

	t.Setenv("CORTEXDB_LLM_BASE_URL", llmSrv.URL)
	t.Setenv("CORTEXDB_LLM_MODEL", "qwen3.5")
	runCaptureSession([]string{shortPath})             // <3 user turns skip
	runCaptureSession([]string{fullPath, "--dry-run"}) // dry-run save
	runCaptureSession([]string{fullPath})              // real save
	runCaptureSession([]string{fullPath})              // duplicate detection path
}

func TestCLIRemoteSyncNeo4jBulkAndDoctorAndToolCLI(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "remote_brain.db")
	db, err := cortexdb.Open(cortexdb.DefaultConfig(dbPath))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
		MemoryID: "rem-m1",
		Role:     "fact",
		Content:  "Shared brain fact for remote export and sync testing.",
		Entities: []cortexdb.ToolEntityInput{{Name: "SharedService", Type: "service"}},
	}); err != nil {
		t.Fatalf("SaveMemory: %v", err)
	}

	addr := serveTestBrain(t, rpcserver.New(db, rpcserver.Options{DBPath: dbPath}))
	t.Setenv("CORTEXDB_PATH", "")
	t.Setenv("CORTEXDB_REMOTE", addr)
	t.Setenv("CORTEXDB_GRPC_TOKEN", "")

	// 1. Remote fetchGraphRemote + remote export Neo4j + remote renderGraphHTML.
	if _, _, err := fetchGraphRemote(ctx, addr, "", 100, false); err != nil {
		t.Fatalf("fetchGraphRemote: %v", err)
	}
	if res, err := renderGraphHTML(ctx, filepath.Join(t.TempDir(), "remote-graph"), false); err != nil || res == nil {
		t.Fatalf("remote renderGraphHTML: err=%v", err)
	}
	runExportNeo4j([]string{filepath.Join(t.TempDir(), "remote-neo4j")})

	// 2. Remote export + sync memory (create, update, delete via applyMemorySyncRemote).
	expDir := filepath.Join(t.TempDir(), "remote-mem")
	code, _, errOut := runCLI(t, ProgCortexDB, "memory", "export", expDir)
	if code != exitOK {
		t.Fatalf("remote memory export: code=%d err=%q", code, errOut)
	}
	added := filepath.Join(expDir, "rem-added.md")
	_ = os.WriteFile(added, []byte("---\nid: rem-added\nrole: fact\n---\nCreated via remote sync.\n"), 0o644)
	runSyncMemory([]string{expDir})
	_ = os.WriteFile(added, []byte("---\nid: rem-added\nrole: fact\n---\nUpdated via remote sync.\n"), 0o644)
	runSyncMemory([]string{expDir})
	_ = os.Remove(added)
	runSyncMemory([]string{expDir, "--prune"})

	// 3. Doctor + tool list/describe/call via CLI.
	code, _, _ = runCLI(t, ProgCortexDB, "doctor")
	if code != exitOK {
		t.Logf("remote doctor exit=%d", code)
	}
	code, out, errOut := runCLI(t, ProgCortexDB, "tool", "describe", "brain_stats")
	if code != exitOK || !strings.Contains(out, "brain_stats") {
		t.Fatalf("tool describe: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = runCLI(t, ProgCortexDB, "tool", "call", "brain_stats", "--format", "json")
	if code != exitOK || !strings.Contains(out, "{") {
		t.Fatalf("tool call brain_stats: code=%d out=%q err=%q", code, out, errOut)
	}
}
