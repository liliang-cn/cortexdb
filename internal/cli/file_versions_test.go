package cli

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// testRepo is a git repository with one committed file, pkg/store.go.
func testRepo(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	writeRepoFile(t, root, "pkg/store.go", body)
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "one"}} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return root
}

func writeRepoFile(t *testing.T, root, name, body string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// stored is metadata as it comes back from a brain, through JSON.
func stored(t *testing.T, meta map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAMemoryIsMarkedOnceItsFileChanged(t *testing.T) {
	root := testRepo(t, "const retries = 5\n")
	meta := stored(t, versionsOf([]string{"pkg/store.go", "../outside", "gone.go"}, filepath.Join(root, "pkg"), time.Time{}))
	if v, _ := meta[fileVersionsKey].(map[string]any); len(v) != 1 {
		t.Fatalf("versions %v", meta)
	}
	if note := changedNote(meta, root); note != "" {
		t.Errorf("unchanged, but %q", note)
	}
	writeRepoFile(t, root, "pkg/store.go", "const retries = 5\r\n")
	if note := changedNote(meta, root); note != "" {
		t.Errorf("only its line endings changed, but %q", note)
	}
	writeRepoFile(t, root, "pkg/store.go", "const retries = 9\n")
	note := changedNote(meta, root)
	commit, _ := meta[fileCommitKey].(string)
	if !strings.Contains(note, "CODE CHANGED") || !strings.Contains(note, "git diff "+commit+" -- pkg/store.go") {
		t.Errorf("note %q", note)
	}
	// The same path in a repository that does not have the commit is another file.
	other := testRepo(t, "something else\n")
	if note := changedNote(meta, other); note != "" {
		t.Errorf("in another repository: %q", note)
	}
	if err := os.Remove(filepath.Join(root, "pkg", "store.go")); err != nil {
		t.Fatal(err)
	}
	if note := changedNote(meta, root); note == "" {
		t.Error("a removed file is not noted")
	}
	meta[fileCommitKey] = "--output=x"
	if note := changedNote(meta, root); note != "" {
		t.Errorf("a commit that is an option was used: %q", note)
	}
}

func TestAFileChangedAfterTheSessionHasNoKnownVersion(t *testing.T) {
	root := testRepo(t, "const retries = 5\n")
	if meta := versionsOf([]string{"pkg/store.go"}, root, time.Now().Add(-time.Hour)); meta != nil {
		t.Errorf("got %v", meta)
	}
}

func TestFileContextMarksWhatWasSavedBeforeAChange(t *testing.T) {
	root := testRepo(t, "const retries = 5\n")
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "brain.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "m1", Scope: "global", Content: "Writes are retried 5 times.",
		Entities: []cortexdb.ToolEntityInput{{Name: "pkg/store.go", Type: "file"}}, Metadata: versionsOf([]string{"pkg/store.go"}, root, time.Time{})}); err != nil {
		t.Fatal(err)
	}
	if block := fileIndex(ctx, localToolCaller(db), "pkg/store.go", root); !strings.Contains(block, "- m1 ") || strings.Contains(block, "CHANGED") {
		t.Errorf("before the change:\n%s", block)
	}
	writeRepoFile(t, root, "pkg/store.go", "const retries = 9\n")
	if block := fileIndex(ctx, localToolCaller(db), "pkg/store.go", root); !strings.Contains(block, "5 times. [CODE CHANGED since]") || !strings.Contains(block, "git diff") {
		t.Errorf("after the change:\n%s", block)
	}
}

// A save through the MCP server is stamped, whichever way it is called, and a
// corrected text is about the files as they are at the correction.
func TestTheServerStampsFileVersions(t *testing.T) {
	root := testRepo(t, "const retries = 5\n")
	t.Setenv("CLAUDE_PROJECT_DIR", root)
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "brain.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	sel, err := parseToolSelection("core")
	if err != nil {
		t.Fatal(err)
	}
	server := newLocalMCPServer(db, "brain.db")
	stampFileVersions(server)
	limitTools(server, sel)
	serverSide, clientSide := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverSide, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	call := func(name string, args map[string]any) {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", name, err, res)
		}
	}
	version := func(id string) string {
		t.Helper()
		got, err := db.GetMemory(ctx, cortexdb.MemoryGetRequest{MemoryID: id})
		if err != nil {
			t.Fatal(err)
		}
		versions, _ := got.Memory.Metadata[fileVersionsKey].(map[string]any)
		v, _ := versions["pkg/store.go"].(string)
		return v
	}
	save := func(id string) map[string]any {
		return map[string]any{"memory_id": id, "scope": "global", "content": "Writes are retried 5 times: " + id, "metadata": map[string]any{"source": "me"},
			"entities": []map[string]any{{"name": "pkg/store.go", "type": "file"}}}
	}
	call("memory_save", save("m1"))
	call("call_write_tool", map[string]any{"name": "memory_save", "arguments": save("m2")})
	want, _ := fileVersion(root, "pkg/store.go")
	if version("m1") != want || version("m2") != want {
		t.Fatalf("saved with %q and %q, want %q", version("m1"), version("m2"), want)
	}
	writeRepoFile(t, root, "pkg/store.go", "const retries = 9\n")
	call("memory_update", map[string]any{"memory_id": "m1", "content": "Writes are retried 9 times."})
	if now, _ := fileVersion(root, "pkg/store.go"); version("m1") != now || now == want {
		t.Errorf("after a correction: %q, want %q", version("m1"), now)
	}
	if got, err := db.GetMemory(ctx, cortexdb.MemoryGetRequest{MemoryID: "m1"}); err != nil || got.Memory.Metadata["source"] != "me" {
		t.Errorf("the caller's metadata was lost (%v)", err)
	}
}
