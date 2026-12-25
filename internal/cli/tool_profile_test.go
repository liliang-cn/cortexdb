package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	rpcv1 "github.com/liliang-cn/cortexdb/v2/pkg/rpc/v1"
)

// servedAgent connects an agent to the local server as serve would run it
// under CORTEXDB_TOOLS=spec.
func servedAgent(t *testing.T, spec string) (*mcp.ClientSession, *cortexdb.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tools.db")
	db, err := cortexdb.Open(cortexdb.DefaultConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server := newLocalMCPServer(db, path)
	sel, err := parseToolSelection(spec)
	if err != nil {
		t.Fatal(err)
	}
	limitTools(server, sel)
	return connectAgent(t, server), db
}

func TestServeListsTheCoreToolsByDefault(t *testing.T) {
	session, _ := servedAgent(t, "")
	tools := agentTools(t, session)
	for _, name := range append([]string{findToolsName, callReadToolName, callWriteToolName}, coreTools...) {
		if tools[name] == nil {
			t.Errorf("%s is not listed", name)
		}
	}
	if want := len(coreTools) + 3; len(tools) != want {
		t.Errorf("%d tools listed, want %d", len(tools), want)
	}
	// What the short list is for: every host that loads all of it pays for it
	// in every conversation. The whole catalogue is about 180,000 characters.
	body := 0
	for _, tool := range tools {
		raw, err := json.Marshal(map[string]any{"name": tool.Name, "description": tool.Description, "inputSchema": tool.InputSchema})
		if err != nil {
			t.Fatal(err)
		}
		body += len(raw)
	}
	if body > 32000 {
		t.Errorf("the listed definitions are %d characters, over the 32,000 the core list is held to", body)
	}
	if got := session.InitializeResult().Instructions; !strings.Contains(got, findToolsName) || !strings.Contains(got, "knowledge_memory_") {
		t.Errorf("the instructions lost their own text or do not mention %s: %q", findToolsName, got)
	}
}

func TestToolSelection(t *testing.T) {
	all, _ := servedAgent(t, "all")
	everything := agentTools(t, all)
	if len(everything) < 150 || everything[findToolsName] != nil {
		t.Errorf("CORTEXDB_TOOLS=all lists %d tools, gate listed: %v", len(everything), everything[findToolsName] != nil)
	}
	some, _ := servedAgent(t, "core, workflow_*,ontology_get")
	listed := agentTools(t, some)
	for name := range everything {
		core := false
		for _, c := range coreTools {
			core = core || c == name
		}
		want := core || strings.HasPrefix(name, "workflow_") || name == "ontology_get"
		if (listed[name] != nil) != want {
			t.Errorf("core,workflow_*,ontology_get: %s listed = %v, want %v", name, listed[name] != nil, want)
		}
	}
	if _, err := parseToolSelection("core,[bad"); err == nil {
		t.Error("a pattern that cannot be read was accepted")
	}
}

func TestAToolThatIsNotListedStillRuns(t *testing.T) {
	session, _ := servedAgent(t, "")
	// By its own name, as a host with an older list or a script calls it.
	const hidden = "knowledge_graph_namespace_list"
	if agentTools(t, session)[hidden] != nil {
		t.Fatalf("%s is listed, so it shows nothing here", hidden)
	}
	direct, failed := agentCall(t, session, hidden, nil)
	if failed {
		t.Fatalf("%s by name: %s", hidden, direct)
	}
	ctx := context.Background()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: callReadToolName, Arguments: map[string]any{"name": hidden}})
	if err != nil || res.IsError {
		t.Fatalf("%s through %s: %v %+v", hidden, callReadToolName, err, res)
	}
	if res.StructuredContent == nil {
		t.Error("the structured result was lost on the way through")
	}
	if text := res.Content[0].(*mcp.TextContent).Text; text != direct {
		t.Errorf("through the gate: %s\nby name: %s", text, direct)
	}
}

func TestTheReadCallerRefusesWrites(t *testing.T) {
	session, db := servedAgent(t, "")
	ctx := context.Background()
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "keep", Scope: cortexdb.MemoryScopeGlobal, Content: "The deploy key rotates monthly."}); err != nil {
		t.Fatal(err)
	}
	remove := map[string]any{"name": "memory_delete", "arguments": map[string]any{"memory_id": "keep"}}
	text, failed := agentCall(t, session, callReadToolName, remove)
	if !failed || !strings.Contains(text, callWriteToolName) {
		t.Fatalf("a delete through %s: failed=%v %s", callReadToolName, failed, text)
	}
	if _, err := db.GetMemory(ctx, cortexdb.MemoryGetRequest{MemoryID: "keep"}); err != nil {
		t.Fatalf("the refused delete ran: %v", err)
	}
	if text, failed := agentCall(t, session, callWriteToolName, remove); failed {
		t.Fatalf("a delete through %s: %s", callWriteToolName, text)
	}
	if _, err := db.GetMemory(ctx, cortexdb.MemoryGetRequest{MemoryID: "keep"}); err == nil {
		t.Fatal("the delete reported success and the memory is still there")
	}
	// What a host is told of the two, which is what it asks the user by.
	tools := agentTools(t, session)
	if a := tools[callReadToolName].Annotations; a == nil || !a.ReadOnlyHint {
		t.Errorf("%s is not annotated read-only: %+v", callReadToolName, a)
	}
	if a := tools[callWriteToolName].Annotations; a == nil || a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
		t.Errorf("%s is not annotated destructive: %+v", callWriteToolName, a)
	}
}

