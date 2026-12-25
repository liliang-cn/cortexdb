package core

// The rest of what a brain asks its store for, on PostgreSQL.
//
// BrainStore is Store plus the methods cortexdb.DB actually calls, and these
// six are the read-and-write side of that: the two accessors, the two reads
// that take an id rather than a query, and the two writes that differ from
// UpsertBatch in who owns the transaction and whether a vector may be
// reshaped on the way in.
//
// Each one is written against the SQLite version rather than from the
// interface comment, because the interface says what the method is called and
// the SQLite implementation says what callers have been relying on: which
// absence is an error and which is an empty result, what order rows come back
// in, which fields a Get actually fills. A backend that got any of those
// subtly wrong would pass the compiler and fail in production, which is the
// exact failure this package is trying to stop having.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
)

// Config reports how this store was built.
func (s *PostgresStore) Config() Config {
	s.mu.RLock()
	cfg := s.config
	s.mu.RUnlock()
	return cfg
}

// GetDB hands out the raw handle for the sibling packages that keep their own
// tables in the same database. The caller must not close it — NewPostgresStore
// did not open it either.
func (s *PostgresStore) GetDB() *sql.DB {
	return s.db
}

// GetByID reads one embedding back by id.
//
// A missing id is ErrNotFound, not (nil, nil): SQLite decided that and callers
// test for it. The collection name comes from the join, matching the SQLite
// query column for column — including that CollectionID is left unset there,
// so it is left unset here rather than helpfully filled in.
func (s *PostgresStore) GetByID(ctx context.Context, id string) (*Embedding, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT
			e.id, e.vector::text, e.content, e.doc_id, e.metadata, e.acl,
			COALESCE(c.name, '') AS collection_name
		FROM embeddings e
		LEFT JOIN collections c ON e.collection_id = c.id
		WHERE e.id = $1`, id)

	var (
		emb            Embedding
		vectorText     string
		docID          sql.NullString
		metadata       []byte
		acl            []byte
		collectionName string
	)
	err := row.Scan(&emb.ID, &vectorText, &emb.Content, &docID, &metadata, &acl, &collectionName)
	if err == sql.ErrNoRows {
		return nil, wrapError("get_by_id", ErrNotFound)
	}
	if err != nil {
		return nil, wrapError("get_by_id", fmt.Errorf("failed to scan row: %w", err))
	}

	vector, err := pgParseVector(vectorText)
	if err != nil {
		return nil, wrapError("get_by_id", fmt.Errorf("failed to decode vector: %w", err))
	}
	emb.Vector = vector
	emb.DocID = docID.String
	emb.Collection = collectionName
	// Metadata and ACL that will not decode are dropped rather than fatal,
	// which is what SQLite does: a row whose sidecar JSON is corrupt still has
	// a usable vector and content, and refusing to return it helps nobody.
	emb.Metadata = pgDecodeMetadata(metadata)
	emb.ACL = pgDecodeACL(acl)
	return &emb, nil
}

// GetByDocID returns every embedding of one document, oldest first.
//
// An unknown document is an empty result and no error — the document simply
// has no chunks — while an empty docID is an error, because that is a caller
// bug rather than an answer. Both are SQLite's choices. The five columns are
// SQLite's five: no collection name, no ACL, since the SQLite query does not
// select them and a caller that got them from one backend and not the other
// would be looking at exactly the divergence this file exists to prevent.
func (s *PostgresStore) GetByDocID(ctx context.Context, docID string) ([]*Embedding, error) {
	if docID == "" {
		return nil, wrapError("get_by_doc_id", fmt.Errorf("doc ID cannot be empty"))
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, vector::text, content, doc_id, metadata
		FROM embeddings
		WHERE doc_id = $1
		ORDER BY created_at`, docID)
	if err != nil {
		return nil, wrapError("get_by_doc_id", fmt.Errorf("failed to query embeddings: %w", err))
	}
	defer rows.Close()

	var embeddings []*Embedding
	for rows.Next() {
		var (
			emb        Embedding
			vectorText string
			rowDocID   sql.NullString
			metadata   []byte
		)
		if err := rows.Scan(&emb.ID, &vectorText, &emb.Content, &rowDocID, &metadata); err != nil {
			// Skipped, not fatal: SQLite drops the unreadable row and keeps
			// going, so one bad row does not hide a whole document.
			continue
		}
		vector, err := pgParseVector(vectorText)
		if err != nil {
			continue
		}
		emb.Vector = vector
		emb.DocID = rowDocID.String
		emb.Metadata = pgDecodeMetadata(metadata)
		row := emb
		embeddings = append(embeddings, &row)
	}

	if err := rows.Err(); err != nil {
		return nil, wrapError("get_by_doc_id", fmt.Errorf("error iterating rows: %w", err))
	}

	return embeddings, nil
}

