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
	"time"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/graphflow"
)

func TestCLIWorkflowListGetLogAndGraphHTML(t *testing.T) {
	dbPath := useLocalBrain(t)
	ctx := context.Background()

	db, err := openBrainDB(dbPath)
	if err != nil {
		t.Fatalf("openBrainDB: %v", err)
	}

	// Seed a workflow definition, start an instance, claim & report a node so list/get/log have rich rows.
	def := cortexdb.WorkflowDefinition{
		ID:          "deploy-check",
		Version:     1,
		Description: "Deploy Check",
		Nodes: []cortexdb.WorkflowNode{
			{ID: "plan", Kind: "reasoning", Name: "Plan"},
			{ID: "verify", Kind: "validation", Name: "Verify", After: []string{"plan"}, Validates: []string{"plan"}},
		},
	}
	if _, err := db.SaveWorkflowDefinition(ctx, def); err != nil {
		t.Fatalf("SaveWorkflowDefinition: %v", err)
	}
	inst, err := db.StartWorkflow(ctx, cortexdb.WorkflowStartRequest{
		Workflow: "deploy-check",
		Input:    map[string]any{"service": "checkout"},
	})
	if err != nil {
		t.Fatalf("StartWorkflow: %v", err)
	}
	claim, err := db.ClaimWorkflowNodes(ctx, cortexdb.WorkflowClaimRequest{
		InstanceID: inst.ID,
		Worker:     "worker-1",
	})
	if err != nil || len(claim.Claims) == 0 {
		t.Fatalf("ClaimWorkflowNodes: err=%v claims=%d", err, len(claim.Claims))
	}
	if _, err := db.ReportWorkflowNode(ctx, cortexdb.WorkflowReportRequest{
		InstanceID: inst.ID,
		NodeID:     "plan",
		Lease:      claim.Claims[0].Lease,
		Status:     cortexdb.WorkflowDone,
		Output:     map[string]any{"ok": true},
	}); err != nil {
		t.Fatalf("ReportWorkflowNode: %v", err)
	}

	// Also seed entities/memories so graph HTML has nodes and edges.
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
		MemoryID: "mem-graph-1",
		Content:  "Alice owns checkout-service which uses payments-db.",
		Entities: []cortexdb.ToolEntityInput{
			{Name: "Alice", Type: "person"},
			{Name: "checkout-service", Type: "service"},
		},
		Relations: []cortexdb.ToolRelationInput{
			{From: "Alice", To: "checkout-service", Type: "owns"},
		},
	}); err != nil {
		t.Fatalf("SaveMemory: %v", err)
	}
	_ = db.Close()

	// workflow list (text + json + filters)
	code, out, errOut := runCLI(t, ProgCortexDB, "workflow", "list")
	if code != exitOK || !strings.Contains(out, inst.ID) {
		t.Fatalf("workflow list: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = runCLI(t, ProgCortexDB, "workflow", "list", "--workflow", "deploy-check", "--status", "running", "--format", "json")
	if code != exitOK || !strings.Contains(out, inst.ID) {
		t.Fatalf("workflow list json: code=%d out=%q err=%q", code, out, errOut)
	}

	// workflow get (text + json)
	code, out, errOut = runCLI(t, ProgCortexDB, "workflow", "get", inst.ID)
	if code != exitOK || !strings.Contains(out, "plan") || !strings.Contains(out, "verify") {
		t.Fatalf("workflow get: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = runCLI(t, ProgCortexDB, "workflow", "get", inst.ID, "--format", "json")
	if code != exitOK || !strings.Contains(out, inst.ID) {
		t.Fatalf("workflow get json: code=%d out=%q err=%q", code, out, errOut)
	}

	// workflow log (text + node filter + json)
	code, out, errOut = runCLI(t, ProgCortexDB, "workflow", "log", inst.ID)
	if code != exitOK || !strings.Contains(out, "plan") {
		t.Fatalf("workflow log: code=%d out=%q err=%q", code, out, errOut)
	}
	code, _, errOut = runCLI(t, ProgCortexDB, "workflow", "log", inst.ID, "--node", "plan", "--format", "json")
	if code != exitOK {
		t.Fatalf("workflow log --node json: code=%d err=%q", code, errOut)
	}

	if got := oneLine("hello   world\n\tmore", 10); !strings.HasSuffix(got, "…") {
		t.Errorf("expected truncated oneLine, got %q", got)
	}

	// graph html (without and with --organize)
	htmlDir := filepath.Join(t.TempDir(), "graph-out")
	res, err := renderGraphHTML(ctx, htmlDir, false)
	if err != nil {
		t.Fatalf("renderGraphHTML(organize=false): %v", err)
	}
	if _, err := os.Stat(res.Path); err != nil {
		t.Fatalf("expected graph.html at %s: %v", res.Path, err)
	}
	res2, err := renderGraphHTML(ctx, "", true)
	if err != nil {
		t.Fatalf("renderGraphHTML(organize=true): %v", err)
	}
	if _, err := os.Stat(res2.Path); err != nil {
		t.Fatalf("expected default graph.html at %s: %v", res2.Path, err)
	}
	runGraphHTML(htmlDir, false)
}

func TestCLILearningGraphCommands(t *testing.T) {
	useLocalBrain(t)

	lg := graphflow.LearningGraph{
		Subject: "databases",
		Concepts: []graphflow.LearningConcept{
			{Name: "B-Tree", Type: "structure", Difficulty: 2},
			{Name: "LSM-Tree", Type: "structure", Difficulty: 3},
			{Name: "WAL", Type: "concept", Difficulty: 1},
		},
		Relations: []graphflow.LearningRelation{
			{From: "WAL", To: "LSM-Tree", Type: "prerequisite"},
			{From: "B-Tree", To: "LSM-Tree", Type: "related"},
		},
	}
	raw, err := json.Marshal(lg)
	if err != nil {
		t.Fatalf("marshal learning graph: %v", err)
	}
	lgPath := filepath.Join(t.TempDir(), "lg.json")
	if err := os.WriteFile(lgPath, raw, 0o644); err != nil {
		t.Fatalf("write lg.json: %v", err)
	}

	runImportLearningGraph([]string{lgPath})
	runLearnNext([]string{"5"})
	runLearnPath([]string{"LSM-Tree"})
	runLearnPath([]string{"NonexistentConcept"})
	runLearnMastered([]string{"WAL", "UnknownConcept"})
	runLearnPath([]string{"LSM-Tree"})
	runLearnMastered([]string{"LSM-Tree"})
	runLearnPath([]string{"LSM-Tree"})

	if envIntFromArg("42") != 42 || envIntFromArg("abc") != 0 {
		t.Errorf("unexpected envIntFromArg behavior")
	}
}

func TestCLIMemoryExportSyncAndRecallEval(t *testing.T) {
	dbPath := useLocalBrain(t)
	ctx := context.Background()

	db, err := openBrainDB(dbPath)
	if err != nil {
		t.Fatalf("openBrainDB: %v", err)
	}
	for _, m := range []cortexdb.MemorySaveRequest{
		{MemoryID: "m-rule-1", Role: "rule", Content: "Always run go test -race before pushing commits to origin.", Importance: 0.9},
		{MemoryID: "m-fact-2", Role: "fact", Content: "Checkout service runs on PostgreSQL 17 with pgvector.", Importance: 0.7},
	} {
		if _, err := db.SaveMemory(ctx, m); err != nil {
			t.Fatalf("SaveMemory(%s): %v", m.MemoryID, err)
		}
	}
	_ = db.Close()

	// Export memories to a directory, then sync dry-run, edit a file, sync apply, delete a file, sync --prune.
	exportDir := filepath.Join(t.TempDir(), "mem-export")
	code, _, errOut := runCLI(t, ProgCortexDB, "memory", "export", exportDir)
	if code != exitOK {
		t.Fatalf("memory export: code=%d err=%q", code, errOut)
	}
	runSyncMemory([]string{exportDir, "--dry-run"})
	runSyncMemory([]string{exportDir}) // already in sync

	// Add a brand-new markdown memory file in exportDir so sync creates it.
	newMemFile := filepath.Join(exportDir, "m-synced-3.md")
	newMemContent := "---\nid: m-synced-3\nrole: fact\n---\nSynced from markdown file for coverage test.\n"
	if err := os.WriteFile(newMemFile, []byte(newMemContent), 0o644); err != nil {
		t.Fatalf("write new memory md: %v", err)
	}
	runSyncMemory([]string{exportDir, "--dry-run"})
	runSyncMemory([]string{exportDir})

	// Remove the added file and prune it.
	if err := os.Remove(newMemFile); err != nil {
		t.Fatalf("remove md: %v", err)
	}
	runSyncMemory([]string{exportDir, "--prune"})

	// Recall eval against a golden JSONL file.
	goldenPath := filepath.Join(t.TempDir(), "golden.jsonl")
	golden := strings.Join([]string{
		`# comment line`,
		`{"id":"pos-1","category":"rules","query":"race detector pushing commits","expected":["m-rule-1"]}`,
		`{"id":"pos-2","category":"facts","query":"PostgreSQL pgvector checkout","expected":["m-fact-2"],"forbidden":["m-rule-1"]}`,
		`{"id":"miss-1","category":"facts","query":"quantum teleportation","expected":["m-nonexistent"]}`,
		`{"id":"neg-1","category":"negative","query":"totally unrelated zebra"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(goldenPath, []byte(golden), 0o644); err != nil {
		t.Fatalf("write golden.jsonl: %v", err)
	}
	outJSON := filepath.Join(t.TempDir(), "eval_out.json")
	runRecallEval([]string{goldenPath, "--top-k", "3", "--retrieval-mode", "lexical", "--out", outJSON})
	if _, err := os.Stat(outJSON); err != nil {
		t.Fatalf("expected recall eval output at %s: %v", outJSON, err)
	}

	// Error cases for loadRecallEvalCases.
	if _, err := loadRecallEvalCases(filepath.Join(t.TempDir(), "missing.jsonl")); err == nil {
		t.Errorf("expected error for missing golden file")
	}
	badPath := filepath.Join(t.TempDir(), "bad.jsonl")
	_ = os.WriteFile(badPath, []byte("{bad json\n"), 0o644)
	if _, err := loadRecallEvalCases(badPath); err == nil {
		t.Errorf("expected error for bad JSON line")
	}
	emptyQueryPath := filepath.Join(t.TempDir(), "empty_q.jsonl")
	_ = os.WriteFile(emptyQueryPath, []byte(`{"id":"x","query":"   "}`+"\n"), 0o644)
	if _, err := loadRecallEvalCases(emptyQueryPath); err == nil {
		t.Errorf("expected error for empty query")
	}
}

func TestCLIImportCodeGraphAndAgentMemory(t *testing.T) {
	useLocalBrain(t)
	t.Setenv("CORTEXDB_LLM_URL", "")
	t.Setenv("CORTEXDB_LLM_API_KEY", "")

	// 1. Code graph import (with BOM, duplicates, backfilled endpoint, self-edge skip).
	cgPath := filepath.Join(t.TempDir(), "codegraph.json")
	cgJSON := "\xef\xbb\xbf" + `{
		"language": "go",
		"entities": [
			{"name": "pkg/core", "type": "package", "file": "pkg/core/store.go", "summary": "Vector store"},
			{"name": "SQLiteStore", "type": "type", "file": "pkg/core/store.go"},
			{"name": "SQLiteStore", "type": "type"},
			{"name": "   ", "type": "type"}
		],
		"relations": [
			{"from": "pkg/core", "to": "SQLiteStore", "type": "defines"},
			{"from": "pkg/core", "to": "SQLiteStore", "type": "defines"},
			{"from": "SQLiteStore", "to": "HNSWIndex", "type": ""},
			{"from": "SQLiteStore", "to": "SQLiteStore", "type": "calls"}
		]
	}`
	if err := os.WriteFile(cgPath, []byte(cgJSON), 0o644); err != nil {
		t.Fatalf("write codegraph.json: %v", err)
	}
	runImportCodeGraph([]string{cgPath})

	// 2. Agent memory import from an isolated temp root (dry-run + real import + organize).
	memRoot := t.TempDir()
	claudeDir := filepath.Join(memRoot, "memory")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "prefs.md"), []byte("# Preferences\nAlways use go test -race before push.\n"), 0o644); err != nil {
		t.Fatalf("write prefs.md: %v", err)
	}
	runImportAgentMemory([]string{"--dry-run", "--since", "30d", "--max", "5", memRoot})
	runImportAgentMemory([]string{memRoot})
}

func TestCLIZeroCoverageOneShotsAndLLM(t *testing.T) {
	dbPath := useLocalBrain(t)
	ctx := context.Background()
	t.Setenv("CORTEXDB_LLM_BASE_URL", "")
	t.Setenv("CORTEXDB_LLM_URL", "")
	t.Setenv("CORTEXDB_LLM_API_KEY", "")

	// Empty-brain memory usage branch.
	runMemoryUsage(nil)

	// Seed memories + entities + bitemporal relations.
	db, err := openBrainDB(dbPath)
	if err != nil {
		t.Fatalf("openBrainDB: %v", err)
	}
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
		MemoryID:   "m-used-1",
		Role:       "fact",
		Scope:      "global",
		Content:    "Alice maintains checkout-service and payments-db.",
		Importance: 0.85,
		Metadata: map[string]any{
			"recall_count":     float64(4),
			"last_recalled_at": time.Now().UTC().Format(time.RFC3339),
		},
		Entities: []cortexdb.ToolEntityInput{
			{Name: "Alice", Type: "person"},
			{Name: "alice", Type: "person"},
			{Name: "checkout-service", Type: "service"},
			{Name: "payments-db", Type: "database"},
		},
		Relations: []cortexdb.ToolRelationInput{
			{From: "Alice", To: "checkout-service", Type: "owns", ValidFrom: "2024-01-01T00:00:00Z"},
			{From: "checkout-service", To: "payments-db", Type: "depends_on", ValidFrom: "2024-01-01T00:00:00Z"},
		},
	}); err != nil {
		t.Fatalf("SaveMemory 1: %v", err)
	}
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
		MemoryID:   "m-never-2",
		Role:       "note",
		Content:    "Old unused note for stale candidate testing.",
		Importance: 0.3,
	}); err != nil {
		t.Fatalf("SaveMemory 2: %v", err)
	}
	_ = db.Close()

	// 1. Neo4j export (CSV + Cypher)
	neoCSV := filepath.Join(t.TempDir(), "neo-csv")
	runExportNeo4j([]string{neoCSV})
	neoCypher := filepath.Join(t.TempDir(), "neo-cypher")
	runExportNeo4j([]string{"--cypher", neoCypher})

	// 2. Memory HTML
	memHTMLDir := filepath.Join(t.TempDir(), "mem-html")
	runMemoryHTML(memHTMLDir)
	if _, err := os.Stat(filepath.Join(memHTMLDir, "memory.html")); err != nil {
		t.Fatalf("expected memory.html: %v", err)
	}

	// 3. Graph cleanup (dry-run + flags)
	runGraphCleanup([]string{"--dry-run", "--limit", "50"})
	runGraphCleanup([]string{"--prune-only", "--dry-run"})
	runGraphCleanup([]string{"--dangling-only", "--dry-run"})
	runGraphCleanup([]string{"--reindex-only", "--dry-run"})

	// 4. Resolve entities (dry-run, types, merge-all)
	runResolveEntities([]string{"--dry-run", "--types", "person,service"})
	runResolveEntities([]string{"--dry-run", "--types=person,,service", "--merge-all"})

	// 5. Memory usage (populated, stale-days=0 so never-recalled shows up)
	runMemoryUsage([]string{"--top", "5", "--stale-days", "0"})

	// 6. Global search (deterministic no-LLM mode + explicit level)
	runGlobalSearch([]string{"--level", "0", "checkout-service"})

	// 7. Facts as-of (valid RFC3339, invalid timestamp, --from, --type)
	runFactsAsOf([]string{"2026-06-01T00:00:00Z", "--from", "Alice", "--type", "owns"})
	runFactsAsOf([]string{"not-a-timestamp"})

	// 8. Shell completions (bash, zsh, fish)
	for _, sh := range []string{"bash", "zsh", "fish"} {
		code, out, errOut := runCLI(t, ProgCortexDB, "completion", sh)
		if code != exitOK || strings.TrimSpace(out) == "" {
			t.Errorf("completion %s: code=%d err=%q", sh, code, errOut)
		}
	}

	// 9. chatLLM (Ollama native + OpenAI-compatible + error branches) + runGraphUpdate
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/chat" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": map[string]any{"content": `{"edits":[{"op":"add","kind":"entity","name":"Redis","type":"database","reason":"mentioned"}]}`},
			})
			return
		}
		http.Error(w, "bad", http.StatusInternalServerError)
	}))
	defer ollamaSrv.Close()

	t.Setenv("CORTEXDB_LLM_BASE_URL", ollamaSrv.URL)
	t.Setenv("CORTEXDB_LLM_MODEL", "test-model")
	llm := newOrganizeLLM()
	if llm == nil {
		t.Fatalf("expected non-nil ollama LLM")
	}
	if out, err := llm.GenerateJSON(ctx, "sys", "usr"); err != nil || !strings.Contains(string(out), "Redis") {
		t.Fatalf("GenerateJSON ollama: out=%q err=%v", string(out), err)
	}

	// runGraphUpdate with dry-run + JSON output using fake Ollama server.
	txtPath := filepath.Join(t.TempDir(), "update.txt")
	if err := os.WriteFile(txtPath, []byte("Checkout service also uses Redis for caching."), 0o644); err != nil {
		t.Fatalf("write update.txt: %v", err)
	}
	t.Setenv("CORTEXDB_JSON", "1")
	runGraphUpdate([]string{txtPath, "--dry-run"})
	runGraphUpdate([]string{txtPath, "--allow-delete"})

	// OpenAI-compatible path (both success and empty choices / HTTP error).
	openAISrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer ok":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": `{"ok":true}`}}},
			})
		case "Bearer empty":
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{}})
		default:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}
	}))
	defer openAISrv.Close()

	t.Setenv("CORTEXDB_LLM_BASE_URL", openAISrv.URL+"/v1")
	t.Setenv("CORTEXDB_LLM_API_KEY", "ok")
	if out, err := newOrganizeLLM().GenerateJSON(ctx, "sys", "usr"); err != nil || !strings.Contains(string(out), "ok") {
		t.Fatalf("GenerateJSON openai ok: out=%q err=%v", string(out), err)
	}
	t.Setenv("CORTEXDB_LLM_API_KEY", "empty")
	if _, err := newOrganizeLLM().GenerateJSON(ctx, "sys", "usr"); err == nil {
		t.Errorf("expected error for empty choices")
	}
	t.Setenv("CORTEXDB_LLM_API_KEY", "bad")
	if _, err := newOrganizeLLM().GenerateJSON(ctx, "sys", "usr"); err == nil {
		t.Errorf("expected HTTP error for bad key")
	}
}
