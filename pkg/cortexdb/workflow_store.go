package cortexdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// The workflow store's tables. Each is the store's own, created on first use.
//
//   - workflow_tools, workflow_policies, workflow_definitions: versioned,
//     never rewritten; a new version is a new row.
//   - workflow_instances and workflow_nodes: the live state. Every change to
//     them happens in a transaction that first takes the instance's row lock
//     (lockInstance), so two workers claiming or reporting at once are
//     serialised per instance on both databases.
//   - workflow_revisions: the patches a replan applied, append-only.
//   - workflow_outbox: the memory writes of a reported node, recorded with the
//     report and applied after it, each idempotent (see workflow_memory.go).
//   - workflow_observations: the append-only record. Triggers refuse UPDATE
//     and DELETE on it, and on workflow_revisions.

type workflowRuntime struct {
	mu    sync.Mutex
	ready bool
	// mirror serialises the execution-graph mirror (workflow_observe.go).
	mirror sync.Mutex
}

func (db *DB) ensureWorkflowSchema(ctx context.Context) error {
	rt := &db.workflow
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.ready {
		return nil
	}
	d := db.Dialect()
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS workflow_tools (
			name TEXT NOT NULL,
			version INTEGER NOT NULL,
			spec TEXT NOT NULL,
			created_ms BIGINT NOT NULL,
			PRIMARY KEY (name, version)
		)`,
		`CREATE TABLE IF NOT EXISTS workflow_policies (
			name TEXT NOT NULL,
			version INTEGER NOT NULL,
			spec TEXT NOT NULL,
			created_ms BIGINT NOT NULL,
			PRIMARY KEY (name, version)
		)`,
		`CREATE TABLE IF NOT EXISTS workflow_definitions (
			id TEXT NOT NULL,
			version INTEGER NOT NULL,
			spec TEXT NOT NULL,
			created_ms BIGINT NOT NULL,
			PRIMARY KEY (id, version)
		)`,
		`CREATE TABLE IF NOT EXISTS workflow_instances (
			id TEXT PRIMARY KEY,
			definition_id TEXT NOT NULL,
			definition_version INTEGER NOT NULL,
			policy TEXT NOT NULL,
			status TEXT NOT NULL,
			revision INTEGER NOT NULL DEFAULT 0,
			lock_seq BIGINT NOT NULL DEFAULT 0,
			mirrored_seq BIGINT NOT NULL DEFAULT 0,
			input TEXT NOT NULL DEFAULT '',
			error TEXT NOT NULL DEFAULT '',
			run_id TEXT NOT NULL DEFAULT '',
			created_ms BIGINT NOT NULL,
			updated_ms BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_workflow_instances_def ON workflow_instances(definition_id, created_ms)`,
		`CREATE TABLE IF NOT EXISTS workflow_nodes (
			instance_id TEXT NOT NULL,
			node_id TEXT NOT NULL,
			ord INTEGER NOT NULL,
			spec TEXT NOT NULL,
			state TEXT NOT NULL,
			attempts INTEGER NOT NULL DEFAULT 0,
			reworks INTEGER NOT NULL DEFAULT 0,
			waiting TEXT NOT NULL DEFAULT '',
			input TEXT NOT NULL DEFAULT '',
			output TEXT NOT NULL DEFAULT '',
			error TEXT NOT NULL DEFAULT '',
			branch TEXT NOT NULL DEFAULT '',
			passed INTEGER NOT NULL DEFAULT -1,
			lease TEXT NOT NULL DEFAULT '',
			worker TEXT NOT NULL DEFAULT '',
			lease_until_ms BIGINT NOT NULL DEFAULT 0,
			ready_at_ms BIGINT NOT NULL DEFAULT 0,
			added_in INTEGER NOT NULL DEFAULT 0,
			started_ms BIGINT NOT NULL DEFAULT 0,
			ended_ms BIGINT NOT NULL DEFAULT 0,
			step_id TEXT NOT NULL DEFAULT '',
			rework TEXT NOT NULL DEFAULT '',
			attempt_base INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (instance_id, node_id)
		)`,
		`CREATE TABLE IF NOT EXISTS workflow_revisions (
			instance_id TEXT NOT NULL,
			revision INTEGER NOT NULL,
			node_id TEXT NOT NULL DEFAULT '',
			patch TEXT NOT NULL,
			created_ms BIGINT NOT NULL,
			PRIMARY KEY (instance_id, revision)
		)`,
		`CREATE TABLE IF NOT EXISTS workflow_outbox (
			instance_id TEXT NOT NULL,
			node_id TEXT NOT NULL,
			attempt INTEGER NOT NULL,
			idx INTEGER NOT NULL,
			op TEXT NOT NULL,
			applied INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (instance_id, node_id, attempt, idx)
		)`,
		`CREATE TABLE IF NOT EXISTS workflow_observations (
			seq ` + d.AutoIncrementPK() + `,
			instance_id TEXT NOT NULL,
			at_ms BIGINT NOT NULL,
			kind TEXT NOT NULL,
			node_id TEXT NOT NULL DEFAULT '',
			attempt INTEGER NOT NULL DEFAULT 0,
			data TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_workflow_observations_instance ON workflow_observations(instance_id, seq)`,
	}
	stmts = append(stmts, workflowAppendOnly(d.Kind(), "workflow_observations")...)
	stmts = append(stmts, workflowAppendOnly(d.Kind(), "workflow_revisions")...)
	for _, stmt := range stmts {
		if _, err := db.exec(ctx, stmt); err != nil {
			return fmt.Errorf("cortexdb: workflow schema: %w", err)
		}
	}
	rt.ready = true
	return nil
}

// workflowAppendOnly is the DDL that refuses UPDATE and DELETE on a table.
func workflowAppendOnly(kind sqldialect.Kind, table string) []string {
	if kind == sqldialect.Postgres {
		return []string{
			`CREATE OR REPLACE FUNCTION cortexdb_workflow_append_only() RETURNS trigger AS $$
			BEGIN
				RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
			END
			$$ LANGUAGE plpgsql`,
			`CREATE OR REPLACE TRIGGER ` + table + `_append_only BEFORE UPDATE OR DELETE ON ` + table +
				` FOR EACH ROW EXECUTE FUNCTION cortexdb_workflow_append_only()`,
		}
	}
	return []string{
		`CREATE TRIGGER IF NOT EXISTS ` + table + `_no_update BEFORE UPDATE ON ` + table +
			` BEGIN SELECT RAISE(ABORT, '` + table + ` is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS ` + table + `_no_delete BEFORE DELETE ON ` + table +
			` BEGIN SELECT RAISE(ABORT, '` + table + ` is append-only'); END`,
	}
}

// wfTx is a transaction with the dialect's placeholders.
type wfTx struct {
	tx  *sql.Tx
	db  *DB
	now time.Time
	// obs are the observations this transaction wrote, for the mirror.
	obs int
}

func (t *wfTx) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(ctx, t.db.Dialect().Rebind(q), args...)
}

func (t *wfTx) query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, t.db.Dialect().Rebind(q), args...)
}

