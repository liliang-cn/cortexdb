package core

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"slices"
	"sync/atomic"
	"time"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
	"github.com/liliang-cn/cortexdb/v2/pkg/index"
	"github.com/liliang-cn/cortexdb/v2/pkg/quantization"
)

// initHNSWIndex initializes the HNSW index if enabled in configuration
func (s *SQLiteStore) initHNSWIndex(ctx context.Context) error {
	if !s.config.HNSW.Enabled {
		return nil
	}

	// A quantized index needs its dimension before the first vector goes in.
	// Reopening a store whose caller left the dimension to auto-detection
	// would otherwise build the index from float32 vectors, the very memory
	// quantization was turned on to save.
	if s.config.Quantization.Enabled && s.config.VectorDim == 0 {
		if dim := s.storedVectorDim(ctx); dim > 0 {
			s.config.VectorDim = dim
		}
	}

	// Initialize Quantizer if enabled
	s.initQuantizer(ctx)

	// Create HNSW index with appropriate distance function
	// Since we can't compare functions directly, we'll use cosine distance as default
	// which works well for most similarity functions
	distFunc := index.CosineDistance

	s.hnswIndex = index.NewHNSW(
		s.config.HNSW.M,
		s.config.HNSW.EfConstruction,
		distFunc,
	)

	// Set quantizer to HNSW index if available
	if s.quantizer != nil {
		s.hnswIndex.SetQuantizer(s.quantizer)
	}

	// Try to load from snapshot first
	loaded, err := s.loadIndexSnapshot(ctx, "HNSW")
	if err != nil {
		s.logger.Warn("failed to load HNSW snapshot, rebuilding", "error", err)
	}

	if loaded {
		s.logger.Info("HNSW index loaded from snapshot")
		res, err := s.reconcileLoadedIndex(ctx, loadedIndex{
			kind:       "HNSW",
			live:       s.hnswIndex.LiveNodeDims(),
			tombstones: s.hnswIndex.Tombstones(),
			upsert:     s.hnswIndex.Upsert,
			remove:     s.hnswIndex.Delete,
		})
		if err != nil {
			s.logger.Warn("failed to reconcile HNSW snapshot, rebuilding", "error", err)
			res.unusable = err.Error()
		}
		s.reportReconcile("HNSW", res)
		if res.unusable == "" {
			return nil
		}
		// Start over from an empty graph. When the snapshot held vectors from
		// another model, clear and retrain the quantizer on the current rows
		// rather than reusing the old model's quantization bounds.
		s.hnswIndex = index.NewHNSW(s.config.HNSW.M, s.config.HNSW.EfConstruction, distFunc)
		s.savedMutations.Store(0)
		if res.otherVectors && s.config.Quantization.Enabled {
			s.quantizer = nil
			s.initQuantizer(ctx)
			if s.quantizer != nil {
				if err := s.TrainQuantizer(ctx); err != nil {
					s.logger.Warn("failed to retrain quantizer", "error", err)
				}
			}
		}
		if s.quantizer != nil {
			s.hnswIndex.SetQuantizer(s.quantizer)
		}
		return s.rebuildHNSWIndex(ctx)
	}

	// If quantization enabled but not loaded from snapshot, we need to train it before rebuilding
	if s.quantizer != nil && !loaded {
		if err := s.TrainQuantizer(ctx); err != nil {
			s.logger.Warn("failed to train quantizer", "error", err)
		}
	}

	// Load existing vectors into HNSW index
	return s.rebuildHNSWIndex(ctx)
}

func (s *SQLiteStore) initQuantizer(ctx context.Context) {
	if !s.config.Quantization.Enabled {
		return
	}
	if s.config.VectorDim == 0 {
		if dim := s.storedVectorDim(ctx); dim > 0 {
			s.config.VectorDim = dim
		}
	}
	if s.config.VectorDim <= 0 {
		return
	}
	if s.config.Quantization.Type == "binary" {
		s.quantizer = quantization.NewBinaryQuantizer(s.config.VectorDim)
		return
	}
	sq, err := quantization.NewScalarQuantizer(s.config.VectorDim, s.config.Quantization.NBits)
	if err != nil {
		s.logger.Warn("failed to create scalar quantizer", "error", err)
	} else {
		s.quantizer = sq
	}
}

