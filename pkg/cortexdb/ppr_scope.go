package cortexdb

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/liliang-cn/cortexdb/v2/internal/chunkset"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

// pprScope binds a walk to its eligible passages. Entities are shared: it is
// the mention or the source of a relation that makes an edge available.
type pprScope struct {
	db             *DB
	docs           map[string]bool
	memoryPassages int
	stats          sync.Map // entity id -> pprEntityStats; the hybrid lanes can read concurrently
	passages       map[string]bool
}

type pprScopeKey struct{}

func pprScopeOf(ctx context.Context) *pprScope {
	s, _ := ctx.Value(pprScopeKey{}).(*pprScope)
	return s
}

func (db *DB) withPPRScope(ctx context.Context, collection string, filters *RetrievalFilters, bucket string) (context.Context, error) {
	if pprScopeOf(ctx) != nil {
		return ctx, nil
	}
	var ids []string
	var metadata MetadataFilter
	if filters != nil {
		ids, metadata = filters.DocumentIDs, filters.Metadata
	}
	caller, _ := callerScopeOf(ctx)
	review := db.reviewHiddenPredicateFor(ctx, reviewStatusOf(filters))
	if ctx.Value(minGradeKey{}) == nil && memoryAsOf(ctx).IsZero() && bucket == "" && len(ids) == 0 && len(metadata) == 0 && collection == "" && review == "" && caller.Knowledge == nil && caller.Memory == nil {
		hidden, err := db.hiddenDocuments(ctx, time.Now(), "", nil)
		if err != nil || len(hidden) == 0 {
			return ctx, err
		}
	}
	s := &pprScope{db: db, docs: map[string]bool{}, passages: map[string]bool{}}
	batches := laneIDBatches(ids, 1)
	if len(ids) == 0 {
		batches = [][]string{nil}
	}
	for _, batch := range batches {
		if err := s.loadChunks(ctx, collection, filters, batch); err != nil {
			return ctx, fmt.Errorf("load eligible PPR chunks: %w", err)
		}
	}
	ctx = chunkset.With(ctx, slices.Sorted(maps.Keys(s.passages)))
	if bucket != "" {
		if err := s.loadMemories(ctx, bucket); err != nil {
			return ctx, fmt.Errorf("load eligible PPR memories: %w", err)
		}
	}
	return context.WithValue(ctx, pprScopeKey{}, s), nil
}

func (s *pprScope) loadMemories(ctx context.Context, bucket string) error {
	db := s.db
	permitted, err := db.memoryReadPermitted(ctx, bucket)
	if err != nil || !permitted {
		return err
	}
	rows, err := db.query(ctx, "SELECT id, metadata, created_at FROM messages WHERE session_id=?", bucket)
	if err != nil {
		return err
	}
	return eachRow(rows, func() error {
		var r MemoryRecord
		var raw []byte
		if err := rows.Scan(&r.ID, &raw, &r.CreatedAt); err != nil {
			return err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &r.Metadata); err != nil {
				return fmt.Errorf("decode memory %s: %w", r.ID, err)
			}
		}
		applyMemoryMetadata(&r)
		if db.memoryFilteredBy(ctx, r) == "" {
			s.passages[memoryGraphNodeID(r.ID)] = true
			s.memoryPassages++
		}
		return nil
	})
}

func (s *pprScope) loadChunks(ctx context.Context, collection string, filters *RetrievalFilters, batch []string) error {
	columns := "e.id, e.doc_id"
	from := " FROM embeddings e"
	at := memoryAsOf(ctx)
	checkRecord := ctx.Value(minGradeKey{}) != nil || !at.IsZero()
	var metadata *metadataNode
	if filters != nil {
		var err error
		if metadata, err = filters.Metadata.parse(); err != nil {
			return err
		}
	}
	if checkRecord {
		columns += ", COALESCE(" + s.db.Dialect().JSONTextGuarded("d.metadata", KeyGrade) + ", ''), d.created_at"
	}
	if checkRecord || metadata != nil {
		from += " LEFT JOIN documents d ON d.id=e.doc_id"
	}
	query := "SELECT " + columns + from
	var args []any
	if collection != "" {
		query += " JOIN collections c ON c.id=e.collection_id AND c.name=?"
		args = append(args, collection)
	}
	query += " WHERE e.doc_id IS NOT NULL"
	if metadata != nil {
		where, values := metadata.sql(s.db.Dialect(), "d.metadata")
		query += " AND (" + where + ")"
		args = append(args, values...)
	}
	if len(batch) > 0 {
		marks, values := sqlPlaceholders(batch)
		query += " AND e.doc_id IN (" + marks + ")"
		args = append(args, values...)
	}
	rows, err := s.db.query(ctx, query, args...)
	if err != nil {
		return err
	}
	chunks := map[string][]string{}
	if err := eachRow(rows, func() error {
		var id, doc string
		if checkRecord {
			var grade string
			var created any
			if err := rows.Scan(&id, &doc, &grade, &created); err != nil {
				return err
			}
			saved, ok := storedTime(created)
			if belowMinGrade(ctx, grade) || (!at.IsZero() && ok && saved.After(at)) {
				return nil
			}
		} else if err := rows.Scan(&id, &doc); err != nil {
			return err
		}
		chunks[doc] = append(chunks[doc], id)
		return nil
	}); err != nil {
		return err
	}
	for _, docs := range laneIDBatches(slices.Collect(maps.Keys(chunks)), 1) {
		hidden := s.db.hiddenAmong(ctx, filters, docs)
		for _, doc := range docs {
			if _, denied := hidden[doc]; denied {
				continue
			}
			s.docs[doc] = true
			for _, id := range chunks[doc] {
				s.passages[id] = true
			}
		}
	}
	return nil
}

