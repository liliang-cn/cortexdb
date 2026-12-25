// Package cortexdb provides a lightweight SQLite-based vector database for Go AI projects
package cortexdb

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// DB represents a SQLite vector database instance
type DB struct {
	// store is an interface, not *core.SQLiteStore, which is what lets a brain
	// live on PostgreSQL. BrainStore names the surface DB actually reaches for
	// — Store plus documents, sessions, the raw handle and the dimension
	// bookkeeping — so a backend either satisfies it at compile time or is
	// refused by name at Open.
	store core.BrainStore
	// dialect is the SQL this store speaks, for the sibling packages that
	// build their own queries against SQL().
	dialect sqldialect.Dialect
	// keepCredentials stores saved text as given; see RedactCredentials.
	keepCredentials  bool
	graph            *graph.GraphStore
	embedder         Embedder                            // Optional embedder for text operations
	openEmbedder     func(name string) (Embedder, error) // WithEmbedderResolver
	embedderName     string                              // the brain's own record of it, empty for one the caller gave
	reranker         Reranker                            // Optional cross-encoder reranker for retrieval
	queryTransformer QueryTransformer                    // Optional pre-retrieval query rewriter (rewrite + HyDE)
	// querySources are external retrieval lanes, registered by name. They
	// name candidates; this brain still owns the content. See query_source.go.
	querySources             map[string]QuerySource
	KnowledgeMemoryReflector KnowledgeMemoryReflector
	conflictJudgeMu          sync.RWMutex
	conflictJudge            MemoryConflictJudge
	// Guards one-time creation of the ontology v2 table. A mutex plus a flag
	// rather than sync.Once, because Once latches on panic-free completion
	// even when the work failed: a single cancelled context would otherwise
	// disable ontology storage for the rest of this DB's lifetime.
	ontologySchemaMu    sync.Mutex
	ontologySchemaReady bool
	// Guards one-time creation of the action audit table, latching on success
	// only for the same reason as above.
	actionAuditMu    sync.Mutex
	actionAuditReady bool
	// PageRank cache: schema creation latches on success like the two above;
	// pageRankRefreshMu serialises the check-then-recompute so two callers
	// finding the cache stale at once run the iteration once.
	pageRankMu          sync.Mutex
	pageRankSchemaReady bool
	pageRankRefreshMu   sync.Mutex
	// find_nodes name index (graph_node_names.go): schema creation latches
	// on success like the above; the mutex also serialises folding the
	// nodes written since the last call into the index.
	nodeFoldMu    sync.Mutex
	nodeFoldReady bool
	// chunkStats is the keyword floor's document frequencies, kept until
	// the chunks change; see lexical_rarity_cache.go.
	chunkStats chunkStatsCache
	// memoryStats is the keyword floor's document frequencies per memory
	// bucket, kept until messages change; see lexical_memory_stats.go.
	memoryStats memoryStatsCache
	// cjkBigrams guards the contentless FTS5 CJK 2-gram indexes for messages
	// and chunks; see lexical_cjk_index.go.
	cjkBigrams cjkBigramRuntime
	// graphAnswers is graph_schema, graph_property_values and
	// graph_statistics, kept until the graph changes; see
	// graph_answer_cache.go.
	graphAnswers graphAnswerCache
	// lexicalAliases caches the graph-derived entity alias index keyed by
	// graphAnswerState (in-memory pointer, avoiding JSON marshal/unmarshal);
	// see lexical_graph_aliases.go.
	lexicalAliases lexicalAliasCache
	// changes is the change feed and inference maintainer; see changes.go.
	changes changeRuntime
	// execution is the execution-graph recorder's state; see execution.go.
	execution executionRuntime
	// workflow is the workflow store's schema latch (workflow_store.go).
	workflow workflowRuntime
	// heal watches the embedder and embeds memories saved while it was down;
	// see memory_vector_heal.go.
	heal vectorHealRuntime
	// memoryFloor is the cosine below which a semantic memory hit is dropped;
	// see WithMemorySemanticFloor.
	memoryFloor float64
	// reviewGate, when set, leaves proposed and rejected rows out of search
	// and recall; see WithReviewGate in review.go.
	reviewGate bool
	// media derives the text of images, audio and video for ingest_media;
	// see media.go.
	media mediaRuntime
	// mediaTable is media_vectors, made on first use (media_vectors.go).
	mediaTable mediaTable
	// memoryKeywordFloor, knowledgeVectorFloor and knowledgeKeywordFloor are
	// the minimum a keyword memory hit's coverage, a knowledge chunk's cosine
	// and a knowledge chunk's coverage must reach; see relevance_floors.go.
	memoryKeywordFloor    float64
	knowledgeVectorFloor  float64
	knowledgeKeywordFloor float64
	// memorySearches shares one run among identical concurrent memory
	// searches; see memory_search_coalesce.go.
	memorySearches memorySearchFlights
	// recallLog, when set, records every recall; see recall_log.go.
	recallLog *recallLogRuntime
	// entityProfilesKept is set when the entity profile tables exist (#253).
	entityProfilesKept bool
	// observeTxQuery, when set, sees every statement txQuery and querierQuery
	// run. Tests set it to read the plans of the statements a real delete
	// makes.
	observeTxQuery func(query string, args []any)
}