// storedVectorDim is the dimension of a vector already stored, or 0.
func (s *SQLiteStore) storedVectorDim(ctx context.Context) int {
	var vectorBytes []byte
	if err := s.db.QueryRowContext(ctx, "SELECT vector FROM embeddings LIMIT 1").Scan(&vectorBytes); err != nil {
		return 0
	}
	vec, err := encoding.DecodeVector(vectorBytes)
	if err != nil {
		return 0
	}
	return len(vec)
}

// rebuildHNSWIndex rebuilds the HNSW index from the stored vectors.
//
// It streams: rows are inserted a chunk at a time as they arrive, so one
// chunk of float32 vectors is alive at once rather than a decoded copy of
// every stored vector beside the index being built. And it builds one graph
// on one goroutine. It used to split the vectors among four workers, build
// a graph from each and merge them, which left four graphs that hardly
// linked to each other: on 20,000 clustered 768-d vectors recall@10 was 0.24,
// against 0.73 for the same vectors inserted one after another.
func (s *SQLiteStore) rebuildHNSWIndex(ctx context.Context) error {
	if s.hnswIndex == nil {
		return nil
	}
	s.logger.Info("rebuilding HNSW index from database")

	// One graph holds one dimension, and the first vector inserted used to
	// decide which: on a table that still held a few early 64-d rows beside
	// hundreds of 768-d ones, rows in rowid order made it 64 and refused the
	// rest. The dimension most rows have is the one worth indexing.
	if s.hnswIndex.Dim == 0 {
		if dims, _, err := s.tableVectorDims(ctx); err == nil {
			s.hnswIndex.Dim = majorityDim(dims)
			if len(dims) > 1 {
				s.notice("stored vectors have more than one dimension; the HNSW index holds one",
					"indexed_dim", s.hnswIndex.Dim, "rows_by_dim", dims)
			}
		}
	}

	rows, err := s.db.QueryContext(ctx, "SELECT id, vector FROM embeddings")
	if err != nil {
		return fmt.Errorf("failed to query existing vectors: %w", err)
	}
	defer func() { _ = rows.Close() }()

	const chunk = 256
	batch := make([]struct {
		ID     string
		Vector []float32
	}, 0, chunk)
	inserted, refused := 0, 0
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := s.hnswIndex.InsertBatch(batch); err != nil {
			for _, v := range batch {
				if err := s.hnswIndex.Insert(v.ID, v.Vector); err != nil {
					s.logger.Debug("failed to insert vector", "id", v.ID, "error", err)
					refused++
				}
			}
		}
		inserted += len(batch)
		clear(batch)
		batch = batch[:0]
	}
	for rows.Next() {
		var id string
		var vectorBytes []byte
		if err := rows.Scan(&id, &vectorBytes); err != nil {
			s.logger.Warn("failed to scan row during HNSW rebuild", "error", err)
			continue
		}
		vec, err := encoding.DecodeVector(vectorBytes)
		if err != nil {
			s.logger.Warn("failed to decode vector during HNSW rebuild", "id", id, "error", err)
			continue
		}
		batch = append(batch, struct {
			ID     string
			Vector []float32
		}{ID: id, Vector: vec})
		if len(batch) == chunk {
			flush()
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("error iterating rows: %w", err)
	}
	flush()
	inserted -= refused
	if refused > 0 {
		s.notice("HNSW index rebuilt", "inserted", inserted, "refused", refused)
	} else {
		s.logger.Info("HNSW index rebuild complete", "inserted", inserted)
	}
	return nil
}

