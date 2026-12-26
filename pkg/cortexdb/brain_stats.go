package cortexdb

import (
	"context"
	"os"
	"runtime"
	"time"

	cortexdbroot "github.com/liliang-cn/cortexdb/v2"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// processStarted is when this process loaded the package, which is as close to
// its start as a library can see without asking the operating system.
var processStarted = time.Now()

// BrainStatsRequest takes no arguments.
type BrainStatsRequest struct{}

// BrainStats is the brain's size and the cost of keeping it open, read in the
// process that holds the store. Over gRPC that is the server, so a view of a
// shared brain reports the server's memory and not its own.
type BrainStats struct {
	// Optional deployment labels supplied by the serving process.
	Cluster       string            `json:"cluster,omitempty"`
	Node          string            `json:"node,omitempty"`
	Version       string            `json:"version"`
	Backend       string            `json:"backend"`
	StartedAt     time.Time         `json:"started_at"`
	UptimeSeconds float64           `json:"uptime_seconds"`
	CollectedAt   time.Time         `json:"collected_at"`
	Process       BrainProcessStats `json:"process"`
	Storage       BrainStorageStats `json:"storage"`
	// Records counts the rows of each store by kind: memories, documents,
	// chunks, nodes, edges, triples, sessions, collections. A kind whose table
	// this brain has not created yet is absent rather than zero.
	Records map[string]int64 `json:"records"`
	Vectors BrainVectorStats `json:"vectors"`
}

// BrainProcessStats is the Go runtime's own account of its memory.
type BrainProcessStats struct {
	// HeapAllocBytes is the live heap: what the objects still reachable hold.
	HeapAllocBytes uint64 `json:"heap_alloc_bytes"`
	// HeapInuseBytes is the heap spans in use, live objects and the free
	// space inside their spans.
	HeapInuseBytes uint64 `json:"heap_inuse_bytes"`
	// StackInuseBytes is the goroutine stacks.
	StackInuseBytes uint64 `json:"stack_inuse_bytes"`
	// SysBytes is everything the runtime has taken from the operating system,
	// released or not: the closest a pure-Go process gets to its footprint.
	SysBytes uint64 `json:"sys_bytes"`
	// HeapReleasedBytes is the part of SysBytes returned to the operating
	// system and not counted in the resident set.
	HeapReleasedBytes uint64  `json:"heap_released_bytes"`
	Goroutines        int     `json:"goroutines"`
	GCCycles          uint32  `json:"gc_cycles"`
	GCPauseSeconds    float64 `json:"gc_pause_seconds"`
	GOMAXPROCS        int     `json:"gomaxprocs"`
	GoVersion         string  `json:"go_version"`
}

// BrainStorageStats is the space the store takes. For SQLite the database
// file and its write-ahead log, with the page accounting inside the file; for
// PostgreSQL the database's size as the server reports it.
type BrainStorageStats struct {
	TotalBytes    int64 `json:"total_bytes"`
	FileBytes     int64 `json:"file_bytes,omitempty"`
	WALBytes      int64 `json:"wal_bytes,omitempty"`
	PageSize      int64 `json:"page_size,omitempty"`
	PageCount     int64 `json:"page_count,omitempty"`
	FreelistPages int64 `json:"freelist_pages,omitempty"`
}

// BrainVectorStats is how the store searches by vector.
type BrainVectorStats struct {
	Index        string `json:"index"`
	Dimensions   int    `json:"dimensions"`
	Quantization string `json:"quantization,omitempty"`
	Embedder     bool   `json:"embedder"`
}

// brainRecordTables maps each kind BrainStats.Records counts to its table.
var brainRecordTables = []struct{ kind, table string }{
	{"memories", "messages"},
	{"documents", "documents"},
	{"chunks", "embeddings"},
	{"nodes", "graph_nodes"},
	{"edges", "graph_edges"},
	{"triples", "kg_triples"},
	{"sessions", "sessions"},
	{"collections", "collections"},
}

// BrainStats reads the brain's size and the memory of the process holding it.
// It only reads, and a part it cannot read is left at zero or absent rather
// than failing the whole answer: a stats page that goes blank because one
// table is missing tells nobody anything.
func (db *DB) BrainStats(ctx context.Context) (*BrainStats, error) {
	now := time.Now()
	out := &BrainStats{
		Cluster: os.Getenv("CORTEXDB_CLUSTER_NAME"), Node: os.Getenv("CORTEXDB_NODE_NAME"),
		Version:       cortexdbroot.Version,
		Backend:       "sqlite",
		StartedAt:     processStarted.UTC(),
		UptimeSeconds: now.Sub(processStarted).Seconds(),
		CollectedAt:   now.UTC(),
		Process:       readProcessStats(),
		Records:       map[string]int64{},
	}
	postgres := db.Dialect().Kind() == sqldialect.Postgres
	if postgres {
		out.Backend = "postgres"
	}

	info := db.Info()
	out.Vectors = BrainVectorStats{Index: info.IndexType, Dimensions: info.Dimensions, Embedder: db.embedder != nil}
	if q := info.Quantization; q.Enabled {
		out.Vectors.Quantization = q.Type
	}

	handle := db.SQL()
	if postgres {
		var size int64
		if err := handle.QueryRowContext(ctx, `SELECT pg_database_size(current_database())`).Scan(&size); err == nil {
			out.Storage.TotalBytes = size
		}
	} else {
		out.Storage = readSQLiteStorage(ctx, db, info.Path)
	}

	for _, rt := range brainRecordTables {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var n int64
		// The table names are the constants above, never input.
		if err := handle.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+rt.table).Scan(&n); err == nil {
			out.Records[rt.kind] = n
		}
	}
	return out, nil
}

func readProcessStats() BrainProcessStats {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return BrainProcessStats{
		HeapAllocBytes:    m.HeapAlloc,
		HeapInuseBytes:    m.HeapInuse,
		StackInuseBytes:   m.StackInuse,
		SysBytes:          m.Sys,
		HeapReleasedBytes: m.HeapReleased,
		Goroutines:        runtime.NumGoroutine(),
		GCCycles:          m.NumGC,
		GCPauseSeconds:    float64(m.PauseTotalNs) / 1e9,
		GOMAXPROCS:        runtime.GOMAXPROCS(0),
		GoVersion:         runtime.Version(),
	}
}

func readSQLiteStorage(ctx context.Context, db *DB, path string) BrainStorageStats {
	var s BrainStorageStats
	handle := db.SQL()
	_ = handle.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&s.PageSize)
	_ = handle.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&s.PageCount)
	_ = handle.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&s.FreelistPages)
	if path != "" && path != ":memory:" {
		if fi, err := os.Stat(path); err == nil {
			s.FileBytes = fi.Size()
		}
		if fi, err := os.Stat(path + "-wal"); err == nil {
			s.WALBytes = fi.Size()
		}
	}
	if s.FileBytes == 0 {
		// An in-memory store, or a path that is a URI: the pages are the size.
		s.FileBytes = s.PageSize * s.PageCount
	}
	s.TotalBytes = s.FileBytes + s.WALBytes
	return s
}
