package cortexdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"

	"github.com/liliang-cn/cortexdb/v2/internal/chunkset"
	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// Multi-field lexical discovery and weighted scoring (title, tags, entities,
// content) for no-embedder / lexical retrieval.
//
// chunks_fts and messages_fts are single-column external-content FTS5 tables
// over body content. Keeping title discovery in a companion contentless FTS5
// index (documents_title_fts) and applying bounded field-coverage multipliers
// over title, tags, and linked graph entities preserves full backwards
// compatibility with existing schemas and works on both SQLite and PostgreSQL.

const (
	docTitleStateName   = "documents_title"
	docTitlePending     = "documents_title_pending"
	docTitleFTS         = "documents_title_fts"
	docTitleBatch       = 1000
	docTitleBoostWeight = 0.25
	docEntityBoost      = 0.15
	memEntityBoost      = 0.25
	memMetaBoost        = 0.20
)

func (db *DB) docTitleIndexReady(ctx context.Context) bool {
	if d := db.Dialect(); d != nil && d.Kind() == sqldialect.Postgres {
		return false
	}
	return db.ensureFTSPendingReady(
		ctx,
		&db.cjkBigrams.docTitle,
		docTitlePending,
		db.initDocTitleIndex,
		db.drainDocTitlePending,
		docTitleBatch,
	)
}

