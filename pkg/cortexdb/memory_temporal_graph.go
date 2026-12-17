package cortexdb

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// saveMemoryGraphWithStats writes the memory node, entities, and entity-to-entity
// relations attached to a SaveMemory call, preserving multi-memory provenance
// on shared open relations and returning observable mutation counts alongside
// the temporally-resolved relations (with text-inferred valid_from/valid_to).
func (db *DB) saveMemoryGraphWithStats(ctx context.Context, req MemorySaveRequest) (*MemoryGraphSyncStats, []ToolRelationInput, error) {
	if len(req.Entities) == 0 && len(req.Relations) == 0 {
		return nil, nil, nil
	}
	tools := db.GraphRAGTools()
	nodeID := memoryGraphNodeID(req.MemoryID)
	grade, _ := gradeOfSave(req)
	if err := db.upsertMemoryNode(ctx, tools, nodeID, req.Content, grade); err != nil {
		return nil, nil, err
	}

	stats := &MemoryGraphSyncStats{}
	mentionedEntityIDs := make(map[string]struct{}, len(req.Entities))
	if len(req.Entities) > 0 {
		entities := make([]ToolEntityInput, 0, len(req.Entities))
		for _, entity := range req.Entities {
			entity.ChunkIDs = appendUniqueString(entity.ChunkIDs, nodeID)
			entities = append(entities, entity)
		}
		entResp, err := tools.UpsertEntities(ctx, ToolUpsertEntitiesRequest{Entities: entities})
		if err != nil {
			return nil, nil, fmt.Errorf("save memory entities: %w", err)
		}
		stats.EntitiesLinked = len(entities)
		if entResp != nil {
			for _, eid := range entResp.EntityNodeIDs {
				if eid != "" {
					mentionedEntityIDs[eid] = struct{}{}
				}
			}
		}
	}

	var resolvedRelations []ToolRelationInput
	if len(req.Relations) > 0 {
		relations := make([]ToolRelationInput, 0, len(req.Relations))
		for _, rel := range req.Relations {
			rel.ChunkIDs = appendUniqueString(rel.ChunkIDs, nodeID)
			// Infer event time from the memory content when the caller did not
			// specify an explicit interval, matching SaveKnowledge behavior.
			if strings.TrimSpace(rel.ValidFrom) == "" && strings.TrimSpace(rel.ValidTo) == "" && strings.TrimSpace(rel.At) == "" && !isWeakPredicate(rel.Type) {
				if from, to, ok := statedEventTime(req.Content, rel.From, rel.To); ok {
					if !from.IsZero() {
						rel.ValidFrom = from.UTC().Format(time.RFC3339)
					}
					if !to.IsZero() {
						rel.ValidTo = to.UTC().Format(time.RFC3339)
					}
				}
			}
			relations = append(relations, rel)
		}
		// Snapshot the incoming explicit/inferred intervals before
		// mergeExistingOpenMemoryRelationProvenance backdates corroborated edges.
		resolvedRelations = append([]ToolRelationInput(nil), relations...)

		// Preserve provenance (chunk_ids) and earliest valid_from from existing
		// open edges when another memory corroborates the same relation.
		db.mergeExistingOpenMemoryRelationProvenance(ctx, relations)

		for _, rel := range relations {
			if strings.TrimSpace(rel.ValidFrom) != "" || strings.TrimSpace(rel.ValidTo) != "" || strings.TrimSpace(rel.At) != "" {
				stats.RelationsTimed++
			}
			var polProps map[string]any
			if strings.EqualFold(strings.TrimSpace(rel.Polarity), RelationPolarityNegative) {
				polProps = map[string]any{RelationPolarityKey: RelationPolarityNegative}
			}
			if isNegativeRelation(rel.Type, polProps) {
				stats.NegativeRelationsWritten++
			}
		}
		relResp, err := tools.UpsertRelations(ctx, ToolUpsertRelationsRequest{Relations: relations})
		if err != nil {
			return nil, nil, fmt.Errorf("save memory relations: %w", err)
		}
		if relResp != nil {
			stats.RelationsWritten = relResp.Written
		}
		// Ensure memory:<id> --mentions--> <endpointID> edges exist for all
		// relation endpoints (including pre-existing entities omitted from req.Entities).
		if err := db.linkMemoryRelationEndpointMentions(ctx, nodeID, relations, mentionedEntityIDs); err != nil {
			return nil, nil, fmt.Errorf("link memory relation mentions: %w", err)
		}
	}
	return stats, resolvedRelations, nil
}

