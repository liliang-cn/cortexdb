package cortexdb

// Raising supporting memories and knowledge documents for review when a graph
// edge they asserted is closed by a single-valued rule or an explicit
// supersede (issue #230, step 2).
//
// When "Service deploys_with Kustomize" closes "Service deploys_with Helm",
// the graph is already consistent, but the memory or document that stated
// "we deploy with Helm" stays current until someone reviews and supersedes it.
// Rather than mutating or hiding the original record — review is never
// automatic — each affected live record gets a held ConflictReview node in
// the graph, which surfaces in contract_needs_attention and contract_tally
// with the closing write as its _why.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

const (
	// ConflictReviewNodeType is the graph node_type carried by conflict review
	// findings raised into contract_needs_attention.
	ConflictReviewNodeType = "ConflictReview"
	// ConflictReviewIDPrefix namespaces review finding node ids away from
	// entities, memories, documents, and decisions.
	ConflictReviewIDPrefix = "review:"
	// StateNeedsReviewEdgeClosed marks a ConflictReview raised because an edge
	// the target record supported was closed by a single-valued rule or
	// explicit supersede.
	StateNeedsReviewEdgeClosed = "needs_review:edge_closed"
	// ClosureRuleSingleValued records that an ontology single-valued link rule
	// closed the prior edge.
	ClosureRuleSingleValued = "single_valued_link"
	// ClosureRuleExplicitSupersede records that an explicit supersede closed
	// the prior edge.
	ClosureRuleExplicitSupersede = "explicit_supersede"
)

// RaiseClosedEdgeReviews raises a held ConflictReview node for every live
// memory or knowledge document that supported any edge in closed, with the
// closing write recorded as its _why. Returns the number of review nodes
// written.
//
// Idempotent: review node ids are derived deterministically from
// (target kind, target id, closed edge id, closing edge id). Supporting
// memories that are already superseded or deleted, and records that belong to
// the closing write itself, are skipped.
func (db *DB) RaiseClosedEdgeReviews(ctx context.Context, closed []graph.ClosedEdge) (int, error) {
	if db == nil || len(closed) == 0 {
		return 0, nil
	}

	// Collect entity display names once so reasons read with names rather than
	// raw entity: ids whenever possible.
	entityIDs := make([]string, 0, len(closed)*3)
	for _, ce := range closed {
		entityIDs = append(entityIDs, ce.FromNodeID, ce.ToNodeID, ce.NewToNodeID)
	}
	labels := db.resolveNodeDisplayNames(ctx, orderedUniqueNonEmptyStrings(entityIDs))

	nodes := make([]*graph.GraphNode, 0, len(closed))
	seenReview := map[string]bool{}

	for _, ce := range closed {
		if ce.SupersededBy != "" && ce.ID == ce.SupersededBy {
			continue
		}
		memIDs, docIDs := db.closedEdgeSupporters(ctx, ce)
		if len(memIDs) == 0 && len(docIDs) == 0 {
			continue
		}

		closingMems, closingDoc := closingWriteOwners(ce)
		at := ce.ClosedAt.UTC()
		if at.IsZero() {
			at = time.Now().UTC()
		}
		rule := ClosureRuleExplicitSupersede
		if ce.SchemaID != "" || ce.SchemaVersion > 0 {
			rule = ClosureRuleSingleValued
		}
		why := formatClosedEdgeWhy(ce, labels, rule)

		for _, memID := range memIDs {
			if closingMems[memID] {
				continue
			}
			row, err := db.loadMemoryRow(ctx, memID)
			if err != nil {
				if errors.Is(err, core.ErrNotFound) {
					continue
				}
				return 0, fmt.Errorf("raise closed-edge review for memory %s: %w", memID, err)
			}
			if memorySuperseded(row.record) {
				continue
			}
			reviewID := conflictReviewNodeID("memory", memID, ce.ID, ce.SupersededBy)
			if seenReview[reviewID] {
				continue
			}
			seenReview[reviewID] = true

			content := formatReviewContent("Memory", memID, ce, labels, row.record.Content)
			node, err := db.buildClosedEdgeReviewNode(ctx, reviewID, "memory", memID, content, why, rule, at, ce, closingMems, closingDoc)
			if err != nil {
				return 0, err
			}
			nodes = append(nodes, node)
		}

		for _, docID := range docIDs {
			if closingDoc != "" && docID == closingDoc {
				continue
			}
			reviewID := conflictReviewNodeID("document", docID, ce.ID, ce.SupersededBy)
			if seenReview[reviewID] {
				continue
			}
			seenReview[reviewID] = true

			content := formatReviewContent("Document", docID, ce, labels, "")
			node, err := db.buildClosedEdgeReviewNode(ctx, reviewID, "document", docID, content, why, rule, at, ce, closingMems, closingDoc)
			if err != nil {
				return 0, err
			}
			nodes = append(nodes, node)
		}
	}

	if len(nodes) == 0 {
		return 0, nil
	}
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return 0, fmt.Errorf("raise closed-edge review: init graph schema: %w", err)
	}
	res, err := db.graph.UpsertNodesBatch(ctx, nodes)
	if err != nil {
		return 0, fmt.Errorf("raise closed-edge review: upsert nodes: %w", err)
	}
	if err := res.Err(); err != nil {
		return 0, fmt.Errorf("raise closed-edge review: %w", err)
	}
	return res.SuccessCount, nil
}

