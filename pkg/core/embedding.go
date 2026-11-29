package core

import (
	"context"
	"time"
)

// Embedding represents a vector embedding with associated metadata
type Embedding struct {
	ID           string            `json:"id"`
	CollectionID int               `json:"collection_id,omitempty"`
	Collection   string            `json:"collection,omitempty"`
	Vector       []float32         `json:"vector"`
	Content      string            `json:"content"`
	DocID        string            `json:"docId,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
	ACL          []string          `json:"acl,omitempty"` // Allowed user IDs or groups
}

// ScoredEmbedding represents an embedding with similarity score
type ScoredEmbedding struct {
	Embedding
	Score float64 `json:"score"`
}

// SearchOptions defines options for vector search
type SearchOptions struct {
	Collection string            `json:"collection,omitempty"` // Collection name to search in
	TopK       int               `json:"topK"`
	Filter     map[string]string `json:"filter,omitempty"`
	Threshold  float64           `json:"threshold,omitempty"`
	QueryText  string            `json:"queryText,omitempty"`  // Optional query text for enhanced matching
	TextWeight float64           `json:"textWeight,omitempty"` // Weight for text similarity (0.0-1.0, default 0.3)
}

// StoreStats provides statistics about the vector store
type StoreStats struct {
	Count      int64 `json:"count"`
	Dimensions int   `json:"dimensions"`
	Size       int64 `json:"size"`
}

// DocumentInfo provides information about a document in the store
type DocumentInfo struct {
	DocID          string  `json:"docId"`
	EmbeddingCount int     `json:"embeddingCount"`
	FirstCreated   *string `json:"firstCreated,omitempty"`
	LastUpdated    *string `json:"lastUpdated,omitempty"`
}

// HNSWConfig represents configuration options for HNSW indexing
type HNSWConfig struct {
	Enabled        bool `json:"enabled"`
	M              int  `json:"m"`              // Maximum connections per node (default: 16)
	EfConstruction int  `json:"efConstruction"` // Candidates during construction (default: 64)
	EfSearch       int  `json:"efSearch"`       // Candidates during search (default: 50)
	NumWorkers     int  `json:"numWorkers"`     // Unused: a rebuild builds one connected graph on one goroutine (see rebuildHNSWIndex)
	Incremental    bool `json:"incremental"`    // Enable incremental indexing (default: true)
}

// DefaultHNSWConfig returns default HNSW configuration
func DefaultHNSWConfig() HNSWConfig {
	return HNSWConfig{
		Enabled:        false,
		M:              16,
		EfConstruction: 64,
		EfSearch:       50,
		NumWorkers:     4,    // Use 4 parallel workers
		Incremental:    true, // Enable incremental indexing
	}
}

// IVFConfig represents configuration options for IVF indexing
type IVFConfig struct {
	Enabled    bool `json:"enabled"`
	NCentroids int  `json:"nCentroids"` // Number of centroids (default: 100)
	NProbe     int  `json:"nProbe"`     // Number of clusters to search (default: 10)
}

// DefaultIVFConfig returns default IVF configuration
func DefaultIVFConfig() IVFConfig {
	return IVFConfig{
		Enabled:    false,
		NCentroids: 100,
		NProbe:     10,
	}
}

// TextSimilarityConfig represents configuration for text-based similarity
type TextSimilarityConfig struct {
	Enabled       bool    `json:"enabled"`       // Enable text similarity matching
	DefaultWeight float64 `json:"defaultWeight"` // Default weight for text similarity (0.0-1.0)
}

// DefaultTextSimilarityConfig returns default text similarity configuration
func DefaultTextSimilarityConfig() TextSimilarityConfig {
	return TextSimilarityConfig{
		Enabled:       true, // Enabled by default
		DefaultWeight: 0.3,  // 30% text similarity, 70% vector similarity
	}
}

// QuantizationConfig represents configuration for vector quantization
type QuantizationConfig struct {
	Enabled bool   `json:"enabled"` // Enable quantization
	Type    string `json:"type"`    // "scalar" (SQ8) or "binary" (BQ)
	NBits   int    `json:"nBits"`   // Bits per component (default 8 for SQ8)
}

// DefaultQuantizationConfig returns default quantization configuration
func DefaultQuantizationConfig() QuantizationConfig {
	return QuantizationConfig{
		Enabled: false,
		Type:    "scalar",
		NBits:   8,
	}
}

// AdaptPolicy defines how to handle vector dimension mismatches
type AdaptPolicy int

const (
	StrictMode   AdaptPolicy = iota // Error on dimension mismatch (default)
	SmartAdapt                      // Intelligent adaptation based on data distribution
	AutoTruncate                    // Always truncate to smaller dimension
	AutoPad                         // Always pad to larger dimension
	WarnOnly                        // Only warn, don't auto-adapt
)

// IndexType defines the type of index to use
type IndexType int

const (
	IndexTypeHNSW IndexType = iota
	IndexTypeIVF
	IndexTypeFlat
	// IndexTypeBinary keeps a 1-bit sign code per vector in memory (1/32 of
	// its float32 size), finds candidates by Hamming distance and rescores
	// them exactly with the stored vectors. See BinaryConfig.
	IndexTypeBinary
)

// BinaryConfig configures IndexTypeBinary.
//
// A search for k results takes the k × Oversample vectors whose codes are
// nearest the query's by Hamming distance and ranks those by exact
// similarity on their full vectors, which are read from the embeddings
// table — so the full vectors stay on disk and only the codes are resident.
// Oversample trades speed for recall: measured recall@10 against exact
// search on real 768-d text embeddings is 0.72–0.78 with no over-fetch and
// 0.98–1.00 at the default of 8.
//
// Binary codes suit dense model embeddings. Sparse non-negative vectors (the
// lexical hash vectors a store without an embedder writes) are the wrong
// input: their sign codes mostly encode how many terms a text has, and
// recall@10 stays under 0.4 whatever the oversample.
//
// On PostgreSQL the same option builds pgvector's own binary index — an HNSW
// index over binary_quantize(vector) with Hamming distance — and rescores
// with the vector column in the same query. pgvector quantizes at zero, so
// NoCentering is implied there.
type BinaryConfig struct {
	// Oversample is the shortlist multiplier; 0 means
	// index.DefaultBinaryOversample.
	Oversample int `json:"oversample,omitempty"`
	// NoCentering quantizes each coordinate at zero instead of at its mean
	// over the stored vectors. Centering costs nothing at search time and
	// helps when the embedding model's dimensions are offset from zero.
	NoCentering bool `json:"noCentering,omitempty"`
}

// Config represents configuration options for the vector store
type Config struct {
	Path           string               `json:"path"`                     // Database file path
	VectorDim      int                  `json:"vectorDim"`                // Expected vector dimension, 0 = auto-detect
	AutoDimAdapt   AdaptPolicy          `json:"autoDimAdapt"`             // How to handle dimension mismatches
	SimilarityFn   SimilarityFunc       `json:"-"`                        // Similarity function
	IndexType      IndexType            `json:"indexType"`                // Index type to use
	HNSW           HNSWConfig           `json:"hnsw,omitempty"`           // HNSW index configuration
	IVF            IVFConfig            `json:"ivf,omitempty"`            // IVF index configuration
	TextSimilarity TextSimilarityConfig `json:"textSimilarity,omitempty"` // Text similarity configuration
	Quantization   QuantizationConfig   `json:"quantization,omitempty"`   // Quantization configuration
	Binary         BinaryConfig         `json:"binary,omitempty"`         // IndexTypeBinary configuration
	Logger         Logger               `json:"-"`                        // Logger instance (defaults to nop logger)
	AutoSave       AutoSaveConfig       `json:"autoSave,omitempty"`       // Auto-save configuration
	Resources      ResourceConfig       `json:"resources,omitempty"`      // Memory and I/O limits; zero keeps the defaults
}

// ResourceConfig bounds what a store holds in memory and how much it writes,
// for small devices: a Raspberry Pi, an industrial gateway, a router-class
// ARM board. The zero value is the desktop/server behaviour.
type ResourceConfig struct {
	// CacheSizeKiB is SQLite's page cache per connection (default 2000).
	// Every pooled connection has its own, so the total is this times
	// MaxOpenConns at worst.
	CacheSizeKiB int `json:"cacheSizeKiB,omitempty"`
	// MmapSizeMiB maps this much of the database file instead of reading it
	// through the page cache (default 0, off). Pages read through a mapping
	// cost the kernel's page cache, which it can reclaim, rather than the
	// process's heap.
	MmapSizeMiB int `json:"mmapSizeMiB,omitempty"`
	// TempStoreFile keeps SQLite's temporary b-trees and statement journals
	// in files rather than memory, so a large sort or a long transaction
	// cannot grow the heap without bound.
	TempStoreFile bool `json:"tempStoreFile,omitempty"`
	// MaxOpenConns caps the connection pool (default 25).
	MaxOpenConns int `json:"maxOpenConns,omitempty"`
	// WALAutoCheckpointPages is SQLite's wal_autocheckpoint: the commit that
	// takes the write-ahead log past this many pages folds the log into the
	// database and syncs the file, inside the write (default 0: SQLite's own
	// 1000 pages, 4 MB). A negative value turns that off and leaves the
	// folding to the store's periodic checkpoint and to Close; the log then
	// holds everything written in between, and a power cut can lose the
	// commits made since the last checkpoint rather than the last 4 MB.
	// SQLite reads the threshold as a 32-bit number: a larger one is written
	// as 2147483647. A write of many megabytes passes the default threshold
	// at each commit; where a sync reaches the disk, as on Linux, that can be
	// most of the write.
	WALAutoCheckpointPages int `json:"walAutoCheckpointPages,omitempty"`
}

// AutoSaveConfig defines configuration for automatic index snapshot saving
type AutoSaveConfig struct {
	Enabled     bool          `json:"enabled"`     // Enable auto-save (default: true)
	Interval    time.Duration `json:"interval"`    // Save interval (default: 5 minutes)
	SaveOnClose bool          `json:"saveOnClose"` // Save on database close (default: true)
	MinChanges  int           `json:"minChanges"`  // Minimum changes before saving (default: 100)
}

// DefaultConfig returns a default configuration
func DefaultConfig() Config {
	return Config{
		VectorDim:      0,                             // Auto-detect dimension
		AutoDimAdapt:   StrictMode,                    // Strict by default
		SimilarityFn:   CosineSimilarity,              // Cosine similarity
		IndexType:      IndexTypeHNSW,                 // Default to HNSW
		HNSW:           DefaultHNSWConfig(),           // HNSW configuration
		IVF:            DefaultIVFConfig(),            // IVF configuration
		TextSimilarity: DefaultTextSimilarityConfig(), // Text similarity configuration
		Quantization:   DefaultQuantizationConfig(),   // Quantization configuration
		AutoSave:       DefaultAutoSaveConfig(),       // Auto-save configuration
	}
}

// DefaultAutoSaveConfig returns default auto-save configuration
func DefaultAutoSaveConfig() AutoSaveConfig {
	return AutoSaveConfig{
		Enabled:     true,
		Interval:    5 * time.Minute,
		SaveOnClose: true,
		MinChanges:  100,
	}
}

// Store defines the core interface for vector storage operations.
// It provides a high-level API for managing embeddings, documents, chat history, and collections.
//
// Everything here is implemented by both backends, and that is the point of it
// being here. BatchRangeSearch, SearchWithFacets, Aggregate and VectorAggregate
// used to sit on *SQLiteStore alone and outside this interface, which made them
// unreachable from anything holding a Store — pkg/cortexdb.DB holds one — and
// made any code that did reach for them break the moment the store behind it
// was PostgreSQL. A capability that only one backend has does not belong on the
// type both are addressed through.
type Store interface {
	// Init initializes the store, creates necessary tables, and builds/loads indexes.
	// It must be called before any other operation.
	Init(ctx context.Context) error

	// Upsert inserts or updates a single embedding.
	// If the vector dimension doesn't match the store's dimension, it applies the adaptation policy.
	Upsert(ctx context.Context, emb *Embedding) error

	// UpsertBatch inserts or updates multiple embeddings in a single database transaction.
	// This is significantly faster than calling Upsert multiple times.
	UpsertBatch(ctx context.Context, embs []*Embedding) error

	// Search performs a vector similarity search.
	// It uses the configured index (HNSW or IVF) if available, otherwise falls back to linear search.
	Search(ctx context.Context, query []float32, opts SearchOptions) ([]ScoredEmbedding, error)

	// RangeSearch finds all vectors within a specified distance (radius) from
	// the query: everything above a bar rather than a fixed K, which is the
	// answer a threshold decision needs. Score is the similarity, descending,
	// like Search; radius is a distance in this store's metric; TopK 0 means
	// every match.
	RangeSearch(ctx context.Context, query []float32, radius float32, opts SearchOptions) ([]ScoredEmbedding, error)

	// BatchRangeSearch answers several range queries in one pass, keeping each
	// result list with the query that produced it, by index.
	BatchRangeSearch(ctx context.Context, queries [][]float32, radius float32, opts SearchOptions) ([][]ScoredEmbedding, error)

	// SearchWithFacets filters a vector search by metadata facets and can
	// return the facet counts beside the hits.
	SearchWithFacets(ctx context.Context, query []float32, opts FacetedSearchOptions) ([]ScoredEmbedding, []FacetResult, error)

	// Aggregate counts, sums, averages and groups over a metadata field.
	Aggregate(ctx context.Context, req AggregationRequest) (*AggregationResponse, error)

	// VectorAggregate reduces the vectors themselves — centroid, geometric
	// median, or the medoid, which unlike the other two is a row that exists.
	VectorAggregate(ctx context.Context, req VectorAggregateRequest) (*VectorAggregateResponse, error)

	// Delete removes an embedding by its unique ID.
	Delete(ctx context.Context, id string) error

	// DeleteByDocID removes all embeddings associated with a specific document ID.
	DeleteByDocID(ctx context.Context, docID string) error

	// DeleteBatch removes multiple embeddings by their IDs in a single operation.
	DeleteBatch(ctx context.Context, ids []string) error

	// DeleteByFilter removes embeddings matching the given metadata filter criteria.
	DeleteByFilter(ctx context.Context, filter *MetadataFilter) error

	// Close closes the store, releases database connections, and persists memory indexes.
	Close() error

	// Stats returns global statistics about the vector store (count, dimensions, size).
	Stats(ctx context.Context) (StoreStats, error)

	// CreateCollection creates a new named collection for multi-tenant isolation.
	CreateCollection(ctx context.Context, name string, dimensions int) (*Collection, error)
	// GetCollection retrieves collection information by name.
	GetCollection(ctx context.Context, name string) (*Collection, error)
	// ListCollections lists all available collections.
	ListCollections(ctx context.Context) ([]*Collection, error)
	// DeleteCollection deletes a collection and all its associated data.
	DeleteCollection(ctx context.Context, name string) error
	// GetCollectionStats returns statistics for a specific collection.
	GetCollectionStats(ctx context.Context, name string) (*CollectionStats, error)

	// TrainIndex learns cluster centroids for IVF indexes from existing data.
	TrainIndex(ctx context.Context, numCentroids int) error
	// TrainQuantizer learns value ranges for scalar quantization from existing data.
	TrainQuantizer(ctx context.Context) error

	// CreateDocument creates a document record for source tracking and versioning.
	CreateDocument(ctx context.Context, doc *Document) error
	// GetDocument retrieves a document record by its ID.
	GetDocument(ctx context.Context, id string) (*Document, error)
	// UpdateDocument replaces a document record that already exists.
	//
	// Both backends had it and the interface did not, which is the gap
	// parity_aggregate_test.go is about: a caller holding the store as an
	// interface — which cortexdb.DB does — could create a document and delete
	// one but never write over one, so replacing a record meant delete then
	// create, with a window where it is neither.
	UpdateDocument(ctx context.Context, doc *Document) error
	// DeleteDocument deletes a document and all its linked embeddings (cascading).
	DeleteDocument(ctx context.Context, id string) error
	// ListDocumentsWithFilter lists documents matching specific criteria like author.
	ListDocumentsWithFilter(ctx context.Context, author string, limit int) ([]*Document, error)

	// CreateSession starts a new conversation thread for chat memory.
	CreateSession(ctx context.Context, session *Session) error
	// GetSession retrieves a chat session by its ID.
	GetSession(ctx context.Context, id string) (*Session, error)
	// AddMessage appends a new message (user or assistant) to a session.
	AddMessage(ctx context.Context, msg *Message) error
	// GetSessionHistory returns the chronological message history for a session.
	GetSessionHistory(ctx context.Context, sessionID string, limit int) ([]*Message, error)
	// SearchChatHistory performs semantic search over previous messages in a session.
	SearchChatHistory(ctx context.Context, queryVec []float32, sessionID string, limit int) ([]*Message, error)

	// SearchWithACL performs vector search while enforcing access control rules.
	SearchWithACL(ctx context.Context, query []float32, acl []string, opts SearchOptions) ([]ScoredEmbedding, error)
	// HybridSearch combines vector similarity with FTS5 keyword matching using RRF fusion.
	HybridSearch(ctx context.Context, vectorQuery []float32, textQuery string, opts HybridSearchOptions) ([]ScoredEmbedding, error)
	// SearchWithAdvancedFilter performs vector search with complex boolean and range metadata filters.
	SearchWithAdvancedFilter(ctx context.Context, query []float32, opts AdvancedSearchOptions) ([]ScoredEmbedding, error)
}