// linkMemoryRelationEndpointMentions writes memory:<id> --mentions--> <entityID>
// edges for any existing relation endpoints not already linked via req.Entities.
func (db *DB) linkMemoryRelationEndpointMentions(ctx context.Context, memoryNodeID string, relations []ToolRelationInput, alreadyMentioned map[string]struct{}) error {
	if len(relations) == 0 {
		return nil
	}
	byName := make(map[string]string, len(relations)*2)
	for _, rel := range relations {
		if strings.TrimSpace(rel.From) != "" {
			byName[rel.From] = graphEntityNodeID(rel.From)
		}
		if strings.TrimSpace(rel.To) != "" {
			byName[rel.To] = graphEntityNodeID(rel.To)
		}
	}
	followed, _ := db.followEntityAliases(ctx, byName)
	compiled, _ := db.activeCompiledOntology(ctx)

	var candidateIDs []string
	seen := make(map[string]struct{}, len(relations)*2)
	addEndpoint := func(raw string) {
		if strings.TrimSpace(raw) == "" {
			return
		}
		epID, err := db.ontologyRelationEndpointNodeID(ctx, compiled, raw)
		if err != nil || epID == "" {
			return
		}
		epID = followAlias(followed, raw, epID)
		if epID == "" {
			return
		}
		if _, done := alreadyMentioned[epID]; done {
			return
		}
		if _, dup := seen[epID]; dup {
			return
		}
		seen[epID] = struct{}{}
		candidateIDs = append(candidateIDs, epID)
	}
	for _, rel := range relations {
		addEndpoint(rel.From)
		addEndpoint(rel.To)
	}
	if len(candidateIDs) == 0 {
		return nil
	}
	existingNodes, err := db.graph.GetNodesBatch(ctx, candidateIDs)
	if err != nil {
		return err
	}
	if len(existingNodes) == 0 {
		return nil
	}
	mentionEdges := make([]*graph.GraphEdge, 0, len(existingNodes))
	for _, n := range existingNodes {
		if n == nil || n.ID == "" {
			continue
		}
		mentionEdges = append(mentionEdges, &graph.GraphEdge{
			ID:         fmt.Sprintf("edge:mention:%s:%s", memoryNodeID, n.ID),
			FromNodeID: memoryNodeID,
			ToNodeID:   n.ID,
			EdgeType:   "mentions",
			Weight:     1.0,
		})
	}
	if len(mentionEdges) == 0 {
		return nil
	}
	res, err := db.graph.UpsertEdgesBatch(ctx, mentionEdges)
	if err != nil {
		return err
	}
	return res.Err()
}

// mergeExistingOpenMemoryRelationProvenance loads existing open edges matching
// the incoming memory relations and unions their chunk_ids so a corroborating
// save does not overwrite earlier provenance. Closed edges (valid_to != "")
// are NOT merged so a re-asserted fact starts a fresh active interval.
func (db *DB) mergeExistingOpenMemoryRelationProvenance(ctx context.Context, relations []ToolRelationInput) {
	if len(relations) == 0 {
		return
	}
	byName := make(map[string]string, len(relations)*2)
	for _, rel := range relations {
		byName[rel.From] = graphEntityNodeID(rel.From)
		byName[rel.To] = graphEntityNodeID(rel.To)
	}
	followed, _ := db.followEntityAliases(ctx, byName)
	compiled, _ := db.activeCompiledOntology(ctx)

	edgeIDs := make([]string, len(relations))
	lookup := make([]string, 0, len(relations))
	seen := make(map[string]struct{}, len(relations))
	for i, rel := range relations {
		if strings.TrimSpace(rel.From) == "" || strings.TrimSpace(rel.To) == "" {
			continue
		}
		fromID, err1 := db.ontologyRelationEndpointNodeID(ctx, compiled, rel.From)
		toID, err2 := db.ontologyRelationEndpointNodeID(ctx, compiled, rel.To)
		if err1 != nil || err2 != nil {
			continue
		}
		fromID = followAlias(followed, rel.From, fromID)
		toID = followAlias(followed, rel.To, toID)
		if fromID == "" || toID == "" {
			continue
		}
		edgeType := firstNonEmpty(rel.Type, "related_to")
		eid := relationEdgeIDWithPolarity(fromID, toID, edgeType, "", rel.Polarity)
		edgeIDs[i] = eid
		if _, ok := seen[eid]; !ok {
			seen[eid] = struct{}{}
			lookup = append(lookup, eid)
		}
	}
	if len(lookup) == 0 {
		return
	}

	holes, args := sqlPlaceholders(lookup)
	rows, err := db.query(ctx, db.Dialect().Rebind(`
		SELECT id, COALESCE(properties, '') FROM graph_edges WHERE id IN (`+holes+`)`), args...)
	if err != nil {
		return
	}
	defer func() { _ = rows.Close() }()

	existingProps := make(map[string]map[string]any, len(lookup))
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			continue
		}
		if raw == "" {
			continue
		}
		var props map[string]any
		if json.Unmarshal([]byte(raw), &props) == nil && props != nil {
			existingProps[id] = props
		}
	}

	for i := range relations {
		props, ok := existingProps[edgeIDs[i]]
		if !ok {
			continue
		}
		// Only inherit provenance/start from an open edge; a previously closed
		// edge is being re-established with its new interval.
		if _, to := eventTimeOf(props); !to.IsZero() {
			continue
		}
		for _, cid := range toStringSlice(props["chunk_ids"]) {
			relations[i].ChunkIDs = appendUniqueString(relations[i].ChunkIDs, cid)
		}
		// Keep the earliest valid_from across corroborating saves of an open
		// relation so re-asserting an ongoing fact today preserves when it
		// originally started.
		if existingFrom, _ := eventTimeOf(props); !existingFrom.IsZero() && strings.TrimSpace(relations[i].At) == "" {
			if strings.TrimSpace(relations[i].ValidFrom) == "" {
				relations[i].ValidFrom = existingFrom.UTC().Format(time.RFC3339)
			} else if incomingFrom, _, err := eventInterval(relations[i].ValidFrom, "", ""); err == nil && !incomingFrom.IsZero() && existingFrom.Before(incomingFrom) {
				relations[i].ValidFrom = existingFrom.UTC().Format(time.RFC3339)
			}
		}
	}
}