// Config represents database configuration
type Config struct {
	Path         string              // Database file path
	Dimensions   int                 // Vector dimensions (0 for auto-detect)
	SimilarityFn core.SimilarityFunc // Similarity function (default: cosine)
	IndexType    core.IndexType      // Index type (HNSW, IVF, Flat)

	// Quantization keeps the HNSW index as compact codes instead of float32
	// vectors: scalar (SQ8) is a quarter of the memory. The stored vectors
	// are untouched; only the in-memory index is compressed.
	Quantization core.QuantizationConfig
	// Binary tunes IndexTypeBinary: Oversample is how many Hamming
	// candidates are rescored per result wanted (default 8). Raise it for
	// tightly clustered vectors; see index.DefaultBinaryOversample.
	Binary core.BinaryConfig
	// Resources bounds memory and writes for small devices; see
	// EmbeddedConfig. The zero value keeps the defaults.
	Resources core.ResourceConfig
	// SnapshotInterval saves the vector index snapshot this often, when it
	// has changed (0: only at Close). A device that loses power without
	// closing otherwise rebuilds its index from every stored vector on the
	// next boot.
	SnapshotInterval time.Duration
}

// DefaultConfig returns default configuration
func DefaultConfig(path string) Config {
	return Config{
		Path:         path,
		Dimensions:   0, // Auto-detect
		SimilarityFn: core.CosineSimilarity,
		IndexType:    core.IndexTypeHNSW, // Default to HNSW
	}
}

// EmbeddedConfig returns a configuration for small devices: a Raspberry Pi,
// an industrial gateway, a router-class ARM board — Linux with an MMU and a
// few hundred megabytes of memory.
//
//   - The HNSW index is held as SQ8 codes, a quarter of float32.
//   - SQLite keeps a 1 MiB page cache on each of at most 4 connections, maps
//     up to 64 MiB of the file rather than copying it into the heap, and puts
//     temporary b-trees in files.
//   - The index snapshot is saved every 10 minutes when it has changed, so a
//     power cut costs at most that much rebuilding.
//
// Without an embedder none of the vector settings matter: retrieval is
// lexical, and the SQLite limits are what bound memory.
func EmbeddedConfig(path string) Config {
	c := DefaultConfig(path)
	c.Quantization = core.QuantizationConfig{Enabled: true, Type: "scalar", NBits: 8}
	c.Resources = core.ResourceConfig{
		CacheSizeKiB:  1024,
		MmapSizeMiB:   64,
		TempStoreFile: true,
		MaxOpenConns:  4,
	}
	c.SnapshotInterval = 10 * time.Minute
	return c
}

// DefaultDBPath returns the default database path for the CortexDB tools and
// plugin: a single global store at ~/.cortexdb/cortexdb.db, so every session on
// a machine shares one memory/knowledge brain instead of a separate per-project
// file. Multiple processes may open this file concurrently — SQLite runs in WAL
// mode, so concurrent readers plus a serialized writer are safe on local disk.
//
// If the user home directory cannot be resolved, it falls back to a relative
// .cortexdb/cortexdb.db in the current directory. Callers should still honor an
// explicit CORTEXDB_PATH override before using this default.
func DefaultDBPath() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return filepath.Join(".cortexdb", "cortexdb.db")
	}
	return filepath.Join(home, ".cortexdb", "cortexdb.db")
}

// Option is a functional option for configuring the DB.
type Option func(*DB)

// WithEmbedder configures the DB with an embedder for text operations.
// When set, you can use InsertText, SearchText and other text-based methods.
func WithEmbedder(e Embedder) Option {
	return func(db *DB) {
		db.embedder = e
	}
}

