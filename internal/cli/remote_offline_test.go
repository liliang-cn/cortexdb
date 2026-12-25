package cli

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/liliang-cn/cortexdb/v2/pkg/authz"
	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	rpcv1 "github.com/liliang-cn/cortexdb/v2/pkg/rpc/v1"
	"github.com/liliang-cn/cortexdb/v2/pkg/rpcserver"
)

// movableBrain is a shared brain that can go away and come back at the same
// address.
type movableBrain struct {
	t    *testing.T
	addr string
	db   *cortexdb.DB
	opts rpcserver.Options
	stop func()
}

func newMovableBrain(t *testing.T, opts rpcserver.Options) *movableBrain {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	opts.DBPath = filepath.Join(t.TempDir(), "shared.db")
	db, err := cortexdb.Open(cortexdb.DefaultConfig(opts.DBPath))
	if err != nil {
		t.Fatal(err)
	}
	b := &movableBrain{t: t, addr: "127.0.0.1:0", db: db, opts: opts}
	b.up()
	t.Cleanup(func() { b.down(); _ = db.Close() })
	return b
}

func (b *movableBrain) up() {
	b.t.Helper()
	lis, err := net.Listen("tcp", b.addr)
	if err != nil {
		b.t.Fatal(err)
	}
	b.addr = lis.Addr().String()
	srv := rpcserver.New(b.db, b.opts)
	go func() { _ = srv.Serve(lis) }()
	b.stop = srv.Stop
}

func (b *movableBrain) down() { b.stop() }

// link is a fresh client, as a new process would have.
func (b *movableBrain) link(token string) *brainLink {
	b.t.Helper()
	conn, err := dialCortexDB(b.addr, token)
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = conn.Close() })
	return linkBrain(rpcv1.NewToolsServiceClient(conn), b.addr, token)
}

func callLink(l *brainLink, name string, args any) (string, error) {
	raw, _ := json.Marshal(args)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	resp, err := l.CallTool(ctx, &rpcv1.CallToolRequest{Name: name, ArgsJson: string(raw)})
	return resp.GetResultJson(), err
}

func memoryText(t *testing.T, db *cortexdb.DB, id string) string {
	t.Helper()
	got, err := db.GetMemory(context.Background(), cortexdb.MemoryGetRequest{MemoryID: id})
	if err != nil {
		return ""
	}
	return got.Memory.Content
}

