package index

import (
	"bytes"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"sync"
	"testing"
)

func TestIVFDeleteMultiClusterSwapWithLast(t *testing.T) {
	const (
		n          = 200
		dim        = 16
		nCentroids = 10
	)
	vecs := generateTestVectorsIVF(n, dim)
	ivf := NewIVFIndex(dim, nCentroids)
	if err := ivf.Train(vecs); err != nil {
		t.Fatal(err)
	}
	ivf.SetNProbe(nCentroids)

	live := make(map[string][]float32, n)
	for i, v := range vecs {
		id := fmt.Sprintf("v%03d", i)
		if err := ivf.Add(id, v); err != nil {
			t.Fatal(err)
		}
		live[id] = v
	}

	// Delete first, last, and alternating elements across clusters.
	toDelete := []string{"v000", fmt.Sprintf("v%03d", n-1)}
	for i := 3; i < n-1; i += 3 {
		toDelete = append(toDelete, fmt.Sprintf("v%03d", i))
	}
	for _, id := range toDelete {
		if err := ivf.Delete(id); err != nil {
			t.Fatalf("Delete(%s) failed: %v", id, err)
		}
		delete(live, id)
	}

	if ivf.Size() != len(live) {
		t.Fatalf("Size = %d, want %d", ivf.Size(), len(live))
	}

	// Verify Save + Load preserves consistency and subsequent Delete works.
	var buf bytes.Buffer
	if err := ivf.Save(&buf); err != nil {
		t.Fatal(err)
	}
	loaded := NewIVFIndex(dim, nCentroids)
	if err := loaded.Load(bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatal(err)
	}
	if err := loaded.Delete("v001"); err != nil {
		t.Fatalf("Delete after Load failed: %v", err)
	}
	delete(live, "v001")

	// Exact search over all clusters must match brute force on remaining live vectors.
	q := vecs[10]
	gotIDs, gotDists, err := loaded.Search(q, 10)
	if err != nil {
		t.Fatal(err)
	}

	type hit struct {
		id   string
		dist float32
	}
	exact := make([]hit, 0, len(live))
	for id, v := range live {
		exact = append(exact, hit{id, euclideanDistanceIVF(q, v)})
	}
	sort.Slice(exact, func(i, j int) bool { return exact[i].dist < exact[j].dist })

	if len(gotIDs) != 10 {
		t.Fatalf("got %d results, want 10", len(gotIDs))
	}
	for i := 0; i < 10; i++ {
		if gotIDs[i] != exact[i].id || math.Abs(float64(gotDists[i]-exact[i].dist)) > 1e-4 {
			t.Fatalf("rank %d = (%s, %v), want (%s, %v)", i, gotIDs[i], gotDists[i], exact[i].id, exact[i].dist)
		}
	}
}

func TestIVFKMeansIdenticalVectors(t *testing.T) {
	vecs := make([][]float32, 20)
	for i := range vecs {
		vecs[i] = []float32{1, 2, 3, 4}
	}
	ivf := NewIVFIndex(4, 5)
	if err := ivf.Train(vecs); err != nil {
		t.Fatalf("Train on identical vectors failed: %v", err)
	}
	for i, c := range ivf.Centroids {
		if len(c) != 4 {
			t.Fatalf("centroid %d has len %d, want 4", i, len(c))
		}
	}
}