// UpsertBatchTx writes inside a transaction the caller already opened.
//
// The point of it is that a write spanning the vector store and a sibling
// package's tables is one transaction rather than two that can half-fail — so
// it neither commits nor rolls back, and a caller who rolls back must find
// nothing left behind. Like SQLite's, it also touches no index: the rows are
// not durable until the caller commits, which is what SyncUpsertedEmbeddings
// is for afterwards.
func (s *PostgresStore) UpsertBatchTx(ctx context.Context, tx *sql.Tx, embs []*Embedding) error {
	if len(embs) == 0 {
		return nil
	}
	vectorDim := s.vectorDim()

	colIDs, err := pgResolveCollectionIDs(ctx, tx, embs)
	if err != nil {
		return wrapError("upsert_batch_tx", fmt.Errorf("resolve collections: %w", err))
	}

	rows := make([]pgUpsertRow, 0, len(embs))
	for i, emb := range embs {
		if emb == nil {
			return wrapError("upsert_batch_tx", fmt.Errorf("invalid embedding at index %d: %w", i, encoding.ErrInvalidVector))
		}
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

		meta, err := jsonOrNull(emb.Metadata)
		if err != nil {
			return wrapError("upsert_batch_tx", fmt.Errorf("failed to encode metadata at index %d: %w", i, err))
		}
		acl, err := jsonOrNull(emb.ACL)
		if err != nil {
			return wrapError("upsert_batch_tx", fmt.Errorf("failed to marshal ACL at index %d: %w", i, err))
		}

		rows = append(rows, pgUpsertRow{
			id:           emb.ID,
			collectionID: collectionID,
			vector:       PgVectorLiteral(emb.Vector),
			content:      emb.Content,
			docID:        nullIfEmpty(emb.DocID),
			meta:         meta,
			acl:          acl,
		})
	}

	if err := pgExecUpsertBatch(ctx, tx, rows); err != nil {
		return wrapError("upsert_batch_tx", fmt.Errorf("failed to insert embeddings: %w", err))
	}

	return nil
}

const pgUpsertBatchChunkSize = 500

type pgUpsertRow struct {
	id           string
	collectionID int
	vector       string
	content      string
	docID        any
	meta         any
	acl          any
}

// pgResolveCollectionIDs resolves every unique non-empty Collection name in
// embs (where CollectionID == 0) in a single PostgreSQL query. Missing names
// are omitted from the returned map so callers preserve per-index validation.
func pgResolveCollectionIDs(ctx context.Context, q queryer, embs []*Embedding) (map[string]int, error) {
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

	rows, err := q.QueryContext(ctx, `SELECT name, id FROM collections WHERE name = ANY($1)`, pgTextArray(names))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	resolved := make(map[string]int, len(names))
	for rows.Next() {
		var name string
		var id int
		if err := rows.Scan(&name, &id); err != nil {
			return nil, err
		}
		resolved[name] = id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return resolved, nil
}

// pgExecUpsertBatch executes chunked multi-row INSERT ... ON CONFLICT DO UPDATE
// statements. If a duplicate ID appears within a chunk, the current chunk is
// flushed before the duplicate so PostgreSQL never raises
// "ON CONFLICT DO UPDATE command cannot affect row a second time" and
// last-write-wins ordering matches sequential single-row upserts.
func pgExecUpsertBatch(ctx context.Context, tx *sql.Tx, rows []pgUpsertRow) error {
	if len(rows) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, min(len(rows), pgUpsertBatchChunkSize))
	start := 0
	for i := range rows {
		_, dup := seen[rows[i].id]
		if dup || i-start >= pgUpsertBatchChunkSize {
			query, args := buildPgUpsertChunkSQL(rows[start:i])
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return err
			}
			clear(seen)
			start = i
		}
		seen[rows[i].id] = struct{}{}
	}
	query, args := buildPgUpsertChunkSQL(rows[start:])
	_, err := tx.ExecContext(ctx, query, args...)
	return err
}

func buildPgUpsertChunkSQL(chunk []pgUpsertRow) (string, []any) {
	var b strings.Builder
	b.Grow(256 + len(chunk)*40)
	b.WriteString(`INSERT INTO embeddings (id, collection_id, vector, content, doc_id, metadata, acl) VALUES `)
	args := make([]any, 0, len(chunk)*7)
	for i, r := range chunk {
		if i > 0 {
			b.WriteByte(',')
		}
		base := i * 7
		fmt.Fprintf(&b, "($%d,$%d,$%d,$%d,$%d,$%d,$%d)",
			base+1, base+2, base+3, base+4, base+5, base+6, base+7)
		args = append(args, r.id, r.collectionID, r.vector, r.content, r.docID, r.meta, r.acl)
	}
	b.WriteString(` ON CONFLICT (id) DO UPDATE SET
		collection_id = EXCLUDED.collection_id,
		vector        = EXCLUDED.vector,
		content       = EXCLUDED.content,
		doc_id        = EXCLUDED.doc_id,
		metadata      = EXCLUDED.metadata,
		acl           = EXCLUDED.acl,
		created_at    = CURRENT_TIMESTAMP`)
	return b.String(), args
}

