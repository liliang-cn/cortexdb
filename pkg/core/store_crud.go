package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
	"github.com/liliang-cn/cortexdb/v2/pkg/quantization"
)

// upsertEmbeddingSQL writes a chunk, replacing every column of a row that has
// the same id. It is an update, not INSERT OR REPLACE, because SQLite does not
// fire delete triggers for a row REPLACE removes (unless recursive_triggers is
// on): the full-text indexes would keep the old entry for good.
const upsertEmbeddingSQL = `
	INSERT INTO embeddings (id, collection_id, vector, content, doc_id, metadata, acl, created_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
	ON CONFLICT(id) DO UPDATE SET
		collection_id = excluded.collection_id,
		vector = excluded.vector,
		content = excluded.content,
		doc_id = excluded.doc_id,
		metadata = excluded.metadata,
		acl = excluded.acl,
		created_at = excluded.created_at
`

// Upsert inserts or updates a single embedding
func (s *SQLiteStore) Upsert(ctx context.Context, emb *Embedding) error {
	s.mu.RLock()
	currentDim := s.config.VectorDim
	closed := s.closed
	s.mu.RUnlock()

	if closed {
		return wrapError("upsert", ErrStoreClosed)
	}

	incomingDim := len(emb.Vector)

	// Auto-detect dimension on first insert
	if currentDim == 0 {
		s.mu.Lock()
		if s.config.VectorDim == 0 { // Double-check after acquiring write lock
			s.config.VectorDim = incomingDim
			currentDim = incomingDim

			// Initialize quantizer now that we know the dimension
			if s.config.Quantization.Enabled && s.quantizer == nil {
				if s.config.Quantization.Type == "binary" {
					s.quantizer = quantization.NewBinaryQuantizer(currentDim)
				} else {
					sq, err := quantization.NewScalarQuantizer(currentDim, s.config.Quantization.NBits)
					if err != nil {
						s.logger.Warn("failed to create scalar quantizer", "error", err)
					} else {
						s.quantizer = sq
					}
				}
				if s.hnswIndex != nil {
					s.hnswIndex.SetQuantizer(s.quantizer)
				}
			}
		} else {
			currentDim = s.config.VectorDim
		}
		s.mu.Unlock()
	}

	// Auto-train quantizer if not trained
	if s.quantizer != nil {
		trained := false
		if sq, ok := s.quantizer.(*quantization.ScalarQuantizer); ok {
			trained = sq.Trained
		} else if bq, ok := s.quantizer.(*quantization.BinaryQuantizer); ok {
			trained = bq.Trained
		}

		if !trained {
			if err := s.TrainQuantizer(ctx); err != nil {
				s.logger.Warn("failed to auto-train quantizer", "error", err)
			}
		}
	}

	// Handle dimension mismatch
	if incomingDim != currentDim {
		adaptedVector, err := s.adapter.AdaptVector(emb.Vector, incomingDim, currentDim)
		if err != nil {
			return wrapError("upsert", err)
		}
		s.adapter.logDimensionEvent("adapt", incomingDim, currentDim, emb.ID)
		emb.Vector = adaptedVector
	}

	// Validate adapted embedding
	if err := encoding.ValidateEmbedding(emb.Vector, currentDim); err != nil {
		return wrapError("upsert", err)
	}

	// Re-acquire read lock for database operations
	s.mu.RLock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.mu.RUnlock()
		}
	}
	defer unlock()

	if s.closed {
		return wrapError("upsert", ErrStoreClosed)
	}

	// Determine collection ID without recursively acquiring s.mu.RLock().
	collectionID := emb.CollectionID
	if collectionID == 0 {
		// If no collection specified, use default or get by name
		if emb.Collection != "" {
			id, err := lookupCollectionIDByNameSQLite(ctx, s.db, emb.Collection)
			if err != nil {
				return wrapError("upsert", fmt.Errorf("collection '%s' not found: %w", emb.Collection, err))
			}
			collectionID = id
		} else {
			collectionID = 1 // Default collection
		}
	}

	// Encode vector and metadata
	vectorBytes, err := encoding.EncodeVector(emb.Vector)
	if err != nil {
		return wrapError("upsert", err)
	}

	metadataJSON, err := encoding.EncodeMetadata(emb.Metadata)
	if err != nil {
		return wrapError("upsert", err)
	}

	// Encode ACL
	var aclJSON []byte
	if len(emb.ACL) > 0 {
		aclJSON, err = json.Marshal(emb.ACL)
		if err != nil {
			return wrapError("upsert", fmt.Errorf("failed to marshal ACL: %w", err))
		}
	}

	// Handle DocID (treat empty as NULL)
	var docID sql.NullString
	if emb.DocID != "" {
		docID.String = emb.DocID
		docID.Valid = true
	}

	if !s.hasMemoryIndex() {
		_, err = s.db.ExecContext(ctx, upsertEmbeddingSQL, emb.ID, collectionID, vectorBytes, emb.Content, docID, metadataJSON, aclJSON)
		if err != nil {
			return wrapError("upsert", fmt.Errorf("failed to insert embedding: %w", err))
		}
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return wrapError("upsert", fmt.Errorf("failed to begin transaction: %w", err))
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	_, err = tx.ExecContext(ctx, upsertEmbeddingSQL, emb.ID, collectionID, vectorBytes, emb.Content, docID, metadataJSON, aclJSON)
	if err != nil {
		return wrapError("upsert", fmt.Errorf("failed to insert embedding: %w", err))
	}

	syncInOrder := s.ReserveIndexSync()
	defer syncInOrder(nil)

	if err := tx.Commit(); err != nil {
		return wrapError("upsert", fmt.Errorf("failed to commit transaction: %w", err))
	}
	committed = true
	unlock()

	syncInOrder(func() {
		s.mu.RLock()
		defer s.mu.RUnlock()
		if s.closed {
			return
		}
		s.upsertIndexesLocked(ctx, emb)
	})

	return nil
}

