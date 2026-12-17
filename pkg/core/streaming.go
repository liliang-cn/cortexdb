package core

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
)

// StreamingResult represents a single result in streaming search
type StreamingResult struct {
	ScoredEmbedding
	Timestamp time.Time
	BatchID   int
}

// StreamingOptions configures streaming search behavior
type StreamingOptions struct {
	SearchOptions
	BatchSize        int                        // Number of vectors to process per batch
	MaxLatency       time.Duration              // Maximum time to wait before sending partial results
	EarlyTerminate   bool                       // Stop when enough good results are found
	QualityThreshold float64                    // Score threshold for early termination
	ProgressCallback func(processed, total int) // Optional progress reporting
}

// StreamSearch performs incremental vector search with results streaming
func (s *SQLiteStore) StreamSearch(ctx context.Context, query []float32, opts StreamingOptions) (<-chan StreamingResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return nil, wrapError("stream_search", ErrStoreClosed)
	}

	// Set defaults
	if opts.BatchSize <= 0 {
		opts.BatchSize = 100
	}
	if opts.MaxLatency <= 0 {
		opts.MaxLatency = 100 * time.Millisecond
	}

	// Create result channel
	resultChan := make(chan StreamingResult, opts.BatchSize)

	// Start streaming goroutine reading from SQLite in bounded keyset-paginated
	// batches so no SQLite cursor/connection is held open across channel sends or
	// ProgressCallback (preventing deadlocks under MaxOpenConns(1)).
	go func() {
		defer close(resultChan)

		// Only run a COUNT(*) query if ProgressCallback needs a denominator.
		totalCandidates := 0
		if opts.ProgressCallback != nil {
			totalCandidates = s.countSearchCandidates(ctx, opts.SearchOptions)
		}

		batchID := 0
		processed := 0
		batchResults := make([]StreamingResult, 0, opts.BatchSize)
		var latencyTimer *time.Timer
		defer func() {
			if latencyTimer != nil {
				latencyTimer.Stop()
			}
		}()

		flushBatch := func(n int) bool {
			if n <= 0 {
				return true
			}
			chunk := batchResults[:n]

			// Sort batch by score
			sort.Slice(chunk, func(j, k int) bool {
				return chunk[j].Score > chunk[k].Score
			})

			// Send results
			for _, result := range chunk {
				result.BatchID = batchID
				// Fast path: send without allocating or touching a timer when channel has room.
				select {
				case resultChan <- result:
				case <-ctx.Done():
					return false
				default:
					if latencyTimer == nil {
						latencyTimer = time.NewTimer(opts.MaxLatency)
					} else {
						latencyTimer.Reset(opts.MaxLatency)
					}
					select {
					case resultChan <- result:
						latencyTimer.Stop()
					case <-ctx.Done():
						return false
					case <-latencyTimer.C:
						// Skip if channel is full after max latency
						continue
					}
				}

				// Check early termination
				if opts.EarlyTerminate && result.Score >= opts.QualityThreshold {
					if opts.TopK > 0 && processed+n >= opts.TopK {
						return false // Found enough good results
					}
				}
			}

			processed += n

			// Report progress
			if opts.ProgressCallback != nil {
				total := totalCandidates
				if total < processed {
					total = processed
				}
				opts.ProgressCallback(processed, total)
			}

			batchID++
			remaining := copy(batchResults, batchResults[n:])
			batchResults = batchResults[:remaining]
			return true
		}

		pageLimit := opts.BatchSize
		var lastRowID int64

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			querySQL, args := s.buildStreamSearchPageQuery(opts.SearchOptions, lastRowID, pageLimit)
			rows, err := s.db.QueryContext(ctx, querySQL, args...)
			if err != nil {
				return
			}

			prevLastRowID := lastRowID
			rowCount := 0
			for rows.Next() {
				rowCount++
				rowID, candidate, err := s.scanStreamEmbedding(rows)
				if rowID > lastRowID {
					lastRowID = rowID
				}
				if err != nil {
					s.logger.Warn("failed to scan embedding during stream search", "error", err)
					continue
				}
				if !s.matchesFilter(candidate.Embedding, opts.Filter) {
					continue
				}

				candidate.Score = s.similarityFn(query, candidate.Vector)
				if opts.Threshold > 0 && candidate.Score < opts.Threshold {
					continue
				}
				batchResults = append(batchResults, StreamingResult{
					ScoredEmbedding: candidate,
					Timestamp:       time.Now(),
				})
			}

			iterErr := rows.Err()
			_ = rows.Close()
			if iterErr != nil {
				s.logger.Warn("error iterating rows during stream search", "error", iterErr)
				return
			}

			for len(batchResults) >= opts.BatchSize {
				if !flushBatch(opts.BatchSize) {
					return
				}
			}

			if rowCount < pageLimit || lastRowID == prevLastRowID {
				break
			}
		}

		if ctx.Err() == nil && len(batchResults) > 0 {
			flushBatch(len(batchResults))
		}
	}()

	return resultChan, nil
}