func TestSavesWaitForTheBrain(t *testing.T) {
	b := newMovableBrain(t, rpcserver.Options{Token: "secret"})
	ctx := context.Background()
	b.down()

	l := b.link("secret")
	out, err := callLink(l, "memory_save", map[string]any{"memory_id": "m1", "content": "first wording", "scope": "global"})
	if err != nil || !strings.Contains(out, `"queued":true`) || !strings.Contains(out, "not in the shared brain yet") {
		t.Fatalf("save while away: %s, %v", out, err)
	}
	if _, err := callLink(l, "memory_save", map[string]any{"memory_id": "m1", "content": "second wording", "scope": "global"}); err != nil {
		t.Fatal(err)
	}
	if _, err := callLink(l, "knowledge_save", map[string]any{"knowledge_id": "k1", "content": "the runbook"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"memory_delete", "memory_update"} {
		if _, err := callLink(l, name, map[string]any{"memory_id": "m1", "content": "x"}); err == nil || !strings.Contains(err.Error(), "NOT done") {
			t.Errorf("%s while away: %v", name, err)
		}
	}
	if _, err := callLink(l, "memory_search", map[string]any{"query": "wording"}); err == nil || !strings.Contains(err.Error(), "cannot be reached") {
		t.Errorf("search while away: %v", err)
	}
	files := saves(l.outbox())
	if len(files) != 3 {
		t.Fatalf("%d saves wait, want 3", len(files))
	}
	if info, _ := os.Stat(files[0]); info.Mode().Perm() != 0o600 {
		t.Errorf("a waiting save has mode %v", info.Mode())
	}

	b.up()
	sent, refused, err := b.link("secret").sendWaiting(ctx)
	if sent != 3 || refused != 0 || err != nil {
		t.Fatalf("sent %d, refused %d, %v", sent, refused, err)
	}
	if got := memoryText(t, b.db, "m1"); got != "second wording" {
		t.Errorf("m1 is %q", got)
	}
	got, err := b.db.GetMemory(ctx, cortexdb.MemoryGetRequest{MemoryID: "m1"})
	if err != nil || got.Memory.Metadata["date"] != time.Now().Format("2006-01-02") {
		t.Errorf("m1 does not say when it was saved: %v, %v", got, err)
	}
	if _, err := b.db.GetKnowledge(ctx, cortexdb.KnowledgeGetRequest{KnowledgeID: "k1"}); err != nil {
		t.Error(err)
	}
	if n := waiting(l.outbox()); n != 0 {
		t.Errorf("%d still wait", n)
	}
}

// What somebody else wrote while this machine was away stays.
func TestAWaitingSaveDoesNotOverwriteNewerText(t *testing.T) {
	b := newMovableBrain(t, rpcserver.Options{})
	ctx := context.Background()
	write := func(id, content string) {
		t.Helper()
		if _, err := b.db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: id, Content: content, Scope: "global"}); err != nil {
			t.Fatal(err)
		}
	}
	write("edited", "old")
	write("deleted", "old")
	write("arrived", "old")
	b.down()
	l := b.link("")
	for _, id := range []string{"edited", "deleted", "arrived", "alone"} {
		if _, err := callLink(l, "memory_save", map[string]any{"memory_id": id, "content": "from the laptop", "scope": "global"}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(1100 * time.Millisecond) // the feed's clock counts whole seconds on some stores
	write("edited", "from the desktop")
	if _, err := b.db.DeleteMemory(ctx, cortexdb.MemoryDeleteRequest{MemoryID: "deleted"}); err != nil {
		t.Fatal(err)
	}
	write("arrived", "from the laptop") // the answer to the save was lost
	b.up()
	l = b.link("")
	sent, refused, err := l.sendWaiting(ctx)
	if sent != 2 || refused != 2 || err != nil {
		t.Fatalf("sent %d, refused %d, %v", sent, refused, err)
	}
	if got := memoryText(t, b.db, "edited"); got != "from the desktop" {
		t.Errorf("edited is %q", got)
	}
	if got := memoryText(t, b.db, "deleted"); got != "" {
		t.Errorf("deleted is back: %q", got)
	}
	if got := memoryText(t, b.db, "alone"); got != "from the laptop" {
		t.Errorf("alone is %q", got)
	}

	// The user sees what was refused and can have it anyway.
	t.Setenv("CORTEXDB_REMOTE", b.addr)
	t.Setenv("CORTEXDB_GRPC_TOKEN", "")
	code, out, errOut := runCLI(t, ProgCortexDB, "outbox", "list")
	if code != exitOK || strings.Count(out, "refused: ") != 2 || !strings.Contains(out, "memory_save edited") {
		t.Fatalf("outbox list: %d\n%s%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, ProgCortexDB, "outbox", "send", "--refused")
	if code != exitOK || !strings.Contains(out, "Sent 2, refused 0, still waiting 0") {
		t.Fatalf("outbox send: %d\n%s%s", code, out, errOut)
	}
	if got := memoryText(t, b.db, "edited"); got != "from the laptop" {
		t.Errorf("edited is %q after --refused", got)
	}
}

// A wrong token is not the saves' fault: they wait for the right one.
func TestSavesOutliveAWrongToken(t *testing.T) {
	b := newMovableBrain(t, rpcserver.Options{Token: "secret"})
	l := b.link("wrong")
	if err := l.keep("memory_save", `{"memory_id":"m1","content":"x"}`); err != nil {
		t.Fatal(err)
	}
	if sent, refused, err := l.sendWaiting(context.Background()); sent+refused != 0 || err == nil {
		t.Fatalf("sent %d, refused %d, %v", sent, refused, err)
	}
	if waiting(l.outbox()) != 1 {
		t.Error("the save is gone")
	}
}

// The MCP server starts without the brain and takes over its tools later.
func TestServerStartsWithoutTheBrain(t *testing.T) {
	b := newMovableBrain(t, rpcserver.Options{})
	ctx := context.Background()
	b.down()
	l := b.link("")
	server, err := newRemoteMCPServer(ctx, l, b.addr)
	if err != nil {
		t.Fatal(err)
	}
	core, err := parseToolSelection("")
	if err != nil {
		t.Fatal(err)
	}
	limitTools(server, core)
	session, err := connectToolSession(ctx, server, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer session.close()
	list, err := session.ListTools(ctx, nil)
	if err != nil || len(list.Tools) < 10 {
		t.Fatalf("%d tools, %v", len(list.Tools), err)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "memory_save", Arguments: map[string]any{"memory_id": "m1", "content": "kept"}})
	if err != nil || res.IsError {
		t.Fatalf("%v, %v", res, err)
	}

	// The list was made up by this version; the brain's own has one tool less
	// and another text.
	l.stale.Tools = append(l.stale.Tools, &rpcv1.ToolDefinition{Name: "gone_tool"})
	b.up()
	for deadline := time.Now().Add(20 * time.Second); l.stale != nil && time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		l.catchUp(ctx, server)
	}
	if l.stale != nil {
		t.Fatal("the brain's list was not taken over")
	}
	if got := memoryText(t, b.db, "m1"); got != "kept" {
		t.Errorf("m1 is %q", got)
	}
	if _, err := os.Stat(l.catalogue()); err != nil {
		t.Error("the brain's list was not kept for next time")
	}
	if res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "memory_get", Arguments: map[string]any{"memory_id": "m1"}}); err != nil || res.IsError {
		t.Errorf("%v, %v", res, err)
	}
}