// Regression test for stale vecCluster after re-training an IVF index:
// Train -> Add -> Train -> Add (same IDs) -> Search must find 100% of re-added vectors.
func TestIVFRetrainReaddExistingIDsSearchFindsAll(t *testing.T) {
	const (
		n          = 40
		dim        = 8
		nCentroids = 4
		runs       = 40
	)
	rng := rand.New(rand.NewSource(12345))

	for run := 0; run < runs; run++ {
		vecs1 := make([][]float32, n)
		vecs2 := make([][]float32, n)
		for i := 0; i < n; i++ {
			v1 := make([]float32, dim)
			v2 := make([]float32, dim)
			for d := 0; d < dim; d++ {
				v1[d] = float32(rng.NormFloat64())
				v2[d] = float32(rng.NormFloat64()) + 0.25
			}
			vecs1[i] = v1
			vecs2[i] = v2
		}

		ivf := NewIVFIndex(dim, nCentroids)
		if err := ivf.Train(vecs1); err != nil {
			t.Fatalf("run %d: first Train failed: %v", run, err)
		}
		for i, v := range vecs1 {
			if err := ivf.Add(fmt.Sprintf("id-%02d", i), v); err != nil {
				t.Fatalf("run %d: first Add(%d) failed: %v", run, i, err)
			}
		}

		// Re-train on updated distribution, then re-add the exact same IDs.
		if err := ivf.Train(vecs2); err != nil {
			t.Fatalf("run %d: second Train failed: %v", run, err)
		}
		for i, v := range vecs2 {
			if err := ivf.Add(fmt.Sprintf("id-%02d", i), v); err != nil {
				t.Fatalf("run %d: second Add(%d) failed: %v", run, i, err)
			}
		}

		ivf.SetNProbe(nCentroids)
		ids, _, err := ivf.Search(vecs2[0], n)
		if err != nil {
			t.Fatalf("run %d: Search failed: %v", run, err)
		}
		if len(ids) != n {
			t.Fatalf("run %d: Search returned %d of %d re-added vectors (stale vecCluster dropped entries)", run, len(ids), n)
		}
		seen := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			seen[id] = struct{}{}
		}
		if len(seen) != n {
			t.Fatalf("run %d: Search returned %d unique IDs, want %d", run, len(seen), n)
		}
	}
}

func TestIVFTrainConcurrentWithSearchAndAdd(t *testing.T) {
	const (
		n          = 40
		dim        = 8
		nCentroids = 4
	)
	vecs := generateTestVectorsIVF(n, dim)
	ivf := NewIVFIndex(dim, nCentroids)
	if err := ivf.Train(vecs); err != nil {
		t.Fatal(err)
	}
	for i, v := range vecs {
		if err := ivf.Add(fmt.Sprintf("v%d", i), v); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if err := ivf.Train(vecs); err != nil {
				t.Errorf("concurrent Train failed: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			if _, _, err := ivf.Search(vecs[i%n], 5); err != nil {
				t.Errorf("concurrent Search failed: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			if err := ivf.Add(fmt.Sprintf("v%d", i%n), vecs[i%n]); err != nil {
				t.Errorf("concurrent Add failed: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func BenchmarkIVFDelete(b *testing.B) {
	const (
		n          = 10000
		dim        = 128
		nCentroids = 100
		batchSize  = 500
	)
	vectors := generateTestVectorsIVF(n, dim)
	ids := make([]string, n)
	ivf := NewIVFIndex(dim, nCentroids)
	if err := ivf.Train(vectors); err != nil {
		b.Fatal(err)
	}
	for i, v := range vectors {
		ids[i] = fmt.Sprintf("v%d", i)
		if err := ivf.Add(ids[i], v); err != nil {
			b.Fatal(err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	deleted := make([]int, 0, batchSize)
	for i := 0; i < b.N; i++ {
		idx := i % n
		if len(deleted) == batchSize {
			b.StopTimer()
			for _, d := range deleted {
				if err := ivf.Add(ids[d], vectors[d]); err != nil {
					b.Fatal(err)
				}
			}
			deleted = deleted[:0]
			b.StartTimer()
		}
		if err := ivf.Delete(ids[idx]); err != nil {
			// If idx was already deleted in this batch, replenish first.
			b.StopTimer()
			for _, d := range deleted {
				if err := ivf.Add(ids[d], vectors[d]); err != nil {
					b.Fatal(err)
				}
			}
			deleted = deleted[:0]
			b.StartTimer()
			if err := ivf.Delete(ids[idx]); err != nil {
				b.Fatal(err)
			}
		}
		deleted = append(deleted, idx)
	}
}