func (db *DB) initDocTitleIndex(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS ` + cjkBigramStateTable + ` (name TEXT PRIMARY KEY, seeded INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS ` + docTitlePending + ` (rid INTEGER PRIMARY KEY)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS ` + docTitleFTS + ` USING fts5(title, content='', contentless_delete=1)`,
		`CREATE TRIGGER IF NOT EXISTS documents_title_fts_ai AFTER INSERT ON documents BEGIN
			INSERT INTO ` + docTitlePending + `(rid) VALUES (new.rowid) ON CONFLICT(rid) DO NOTHING;
		END`,
		`CREATE TRIGGER IF NOT EXISTS documents_title_fts_au AFTER UPDATE OF title ON documents
			WHEN old.title IS NOT new.title BEGIN
			INSERT INTO ` + docTitlePending + `(rid) VALUES (new.rowid) ON CONFLICT(rid) DO NOTHING;
		END`,
		`CREATE TRIGGER IF NOT EXISTS documents_title_fts_ad AFTER DELETE ON documents BEGIN
			DELETE FROM ` + docTitleFTS + ` WHERE rowid = old.rowid;
			DELETE FROM ` + docTitlePending + ` WHERE rid = old.rowid;
		END`,
	}
	return db.inTx(ctx, func(tx *sql.Tx) error {
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		var seeded int
		err := tx.QueryRowContext(ctx, `SELECT seeded FROM `+cjkBigramStateTable+` WHERE name = ?`, docTitleStateName).Scan(&seeded)
		if err == sql.ErrNoRows || seeded == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO `+docTitlePending+`(rid) SELECT rowid FROM documents`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO `+cjkBigramStateTable+`(name, seeded) VALUES (?, 1)`, docTitleStateName); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		return nil
	})
}

func (db *DB) drainDocTitlePending(ctx context.Context) (int, error) {
	type row struct {
		rid   int64
		title string
	}
	var count int
	err := db.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT p.rid, COALESCE(d.title, '') FROM `+docTitlePending+` p LEFT JOIN documents d ON d.rowid = p.rid LIMIT ?`,
			docTitleBatch)
		if err != nil {
			return err
		}
		batch := make([]row, 0, 64)
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.rid, &r.title); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		count = len(batch)
		if count == 0 {
			return nil
		}
		delStmt, err := tx.PrepareContext(ctx, `DELETE FROM `+docTitleFTS+` WHERE rowid = ?`)
		if err != nil {
			return err
		}
		defer func() { _ = delStmt.Close() }()
		insStmt, err := tx.PrepareContext(ctx, `INSERT INTO `+docTitleFTS+`(rowid, title) VALUES (?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = insStmt.Close() }()

		rids := make([]int64, len(batch))
		for i, r := range batch {
			rids[i] = r.rid
			if _, err := delStmt.ExecContext(ctx, r.rid); err != nil {
				return err
			}
			if indexed := indexableDocTitle(r.title); indexed != "" {
				if _, err := insStmt.ExecContext(ctx, r.rid, indexed); err != nil {
					return err
				}
			}
		}
		return deletePendingRIDsTx(ctx, tx, docTitlePending, rids)
	})
	return count, err
}

// indexableDocTitle combines the raw document title with any CJK 2-grams so
// documents_title_fts matches both Latin words and 2-character Chinese terms.
func indexableDocTitle(title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}
	if bg := cjkContentBigrams(title); bg != "" {
		return title + " " + bg
	}
	return title
}

// searchKnowledgeTitleChunks rescues documents whose title matches the query
// (even when chunk bodies omit the title words) by returning each matching
// document's lead chunk in scope.
func (db *DB) searchKnowledgeTitleChunks(ctx context.Context, query string, opts TextSearchOptions) ([]core.ScoredEmbedding, error) {
	rq := newRarityQuery(query, append(append([]string(nil), opts.Keywords...), opts.AlternateQueries...))
	if rq.empty() {
		return nil, nil
	}
	scorer := knowledgeKeywordFloorOf(ctx).getScorer()
	if scorer == nil {
		scorer = newRarityScorer(rq, nil, 0)
	}
	terms := make([]string, 0, len(rq.words)+len(rq.cjk.terms)+len(rq.extras))
	terms = append(terms, rq.words...)
	terms = append(terms, rq.cjk.terms...)
	terms = append(terms, rq.extras...)
	if len(terms) == 0 {
		return nil, nil
	}
	if len(terms) > 24 {
		terms = terms[:24]
	}

	topK := opts.TopK
	if topK <= 0 {
		topK = defaultSearchTopK
	}
	limit := max(topK*3, 15)

	var docIDs []string
	var docScores map[string]float64

	if db.docTitleIndexReady(ctx) {
		matchQ := cjkFTSMatchQuery(terms)
		rows, err := db.query(ctx, `
			SELECT d.id, COALESCE(d.title, ''), bm25(`+docTitleFTS+`)
			FROM `+docTitleFTS+`
			JOIN documents d ON d.rowid = `+docTitleFTS+`.rowid
			WHERE `+docTitleFTS+` MATCH ?
			ORDER BY bm25(`+docTitleFTS+`)
			LIMIT ?`, matchQ, limit)
		if err != nil {
			return nil, err
		}
		docScores = make(map[string]float64)
		for rows.Next() {
			var id, title string
			var rawRank float64
			if err := rows.Scan(&id, &title, &rawRank); err != nil {
				_ = rows.Close()
				return nil, err
			}
			m := scorer.coverage(title)
			if !scorer.answers(m, 0.35) {
				continue
			}
			rel := -rawRank
			if rel < 0 {
				rel = 0
			}
			bm25Norm := rel / (1 + rel)
			docIDs = append(docIDs, id)
			docScores[id] = 0.25 * rarityRelevance(m.share, bm25Norm)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	} else {
		// PostgreSQL or read-only SQLite fallback: substring match on documents.title.
		likeOp := `d.title LIKE ? ESCAPE '\'`
		if d := db.Dialect(); d != nil && d.Kind() == sqldialect.Postgres {
			likeOp = `d.title ILIKE ? ESCAPE '\'`
		}
		clauses := make([]string, len(terms))
		args := make([]any, 0, len(terms)+1)
		for i, term := range terms {
			clauses[i] = likeOp
			args = append(args, core.SubstringPattern(term))
		}
		args = append(args, limit)
		rows, err := db.query(ctx, `SELECT d.id, COALESCE(d.title, '') FROM documents d WHERE (`+strings.Join(clauses, " OR ")+`) ORDER BY d.id LIMIT ?`, args...)
		if err != nil {
			return nil, err
		}
		docScores = make(map[string]float64)
		for rows.Next() {
			var id, title string
			if err := rows.Scan(&id, &title); err != nil {
				_ = rows.Close()
				return nil, err
			}
			m := scorer.coverage(title)
			if !scorer.answers(m, 0.35) {
				continue
			}
			docIDs = append(docIDs, id)
			docScores[id] = 0.25 * rarityRelevance(m.share, 0.5)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	if len(docIDs) == 0 {
		return nil, nil
	}

	// Fetch only 1 lead chunk per matching document, respecting collection and
	// chunkset scope, and omitting e.vector so no vector blobs are read.
	// Chunk docIDs to stay within SQLite's variable limit (leaving 2 slots for
	// optional collection and chunkset parameters).
	out := make([]core.ScoredEmbedding, 0, len(docIDs))
	maxBatch := sqliteMaxVariables - 2
	for start := 0; start < len(docIDs); start += maxBatch {
		end := min(start+maxBatch, len(docIDs))
		batch := docIDs[start:end]
		placeholders, args := sqlPlaceholders(batch)
		subWhere := "e2.doc_id IN (" + placeholders + ")"
		if opts.Collection != "" {
			subWhere += " AND c2.name = ?"
			args = append(args, opts.Collection)
		}
		if ids := chunkset.JSON(ctx); ids != "" {
			subWhere += " AND " + chunkset.Predicate(db.Dialect().Kind(), "e2.id")
			args = append(args, ids)
		}
		full, err := db.query(ctx, `
			SELECT e.id, c.name, e.content, e.doc_id, e.metadata, e.acl
			FROM embeddings e
			LEFT JOIN collections c ON e.collection_id = c.id
			WHERE e.id IN (
				SELECT MIN(e2.id)
				FROM embeddings e2
				LEFT JOIN collections c2 ON e2.collection_id = c2.id
				WHERE `+subWhere+`
				GROUP BY e2.doc_id
			)
			ORDER BY e.doc_id, e.id`, args...)
		if err != nil {
			return nil, err
		}

		for full.Next() {
			var id, content string
			var collectionName, docID, metadataJSON, aclJSON sql.NullString
			if err := full.Scan(&id, &collectionName, &content, &docID, &metadataJSON, &aclJSON); err != nil {
				continue
			}
			if !docID.Valid || docID.String == "" {
				continue
			}
			score := docScores[docID.String]
			if opts.Threshold > 0 && score < opts.Threshold {
				continue
			}
			var metadata map[string]string
			if metadataJSON.Valid && metadataJSON.String != "" {
				metadata, _ = encoding.DecodeMetadata(metadataJSON.String)
			}
			var acl []string
			if aclJSON.Valid && aclJSON.String != "" {
				_ = json.Unmarshal([]byte(aclJSON.String), &acl)
			}
			out = append(out, core.ScoredEmbedding{
				Embedding: core.Embedding{
					ID:         id,
					Collection: collectionName.String,
					Content:    content,
					DocID:      docID.String,
					Metadata:   metadata,
					ACL:        acl,
				},
				Score: score,
			})
		}
		if err := full.Err(); err != nil {
			_ = full.Close()
			return nil, err
		}
		if err := full.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (db *DB) documentTitleMap(ctx context.Context, docIDs []string) map[string]string {
	if len(docIDs) == 0 {
		return nil
	}
	summaries, err := db.documentSummariesBatch(ctx, docIDs)
	out := make(map[string]string, len(docIDs))
	if err != nil {
		return out
	}
	for _, id := range docIDs {
		if id == "" {
			continue
		}
		if _, seen := out[id]; seen {
			continue
		}
		if doc := summaries[id]; doc != nil {
			out[id] = strings.TrimSpace(doc.Title)
		} else {
			out[id] = ""
		}
	}
	return out
}

// applyKnowledgeLexicalFieldBoosts applies bounded multi-field boosts to
// lexical knowledge chunks whose document title or linked graph entities cover
// query terms (title weighted higher than entities, both above raw body).
func (db *DB) applyKnowledgeLexicalFieldBoosts(ctx context.Context, result *GraphRAGQueryResult, plan RetrievalPlan) {
	if result == nil || len(result.Chunks) <= 1 {
		return
	}
	scorer := knowledgeKeywordFloorOf(ctx).getScorer()
	if scorer == nil {
		synonyms := append(append(append([]string(nil), plan.Keywords...), plan.AlternateQueries...), plan.EntityNames...)
		rq := newRarityQuery(plan.Query, synonyms)
		if rq.empty() {
			return
		}
		scorer = newRarityScorer(rq, nil, 0)
	}

	docIDs := make([]string, 0, len(result.Chunks))
	chunkIDs := make([]string, 0, len(result.Chunks))
	for _, c := range result.Chunks {
		if c.DocumentID != "" {
			docIDs = append(docIDs, c.DocumentID)
		}
		if len(c.Entities) == 0 {
			chunkIDs = append(chunkIDs, c.ID)
		}
	}
	titles := db.documentTitleMap(ctx, docIDs)
	var entityNames map[string][]string
	if len(chunkIDs) > 0 {
		entityNames, _ = db.chunkEntityNamesBatch(ctx, chunkIDs, 16)
	}

	changed := false
	for i := range result.Chunks {
		c := &result.Chunks[i]
		titleCov := 0.0
		if title := titles[c.DocumentID]; title != "" {
			titleCov = scorer.coverage(title).share
		}
		ents := c.Entities
		if len(ents) == 0 && entityNames != nil {
			ents = entityNames[c.ID]
		}
		entCov := 0.0
		if len(ents) > 0 {
			entCov = scorer.coverage(strings.Join(ents, " ")).share
		}
		if titleCov == 0 && entCov == 0 {
			continue
		}
		mult := 1.0 + docTitleBoostWeight*titleCov + docEntityBoost*entCov
		c.Score *= mult
		c.RerankScore = c.Score
		changed = true
	}
	if changed {
		sort.SliceStable(result.Chunks, func(i, j int) bool {
			return result.Chunks[i].Score > result.Chunks[j].Score
		})
	}
}

// applyMemoryLexicalFieldBoosts applies bounded multi-field boosts to lexical
// memory hits whose linked graph entities or title/tags metadata cover query
// terms. Does not boost on project metadata.
func (db *DB) applyMemoryLexicalFieldBoosts(ctx context.Context, hits []MemorySearchHit, scorer *rarityScorer) {
	if len(hits) <= 1 || scorer == nil {
		return
	}
	nodeIDs := make([]string, len(hits))
	for i, h := range hits {
		nodeIDs[i] = memoryGraphNodeID(h.Memory.ID)
	}
	mentioned, err := db.passageEntityIDs(ctx, nodeIDs)
	var entityText map[string]string
	if err == nil && len(mentioned) > 0 {
		entityIDSet := make(map[string]struct{})
		for _, ids := range mentioned {
			for _, id := range ids {
				entityIDSet[id] = struct{}{}
			}
		}
		if len(entityIDSet) > 0 {
			allIDs := sortedKeysFromSet(entityIDSet)
			if nodes, err := db.graph.GetNodesBatch(ctx, allIDs); err == nil {
				entityText = make(map[string]string, len(nodes))
				for _, n := range nodes {
					if n != nil {
						name := strings.TrimSpace(n.Content)
						if name == "" {
							name = entityLabelFromID(n.ID)
						}
						entityText[n.ID] = name
					}
				}
			}
		}
	}

	for i := range hits {
		entCov := 0.0
		if entityText != nil {
			if eids := mentioned[nodeIDs[i]]; len(eids) > 0 {
				names := make([]string, 0, len(eids))
				for _, eid := range eids {
					if name := entityText[eid]; name != "" {
						names = append(names, name)
					}
				}
				if len(names) > 0 {
					entCov = scorer.coverage(strings.Join(names, " ")).share
				}
			}
		}
		metaCov := 0.0
		if metaText := memoryBoostMetaText(hits[i].Memory.Metadata); metaText != "" {
			metaCov = scorer.coverage(metaText).share
		}
		if entCov == 0 && metaCov == 0 {
			continue
		}
		hits[i].Score *= 1.0 + memEntityBoost*entCov + memMetaBoost*metaCov
	}
}

func memoryBoostMetaText(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	var parts []string
	if title, ok := meta["title"].(string); ok && strings.TrimSpace(title) != "" {
		parts = append(parts, strings.TrimSpace(title))
	}
	switch tags := meta["tags"].(type) {
	case string:
		if strings.TrimSpace(tags) != "" {
			parts = append(parts, strings.TrimSpace(tags))
		}
	case []string:
		for _, t := range tags {
			if strings.TrimSpace(t) != "" {
				parts = append(parts, strings.TrimSpace(t))
			}
		}
	case []any:
		for _, raw := range tags {
			if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
	}
	return strings.Join(parts, " ")
}