func TestCopyAnswersWhileTheBrainIsAway(t *testing.T) {
	t.Setenv("CORTEXDB_REMOTE_COPY", "1")
	b := newMovableBrain(t, rpcserver.Options{})
	ctx := context.Background()
	save := func(id, content, scope, user string) {
		t.Helper()
		if _, err := b.db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: id, Content: content, Scope: scope, UserID: user, Namespace: "n", Metadata: map[string]any{"topic": "deploys"}}); err != nil {
			t.Fatal(err)
		}
	}
	save("deploy", "Deploys go through the harbour pipeline", "global", "")
	save("mine", "Ana prefers the lighthouse theme", "user", "ana")
	save("old", "The kiosk uses port 9000", "global", "")
	if _, err := b.db.SaveKnowledge(ctx, cortexdb.KnowledgeSaveRequest{KnowledgeID: "runbook", Title: "Runbook", Content: "Restart the zeppelin service, then the relay."}); err != nil {
		t.Fatal(err)
	}
	l := b.link("")
	renew := func() {
		t.Helper()
		if err := l.copy.renew(ctx, l.ToolsServiceClient, l.dir); err != nil {
			t.Fatal(err)
		}
	}
	renew()
	first := l.copy.state()
	if !first.Full {
		t.Fatalf("state %+v", first)
	}
	// By the feed from here on: a change, a deletion, a new document.
	save("deploy", "Deploys go through the canal pipeline", "global", "")
	if _, err := b.db.DeleteMemory(ctx, cortexdb.MemoryDeleteRequest{MemoryID: "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.SaveKnowledge(ctx, cortexdb.KnowledgeSaveRequest{KnowledgeID: "later", Content: "The abacus room is upstairs."}); err != nil {
		t.Fatal(err)
	}
	renew()
	if now := l.copy.state(); now.Cursor <= first.Cursor {
		t.Errorf("the feed was not followed: %+v then %+v", first, now)
	}
	if info, err := os.Stat(l.copy.path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("copy: %v, %v", info, err)
	}

	cases := []struct {
		tool       string
		args       map[string]any
		want, lack string
	}{
		{"memory_search", map[string]any{"query": "deploys pipeline", "scope": "global", "namespace": "n"}, "canal", "harbour"},
		{"memory_search", map[string]any{"query": "lighthouse theme", "scope": "user", "user_id": "ana", "namespace": "n"}, "Ana prefers", "nothing"},
		{"memory_list_all", map[string]any{}, `"topic":"deploys"`, "kiosk"},
		{"knowledge_search", map[string]any{"query": "zeppelin"}, "runbook", "nothing"},
		{"knowledge_search", map[string]any{"query": "abacus"}, "later", "nothing"},
		{"knowledge_memory_recall", map[string]any{"query": "deploys pipeline", "scope": "global", "namespace": "n"}, "canal", "harbour"},
	}
	for _, c := range cases {
		out, err := callLink(l, c.tool, c.args)
		if err != nil || !strings.Contains(out, c.want) || strings.Contains(out, c.lack) || strings.Contains(out, "offline_copy") {
			t.Errorf("the brain itself, %s %v: %v\n%s", c.tool, c.args, err, out)
		}
	}
	b.down()
	l = b.link("")
	for _, c := range cases {
		out, err := callLink(l, c.tool, c.args)
		if err != nil || !strings.Contains(out, c.want) || strings.Contains(out, c.lack) || !strings.Contains(out, "copy on this machine, as of") {
			t.Errorf("%s %v: %v\n%s", c.tool, c.args, err, out)
		}
	}
	if _, err := callLink(l, "graph_cypher_query", map[string]any{"query": "MATCH (n) RETURN id(n)"}); err == nil {
		t.Error("the copy answered a question about a graph it does not have")
	}
	// What is saved meanwhile is found at once.
	if _, err := callLink(l, "memory_save", map[string]any{"memory_id": "new", "content": "The gondola key is under the mat", "scope": "global"}); err != nil {
		t.Fatal(err)
	}
	if out, err := callLink(l, "memory_search", map[string]any{"query": "gondola key", "scope": "global"}); err != nil || !strings.Contains(out, "under the mat") {
		t.Errorf("%v\n%s", err, out)
	}
	hits := runRecallRemote(b.addr, "", "where is the gondola key?", recallSituation{}, 3)
	if len(hits) == 0 || !strings.Contains(hits[0].Trail, "copy of the shared brain") {
		t.Errorf("the hook got %+v", hits)
	}
}

