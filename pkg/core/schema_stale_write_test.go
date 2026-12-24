package core

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// A connection that has searched, and whose copy of the schema another one has
// since made out of date, still writes. The write fires the triggers that keep
// the full-text tables, and failed every time with "no such table: messages":
// a memory update soon after a store's first search, which creates tables.
func TestAWriteOutlivesASchemaChange(t *testing.T) {
	ctx := context.Background()
	const update = `UPDATE messages SET content = ? WHERE id = 'm'`
	for _, tc := range []struct {
		name  string
		write func(c *sql.Conn, content string) error
	}{
		{"exec", func(c *sql.Conn, content string) error {
			_, err := c.ExecContext(ctx, update, content)
			return err
		}},
		{"transaction", func(c *sql.Conn, content string) error {
			tx, err := c.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, update, content); err != nil {
				_ = tx.Rollback()
				return err
			}
			return tx.Commit()
		}},
		{"prepared", func(c *sql.Conn, content string) error {
			st, err := c.PrepareContext(ctx, update)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			_, err = st.ExecContext(ctx, content)
			return err
		}},
		{"returning", func(c *sql.Conn, content string) error {
			var id string
			return c.QueryRowContext(ctx, update+` RETURNING id`, content).Scan(&id)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(filepath.Join(t.TempDir(), "stale.db"), 2)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Init(ctx); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			for _, q := range []string{
				`INSERT INTO sessions (id, user_id) VALUES ('s', 'u')`,
				`INSERT INTO messages (id, session_id, role, content) VALUES ('m', 's', 'user', 'hello')`,
			} {
				if _, err := s.db.ExecContext(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			other, err := s.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = other.Close() }()
			writer, err := s.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Close() }()
			failed, rounds := 0, 50
			var first error
			for i := range rounds {
				var n int
				if err := writer.QueryRowContext(ctx, `SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'x'`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if _, err := other.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE later_%d (a)`, i)); err != nil {
					t.Fatal(err)
				}
				if err := tc.write(writer, fmt.Sprint("edit ", i)); err != nil {
					failed++
					if first == nil {
						first = err
					}
				}
			}
			if failed > 0 {
				t.Errorf("%d of %d writes failed: %v", failed, rounds, first)
			}
		})
	}
}