// initIVFIndex initializes the IVF index if enabled
func (s *SQLiteStore) initIVFIndex(ctx context.Context) error {
	if s.config.IndexType != IndexTypeIVF {
		return nil
	}

	if s.config.VectorDim <= 0 {
		return nil // Cannot initialize without dimension
	}

	// Default to 100 centroids if not specified
	nCentroids := s.config.IVF.NCentroids
	if nCentroids <= 0 {
		nCentroids = 100
	}

	s.ivfIndex = index.NewIVFIndex(s.config.VectorDim, nCentroids)

	// Set probe count
	if s.config.IVF.NProbe > 0 {
		s.ivfIndex.SetNProbe(s.config.IVF.NProbe)
	}

	// Try to load from snapshot
	loaded, err := s.loadIndexSnapshot(ctx, "IVF")
	if err != nil {
		s.logger.Warn("failed to load IVF snapshot", "error", err)
	}

	if loaded {
		s.logger.Info("IVF index loaded from snapshot")
		ivf := s.ivfIndex
		ivfVecs := make(map[string][]float32, len(ivf.IDs))
		for i, id := range ivf.IDs {
			if i < len(ivf.Vectors) {
				ivfVecs[id] = ivf.Vectors[i]
			}
		}
		res, err := s.reconcileLoadedIndex(ctx, loadedIndex{
			kind:   "IVF",
			live:   ivf.IDDims(),
			upsert: ivf.Add, // Add replaces an id it already holds
			remove: ivf.Delete,
			matches: func(id string, vec []float32) bool {
				return slices.Equal(ivfVecs[id], vec)
			},
		})
		if err != nil {
			s.logger.Warn("failed to reconcile IVF snapshot, retraining", "error", err)
			res.unusable = err.Error()
		}
		s.reportReconcile("IVF", res)
		if res.unusable == "" {
			return nil
		}
		s.savedMutations.Store(0)
		if err := s.trainIVFLocked(ctx, nCentroids); err != nil {
			// An untrained index is searched linearly: slower, never wrong.
			s.logger.Warn("failed to retrain IVF index", "error", err)
			s.ivfIndex = index.NewIVFIndex(s.config.VectorDim, nCentroids)
			if s.config.IVF.NProbe > 0 {
				s.ivfIndex.SetNProbe(s.config.IVF.NProbe)
			}
		}
		return nil
	}

	s.logger.Info("IVF index initialized (not trained yet)", "nCentroids", nCentroids)

	// Note: IVF index requires training.
	// We don't automatically train here because we might not have enough data.
	// User should call TrainIndex() explicitly or we could implement auto-training later.

	return nil
}

// TrainIndex trains the index with existing data
func (s *SQLiteStore) TrainIndex(ctx context.Context, numCentroids int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return wrapError("train_index", ErrStoreClosed)
	}
	return s.trainIVFLocked(ctx, numCentroids)
}

// trainIVFLocked is TrainIndex for a caller that holds s.mu.
func (s *SQLiteStore) trainIVFLocked(ctx context.Context, numCentroids int) error {
	// Ensure we are in IVF mode
	if s.config.IndexType != IndexTypeIVF {
		return wrapError("train_index", fmt.Errorf("index type is not IVF"))
	}

	// Use config value if numCentroids is 0
	if numCentroids <= 0 {
		numCentroids = s.config.IVF.NCentroids
		if numCentroids <= 0 {
			numCentroids = 100
		}
	}

	if s.ivfIndex == nil {
		if s.config.VectorDim <= 0 {
			return wrapError("train_index", fmt.Errorf("vector dimension not set"))
		}
		s.ivfIndex = index.NewIVFIndex(s.config.VectorDim, numCentroids)
	} else {
		// Re-initialize to change number of centroids if needed, or just retrain
		if s.ivfIndex.NCentroids != numCentroids {
			s.ivfIndex = index.NewIVFIndex(s.config.VectorDim, numCentroids)
		} else {
			s.ivfIndex.Clear() // Clear existing data to re-train
		}
	}

	s.logger.Info("training IVF index", "nCentroids", numCentroids)

	// Fetch all vectors for training
	rows, err := s.db.QueryContext(ctx, "SELECT id, vector FROM embeddings")
	if err != nil {
		return wrapError("train_index", fmt.Errorf("failed to fetch vectors: %w", err))
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			s.logger.Warn("failed to close rows during IVF training", "error", closeErr)
		}
	}()

	var ids []string
	var vectors [][]float32

	for rows.Next() {
		var id string
		var vectorBytes []byte
		if err := rows.Scan(&id, &vectorBytes); err != nil {
			s.logger.Warn("failed to scan row during IVF training", "error", err)
			continue
		}
		vec, err := encoding.DecodeVector(vectorBytes)
		if err != nil {
			s.logger.Warn("failed to decode vector during IVF training", "id", id, "error", err)
			continue
		}
		ids = append(ids, id)
		vectors = append(vectors, vec)
	}

	if len(vectors) == 0 {
		return wrapError("train_index", fmt.Errorf("no vectors found for training"))
	}

	// Train the index
	if err := s.ivfIndex.Train(vectors); err != nil {
		return wrapError("train_index", err)
	}

	s.logger.Info("IVF index training complete", "vectors", len(vectors))

	// Add all vectors to the index
	var errorCount int
	for i, vec := range vectors {
		if err := s.ivfIndex.Add(ids[i], vec); err != nil {
			s.logger.Warn("failed to add vector to IVF index", "id", ids[i], "error", err)
			errorCount++
		}
	}

	if errorCount > 0 {
		s.logger.Warn("some vectors failed to add to IVF index", "count", errorCount)
	}

	return nil
}