func TestNoCopyUnlessAskedFor(t *testing.T) {
	b := newMovableBrain(t, rpcserver.Options{})
	l := b.link("")
	l.catchUp(context.Background(), mcp.NewServer(&mcp.Implementation{Name: "x"}, nil))
	if files, _ := filepath.Glob(filepath.Join(l.dir, "copy*")); l.copy != nil || len(files) > 0 {
		t.Errorf("a copy was made: %v", files)
	}
}

// A key confined to a part of the brain may not list it, so it has no copy,
// and one made while it still could is taken off the disk. Its saves wait like
// any other's.
func TestNoCopyForAConfinedKey(t *testing.T) {
	t.Setenv("CORTEXDB_REMOTE_COPY", "1")
	b := newMovableBrain(t, rpcserver.Options{Token: "ana"})
	ctx := context.Background()
	if _, err := b.db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "bob", Content: "the lantern is Bob's", Scope: "global", Namespace: "bob"}); err != nil {
		t.Fatal(err)
	}
	l := b.link("ana")
	if err := l.copy.renew(ctx, l.ToolsServiceClient, l.dir); err != nil {
		t.Fatal(err)
	}
	b.down()

	keys, err := authz.NewKeySet([]authz.Key{{ID: "ana", Secret: "ana", Clearance: authz.ReadWrite, Scope: authz.Scope{Namespaces: []string{"ana"}}}})
	if err != nil {
		t.Fatal(err)
	}
	b.opts.Token, b.opts.Keys = "", keys
	if _, err := callLink(l, "memory_save", map[string]any{"memory_id": "mine", "content": "x", "scope": "global", "namespace": "ana"}); err != nil {
		t.Fatal(err)
	}
	b.up()
	l = b.link("ana")
	l.catchUp(ctx, mcp.NewServer(&mcp.Implementation{Name: "x"}, nil))
	if files, _ := filepath.Glob(filepath.Join(l.dir, "copy*.*")); len(files) > 0 || !l.copy.off {
		t.Errorf("the copy is still there: %v", files)
	}
	if got := memoryText(t, b.db, "mine"); got != "x" {
		t.Errorf("the waiting save is %q", got)
	}
}