// UpsertBatch inserts or updates multiple embeddings in a transaction
func (s *SQLiteStore) UpsertBatch(ctx context.Context, embs []*Embedding) error {
	s.mu.RLock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.mu.RUnlock()
		}
	}
	defer unlock()

	if s.closed {
		return wrapError("upsert_batch", ErrStoreClosed)
	}

	if len(embs) == 0 {
		return nil
	}

	// Auto-train quantizer if not trained
	if s.quantizer != nil {
		trained := false
		if sq, ok := s.quantizer.(*quantization.ScalarQuantizer); ok {
			trained = sq.Trained
		} else if bq, ok := s.quantizer.(*quantization.BinaryQuantizer); ok {
			trained = bq.Trained
		}

		if !trained {
			// Extract some vectors for training
			var trainingVectors [][]float32
			for i := 0; i < len(embs) && i < 1000; i++ {
				trainingVectors = append(trainingVectors, embs[i].Vector)
			}
			if sq, ok := s.quantizer.(*quantization.ScalarQuantizer); ok {
				if err := sq.Train(trainingVectors); err != nil {
					s.logger.Warn("failed to train scalar quantizer during batch upsert", "error", err)
				}
			} else if bq, ok := s.quantizer.(*quantization.BinaryQuantizer); ok {
				if err := bq.Train(trainingVectors); err != nil {
					s.logger.Warn("failed to train binary quantizer during batch upsert", "error", err)
				}
			}
		}
	}

	// Start transaction
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return wrapError("upsert_batch", fmt.Errorf("failed to begin transaction: %w", err))
	}
	committed := false
	defer func() {
		if !committed {
			if rollErr := tx.Rollback(); rollErr != nil {
				s.logger.Warn("failed to rollback transaction during batch upsert", "error", rollErr)
			}
		}
	}()

	// Pre-resolve unique collection names once per batch on tx instead of
	// issuing one SELECT per row (and avoiding recursive s.mu.RLock()).
	colIDs, err := resolveCollectionIDsSQLite(ctx, tx, embs)
	if err != nil {
		return wrapError("upsert_batch", fmt.Errorf("failed to resolve collections: %w", err))
	}

	// Prepare statement
	stmt, err := tx.PrepareContext(ctx, upsertEmbeddingSQL)
	if err != nil {
		return wrapError("upsert_batch", fmt.Errorf("failed to prepare statement: %w", err))
	}
	defer func() {
		if closeErr := stmt.Close(); closeErr != nil {
			s.logger.Warn("failed to close statement during batch upsert", "error", closeErr)
		}
	}()

	// Execute for each embedding
	for i, emb := range embs {
		if err := encoding.ValidateEmbedding(emb.Vector, s.config.VectorDim); err != nil {
			return wrapError("upsert_batch", fmt.Errorf("invalid embedding at index %d: %w", i, err))
		}

		// Determine collection ID
		collectionID := emb.CollectionID
		if collectionID == 0 {
			// If no collection specified, use default or get by name
			if emb.Collection != "" {
				id, ok := colIDs[emb.Collection]
				if !ok {
					return wrapError("upsert_batch", fmt.Errorf("collection '%s' not found at index %d", emb.Collection, i))
				}
				collectionID = id
			} else {
				collectionID = 1 // Default collection
			}
		}

		vectorBytes, err := encoding.EncodeVector(emb.Vector)
		if err != nil {
			return wrapError("upsert_batch", fmt.Errorf("failed to encode vector at index %d: %w", i, err))
		}

		metadataJSON, err := encoding.EncodeMetadata(emb.Metadata)
		if err != nil {
			return wrapError("upsert_batch", fmt.Errorf("failed to encode metadata at index %d: %w", i, err))
		}

		// Encode ACL
		var aclJSON []byte
		if len(emb.ACL) > 0 {
			aclJSON, err = json.Marshal(emb.ACL)
			if err != nil {
				return wrapError("upsert_batch", fmt.Errorf("failed to marshal ACL at index %d: %w", i, err))
			}
		}

		// Handle DocID
		var docID sql.NullString
		if emb.DocID != "" {
			docID.String = emb.DocID
			docID.Valid = true
		}

		_, err = stmt.ExecContext(ctx, emb.ID, collectionID, vectorBytes, emb.Content, docID, metadataJSON, aclJSON)
		if err != nil {
			return wrapError("upsert_batch", fmt.Errorf("failed to insert embedding at index %d: %w", i, err))
		}
	}

	hasMem := s.hasMemoryIndex()
	var syncInOrder func(func())
	if hasMem {
		syncInOrder = s.ReserveIndexSync()
		defer syncInOrder(nil)
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return wrapError("upsert_batch", fmt.Errorf("failed to commit transaction: %w", err))
	}
	committed = true

	s.logger.Debug("batch upsert completed", "count", len(embs))

	if hasMem {
		unlock()
		syncInOrder(func() {
			s.mu.RLock()
			defer s.mu.RUnlock()
			if s.closed {
				return
			}
			s.upsertIndexesLocked(ctx, embs...)
		})
	}

	return nil
}

