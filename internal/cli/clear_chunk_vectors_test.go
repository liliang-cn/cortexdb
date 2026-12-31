package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// The command as an upgraded brain meets it: a dry run counts the copies, the
// real run clears them and says how to get the space back, the next one has
// nothing to do.
func TestTheClearChunkVectorsCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "brain.db")
	t.Setenv("CORTEXDB_PATH", path)
	t.Setenv("CORTEXDB_REMOTE", "")
	t.Setenv("CORTEXDB_GRPC_TOKEN", "")
	withoutTheMachinesModels(t)
	db, err := openBrainDB(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveKnowledge(context.Background(), cortexdb.KnowledgeSaveRequest{KnowledgeID: "d", Content: "Written before."}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE graph_nodes SET vector = (SELECT vector FROM embeddings WHERE embeddings.id = graph_nodes.id) WHERE node_type = 'chunk'`,
		`INSERT INTO graph_nodes (id, node_type, content, vector) SELECT 'chunk:own:000', 'chunk', 'own', vector FROM embeddings`,
	} {
		if _, err := db.SQL().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) string {
		t.Helper()
		code, out, errOut := runCLI(t, ProgCortexDB, append([]string{"graph", "clear-chunk-vectors"}, args...)...)
		if code != 0 {
			t.Fatalf("%v: exit %d, %q", args, code, errOut)
		}
		return out
	}
	var report cortexdb.ChunkVectorReport
	if out := run("--dry-run", "--format", "json"); json.Unmarshal([]byte(out), &report) != nil || report != (cortexdb.ChunkVectorReport{Copies: 1, Kept: 1, DryRun: true}) {
		t.Errorf("dry run as JSON: %q", out)
	}
	if out := run("--dry-run"); !strings.Contains(out, "1 chunk nodes carry a vector") || strings.Contains(out, "VACUUM") {
		t.Errorf("dry run: %q", out)
	}
	if out := run(); !strings.Contains(out, "cleared the vector of 1 ") || !strings.Contains(out, "1 chunk nodes left as they are") || !strings.Contains(out, "VACUUM") {
		t.Errorf("run: %q", out)
	}
	if out := run("--format", "json"); json.Unmarshal([]byte(out), &report) != nil || report != (cortexdb.ChunkVectorReport{Kept: 1}) {
		t.Errorf("second run as JSON: %q", out)
	}
	if out := run(); !strings.Contains(out, "cleared the vector of 0 ") || strings.Contains(out, "VACUUM") {
		t.Errorf("third run: %q", out)
	}
}

func TestTheClearChunkVectorsCommandRefusesAndFails(t *testing.T) {
	withoutTheMachinesModels(t)
	path := filepath.Join(t.TempDir(), "brain.db")
	t.Setenv("CORTEXDB_PATH", path)
	t.Setenv("CORTEXDB_GRPC_TOKEN", "canary")
	t.Setenv("CORTEXDB_REMOTE", "brain.example:47821")
	var out, errOut bytes.Buffer
	if code := clearChunkVectorsCommand(nil, &out, &errOut); code != exitUsage || !strings.Contains(errOut.String(), "the machine that serves brain.example:47821") {
		t.Errorf("shared brain: exit %d, %q", code, errOut.String())
	}

	t.Setenv("CORTEXDB_REMOTE", "")
	db, err := openBrainDB(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveKnowledge(context.Background(), cortexdb.KnowledgeSaveRequest{KnowledgeID: "d", Content: "Written before."}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE graph_nodes SET vector = (SELECT vector FROM embeddings WHERE embeddings.id = graph_nodes.id) WHERE node_type = 'chunk'`,
		`CREATE TRIGGER no_clear BEFORE UPDATE OF vector ON graph_nodes BEGIN SELECT RAISE(ABORT, 'blocked'); END`,
	} {
		if _, err := db.SQL().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	errOut.Reset()
	if code := clearChunkVectorsCommand(nil, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "blocked") {
		t.Errorf("refused write: exit %d, %q", code, errOut.String())
	}

	errOut.Reset()
	t.Setenv("CORTEXDB_PATH", t.TempDir())
	if code := clearChunkVectorsCommand(nil, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "open") {
		t.Errorf("no brain: exit %d, %q", code, errOut.String())
	}

	// With no path set the brain is the default one, here in an empty home.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CORTEXDB_PATH", "")
	out.Reset()
	if code := clearChunkVectorsCommand(nil, &out, &errOut); code != 0 || !strings.Contains(out.String(), "of 0 ") {
		t.Errorf("default brain: exit %d, %q %q", code, out.String(), errOut.String())
	}
}