func TestTheCallersSayWhatIsWrong(t *testing.T) {
	session, _ := servedAgent(t, "")
	for _, c := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"no name", map[string]any{"name": " "}, "needs the name"},
		{"misspelt", map[string]any{"name": "graph_statistic"}, "graph_statistics"},
		{"itself", map[string]any{"name": callWriteToolName}, "no tool"},
		// The tool's own check of its arguments still applies.
		{"bad arguments", map[string]any{"name": "memory_get", "arguments": map[string]any{"memory_id": 7}}, "memory_id"},
	} {
		text, failed := agentCall(t, session, callWriteToolName, c.args)
		if !failed || !strings.Contains(text, c.want) {
			t.Errorf("%s: failed=%v %q, want it to mention %q", c.name, failed, text, c.want)
		}
	}
	// Models write a nested object as a string of JSON often enough to read it.
	if text, failed := agentCall(t, session, callReadToolName, map[string]any{"name": "graph_list_all", "arguments": `{"limit": 1}`}); failed {
		t.Errorf("arguments given as a JSON string: %s", text)
	}
}

func TestFindTools(t *testing.T) {
	session, _ := servedAgent(t, "")
	find := func(args map[string]any) (names []string, tools []foundTool, unknown []string) {
		t.Helper()
		text, failed := agentCall(t, session, findToolsName, args)
		if failed {
			t.Fatalf("find_tools %v: %s", args, text)
		}
		var out struct {
			Tools   []foundTool `json:"tools"`
			Unknown []string    `json:"unknown"`
		}
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatal(err)
		}
		for _, f := range out.Tools {
			names = append(names, f.Name)
		}
		return names, out.Tools, out.Unknown
	}
	for query, want := range map[string]string{
		"shortest path between two entities":         "knowledge_memory_shortest_path",
		"run a SPARQL query":                         "knowledge_graph_query",
		"erase everything about a person":            "privacy_erase_subject",
		"import a CSV file":                          "importflow_run",
		"start a workflow":                           "workflow_start",
		"merge duplicate entities":                   "merge_entities",
		"what changed in the graph between two days": "graph_diff",
		"main themes of the whole knowledge base":    "global_search",
	} {
		names, tools, _ := find(map[string]any{"query": query})
		found := false
		for _, n := range names {
			found = found || n == want
		}
		if !found {
			t.Errorf("%q found %v, want %s among them", query, names, want)
		}
		if len(tools) > 0 && (tools[0].InputSchema == nil || tools[0].Effect == "" || tools[0].Effect == "unknown") {
			t.Errorf("%q: a match without its schema or effect: %+v", query, tools[0])
		}
	}
	names, _, unknown := find(map[string]any{"names": []string{"graph_diff", "no_such_tool"}})
	if len(names) != 1 || names[0] != "graph_diff" || len(unknown) != 1 || unknown[0] != "no_such_tool" {
		t.Errorf("by name: %v, unknown %v", names, unknown)
	}
	names, tools, _ := find(nil)
	if len(names) < 150 || tools[0].InputSchema != nil {
		t.Errorf("with no query: %d tools, schema given: %v", len(names), tools[0].InputSchema != nil)
	}
}

// A shared brain's tools go through the same gate, on this side of the bridge.
func TestTheSharedBrainIsServedThroughTheSameGate(t *testing.T) {
	const token = "shared-secret"
	addr, _ := startImportBrain(t, token)
	conn, err := dialCortexDB(addr, token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	server, err := newRemoteMCPServer(context.Background(), rpcv1.NewToolsServiceClient(conn), addr)
	if err != nil {
		t.Fatal(err)
	}
	sel, _ := parseToolSelection("core")
	limitTools(server, sel)
	session := connectAgent(t, server)
	tools := agentTools(t, session)
	if len(tools) != len(coreTools)+3 {
		t.Errorf("%d tools listed, want %d", len(tools), len(coreTools)+3)
	}
	if text, failed := agentCall(t, session, callReadToolName, map[string]any{"name": "graph_statistics"}); failed {
		t.Errorf("graph_statistics on the shared brain: %s", text)
	}
	if text, failed := agentCall(t, session, callReadToolName, map[string]any{"name": "memory_delete", "arguments": map[string]any{"memory_id": "x"}}); !failed || !strings.Contains(text, callWriteToolName) {
		t.Errorf("a delete through %s on the shared brain: failed=%v %s", callReadToolName, failed, text)
	}
}

// A brain from before tools stated their effects says nothing of a delete:
// that is not a reason to call it harmless.
func TestAToolOfUnknownEffectIsNotRead(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "old"}, nil)
	ran := false
	server.AddTool(&mcp.Tool{Name: "memory_delete", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ran = true
		return &mcp.CallToolResult{}, nil
	})
	sel, _ := parseToolSelection("core")
	limitTools(server, sel)
	if text, failed := agentCall(t, connectAgent(t, server), callReadToolName, map[string]any{"name": "memory_delete"}); !failed || ran {
		t.Errorf("an unannotated tool ran as read-only: %s", text)
	}
}