// UpsertBatchWithAdapt inserts or updates multiple embeddings with automatic dimension adaptation.
// Unlike UpsertBatch, this function handles dimension mismatches by adapting vectors to match
// the store's configured dimension before insertion.
func (s *SQLiteStore) UpsertBatchWithAdapt(ctx context.Context, embs []*Embedding) error {
	s.mu.RLock()
	currentDim := s.config.VectorDim
	closed := s.closed
	s.mu.RUnlock()

	if closed {
		return wrapError("upsert_batch_with_adapt", ErrStoreClosed)
	}

	if len(embs) == 0 {
		return nil
	}

	// Get actual dimension from first embedding if store dimension is not set
	if currentDim == 0 {
		s.mu.Lock()
		if s.config.VectorDim == 0 && len(embs) > 0 {
			currentDim = len(embs[0].Vector)
			s.config.VectorDim = currentDim
		} else {
			currentDim = s.config.VectorDim
		}
		s.mu.Unlock()
	}

	// Adapt and validate all embeddings
	for i, emb := range embs {
		incomingDim := len(emb.Vector)
		if incomingDim != currentDim {
			adaptedVector, err := s.adapter.AdaptVector(emb.Vector, incomingDim, currentDim)
			if err != nil {
				return wrapError("upsert_batch_with_adapt", fmt.Errorf("dimension adaptation failed at index %d: %w", i, err))
			}
			s.adapter.logDimensionEvent("batch_adapt", incomingDim, currentDim, emb.ID)
			emb.Vector = adaptedVector
		}

		if err := encoding.ValidateEmbedding(emb.Vector, currentDim); err != nil {
			return wrapError("upsert_batch_with_adapt", fmt.Errorf("invalid embedding at index %d: %w", i, err))
		}
	}

	// Use UpsertBatch with the pre-adapted embeddings
	return s.UpsertBatch(ctx, embs)
}