// TrainQuantizer trains the quantizer on existing vectors
func (s *SQLiteStore) TrainQuantizer(ctx context.Context) error {
	if s.quantizer == nil {
		return nil
	}

	s.logger.Info("training quantizer")

	// Sample up to 1000 vectors for training
	rows, err := s.db.QueryContext(ctx, "SELECT vector FROM embeddings LIMIT 1000")
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			s.logger.Warn("failed to close rows during quantizer training", "error", closeErr)
		}
	}()

	var trainingVectors [][]float32
	for rows.Next() {
		var vectorBytes []byte
		if err := rows.Scan(&vectorBytes); err != nil {
			continue
		}
		vec, err := encoding.DecodeVector(vectorBytes)
		if err == nil {
			trainingVectors = append(trainingVectors, vec)
		}
	}

	if len(trainingVectors) == 0 {
		return fmt.Errorf("no vectors available for quantizer training")
	}

	if sq, ok := s.quantizer.(*quantization.ScalarQuantizer); ok {
		if err := sq.Train(trainingVectors); err != nil {
			return err
		}
		s.logger.Info("scalar quantizer trained", "vectors", len(trainingVectors))
	} else if bq, ok := s.quantizer.(*quantization.BinaryQuantizer); ok {
		if err := bq.Train(trainingVectors); err != nil {
			return err
		}
		s.logger.Info("binary quantizer trained", "vectors", len(trainingVectors))
	}

	return nil
}

// indexMutations is the persisted indexes' combined change count.
func (s *SQLiteStore) indexMutations() uint64 {
	var n uint64
	if s.hnswIndex != nil {
		n += s.hnswIndex.Mutations()
	}
	if s.ivfIndex != nil {
		n += s.ivfIndex.Mutations()
	}
	return n
}

// snapshotChanges is how many changes the index has had since its snapshot
// was last written or read. A snapshot is the whole index serialized into one
// blob, so rewriting it when nothing changed is a full copy of the index in
// memory and a full write to disk for nothing — on an SD card, wear.
func (s *SQLiteStore) snapshotChanges() uint64 {
	return s.indexMutations() - s.savedMutations.Load()
}

// saveIndexSnapshot saves the current index to the database, when it has
// changed since the snapshot already there.
func (s *SQLiteStore) saveIndexSnapshot(ctx context.Context) error {
	if s.snapshotChanges() == 0 {
		return nil
	}
	// Read before serializing: a change made while the snapshot is written
	// leaves it stale, and the next save picks it up.
	version := s.indexMutations()
	var indexType string
	var encode func(io.Writer) error
	var also func(*sql.Tx) error

	if s.config.IndexType == IndexTypeHNSW && s.hnswIndex != nil {
		indexType, encode = "HNSW", s.hnswIndex.Save
		also = func(tx *sql.Tx) error { return s.writeQuantizerRow(ctx, tx) }
	} else if s.config.IndexType == IndexTypeIVF && s.ivfIndex != nil && s.ivfIndex.Trained {
		indexType, encode = "IVF", s.ivfIndex.Save
	} else {
		return nil // No index to save
	}

	if err := s.writeSnapshotChunks(ctx, indexType, encode, also); err != nil {
		return fmt.Errorf("failed to save %s index snapshot: %w", indexType, err)
	}

	s.logger.Info("index snapshot saved", "type", indexType)
	s.savedMutations.Store(version)

	return nil
}

// writeQuantizerRow keeps the QUANTIZER row with the HNSW snapshot written in
// tx: the quantizer that wrote its codes, or no row when it holds floats, so
// that a quantizer left from an earlier snapshot is never read as this one's.
func (s *SQLiteStore) writeQuantizerRow(ctx context.Context, tx *sql.Tx) error {
	saver, ok := s.quantizer.(interface{ Save(io.Writer) error })
	if !ok {
		_, err := tx.ExecContext(ctx, "DELETE FROM index_snapshots WHERE type = ?", "QUANTIZER")
		return err
	}
	var buf bytes.Buffer
	err := saver.Save(&buf)
	if err == nil {
		_, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO index_snapshots (type, data, created_at) VALUES (?, ?, CURRENT_TIMESTAMP)", "QUANTIZER", buf.Bytes())
	}
	return err
}

