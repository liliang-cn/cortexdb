package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// clearChunkVectorsCommand removes the vectors earlier releases copied to the
// chunks' graph nodes, or with --dry-run only counts them, and returns the
// exit code. Like graph cleanup it needs the database itself, so on a client
// of a shared brain it stops rather than clear the local file instead.
func clearChunkVectorsCommand(args []string, stdout, stderr io.Writer) int {
	if addr, _, ok := remoteConfigured(); ok {
		fmt.Fprintf(stderr, "cortexdb: graph clear-chunk-vectors needs the database: run it on the machine that serves %s\n", addr)
		return exitUsage
	}
	dbPath := os.Getenv("CORTEXDB_PATH")
	if dbPath == "" {
		dbPath = cortexdb.DefaultDBPath()
	}
	db, err := openBrainDB(dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "cortexdb: open %s: %v\n", dbPath, err)
		return 1
	}
	defer func() { _ = db.Close() }()

	report, err := db.ClearChunkNodeVectors(context.Background(), cortexdb.GraphMaintenanceOptions{DryRun: slices.Contains(args, "--dry-run")})
	if err != nil {
		fmt.Fprintf(stderr, "cortexdb: %v\n", err)
		return 1
	}
	if slices.Contains(args, "--json") {
		_ = json.NewEncoder(stdout).Encode(report)
		return 0
	}
	if report.DryRun {
		fmt.Fprintf(stdout, "%d chunk nodes carry a vector their chunk already has; nothing changed\n", report.Copies)
	} else {
		fmt.Fprintf(stdout, "cleared the vector of %d chunk nodes; their chunks keep their own\n", report.Cleared)
	}
	if report.Kept > 0 {
		fmt.Fprintf(stdout, "%d chunk nodes left as they are: their chunk has no vector of its own\n", report.Kept)
	}
	if report.Cleared > 0 {
		fmt.Fprintln(stdout, "the space is reused by new rows; run VACUUM (VACUUM FULL on PostgreSQL) to give it back to the disk")
	}
	return 0
}