// Delete removes an embedding by ID
func (s *SQLiteStore) Delete(ctx context.Context, id string) error {
	s.mu.RLock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.mu.RUnlock()
		}
	}
	defer unlock()

	if s.closed {
		return wrapError("delete", ErrStoreClosed)
	}

	if id == "" {
		return wrapError("delete", fmt.Errorf("ID cannot be empty"))
	}

	if !s.hasMemoryIndex() {
		result, err := s.db.ExecContext(ctx, "DELETE FROM embeddings WHERE id = ?", id)
		if err != nil {
			return wrapError("delete", fmt.Errorf("failed to delete embedding: %w", err))
		}

		rowsAffected, err := result.RowsAffected()
		if err != nil {
			return wrapError("delete", fmt.Errorf("failed to get rows affected: %w", err))
		}

		if rowsAffected == 0 {
			return wrapError("delete", ErrNotFound)
		}
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return wrapError("delete", fmt.Errorf("failed to begin transaction: %w", err))
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	result, err := tx.ExecContext(ctx, "DELETE FROM embeddings WHERE id = ?", id)
	if err != nil {
		return wrapError("delete", fmt.Errorf("failed to delete embedding: %w", err))
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return wrapError("delete", fmt.Errorf("failed to get rows affected: %w", err))
	}

	if rowsAffected == 0 {
		return wrapError("delete", ErrNotFound)
	}

	syncInOrder := s.ReserveIndexSync()
	defer syncInOrder(nil)

	if err := tx.Commit(); err != nil {
		return wrapError("delete", fmt.Errorf("failed to commit transaction: %w", err))
	}
	committed = true
	unlock()

	syncInOrder(func() {
		s.mu.RLock()
		defer s.mu.RUnlock()
		if s.closed {
			return
		}
		s.forgetIndexedIDs([]string{id})
	})

	return nil
}

// DeleteByDocID removes all embeddings for a document
func (s *SQLiteStore) DeleteByDocID(ctx context.Context, docID string) error {
	s.mu.RLock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.mu.RUnlock()
		}
	}
	defer unlock()

	if s.closed {
		return wrapError("delete_by_doc_id", ErrStoreClosed)
	}

	if docID == "" {
		return wrapError("delete_by_doc_id", fmt.Errorf("doc ID cannot be empty"))
	}

	if !s.hasMemoryIndex() {
		_, err := s.db.ExecContext(ctx, "DELETE FROM embeddings WHERE doc_id = ?", docID)
		if err != nil {
			return wrapError("delete_by_doc_id", fmt.Errorf("failed to delete embeddings: %w", err))
		}
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return wrapError("delete_by_doc_id", fmt.Errorf("failed to begin transaction: %w", err))
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	ids, err := deleteReturningIDs(ctx, tx, "DELETE FROM embeddings WHERE doc_id = ? RETURNING id", docID)
	if err != nil {
		return wrapError("delete_by_doc_id", fmt.Errorf("failed to delete embeddings: %w", err))
	}

	var syncInOrder func(func())
	if len(ids) > 0 {
		syncInOrder = s.ReserveIndexSync()
		defer syncInOrder(nil)
	}

	if err := tx.Commit(); err != nil {
		return wrapError("delete_by_doc_id", fmt.Errorf("failed to commit transaction: %w", err))
	}
	committed = true

	if syncInOrder != nil {
		unlock()
		syncInOrder(func() {
			s.mu.RLock()
			defer s.mu.RUnlock()
			if s.closed {
				return
			}
			s.forgetIndexedIDs(ids)
		})
	}

	return nil
}