func (s *pprScope) ownsNode(id string) bool {
	if doc, ok := strings.CutPrefix(id, "doc:"); ok {
		return s.docs[doc]
	}
	return s.passages[id]
}

func (s *pprScope) admitsNode(id string) bool {
	return strings.HasPrefix(id, EntityNodeIDPrefix) || s.ownsNode(id)
}

// A scoped walk needs a visible source for each transition. Structural
// edges inherit their passage's provenance. An inference can also cite
// premises, following the same one-level rule as the collection graph lane.
func (s *pprScope) sourced(e *graph.GraphEdge) bool {
	doc, chunks := edgeProvenance(e)
	if doc != "" || len(chunks) > 0 {
		return s.docs[doc] || slices.ContainsFunc(chunks, func(id string) bool { return s.passages[id] })
	}
	return len(edgeSupports(e)) == 0 && (s.ownsNode(e.FromNodeID) || s.ownsNode(e.ToNodeID))
}

func (s *pprScope) admit(ctx context.Context, _ string, edges []*graph.GraphEdge) ([]*graph.GraphEdge, error) {
	var premises []string
	for _, e := range edges {
		if restsOnPremises(e) {
			premises = append(premises, edgeSupports(e)...)
		}
	}
	supported := map[string]bool{}
	for _, batch := range laneIDBatches(premises, asOfVariables) {
		read, err := s.db.graph.GetEdgesBatch(ctx, batch)
		if err != nil {
			return nil, fmt.Errorf("load PPR edge premises: %w", err)
		}
		for _, e := range read {
			supported[e.ID] = s.admitsNode(e.FromNodeID) && s.admitsNode(e.ToNodeID) && s.sourced(e)
		}
	}
	return slices.DeleteFunc(edges, func(e *graph.GraphEdge) bool {
		if !s.admitsNode(e.FromNodeID) || !s.admitsNode(e.ToNodeID) {
			return true
		}
		if restsOnPremises(e) {
			return slices.ContainsFunc(edgeSupports(e), func(id string) bool { return !supported[id] })
		}
		return !s.sourced(e)
	}), nil
}

func pprStepFilter(ctx context.Context) graph.StepFilter {
	if s := pprScopeOf(ctx); s != nil {
		return s.admit
	}
	return nil
}

type pprEntityStats struct {
	mentions int
	related  bool
	known    bool
}

func (s *pprScope) edges(ctx context.Context, id, direction string) ([]*graph.GraphEdge, error) {
	edges, err := s.db.graph.GetEdges(ctx, id, direction)
	if err != nil {
		return nil, fmt.Errorf("load %s edges at %s: %w", direction, id, err)
	}
	return s.admit(ctx, id, edges)
}

func (s *pprScope) entityStats(ctx context.Context, id string) (pprEntityStats, error) {
	if cached, ok := s.stats.Load(id); ok {
		return cached.(pprEntityStats), nil
	}
	var stats pprEntityStats
	edges, err := s.edges(ctx, id, "both")
	if err != nil {
		return stats, err
	}
	stats.known = len(edges) > 0
	for _, e := range edges {
		if e.ToNodeID == id && e.EdgeType == "mentions" && s.passages[e.FromNodeID] {
			stats.mentions++
		}
		if e.EdgeType != "mentions" && e.EdgeType != "co_occurs" && strings.HasPrefix(e.FromNodeID, EntityNodeIDPrefix) && strings.HasPrefix(e.ToNodeID, EntityNodeIDPrefix) {
			stats.related = true
		}
	}
	s.stats.Store(id, stats)
	return stats, nil
}
