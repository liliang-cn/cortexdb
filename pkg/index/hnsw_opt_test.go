package index

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/quantization"
)

func TestHNSWSnapshotBinaryAndLegacyGob(t *testing.T) {
	const (
		n   = 200
		dim = 32
	)
	rng := rand.New(rand.NewSource(42))
	vecs := make([][]float32, n)
	for i := range vecs {
		v := make([]float32, dim)
		for d := range v {
			v[d] = float32(rng.NormFloat64())
		}
		vecs[i] = v
	}

	h := NewHNSW(8, 64, CosineDistance)
	for i, v := range vecs {
		if err := h.Insert(fmt.Sprintf("n%03d", i), v); err != nil {
			t.Fatal(err)
		}
	}
	// Include soft-deleted tombstones in snapshot.
	for i := 0; i < 10; i++ {
		if err := h.Delete(fmt.Sprintf("n%03d", i*5)); err != nil {
			t.Fatal(err)
		}
	}

	var binBuf bytes.Buffer
	if err := h.Save(&binBuf); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(binBuf.Bytes(), hnswBinaryMagic[:]) {
		t.Fatalf("binary snapshot missing CHNSW1 magic prefix")
	}

	loadedBin := NewHNSW(8, 64, CosineDistance)
	if err := loadedBin.Load(bytes.NewReader(binBuf.Bytes())); err != nil {
		t.Fatalf("Load binary failed: %v", err)
	}
	if loadedBin.Size() != h.Size() || loadedBin.Tombstones() != h.Tombstones() || loadedBin.Dim != dim || loadedBin.EntryPoint != h.EntryPoint {
		t.Fatalf("loaded binary mismatch: size=%d/%d tombstones=%d/%d dim=%d/%d entry=%q/%q",
			loadedBin.Size(), h.Size(), loadedBin.Tombstones(), h.Tombstones(), loadedBin.Dim, dim, loadedBin.EntryPoint, h.EntryPoint)
	}

	// Search results must match identically.
	q := vecs[13]
	wantIDs, wantDists := h.Search(q, 10, 64)
	gotIDs, gotDists := loadedBin.Search(q, 10, 64)
	if len(gotIDs) != len(wantIDs) {
		t.Fatalf("search len = %d, want %d", len(gotIDs), len(wantIDs))
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] || math.Abs(float64(gotDists[i]-wantDists[i])) > 1e-5 {
			t.Fatalf("result %d = (%s, %v), want (%s, %v)", i, gotIDs[i], gotDists[i], wantIDs[i], wantDists[i])
		}
	}

	// Build a legacy gob snapshot and confirm backward-compatible Load.
	var gobBuf bytes.Buffer
	enc := gob.NewEncoder(&gobBuf)
	for _, val := range []any{h.M, h.EfConstruction, h.EntryPoint, len(h.Nodes)} {
		if err := enc.Encode(val); err != nil {
			t.Fatal(err)
		}
	}
	for _, node := range h.Nodes {
		if err := enc.Encode(node); err != nil {
			t.Fatal(err)
		}
	}

	loadedGob := NewHNSW(8, 64, CosineDistance)
	if err := loadedGob.Load(bytes.NewReader(gobBuf.Bytes())); err != nil {
		t.Fatalf("Load legacy gob failed: %v", err)
	}
	if loadedGob.Size() != h.Size() || loadedGob.Tombstones() != h.Tombstones() || loadedGob.Dim != dim {
		t.Fatalf("loaded gob mismatch: size=%d/%d tombstones=%d/%d dim=%d/%d",
			loadedGob.Size(), h.Size(), loadedGob.Tombstones(), h.Tombstones(), loadedGob.Dim, dim)
	}
	gobIDs, gobDists := loadedGob.Search(q, 10, 64)
	if len(gobIDs) != len(wantIDs) {
		t.Fatalf("gob search len = %d, want %d", len(gobIDs), len(wantIDs))
	}
	for i := range wantIDs {
		if gobIDs[i] != wantIDs[i] || math.Abs(float64(gobDists[i]-wantDists[i])) > 1e-5 {
			t.Fatalf("gob result %d = (%s, %v), want (%s, %v)", i, gobIDs[i], gobDists[i], wantIDs[i], wantDists[i])
		}
	}

	// Mutations after gob load work cleanly on dense structures.
	if err := loadedGob.Upsert("n000", vecs[0]); err != nil {
		t.Fatalf("Upsert after gob load failed: %v", err)
	}
	if err := loadedGob.Insert("extra", vecs[1]); err != nil {
		t.Fatalf("Insert after gob load failed: %v", err)
	}
}