// loadIndexSnapshot tries to load the index from the database
func (s *SQLiteStore) loadIndexSnapshot(ctx context.Context, indexType string) (bool, error) {
	// Codes in an HNSW snapshot are read by the quantizer that wrote them.
	// A store reopened without quantization, or with another kind, cannot
	// read them: the index is rebuilt from the table instead. IVF keeps no
	// codes, so the quantizer saved beside an earlier HNSW index is not its.
	var qData []byte
	if indexType == "HNSW" {
		err := s.db.QueryRowContext(ctx, "SELECT data FROM index_snapshots WHERE type = ?", "QUANTIZER").Scan(&qData)
		if err == nil {
			if !s.loadQuantizer(qData) {
				s.logger.Info("HNSW snapshot was quantized differently, rebuilding")
				return false, nil
			}
			if s.hnswIndex != nil {
				s.hnswIndex.SetQuantizer(s.quantizer)
			}
		}
	}

	// An HNSW snapshot written without quantization holds float32 vectors.
	// Loading it into a store that has a quantizer would keep them all, so the
	// index is rebuilt instead, as codes. A configuration that makes no
	// quantizer (scalar with no valid bits) loads it.
	if indexType == "HNSW" && s.quantizer != nil && qData == nil {
		s.logger.Info("HNSW snapshot is not quantized, rebuilding")
		return false, nil
	}

	buf, closeSnapshot, found, err := s.openSnapshot(ctx, indexType)
	if err != nil {
		return false, fmt.Errorf("failed to query index snapshot: %w", err)
	}
	if !found {
		return false, nil
	}
	defer closeSnapshot()

	if indexType == "HNSW" && s.hnswIndex != nil {
		if err := s.hnswIndex.Load(buf); err != nil {
			return false, fmt.Errorf("failed to deserialize HNSW index: %w", err)
		}
		s.savedMutations.Store(s.indexMutations())
		return true, nil
	} else if indexType == "IVF" && s.ivfIndex != nil {
		if err := s.ivfIndex.Load(buf); err != nil {
			return false, fmt.Errorf("failed to deserialize IVF index: %w", err)
		}
		s.savedMutations.Store(s.indexMutations())
		return true, nil
	}

	return false, nil
}

// startAutoSave starts the periodic auto-save timer
func (s *SQLiteStore) startAutoSave() {
	interval := s.config.AutoSave.Interval
	if interval <= 0 {
		interval = 5 * time.Minute // Default 5 minutes
	}

	s.saveTimer = time.AfterFunc(interval, func() {
		s.autoSaveLoop()
	})
	s.logger.Info("auto-save started", "interval", interval)
}

// autoSaveLoop runs the periodic save loop
func (s *SQLiteStore) autoSaveLoop() {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()

	if closed {
		return
	}

	// Save only once enough has changed; Close saves whatever is left.
	minChanges := uint64(max(s.config.AutoSave.MinChanges, 1))
	if s.snapshotChanges() >= minChanges {
		ctx, cancel := context.WithTimeout(context.Background(), snapshotWriteTimeout)
		if err := s.saveIndexSnapshot(ctx); err != nil {
			s.logger.Warn("auto-save failed", "error", err)
		} else {
			s.logger.Debug("auto-save completed")
		}
		cancel()
	}

	// Schedule next save
	s.saveMu.Lock()
	if s.saveTimer != nil {
		s.saveTimer.Stop()
	}
	interval := s.config.AutoSave.Interval
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	s.saveTimer = time.AfterFunc(interval, func() {
		s.autoSaveLoop()
	})
	s.saveMu.Unlock()
}

// IncrementChanges increments the change counter for auto-save tracking
func (s *SQLiteStore) IncrementChanges() {
	if s.config.AutoSave.Enabled {
		atomic.AddInt32(&s.changesCounter, 1)
	}
}

// loadQuantizer restores the quantizer saved with an HNSW snapshot, and
// reports whether its kind and, for scalar quantization, its bits per
// component are the ones the configuration asks for. The dimension is the
// stored vectors' and is not compared.
func (s *SQLiteStore) loadQuantizer(data []byte) bool {
	q := s.config.Quantization
	if !q.Enabled {
		return false
	}
	if q.Type == "binary" {
		var bq quantization.BinaryQuantizer
		if bq.Load(bytes.NewReader(data)) != nil {
			return false
		}
		s.quantizer = &bq
		s.logger.Info("binary quantizer loaded from snapshot")
		return true
	}
	var sq quantization.ScalarQuantizer
	if sq.Load(bytes.NewReader(data)) != nil || sq.NBits != q.NBits {
		return false
	}
	s.quantizer = &sq
	s.logger.Info("scalar quantizer loaded from snapshot")
	return true
}