// A host answers a mod's call to a tool it was not given with "no connected
// MCP tool", which cortexdb-live reads as a server still starting: it would
// wait for good.
func TestTheLiveModsToolsAreListed(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "plugins", "cortexdb-live", "hooks", "register.tsx"))
	if err != nil {
		t.Fatal(err)
	}
	calls := regexp.MustCompile(`callTool\(\$, '([a-z_]+)'`).FindAllSubmatch(source, -1)
	if len(calls) == 0 {
		t.Fatal("found no tool call in the mod")
	}
	session, _ := servedAgent(t, "")
	tools := agentTools(t, session)
	for _, call := range calls {
		if name := string(call[1]); tools[name] == nil {
			t.Errorf("the mod calls %s, which is not listed by default", name)
		}
	}
}

func TestToolCallersRejectNonObjectArguments(t *testing.T) {
	session, _ := servedAgent(t, "")
	for _, caller := range []struct {
		via    string
		target string
	}{
		{callReadToolName, "graph_list_all"},
		{callWriteToolName, "memory_save"},
	} {
		for _, bad := range []struct {
			label string
			args  any
		}{
			{"stringified number", "42"},
			{"raw number", 42},
			{"raw array", []int{1, 2}},
			{"stringified array", "[1, 2]"},
			{"plain string", "not-json"},
		} {
			text, failed := agentCall(t, session, caller.via, map[string]any{
				"name":      caller.target,
				"arguments": bad.args,
			})
			if !failed || !strings.Contains(text, "arguments must be a JSON object") {
				t.Errorf("%s(%s) with %s: failed=%v %q, want arguments must be a JSON object", caller.via, caller.target, bad.label, failed, text)
			}
		}
	}
}

func TestRenderGraphHTMLRefusedByCallReadTool(t *testing.T) {
	allSession, _ := servedAgent(t, "all")
	tool := agentTools(t, allSession)["render_graph_html"]
	if tool == nil {
		t.Fatal("render_graph_html is not registered")
	}
	if tool.Annotations == nil || tool.Annotations.ReadOnlyHint {
		t.Fatalf("render_graph_html must not be annotated read-only: %+v", tool.Annotations)
	}

	session, _ := servedAgent(t, "")
	text, failed := agentCall(t, session, callReadToolName, map[string]any{"name": "render_graph_html"})
	if !failed || !strings.Contains(text, callWriteToolName) {
		t.Fatalf("render_graph_html through %s: failed=%v %q, want refusal directing to %s", callReadToolName, failed, text, callWriteToolName)
	}
}

func TestDispatchFlagArgAdvancesPastConsumedValue(t *testing.T) {
	if got, ok := flagArg([]string{"--tools", "--tools", "all"}, "--tools"); !ok || got != "--tools" {
		t.Errorf("flagArg(--tools --tools all) = (%q, %v), want (--tools, true)", got, ok)
	}
	if got, ok := flagArg([]string{"--tools", "--", "--tools", "all"}, "--tools"); !ok || got != "all" {
		t.Errorf("flagArg(--tools -- --tools all) = (%q, %v), want (all, true)", got, ok)
	}
}

func TestServeInvalidToolSelectionQuietPrintsStderr(t *testing.T) {
	t.Setenv(toolsEnv, "")
	origLog := log.Writer()
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	t.Cleanup(func() {
		os.Stderr = origStderr
		log.SetOutput(origLog)
		_ = r.Close()
	})

	var out bytes.Buffer
	inv := &invocation{prog: ProgCortexDB, format: "text", stdin: strings.NewReader(""), stdout: &out, stderr: w}
	code := run(inv, []string{"--quiet", "serve", "--tools", "core,[bad"})
	_ = w.Close()
	stderrBytes, _ := io.ReadAll(r)
	if code != exitUsage {
		t.Errorf("exit code = %d, want %d (stderr=%q)", code, exitUsage, string(stderrBytes))
	}
	if !strings.Contains(string(stderrBytes), toolsEnv) {
		t.Errorf("stderr = %q, want mention of %s even with --quiet", string(stderrBytes), toolsEnv)
	}
}
