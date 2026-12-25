package cli

import (
	"context"
	"encoding/json"
	"fmt"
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
	meta := versionsOf([]string{"pkg/store.go"}, root, time.Time{})
	commit, _ := meta[fileCommitKey].(string)
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "m1", Scope: "global", Content: "Writes are retried 5 times.",
		Entities: []cortexdb.ToolEntityInput{{Name: "pkg/store.go", Type: "file"}}, Metadata: meta}); err != nil {
		t.Fatal(err)
	}
	if block := fileIndex(ctx, localToolCaller(db), "pkg/store.go", root); !strings.Contains(block, "- m1 ") || strings.Contains(block, "CHANGED") {
		t.Errorf("before the change:\n%s", block)
	}
	writeRepoFile(t, root, "pkg/store.go", "const retries = 9\n")
	if block := fileIndex(ctx, localToolCaller(db), "pkg/store.go", root); !strings.Contains(block, "5 times. [CODE CHANGED since "+commit+"]") || !strings.Contains(block, "git diff <commit> -- pkg/store.go") {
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

	// Updating m1 from a DIFFERENT repository must NOT overwrite its file_versions/commit.
	other := testRepo(t, "const retries = 999\n")
	prevHash := version("m1")
	gotBefore, err := db.GetMemory(ctx, cortexdb.MemoryGetRequest{MemoryID: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	prevCommit := metaString(gotBefore.Memory.Metadata, fileCommitKey)
	t.Setenv("CLAUDE_PROJECT_DIR", other)
	call("memory_update", map[string]any{"memory_id": "m1", "content": "Updated note from another repo."})
	if gotHash := version("m1"); gotHash != prevHash {
		t.Errorf("update from another repo overwrote hash: got %q, want %q", gotHash, prevHash)
	}
	gotAfterOther, err := db.GetMemory(ctx, cortexdb.MemoryGetRequest{MemoryID: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	if gotCommit := metaString(gotAfterOther.Memory.Metadata, fileCommitKey); gotCommit != prevCommit {
		t.Errorf("update from another repo overwrote commit: got %q, want %q", gotCommit, prevCommit)
	}

	// Updating m1 in its own repo after all tracked files were deleted clears file_versions.
	t.Setenv("CLAUDE_PROJECT_DIR", root)
	if err := os.Remove(filepath.Join(root, "pkg", "store.go")); err != nil {
		t.Fatal(err)
	}
	call("memory_update", map[string]any{"memory_id": "m1", "content": "store.go was removed."})
	if gotHash := version("m1"); gotHash != "" {
		t.Errorf("file_versions was not cleared after tracked file deletion: got %q", gotHash)
	}
	gotDeleted, err := db.GetMemory(ctx, cortexdb.MemoryGetRequest{MemoryID: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	if note := changedNote(gotDeleted.Memory.Metadata, root); note != "" {
		t.Errorf("cleared memory still reports changed: %q", note)
	}
}

func TestChangedFilesRejectsUnsafePathsAndNonStrings(t *testing.T) {
	root := testRepo(t, "const retries = 5\n")
	meta := stored(t, versionsOf([]string{"pkg/store.go"}, root, time.Time{}))
	commit, _ := meta[fileCommitKey].(string)
	bad := map[string]any{
		fileCommitKey: commit,
		fileVersionsKey: map[string]any{
			"../outside":    "abcdef012345",
			"/etc/passwd":   "abcdef012345",
			"pkg/a\nb.go":   "abcdef012345",
			"pkg/a\rb.go":   "abcdef012345",
			"pkg/store.go":  12345,
			"pkg/empty.go":  "",
			"pkg/null.go":   nil,
			"pkg/object.go": map[string]any{"v": "x"},
		},
	}
	if files, c := changedFiles(bad, root); len(files) != 0 || c != "" {
		t.Errorf("changedFiles accepted unsafe/non-string entries: files=%v commit=%q", files, c)
	}
}

func TestVersionsOfAbsPathNormalizationAndCap(t *testing.T) {
	root := testRepo(t, "const retries = 5\n")
	other := testRepo(t, "const retries = 999\n")

	// Absolute path inside root is accepted; absolute path in another repo is rejected;
	// relative paths with ./ and // are normalized.
	meta := versionsOf([]string{
		filepath.Join(root, "pkg", "store.go"),
		filepath.Join(other, "pkg", "store.go"),
		"./pkg//store.go",
		"pkg/sub/../store.go",
	}, root, time.Time{})
	versions, _ := meta[fileVersionsKey].(map[string]any)
	if len(versions) != 1 || versions["pkg/store.go"] == nil {
		t.Fatalf("unexpected versions map: %v", versions)
	}
	// Passing ONLY another repo's absolute path must return nil (not hash root's pkg/store.go).
	if m := versionsOf([]string{filepath.Join(other, "pkg", "store.go")}, root, time.Time{}); m != nil {
		t.Fatalf("external repo absolute path was hashed against root: %v", m)
	}

	// Cap at 40 files.
	var many []string
	for i := 0; i < 50; i++ {
		rel := fmt.Sprintf("f/file-%02d.go", i)
		writeRepoFile(t, root, rel, fmt.Sprintf("package f // %d\n", i))
		many = append(many, rel)
	}
	capped := versionsOf(many, root, time.Time{})
	vmap, _ := capped[fileVersionsKey].(map[string]any)
	if len(vmap) != maxVersionedFiles {
		t.Errorf("versionsOf stored %d files, want cap %d", len(vmap), maxVersionedFiles)
	}
}

func TestFileContextMultiCommitAndTargetFileOnly(t *testing.T) {
	root := testRepo(t, "const retries = 5\n")
	writeRepoFile(t, root, "pkg/other.go", "const other = 1\n")
	for _, args := range [][]string{{"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "add other"}} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "brain.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	meta1 := versionsOf([]string{"pkg/store.go", "pkg/other.go"}, root, time.Time{})
	commit1, _ := meta1[fileCommitKey].(string)
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
		MemoryID: "m1", Scope: "global", Content: "First memory about store.",
		Entities: []cortexdb.ToolEntityInput{{Name: "pkg/store.go", Type: "file"}, {Name: "pkg/other.go", Type: "file"}},
		Metadata: meta1,
	}); err != nil {
		t.Fatal(err)
	}

	// Change ONLY pkg/other.go: fileIndex for pkg/store.go must NOT mark m1 as changed!
	writeRepoFile(t, root, "pkg/other.go", "const other = 2\n")
	if block := fileIndex(ctx, localToolCaller(db), "pkg/store.go", root); strings.Contains(block, "CHANGED") {
		t.Errorf("change to unrelated file pkg/other.go marked pkg/store.go:\n%s", block)
	}

	// Make a second commit editing pkg/store.go and save m2 at commit2.
	writeRepoFile(t, root, "pkg/store.go", "const retries = 7\n")
	for _, args := range [][]string{{"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "two"}} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	meta2 := versionsOf([]string{"pkg/store.go"}, root, time.Time{})
	commit2, _ := meta2[fileCommitKey].(string)
	if commit1 == commit2 {
		t.Fatalf("expected distinct commits, both %q", commit1)
	}
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
		MemoryID: "m2", Scope: "global", Content: "Second memory about store.",
		Entities: []cortexdb.ToolEntityInput{{Name: "pkg/store.go", Type: "file"}},
		Metadata: meta2,
	}); err != nil {
		t.Fatal(err)
	}

	// Edit pkg/store.go again so both m1 and m2 are stale relative to different commits.
	writeRepoFile(t, root, "pkg/store.go", "const retries = 11\n")
	block := fileIndex(ctx, localToolCaller(db), "pkg/store.go", root)
	if !strings.Contains(block, "First memory about store. [CODE CHANGED since "+commit1+"]") {
		t.Errorf("m1 missing its own commit %s:\n%s", commit1, block)
	}
	if !strings.Contains(block, "Second memory about store. [CODE CHANGED since "+commit2+"]") {
		t.Errorf("m2 missing its own commit %s:\n%s", commit2, block)
	}
	if !strings.Contains(block, "git diff <commit> -- pkg/store.go") {
		t.Errorf("header should use generic <commit> placeholder:\n%s", block)
	}
}
