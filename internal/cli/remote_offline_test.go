package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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
	now := l.copy.state()
	if now.Cursor <= first.Cursor {
		t.Errorf("the feed was not followed: %+v then %+v", first, now)
	}
	if now.File == "" {
		t.Errorf("copy state did not record active filename: %+v", now)
	}
	if info, err := os.Stat(l.copy.activePath(now)); err != nil || info.Mode().Perm() != 0o600 {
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

type fakeToolsClient struct {
	rpcv1.ToolsServiceClient
	call func(ctx context.Context, in *rpcv1.CallToolRequest) (*rpcv1.CallToolResponse, error)
}

func (f *fakeToolsClient) CallTool(ctx context.Context, in *rpcv1.CallToolRequest, _ ...grpc.CallOption) (*rpcv1.CallToolResponse, error) {
	return f.call(ctx, in)
}

func TestCopyAtomicSwapAndBackwardCompat(t *testing.T) {
	t.Setenv("CORTEXDB_REMOTE_COPY", "1")
	b := newMovableBrain(t, rpcserver.Options{})
	ctx := context.Background()
	if _, err := b.db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "m1", Content: "first replica content", Scope: "global"}); err != nil {
		t.Fatal(err)
	}
	l := b.link("")
	if err := l.copy.renew(ctx, l.ToolsServiceClient, l.dir); err != nil {
		t.Fatal(err)
	}
	first := l.copy.state()
	if first.File == "" || first.File == "copy.db" {
		t.Fatalf("expected unique copy filename, got %+v", first)
	}
	// Run copyAll again while a reader concurrently reads from the copy.
	if _, err := b.db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "m2", Content: "second replica content", Scope: "global"}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				_, _ = l.copy.answer(ctx, "memory_get", `{"memory_id":"m1"}`, "offline")
			}
		}
	}()
	if err := l.copy.copyAll(ctx, makeBrainCall(ctx, l.ToolsServiceClient)); err != nil {
		close(done)
		wg.Wait()
		t.Fatal(err)
	}
	close(done)
	wg.Wait()

	second := l.copy.state()
	if second.File == "" || second.File == first.File {
		t.Fatalf("expected fresh filename after second copyAll: first=%+v second=%+v", first, second)
	}
	if _, err := os.Stat(filepath.Join(l.dir, first.File)); !os.IsNotExist(err) {
		t.Errorf("old copy file %s was not removed: %v", first.File, err)
	}
	if resp, ok := l.copy.answer(ctx, "memory_get", `{"memory_id":"m2"}`, "offline"); !ok || !strings.Contains(resp.GetResultJson(), "second replica content") {
		t.Errorf("answer after swap: ok=%v resp=%v", ok, resp)
	}

	// Backward compatibility: legacy copy.json with no "file" field defaults to copy.db.
	legacyDir := filepath.Join(t.TempDir(), "legacy")
	legacyCopy := &brainCopy{path: filepath.Join(legacyDir, "copy.db")}
	db, err := openCopyDB(legacyCopy.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "leg", Content: "legacy copy record", Scope: "global"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := legacyCopy.setState(copyState{Cursor: 1, AsOf: time.Now(), Full: true}); err != nil {
		t.Fatal(err)
	}
	if resp, ok := legacyCopy.answer(ctx, "memory_get", `{"memory_id":"leg"}`, "offline"); !ok || !strings.Contains(resp.GetResultJson(), "legacy copy record") {
		t.Errorf("legacy copy.json did not default to copy.db: ok=%v resp=%v", ok, resp)
	}
}

