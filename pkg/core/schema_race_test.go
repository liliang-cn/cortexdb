package core

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A keyword search answers while another connection creates and drops tables.
// Without retrySchema searches failed here on every run with "vtable
// constructor failed: messages_fts (17)", and one in CI now and then (#244).
func TestAKeywordSearchOutlivesASchemaChange(t *testing.T) {
	ctx := context.Background()
	s, err := New(filepath.Join(t.TempDir(), "schema.db"), 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Init(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	const search = `SELECT rowid FROM messages_fts WHERE messages_fts MATCH ? LIMIT 5`
	stmt, err := s.db.PrepareContext(ctx, search)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stmt.Close() }()

	stop := time.Now().Add(time.Second)
	var searches, failed atomic.Int64
	var first atomic.Value
	run := func(once func() error) {
		for time.Now().Before(stop) {
			searches.Add(1)
			if err := once(); err != nil {
				failed.Add(1)
				first.CompareAndSwap(nil, err.Error())
			}
		}
	}
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			run(func() error {
				query := func() error {
					rows, err := s.db.QueryContext(ctx, search, "quorum")
					if err != nil {
						return err
					}
					return rows.Close()
				}
				if i%2 == 0 {
					return query()
				}
				rows, err := stmt.QueryContext(ctx, "quorum")
				if err != nil {
					return err
				}
				return rows.Close()
			})
		})
	}
	changes := 0
	for ; time.Now().Before(stop); changes++ {
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE t%d (a)`, changes)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`DROP TABLE t%d`, changes)); err != nil {
			t.Fatal(err)
		}
		// Changes far faster than any store makes, but not faster than a
		// connection can read the schema again.
		time.Sleep(500 * time.Microsecond)
	}
	wg.Wait()
	if changes == 0 || searches.Load() == 0 {
		t.Fatalf("%d schema changes, %d searches: nothing was tested", changes, searches.Load())
	}
	if n := failed.Load(); n > 0 {
		t.Errorf("%d of %d searches failed during %d schema changes: %v", n, searches.Load(), changes, first.Load())
	}
}