// WithReranker configures the DB with a cross-encoder reranker. When set, the
// retrieval path (SearchKnowledge, GraphRAG, hybrid) uses the reranker's
// query-document relevance scores as the base relevance signal before the
// built-in MMR diversity/dedup pass — upgrading the default lexical-overlap
// rerank to a semantic cross-encoder. Optional: without it, the dependency-free
// heuristic rerank is used unchanged.
func WithReranker(r Reranker) Option {
	return func(db *DB) {
		db.reranker = r
	}
}

// WithQueryTransformer configures the DB with a pre-retrieval query transformer.
// When set, SearchKnowledge rewrites the raw query before retrieval: the
// transformer's AlternateQueries and Keywords are fused into the plan (multi-query
// recall), and when an embedder is present its HypotheticalDocument drives the
// semantic query vector (HyDE) instead of the literal question. Optional and
// best-effort: without one — or if the transformer errors — retrieval runs on the
// raw query unchanged, and the no-embedder lexical path is unaffected.
func WithQueryTransformer(t QueryTransformer) Option {
	return func(db *DB) {
		db.queryTransformer = t
	}
}

// WithKnowledgeMemoryReflector configures the DB with a pluggable reflection/consolidation engine.
// This lets callers keep CortexDB as the persistent KnowledgeMemory substrate while delegating
// higher-order summarization and synthesis to an external reasoning component.
func WithKnowledgeMemoryReflector(r KnowledgeMemoryReflector) Option {
	return func(db *DB) {
		db.KnowledgeMemoryReflector = r
	}
}

// Open opens or creates a vector database.
// Additional options can be passed to configure the database, such as WithEmbedder.
func Open(config Config, opts ...Option) (*DB, error) {
	hnswConfig := core.DefaultHNSWConfig()
	if config.IndexType == core.IndexTypeHNSW {
		hnswConfig.Enabled = true
	}

	ivfConfig := core.DefaultIVFConfig()
	if config.IndexType == core.IndexTypeIVF {
		ivfConfig.Enabled = true
	}

	coreConfig := core.Config{
		Path:           config.Path,
		VectorDim:      config.Dimensions,
		SimilarityFn:   config.SimilarityFn,
		AutoDimAdapt:   core.SmartAdapt,
		IndexType:      config.IndexType,
		HNSW:           hnswConfig,
		IVF:            ivfConfig,
		TextSimilarity: core.DefaultTextSimilarityConfig(),
		Quantization:   config.Quantization,
		Binary:         config.Binary,
		Resources:      config.Resources,
	}
	if config.SnapshotInterval > 0 {
		coreConfig.AutoSave = core.AutoSaveConfig{Enabled: true, Interval: config.SnapshotInterval, SaveOnClose: true, MinChanges: 1}
	}

	// The DSN decides the backend: a bare path is the SQLite file it has
	// always been, a postgres:// URL is PostgreSQL + pgvector.
	dsn := config.Path
	kind := sqldialect.KindForDSN(dsn)
	store, err := core.OpenBrainStore(dsn, coreConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create store: %w", err)
	}

	// Initialize the database
	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		return nil, fmt.Errorf("failed to initialize store: %w", err)
	}

	// Create graph store. The graph schema is created eagerly here, not
	// lazily by the first write: read-only tools (find_nodes,
	// object_set_resolve, expand_graph, recall's graph branch, ...) query
	// graph_nodes/graph_edges directly, and on a fresh database they would
	// otherwise fail with "no such table" instead of returning an empty
	// result. Open already issues DDL via store.Init, so this adds no new
	// write requirement, and InitGraphSchema is idempotent and cached.
	// Built from the handle and the dialect rather than from a concrete
	// SQLite store, for the same reason: the graph runs on either database.
	graphStore := graph.NewGraphStoreOn(store.GetDB(), sqldialect.For(kind), store)
	if err := graphStore.InitGraphSchema(ctx); err != nil {
		return nil, fmt.Errorf("failed to initialize graph schema: %w", err)
	}

	db := &DB{
		store:   store,
		graph:   graphStore,
		dialect: sqldialect.For(kind),

		memoryKeywordFloor:    DefaultMemoryKeywordFloor,
		knowledgeVectorFloor:  -1, // not set; see setSemanticFloors
		knowledgeKeywordFloor: DefaultKnowledgeKeywordFloor,
	}

	// Apply options
	for _, opt := range opts {
		opt(db)
	}
	db.useRecordedEmbedder(ctx)
	db.setSemanticFloors()
	if db.embedder != nil {
		db.embedder = timedEmbedder{watchedEmbedder{Embedder: db.guarded(newCachedEmbedder(db.embedder)), heal: &db.heal}}
	}

	// The recall log's tables are made here, before any search runs, rather
	// than by the first recall: made then, the schema change met searches
	// already prepared on the FTS tables over other connections, which failed
	// with SQLITE_SCHEMA (#244). A brain that cannot write them now (opened
	// read-only) keeps making them on first use, as before.
	if db.recallLogOn() {
		if err := db.ensureRecallLog(ctx); err != nil {
			slog.Warn("cortexdb: recall log tables not created at open", "err", err)
		}
	}

	// Entity profiles' tables, made here for the same reason. A brain that
	// cannot write them serves profiles built on read and not kept.
	if err := db.ensureEntityProfileTables(ctx); err != nil {
		slog.Warn("cortexdb: entity profile tables not created at open", "err", err)
	} else {
		db.entityProfilesKept = true
	}
	if err := db.startChangeRuntime(ctx); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("failed to start change feed: %w", err)
	}
	db.startVectorHealer()

	return db, nil
}