func TestCopyFollowFeedDoesNotAdvanceCursorOnLocalWriteError(t *testing.T) {
	t.Setenv("CORTEXDB_REMOTE_COPY", "1")
	b := newMovableBrain(t, rpcserver.Options{})
	ctx := context.Background()
	if _, err := b.db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "m1", Content: "initial", Scope: "global"}); err != nil {
		t.Fatal(err)
	}
	l := b.link("")
	if err := l.copy.renew(ctx, l.ToolsServiceClient, l.dir); err != nil {
		t.Fatal(err)
	}
	before := l.copy.state()

	// Create a new change on the server, then make the local copy file read-only
	// so local SQLite writes fail.
	if _, err := b.db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "m2", Content: "new change", Scope: "global"}); err != nil {
		t.Fatal(err)
	}
	active := l.copy.activePath(before)
	if err := os.Chmod(active, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(active, 0o600) })

	// Also make directory read-only so SQLite cannot create -wal/-shm.
	if err := os.Chmod(l.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(l.dir, 0o700) })

	state := before
	if _, err := l.copy.followFeed(ctx, makeBrainCall(ctx, l.ToolsServiceClient), &state); err == nil {
		t.Fatal("expected local SQLite write error from followFeed")
	}
	_ = os.Chmod(l.dir, 0o700)
	_ = os.Chmod(active, 0o600)
	after := l.copy.state()
	if after.Cursor != before.Cursor {
		t.Errorf("cursor advanced despite local write error: before=%d after=%d", before.Cursor, after.Cursor)
	}
}

func TestCopyReconcilesRefusedSaves(t *testing.T) {
	t.Setenv("CORTEXDB_REMOTE_COPY", "1")
	b := newMovableBrain(t, rpcserver.Options{})
	ctx := context.Background()
	if _, err := b.db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "edited", Content: "old", Scope: "global"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "deleted", Content: "old", Scope: "global"}); err != nil {
		t.Fatal(err)
	}
	l := b.link("")
	if err := l.copy.renew(ctx, l.ToolsServiceClient, l.dir); err != nil {
		t.Fatal(err)
	}

	b.down()
	l = b.link("")
	if _, err := callLink(l, "memory_save", map[string]any{"memory_id": "edited", "content": "from laptop", "scope": "global"}); err != nil {
		t.Fatal(err)
	}
	if _, err := callLink(l, "memory_save", map[string]any{"memory_id": "deleted", "content": "from laptop", "scope": "global"}); err != nil {
		t.Fatal(err)
	}
	// While offline, copy has the local queued edits.
	if resp, ok := l.copy.answer(ctx, "memory_get", `{"memory_id":"edited"}`, "offline"); !ok || !strings.Contains(resp.GetResultJson(), "from laptop") {
		t.Fatalf("expected offline copy to show laptop edit, got ok=%v %v", ok, resp)
	}

	time.Sleep(1100 * time.Millisecond)
	if _, err := b.db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "edited", Content: "from desktop", Scope: "global"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.DeleteMemory(ctx, cortexdb.MemoryDeleteRequest{MemoryID: "deleted"}); err != nil {
		t.Fatal(err)
	}

	b.up()
	l = b.link("")
	sent, refused, err := l.sendWaiting(ctx)
	if sent != 0 || refused != 2 || err != nil {
		t.Fatalf("sent=%d refused=%d err=%v", sent, refused, err)
	}
	// Copy must be reconciled immediately without needing a full renew.
	if resp, ok := l.copy.answer(ctx, "memory_get", `{"memory_id":"edited"}`, "offline"); !ok || !strings.Contains(resp.GetResultJson(), "from desktop") {
		t.Errorf("copy was not reconciled to desktop version: ok=%v %v", ok, resp)
	}
	if resp, ok := l.copy.answer(ctx, "memory_get", `{"memory_id":"deleted"}`, "offline"); ok {
		t.Errorf("deleted record still present in copy after refusal: %s", resp.GetResultJson())
	}
}

