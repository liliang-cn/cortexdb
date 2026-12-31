package cortexdb

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// GraphMaintenanceOptions controls the maintenance calls on the graph:
// PruneDanglingMemoryNodes, PruneJunkEntities, ReindexMemoryGraph and
// ClearChunkNodeVectors.
type GraphMaintenanceOptions struct {
	// DryRun reports what would change without writing anything.
	DryRun bool
	// Limit caps how many rows are processed (0 = all).
	Limit int
}

// GraphPruneReport says what a junk-entity prune did, naming every node it
// removed — a deletion justified only by a count is not auditable.
type GraphPruneReport struct {
	Scanned      int      `json:"scanned"`
	Pruned       int      `json:"pruned"`
	EdgesRemoved int      `json:"edges_removed"`
	DryRun       bool     `json:"dry_run"`
	Names        []string `json:"names,omitempty"`
}

// PruneDanglingMemoryNodes retracts memory:<id> graph nodes whose memory row
// no longer exists. Before DeleteMemory retracted the node itself, every
// delete left one behind, so a brain that has ever had memories deleted
// carries nodes that describe nothing readable. Retraction keeps them
// readable as of before the prune, like the junk-entity prune.
func (db *DB) PruneDanglingMemoryNodes(ctx context.Context, opts GraphMaintenanceOptions) (*GraphPruneReport, error) {
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return nil, fmt.Errorf("prune dangling memory nodes: init schema: %w", err)
	}
	// substr offset is 1-based on both dialects; len("memory:") == 7.
	rows, err := db.query(ctx, `
		SELECT id FROM graph_nodes
		WHERE id LIKE 'memory:%'
		  AND substr(id, 8) NOT IN (SELECT id FROM messages)
		ORDER BY id
	`)
	if err != nil {
		return nil, fmt.Errorf("list dangling memory nodes: %w", err)
	}
	report := &GraphPruneReport{DryRun: opts.DryRun}
	var victims []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan dangling memory node: %w", err)
		}
		report.Scanned++
		if opts.Limit > 0 && len(victims) >= opts.Limit {
			continue
		}
		victims = append(victims, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	report.Names = victims
	if opts.DryRun || len(victims) == 0 {
		return report, nil
	}
	nodes, edges, err := db.graph.RetractNodes(graph.WithInvalidation(ctx,
		graph.Invalidation{Reason: graph.ReasonPruned, Producer: producerPruneMemory}), victims)
	if err != nil {
		return report, fmt.Errorf("prune dangling memory nodes: %w", err)
	}
	report.Pruned = nodes
	report.EdgesRemoved = edges
	return report, nil
}

// PruneJunkEntities removes generic entity nodes whose names the current
// extraction rules would never produce.
//
// The old Title Case pattern collected English grammar — real stores grew
// entity nodes named "This", "Only", "Requires", "Measured" — and co-occurrence
// paired each with everything nearby, so every junk node radiated junk edges.
// The extraction fix stops new ones; this retires the stock. Only untyped
// nodes are candidates: a node somebody saved with a type ("host", "Flight")
// was declared, not scraped, and stays whatever its name looks like.
func (db *DB) PruneJunkEntities(ctx context.Context, opts GraphMaintenanceOptions) (*GraphPruneReport, error) {
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return nil, fmt.Errorf("prune junk entities: init schema: %w", err)
	}
	rows, err := db.query(ctx, `
		SELECT id, content FROM graph_nodes
		WHERE `+sqldialect.PrefixRangeClause(db.Dialect(), "id", EntityNodeIDPrefix)+` AND (node_type = ? OR node_type = '' OR node_type IS NULL)
	`, genericEntityNodeType)
	if err != nil {
		return nil, fmt.Errorf("list entity nodes: %w", err)
	}
	type victim struct{ id, name string }
	var victims []victim
	report := &GraphPruneReport{DryRun: opts.DryRun}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan entity node: %w", err)
		}
		report.Scanned++
		if isJunkEntityName(name) {
			victims = append(victims, victim{id: id, name: name})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if opts.Limit > 0 && len(victims) > opts.Limit {
		victims = victims[:opts.Limit]
	}

	sort.Slice(victims, func(i, j int) bool { return victims[i].name < victims[j].name })
	for _, v := range victims {
		report.Names = append(report.Names, v.name)
	}
	report.Pruned = len(victims)
	if opts.DryRun {
		return report, nil
	}

	// Through RetractNodes rather than two DELETEs, so a pruned junk entity is
	// still readable as of before the prune. Pruning is exactly the operation
	// somebody wants to look back at: it deletes on a heuristic, and the
	// question afterwards is always "what did it take".
	ids := make([]string, 0, len(victims))
	for _, v := range victims {
		ids = append(ids, v.id)
	}
	_, edges, err := db.graph.RetractNodes(graph.WithInvalidation(ctx,
		graph.Invalidation{Reason: graph.ReasonPruned, Producer: producerPruneJunk}), ids)
	if err != nil {
		return report, fmt.Errorf("prune junk entities: %w", err)
	}
	report.EdgesRemoved += edges
	return report, nil
}