// buildStreamSearchPageQuery builds a keyset-paginated SQL query ordered by e.rowid.
func (s *SQLiteStore) buildStreamSearchPageQuery(opts SearchOptions, lastRowID int64, limit int) (string, []any) {
	querySQL := "SELECT e.rowid, e.id, e.collection_id, c.name as collection_name, e.vector, e.content, e.doc_id, e.metadata FROM embeddings e LEFT JOIN collections c ON e.collection_id = c.id"
	conditions := []string{"e.rowid > ?"}
	args := []any{lastRowID}

	if opts.Collection != "" {
		conditions = append(conditions, "e.collection_id = (SELECT id FROM collections WHERE name = ?)")
		args = append(args, opts.Collection)
	}
	if docID, ok := opts.Filter["doc_id"]; ok {
		conditions = append(conditions, "e.doc_id = ?")
		args = append(args, docID)
	}

	querySQL += " WHERE " + strings.Join(conditions, " AND ") + " ORDER BY e.rowid LIMIT ?"
	args = append(args, limit)
	return querySQL, args
}

// scanStreamEmbedding scans a keyset-paginated embedding row including its rowid.
func (s *SQLiteStore) scanStreamEmbedding(rows *sql.Rows) (int64, ScoredEmbedding, error) {
	var rowID int64
	var id, content string
	var docID, metadataJSON sql.NullString
	var collectionName sql.NullString
	var collectionID int
	var vectorBytes []byte

	if err := rows.Scan(&rowID, &id, &collectionID, &collectionName, &vectorBytes, &content, &docID, &metadataJSON); err != nil {
		// The columns are scanned in order, so rowID is set unless it is what
		// failed: the stream pages past the row instead of ending at it.
		return rowID, ScoredEmbedding{}, fmt.Errorf("failed to scan row: %w", err)
	}

	vector, err := encoding.DecodeVector(vectorBytes)
	if err != nil {
		return rowID, ScoredEmbedding{}, fmt.Errorf("failed to decode vector: %w", err)
	}

	metadata, err := encoding.DecodeMetadata(metadataJSON.String)
	if err != nil {
		metadata = nil
	}

	var collection string
	if collectionName.Valid {
		collection = collectionName.String
	}

	return rowID, ScoredEmbedding{
		Embedding: Embedding{
			ID:         id,
			Collection: collection,
			Vector:     vector,
			Content:    content,
			DocID:      docID.String,
			Metadata:   metadata,
		},
	}, nil
}

// countSearchCandidates counts rows matching SQL-level search filters for progress reporting.
func (s *SQLiteStore) countSearchCandidates(ctx context.Context, opts SearchOptions) int {
	querySQL := "SELECT COUNT(*) FROM embeddings e"
	var args []any
	var conditions []string
	if opts.Collection != "" {
		conditions = append(conditions, "e.collection_id = (SELECT id FROM collections WHERE name = ?)")
		args = append(args, opts.Collection)
	}
	if docID, ok := opts.Filter["doc_id"]; ok {
		conditions = append(conditions, "e.doc_id = ?")
		args = append(args, docID)
	}
	if len(conditions) > 0 {
		querySQL += " WHERE " + conditions[0]
		for i := 1; i < len(conditions); i++ {
			querySQL += " AND " + conditions[i]
		}
	}
	var count int
	if err := s.db.QueryRowContext(ctx, querySQL, args...).Scan(&count); err != nil {
		return 0
	}
	return count
}

// ParallelStreamSearch performs parallel streaming search across multiple queries
func (s *SQLiteStore) ParallelStreamSearch(ctx context.Context, queries [][]float32, opts StreamingOptions) ([]<-chan StreamingResult, error) {
	channels := make([]<-chan StreamingResult, len(queries))

	for i, query := range queries {
		ch, err := s.StreamSearch(ctx, query, opts)
		if err != nil {
			return nil, fmt.Errorf("failed to start stream for query %d: %w", i, err)
		}
		channels[i] = ch
	}

	return channels, nil
}

// MergeStreamResults merges multiple streaming result channels into one
func MergeStreamResults(ctx context.Context, channels ...<-chan StreamingResult) <-chan StreamingResult {
	out := make(chan StreamingResult)
	var wg sync.WaitGroup

	// Start a goroutine for each input channel
	for _, ch := range channels {
		wg.Add(1)
		go func(c <-chan StreamingResult) {
			defer wg.Done()
			for {
				select {
				case result, ok := <-c:
					if !ok {
						return
					}
					select {
					case out <- result:
					case <-ctx.Done():
						return
					}
				case <-ctx.Done():
					return
				}
			}
		}(ch)
	}

	// Close output channel when all inputs are done
	go func() {
		wg.Wait()
		close(out)
	}()

	return out
}