func TestRefusesAllowlistAndTransientRetries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, c := range []codes.Code{
		codes.InvalidArgument,
		codes.FailedPrecondition,
		codes.PermissionDenied,
		codes.NotFound,
		codes.OutOfRange,
		codes.AlreadyExists,
	} {
		if !refuses(status.Error(c, "client error")) {
			t.Errorf("refuses(%v) = false, want true", c)
		}
	}
	for _, c := range []codes.Code{
		codes.Internal,
		codes.Unknown,
		codes.Unavailable,
		codes.DeadlineExceeded,
		codes.Canceled,
		codes.Unauthenticated,
		codes.ResourceExhausted,
		codes.Aborted,
		codes.Unimplemented,
		codes.DataLoss,
	} {
		if refuses(status.Error(c, "transient")) {
			t.Errorf("refuses(%v) = true, want false", c)
		}
	}
	if refuses(errors.New("plain error")) {
		t.Error("refuses(plain error) = true, want false")
	}

	ctx := context.Background()
	// Transient Internal error on memory_save must stop & keep outbox intact.
	l := linkBrain(&fakeToolsClient{call: func(_ context.Context, in *rpcv1.CallToolRequest) (*rpcv1.CallToolResponse, error) {
		if in.GetName() == "changes_since" {
			return nil, status.Error(codes.Unimplemented, "old brain")
		}
		return nil, status.Error(codes.Internal, "db busy")
	}}, "127.0.0.1:9999", "tok")
	if err := l.keep("memory_save", `{"memory_id":"m1","content":"hello"}`); err != nil {
		t.Fatal(err)
	}
	sent, refused, err := l.sendWaiting(ctx)
	if sent != 0 || refused != 0 || status.Code(err) != codes.Internal {
		t.Fatalf("got sent=%d refused=%d err=%v, want Internal error without refusing", sent, refused, err)
	}
	if waiting(l.outbox()) != 1 || waiting(l.refused()) != 0 {
		t.Errorf("outbox=%d refused=%d, want 1 and 0", waiting(l.outbox()), waiting(l.refused()))
	}

	// changedSince must return error on Internal (NOT swallow as nil, nil).
	lInternal := linkBrain(&fakeToolsClient{call: func(_ context.Context, _ *rpcv1.CallToolRequest) (*rpcv1.CallToolResponse, error) {
		return nil, status.Error(codes.Internal, "boom")
	}}, "127.0.0.1:9999", "tok2")
	if _, err := lInternal.changedSince(ctx, time.Now().Add(-time.Hour)); status.Code(err) != codes.Internal {
		t.Errorf("changedSince on Internal: %v, want codes.Internal", err)
	}
	for _, code := range []codes.Code{codes.NotFound, codes.Unimplemented, codes.PermissionDenied} {
		lc := linkBrain(&fakeToolsClient{call: func(_ context.Context, _ *rpcv1.CallToolRequest) (*rpcv1.CallToolResponse, error) {
			return nil, status.Error(code, "unsupported")
		}}, "127.0.0.1:9999", "tok3")
		if got, err := lc.changedSince(ctx, time.Now().Add(-time.Hour)); got != nil || err != nil {
			t.Errorf("changedSince on %v: (%v, %v), want (nil, nil)", code, got, err)
		}
	}

	// Transient error in holds() must abort & retry instead of refusing with FailedPrecondition.
	future := time.Now().Add(time.Minute)
	lHolds := linkBrain(&fakeToolsClient{call: func(_ context.Context, in *rpcv1.CallToolRequest) (*rpcv1.CallToolResponse, error) {
		switch in.GetName() {
		case "changes_since":
			raw, _ := json.Marshal(map[string]any{
				"events": []map[string]any{{"kind": "memory", "id": "m1", "at": future.Format(time.RFC3339)}},
			})
			return &rpcv1.CallToolResponse{ResultJson: string(raw)}, nil
		case "memory_get":
			return nil, status.Error(codes.Unavailable, "temporary blip")
		default:
			t.Fatalf("unexpected tool call %s", in.GetName())
			return nil, nil
		}
	}}, "127.0.0.1:9999", "tok4")
	if err := lHolds.keep("memory_save", `{"memory_id":"m1","content":"hello"}`); err != nil {
		t.Fatal(err)
	}
	sent, refused, err = lHolds.sendWaiting(ctx)
	if sent != 0 || refused != 0 || status.Code(err) != codes.Unavailable {
		t.Fatalf("holds transient error: sent=%d refused=%d err=%v, want Unavailable", sent, refused, err)
	}
	if waiting(lHolds.outbox()) != 1 || waiting(lHolds.refused()) != 0 {
		t.Errorf("save was refused on transient holds error: outbox=%d refused=%d", waiting(lHolds.outbox()), waiting(lHolds.refused()))
	}
}

