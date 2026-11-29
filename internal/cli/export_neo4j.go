package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	rpcv1 "github.com/liliang-cn/cortexdb/v2/pkg/rpc/v1"
)

// runExportNeo4j writes the entity graph for Neo4j: neo4j-admin import CSV by
// default, a cypher-shell script with --cypher. It reads the shared brain when
// CORTEXDB_REMOTE is set, as the other one-shot views do, and the local file
// otherwise. The files go to out-dir (default ./neo4j-export); the command
// that loads them is printed.
func runExportNeo4j(args []string) {
	outDir, format := "", "csv"
	for _, a := range args {
		switch a {
		case "--cypher":
			format = "cypher"
		default:
			if outDir == "" {
				outDir = a
			}
		}
	}
	if outDir == "" {
		outDir = "neo4j-export"
	}

	ctx := context.Background()
	var (
		res    *cortexdb.Neo4jExportResult
		err    error
		source string
	)
	opts := cortexdb.Neo4jExportOptions{Dir: outDir, Format: format}
	if addr, token, ok := remoteConfigured(); ok {
		source = "shared brain " + addr
		res, err = exportNeo4jRemote(ctx, addr, token, opts)
	} else {
		dbPath := os.Getenv("CORTEXDB_PATH")
		if dbPath == "" {
			dbPath = cortexdb.DefaultDBPath()
		}
		source = dbPath
		var db *cortexdb.DB
		db, err = openBrainDB(dbPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cortexdb: open %s: %v\n", dbPath, err)
			os.Exit(1)
		}
		res, err = db.ExportNeo4j(ctx, opts)
		_ = db.Close()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "cortexdb: neo4j export: %v\n", err)
		os.Exit(1)
	}

	fmt.Fprintf(os.Stderr, "cortexdb: read from %s\n", source)
	fmt.Fprintf(os.Stderr, "cortexdb: %d nodes, %d relationships\n", res.Nodes, res.Relationships)
	if res.SkippedRelationships > 0 {
		fmt.Fprintf(os.Stderr, "cortexdb: %d relationships left out: an end was written after the nodes were read\n", res.SkippedRelationships)
	}
	for _, f := range res.Files {
		fmt.Println(f)
	}
	fmt.Fprintf(os.Stderr, "cortexdb: load with: %s\n", res.ImportCommand)
}

// exportNeo4jRemote writes the export from graph_export_page pages read over
// gRPC, decoded with numbers kept as numbers.
func exportNeo4jRemote(ctx context.Context, addr, token string, opts cortexdb.Neo4jExportOptions) (*cortexdb.Neo4jExportResult, error) {
	conn, err := dialCortexDB(addr, token)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()
	client := rpcv1.NewToolsServiceClient(conn)
	pager := func(ctx context.Context, req cortexdb.GraphExportPageRequest) (*cortexdb.GraphExportPageResponse, error) {
		args, err := json.Marshal(req)
		if err != nil {
			return nil, err
		}
		callCtx, cancel := context.WithTimeout(ctx, remoteDialTimeout)
		defer cancel()
		resp, err := client.CallTool(callCtx, &rpcv1.CallToolRequest{Name: "graph_export_page", ArgsJson: string(args)})
		if err != nil {
			return nil, fmt.Errorf("graph_export_page on %s: %w (is the server new enough?)", addr, err)
		}
		page, err := cortexdb.DecodeGraphExportPage([]byte(resp.GetResultJson()))
		if err != nil {
			return nil, fmt.Errorf("decode graph_export_page from %s (%s): %w", addr, describeReply(resp.GetResultJson()), err)
		}
		return page, nil
	}
	return cortexdb.WriteNeo4jExport(ctx, pager, opts)
}
