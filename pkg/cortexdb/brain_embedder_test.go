package cortexdb

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

// modelEmbedder is a model whose vectors are random but fixed for a text. Two
// of them agree on nothing, though they may have the same width.
type modelEmbedder struct {
	name    string
	dim     int
	onBatch func() error
}

func (m *modelEmbedder) Dim() int { return m.dim }

func (m *modelEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	h := fnv.New64a()
	fmt.Fprint(h, m.name, "\x00", text)
	rng := rand.New(rand.NewSource(int64(h.Sum64())))
	v, sum := make([]float32, m.dim), 0.0
	for i := range v {
		v[i] = float32(rng.NormFloat64())
		sum += float64(v[i]) * float64(v[i])
	}
	for i := range v {
		v[i] /= float32(math.Sqrt(sum))
	}
	return v, nil
}

func (m *modelEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if m.onBatch != nil {
		if err := m.onBatch(); err != nil {
			return nil, err
		}
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i], _ = m.Embed(ctx, text)
	}
	return out, nil
}

func resolveModels(models ...*modelEmbedder) Option {
	return WithEmbedderResolver(func(name string) (Embedder, error) {
		for _, m := range models {
			if m.name == name {
				return m, nil
			}
		}
		return nil, fmt.Errorf("model %s is not installed here", name)
	})
}

