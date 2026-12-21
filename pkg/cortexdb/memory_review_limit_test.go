package cortexdb

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Issue #313: proposed and rejected memories used to fill the vector and
// graph candidate pools before the only accepted match could be considered.
func TestReviewGateVectorAndGraphLimit(t *testing.T) {
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "gate.db")),
		WithReviewGate(), WithEmbedder(fixedCosineEmbedder{"amber orchard": 0.8}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	runReviewGateVectorAndGraphLimitCheck(t, db)
}

func TestReviewGateVectorAndGraphLimitOnPostgres(t *testing.T) {
	if os.Getenv("CORTEXDB_TEST_POSTGRES") == "" {
		t.Skip("CORTEXDB_TEST_POSTGRES unset — PostgreSQL is NOT covered by this run")
	}
	db := openPostgresBrainWith(t, 2, WithReviewGate(), WithEmbedder(fixedCosineEmbedder{"amber orchard": 0.8}))
	runReviewGateVectorAndGraphLimitCheck(t, db)
}

func runReviewGateVectorAndGraphLimitCheck(t *testing.T, db *DB) {
	t.Helper()
	// No text matches the query. Hidden rows outrank the visible one both
	// by cosine (1 vs 0.8) and by matching entities (two vs one).
	for _, status := range []string{ReviewProposed, ReviewRejected} {
		t.Run(status, func(t *testing.T) {
			entities := []ToolEntityInput{
				{Name: "Orion" + status, Type: "device"},
				{Name: "Vega" + status, Type: "device"},
			}
			save := func(id, text, review string, mentions []ToolEntityInput) {
				t.Helper()
				req := MemorySaveRequest{
					Scope:        MemoryScopeUser,
					UserID:       status,
					MemoryID:     status + id,
					Content:      text,
					ReviewStatus: review,
					Entities:     mentions,
				}
				if review != ReviewProposed {
					req.ReviewedBy = "fixture"
				}
				if _, err := db.SaveMemory(t.Context(), req); err != nil {
					t.Fatalf("save %s (%s): %v", id, review, err)
				}
			}
			save("-visible", "amber orchard", ReviewAccepted, entities[:1])
			vector, graph := reviewGateQueries(status, entities[0].Name, entities[1].Name)

			// Start with the accepted row alone. A hidden row used to push it
			// out at 4 * TopK for vectors and 8 * TopK for the graph.
			for n := 0; n <= 16; n++ {
				if n > 0 {
					save(fmt.Sprintf("-%d", n), fmt.Sprintf("blue marble %d", n), status, entities)
				}
				for _, k := range []int{1, 2} {
					vector.TopK, graph.TopK = k, k
					if n == 0 || n == 4*k-1 || n == 4*k {
						checkReviewedMemory(t, db, vector, status+"-visible", n)
					}
					if n == 0 || n == 8*k-1 || n == 8*k {
						checkReviewedMemory(t, db, graph, status+"-visible", n)
					}
				}
			}
		})
	}
}

// A metadata-only review decision leaves SQLite's cached vectors intact.
// Both searches must see the decision immediately when the gate is on.
func TestMemoryReviewChangeWithCachedVectors(t *testing.T) {
	for _, gate := range []bool{false, true} {
		t.Run(fmt.Sprintf("gate=%t", gate), func(t *testing.T) {
			opts := []Option{WithEmbedder(fixedCosineEmbedder{})}
			if gate {
				opts = append(opts, WithReviewGate())
			}
			db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "gate.db")), opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			ctx := t.Context()
			_, err = db.SaveMemory(ctx, MemorySaveRequest{
				MemoryID: "m",
				UserID:   "owner",
				Content:  "amber orchard",
				Entities: []ToolEntityInput{{Name: "Orion", Type: "device"}},
			})
			if err != nil {
				t.Fatalf("save: %v", err)
			}
			vector, graph := reviewGateQueries("owner", "Orion")
			for _, status := range []string{"", ReviewRejected, ReviewAccepted} {
				if status != "" {
					_, err := db.exec(ctx, `
						UPDATE messages SET metadata = json_set(metadata, '$._review_status', ?)
						WHERE id = 'm'`, status)
					if err != nil {
						t.Fatalf("review as %s: %v", status, err)
					}
				}
				want := "m"
				hidden := 0
				if gate && status == ReviewRejected {
					want = ""
					hidden = 1
				}
				checkReviewedMemory(t, db, vector, want, hidden)
				checkReviewedMemory(t, db, graph, want, hidden)
			}
		})
	}
}

func reviewGateQueries(owner string, names ...string) (vector, graph MemorySearchRequest) {
	vector = MemorySearchRequest{
		Scope:         MemoryScopeUser,
		UserID:        owner,
		Query:         "xylometer",
		TopK:          1,
		RetrievalMode: RetrievalModeAuto,
		DisableGraph:  true,
	}
	graph = vector
	graph.RetrievalMode = RetrievalModeGraph
	graph.DisableGraph = false
	graph.EntityNames = names
	return vector, graph
}

func checkReviewedMemory(t *testing.T, db *DB, req MemorySearchRequest, want string, hidden int) {
	t.Helper()
	via := "semantic"
	if req.RetrievalMode == RetrievalModeGraph {
		via = "graph"
	}
	r, err := db.SearchMemory(t.Context(), req)
	if err != nil {
		t.Fatalf("search via %s: %v", via, err)
	}
	if len(r.Degraded) != 0 {
		t.Fatalf("%s search degraded: %v", via, r.Degraded)
	}
	if want == "" {
		if len(r.Results) != 0 {
			t.Errorf("%s returned a rejected memory: %+v", via, r.Results)
		}
		return
	}
	if len(r.Results) != 1 || r.Results[0].Memory.ID != want {
		t.Errorf("%s with %d hidden and TopK=%d: want only %s, got %+v", via, hidden, req.TopK, want, r.Results)
		return
	}
	if !slices.Contains(r.Results[0].Via, via) {
		t.Errorf("expected %s via %s, got %v", want, via, r.Results[0].Via)
	}
}