func TestCallToolPreservesOutboxOrderWhenBusyOrTransient(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	forwarded := false
	l := linkBrain(&fakeToolsClient{call: func(_ context.Context, in *rpcv1.CallToolRequest) (*rpcv1.CallToolResponse, error) {
		forwarded = true
		return &rpcv1.CallToolResponse{ResultJson: `{}`}, nil
	}}, "127.0.0.1:9999", "busy")
	if err := l.keep("memory_save", `{"memory_id":"m1","content":"older"}`); err != nil {
		t.Fatal(err)
	}
	// Hold the outbox lock to simulate another process draining it.
	unlock, ok := lockDir(ctx, l.outbox())
	if !ok {
		t.Fatal("failed to acquire outbox lock")
	}
	defer unlock()

	// Use a short context so lockDir fails quickly instead of waiting 2s.
	shortCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	// Spoolable save must be queued in outbox, NOT forwarded ahead of older save.
	resp, err := l.CallTool(shortCtx, &rpcv1.CallToolRequest{Name: "memory_save", ArgsJson: `{"memory_id":"m1","content":"newer"}`})
	if err != nil || !strings.Contains(resp.GetResultJson(), `"queued":true`) {
		t.Fatalf("spoolable save while outbox busy: resp=%v err=%v", resp, err)
	}
	if forwarded {
		t.Fatal("mutating call was forwarded ahead of waiting outbox")
	}
	if waiting(l.outbox()) != 2 {
		t.Fatalf("expected 2 queued saves, got %d", waiting(l.outbox()))
	}

	// Non-spoolable mutating call must return error, NOT forward ahead of older save.
	shortCtx2, cancel2 := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel2()
	if _, err := l.CallTool(shortCtx2, &rpcv1.CallToolRequest{Name: "memory_delete", ArgsJson: `{"memory_id":"m1"}`}); err == nil {
		t.Fatal("expected error for memory_delete while outbox busy")
	}
	if forwarded {
		t.Fatal("memory_delete was forwarded ahead of waiting outbox")
	}

	// Also verify transient Internal error during sendWaiting does not bypass outbox.
	forwarded = false
	lTrans := linkBrain(&fakeToolsClient{call: func(_ context.Context, in *rpcv1.CallToolRequest) (*rpcv1.CallToolResponse, error) {
		if in.GetName() == "changes_since" {
			return nil, status.Error(codes.Internal, "transient")
		}
		forwarded = true
		return &rpcv1.CallToolResponse{ResultJson: `{}`}, nil
	}}, "127.0.0.1:9999", "transient")
	if err := lTrans.keep("memory_save", `{"memory_id":"m1","content":"older"}`); err != nil {
		t.Fatal(err)
	}
	resp, err = lTrans.CallTool(ctx, &rpcv1.CallToolRequest{Name: "memory_save", ArgsJson: `{"memory_id":"m1","content":"newer"}`})
	if err != nil || !strings.Contains(resp.GetResultJson(), `"queued":true`) {
		t.Fatalf("spoolable save on transient drain error: resp=%v err=%v", resp, err)
	}
	if forwarded || waiting(lTrans.outbox()) != 2 {
		t.Fatalf("forwarded=%v waiting=%d", forwarded, waiting(lTrans.outbox()))
	}
	if _, err := lTrans.CallTool(ctx, &rpcv1.CallToolRequest{Name: "memory_delete", ArgsJson: `{"memory_id":"m1"}`}); status.Code(err) != codes.Internal {
		t.Fatalf("memory_delete on transient drain error: err=%v, want Internal", err)
	}
	if forwarded {
		t.Fatal("memory_delete was forwarded after transient drain error")
	}
}