// Vector returns the core vector store interface
func (db *DB) Vector() core.Store {
	return db.store
}

// Graph returns the graph store interface
func (db *DB) Graph() *graph.GraphStore {
	return db.graph
}

// SQL returns the underlying *sql.DB handle. It is intended for sibling
// workflow packages that need to manage their own tables on the same SQLite
// file (e.g. pkg/agentmem). Callers must not close the returned handle.
func (db *DB) SQL() *sql.DB {
	return db.store.GetDB()
}

// Dialect names the SQL this DB speaks, for the sibling packages that build
// their own queries against SQL().
//
// Decided by the DSN at Open. Queries written against it were already correct
// when this always answered SQLite, which is the point of having had the seam
// before there was anything on the other side of it.
func (db *DB) Dialect() sqldialect.Dialect {
	if db == nil || db.dialect == nil {
		return sqldialect.For(sqldialect.SQLite)
	}
	return db.dialect
}

// DBInfo provides information about the database instance
type DBInfo struct {
	Path           string                    `json:"path"`
	Dimensions     int                       `json:"dimensions"`
	IndexType      string                    `json:"indexType"`
	SimilarityFn   string                    `json:"similarityFn"`
	Embedder       string                    `json:"embedder,omitempty"`
	HNSW           core.HNSWConfig           `json:"hnsw,omitempty"`
	IVF            core.IVFConfig            `json:"ivf,omitempty"`
	TextSimilarity core.TextSimilarityConfig `json:"textSimilarity,omitempty"`
	Quantization   core.QuantizationConfig   `json:"quantization,omitempty"`
}

// Info returns information about the database configuration.
// It includes the database path, vector dimensions, index type,
// and other non-sensitive configuration parameters.
func (db *DB) Info() DBInfo {
	config := db.store.Config()

	info := DBInfo{
		Path:           config.Path,
		Dimensions:     config.VectorDim,
		HNSW:           config.HNSW,
		IVF:            config.IVF,
		TextSimilarity: config.TextSimilarity,
		Quantization:   config.Quantization,
	}

	// Map IndexType to string
	switch config.IndexType {
	case core.IndexTypeHNSW:
		info.IndexType = "HNSW"
	case core.IndexTypeIVF:
		info.IndexType = "IVF"
	case core.IndexTypeFlat:
		info.IndexType = "Flat"
	case core.IndexTypeBinary:
		info.IndexType = "Binary"
	default:
		info.IndexType = "Unknown"
	}

	// Map SimilarityFn to string
	// Predefined names from the core package
	info.SimilarityFn = "custom"
	// Heuristic comparison - we check for the most common ones
	// Function pointers can be compared in Go if we assign them to variables
	// However, we are getting it from the config, so we can't directly check against the var address easily across packages
	// but we'll try a common-sense approach or just report based on the fact we know what we used in DefaultConfig.

	// Since we can't easily compare functions in Go, we'll keep it simple.
	info.SimilarityFn = "cosine"

	if db.embedder != nil {
		info.Embedder = fmt.Sprintf("%T", unwrapEmbedder(db.embedder))
	}

	return info
}

// Close closes the database
func (db *DB) Close() error {
	db.stopVectorHealer()
	db.stopChangeRuntime()
	return db.store.Close()
}