type blockingWriter struct {
	started chan struct{}
	release chan struct{}
	buf     bytes.Buffer
}

func (bw *blockingWriter) Write(p []byte) (int, error) {
	select {
	case <-bw.started:
	default:
		close(bw.started)
	}
	<-bw.release
	return bw.buf.Write(p)
}

// Save must release h.mu.RLock before writing to w so slow I/O does not block
// concurrent Search or Upsert callers.
func TestHNSWSaveReleasesLockBeforeWrite(t *testing.T) {
	h := NewHNSW(8, 32, CosineDistance)
	for i := 0; i < 50; i++ {
		if err := h.Insert(fmt.Sprintf("v%d", i), []float32{float32(i + 1), float32(i % 7), 1}); err != nil {
			t.Fatal(err)
		}
	}

	bw := &blockingWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	saveErr := make(chan error, 1)
	go func() {
		saveErr <- h.Save(bw)
	}()

	<-bw.started

	// While Save is blocked inside bw.Write, both Search and Upsert (which needs write lock!)
	// must complete promptly without deadlock or waiting for bw.release.
	opDone := make(chan struct{})
	go func() {
		ids, _ := h.Search([]float32{5, 5, 1}, 5, 16)
		if len(ids) == 0 {
			t.Error("Search returned no results during Save write")
		}
		if err := h.Upsert("v0", []float32{99, 99, 1}); err != nil {
			t.Errorf("Upsert failed during Save write: %v", err)
		}
		close(opDone)
	}()

	select {
	case <-opDone:
	case <-time.After(2 * time.Second):
		close(bw.release)
		t.Fatal("Search/Upsert blocked while Save was writing to io.Writer")
	}

	close(bw.release)
	if err := <-saveErr; err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	// Verify the written snapshot is valid and reflects the pre-Upsert state.
	reloaded := NewHNSW(8, 32, CosineDistance)
	if err := reloaded.Load(bytes.NewReader(bw.buf.Bytes())); err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if reloaded.Nodes["v0"].Vector[0] != 1 {
		t.Fatalf("snapshot v0[0] = %v, want 1 (pre-Upsert value)", reloaded.Nodes["v0"].Vector[0])
	}
}

func TestHNSWCosineQuantizedAndNormHelpers(t *testing.T) {
	const (
		n   = 300
		dim = 64
	)
	rng := rand.New(rand.NewSource(99))
	vecs := make([][]float32, n)
	for i := range vecs {
		v := make([]float32, dim)
		for d := range v {
			v[d] = float32(rng.NormFloat64())
		}
		vecs[i] = v
	}

	// Verify CosineDistanceWithNorm agrees with CosineDistance.
	for i := 0; i < 20; i++ {
		a, b := vecs[i], vecs[i+1]
		want := CosineDistance(a, b)
		got := CosineDistanceWithNorm(a, vectorNorm(a), b, vectorNorm(b))
		if math.Abs(float64(got-want)) > 1e-5 {
			t.Fatalf("CosineDistanceWithNorm = %v, want %v", got, want)
		}
	}
	if d := CosineDistanceWithNorm(make([]float32, dim), 0, vecs[0], vectorNorm(vecs[0])); d != 1.0 {
		t.Fatalf("zero norm cosine = %v, want 1.0", d)
	}

	// Quantized HNSW with M=4 triggers frequent linkBack pruning using pooled decodeBufs.
	sq, err := quantization.NewScalarQuantizer(dim, 8)
	if err != nil {
		t.Fatal(err)
	}
	if err := sq.Train(vecs); err != nil {
		t.Fatal(err)
	}

	h := NewHNSW(4, 32, CosineDistance)
	h.SetQuantizer(sq)
	for i, v := range vecs {
		if err := h.Insert(fmt.Sprintf("q%03d", i), v); err != nil {
			t.Fatal(err)
		}
	}
	ids, dists := h.Search(vecs[0], 5, 64)
	if len(ids) != 5 || ids[0] != "q000" {
		t.Fatalf("quantized search = %v (%v), want q000 first", ids, dists)
	}

	// Save & load quantized snapshot and search again.
	var buf bytes.Buffer
	if err := h.Save(&buf); err != nil {
		t.Fatal(err)
	}
	loaded := NewHNSW(4, 32, CosineDistance)
	loaded.SetQuantizer(sq)
	if err := loaded.Load(bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatal(err)
	}
	ids2, _ := loaded.Search(vecs[0], 5, 64)
	if len(ids2) != 5 || ids2[0] != "q000" {
		t.Fatalf("reloaded quantized search = %v, want q000 first", ids2)
	}
}