// closeSupersededMemoryEdges closes entity-to-entity relation edges whose only
// remaining provenance was the superseded memories, stamping valid_to with
// supersededAt (preserving bitemporal history via graph_edge_history instead
// of deleting). It also writes explicit memory:<new> --supersedes--> memory:<old>
// edges when the old memory has a graph node.
func (db *DB) closeSupersededMemoryEdges(ctx context.Context, req MemorySaveRequest, targets []string, supersededAt time.Time) (closed, preserved, linksWritten int, err error) {
	cleaned := make([]string, 0, len(targets))
	targetSet := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		t := strings.TrimSpace(target)
		if t == "" || t == req.MemoryID {
			continue
		}
		if _, seen := targetSet[t]; seen {
			continue
		}
		targetSet[t] = struct{}{}
		cleaned = append(cleaned, t)
	}
	if len(cleaned) == 0 {
		return 0, 0, 0, nil
	}
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return 0, 0, 0, fmt.Errorf("close superseded memory edges: init schema: %w", err)
	}

	newNodeID := memoryGraphNodeID(req.MemoryID)
	oldNodeIDs := make([]string, 0, len(cleaned))
	oldNodeSet := make(map[string]struct{}, len(cleaned))
	for _, tid := range cleaned {
		nid := memoryGraphNodeID(tid)
		oldNodeIDs = append(oldNodeIDs, nid)
		oldNodeSet[nid] = struct{}{}
	}

	// Check which superseded memories have graph nodes first. A memory without
	// a graph node never wrote memory-backed entity edges or mention links.
	existingOldNodes, err := db.graph.GetNodesBatch(ctx, oldNodeIDs)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("check superseded memory nodes: %w", err)
	}
	if len(existingOldNodes) == 0 {
		return 0, 0, 0, nil
	}

	existingOldNodeIDs := make([]string, 0, len(existingOldNodes))
	for _, n := range existingOldNodes {
		if n != nil && n.ID != "" {
			existingOldNodeIDs = append(existingOldNodeIDs, n.ID)
		}
	}
	if len(existingOldNodeIDs) == 0 {
		return 0, 0, 0, nil
	}

	// Scan live entity<->entity edges whose properties reference any superseded
	// memory node ID in chunk_ids, chunked to stay well under SQLite's 999
	// variable limit. Even when a memory has some `mentions` edges, legacy or
	// externally-saved memories may have written relations referencing entities
	// without corresponding `mentions` links, so we always scan across all
	// existingOldNodeIDs (memories with no graph node already exited above).
	const maxSupersedeLikeBatch = 500
	type candidateEdge struct {
		id, from, to, edgeType string
		weight                 float64
		props                  map[string]any
	}
	var candidates []candidateEdge
	seenEdges := make(map[string]struct{})
	d := db.Dialect()
	for start := 0; start < len(existingOldNodeIDs); start += maxSupersedeLikeBatch {
		end := min(start+maxSupersedeLikeBatch, len(existingOldNodeIDs))
		batch := existingOldNodeIDs[start:end]
		likeClauses := make([]string, 0, len(batch))
		likeArgs := make([]any, 0, len(batch))
		for _, nid := range batch {
			likeClauses = append(likeClauses, `properties LIKE ?`)
			likeArgs = append(likeArgs, `%"`+nid+`"%`)
		}
		querySQL := `
			SELECT id, from_node_id, to_node_id, COALESCE(edge_type, ''), weight, COALESCE(properties, '')
			FROM graph_edges
			WHERE ` + sqldialect.PrefixRangeClause(d, "from_node_id", EntityNodeIDPrefix) + `
			  AND ` + sqldialect.PrefixRangeClause(d, "to_node_id", EntityNodeIDPrefix) + `
			  AND (` + strings.Join(likeClauses, " OR ") + `)`
		rows, qErr := db.query(ctx, querySQL, likeArgs...)
		if qErr != nil {
			return 0, 0, 0, fmt.Errorf("query superseded memory edges: %w", qErr)
		}
		for rows.Next() {
			var c candidateEdge
			var raw string
			if scanErr := rows.Scan(&c.id, &c.from, &c.to, &c.edgeType, &c.weight, &raw); scanErr != nil {
				_ = rows.Close()
				return 0, 0, 0, fmt.Errorf("scan superseded memory edge: %w", scanErr)
			}
			if _, dup := seenEdges[c.id]; dup {
				continue
			}
			if raw == "" {
				continue
			}
			var props map[string]any
			if json.Unmarshal([]byte(raw), &props) != nil || props == nil {
				continue
			}
			seenEdges[c.id] = struct{}{}
			c.props = props
			candidates = append(candidates, c)
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return 0, 0, 0, rErr
		}
		if cErr := rows.Close(); cErr != nil {
			return 0, 0, 0, cErr
		}
	}

	// Batch-load all other supporting memories referenced by candidate edges
	// instead of N+1 loadMemoryRow calls.
	otherMemIDs := make([]string, 0)
	otherMemSeen := make(map[string]struct{})
	for _, c := range candidates {
		for _, cid := range toStringSlice(c.props["chunk_ids"]) {
			if _, isOld := oldNodeSet[cid]; isOld || cid == newNodeID {
				continue
			}
			if otherMemID, isMem := memoryIDFromGraphNode(cid); isMem {
				if _, seen := otherMemSeen[otherMemID]; !seen {
					otherMemSeen[otherMemID] = struct{}{}
					otherMemIDs = append(otherMemIDs, otherMemID)
				}
			}
		}
	}
	otherMemRows, err := db.loadMemoryRowsBatch(ctx, otherMemIDs)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("load corroborating memories: %w", err)
	}
	isOtherMemoryLive := func(memID string) bool {
		record, ok := otherMemRows[memID]
		if !ok {
			return false
		}
		return !memorySupersededAsOf(record, supersededAt) && !memoryExpiredAsOf(record, supersededAt)
	}

	// Index incoming replacement start times by (fromID, normalizedEdgeType) so
	// when a superseding memory writes a replacement relation starting at date
	// D (e.g. 2026-12-16T00:00:00Z), the superseded edge closes cleanly at D
	// instead of mid-day now, keeping [valid_from, valid_to) contiguous with
	// zero single-valued overlap.
	type subjectPred struct{ from, pred string }
	replacementStart := make(map[subjectPred]time.Time)
	if len(req.Relations) > 0 {
		byName := make(map[string]string, len(req.Relations))
		for _, rel := range req.Relations {
			byName[rel.From] = graphEntityNodeID(rel.From)
		}
		followed, _ := db.followEntityAliases(ctx, byName)
		compiled, _ := db.activeCompiledOntology(ctx)
		for _, rel := range req.Relations {
			if strings.TrimSpace(rel.From) == "" {
				continue
			}
			from, _, parseErr := eventInterval(rel.ValidFrom, rel.ValidTo, rel.At)
			if parseErr != nil || from.IsZero() {
				continue
			}
			fromID, err1 := db.ontologyRelationEndpointNodeID(ctx, compiled, rel.From)
			if err1 != nil || fromID == "" {
				continue
			}
			fromID = followAlias(followed, rel.From, fromID)
			pred := strings.ToLower(strings.TrimSpace(firstNonEmpty(rel.Type, "related_to")))
			key := subjectPred{from: fromID, pred: pred}
			if prev, exists := replacementStart[key]; !exists || from.Before(prev) {
				replacementStart[key] = from.UTC()
			}
		}
	}

	toClose := make([]*graph.GraphEdge, 0, len(candidates))
	for _, c := range candidates {
		chunkIDs := toStringSlice(c.props["chunk_ids"])
		if len(chunkIDs) == 0 {
			continue
		}
		touchesOld := false
		hasLiveSupporter := false
		for _, cid := range chunkIDs {
			if _, isOld := oldNodeSet[cid]; isOld {
				touchesOld = true
				continue
			}
			if cid == newNodeID {
				// Re-asserted by the superseding memory itself.
				hasLiveSupporter = true
				continue
			}
			if otherMemID, isMem := memoryIDFromGraphNode(cid); isMem {
				if isOtherMemoryLive(otherMemID) {
					hasLiveSupporter = true
				}
				continue
			}
			// Supported by a non-memory source (e.g., a knowledge chunk).
			hasLiveSupporter = true
		}
		if !touchesOld {
			continue
		}
		// Already ended earlier — leave its existing valid_to untouched.
		fromTime, toTime := eventTimeOf(c.props)
		if !toTime.IsZero() {
			continue
		}
		if hasLiveSupporter {
			preserved++
			continue
		}

		closeTime := supersededAt.UTC()
		if repFrom, ok := replacementStart[subjectPred{from: c.from, pred: strings.ToLower(strings.TrimSpace(c.edgeType))}]; ok {
			if !repFrom.After(closeTime) && (fromTime.IsZero() || !repFrom.Before(fromTime)) {
				closeTime = repFrom
			}
		}
		// Prevent inverted intervals when an edge carried a future-dated valid_from.
		if !fromTime.IsZero() && closeTime.Before(fromTime) {
			closeTime = fromTime
		}
		updatedProps := cloneAnyMap(c.props)
		updatedProps[EventValidToKey] = closeTime.Format(time.RFC3339)
		updatedProps["superseded_by_memory"] = req.MemoryID

		weight := c.weight
		if weight == 0 {
			weight = 1.0
		}
		toClose = append(toClose, &graph.GraphEdge{
			ID:         c.id,
			FromNodeID: c.from,
			ToNodeID:   c.to,
			EdgeType:   c.edgeType,
			Weight:     weight,
			Properties: updatedProps,
		})
	}

	if len(toClose) > 0 {
		res, upsertErr := db.graph.UpsertEdgesBatch(ctx, toClose)
		if upsertErr != nil {
			return 0, preserved, 0, fmt.Errorf("close superseded memory edges: %w", upsertErr)
		}
		if res != nil {
			closed = res.SuccessCount
		}
	}

	// Write explicit memory:<new> --supersedes--> memory:<old> evolution edges
	// for the existing superseded memory graph nodes loaded above.
	if len(existingOldNodes) > 0 {
		tools := db.GraphRAGTools()
		if cur, getErr := db.graph.GetNode(ctx, newNodeID); getErr != nil || cur == nil {
			grade, _ := gradeOfSave(req)
			if err := db.upsertMemoryNode(ctx, tools, newNodeID, req.Content, grade); err != nil {
				return closed, preserved, 0, err
			}
		}
		links := make([]*graph.GraphEdge, 0, len(existingOldNodes))
		stamp := supersededAt.UTC().Format(time.RFC3339)
		for _, oldNode := range existingOldNodes {
			if oldNode == nil || oldNode.ID == "" {
				continue
			}
			links = append(links, &graph.GraphEdge{
				ID:         fmt.Sprintf("edge:memory_supersedes:%s:%s", newNodeID, oldNode.ID),
				FromNodeID: newNodeID,
				ToNodeID:   oldNode.ID,
				EdgeType:   "supersedes",
				Weight:     1.0,
				Properties: map[string]any{
					"superseded_at": stamp,
				},
			})
		}
		if len(links) > 0 {
			res, linkErr := db.graph.UpsertEdgesBatch(ctx, links)
			if linkErr != nil {
				return closed, preserved, 0, fmt.Errorf("write memory supersedes links: %w", linkErr)
			}
			if res != nil {
				linksWritten = res.SuccessCount
			}
		}
	}

	return closed, preserved, linksWritten, nil
}