// DeleteBatch removes multiple embeddings by their IDs in a single transaction
func (s *SQLiteStore) DeleteBatch(ctx context.Context, ids []string) error {
	s.mu.RLock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.mu.RUnlock()
		}
	}
	defer unlock()

	if s.closed {
		return wrapError("delete_batch", ErrStoreClosed)
	}

	if len(ids) == 0 {
		return nil
	}

	// Filter out empty IDs
	validIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) != "" {
			validIDs = append(validIDs, id)
		}
	}

	if len(validIDs) == 0 {
		return nil
	}

	// 1. Delete all chunks inside a single SQLite transaction.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return wrapError("delete_batch", fmt.Errorf("failed to begin transaction: %w", err))
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// Use chunks to avoid SQLite parameter limit (default 999)
	totalRowsAffected := int64(0)
	const chunkSize = 500
	for i := 0; i < len(validIDs); i += chunkSize {
		end := i + chunkSize
		if end > len(validIDs) {
			end = len(validIDs)
		}

		chunk := validIDs[i:end]
		placeholders := make([]string, len(chunk))
		args := make([]interface{}, len(chunk))
		for j, id := range chunk {
			placeholders[j] = "?"
			args[j] = id
		}

		query := fmt.Sprintf("DELETE FROM embeddings WHERE id IN (%s)", strings.Join(placeholders, ","))
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return wrapError("delete_batch", fmt.Errorf("failed to delete chunk: %w", err))
		}

		rows, err := result.RowsAffected()
		if err != nil {
			s.logger.Warn("failed to get rows affected during batch delete", "error", err)
		} else {
			totalRowsAffected += rows
		}
	}

	if totalRowsAffected == 0 {
		return wrapError("delete_batch", ErrNotFound)
	}

	hasMem := s.hasMemoryIndex()
	var syncInOrder func(func())
	if hasMem {
		syncInOrder = s.ReserveIndexSync()
		defer syncInOrder(nil)
	}

	if err := tx.Commit(); err != nil {
		return wrapError("delete_batch", fmt.Errorf("failed to commit transaction: %w", err))
	}
	committed = true

	// 2. Delete from Memory Indexes in exact SQLite commit order.
	if hasMem {
		unlock()
		syncInOrder(func() {
			s.mu.RLock()
			defer s.mu.RUnlock()
			if s.closed {
				return
			}
			s.forgetIndexedIDs(validIDs)
		})
	}

	s.logger.Debug("batch delete completed", "deleted", totalRowsAffected)

	return nil
}

// DeleteByFilter removes embeddings matching the given metadata filter
func (s *SQLiteStore) DeleteByFilter(ctx context.Context, filter *MetadataFilter) error {
	if filter == nil || filter.IsEmpty() {
		return wrapError("delete_by_filter", fmt.Errorf("filter cannot be empty"))
	}

	s.mu.RLock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.mu.RUnlock()
		}
	}
	defer unlock()

	if s.closed {
		return wrapError("delete_by_filter", ErrStoreClosed)
	}

	// Build WHERE clause from filter
	whereClause, params := filter.ToSQL()
	if whereClause == "" {
		return wrapError("delete_by_filter", fmt.Errorf("failed to build filter"))
	}

	// Single-pass DELETE ... RETURNING id inside a transaction when in-memory
	// indexes need cleanup; plain DELETE otherwise.
	if !s.hasMemoryIndex() {
		deleteQuery := fmt.Sprintf("DELETE FROM embeddings WHERE %s", whereClause)
		res, err := s.db.ExecContext(ctx, deleteQuery, params...)
		if err != nil {
			return wrapError("delete_by_filter", fmt.Errorf("failed to delete embeddings: %w", err))
		}
		if n, err := res.RowsAffected(); err == nil {
			s.logger.Debug("delete by filter completed", "deleted", n)
		}
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return wrapError("delete_by_filter", fmt.Errorf("failed to begin transaction: %w", err))
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	deleteQuery := fmt.Sprintf("DELETE FROM embeddings WHERE %s RETURNING id", whereClause)
	idsToDelete, err := deleteReturningIDs(ctx, tx, deleteQuery, params...)
	if err != nil {
		return wrapError("delete_by_filter", fmt.Errorf("failed to delete embeddings: %w", err))
	}

	if len(idsToDelete) == 0 {
		if err := tx.Commit(); err != nil {
			return wrapError("delete_by_filter", fmt.Errorf("failed to commit transaction: %w", err))
		}
		committed = true
		return nil // Nothing to delete
	}

	syncInOrder := s.ReserveIndexSync()
	defer syncInOrder(nil)

	if err := tx.Commit(); err != nil {
		return wrapError("delete_by_filter", fmt.Errorf("failed to commit transaction: %w", err))
	}
	committed = true
	unlock()

	// Update Memory Indexes in exact SQLite commit order.
	syncInOrder(func() {
		s.mu.RLock()
		defer s.mu.RUnlock()
		if s.closed {
			return
		}
		s.forgetIndexedIDs(idsToDelete)
	})

	s.logger.Debug("delete by filter completed", "deleted", len(idsToDelete))

	return nil
}