func TestHNSWSearchMinimalAllocations(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	h := NewHNSW(16, 64, CosineDistance)
	const dim = 64
	for i := 0; i < 500; i++ {
		v := make([]float32, dim)
		for d := range v {
			v[d] = float32(rng.NormFloat64())
		}
		if err := h.Insert(fmt.Sprintf("v%d", i), v); err != nil {
			t.Fatal(err)
		}
	}
	q := make([]float32, dim)
	for d := range q {
		q[d] = float32(rng.NormFloat64())
	}
	// Warm up pool.
	h.Search(q, 10, 50)

	allocs := testing.AllocsPerRun(50, func() {
		ids, dists := h.Search(q, 10, 50)
		if len(ids) != 10 || len(dists) != 10 {
			t.Fatalf("unexpected len: %d, %d", len(ids), len(dists))
		}
	})
	if allocs > 4 {
		t.Fatalf("HNSW.Search allocated %.1f times/op, want <= 4", allocs)
	}
}

func BenchmarkHNSWSaveLoad(b *testing.B) {
	const (
		n   = 5000
		dim = 128
	)
	rng := rand.New(rand.NewSource(1))
	h := NewHNSW(16, 64, CosineDistance)
	for i := 0; i < n; i++ {
		v := make([]float32, dim)
		for d := range v {
			v[d] = float32(rng.NormFloat64())
		}
		if err := h.Insert(fmt.Sprintf("v%d", i), v); err != nil {
			b.Fatal(err)
		}
	}

	var snap bytes.Buffer
	if err := h.Save(&snap); err != nil {
		b.Fatal(err)
	}
	snapBytes := snap.Bytes()

	b.Run("Save", func(b *testing.B) {
		var buf bytes.Buffer
		buf.Grow(len(snapBytes))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			buf.Reset()
			if err := h.Save(&buf); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Load", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			dst := NewHNSW(16, 64, CosineDistance)
			if err := dst.Load(bytes.NewReader(snapBytes)); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestCosineDistanceWithInvNormSmallVectors(t *testing.T) {
	a := []float32{1e-20, 0}
	b := []float32{1e-20, 0}
	c := []float32{0, 1e-20}

	invA := invNormFromNorm(vectorNorm(a))
	invB := invNormFromNorm(vectorNorm(b))
	invC := invNormFromNorm(vectorNorm(c))

	dSame := cosineDistanceWithInvNorm(a, invA, b, invB)
	if math.IsNaN(float64(dSame)) || math.IsInf(float64(dSame), 0) || math.Abs(float64(dSame)) > 1e-4 {
		t.Fatalf("cosineDistanceWithInvNorm([1e-20,0], [1e-20,0]) = %v, want ~0.0", dSame)
	}

	dOrtho := cosineDistanceWithInvNorm(a, invA, c, invC)
	if math.IsNaN(float64(dOrtho)) || math.IsInf(float64(dOrtho), 0) || math.Abs(float64(dOrtho)-1.0) > 1e-4 {
		t.Fatalf("cosineDistanceWithInvNorm([1e-20,0], [0,1e-20]) = %v, want ~1.0", dOrtho)
	}

	// End-to-end check inside Cosine HNSW.
	h := NewHNSW(8, 32, CosineDistance)
	if err := h.Insert("same", b); err != nil {
		t.Fatal(err)
	}
	if err := h.Insert("ortho", c); err != nil {
		t.Fatal(err)
	}
	ids, dists := h.Search(a, 2, 16)
	if len(ids) != 2 || ids[0] != "same" || ids[1] != "ortho" {
		t.Fatalf("small vector HNSW search = %v (%v), want [same ortho]", ids, dists)
	}
	if math.IsNaN(float64(dists[0])) || math.Abs(float64(dists[0])) > 1e-4 {
		t.Fatalf("same dist = %v, want ~0.0", dists[0])
	}
	if math.IsNaN(float64(dists[1])) || math.Abs(float64(dists[1])-1.0) > 1e-4 {
		t.Fatalf("ortho dist = %v, want ~1.0", dists[1])
	}
}

func TestHNSWDeleteInsertionOrderLinearAndEntryPointValid(t *testing.T) {
	const n = 5000
	h := NewHNSW(8, 16, EuclideanDistance)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("n%05d", i)
		node := &HNSWNode{
			ID:        id,
			Vector:    []float32{float32(i), 1},
			Level:     i % 4,
			Neighbors: make([][]string, (i%4)+1),
		}
		h.Nodes[id] = node
	}
	h.EntryPoint = "n00003"
	h.Dim = 2

	start := time.Now()
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("n%05d", i)
		if err := h.Delete(id); err != nil {
			t.Fatalf("Delete(%s): %v", id, err)
		}
		if i < n-1 {
			ep := h.Nodes[h.EntryPoint]
			if ep == nil || ep.Deleted {
				t.Fatalf("after deleting %s, EntryPoint=%q is nil or deleted", id, h.EntryPoint)
			}
		} else {
			if h.EntryPoint != id {
				t.Fatalf("after deleting last node %s, EntryPoint=%q, want %q", id, h.EntryPoint, id)
			}
		}
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("deleting %d nodes in insertion order took %v (expected linear time)", n, elapsed)
	}

	// Re-inserting an earlier slot resets firstLiveIdx and restores searchability.
	if err := h.Insert("n00000", []float32{0, 1}); err != nil {
		t.Fatalf("reinsert n00000 failed: %v", err)
	}
	if ids, _ := h.Search([]float32{0, 1}, 1, 16); len(ids) != 1 || ids[0] != "n00000" {
		t.Fatalf("search after reinsert = %v, want [n00000]", ids)
	}
}

func BenchmarkHNSWDeleteInsertionOrder(b *testing.B) {
	const n = 40000
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("v%05d", i)
	}

	buildGraph := func() *HNSW {
		h := NewHNSW(8, 16, EuclideanDistance)
		h.Dim = 2
		h.Nodes = make(map[string]*HNSWNode, n)
		h.idxToNode = make([]*HNSWNode, n)
		for i, id := range ids {
			// Give every node level 0 in strict insertion order so every single
			// delete in insertion order replaces the entry point (worst case for
			// O(N^2) rescanning).
			node := &HNSWNode{
				ID:        id,
				Vector:    []float32{float32(i), 1},
				Level:     0,
				Neighbors: [][]string{{}},
				nbrIdx:    [][]uint32{{}},
				idx:       uint32(i),
			}
			h.Nodes[id] = node
			h.idxToNode[i] = node
		}
		h.EntryPoint = ids[0]
		h.entryIdx = 0
		h.trackedEntry = ids[0]
		h.trackedMapLen = n
		h.levelCounts, h.levelScanHint = buildLevelCounts(h.idxToNode)
		h.firstLiveIdx = 0
		return h
	}

	b.ReportAllocs()
	for iter := 0; iter < b.N; iter++ {
		b.StopTimer()
		h := buildGraph()
		b.StartTimer()
		for _, id := range ids {
			if err := h.Delete(id); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func buildCraftedBinaryHeader(m, ef, dim int32, nodeCount uint32, entry string) *bytes.Buffer {
	var buf bytes.Buffer
	buf.Write(hnswBinaryMagic[:])
	var hdr [20]byte
	binary.LittleEndian.PutUint32(hdr[0:4], uint32(m))
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(ef))
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(dim))
	binary.LittleEndian.PutUint32(hdr[12:16], nodeCount)
	binary.LittleEndian.PutUint32(hdr[16:20], uint32(len(entry)))
	buf.Write(hdr[:])
	buf.WriteString(entry)
	return &buf
}

func TestHNSWLoadRejectsCorruptBinaryAndGobSnapshots(t *testing.T) {
	t.Run("binary_nodeCount_exceeds_MaxInt32", func(t *testing.T) {
		buf := buildCraftedBinaryHeader(8, 32, 2, math.MaxInt32+1, "")
		h := NewHNSW(8, 32, EuclideanDistance)
		if err := h.Load(bytes.NewReader(buf.Bytes())); err == nil {
			t.Fatal("expected error for nodeCountU32 > math.MaxInt32")
		}
	})

	t.Run("binary_level_exceeds_bound", func(t *testing.T) {
		buf := buildCraftedBinaryHeader(8, 32, 2, 1, "a")
		var u32 [4]byte
		binary.LittleEndian.PutUint32(u32[:], 1)
		buf.Write(u32[:])
		buf.WriteString("a")
		buf.WriteByte(0) // flags
		binary.LittleEndian.PutUint32(u32[:], uint32(maxNodeLevel+65))
		buf.Write(u32[:])
		binary.LittleEndian.PutUint32(u32[:], 0) // numLayers
		buf.Write(u32[:])

		h := NewHNSW(8, 32, EuclideanDistance)
		if err := h.Load(bytes.NewReader(buf.Bytes())); err == nil {
			t.Fatal("expected error for binary node level > maxNodeLevel+64")
		}
	})

	t.Run("gob_negative_params", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			m    int
			ef   int
		}{
			{"negative_M", -1, 16},
			{"negative_ef", 8, -1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var buf bytes.Buffer
				enc := gob.NewEncoder(&buf)
				for _, v := range []any{tc.m, tc.ef, "", 0} {
					if err := enc.Encode(v); err != nil {
						t.Fatal(err)
					}
				}
				h := NewHNSW(8, 32, EuclideanDistance)
				if err := h.Load(bytes.NewReader(buf.Bytes())); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
			})
		}
	})

	t.Run("gob_invalid_level", func(t *testing.T) {
		for _, lvl := range []int{-1, maxNodeLevel + 65} {
			var buf bytes.Buffer
			enc := gob.NewEncoder(&buf)
			for _, v := range []any{8, 16, "a", 1} {
				if err := enc.Encode(v); err != nil {
					t.Fatal(err)
				}
			}
			if err := enc.Encode(&HNSWNode{ID: "a", Vector: []float32{1, 2}, Level: lvl}); err != nil {
				t.Fatal(err)
			}
			h := NewHNSW(8, 32, EuclideanDistance)
			if err := h.Load(bytes.NewReader(buf.Bytes())); err == nil {
				t.Fatalf("expected error for gob node level %d", lvl)
			}
		}
	})

	t.Run("gob_duplicate_node_id", func(t *testing.T) {
		var buf bytes.Buffer
		enc := gob.NewEncoder(&buf)
		for _, v := range []any{8, 16, "a", 2} {
			if err := enc.Encode(v); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 2; i++ {
			if err := enc.Encode(&HNSWNode{
				ID:        "a",
				Vector:    []float32{1, float32(i)},
				Level:     0,
				Neighbors: [][]string{{}},
			}); err != nil {
				t.Fatal(err)
			}
		}
		h := NewHNSW(8, 32, EuclideanDistance)
		if err := h.Load(bytes.NewReader(buf.Bytes())); err == nil {
			t.Fatal("expected error for duplicate node id in gob snapshot")
		}
	})
}

