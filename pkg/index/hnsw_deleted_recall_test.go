package index

import (
	"cmp"
	"fmt"
	"math/rand"
	"slices"
	"testing"
)

// Deleted nodes stay in the graph. They used to take the places of the ef
// results, so with most of an index deleted a search missed live nodes next to
// the query.
func TestHNSWSearchFindsLiveNodesAmongDeletedOnes(t *testing.T) {
	for _, tc := range []struct{ total, keep, ef int }{
		{600, 15, 100},   // fewer live than ef
		{3000, 300, 100}, // few enough to score each
		{3000, 1000, 50}, // walked
		{3000, 2000, 50},
	} {
		t.Run(fmt.Sprintf("%d of %d", tc.keep, tc.total), func(t *testing.T) {
			r := rand.New(rand.NewSource(3))
			vector := func() []float32 {
				v := make([]float32, 8)
				for i := range v {
					v[i] = r.Float32() - 0.5
				}
				return v
			}
			h := NewHNSW(16, 100, CosineDistance)
			live := map[string][]float32{}
			for i := range tc.total {
				id, v := fmt.Sprint(i), vector()
				if err := h.Insert(id, v); err != nil {
					t.Fatal(err)
				}
				live[id] = v
			}
			for _, i := range r.Perm(tc.total)[tc.keep:] {
				if err := h.Delete(fmt.Sprint(i)); err != nil {
					t.Fatal(err)
				}
				delete(live, fmt.Sprint(i))
			}

			const k, queries = 10, 50
			found := 0
			for range queries {
				q := vector()
				ids := make([]string, 0, len(live))
				for id := range live {
					ids = append(ids, id)
				}
				slices.SortFunc(ids, func(a, b string) int {
					return cmp.Compare(CosineDistance(q, live[a]), CosineDistance(q, live[b]))
				})
				got, _ := h.Search(q, k, tc.ef)
				if len(got) != k {
					t.Fatalf("got %d results, want %d", len(got), k)
				}
				for _, id := range got {
					if _, ok := live[id]; !ok {
						t.Fatalf("found %s, which is deleted", id)
					}
				}
				for _, id := range ids[:k] {
					if slices.Contains(got, id) {
						found++
					}
				}
			}
			if recall := float64(found) / (k * queries); recall < 0.95 {
				t.Fatalf("recall %.3f", recall)
			}
		})
	}
}
