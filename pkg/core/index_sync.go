package core

import (
	"context"
	"database/sql"
	"sync"
)

// SyncDeletedEmbeddingIDs removes committed embedding deletions from in-memory indexes.
func (s *SQLiteStore) SyncDeletedEmbeddingIDs(_ context.Context, ids []string) {
	if len(ids) == 0 {
		return
	}

	// Shared, as in SyncUpsertedEmbeddings: each index locks itself. Asked
	// for exclusively, the lock made this call wait for any sync under way,
	// and every new search wait behind it.
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return
	}
	s.forgetIndexedIDs(ids)
}

// upsertIndexesLocked updates all enabled in-memory indexes for committed
// embeddings. Caller must hold s.mu (read or write).
func (s *SQLiteStore) upsertIndexesLocked(ctx context.Context, embs ...*Embedding) {
	if len(embs) == 0 {
		return
	}

	if s.config.HNSW.Enabled && s.hnswIndex != nil {
		for _, emb := range embs {
			if emb == nil || emb.ID == "" {
				continue
			}
			if err := s.hnswIndex.Upsert(emb.ID, emb.Vector); err != nil {
				s.logger.Warn("failed to insert vector into HNSW index", "id", emb.ID, "error", err)
			}
		}
	}

	if s.config.IndexType == IndexTypeIVF && s.ivfIndex != nil && s.ivfIndex.Trained {
		for _, emb := range embs {
			if emb == nil || emb.ID == "" {
				continue
			}
			if err := s.ivfIndex.Add(emb.ID, emb.Vector); err != nil {
				s.logger.Warn("failed to add vector to IVF index", "id", emb.ID, "error", err)
			}
		}
	}

	s.binaryAdd(ctx, embs...)
}

// forgetIndexedIDs drops ids from every in-memory index. Each index locks
// itself; the caller holds s.mu, read or write, so the index pointers stay put.
func (s *SQLiteStore) forgetIndexedIDs(ids []string) {
	if len(ids) == 0 {
		return
	}
	if s.hnswIndex != nil {
		for _, id := range ids {
			if id == "" {
				continue
			}
			if err := s.hnswIndex.Delete(id); err != nil {
				s.logger.Warn("failed to delete vector from HNSW index", "id", id, "error", err)
			}
		}
	}
	if s.ivfIndex != nil {
		for _, id := range ids {
			if id == "" {
				continue
			}
			if err := s.ivfIndex.Delete(id); err != nil {
				s.logger.Warn("failed to delete vector from IVF index", "id", id, "error", err)
			}
		}
	}
	s.binaryDelete(ids...)
}

// hasMemoryIndex reports whether any index lives in memory beside the table
// (including binary search before its first lazy insert), so a delete always
// collects ids to drop and serializes index syncs with upserts.
func (s *SQLiteStore) hasMemoryIndex() bool {
	return s.hnswIndex != nil || s.ivfIndex != nil || s.binaryEnabled() || s.currentBinaryIndex() != nil
}

// deleteReturningIDs runs a DELETE ... RETURNING id statement inside tx and
// returns every deleted ID. Any scan, iteration, or close error is returned so
// the caller rolls back tx rather than leaving committed deletes out of
// in-memory indexes.
func deleteReturningIDs(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return ids, nil
}

// queryer is what both *sql.DB and *sql.Tx answer.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// ReserveIndexSync takes the next place in the order the in-memory indexes
// are brought up to date, and returns the function that uses it: it waits
// for the place ahead, runs apply, and gives the place up. Called with nil,
// or a second time, it only gives the place up.
//
// The syncs of a transaction run after its commit, outside it, each under
// the store's shared lock so that searches go on. Nothing else orders them.
// A document saved with a chunk and saved again without it could have its
// delete reach the index before the write of the first save was done: the
// index then held a row the table does not, or another transaction's vector.
//
// A caller reserves just before it commits, while its transaction holds
// SQLite's write turn, so places follow commit order:
//
//	syncInOrder := store.ReserveIndexSync()
//	defer syncInOrder(nil) // the commit failed: nothing to apply
//	if err := tx.Commit(); err != nil {
//		return err
//	}
//	syncInOrder(func() { /* the Sync calls */ })
//
// Nothing is held across the commit: the next writer commits while this
// one's indexes are still being written, and only its own sync waits.
func (s *SQLiteStore) ReserveIndexSync() func(apply func()) {
	mine := make(chan struct{})
	s.syncQueueMu.Lock()
	ahead := s.syncTail
	s.syncTail = mine
	s.syncQueueMu.Unlock()

	var once sync.Once
	return func(apply func()) {
		once.Do(func() {
			if apply == nil {
				// Nobody waits for this caller: the place is handed on
				// when the one ahead is done.
				go func() {
					if ahead != nil {
						<-ahead
					}
					close(mine)
				}()
				return
			}
			if ahead != nil {
				<-ahead
			}
			defer close(mine)
			apply()
		})
	}
}