// CollectTopKFromStream collects top-k results from a streaming channel
func CollectTopKFromStream(ctx context.Context, stream <-chan StreamingResult, k int) ([]ScoredEmbedding, error) {
	// Use a heap to maintain top-k
	topK := make([]ScoredEmbedding, 0, k)
	seen := make(map[string]bool)

	for {
		select {
		case result, ok := <-stream:
			if !ok {
				// Stream closed, return what we have
				return topK, nil
			}

			// Skip duplicates
			if seen[result.ID] {
				continue
			}
			seen[result.ID] = true

			// Add to top-k
			if len(topK) < k {
				topK = append(topK, result.ScoredEmbedding)
				sort.Slice(topK, func(i, j int) bool {
					return topK[i].Score > topK[j].Score
				})
			} else if result.Score > topK[k-1].Score {
				topK[k-1] = result.ScoredEmbedding
				sort.Slice(topK, func(i, j int) bool {
					return topK[i].Score > topK[j].Score
				})
			}

			// Check if we have k results with good scores
			if len(topK) == k && topK[k-1].Score > 0.9 {
				// Drain remaining results
				go func() {
					for range stream {
					}
				}()
				return topK, nil
			}

		case <-ctx.Done():
			return topK, ctx.Err()
		}
	}
}

// IncrementalIndex allows adding vectors while searching continues
type IncrementalIndex struct {
	mu        sync.RWMutex
	store     *SQLiteStore
	updates   chan *Embedding
	closed    bool
	closeOnce sync.Once
}

// NewIncrementalIndex creates a new incremental index
func NewIncrementalIndex(store *SQLiteStore) *IncrementalIndex {
	idx := &IncrementalIndex{
		store:   store,
		updates: make(chan *Embedding, 100),
	}

	// Start background update processor
	go idx.processUpdates()

	return idx
}

// AddAsync adds a vector asynchronously
func (idx *IncrementalIndex) AddAsync(emb *Embedding) error {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	if idx.closed {
		return fmt.Errorf("index is closed")
	}

	select {
	case idx.updates <- emb:
		return nil
	default:
		return fmt.Errorf("update queue is full")
	}
}

// SearchWithUpdates performs search while considering ongoing updates
func (idx *IncrementalIndex) SearchWithUpdates(ctx context.Context, query []float32, opts SearchOptions) ([]ScoredEmbedding, error) {
	// Get current results
	results, err := idx.store.Search(ctx, query, opts)
	if err != nil {
		return nil, err
	}

	// Check pending updates
	idx.mu.RLock()
	pendingCount := len(idx.updates)
	idx.mu.RUnlock()

	if pendingCount > 0 {
		// Process some pending updates quickly
		processedCount := 0
		timeout := time.After(10 * time.Millisecond)

	ProcessLoop:
		for processedCount < pendingCount && processedCount < 10 {
			select {
			case emb := <-idx.updates:
				if emb != nil {
					score := idx.store.similarityFn(query, emb.Vector)
					if opts.TopK == 0 || len(results) < opts.TopK || score > results[len(results)-1].Score {
						// This update might affect results
						results = append(results, ScoredEmbedding{
							Embedding: *emb,
							Score:     score,
						})

						// Re-sort
						sort.Slice(results, func(i, j int) bool {
							return results[i].Score > results[j].Score
						})

						// Trim to TopK
						if opts.TopK > 0 && len(results) > opts.TopK {
							results = results[:opts.TopK]
						}
					}

					// Re-queue for background processing
					idx.updates <- emb
				}
				processedCount++

			case <-timeout:
				break ProcessLoop
			}
		}
	}

	return results, nil
}

// Close shuts down the incremental index
func (idx *IncrementalIndex) Close() {
	idx.closeOnce.Do(func() {
		idx.mu.Lock()
		idx.closed = true
		close(idx.updates)
		idx.mu.Unlock()
	})
}

// processUpdates handles background update processing
func (idx *IncrementalIndex) processUpdates() {
	batch := make([]*Embedding, 0, 100)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case emb, ok := <-idx.updates:
			if !ok {
				// Channel closed, flush remaining batch
				if len(batch) > 0 {
					_ = idx.store.UpsertBatch(context.Background(), batch)
				}
				return
			}

			batch = append(batch, emb)

			// Flush batch if full
			if len(batch) >= 100 {
				_ = idx.store.UpsertBatch(context.Background(), batch)
				batch = batch[:0]
			}

		case <-ticker.C:
			// Periodic flush
			if len(batch) > 0 {
				_ = idx.store.UpsertBatch(context.Background(), batch)
				batch = batch[:0]
			}
		}
	}
}
