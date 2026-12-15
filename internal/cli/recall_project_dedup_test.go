package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func TestUnseenHitsPerKindPullsNextRelevantHitsAfterDedup(t *testing.T) {
	dir := t.TempDir()
	orig := recallSeenDir
	recallSeenDir = func() string { return dir }
	t.Cleanup(func() { recallSeenDir = orig })

	hits := []recallHit{
		{KnowledgeID: "m1", Kind: "memory", Snippet: "m1"},
		{KnowledgeID: "m2", Kind: "memory", Snippet: "m2"},
		{KnowledgeID: "m3", Kind: "memory", Snippet: "m3"},
		{KnowledgeID: "m4", Kind: "memory", Snippet: "m4"},
		{KnowledgeID: "m5", Kind: "memory", Snippet: "m5"},
		{KnowledgeID: "k1", Kind: "knowledge", Snippet: "k1"},
		{KnowledgeID: "k2", Kind: "knowledge", Snippet: "k2"},
		{KnowledgeID: "k3", Kind: "knowledge", Snippet: "k3"},
		{KnowledgeID: "k4", Kind: "knowledge", Snippet: "k4"},
	}

	// Turn 1: top 2 per kind are returned; m3..m5 and k3..k4 are NOT marked seen.
	turn1 := unseenHitsPerKind("sess-pool", hits, 2)
	if got := hitIDs(turn1); strings.Join(got, ",") != "m1,m2,k1,k2" {
		t.Fatalf("turn1 = %v, want [m1 m2 k1 k2]", got)
	}

	// Turn 2: m1/m2/k1/k2 are skipped, so m3/m4 and k3/k4 fill the slots instead
	// of truncating before dedup.
	turn2 := unseenHitsPerKind("sess-pool", hits, 2)
	if got := hitIDs(turn2); strings.Join(got, ",") != "m3,m4,k3,k4" {
		t.Fatalf("turn2 = %v, want [m3 m4 k3 k4]", got)
	}

	// Without a session ID, capHitsPerKind still bounds output to limitPerKind.
	noSess := unseenHitsPerKind("", hits, 2)
	if got := hitIDs(noSess); strings.Join(got, ",") != "m1,m2,k1,k2" {
		t.Fatalf("noSess = %v, want [m1 m2 k1 k2]", got)
	}
}

func TestRunRecallPassesProjectAndWidensPoolBeforeDedup(t *testing.T) {
	seenDir := t.TempDir()
	orig := recallSeenDir
	recallSeenDir = func() string { return seenDir }
	t.Cleanup(func() { recallSeenDir = orig })

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "brain.db")
	db, err := cortexdb.Open(cortexdb.DefaultConfig(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []cortexdb.MemorySaveRequest{
		{MemoryID: "gui-1", Scope: cortexdb.MemoryScopeGlobal, Content: "linstor-gui commit main changelog format rule one", Metadata: map[string]any{"project": "linstor-gui"}},
		{MemoryID: "gui-2", Scope: cortexdb.MemoryScopeGlobal, Content: "linstor-gui commit main changelog format rule two", Metadata: map[string]any{"project": "linstor-gui"}},
		{MemoryID: "gui-3", Scope: cortexdb.MemoryScopeGlobal, Content: "linstor-gui commit main changelog format rule three", Metadata: map[string]any{"project": "linstor-gui"}},
		{MemoryID: "gui-4", Scope: cortexdb.MemoryScopeGlobal, Content: "linstor-gui commit main changelog format rule four", Metadata: map[string]any{"project": "linstor-gui"}},
	} {
		if _, err := db.SaveMemory(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()

	t.Setenv("CORTEXDB_REMOTE", "")
	t.Setenv("CORTEXDB_PATH", dbPath)
	t.Setenv("CORTEXDB_RECALL_TOPK", "2")

	runWith := func() string {
		withoutTheMachinesModels(t)
		payload, _ := json.Marshal(hookInput{
			Prompt:    "commit main changelog format",
			Cwd:       "/tmp/work/linstor-gui",
			SessionID: "sess-gui-1",
		})
		stdin, err := os.CreateTemp(t.TempDir(), "stdin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stdin.Write(payload); err != nil {
			t.Fatal(err)
		}
		if _, err := stdin.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		stdout, err := os.CreateTemp(t.TempDir(), "stdout")
		if err != nil {
			t.Fatal(err)
		}
		oldIn, oldOut := os.Stdin, os.Stdout
		os.Stdin, os.Stdout = stdin, stdout
		defer func() { os.Stdin, os.Stdout = oldIn, oldOut }()
		runRecall()
		out, err := os.ReadFile(stdout.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}

	first := runWith()
	second := runWith()
	if first == "" || second == "" {
		t.Fatalf("expected non-empty recall on both turns (first=%q, second=%q)", first, second)
	}
	// Turn 1 returns 2 memories; turn 2 must pull the remaining 2 unseen ones
	// from the widened pool rather than returning empty.
	seenFirst := 0
	seenSecond := 0
	for _, id := range []string{"gui-1", "gui-2", "gui-3", "gui-4"} {
		in1 := strings.Contains(first, id)
		in2 := strings.Contains(second, id)
		if in1 && in2 {
			t.Fatalf("memory %s repeated across consecutive turns", id)
		}
		if in1 {
			seenFirst++
		}
		if in2 {
			seenSecond++
		}
	}
	if seenFirst != 2 || seenSecond != 2 {
		t.Fatalf("expected 2 unique memories per turn, got turn1=%d turn2=%d\nfirst=%s\nsecond=%s", seenFirst, seenSecond, first, second)
	}
}

func hitIDs(hits []recallHit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.KnowledgeID
	}
	return out
}