// pgLookupCollectionID resolves an embedding's collection: an explicit id wins,
// a name is looked up, and nothing at all means the default collection.
//
// Shared because it was not, and that was a real bug: Upsert and UpsertBatch
// read only CollectionID and defaulted the rest to 1, so every chunk the
// GraphRAG ingester wrote — which names its collection rather than numbering
// it — landed in `default` while every search looked in `graphrag_chunks`.
// Ingest reported success, the rows were there, and retrieval returned
// nothing. No unit test caught it because they all pass an id.
func pgLookupCollectionID(ctx context.Context, q queryRower, emb *Embedding) (int, error) {
	if emb.CollectionID != 0 {
		return emb.CollectionID, nil
	}
	if emb.Collection == "" {
		return 1, nil
	}

	var collectionID int
	if err := q.QueryRowContext(ctx, `SELECT id FROM collections WHERE name = $1`, emb.Collection).Scan(&collectionID); err != nil {
		if err == sql.ErrNoRows {
			return 0, fmt.Errorf("collection %q not found", emb.Collection)
		}
		return 0, err
	}
	return collectionID, nil
}

// queryRower is the *sql.DB / *sql.Tx overlap the resolver needs.
type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// UpsertBatchWithAdapt writes vectors that may not be the store's width,
// reshaping them to it first.
//
// Separate from UpsertBatch because silently reshaping a vector is a decision:
// the policy in Config makes it, and the default policy is StrictMode, which
// refuses. A store with no dimension yet takes the first vector's width as its
// own, which is how auto-detection settles.
func (s *PostgresStore) UpsertBatchWithAdapt(ctx context.Context, embs []*Embedding) error {
	if len(embs) == 0 {
		return nil
	}

	s.mu.Lock()
	currentDim := s.config.VectorDim
	if currentDim == 0 {
		currentDim = len(embs[0].Vector)
		s.config.VectorDim = currentDim
	}
	adaptPolicy := s.config.AutoDimAdapt
	s.mu.Unlock()

	adapter := NewDimensionAdapter(adaptPolicy)
	for i, emb := range embs {
		if emb == nil {
			return wrapError("upsert_batch_with_adapt", fmt.Errorf("invalid embedding at index %d: %w", i, encoding.ErrInvalidVector))
		}
		incomingDim := len(emb.Vector)
		if incomingDim != currentDim {
			adaptedVector, err := adapter.AdaptVector(emb.Vector, incomingDim, currentDim)
			if err != nil {
				return wrapError("upsert_batch_with_adapt", fmt.Errorf("dimension adaptation failed at index %d: %w", i, err))
			}
			adapter.logDimensionEvent("batch_adapt", incomingDim, currentDim, emb.ID)
			emb.Vector = adaptedVector
		}

		if err := encoding.ValidateEmbedding(emb.Vector, currentDim); err != nil {
			return wrapError("upsert_batch_with_adapt", fmt.Errorf("invalid embedding at index %d: %w", i, err))
		}
	}

	return s.UpsertBatch(ctx, embs)
}

// --- helpers -----------------------------------------------------------------

// pgParseVector reads back what PgVectorLiteral wrote: pgvector renders a
// vector as [1,2,3] in text, which is the one format both directions agree on
// without a driver-specific type.
func pgParseVector(text string) ([]float32, error) {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "[") || !strings.HasSuffix(t, "]") {
		return nil, fmt.Errorf("not a pgvector literal: %q", text)
	}
	t = t[1 : len(t)-1]
	if strings.TrimSpace(t) == "" {
		return []float32{}, nil
	}
	parts := strings.Split(t, ",")
	out := make([]float32, len(parts))
	for i, p := range parts {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 32)
		if err != nil {
			return nil, fmt.Errorf("element %d of pgvector literal: %w", i, err)
		}
		out[i] = float32(v)
	}
	return out, nil
}

// pgDecodeMetadata and pgDecodeACL mirror the SQLite Get path, where a sidecar
// column that will not decode costs its own value and nothing else.
func pgDecodeMetadata(raw []byte) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func pgDecodeACL(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var acl []string
	if err := json.Unmarshal(raw, &acl); err != nil {
		return nil
	}
	return acl
}
