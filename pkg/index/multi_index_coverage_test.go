package index

import (
	"testing"
)

func TestMultiIndexStrategiesAndHybridAndAdapters(t *testing.T) {
	vecs := map[string][]float32{
		"v1": {1, 0, 0, 0},
		"v2": {0.9, 0.1, 0, 0},
		"v3": {0, 1, 0, 0},
		"v4": {0, 0.9, 0.1, 0},
		"v5": {0, 0, 1, 0},
		"v6": {0, 0, 0, 1},
	}
	trainData := make([][]float32, 0, len(vecs))
	for _, v := range vecs {
		trainData = append(trainData, v)
	}

	for _, strat := range []CombineStrategy{
		StrategyPrimaryOnly,
		StrategyMergeAll,
		StrategyRerank,
		StrategyVoting,
		CombineStrategy("default"),
	} {
		hnsw := NewHNSWAdapter(4, 16, EuclideanDistance)
		hnsw.SetEf(32)
		ivf := NewIVFAdapter(4, 2)
		if err := ivf.Train(trainData); err != nil {
			t.Fatalf("ivf.Train: %v", err)
		}

		mi := NewMultiIndex(MultiIndexConfig{
			PrimaryIndex:     IndexTypeHNSW,
			SecondaryIndices: []IndexType{IndexTypeIVF},
			CombineStrategy:  strat,
			RerankTopK:       4,
			Parallel:         strat == StrategyVoting,
		})
		// Empty search before adding indices.
		if ids, _ := mi.Search([]float32{1, 0, 0, 0}, 2); len(ids) != 0 {
			t.Fatalf("expected empty search without indices")
		}
		if mi.Size() != 0 {
			t.Fatalf("expected Size=0 without primary index")
		}

		mi.AddIndex(IndexTypeHNSW, hnsw)
		mi.AddIndex(IndexTypeIVF, ivf)
		for id, v := range vecs {
			if err := mi.Insert(id, v); err != nil {
				t.Fatalf("Insert(%s) [%s]: %v", id, strat, err)
			}
		}

		if ids, _ := mi.Search([]float32{1, 0, 0, 0}, 0); len(ids) != 0 {
			t.Fatalf("expected empty search for k=0")
		}
		ids, dists := mi.Search([]float32{1, 0, 0, 0}, 3)
		if len(ids) == 0 || len(ids) != len(dists) {
			t.Fatalf("Search(%s): ids=%v dists=%v", strat, ids, dists)
		}
		if mi.Size() != len(vecs) {
			t.Fatalf("Size(%s): got %d want %d", strat, mi.Size(), len(vecs))
		}
		if st := mi.Stats(); st["primary_index"] != IndexTypeHNSW {
			t.Fatalf("Stats(%s): %+v", strat, st)
		}
		_ = mi.Delete("v6")
	}

	// HybridIndex coverage.
	hi := NewHybridIndex(4, 16, 2)
	hi.SetAlpha(0.6)
	if err := hi.Train(trainData); err != nil {
		t.Fatalf("HybridIndex.Train: %v", err)
	}
	for id, v := range vecs {
		if err := hi.Insert(id, v); err != nil {
			t.Fatalf("HybridIndex.Insert(%s): %v", id, err)
		}
	}
	if ids, _ := hi.Search([]float32{1, 0, 0, 0}, 0); len(ids) != 0 {
		t.Fatalf("expected empty HybridIndex.Search for k=0")
	}
	if ids, dists := hi.Search([]float32{1, 0, 0, 0}, 3); len(ids) == 0 || len(ids) != len(dists) {
		t.Fatalf("HybridIndex.Search: ids=%v dists=%v", ids, dists)
	}
	if hi.Size() != len(vecs) {
		t.Fatalf("HybridIndex.Size: got %d want %d", hi.Size(), len(vecs))
	}
	if err := hi.Delete("v6"); err != nil {
		t.Fatalf("HybridIndex.Delete: %v", err)
	}
}
