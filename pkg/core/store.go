package core

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/index"

	_ "modernc.org/sqlite" // SQLite driver
)

// SQLiteStore implements the Store interface using SQLite as backend
type SQLiteStore struct {
	changesCounter int32      // Counter for tracking changes
	saveMu         sync.Mutex // Mutex for save operations
	// savedMutations is the index's mutation count when its snapshot was last
	// written or read; see snapshotStale.
	savedMutations atomic.Uint64
	saveTimer      *time.Timer // Timer for periodic saves
	db             *sql.DB
	config         Config
	mu             sync.RWMutex
	// syncTail is the last place reserved in the order of the index syncs
	// (ReserveIndexSync), closed when its sync is done. syncQueueMu guards it.
	syncQueueMu  sync.Mutex
	syncTail     chan struct{}
	closed       bool
	similarityFn SimilarityFunc
	hnswIndex    *index.HNSW     // HNSW index for fast search
	ivfIndex     *index.IVFIndex // IVF index for partitioned search
	// binaryIndex holds the sign codes for IndexTypeBinary (store_binary.go).
	// binaryMu guards the pointer, which the first insert may set; the index
	// locks its own content.
	binaryIndex    *index.BinaryIndex
	binaryMu       sync.Mutex
	quantizer      index.Quantizer   // Vector quantizer
	adapter        *DimensionAdapter // Dimension adaptation handler
	textSimilarity TextSimilarity    // Text similarity calculator
	logger         Logger            // Logger instance
	// Stops the periodic write-ahead-log checkpoint, and waits for it. See store_checkpoint.go for
	// why a store that never checkpoints eventually fills the disk it is on. The Once is what makes
	// two concurrent `Close` calls safe: closing an already-closed channel panics.
	checkpointStop chan struct{}
	checkpointDone chan struct{}
	checkpointOnce sync.Once
	// vectorCache holds decoded message vectors per session; see
	// chat_vector_cache.go.
	vectorCache messageVectorCache
}

// New creates a new SQLite vector store with the given configuration
func New(path string, vectorDim int) (*SQLiteStore, error) {
	config := DefaultConfig()
	config.Path = path
	config.VectorDim = vectorDim

	return NewWithConfig(config)
}

// NewWithConfig creates a new SQLite vector store with custom configuration
func NewWithConfig(config Config) (*SQLiteStore, error) {
	if config.Path == "" {
		return nil, wrapError("init", fmt.Errorf("database path cannot be empty"))
	}

	// Allow VectorDim = 0 for auto-detection
	if config.VectorDim < 0 {
		return nil, wrapError("init", fmt.Errorf("vector dimension must be non-negative"))
	}

	if config.SimilarityFn == nil {
		config.SimilarityFn = CosineSimilarity
	}

	// Use nop logger by default, can be replaced with SetLogger
	logger := NopLogger()
	if config.Logger != nil {
		logger = config.Logger
	}

	store := &SQLiteStore{
		config:       config,
		similarityFn: config.SimilarityFn,
		adapter:      NewDimensionAdapter(config.AutoDimAdapt),
		logger:       logger,
	}

	store.logger = logger.With("component", "store")

	return store, nil
}

// SetLogger sets the logger for the store
func (s *SQLiteStore) SetLogger(logger Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logger = logger.With("component", "store")
}

// SetAutoDimAdapt sets the dimension adaptation policy
func (s *SQLiteStore) SetAutoDimAdapt(policy AdaptPolicy) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.config.AutoDimAdapt = policy
}

// GetDB returns the underlying database connection
func (s *SQLiteStore) GetDB() *sql.DB {
	return s.db
}

// GetSimilarityFunc returns the similarity function
func (s *SQLiteStore) GetSimilarityFunc() SimilarityFunc {
	return s.similarityFn
}

// Config returns the current configuration of the store
func (s *SQLiteStore) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config
}

// Stats returns statistics about the store
func (s *SQLiteStore) Stats(ctx context.Context) (StoreStats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return StoreStats{}, wrapError("stats", ErrStoreClosed)
	}

	return s.statsLocked(ctx)
}

// statsLocked returns statistics about the store. Caller must hold s.mu.
func (s *SQLiteStore) statsLocked(ctx context.Context) (StoreStats, error) {
	return s.statsLockedWith(ctx, s.db)
}

// statsLockedWith returns statistics about the store using q (*sql.DB or *sql.Tx).
// Caller must hold s.mu.
func (s *SQLiteStore) statsLockedWith(ctx context.Context, q queryRower) (StoreStats, error) {
	var count int64
	err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM embeddings").Scan(&count)
	if err != nil {
		return StoreStats{}, wrapError("stats", fmt.Errorf("failed to get count: %w", err))
	}

	// Get database file size (approximate)
	var size int64
	err = q.QueryRowContext(ctx, "SELECT page_count * page_size as size FROM pragma_page_count(), pragma_page_size()").Scan(&size)
	if err != nil {
		size = 0 // Continue without size info
	}

	return StoreStats{
		Count:      count,
		Dimensions: s.config.VectorDim,
		Size:       size,
	}, nil
}
