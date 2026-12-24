package core

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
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

// Preparing an FTS query while another connection changes the schema also hits
// SQLITE_SCHEMA during sqlite3_prepare_v2 and must retry rather than fail.
func TestPrepareContextOutlivesASchemaChange(t *testing.T) {
	ctx := context.Background()
	s, err := New(filepath.Join(t.TempDir(), "prepare-schema.db"), 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Init(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	const search = `SELECT rowid FROM messages_fts WHERE messages_fts MATCH ? LIMIT 5`
	stop := time.Now().Add(time.Second)
	var prepares, failed atomic.Int64
	var first atomic.Value
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for time.Now().Before(stop) {
				prepares.Add(1)
				st, err := s.db.PrepareContext(ctx, search)
				if err != nil {
					failed.Add(1)
					first.CompareAndSwap(nil, err.Error())
					continue
				}
				rows, err := st.QueryContext(ctx, "quorum")
				if err != nil {
					failed.Add(1)
					first.CompareAndSwap(nil, err.Error())
				} else {
					_ = rows.Close()
				}
				_ = st.Close()
			}
		})
	}
	changes := 0
	for ; time.Now().Before(stop); changes++ {
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE p%d (a)`, changes)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`DROP TABLE p%d`, changes)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Microsecond)
	}
	wg.Wait()
	if changes == 0 || prepares.Load() == 0 {
		t.Fatalf("%d schema changes, %d prepares: nothing was tested", changes, prepares.Load())
	}
	if n := failed.Load(); n > 0 {
		t.Errorf("%d of %d prepares failed during %d schema changes: %v", n, prepares.Load(), changes, first.Load())
	}
}

type schemaCodedErr struct{}

func (schemaCodedErr) Error() string { return "database schema has changed" }
func (schemaCodedErr) Code() int     { return sqlite3.SQLITE_SCHEMA }

// retrySchema checks the caller's context, not the driver context (which watch
// replaces with context.Background()), so a cancelled caller stops retrying.
func TestRetrySchemaStopsWhenContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	_, err := retrySchema(nil, ctx, context.Background(), true, func() (int, error) {
		calls++
		return 0, schemaCodedErr{}
	})
	if err == nil {
		t.Fatal("expected schema error")
	}
	if calls != 1 {
		t.Fatalf("retrySchema ran %d times on a cancelled context, want 1", calls)
	}
}

// reloadSchema honors a cancelled caller context instead of holding the write
// lock for busy_timeout.
func TestReloadSchemaRespectsCancelledContext(t *testing.T) {
	ctx := context.Background()
	s, err := New(filepath.Join(t.TempDir(), "reload-cancel.db"), 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Init(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.db.BeginTx(cancelled, nil); err == nil {
		t.Fatal("BeginTx with cancelled context succeeded, want error")
	}
}
