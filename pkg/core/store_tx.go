package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
)

// UpsertBatchTx writes embeddings inside an existing transaction. Call SyncUpsertedEmbeddings after commit.
func (s *SQLiteStore) UpsertBatchTx(ctx context.Context, tx *sql.Tx, embs []*Embedding) error {
	s.mu.RLock()
	closed := s.closed
	vectorDim := s.config.VectorDim
	s.mu.RUnlock()

	if closed {
		return wrapError("upsert_batch_tx", ErrStoreClosed)
	}
	if len(embs) == 0 {
		return nil
	}

	colIDs, err := resolveCollectionIDsSQLite(ctx, tx, embs)
	if err != nil {
		return wrapError("upsert_batch_tx", fmt.Errorf("resolve collections: %w", err))
	}

	stmt, err := tx.PrepareContext(ctx, upsertEmbeddingSQL)
	if err != nil {
		return wrapError("upsert_batch_tx", fmt.Errorf("failed to prepare statement: %w", err))
	}
	defer func() {
		if closeErr := stmt.Close(); closeErr != nil {
			s.logger.Warn("failed to close statement during transactional batch upsert", "error", closeErr)
		}
	}()

	for i, emb := range embs {
		if err := encoding.ValidateEmbedding(emb.Vector, vectorDim); err != nil {
			return wrapError("upsert_batch_tx", fmt.Errorf("invalid embedding at index %d: %w", i, err))
		}

		collectionID := emb.CollectionID
		if collectionID == 0 {
			if emb.Collection != "" {
				id, ok := colIDs[emb.Collection]
				if !ok {
					return wrapError("upsert_batch_tx", fmt.Errorf("resolve collection at index %d: collection %q not found", i, emb.Collection))
				}
				collectionID = id
			} else {
				collectionID = 1
			}
		}

		vectorBytes, err := encoding.EncodeVector(emb.Vector)
		if err != nil {
			return wrapError("upsert_batch_tx", fmt.Errorf("failed to encode vector at index %d: %w", i, err))
		}

		metadataJSON, err := encoding.EncodeMetadata(emb.Metadata)
		if err != nil {
			return wrapError("upsert_batch_tx", fmt.Errorf("failed to encode metadata at index %d: %w", i, err))
		}

		var aclJSON []byte
		if len(emb.ACL) > 0 {
			aclJSON, err = json.Marshal(emb.ACL)
			if err != nil {
				return wrapError("upsert_batch_tx", fmt.Errorf("failed to marshal ACL at index %d: %w", i, err))
			}
		}

		var docID sql.NullString
		if emb.DocID != "" {
			docID.String = emb.DocID
			docID.Valid = true
		}

		if _, err := stmt.ExecContext(ctx, emb.ID, collectionID, vectorBytes, emb.Content, docID, metadataJSON, aclJSON); err != nil {
			return wrapError("upsert_batch_tx", fmt.Errorf("failed to insert embedding at index %d: %w", i, err))
		}
	}

	return nil
}

// SyncUpsertedEmbeddings updates in-memory indexes after embeddings were committed through UpsertBatchTx.
func (s *SQLiteStore) SyncUpsertedEmbeddings(ctx context.Context, embs []*Embedding) {
	if len(embs) == 0 {
		return
	}

	// Shared, as in UpsertBatch: each index has its own lock, and this one
	// only keeps the indexes from being swapped. Held exclusively, it made
	// every search wait until the last vector of the document was indexed.
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return
	}

	s.upsertIndexesLocked(ctx, embs...)
}

func lookupCollectionIDByNameSQLite(ctx context.Context, q queryRower, name string) (int, error) {
	var collectionID int
	if err := q.QueryRowContext(ctx, `SELECT id FROM collections WHERE name = ?`, name).Scan(&collectionID); err != nil {
		if err == sql.ErrNoRows {
			return 0, fmt.Errorf("collection %q not found", name)
		}
		return 0, err
	}
	return collectionID, nil
}

// resolveCollectionIDsSQLite pre-resolves every unique non-empty Collection name
// referenced by embs (where CollectionID == 0) in chunked IN queries instead of
// issuing one SELECT per row. Missing collections are omitted from the returned
// map so callers preserve exact per-index validation ordering and errors.
func resolveCollectionIDsSQLite(ctx context.Context, q queryer, embs []*Embedding) (map[string]int, error) {
	var names []string
	var seen map[string]struct{}
	for _, emb := range embs {
		if emb == nil || emb.CollectionID != 0 || emb.Collection == "" {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{})
		}
		if _, ok := seen[emb.Collection]; !ok {
			seen[emb.Collection] = struct{}{}
			names = append(names, emb.Collection)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}

	resolved := make(map[string]int, len(names))
	const chunkSize = 500
	for start := 0; start < len(names); start += chunkSize {
		end := start + chunkSize
		if end > len(names) {
			end = len(names)
		}
		chunk := names[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, name := range chunk {
			placeholders[i] = "?"
			args[i] = name
		}
		query := "SELECT name, id FROM collections WHERE name IN (" + strings.Join(placeholders, ",") + ")"
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name string
			var id int
			if err := rows.Scan(&name, &id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			resolved[name] = id
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return resolved, nil
}