func TestLockDirTokenVerificationAndStaleBound(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "locktest")
	unlockA, ok := lockDir(ctx, dir)
	if !ok {
		t.Fatal("lockDir A failed")
	}
	lockPath := filepath.Join(dir, "lock")
	// Simulate another process owning the lock with a different token.
	if err := os.WriteFile(lockPath, []byte("other-owner-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	unlockA()
	raw, err := os.ReadFile(lockPath)
	if err != nil || string(raw) != "other-owner-token" {
		t.Fatalf("unlockA removed another holder's lock: raw=%q err=%v", string(raw), err)
	}

	// Mark it stale (> lockAge) and verify lockDir breaks it and acquires.
	old := time.Now().Add(-2 * lockAge)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	unlockB, ok := lockDir(ctx, dir)
	if !ok {
		t.Fatal("lockDir did not break stale lock")
	}
	unlockB()
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Errorf("lock file still exists after unlockB: %v", err)
	}

	// Cancelled context with a stale lock must return immediately without spinning.
	if err := os.WriteFile(lockPath, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(lockPath, old, old)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok := lockDir(cancelled, dir); ok {
		t.Fatal("lockDir succeeded with cancelled context")
	}
}

func TestOutboxEdgeCasesAndTokenRotationVisibility(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if got := idOf("memory_save", `{"memory_id":"   ","content":"hi"}`); got != "" {
		t.Errorf("whitespace memory_id returned %q", got)
	}
	if got := idOf("memory_save", `{"memory_id":" m1 ","content":"hi"}`); got != "m1" {
		t.Errorf("trimmed memory_id returned %q", got)
	}

	// Outbox entry with empty tool gets save.Refused populated in refused/.
	ctx := context.Background()
	l := linkBrain(&fakeToolsClient{call: func(_ context.Context, in *rpcv1.CallToolRequest) (*rpcv1.CallToolResponse, error) {
		if in.GetName() == "changes_since" {
			return nil, status.Error(codes.Unimplemented, "no feed")
		}
		return &rpcv1.CallToolResponse{ResultJson: `{}`}, nil
	}}, "127.0.0.1:9999", "empty-tool")
	if err := writePrivate(filepath.Join(l.outbox(), "0001-empty.json"), []byte(`{"tool":"","args":{"memory_id":"m1","content":"x"}}`)); err != nil {
		t.Fatal(err)
	}
	sent, refused, err := l.sendWaiting(ctx)
	if sent != 0 || refused != 1 || err != nil {
		t.Fatalf("empty tool entry: sent=%d refused=%d err=%v", sent, refused, err)
	}
	refFiles := saves(l.refused())
	if len(refFiles) != 1 {
		t.Fatalf("expected 1 refused file, got %d", len(refFiles))
	}
	rs, err := readSave(refFiles[0])
	if err != nil || rs.Refused == "" {
		t.Fatalf("refused empty-tool entry missing Refused reason: %+v err=%v", rs, err)
	}

	// Token rotation visibility: save under old token, list under new token.
	addr := "127.0.0.1:54321"
	oldLink := linkBrain(nil, addr, "old-token")
	if err := oldLink.keep("memory_save", `{"memory_id":"rot1","content":"kept under old token"}`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CORTEXDB_REMOTE", addr)
	t.Setenv("CORTEXDB_GRPC_TOKEN", "new-token")
	code, out, errOut := runCLI(t, ProgCortexDB, "outbox", "list")
	if code != exitOK || !strings.Contains(out, "different token") {
		t.Fatalf("outbox list after token rotation: code=%d out=%q err=%q", code, out, errOut)
	}
}