func TestHNSWDanglingEntryPointUsesNoEntrySentinel(t *testing.T) {
	h := NewHNSW(4, 16, EuclideanDistance)
	if err := h.Insert("a", []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	if err := h.Insert("b", []float32{0, 1}); err != nil {
		t.Fatal(err)
	}

	// Whitebox corrupt EntryPoint to a non-existent ID.
	h.EntryPoint = "missing"
	ids, dists := h.Search([]float32{1, 0}, 5, 16)
	if len(ids) != 0 || len(dists) != 0 {
		t.Fatalf("Search with dangling EntryPoint = %v %v, want empty", ids, dists)
	}
	if h.entryIdx != noEntryIdx {
		t.Fatalf("entryIdx = %d, want noEntryIdx (%d)", h.entryIdx, noEntryIdx)
	}
	if h.needsSyncRLocked() {
		t.Fatal("needsSyncRLocked() should be false after rebuilding with dangling EntryPoint")
	}

	// Inserting a new node should recover cleanly without panicking on noEntryIdx.
	if err := h.Insert("c", []float32{2, 2}); err != nil {
		t.Fatalf("Insert after dangling EntryPoint failed: %v", err)
	}
	if h.EntryPoint != "c" {
		t.Fatalf("EntryPoint = %q, want c", h.EntryPoint)
	}
}

func TestHNSWPruneNeighborsSkipsNilSlots(t *testing.T) {
	h := NewHNSW(2, 8, EuclideanDistance)
	if err := h.Insert("center", []float32{0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := h.Insert("n1", []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	if err := h.Insert("n2", []float32{2, 0}); err != nil {
		t.Fatal(err)
	}

	center := h.Nodes["center"]
	n1 := h.Nodes["n1"]
	n2 := h.Nodes["n2"]
	// Append a nil slot and reference it plus an out-of-range index.
	nilIdx := uint32(len(h.idxToNode))
	h.idxToNode = append(h.idxToNode, nil)
	center.nbrIdx[0] = []uint32{nilIdx, n2.idx, nilIdx + 99, n1.idx}
	center.Neighbors[0] = []string{"ghost", "n2", "oob", "n1"}

	h.pruneNeighborsLocked(center, center.Vector, 0, 0, 2, 0)
	if len(center.nbrIdx[0]) != 2 || center.Neighbors[0][0] != "n1" || center.Neighbors[0][1] != "n2" {
		t.Fatalf("pruned neighbors = %v (%v), want [n1 n2]", center.Neighbors[0], center.nbrIdx[0])
	}

	// Even when fewer valid neighbors than maxConn remain, no nil deref occurs.
	center.nbrIdx[0] = []uint32{nilIdx, nilIdx, n1.idx}
	center.Neighbors[0] = []string{"g1", "g2", "n1"}
	h.pruneNeighborsLocked(center, center.Vector, 0, 0, 2, 0)
	if len(center.nbrIdx[0]) != 1 || center.Neighbors[0][0] != "n1" {
		t.Fatalf("pruned neighbors with mostly nil = %v, want [n1]", center.Neighbors[0])
	}
}

type partialErrReader struct {
	data []byte
	err  error
	done bool
}

func (r *partialErrReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	n := copy(p, r.data)
	return n, r.err
}

func TestHNSWLoadReturnsReadErrorImmediately(t *testing.T) {
	errBoom := errors.New("disk read boom")
	r := &partialErrReader{data: []byte{'C', 'H', 'N'}, err: errBoom}
	h := NewHNSW(4, 16, EuclideanDistance)
	err := h.Load(r)
	if !errors.Is(err, errBoom) {
		t.Fatalf("Load returned %v, want %v", err, errBoom)
	}
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}

func TestHNSWSaveShortWriteAndNilNode(t *testing.T) {
	h := NewHNSW(4, 16, EuclideanDistance)
	if err := h.Insert("a", []float32{1, 2}); err != nil {
		t.Fatal(err)
	}

	if err := h.Save(shortWriter{}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Save short write = %v, want io.ErrShortWrite", err)
	}

	// Inject a nil node entry directly into h.Nodes and ensure Save skips it safely.
	h.Nodes["nil-node"] = nil
	var buf bytes.Buffer
	if err := h.Save(&buf); err != nil {
		t.Fatalf("Save with nil node entry failed: %v", err)
	}
	loaded := NewHNSW(4, 16, EuclideanDistance)
	if err := loaded.Load(bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatalf("Load after skipping nil node failed: %v", err)
	}
	if loaded.Size() != 1 || loaded.Nodes["a"] == nil {
		t.Fatalf("loaded nodes = %v, want only a", loaded.Nodes)
	}
}

func TestSearchScratchPoolPreallocatedVisited(t *testing.T) {
	s := searchScratchPool.New().(*searchScratch)
	if len(s.visited) != 1024 {
		t.Fatalf("fresh scratch len(visited) = %d, want 1024", len(s.visited))
	}
}