func openBrain(t *testing.T, path string, opts ...Option) *DB {
	t.Helper()
	db, err := Open(DefaultConfig(path), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func closeBrain(t *testing.T, db *DB) {
	t.Helper()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

const chunkOfDoc = "chunk:runbook:000"

func fillBrain(t *testing.T, db *DB) {
	t.Helper()
	ctx := context.Background()
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{MemoryID: "m1", Scope: MemoryScopeGlobal, Content: "The deploy key rotates monthly."}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "runbook", Title: "Runbook", Content: "Fail over to the standby before upgrading the primary."}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveSkill(ctx, SkillSaveRequest{Name: "failover", Description: "Move traffic to the standby"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Graph().UpsertNode(ctx, &graph.GraphNode{ID: "e1", NodeType: "host", Content: "sds-meta", Vector: lexicalVectorForText("sds-meta", 8)}); err != nil {
		t.Fatal(err)
	}
}

// madeBy checks that every vector the brain's model makes is m's.
func madeBy(t *testing.T, db *DB, m *modelEmbedder) {
	t.Helper()
	ctx := context.Background()
	same := func(what string, got []float32, text string) {
		t.Helper()
		want, _ := m.Embed(ctx, text)
		if len(got) != len(want) {
			t.Errorf("%s has %d numbers, want %d", what, len(got), len(want))
			return
		}
		if c := core.CosineSimilarity(got, want); c < 0.9999 {
			t.Errorf("%s is not %s's vector (cosine %.3f)", what, m.name, c)
		}
	}
	msg, err := db.Vector().GetSessionHistory(ctx, memorySessionOf(t, db, "m1"), 10)
	if err != nil || len(msg) == 0 {
		t.Fatalf("memory: %v", err)
	}
	same("the memory", msg[0].Vector, msg[0].Content)
	row, err := db.store.GetByID(ctx, chunkOfDoc)
	if err != nil {
		t.Fatal(err)
	}
	same("the chunk", row.Vector, row.Content)
	for id, text := range map[string]string{"doc:runbook": row.Content, skillNodeID("failover"): skillEmbedText("failover", "Move traffic to the standby", nil)} {
		node, err := db.Graph().GetNode(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		same("node "+id, node.Vector, text)
	}
	if node, err := db.Graph().GetNode(ctx, chunkOfDoc); err != nil || len(node.Vector) != 0 {
		t.Errorf("the chunk's node carries a vector of its own (%v)", err)
	}
	if node, err := db.Graph().GetNode(ctx, "e1"); err != nil || !countsWords(node.Vector) {
		t.Errorf("a node no model embeds got a model's vector (%v)", err)
	}
}

func memorySessionOf(t *testing.T, db *DB, id string) string {
	t.Helper()
	var session string
	if err := db.queryRow(context.Background(), `SELECT session_id FROM messages WHERE id = ?`, id).Scan(&session); err != nil {
		t.Fatal(err)
	}
	return session
}

func TestSwitchEmbedder(t *testing.T) {
	ctx := context.Background()
	a, b := &modelEmbedder{name: "a", dim: 32}, &modelEmbedder{name: "b", dim: 32}
	wide := &modelEmbedder{name: "wide", dim: 48}
	path := filepath.Join(t.TempDir(), "brain.db")
	models := resolveModels(a, b, wide)

	db := openBrain(t, path, models)
	fillBrain(t, db) // by words, with no model at all
	for _, m := range []*modelEmbedder{a, b, wide} {
		dry, err := db.SwitchEmbedder(ctx, m.name, m, SwitchOptions{DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		if rec, _ := db.RecordedEmbedder(ctx); rec != nil && rec.Name == m.name {
			t.Fatal("a dry run switched the brain")
		}
		report, err := db.SwitchEmbedder(ctx, m.name, m, SwitchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if *report != *dry || report.Memories != 1 || report.Chunks == 0 {
			t.Errorf("report %+v, the dry run said %+v", *report, *dry)
		}
		closeBrain(t, db)
		// The environment's embedder does not matter to a brain with its own.
		db = openBrain(t, path, models, WithEmbedder(&modelEmbedder{name: "env", dim: 16}))
		madeBy(t, db, m)
		q, _ := m.Embed(ctx, "Fail over to the standby before upgrading the primary.")
		hits, err := db.Vector().Search(ctx, q, core.SearchOptions{TopK: 1})
		if err != nil || len(hits) != 1 || hits[0].Score < 0.999 {
			t.Errorf("%s: the vector search still sees other vectors: %v %+v", m.name, err, hits)
		}
		if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "later-" + m.name, Content: "Saved after the switch."}); err != nil {
			t.Errorf("%s: saving after the switch: %v", m.name, err)
		}
	}
	if err := db.ForgetEmbedder(ctx); err != nil {
		t.Fatal(err)
	}
	closeBrain(t, db)
	if db = openBrain(t, path, models); db.HasEmbedder() {
		t.Error("a brain that names no model still opened one")
	}
}

func TestASwitchThatFailsChangesNothing(t *testing.T) {
	ctx := context.Background()
	a, b := &modelEmbedder{name: "a", dim: 32}, &modelEmbedder{name: "b", dim: 32}
	path := filepath.Join(t.TempDir(), "brain.db")
	db := openBrain(t, path, WithEmbedder(a), resolveModels(a, b))
	fillBrain(t, db)
	if _, err := db.SwitchEmbedder(ctx, "a", a, SwitchOptions{}); err != nil {
		t.Fatal(err)
	}
	b.onBatch = func() error { return errors.New("out of memory") }
	if _, err := db.SwitchEmbedder(ctx, "b", b, SwitchOptions{}); err == nil {
		t.Fatal("the switch did not fail")
	}
	if rec, err := db.RecordedEmbedder(ctx); err != nil || rec == nil || rec.Name != "a" {
		t.Fatalf("the brain now names %+v (%v)", rec, err)
	}
	madeBy(t, db, a)
}

func TestASaveDuringASwitchIsNotMissed(t *testing.T) {
	ctx := context.Background()
	a, b := &modelEmbedder{name: "a", dim: 32}, &modelEmbedder{name: "b", dim: 32}
	path := filepath.Join(t.TempDir(), "brain.db")
	db := openBrain(t, path, WithEmbedder(a), resolveModels(a, b), WithVectorHealing(VectorHealOptions{Disabled: true}))
	fillBrain(t, db)
	saves := 0
	b.onBatch = func() error {
		if saves++; saves > 2 {
			return nil
		}
		_, err := db.SaveMemory(ctx, MemorySaveRequest{MemoryID: fmt.Sprint("late", saves), Scope: MemoryScopeGlobal, Content: fmt.Sprint("Saved meanwhile ", saves)})
		return err
	}
	report, err := db.SwitchEmbedder(ctx, "b", b, SwitchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Memories != 3 {
		t.Errorf("%d memories switched, want 3", report.Memories)
	}
	madeBy(t, db, b)
}

func TestAProcessOpenAcrossASwitchIsTold(t *testing.T) {
	ctx := context.Background()
	a, b := &modelEmbedder{name: "a", dim: 32}, &modelEmbedder{name: "b", dim: 32}
	path := filepath.Join(t.TempDir(), "brain.db")
	old := openBrain(t, path, WithEmbedder(a), resolveModels(a, b))
	fillBrain(t, old)
	other := openBrain(t, path, resolveModels(a, b))
	if _, err := other.SwitchEmbedder(ctx, "b", b, SwitchOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := old.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "k2", Content: "Written by the old session."}); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Errorf("the old session was let write a chunk: %v", err)
	}
	// A memory is kept, without a vector of the wrong model.
	if _, err := old.SaveMemory(ctx, MemorySaveRequest{MemoryID: "m2", Scope: MemoryScopeGlobal, Content: "Kept all the same."}); err != nil {
		t.Fatal(err)
	}
	var vector []byte
	if err := old.queryRow(ctx, `SELECT vector FROM messages WHERE id = 'm2'`).Scan(&vector); err != nil || vector != nil {
		t.Errorf("the memory's vector: %d bytes (%v), want none", len(vector), err)
	}
	if got, err := old.SearchMemory(ctx, MemorySearchRequest{Query: "deploy key rotates", Scope: MemoryScopeGlobal, TopK: 3}); err != nil || len(got.Results) == 0 {
		t.Errorf("the old session no longer finds anything by words: %v", err)
	}
	// Probing the embedder after a switch must report ErrEmbedderChanged and
	// keep EmbedderStatus unhealthy instead of flipping /healthz back to healthy.
	if _, err := old.ProbeEmbedder(ctx, time.Second); !errors.Is(err, ErrEmbedderChanged) {
		t.Errorf("ProbeEmbedder after switch = %v, want ErrEmbedderChanged", err)
	}
	status, err := old.EmbedderStatus(ctx)
	if err != nil || status.Healthy || !strings.Contains(status.LastError, "restart") {
		t.Errorf("EmbedderStatus after probe = %+v (%v), want unhealthy with ErrEmbedderChanged", status, err)
	}
}

func TestABrainWhoseModelIsNotHere(t *testing.T) {
	ctx := context.Background()
	a := &modelEmbedder{name: "a", dim: 32}
	path := filepath.Join(t.TempDir(), "brain.db")
	db := openBrain(t, path, resolveModels(a))
	fillBrain(t, db)
	if _, err := db.SwitchEmbedder(ctx, "a", a, SwitchOptions{}); err != nil {
		t.Fatal(err)
	}
	closeBrain(t, db)

	db = openBrain(t, path, resolveModels())
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{MemoryID: "m2", Scope: MemoryScopeGlobal, Content: "Saved without the model."}); err != nil {
		t.Fatal(err)
	}
	got, err := db.SearchMemory(ctx, MemorySearchRequest{Query: "deploy key rotates", Scope: MemoryScopeGlobal, TopK: 3})
	if err != nil || len(got.Results) == 0 {
		t.Fatalf("no answer by words: %v", err)
	}
	status, err := db.EmbedderStatus(ctx)
	if err != nil || status.Healthy || !strings.Contains(status.LastError, "not installed") {
		t.Errorf("status %+v (%v) does not say why", status, err)
	}
}

func TestChunksSavedWithoutTheModelAreHealed(t *testing.T) {
	ctx := context.Background()
	a := &modelEmbedder{name: "a", dim: 32}
	path := filepath.Join(t.TempDir(), "brain.db")
	words := openBrain(t, path) // a session from before, or a program that knows no model
	fillBrain(t, words)
	if _, err := words.SwitchEmbedder(ctx, "a", a, SwitchOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := words.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "late", Content: "Written without the model."}); err != nil {
		t.Fatal(err)
	}
	db := openBrain(t, path, resolveModels(a), WithVectorHealing(VectorHealOptions{Disabled: true}))
	for _, want := range []int{1, 0} {
		if n, err := db.healChunkVectors(ctx); err != nil || n != want {
			t.Fatalf("healed %d chunks (%v), want %d", n, err, want)
		}
	}
	row, err := db.store.GetByID(ctx, "chunk:late:000")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := a.Embed(ctx, row.Content)
	if core.CosineSimilarity(row.Vector, want) < 0.9999 || row.DocID != "late" {
		t.Errorf("the chunk was not healed whole: doc %q", row.DocID)
	}
	node, err := db.Graph().GetNode(ctx, "doc:late")
	if err != nil {
		t.Fatal(err)
	}
	if core.CosineSimilarity(node.Vector, want) < 0.9999 {
		t.Errorf("the document's node was not healed: cosine %.3f", core.CosineSimilarity(node.Vector, want))
	}
}

func TestSwitchEmbedderClearsSQLiteIndexSnapshots(t *testing.T) {
	ctx := context.Background()
	a, b := &modelEmbedder{name: "a", dim: 32}, &modelEmbedder{name: "b", dim: 32}
	path := filepath.Join(t.TempDir(), "brain.db")
	db := openBrain(t, path, resolveModels(a, b))
	fillBrain(t, db)
	if _, err := db.SwitchEmbedder(ctx, "a", a, SwitchOptions{}); err != nil {
		t.Fatal(err)
	}
	closeBrain(t, db)

	// Reopen and close to ensure an HNSW snapshot is written for model a.
	db = openBrain(t, path, resolveModels(a, b))
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "snap", Content: "Snapshot seed."}); err != nil {
		t.Fatal(err)
	}
	closeBrain(t, db)

	db = openBrain(t, path, resolveModels(a, b))
	var beforeSnaps int
	if err := db.queryRow(ctx, `SELECT COUNT(*) FROM index_snapshots`).Scan(&beforeSnaps); err != nil || beforeSnaps == 0 {
		t.Fatalf("expected snapshot rows before switch, got %d (%v)", beforeSnaps, err)
	}
	if _, err := db.SwitchEmbedder(ctx, "b", b, SwitchOptions{}); err != nil {
		t.Fatal(err)
	}
	var afterSnaps int
	if err := db.queryRow(ctx, `SELECT COUNT(*) FROM index_snapshots`).Scan(&afterSnaps); err != nil || afterSnaps != 0 {
		t.Fatalf("expected index_snapshots cleared after switch, got %d (%v)", afterSnaps, err)
	}
}

func TestSwitchEmbedderOnPostgres(t *testing.T) {
	if os.Getenv("CORTEXDB_TEST_POSTGRES") == "" {
		t.Skip("CORTEXDB_TEST_POSTGRES unset — PostgreSQL is NOT covered by this run")
	}
	ctx := context.Background()
	for _, initDim := range []int{0, 32} {
		t.Run(fmt.Sprintf("dim=%d", initDim), func(t *testing.T) {
			db := openPostgresBrainWith(t, initDim)
			fillBrain(t, db)
			last := &modelEmbedder{name: "wide", dim: 48}
			for _, m := range []*modelEmbedder{{name: "a", dim: 32}, {name: "b", dim: 32}, last} {
				if _, err := db.SwitchEmbedder(ctx, m.name, m, SwitchOptions{}); err != nil {
					t.Fatalf("%s: %v", m.name, err)
				}
				madeBy(t, db, m)
			}
			var mirrored int
			if err := db.queryRow(ctx, `SELECT COUNT(*) FROM graph_node_vectors`).Scan(&mirrored); err == nil && mirrored == 0 {
				t.Errorf("graph_node_vectors was purged instead of updated for %d-d vectors", last.dim)
			}
			if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "late", Content: "Written without the model."}); err != nil {
				t.Fatal(err)
			}
			db.embedder, db.embedderName = last, last.name
			for _, want := range []int{1, 0} {
				if n, err := db.healChunkVectors(ctx); err != nil || n != want {
					t.Fatalf("healed %d chunks (%v), want %d", n, err, want)
				}
			}
		})
	}
}