// isJunkEntityName reports whether a stored entity name would be rejected by
// the extraction rules today: empty, too short, or grammar all the way through.
func isJunkEntityName(name string) bool {
	name = strings.TrimSpace(name)
	if len([]rune(name)) < 2 {
		return true
	}
	return allStopwords(name)
}

// GraphReindexReport summarizes a memory-graph backfill pass.
type GraphReindexReport struct {
	Memories     int  `json:"memories"`
	Indexed      int  `json:"indexed"`
	Skipped      int  `json:"skipped"`
	EntitiesSeen int  `json:"entities_seen"`
	DryRun       bool `json:"dry_run"`
}

// maxReindexEntitiesPerMemory bounds how many extracted entities one memory may
// assert. Past that the memory is a survey, and wiring it to everything it
// glances at makes every entity's neighbourhood into the same soup.
const maxReindexEntitiesPerMemory = 12

// ReindexMemoryGraph gives stored memories the graph presence new saves get.
//
// Memories saved before they had graph nodes — or without explicit entities —
// are unreachable through entity_names: the edges recall would walk were never
// written. This pass extracts entities from each memory's text with the current
// rules and writes the same memory-node-plus-mentions shape SaveMemory now
// writes, so the backlog becomes reachable the same way new memories are.
// Idempotent: everything it writes is an upsert keyed on stable ids.
func (db *DB) ReindexMemoryGraph(ctx context.Context, opts GraphMaintenanceOptions) (*GraphReindexReport, error) {
	memories, err := db.ListAllMemories(ctx)
	if err != nil {
		return nil, fmt.Errorf("reindex memory graph: %w", err)
	}
	if opts.Limit > 0 && len(memories) > opts.Limit {
		memories = memories[:opts.Limit]
	}
	report := &GraphReindexReport{Memories: len(memories), DryRun: opts.DryRun}
	tools := db.GraphRAGTools()
	for _, m := range memories {
		extracted := extractCorpusEntities(m.Content)
		if len(extracted) == 0 {
			report.Skipped++
			continue
		}
		if len(extracted) > maxReindexEntitiesPerMemory {
			extracted = extracted[:maxReindexEntitiesPerMemory]
		}
		report.EntitiesSeen += len(extracted)
		if opts.DryRun {
			report.Indexed++
			continue
		}
		nodeID := memoryGraphNodeID(m.ID)
		if err := db.upsertMemoryNode(ctx, tools, nodeID, m.Content, m.Grade); err != nil {
			return report, fmt.Errorf("memory %q: %w", m.ID, err)
		}
		entities := make([]ToolEntityInput, 0, len(extracted))
		for _, e := range extracted {
			entities = append(entities, ToolEntityInput{
				Name:     e.Name,
				Type:     e.Type,
				ChunkIDs: []string{nodeID},
			})
		}
		if _, err := tools.UpsertEntities(ctx, ToolUpsertEntitiesRequest{Entities: entities}); err != nil {
			return report, fmt.Errorf("memory %q entities: %w", m.ID, err)
		}
		report.Indexed++
	}
	return report, nil
}