// Clear removes all embeddings from the store
func (s *SQLiteStore) Clear(ctx context.Context) error {
	s.mu.RLock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.mu.RUnlock()
		}
	}
	defer unlock()

	if s.closed {
		return wrapError("clear", ErrStoreClosed)
	}

	if !s.hasMemoryIndex() {
		_, err := s.db.ExecContext(ctx, "DELETE FROM embeddings")
		if err != nil {
			return wrapError("clear", fmt.Errorf("failed to clear embeddings: %w", err))
		}
		s.logger.Info("cleared all embeddings")
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return wrapError("clear", fmt.Errorf("failed to begin transaction: %w", err))
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	ids, err := deleteReturningIDs(ctx, tx, "DELETE FROM embeddings RETURNING id")
	if err != nil {
		return wrapError("clear", fmt.Errorf("failed to clear embeddings: %w", err))
	}

	var syncInOrder func(func())
	if len(ids) > 0 {
		syncInOrder = s.ReserveIndexSync()
		defer syncInOrder(nil)
	}

	if err := tx.Commit(); err != nil {
		return wrapError("clear", fmt.Errorf("failed to commit transaction: %w", err))
	}
	committed = true

	if syncInOrder != nil {
		unlock()
		syncInOrder(func() {
			s.mu.RLock()
			defer s.mu.RUnlock()
			if s.closed {
				return
			}
			s.forgetIndexedIDs(ids)
		})
	}

	s.logger.Info("cleared all embeddings")

	return nil
}

// ClearByDocID removes all embeddings for specific document IDs
func (s *SQLiteStore) ClearByDocID(ctx context.Context, docIDs []string) error {
	s.mu.RLock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.mu.RUnlock()
		}
	}
	defer unlock()

	if s.closed {
		return wrapError("clear_by_doc_id", ErrStoreClosed)
	}

	if len(docIDs) == 0 {
		return nil // Nothing to clear
	}

	// Start transaction for batch deletion
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return wrapError("clear_by_doc_id", fmt.Errorf("failed to begin transaction: %w", err))
	}
	committed := false
	defer func() {
		if !committed {
			if rollErr := tx.Rollback(); rollErr != nil {
				s.logger.Warn("failed to rollback transaction during clear by doc ID", "error", rollErr)
			}
		}
	}()

	var ids []string
	if s.hasMemoryIndex() {
		for _, docID := range docIDs {
			if docID == "" {
				continue // Skip empty doc IDs
			}
			deletedIDs, err := deleteReturningIDs(ctx, tx, "DELETE FROM embeddings WHERE doc_id = ? RETURNING id", docID)
			if err != nil {
				return wrapError("clear_by_doc_id", fmt.Errorf("failed to delete embeddings for doc_id %s: %w", docID, err))
			}
			ids = append(ids, deletedIDs...)
		}
	} else {
		stmt, err := tx.PrepareContext(ctx, "DELETE FROM embeddings WHERE doc_id = ?")
		if err != nil {
			return wrapError("clear_by_doc_id", fmt.Errorf("failed to prepare statement: %w", err))
		}
		defer func() {
			if closeErr := stmt.Close(); closeErr != nil {
				s.logger.Warn("failed to close statement during clear by doc ID", "error", closeErr)
			}
		}()

		for _, docID := range docIDs {
			if docID == "" {
				continue // Skip empty doc IDs
			}
			if _, err := stmt.ExecContext(ctx, docID); err != nil {
				return wrapError("clear_by_doc_id", fmt.Errorf("failed to delete embeddings for doc_id %s: %w", docID, err))
			}
		}
	}

	var syncInOrder func(func())
	if len(ids) > 0 {
		syncInOrder = s.ReserveIndexSync()
		defer syncInOrder(nil)
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return wrapError("clear_by_doc_id", fmt.Errorf("failed to commit transaction: %w", err))
	}
	committed = true

	if syncInOrder != nil {
		unlock()
		syncInOrder(func() {
			s.mu.RLock()
			defer s.mu.RUnlock()
			if s.closed {
				return
			}
			s.forgetIndexedIDs(ids)
		})
	}

	s.logger.Debug("cleared embeddings by doc IDs", "count", len(docIDs))

	return nil
}