func (t *wfTx) queryRow(ctx context.Context, q string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(ctx, t.db.Dialect().Rebind(q), args...)
}

// observe appends one entry to the record.
func (t *wfTx) observe(ctx context.Context, instanceID, kind, nodeID string, attempt int, data map[string]any) error {
	text := ""
	if len(data) > 0 {
		b, err := json.Marshal(data)
		if err != nil {
			return fmt.Errorf("observation %s: %w", kind, err)
		}
		text = string(b)
	}
	if _, err := t.exec(ctx,
		`INSERT INTO workflow_observations (instance_id, at_ms, kind, node_id, attempt, data) VALUES (?, ?, ?, ?, ?, ?)`,
		instanceID, t.now.UnixMilli(), kind, nodeID, attempt, text); err != nil {
		return fmt.Errorf("observation %s: %w", kind, err)
	}
	t.obs++
	return nil
}

// workflowTx runs fn in a transaction, committed when fn returns nil.
func (db *DB) workflowTx(ctx context.Context, fn func(*wfTx) error) error {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return err
	}
	tx, err := db.SQL().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	t := &wfTx{tx: tx, db: db, now: time.Now().UTC()}
	if err := fn(t); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// errWorkflowNotFound is what a read of an id the store does not hold wraps.
var errWorkflowNotFound = errors.New("not found")

// lockInstance takes the instance's row lock for the rest of the
// transaction: PostgreSQL holds the updated row until commit, SQLite the
// database's write lock. Every transaction that changes an instance's state
// takes it first.
func (t *wfTx) lockInstance(ctx context.Context, id string) error {
	res, err := t.exec(ctx, `UPDATE workflow_instances SET lock_seq = lock_seq + 1 WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("cortexdb: workflow instance %q: %w", id, errWorkflowNotFound)
	}
	return nil
}

func marshalText(v any) (string, error) {
	if v == nil {
		return "", nil
	}
	if m, ok := v.(map[string]any); ok && len(m) == 0 {
		return "", nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func unmarshalMap(text string) (map[string]any, error) {
	if text == "" {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		return nil, err
	}
	return m, nil
}

func msTime(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}
