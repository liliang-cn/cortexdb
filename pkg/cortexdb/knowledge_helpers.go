package cortexdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
)

// documentSummary carries the lightweight metadata fields of a document needed
// during retrieval, filtering, boosting, and hit aggregation — omitting the
// potentially large content and acl columns.
type documentSummary struct {
	ID        string
	Title     string
	SourceURL string
	Author    string
	Metadata  map[string]any
}

type docSummaryMemoKey struct{}

// docSummaryMemo caches document summaries for the lifetime of a single
// SearchKnowledge or KnowledgeMemory.Recall request so title boosting, project
// scoping, relevance floors, and hit aggregation share one batch lookup.
type docSummaryMemo struct {
	mu    sync.RWMutex
	items map[string]*documentSummary // nil value records confirmed absence
}

func withDocSummaryMemo(ctx context.Context) context.Context {
	if docSummaryMemoOf(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, docSummaryMemoKey{}, &docSummaryMemo{
		items: make(map[string]*documentSummary),
	})
}

func docSummaryMemoOf(ctx context.Context) *docSummaryMemo {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(docSummaryMemoKey{}).(*docSummaryMemo)
	return m
}

// documentSummariesBatch fetches lightweight document summaries in chunked
// queries (omitting content and acl) and shares results through any per-request
// memo attached to ctx.
func (db *DB) documentSummariesBatch(ctx context.Context, docIDs []string) (map[string]*documentSummary, error) {
	unique := orderedUniqueNonEmptyStrings(docIDs)
	out := make(map[string]*documentSummary, len(unique))
	if len(unique) == 0 {
		return out, nil
	}

	memo := docSummaryMemoOf(ctx)
	var missing []string
	if memo != nil {
		memo.mu.RLock()
		for _, id := range unique {
			if summary, ok := memo.items[id]; ok {
				if summary != nil {
					out[id] = summary
				}
			} else {
				missing = append(missing, id)
			}
		}
		memo.mu.RUnlock()
	} else {
		missing = unique
	}

	if len(missing) == 0 {
		return out, nil
	}

	fetched := make(map[string]*documentSummary, len(missing))
	for _, batch := range stringChunks(missing, 1) {
		placeholders, args := sqlPlaceholders(batch)
		rows, err := db.query(ctx, `
			SELECT id, COALESCE(title, ''), COALESCE(source_url, ''), COALESCE(author, ''), metadata
			FROM documents
			WHERE id IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("load document summaries: %w", err)
		}
		for rows.Next() {
			var s documentSummary
			var metadataJSON []byte
			if err := rows.Scan(&s.ID, &s.Title, &s.SourceURL, &s.Author, &metadataJSON); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan document summary: %w", err)
			}
			if len(metadataJSON) > 0 {
				_ = json.Unmarshal(metadataJSON, &s.Metadata)
			}
			fetched[s.ID] = &s
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}

	if memo != nil {
		memo.mu.Lock()
		for _, id := range missing {
			memo.items[id] = fetched[id] // nil when absent
		}
		memo.mu.Unlock()
	}
	for id, s := range fetched {
		if s != nil {
			out[id] = s
		}
	}
	return out, nil
}

func (db *DB) cleanupKnowledgeArtifacts(ctx context.Context, knowledgeID string) error {
	return db.cleanupKnowledgeArtifactsIf(ctx, knowledgeID, "")
}

// errKept is what a conditional cleanup returns when the record no longer
// matches its condition: nothing was deleted, the transaction was rolled
// back.
var errKept = errors.New("record kept: its condition no longer holds")

// cleanupKnowledgeArtifactsIf is cleanupKnowledgeArtifacts under an extra
// SQL condition on the record, with the condition's arguments after the
// id. The record is deleted last, and a record the condition does not match
// rolls the whole transaction back with errKept: the sweep never removes
// the chunks of a document renewed since it was listed. A driver that
// cannot count the deleted rows cannot prove the delete, and the record is
// kept the same way. With no condition, a record already gone is no error,
// as on main.
func (db *DB) cleanupKnowledgeArtifactsIf(ctx context.Context, knowledgeID, condition string, args ...any) error {
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return fmt.Errorf("init graph schema: %w", err)
	}
	if err := db.ensureMediaVectorTable(ctx); err != nil {
		return err
	}

	tx, err := db.store.GetDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin knowledge cleanup transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// A delete waits for a write of the same id, so a conditional write never
	// brings back a document deleted under it.
	if err := db.lockDocumentIDTx(ctx, tx, knowledgeID); err != nil {
		return err
	}

	chunks, err := db.knowledgeChunkRefsTx(ctx, tx, knowledgeID)
	if err != nil {
		return err
	}
	chunkIDs := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		chunkIDs = append(chunkIDs, chunk.ID)
	}

	deletedNodeIDs, err := db.cleanupKnowledgeGraphArtifactsTx(ctx, tx, knowledgeID, chunks)
	if err != nil {
		return err
	}
	if _, err := db.txExec(ctx, tx, `DELETE FROM embeddings WHERE doc_id = ?`, knowledgeID); err != nil {
		return fmt.Errorf("delete knowledge chunks: %w", err)
	}
	if _, err := db.txExec(ctx, tx, `DELETE FROM media_vectors WHERE doc_id = ?`, knowledgeID); err != nil {
		return fmt.Errorf("delete media vectors: %w", err)
	}
	result, err := db.txExec(ctx, tx, `DELETE FROM documents WHERE id = ? `+condition, append([]any{knowledgeID}, args...)...)
	if err != nil {
		return fmt.Errorf("delete knowledge document: %w", err)
	}
	if deleted, _ := result.RowsAffected(); deleted == 0 && condition != "" {
		return errKept
	}
	syncInOrder := db.store.ReserveIndexSync()
	defer syncInOrder(nil)
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit knowledge cleanup transaction: %w", err)
	}

	syncInOrder(func() {
		db.store.SyncDeletedEmbeddingIDs(ctx, chunkIDs)
		db.graph.SyncDeletedNodeIDs(ctx, deletedNodeIDs)
	})
	return nil
}

func (db *DB) upsertKnowledgeDocumentRecord(ctx context.Context, doc *core.Document) error {
	existing, err := db.store.GetDocument(ctx, doc.ID)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			if err := db.store.CreateDocument(ctx, doc); err != nil {
				return fmt.Errorf("create knowledge document: %w", err)
			}
			return nil
		}
		return fmt.Errorf("get knowledge document: %w", err)
	}

	existing.Title = doc.Title
	existing.Content = doc.Content
	existing.SourceURL = doc.SourceURL
	existing.Version = doc.Version
	existing.Author = doc.Author
	existing.Metadata = doc.Metadata
	if err := db.store.UpdateDocument(ctx, existing); err != nil {
		return fmt.Errorf("update knowledge document: %w", err)
	}
	return nil
}

func (db *DB) loadKnowledgeRecord(ctx context.Context, knowledgeID string) (*KnowledgeRecord, error) {
	if knowledgeID == "" {
		return nil, fmt.Errorf("knowledge_id is required")
	}

	doc, err := db.store.GetDocument(ctx, knowledgeID)
	if err != nil {
		return nil, err
	}
	chunks, err := db.store.GetByDocID(ctx, knowledgeID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}

	chunkIDs := make([]string, 0, len(chunks))
	entitySet := make(map[string]struct{})
	entityNamesByChunk := make(map[string][]string)
	if len(chunks) > 0 {
		ids := make([]string, 0, len(chunks))
		for _, chunk := range chunks {
			ids = append(ids, chunk.ID)
		}
		entityNamesByChunk, err = db.chunkEntityNamesBatch(ctx, ids, 32)
		if err != nil {
			return nil, err
		}
	}
	for _, chunk := range chunks {
		chunkIDs = append(chunkIDs, chunk.ID)
		for _, entity := range entityNamesByChunk[chunk.ID] {
			entitySet[entity] = struct{}{}
		}
	}

	collection, err := db.knowledgeCollection(ctx, knowledgeID)
	if err != nil {
		return nil, err
	}

	return &KnowledgeRecord{
		ID:         doc.ID,
		Title:      doc.Title,
		Content:    doc.Content,
		SourceURL:  doc.SourceURL,
		Author:     doc.Author,
		Collection: collection,
		Metadata:   anyMapToStringMap(doc.Metadata),
		ChunkIDs:   chunkIDs,
		Entities:   uniqueSortedStrings(sortedKeysFromSet(entitySet)),
		CreatedAt:  doc.CreatedAt,
		UpdatedAt:  doc.UpdatedAt,
	}, nil
}

func (db *DB) knowledgeCollection(ctx context.Context, knowledgeID string) (string, error) {
	chunks, err := db.store.GetByDocID(ctx, knowledgeID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return "", err
	}
	if len(chunks) == 0 {
		return defaultGraphRAGCollection, nil
	}
	firstChunk, err := db.store.GetByID(ctx, chunks[0].ID)
	if err != nil {
		return "", err
	}
	return firstChunk.Collection, nil
}

func (db *DB) aggregateKnowledgeHits(ctx context.Context, chunks []GraphRAGChunkResult) ([]KnowledgeSearchHit, error) {
	type aggregate struct {
		hit       KnowledgeSearchHit
		entitySet map[string]struct{}
		chunkSet  map[string]struct{}
	}

	docIDs := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		if chunk.DocumentID != "" {
			docIDs = append(docIDs, chunk.DocumentID)
		}
	}
	docCache, err := db.documentSummariesBatch(ctx, docIDs)
	if err != nil {
		return nil, err
	}

	grouped := make(map[string]*aggregate)
	order := make([]string, 0)

	for _, chunk := range chunks {
		docID := chunk.DocumentID
		if docID == "" {
			docID = chunk.ID
		}
		agg, ok := grouped[docID]
		if !ok {
			agg = &aggregate{
				hit: KnowledgeSearchHit{
					KnowledgeID: docID,
					Score:       chunk.Score,
					Snippet:     compactSnippet(chunk.Content),
				},
				entitySet: make(map[string]struct{}),
				chunkSet:  make(map[string]struct{}),
			}
			if chunk.DocumentID != "" {
				doc := docCache[chunk.DocumentID]
				if doc == nil {
					return nil, fmt.Errorf("get document %q: %w", chunk.DocumentID, core.ErrNotFound)
				}
				agg.hit.Title = doc.Title
				agg.hit.SourceURL = doc.SourceURL
				agg.hit.Author = doc.Author
				agg.hit.Metadata = anyMapToStringMap(doc.Metadata)
			}
			grouped[docID] = agg
			order = append(order, docID)
		} else if chunk.DocumentID != "" && docCache[chunk.DocumentID] == nil {
			return nil, fmt.Errorf("get document %q: %w", chunk.DocumentID, core.ErrNotFound)
		}
		if chunk.Score > agg.hit.Score {
			agg.hit.Score = chunk.Score
			if snippet := compactSnippet(chunk.Content); snippet != "" {
				agg.hit.Snippet = snippet
			}
		}
		agg.hit.VectorScore = max(agg.hit.VectorScore, chunk.VectorScore)
		agg.hit.LexicalScore = max(agg.hit.LexicalScore, chunk.LexicalScore)
		agg.hit.MediaScore = max(agg.hit.MediaScore, chunk.MediaScore)
		if _, exists := agg.chunkSet[chunk.ID]; !exists {
			agg.chunkSet[chunk.ID] = struct{}{}
			agg.hit.ChunkIDs = append(agg.hit.ChunkIDs, chunk.ID)
		}
		for _, entity := range chunk.Entities {
			agg.entitySet[entity] = struct{}{}
		}
	}

	results := make([]KnowledgeSearchHit, 0, len(grouped))
	for _, docID := range order {
		agg := grouped[docID]
		agg.hit.Entities = uniqueSortedStrings(sortedKeysFromSet(agg.entitySet))
		agg.hit.Media = mediaHitOf(agg.hit.Metadata, agg.hit.ChunkIDs, docID)
		results = append(results, agg.hit)
	}
	// Equal scores keep the order retrieval ranked them in. Fused scores tie
	// often (1/61 for a first place in either list), and the old tie-break by
	// id put a document first for sorting early in the alphabet.
	sort.SliceStable(results, func(i, j int) bool { return results[i].Score > results[j].Score })
	for i := range results {
		results[i].Rank = i + 1
	}
	return results, nil
}