func (db *DB) buildClosedEdgeReviewNode(
	ctx context.Context,
	reviewID, targetKind, targetID, content, why, rule string,
	at time.Time,
	ce graph.ClosedEdge,
	closingMems map[string]bool,
	closingDoc string,
) (*graph.GraphNode, error) {
	source := targetKind + ":" + targetID
	meta := map[string]string{
		KeySource:   source,
		KeyProducer: ProducerCompiled,
		KeyGrade:    GradeHeld,
		KeyState:    StateNeedsReviewEdgeClosed,
		KeyAt:       at.Format(time.RFC3339),
		KeyWhy:      why,
	}
	if err := ValidateContract(meta); err != nil {
		return nil, fmt.Errorf("raise closed-edge review: %w", err)
	}

	props := map[string]interface{}{
		"target_kind":      targetKind,
		"target_id":        targetID,
		"closed_edge_id":   ce.ID,
		"closed_from":      ce.FromNodeID,
		"closed_type":      ce.EdgeType,
		"closed_to":        ce.ToNodeID,
		"closure_rule":     rule,
		"closing_producer": ce.Producer,
	}
	if ce.SupersededBy != "" {
		props["closing_edge_id"] = ce.SupersededBy
	}
	if ce.NewToNodeID != "" {
		props["closing_to"] = ce.NewToNodeID
	}
	if ce.SchemaID != "" {
		props["schema_id"] = ce.SchemaID
	}
	if ce.SchemaVersion > 0 {
		props["schema_version"] = ce.SchemaVersion
	}
	if len(closingMems) > 0 {
		ids := make([]string, 0, len(closingMems))
		for id := range closingMems {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		props["closing_memory_ids"] = ids
	}
	if closingDoc != "" {
		props["closing_document_id"] = closingDoc
	}
	for k, v := range meta {
		props[k] = v
	}

	vector, err := db.decisionVector(ctx, content)
	if err != nil {
		return nil, fmt.Errorf("raise closed-edge review: vector: %w", err)
	}
	return &graph.GraphNode{
		ID:         reviewID,
		Vector:     vector,
		Content:    content,
		NodeType:   ConflictReviewNodeType,
		Properties: props,
	}, nil
}

// closedEdgeSupporters extracts deduplicated supporting memory ids and
// knowledge document ids from a closed edge's properties (chunk_ids and
// document_id).
func (db *DB) closedEdgeSupporters(ctx context.Context, ce graph.ClosedEdge) (memoryIDs, docIDs []string) {
	if len(ce.Properties) == 0 {
		return nil, nil
	}
	memSeen := map[string]bool{}
	docSeen := map[string]bool{}
	var chunkIDs []string

	if docID, _ := ce.Properties["document_id"].(string); strings.TrimSpace(docID) != "" {
		docID = strings.TrimSpace(docID)
		docSeen[docID] = true
		docIDs = append(docIDs, docID)
	}
	for _, cid := range stringsFromAny(ce.Properties["chunk_ids"]) {
		if memID, ok := memoryIDFromGraphNode(cid); ok {
			if !memSeen[memID] {
				memSeen[memID] = true
				memoryIDs = append(memoryIDs, memID)
			}
			continue
		}
		chunkIDs = append(chunkIDs, cid)
	}

	if len(chunkIDs) > 0 {
		for _, docID := range db.documentIDsForChunks(ctx, orderedUniqueNonEmptyStrings(chunkIDs)) {
			if !docSeen[docID] {
				docSeen[docID] = true
				docIDs = append(docIDs, docID)
			}
		}
	}
	return memoryIDs, docIDs
}

func (db *DB) documentIDsForChunks(ctx context.Context, chunkIDs []string) []string {
	if len(chunkIDs) == 0 {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(docID string) {
		docID = strings.TrimSpace(docID)
		if docID != "" && !seen[docID] {
			seen[docID] = true
			out = append(out, docID)
		}
	}

	// Primary lookup through the chunk loader (covers vector/knowledge chunks).
	if resp, err := db.GraphRAGTools().GetChunks(ctx, ToolGetChunksRequest{
		ChunkIDs:     chunkIDs,
		DisableGraph: true,
	}); err == nil && resp != nil {
		for _, c := range resp.Chunks {
			add(c.DocumentID)
		}
	}
	// Fallback through graph chunk nodes (covers graph-only chunk nodes carrying
	// document_id in properties).
	if nodes, err := db.graph.GetNodesBatch(ctx, chunkIDs); err == nil {
		for _, n := range nodes {
			if n == nil || n.Properties == nil {
				continue
			}
			if docID, ok := n.Properties["document_id"].(string); ok {
				add(docID)
			}
		}
	}
	return out
}

func closingWriteOwners(ce graph.ClosedEdge) (map[string]bool, string) {
	mems := map[string]bool{}
	docID := ""
	if len(ce.NewProperties) == 0 {
		return mems, docID
	}
	if d, _ := ce.NewProperties["document_id"].(string); strings.TrimSpace(d) != "" {
		docID = strings.TrimSpace(d)
	}
	for _, cid := range stringsFromAny(ce.NewProperties["chunk_ids"]) {
		if memID, ok := memoryIDFromGraphNode(cid); ok {
			mems[memID] = true
		}
	}
	return mems, docID
}

func conflictReviewNodeID(targetKind, targetID, closedEdgeID, closingEdgeID string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(targetKind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(targetID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(closedEdgeID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(closingEdgeID))
	return ConflictReviewIDPrefix + hex.EncodeToString(h.Sum(nil))[:16]
}

func (db *DB) resolveNodeDisplayNames(ctx context.Context, ids []string) map[string]string {
	out := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return out
	}
	nodes, err := db.graph.GetNodesBatch(ctx, ids)
	if err != nil {
		return out
	}
	for _, n := range nodes {
		if n == nil {
			continue
		}
		if name, ok := n.Properties["name"].(string); ok && strings.TrimSpace(name) != "" {
			out[n.ID] = strings.TrimSpace(name)
		} else if strings.TrimSpace(n.Content) != "" {
			out[n.ID] = strings.TrimSpace(n.Content)
		}
	}
	return out
}

func displayLabel(labels map[string]string, id string) string {
	if s := labels[id]; s != "" {
		return s
	}
	return strings.TrimPrefix(id, "entity:")
}

func formatClosedEdgeWhy(ce graph.ClosedEdge, labels map[string]string, rule string) string {
	from := displayLabel(labels, ce.FromNodeID)
	oldTo := displayLabel(labels, ce.ToNodeID)
	var b strings.Builder
	fmt.Fprintf(&b, "Relation %s -[%s]-> %s was closed", from, ce.EdgeType, oldTo)
	if rule == ClosureRuleSingleValued {
		fmt.Fprintf(&b, " by single-valued rule")
		if ce.SchemaID != "" {
			fmt.Fprintf(&b, " (schema %s v%d)", ce.SchemaID, ce.SchemaVersion)
		}
	} else {
		fmt.Fprintf(&b, " by explicit supersede")
	}
	if ce.NewToNodeID != "" {
		fmt.Fprintf(&b, " when %s -[%s]-> %s was written", from, firstNonEmpty(ce.NewEdgeType, ce.EdgeType), displayLabel(labels, ce.NewToNodeID))
	}
	var details []string
	if ce.SupersededBy != "" {
		details = append(details, "edge "+ce.SupersededBy)
	}
	if ce.Producer != "" {
		details = append(details, "producer "+ce.Producer)
	}
	if len(details) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(details, ", "))
	}
	b.WriteByte('.')
	return b.String()
}

func formatReviewContent(kindLabel, targetID string, ce graph.ClosedEdge, labels map[string]string, excerpt string) string {
	from := displayLabel(labels, ce.FromNodeID)
	oldTo := displayLabel(labels, ce.ToNodeID)
	var b strings.Builder
	fmt.Fprintf(&b, "%s %q supported closed relation %s -[%s]-> %s", kindLabel, targetID, from, ce.EdgeType, oldTo)
	if ce.NewToNodeID != "" {
		fmt.Fprintf(&b, " (replaced by %s)", displayLabel(labels, ce.NewToNodeID))
	}
	excerpt = strings.Join(strings.Fields(excerpt), " ")
	if excerpt != "" {
		runes := []rune(excerpt)
		if len(runes) > 140 {
			excerpt = string(runes[:139]) + "…"
		}
		fmt.Fprintf(&b, ": %s", excerpt)
	}
	return b.String()
}
