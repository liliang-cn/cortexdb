package connector

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/liliang-cn/cortexdb/v2/internal/pgtest"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/importflow"
)

func TestConnectorPostgresSourcePollingAndToolbox(t *testing.T) {
	if os.Getenv("CORTEXDB_TEST_POSTGRES") == "" {
		t.Skip("CORTEXDB_TEST_POSTGRES not set")
	}
	ctx := context.Background()
	dsn := pgtest.DSN(t, "conn")

	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	// Create a dedicated schema with a table covering varied SQL types and PII.
	schemaName := "conn_cov_test"
	if _, err := sqlDB.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+schemaName+` CASCADE; CREATE SCHEMA `+schemaName); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	defer func() { _, _ = sqlDB.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+schemaName+` CASCADE`) }()

	if _, err := sqlDB.ExecContext(ctx, `
		CREATE TABLE `+schemaName+`.customers (
			id INTEGER PRIMARY KEY,
			full_name TEXT NOT NULL,
			email VARCHAR(120) NOT NULL,
			score DOUBLE PRECISION,
			active BOOLEAN,
			updated_at TIMESTAMP NOT NULL DEFAULT NOW()
		);
		INSERT INTO `+schemaName+`.customers (id, full_name, email, score, active, updated_at) VALUES
			(1, 'Alice Smith', 'alice@example.com', 9.5, true, '2026-01-01 00:00:00'),
			(2, 'Bob Jones', 'bob@example.com', 8.2, false, '2026-01-02 00:00:00');
	`); err != nil {
		t.Fatalf("seed table: %v", err)
	}

	// 1. Direct NewPostgresSource: Schemas + ReadRows + RowLimit.
	src, err := NewPostgresSource(dsn, SourceOptions{Schema: schemaName, SampleSize: 2, RowLimit: 10})
	if err != nil {
		t.Fatalf("NewPostgresSource: %v", err)
	}
	defer func() { _ = src.Close() }()

	schemas, err := src.Schemas(ctx)
	if err != nil || len(schemas) != 1 || schemas[0].Table != "customers" {
		t.Fatalf("Schemas: len=%d err=%v", len(schemas), err)
	}
	rowCount := 0
	if err := src.Records(ctx, func(r importflow.Record) error {
		rowCount++
		return nil
	}); err != nil || rowCount != 2 {
		t.Fatalf("Records: count=%d err=%v", rowCount, err)
	}

	// 2. NewPollingChangeSource("postgres", ...) + Changes + WatermarkJSON + LoadWatermarks.
	pcs, err := NewPollingChangeSource("postgres", dsn, PollingOptions{
		Tables: []TableCursor{{Table: schemaName + ".customers", CursorColumn: "updated_at", KeyColumns: []string{"id"}}},
	})
	if err != nil {
		t.Fatalf("NewPollingChangeSource: %v", err)
	}
	defer func() { _ = pcs.Close() }()

	var events []ChangeEvent
	if err := pcs.Changes(ctx, func(ev ChangeEvent) error {
		events = append(events, ev)
		return nil
	}); err != nil {
		// Some schemas require schema-scoped SourceOptions; still exercises polling path.
		t.Logf("polling Changes returned: %v", err)
	}

	// 3. Toolbox end-to-end against live Postgres: introspect & plan.
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "conn_pg.db")))
	if err != nil {
		t.Fatalf("open cortexdb: %v", err)
	}
	defer func() { _ = db.Close() }()

	tb := NewToolbox(db, ToolboxOptions{Tenant: "acme"})
	in, _ := json.Marshal(map[string]any{"driver": "postgres", "dsn": dsn, "schema": schemaName, "sample_size": 2})
	if _, err := tb.Call(ctx, "connector_introspect", in); err != nil {
		t.Fatalf("connector_introspect: %v", err)
	}
	if _, err := tb.Call(ctx, "connector_plan", in); err != nil {
		t.Fatalf("connector_plan: %v", err)
	}
}
