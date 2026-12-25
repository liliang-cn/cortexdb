package cortexdb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
	"github.com/liliang-cn/cortexdb/v2/pkg/observability"
)

const (
	defaultKnowledgeMemoryTopKMemories    = 5
	defaultKnowledgeMemoryTopKKnowledge   = 4
	defaultKnowledgeMemoryMaxMemoryChars  = 1200
	defaultKnowledgeMemoryMaxFacts        = 6
	defaultKnowledgeMemoryMaxThemes       = 6
	defaultKnowledgeMemoryMaxSummaryChars = 320
)

// KnowledgeMemory exposes CortexDB as a higher-level memory, knowledge, and graph facade.
type KnowledgeMemory struct {
	db *DB
}

// KnowledgeMemory returns the high-level memory/knowledge facade over memory, knowledge, graph, and context packing APIs.
func (db *DB) KnowledgeMemory() *KnowledgeMemory {
	return &KnowledgeMemory{db: db}
}

// Remember stores one episodic memory item.
func (b *KnowledgeMemory) Remember(ctx context.Context, req KnowledgeMemoryRememberRequest) (*KnowledgeMemoryRememberResponse, error) {
	return b.db.SaveMemory(ctx, req)
}

// Recall retrieves a fused memory and knowledge view plus a packed context.
func (b *KnowledgeMemory) Recall(ctx context.Context, req KnowledgeMemoryRecallRequest) (*KnowledgeMemoryRecallResponse, error) {
	req = normalizeKnowledgeMemoryRecallRequest(req)
	query := resolveKnowledgeMemoryQuery(req.Query, req.Plan, req.EntityNames)
	if strings.TrimSpace(query) == "" {
		return nil, ErrEmptyText
	}

	ctx, err := withMinMemoryGrade(ctx, req.MinGrade)
	if err != nil {
		return nil, err
	}
	// Kept on the context: graph facts and knowledge answer at it too.
	ctx, err = withMemoryAsOf(ctx, req.AsOf)
	if err != nil {
		return nil, err
	}
	ctx = withDocSummaryMemo(withRecallProject(ctx, req.Project, query))
	resp := &KnowledgeMemoryRecallResponse{Query: query}
	// The account is kept whenever somebody will read it: the caller asked,
	// or the call is being recorded (a trace, the recall log).
	var ex *recallExplainer
	if req.Explain || observability.CallFrom(ctx) != nil || b.db.recallLogOn() {
		ctx, ex = withRecallExplainer(ctx)
	}
	start := time.Now()
	// With an embedder, the two searches below are the vector stage, and the
	// recall walks the graph once from both of their hits (recallWalk).
	walks := b.db.recallWalks(req)

	var (
		memoryResp    *MemorySearchResponse
		memErr        error
		knowledgeResp *KnowledgeSearchResponse
		knErr         error
	)
	runMemory := func(sctx context.Context) (*MemorySearchResponse, error) {
		done := observability.Time(sctx, "memory-search")
		r, err := b.db.SearchMemory(sctx, MemorySearchRequest{
			Query:            query,
			UserID:           req.UserID,
			SessionID:        req.SessionID,
			Scope:            req.Scope,
			Namespace:        req.Namespace,
			Project:          req.Project,
			TopK:             req.TopKMemories,
			Keywords:         req.Keywords,
			AlternateQueries: req.AlternateQueries,
			RetrievalMode:    req.RetrievalMode,
			Plan:             req.Plan,
			PPR:              req.PPR,
			DisableGraph:     req.DisableGraph,
			skipWalk:         walks,
			MinGrade:         req.MinGrade,
			AsOf:             req.AsOf,
		})
		done()
		return r, err
	}
	runKnowledge := func(sctx context.Context) (*KnowledgeSearchResponse, error) {
		done := observability.Time(sctx, "knowledge-search")
		r, err := b.db.SearchKnowledge(sctx, KnowledgeSearchRequest{
			Query:               query,
			Collection:          req.Collection,
			Project:             req.Project,
			TopK:                req.TopKKnowledge,
			MaxHops:             req.MaxHops,
			MaxRelatedChunks:    req.MaxRelatedChunks,
			MaxContextChunks:    req.MaxContextChunks,
			MaxContextChars:     req.MaxContextChars,
			PerDocumentLimit:    req.PerDocumentLimit,
			ChunkWindow:         req.ChunkWindow,
			EntityNames:         req.EntityNames,
			Keywords:            req.Keywords,
			AlternateQueries:    req.AlternateQueries,
			RetrievalMode:       req.RetrievalMode,
			DisableGraph:        req.DisableGraph,
			GraphLight:          req.GraphLight,
			MaxExpansionSeeds:   req.MaxExpansionSeeds,
			MaxTraversalNodes:   req.MaxTraversalNodes,
			MaxEntitiesPerChunk: req.MaxEntitiesPerChunk,
			Plan:                req.Plan,
			PPR:                 req.PPR,
			skipWalk:            walks,
		})
		done()
		return r, err
	}

	switch {
	case !req.DisableMemory && !req.DisableKnowledge:
		searchCtx, cancelSearch := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					memErr = fmt.Errorf("recall memory panic: %v", r)
					cancelSearch()
				}
			}()
			memoryResp, memErr = runMemory(searchCtx)
			if memErr != nil {
				cancelSearch()
			}
		}()
		knowledgeResp, knErr = runKnowledge(searchCtx)
		if knErr != nil {
			cancelSearch()
		}
		wg.Wait()
		cancelSearch()
	case !req.DisableMemory:
		memoryResp, memErr = runMemory(ctx)
	case !req.DisableKnowledge:
		knowledgeResp, knErr = runKnowledge(ctx)
	}

	if memErr != nil || knErr != nil {
		if memErr != nil && (!errors.Is(memErr, context.Canceled) || ctx.Err() != nil || knErr == nil) {
			return nil, memErr
		}
		return nil, knErr
	}
	if memoryResp != nil {
		resp.MemoryPlan = memoryResp.Plan
		resp.MemoryDecision = memoryResp.Decision
		resp.Memories = memoryResp.Results
		resp.Degraded = addDegraded(resp.Degraded, memoryResp.Degraded...)
	}
	if knowledgeResp != nil {
		if walks {
			// Before the grade and as_of filters, so what the walk brings in
			// is filtered like everything else.
			doneWalk := observability.Time(ctx, "graph-walk")
			names, err := b.recallWalk(ctx, req, query, memoryResp, knowledgeResp)
			doneWalk()
			if err != nil {
				return nil, err
			}
			resp.GraphEntities = names
			if memoryResp != nil {
				resp.MemoryDecision = memoryResp.Decision
				resp.Memories = memoryResp.Results
			}
		}
		if req.MinGrade != "" {
			keepKnowledgeAtGrade(ctx, knowledgeResp)
		}
		if at := memoryAsOf(ctx); !at.IsZero() {
			if err := b.db.keepKnowledgeAsOf(ctx, knowledgeResp, at); err != nil {
				return nil, err
			}
		}
		resp.KnowledgePlan = knowledgeResp.Plan
		resp.KnowledgeDecision = knowledgeResp.Decision
		resp.Knowledge = knowledgeResp.Results
		resp.Chunks = knowledgeResp.Chunks
		resp.Degraded = addDegraded(resp.Degraded, knowledgeResp.Degraded...)
	}

	if walks && req.DisableKnowledge && memoryResp != nil {
		doneWalk := observability.Time(ctx, "graph-walk")
		names, err := b.recallWalk(ctx, req, query, memoryResp, nil)
		doneWalk()
		if err != nil {
			return nil, err
		}
		resp.GraphEntities = names
		resp.MemoryDecision = memoryResp.Decision
		resp.Memories = memoryResp.Results
	}

	// Last, over the finished lists: what was said of these records before.
	resp.Memories = b.db.applyMemoryMarks(ctx, query, resp.Memories)
	if knowledgeResp != nil {
		b.db.applyKnowledgeMarks(ctx, query, knowledgeResp, req.TopKKnowledge, req.ChunkWindow, req.MaxContextChars)
		resp.Knowledge, resp.Chunks = knowledgeResp.Results, knowledgeResp.Chunks
	}

	resp.Entities = KnowledgeMemoryCollectEntities(req.EntityNames, resp.Memories, resp.Knowledge, resp.Chunks)
	// Fold edge-accurate graph traversal into recall so relational questions are
	// answered from graph edges, not just lexical chunk text.
	// The walk's entities lead, best first, when the searches walked the
	// graph from their hits (#272): they are what the graph ranked, where
	// resp.Entities is every name the hits mention, in name order.
	graphSeeds := append([]string{}, req.EntityNames...)
	if knowledgeResp != nil {
		graphSeeds = append(graphSeeds, knowledgeResp.GraphEntities...)
	} else if memoryResp != nil {
		graphSeeds = append(graphSeeds, memoryResp.GraphEntities...)
	}
	graphSeeds = append(graphSeeds, resp.Entities...)
	// The graph is shared across collections and users and its edges carry
	// no scope, so a confined caller gets no facts from it: an edge one
	// tenant's document put there would answer another tenant's recall.
	if _, confined := callerScopeOf(ctx); !confined {
		doneFacts := observability.Time(ctx, "graph-facts")
		resp.GraphFacts = b.collectGraphFacts(ctx, query, req.EntityNames, graphSeeds)
		doneFacts()
	}
	// Like graph facts, profiles come from the shared graph, which carries
	// no scope, so a confined caller gets none.
	if req.MaxProfileChars >= 0 && profilesServed(ctx) && memoryAsOf(ctx).IsZero() {
		doneProfiles := observability.Time(ctx, "entity-profiles")
		profiles, err := b.recallProfiles(ctx, query, req.EntityNames)
		doneProfiles()
		if err != nil {
			return nil, err
		}
		resp.Profiles = profiles
	}
	resp.ContextPack = buildKnowledgeMemoryContextPack(query, resp.Memories, knowledgeResp, resp.Entities, resp.GraphFacts, resp.Profiles, req.MaxProfileChars, req.MaxMemoryItems, req.MaxMemoryChars)
	if len(resp.Entities) == 0 {
		resp.Entities = resp.ContextPack.Entities
	}
	var explain *RecallExplain
	if ex != nil {
		explain = ex.build(req, resp)
		if req.Explain {
			resp.Explain = explain
		}
	}
	observability.NoteRecall(ctx, observability.RecallNote{
		Tool:         "knowledge_memory_recall",
		Hits:         len(resp.Memories) + len(resp.Knowledge),
		Degraded:     resp.Degraded,
		FloorDropped: ex.floorDrops(),
		Explain:      explain,
	})
	b.db.logRecall(ctx, "knowledge_memory_recall", req, resp, explain, time.Since(start))
	if strings.EqualFold(strings.TrimSpace(req.Detail), RecallDetailIndex) {
		indexRecall(resp)
	}
	return resp, nil
}

// BuildContextPack returns the same fused retrieval response as Recall, centered on the assembled context pack.
func (b *KnowledgeMemory) BuildContextPack(ctx context.Context, req KnowledgeMemoryBuildContextPackRequest) (*KnowledgeMemoryBuildContextPackResponse, error) {
	return b.Recall(ctx, req)
}

// PromoteToKnowledge promotes one or more memory records into durable knowledge.
func (b *KnowledgeMemory) PromoteToKnowledge(ctx context.Context, req KnowledgeMemoryPromoteToKnowledgeRequest) (*KnowledgeMemoryPromoteToKnowledgeResponse, error) {
	memoryIDs := orderedUniqueNonEmptyStrings(req.MemoryIDs)
	if len(memoryIDs) == 0 {
		return nil, fmt.Errorf("memory_ids are required")
	}

	memories := make([]MemoryRecord, 0, len(memoryIDs))
	contentParts := make([]string, 0, len(memoryIDs))
	sourceScopes := make([]string, 0, len(memoryIDs))
	for _, memoryID := range memoryIDs {
		memoryResp, err := b.db.GetMemory(ctx, MemoryGetRequest{MemoryID: memoryID})
		if err != nil {
			return nil, err
		}
		// A memory outside the caller scope is answered as a missing one.
		if ok, err := b.db.memoryReadPermitted(ctx, memoryResp.Memory.SessionID); err != nil {
			return nil, err
		} else if !ok {
			return nil, core.ErrNotFound
		}
		// Promoted, a memory the gate hides would be served as knowledge
		// before anyone accepts it.
		if b.db.memoryUnreviewed(memoryResp.Memory) {
			return nil, fmt.Errorf("memory %s is %s: the review gate promotes no memory before it is accepted", memoryID, memoryResp.Memory.ReviewStatus)
		}
		memories = append(memories, memoryResp.Memory)
		contentParts = append(contentParts, strings.TrimSpace(memoryResp.Memory.Content))
		sourceScopes = append(sourceScopes, strings.TrimSpace(memoryResp.Memory.Scope))
	}

	joinWith := req.JoinWith
	if joinWith == "" {
		joinWith = "\n\n"
	}

	metadata := cloneStringMap(req.Metadata)
	if metadata == nil {
		metadata = map[string]string{}
	}
	metadata["knowledge_memory_source_memory_ids"] = strings.Join(memoryIDs, ",")
	metadata["knowledge_memory_source_memory_scopes"] = strings.Join(uniqueSortedStrings(sourceScopes), ",")

	knowledgeID := strings.TrimSpace(req.KnowledgeID)
	if knowledgeID == "" {
		knowledgeID = "knowledge:" + uuid.NewString()
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = compactTitle(strings.Join(contentParts, " "))
	}

	saveResp, err := b.db.SaveKnowledge(ctx, KnowledgeSaveRequest{
		KnowledgeID:  knowledgeID,
		Title:        title,
		Content:      strings.Join(contentParts, joinWith),
		SourceURL:    req.SourceURL,
		Author:       req.Author,
		Collection:   req.Collection,
		ChunkSize:    req.ChunkSize,
		ChunkOverlap: req.ChunkOverlap,
		Metadata:     metadata,
		Entities:     req.Entities,
		Relations:    req.Relations,
	})
	if err != nil {
		return nil, err
	}

	return &KnowledgeMemoryPromoteToKnowledgeResponse{
		Knowledge:       saveResp.Knowledge,
		Memories:        memories,
		DocumentNodeID:  saveResp.DocumentNodeID,
		EntityNodeIDs:   saveResp.EntityNodeIDs,
		RelationEdgeIDs: saveResp.RelationEdgeIDs,
	}, nil
}

// ExpandEntityContext expands graph context around entity nodes and builds a chunk context pack.
func (b *KnowledgeMemory) ExpandEntityContext(ctx context.Context, req KnowledgeMemoryExpandEntityContextRequest) (*KnowledgeMemoryExpandEntityContextResponse, error) {
	entityNodeIDs, entityNames, err := b.resolveEntityInputs(ctx, req.EntityIDs, req.EntityNames)
	if err != nil {
		return nil, err
	}
	if len(entityNodeIDs) == 0 {
		return nil, fmt.Errorf("entity_ids or entity_names are required")
	}
	if req.MaxHops <= 0 {
		req.MaxHops = 2
	}
	if req.TopKChunks <= 0 {
		req.TopKChunks = 8
	}

	expandResp, err := b.db.GraphRAGTools().ExpandGraph(ctx, ToolExpandGraphRequest{
		NodeIDs:   entityNodeIDs,
		MaxHops:   req.MaxHops,
		EdgeTypes: req.EdgeTypes,
		NodeTypes: req.NodeTypes,
		Limit:     req.Limit,
	})
	if err != nil {
		return nil, err
	}

	searchResp, err := b.db.GraphRAGTools().SearchChunksByEntities(ctx, ToolSearchChunksByEntitiesRequest{
		EntityNames: entityNames,
		TopK:        req.TopKChunks,
		MaxHops:     req.MaxHops,
	})
	if err != nil {
		return nil, err
	}

	var profiles []EntityProfile
	if req.MaxProfileChars >= 0 && profilesServed(ctx) {
		for _, id := range entityNodeIDs {
			p, err := b.EntityProfile(ctx, id, true, true)
			if err != nil {
				return nil, err
			}
			if p != nil {
				profiles = append(profiles, *p)
			}
		}
	}

	chunkIDs := make([]string, 0, len(searchResp.Chunks))
	chunks := make([]GraphRAGChunkResult, 0, len(searchResp.Chunks))
	for _, chunk := range searchResp.Chunks {
		chunkIDs = append(chunkIDs, chunk.ID)
		chunks = append(chunks, GraphRAGChunkResult{
			ID:          chunk.ID,
			DocumentID:  chunk.DocumentID,
			Content:     chunk.Content,
			Score:       chunk.Score,
			BaseScore:   chunk.Score,
			RerankScore: chunk.Score,
			Entities:    chunk.Entities,
		})
	}

	contextSection := ""
	if len(chunkIDs) > 0 {
		contextResp, err := b.db.GraphRAGTools().BuildContext(ctx, ToolBuildContextRequest{
			ChunkIDs:            chunkIDs,
			MaxContextChunks:    req.MaxContextChunks,
			MaxContextChars:     req.MaxContextChars,
			PerDocumentLimit:    req.PerDocumentLimit,
			ChunkWindow:         req.ChunkWindow,
			RetrievalMode:       req.RetrievalMode,
			DisableGraph:        req.DisableGraph,
			GraphLight:          req.GraphLight,
			MaxEntitiesPerChunk: req.MaxEntitiesPerChunk,
		})
		if err != nil {
			return nil, err
		}
		chunks = contextResp.Chunks
		contextSection = contextResp.Context
	}

	inPack := map[string]bool{}
	for _, id := range chunkIDs {
		inPack[id] = true
	}
	profileText, profileChunks := renderProfiles(profiles, req.MaxProfileChars, inPack)
	contextPack := KnowledgeMemoryContextPackFromSections(strings.Join(entityNames, " "), []KnowledgeMemoryContextSection{
		{
			Kind:      "profiles",
			Title:     "Entity profiles",
			Text:      profileText,
			SourceIDs: profileChunks,
		},
		{
			Kind:      "graph",
			Title:     "Graph",
			Text:      contextSection,
			SourceIDs: orderedUniqueNonEmptyStrings(chunkIDs),
		},
	}, nil, nil, chunkIDs, entityNames)

	return &KnowledgeMemoryExpandEntityContextResponse{
		EntityNodeIDs: entityNodeIDs,
		Nodes:         expandResp.Nodes,
		Edges:         expandResp.Edges,
		Chunks:        chunks,
		Profiles:      profiles,
		ContextPack:   contextPack,
	}, nil
}

// Neighbors returns the graph neighbors around one node or entity.
func (b *KnowledgeMemory) Neighbors(ctx context.Context, req KnowledgeMemoryNeighborsRequest) (*KnowledgeMemoryNeighborsResponse, error) {
	nodeID := strings.TrimSpace(req.NodeID)
	if nodeID == "" {
		nodeID = resolveEntityNodeID("", req.EntityName)
	}
	if nodeID == "" {
		return nil, fmt.Errorf("node_id or entity_name is required")
	}

	// This traverses the graph directly rather than through ExpandGraph, so it
	// needs its own interface expansion to answer "neighbours of type
	// Facility" the same way.
	nodeTypes, err := b.db.expandOntologyTypeFilter(ctx, req.NodeTypes)
	if err != nil {
		return nil, err
	}
	resp := &KnowledgeMemoryNeighborsResponse{ResolvedNodeID: nodeID, Neighbors: []*graph.GraphNode{}}
	served, err := b.db.servedSeeds(ctx, []string{nodeID})
	if err != nil {
		return nil, err
	}
	if len(served) == 0 {
		return resp, nil
	}
	// Under a caller scope the walk takes only the nodes and edges the
	// caller is served (walkAdmit), so the limit counts those alone.
	neighbors, err := b.db.Graph().Neighbors(ctx, nodeID, graph.TraversalOptions{
		MaxDepth:  req.MaxDepth,
		EdgeTypes: req.EdgeTypes,
		NodeTypes: nodeTypes,
		Direction: req.Direction,
		Limit:     req.Limit,
		Admit:     b.db.walkAdmit(ctx),
		TypeOf:    b.db.servedTypeOf(ctx),
	})
	if err != nil {
		return nil, err
	}
	// The chunk and document nodes of an expired document are not
	// neighbors of anything: the gate applies to the graph as to the chunks.
	// The walk filtered on the type each node is served with (servedTypeOf).
	resp.Neighbors, _ = b.db.withoutExpiredDocuments(ctx, neighbors, nil, nil)
	return resp, nil
}

// ShortestPath resolves and traverses the shortest path between two nodes or entities.
func (b *KnowledgeMemory) ShortestPath(ctx context.Context, req KnowledgeMemoryShortestPathRequest) (*KnowledgeMemoryShortestPathResponse, error) {
	fromID := strings.TrimSpace(req.FromNodeID)
	if fromID == "" {
		fromID = resolveEntityNodeID("", req.FromEntityName)
	}
	toID := strings.TrimSpace(req.ToNodeID)
	if toID == "" {
		toID = resolveEntityNodeID("", req.ToEntityName)
	}
	if fromID == "" || toID == "" {
		return nil, fmt.Errorf("from_node_id/to_node_id or from_entity_name/to_entity_name are required")
	}

	// An endpoint the caller's scope hides answers as one that does not
	// exist, with the graph's own answers for it.
	served, err := b.db.servedSeeds(ctx, []string{fromID, toID})
	if err != nil {
		return nil, err
	}
	if len(served) < 2 {
		if fromID == toID {
			return nil, fmt.Errorf("node not found: %s", fromID)
		}
		return nil, fmt.Errorf("no path found from %s to %s", fromID, toID)
	}
	// Under a caller scope the search takes only the nodes and edges the
	// caller is served (walkAdmit): the path is the shortest of the
	// caller's part of the graph, or none, whatever shorter one runs
	// through what the scope hides.
	path, err := b.db.Graph().ShortestPathAdmitting(ctx, fromID, toID, b.db.walkAdmit(ctx))
	if err != nil {
		return nil, err
	}
	// A path through a node of an expired document, or over an edge only
	// expired documents back, is not returned: the answer is the one the
	// graph gives when there is none. Without a caller scope the search
	// runs on the stored graph, so a longer live path is not looked for
	// until the sweep.
	nodes, edges := b.db.withoutExpiredDocuments(ctx, path.Nodes, path.Edges, nil)
	if len(nodes) != len(path.Nodes) || len(edges) != len(path.Edges) {
		return nil, fmt.Errorf("no path found from %s to %s", fromID, toID)
	}
	path.Nodes, path.Edges = nodes, edges

	return &KnowledgeMemoryShortestPathResponse{
		FromNodeID: fromID,
		ToNodeID:   toID,
		Path:       path,
	}, nil
}

// Reflect retrieves relevant context and synthesizes a structured reflection.
func (b *KnowledgeMemory) Reflect(ctx context.Context, req KnowledgeMemoryReflectRequest) (*KnowledgeMemoryReflectResponse, error) {
	recallResp, err := b.Recall(ctx, req.Recall)
	if err != nil {
		return nil, err
	}

	input := KnowledgeMemoryReflectInput{Recall: *recallResp}
	reflector := b.db.KnowledgeMemoryReflector
	var reflection *KnowledgeMemoryReflection
	if reflector != nil {
		reflection, err = reflector.Reflect(ctx, req, input)
		if err != nil {
			return nil, err
		}
	} else {
		reflection = deterministicKnowledgeMemoryReflection(req, input)
	}
	if reflection == nil {
		return nil, fmt.Errorf("KnowledgeMemory reflector returned nil reflection")
	}

	reflection.SourceMemoryIDs = uniqueSortedStrings(append(reflection.SourceMemoryIDs, recallResp.ContextPack.MemoryIDs...))
	reflection.SourceKnowledgeIDs = uniqueSortedStrings(append(reflection.SourceKnowledgeIDs, recallResp.ContextPack.KnowledgeIDs...))
	reflection.SourceChunkIDs = uniqueSortedStrings(append(reflection.SourceChunkIDs, recallResp.ContextPack.ChunkIDs...))
	reflection.Entities = uniqueSortedStrings(append(reflection.Entities, recallResp.Entities...))
	if reflection.ContextPack.Text == "" {
		reflection.ContextPack = recallResp.ContextPack
	}

	return &KnowledgeMemoryReflectResponse{
		Reflection: *reflection,
		Recall:     *recallResp,
	}, nil
}

// Consolidate reflects over relevant context, stores a summary memory, and can optionally promote it to knowledge.
func (b *KnowledgeMemory) Consolidate(ctx context.Context, req KnowledgeMemoryConsolidateRequest) (*KnowledgeMemoryConsolidateResponse, error) {
	reflectResp, err := b.Reflect(ctx, req.Reflect)
	if err != nil {
		return nil, err
	}
	summary := strings.TrimSpace(reflectResp.Reflection.Summary)
	if summary == "" {
		return nil, fmt.Errorf("reflection summary is empty")
	}

	memoryID := strings.TrimSpace(req.MemoryID)
	if memoryID == "" {
		memoryID = uuid.NewString()
	}

	metadata := cloneAnyMap(req.Metadata)
	metadata["knowledge_memory_summary"] = true
	metadata["knowledge_memory_themes"] = append([]string(nil), reflectResp.Reflection.Themes...)
	metadata["knowledge_memory_entities"] = append([]string(nil), reflectResp.Reflection.Entities...)
	metadata["knowledge_memory_source_memory_ids"] = append([]string(nil), reflectResp.Reflection.SourceMemoryIDs...)
	metadata["knowledge_memory_source_knowledge_ids"] = append([]string(nil), reflectResp.Reflection.SourceKnowledgeIDs...)
	metadata["knowledge_memory_source_chunk_ids"] = append([]string(nil), reflectResp.Reflection.SourceChunkIDs...)

	saveResp, err := b.Remember(ctx, KnowledgeMemoryRememberRequest{
		MemoryID:   memoryID,
		UserID:     firstNonEmpty(req.UserID, req.Reflect.Recall.UserID),
		SessionID:  firstNonEmpty(req.SessionID, req.Reflect.Recall.SessionID),
		Scope:      firstNonEmpty(req.Scope, req.Reflect.Recall.Scope),
		Namespace:  firstNonEmpty(req.Namespace, req.Reflect.Recall.Namespace),
		Role:       firstNonEmpty(req.Role, "summary"),
		Content:    summary,
		Metadata:   metadata,
		Importance: req.Importance,
		TTLSeconds: req.TTLSeconds,
	})
	if err != nil {
		return nil, err
	}

	var knowledge *KnowledgeRecord
	if req.PromoteToKnowledge || req.Promotion != nil {
		promotionReq := KnowledgeMemoryPromoteToKnowledgeRequest{}
		if req.Promotion != nil {
			promotionReq = *req.Promotion
		}
		if len(promotionReq.MemoryIDs) == 0 {
			promotionReq.MemoryIDs = []string{saveResp.Memory.ID}
		}
		if strings.TrimSpace(promotionReq.Title) == "" {
			promotionReq.Title = compactTitle(summary)
		}
		promoteResp, err := b.PromoteToKnowledge(ctx, promotionReq)
		if err != nil {
			return nil, err
		}
		knowledge = &promoteResp.Knowledge
	}

	return &KnowledgeMemoryConsolidateResponse{
		Reflection: reflectResp.Reflection,
		Recall:     reflectResp.Recall,
		Memory:     saveResp.Memory,
		Knowledge:  knowledge,
	}, nil
}

func normalizeKnowledgeMemoryRecallRequest(req KnowledgeMemoryRecallRequest) KnowledgeMemoryRecallRequest {
	if req.TopKMemories <= 0 {
		req.TopKMemories = defaultKnowledgeMemoryTopKMemories
	}
	if req.TopKKnowledge <= 0 {
		req.TopKKnowledge = defaultKnowledgeMemoryTopKKnowledge
	}
	if req.MaxMemoryItems <= 0 {
		req.MaxMemoryItems = req.TopKMemories
	}
	if req.MaxMemoryChars <= 0 {
		req.MaxMemoryChars = defaultKnowledgeMemoryMaxMemoryChars
	}
	return req
}

func resolveKnowledgeMemoryQuery(query string, plan *RetrievalPlan, entityNames []string) string {
	query = strings.TrimSpace(query)
	if query != "" {
		return query
	}
	if plan != nil && strings.TrimSpace(plan.Query) != "" {
		return strings.TrimSpace(plan.Query)
	}
	if len(entityNames) > 0 {
		return strings.Join(uniqueSortedStrings(entityNames), " ")
	}
	return ""
}

func buildKnowledgeMemoryContextPack(query string, memories []MemorySearchHit, knowledgeResp *KnowledgeSearchResponse, entities []string, graphFacts []KnowledgeMemoryGraphFact, profiles []EntityProfile, maxProfileChars, maxMemoryItems, maxMemoryChars int) KnowledgeMemoryContextPack {
	sections := make([]KnowledgeMemoryContextSection, 0, 4)
	memoryIDs := make([]string, 0, len(memories))
	knowledgeIDs := make([]string, 0)
	chunkIDs := make([]string, 0)

	// Standing rules go first, in a block of their own: a rule found among
	// facts reads as one more fact, and a rule is what the task must obey
	// (IsStandingRule says which memories are rules, from their metadata).
	// The three memory blocks share one budget, the rules first.
	var rules, checked, unverified []MemorySearchHit
	for _, hit := range memories {
		memoryIDs = append(memoryIDs, hit.Memory.ID)
		switch {
		case IsStandingRule(hit.Memory):
			rules = append(rules, hit)
		case isUnverifiedGrade(hit.Memory.Grade):
			// A memory that says it was not checked — graded asserted or
			// held — is set apart under its own heading, so a reader does
			// not act on a guess as if it were measured.
			unverified = append(unverified, hit)
		default:
			checked = append(checked, hit)
		}
	}
	ruleText, ruleItems, ruleChars := renderMemoryContext(rules, maxMemoryItems, maxMemoryChars)
	if ruleText != "" {
		sections = append(sections, KnowledgeMemoryContextSection{
			Kind:      "rules",
			Title:     "Standing rules",
			Text:      ruleText,
			SourceIDs: memoryHitIDs(rules),
		})
	}

	// Graph facts come next: when present they are usually the precise, edge-
	// accurate answer to a relational question.
	if gf := renderGraphFacts(graphFacts); gf != "" {
		sections = append(sections, KnowledgeMemoryContextSection{
			Kind:  "graph_facts",
			Title: "Graph facts",
			Text:  gf,
		})
	}

	// Profiles next: what is known about each entity the query names, kept
	// and cited, ahead of the chunks this query's wording found.
	inPack := map[string]bool{}
	if knowledgeResp != nil {
		for _, c := range knowledgeResp.Chunks {
			inPack[c.ID] = true
		}
	}
	if text, ids := renderProfiles(profiles, maxProfileChars, inPack); text != "" {
		sections = append(sections, KnowledgeMemoryContextSection{
			Kind:      "profiles",
			Title:     "Entity profiles",
			Text:      text,
			SourceIDs: ids,
		})
	}

	memoryText, items, chars := "", ruleItems, ruleChars
	if left, leftChars, ok := budgetLeft(maxMemoryItems, maxMemoryChars, items, chars); ok {
		var n, c int
		memoryText, n, c = renderMemoryContext(checked, left, leftChars)
		items, chars = items+n, chars+c
	}
	if memoryText != "" {
		sections = append(sections, KnowledgeMemoryContextSection{
			Kind:      "memories",
			Title:     "Memories",
			Text:      memoryText,
			SourceIDs: memoryHitIDs(checked),
		})
	}
	if len(unverified) > 0 {
		if leftItems, leftChars, ok := budgetLeft(maxMemoryItems, maxMemoryChars, items, chars); ok {
			if text, _, _ := renderMemoryContext(unverified, leftItems, leftChars); text != "" {
				sections = append(sections, KnowledgeMemoryContextSection{
					Kind:      "unverified_memories",
					Title:     "Unverified — said, not checked",
					Text:      text,
					SourceIDs: memoryHitIDs(unverified),
				})
			}
		}
	}

	if knowledgeResp != nil {
		for _, hit := range knowledgeResp.Results {
			knowledgeIDs = append(knowledgeIDs, hit.KnowledgeID)
		}
		for _, chunk := range knowledgeResp.Chunks {
			chunkIDs = append(chunkIDs, chunk.ID)
		}
		if strings.TrimSpace(knowledgeResp.Context) != "" {
			sections = append(sections, KnowledgeMemoryContextSection{
				Kind:      "knowledge",
				Title:     "Knowledge",
				Text:      knowledgeResp.Context,
				SourceIDs: orderedUniqueNonEmptyStrings(chunkIDs),
			})
		}
	}

	return KnowledgeMemoryContextPackFromSections(query, sections, memoryIDs, knowledgeIDs, chunkIDs, entities)
}

// budgetLeft is what remains of a memory budget after items and chars were
// spent, 0 meaning no cap, and whether anything remains.
func budgetLeft(maxItems, maxChars, items, chars int) (int, int, bool) {
	leftItems, leftChars := 0, 0
	if maxItems > 0 {
		leftItems = max(maxItems-items, 0)
	}
	if maxChars > 0 {
		leftChars = max(maxChars-chars, 0)
	}
	return leftItems, leftChars, (maxItems <= 0 || leftItems > 0) && (maxChars <= 0 || leftChars > 0)
}

func KnowledgeMemoryContextPackFromSections(query string, sections []KnowledgeMemoryContextSection, memoryIDs, knowledgeIDs, chunkIDs, entities []string) KnowledgeMemoryContextPack {
	filtered := make([]KnowledgeMemoryContextSection, 0, len(sections))
	parts := make([]string, 0, len(sections))
	for _, section := range sections {
		if strings.TrimSpace(section.Text) == "" {
			continue
		}
		section.SourceIDs = orderedUniqueNonEmptyStrings(section.SourceIDs)
		filtered = append(filtered, section)
		parts = append(parts, fmt.Sprintf("[%s]\n%s", strings.ToUpper(section.Kind), strings.TrimSpace(section.Text)))
	}

	return KnowledgeMemoryContextPack{
		Query:        query,
		Text:         strings.TrimSpace(strings.Join(parts, "\n\n")),
		Sections:     filtered,
		MemoryIDs:    orderedUniqueNonEmptyStrings(memoryIDs),
		KnowledgeIDs: orderedUniqueNonEmptyStrings(knowledgeIDs),
		ChunkIDs:     orderedUniqueNonEmptyStrings(chunkIDs),
		Entities:     uniqueSortedStrings(entities),
	}
}

func memoryHitIDs(hits []MemorySearchHit) []string {
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.Memory.ID)
	}
	return orderedUniqueNonEmptyStrings(ids)
}

// memoryGradeNote is what a context line says about how its memory is
// known: the grade, and the evidence when there is one. Nothing for an
// untagged memory.
func memoryGradeNote(m MemoryRecord) string {
	if m.Grade == "" {
		return ""
	}
	if why := strings.TrimSpace(m.GradeWhy); why != "" {
		return fmt.Sprintf(" (%s: %s)", m.Grade, clipString(why, 160))
	}
	return " (" + m.Grade + ")"
}

// renderMemoryContext writes memories as context lines within the item and
// character budget, and says how much of each it used.
func renderMemoryContext(memories []MemorySearchHit, maxItems, maxChars int) (string, int, int) {
	if len(memories) == 0 {
		return "", 0, 0
	}
	if maxItems <= 0 || maxItems > len(memories) {
		maxItems = len(memories)
	}
	lines := make([]string, 0, maxItems)
	charsUsed := 0
	for _, hit := range memories[:maxItems] {
		head := fmt.Sprintf("[%s] %s%s", hit.Memory.ID, strings.TrimSpace(hit.Memory.Content), memoryGradeNote(hit.Memory))
		// A changed fact says so on its own line: the date and the value
		// before it. Under a tight budget the memory's text is cut first, so
		// the line still says it changed.
		note := memoryChangeNote(hit)
		line := head + note
		if maxChars > 0 && charsUsed+len(line) > maxChars {
			remaining := maxChars - charsUsed
			if remaining <= 0 {
				break
			}
			if note != "" && remaining-len(note) >= 24 {
				line = clipString(head, remaining-len(note)) + note
			} else {
				line = clipString(line, remaining)
			}
		}
		lines = append(lines, line)
		charsUsed += len(line)
		if maxChars > 0 && charsUsed >= maxChars {
			break
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n")), len(lines), charsUsed
}

func (b *KnowledgeMemory) resolveEntityInputs(ctx context.Context, entityIDs, entityNames []string) ([]string, []string, error) {
	nodeIDs := orderedUniqueNonEmptyStrings(entityIDs)
	names := orderedUniqueNonEmptyStrings(entityNames)

	for _, name := range names {
		nodeIDs = append(nodeIDs, resolveEntityNodeID("", name))
	}
	nodeIDs = orderedUniqueNonEmptyStrings(nodeIDs)
	if len(nodeIDs) == 0 {
		return nil, nil, nil
	}

	if len(names) == 0 {
		nodes, err := b.db.Graph().GetNodesBatch(ctx, nodeIDs)
		if err != nil {
			return nil, nil, err
		}
		// A hidden node lends no name: its content is the passage or the
		// memory the gate, the expiry or the caller's scope hides.
		nodes, _ = b.db.withoutExpiredDocuments(ctx, nodes, nil, nil)
		for _, node := range nodes {
			if strings.TrimSpace(node.Content) != "" {
				names = append(names, node.Content)
				continue
			}
			if node.NodeType == "entity" {
				names = append(names, strings.TrimPrefix(node.ID, EntityNodeIDPrefix))
			}
		}
	}

	return nodeIDs, orderedUniqueNonEmptyStrings(names), nil
}

func KnowledgeMemoryCollectEntities(seed []string, memories []MemorySearchHit, knowledge []KnowledgeSearchHit, chunks []GraphRAGChunkResult) []string {
	entities := append([]string(nil), seed...)
	for _, hit := range memories {
		entities = append(entities, extractEntityNames(extractTitleEntities(hit.Memory.Content))...)
	}
	for _, hit := range knowledge {
		entities = append(entities, hit.Entities...)
		entities = append(entities, extractEntityNames(extractTitleEntities(hit.Title))...)
		entities = append(entities, extractEntityNames(extractTitleEntities(hit.Snippet))...)
	}
	for _, chunk := range chunks {
		entities = append(entities, chunk.Entities...)
	}
	return uniqueSortedStrings(entities)
}

func deterministicKnowledgeMemoryReflection(req KnowledgeMemoryReflectRequest, input KnowledgeMemoryReflectInput) *KnowledgeMemoryReflection {
	maxFacts := req.MaxFacts
	if maxFacts <= 0 {
		maxFacts = defaultKnowledgeMemoryMaxFacts
	}
	maxThemes := req.MaxThemes
	if maxThemes <= 0 {
		maxThemes = defaultKnowledgeMemoryMaxThemes
	}
	maxSummaryChars := req.MaxSummaryChars
	if maxSummaryChars <= 0 {
		maxSummaryChars = defaultKnowledgeMemoryMaxSummaryChars
	}

	facts := make([]string, 0, maxFacts)
	sourceMemoryIDs := make([]string, 0, len(input.Recall.Memories))
	for _, hit := range input.Recall.Memories {
		if len(facts) >= maxFacts {
			break
		}
		facts = append(facts, compactSnippet(hit.Memory.Content))
		sourceMemoryIDs = append(sourceMemoryIDs, hit.Memory.ID)
	}

	sourceKnowledgeIDs := make([]string, 0, len(input.Recall.Knowledge))
	for _, hit := range input.Recall.Knowledge {
		if len(facts) >= maxFacts {
			break
		}
		fact := firstNonEmpty(hit.Snippet, hit.Title)
		if strings.TrimSpace(fact) != "" {
			facts = append(facts, compactSnippet(fact))
		}
		sourceKnowledgeIDs = append(sourceKnowledgeIDs, hit.KnowledgeID)
	}

	if len(facts) == 0 && strings.TrimSpace(input.Recall.ContextPack.Text) != "" {
		facts = append(facts, compactSnippet(input.Recall.ContextPack.Text))
	}

	summary := strings.Join(facts, " ")
	summary = clipString(strings.TrimSpace(summary), maxSummaryChars)
	themes := KnowledgeMemoryThemes(req, input.Recall, maxThemes)

	return &KnowledgeMemoryReflection{
		Summary:            summary,
		Themes:             themes,
		Entities:           uniqueSortedStrings(input.Recall.Entities),
		Facts:              facts,
		SourceMemoryIDs:    orderedUniqueNonEmptyStrings(sourceMemoryIDs),
		SourceKnowledgeIDs: orderedUniqueNonEmptyStrings(sourceKnowledgeIDs),
		SourceChunkIDs:     orderedUniqueNonEmptyStrings(input.Recall.ContextPack.ChunkIDs),
		ContextPack:        input.Recall.ContextPack,
	}
}

func KnowledgeMemoryThemes(req KnowledgeMemoryReflectRequest, recall KnowledgeMemoryRecallResponse, maxThemes int) []string {
	themes := append([]string(nil), recall.Entities...)
	themes = append(themes, lexicalQueryKeywords(req.Recall.Query)...)
	if req.Instructions != "" {
		themes = append(themes, lexicalQueryKeywords(req.Instructions)...)
	}
	themes = orderedUniqueNonEmptyStrings(themes)
	if len(themes) > maxThemes {
		themes = themes[:maxThemes]
	}
	return themes
}

func orderedUniqueNonEmptyStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func compactTitle(text string) string {
	title := compactSnippet(text)
	title = clipString(title, 96)
	title = strings.TrimSpace(title)
	if title == "" {
		return "Knowledge"
	}
	return title
}

// clipString cuts text to at most max bytes — the context pack's budget is in
// bytes — but never inside a character: the cut steps back to the start of
// the character it would have split, so CJK text does not end in U+FFFD.
func clipString(text string, max int) string {
	text = strings.TrimSpace(text)
	if max <= 0 || len(text) <= max {
		return text
	}
	if max <= 3 {
		return text[:runeBoundary(text, max)]
	}
	return strings.TrimSpace(text[:runeBoundary(text, max-3)]) + "..."
}

// runeBoundary is the largest i <= n at which text can be cut without
// splitting a UTF-8 sequence.
func runeBoundary(text string, n int) int {
	for n > 0 && n < len(text) && !utf8.RuneStart(text[n]) {
		n--
	}
	return n
}

// keepKnowledgeAtGrade leaves out the documents of resp, and their chunks,
// whose contract grade (_grade) ranks under the minimum in ctx. A document
// with no grade ranks as asserted, as an untagged memory does.
// keepKnowledgeAsOf leaves out the documents saved after at, so knowledge
// answers as the store stood then, as memories and graph facts do (#252).
// The store keeps no earlier version of a document, so one saved again
// after at is left out, not read as it was.
func (db *DB) keepKnowledgeAsOf(ctx context.Context, resp *KnowledgeSearchResponse, at time.Time) error {
	ids := map[string]bool{}
	for _, hit := range resp.Results {
		ids[hit.KnowledgeID] = true
	}
	for _, c := range resp.Chunks {
		ids[c.DocumentID] = true
	}
	list := make([]string, 0, len(ids))
	for id := range ids {
		if id != "" {
			list = append(list, id)
		}
	}
	later := map[string]bool{}
	for _, batch := range stringChunks(list, 200) {
		placeholders, args := sqlPlaceholders(batch)
		rows, err := db.query(ctx, `SELECT id, created_at FROM documents WHERE id IN (`+placeholders+`)`, args...)
		if err == nil {
			err = eachRow(rows, func() error {
				var id string
				var created any
				if err := rows.Scan(&id, &created); err != nil {
					return err
				}
				if t, ok := storedTime(created); ok && t.After(at) {
					later[id] = true
				}
				return nil
			})
		}
		if err != nil {
			return fmt.Errorf("read document save times: %w", err)
		}
	}
	if len(later) == 0 {
		return nil
	}
	kept := resp.Results[:0:0]
	for _, hit := range resp.Results {
		if later[hit.KnowledgeID] {
			continue
		}
		hit.Rank = len(kept) + 1
		kept = append(kept, hit)
	}
	resp.Results = kept
	chunks := resp.Chunks[:0:0]
	for _, c := range resp.Chunks {
		if !later[c.DocumentID] {
			chunks = append(chunks, c)
		}
	}
	resp.Chunks = chunks
	resp.Context = buildGraphRAGContext(chunks)
	return nil
}

// storedTime reads a timestamp column as either backend returns it: a
// time.Time, or SQLite's text ("2006-01-02 15:04:05", UTC).
func storedTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t.UTC(), true
	case []byte:
		return storedTime(string(t))
	case string:
		for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339Nano, "2006-01-02 15:04:05.999999999-07:00", "2006-01-02T15:04:05Z"} {
			if p, err := time.Parse(layout, strings.TrimSpace(t)); err == nil {
				return p.UTC(), true
			}
		}
	}
	return time.Time{}, false
}

func keepKnowledgeAtGrade(ctx context.Context, resp *KnowledgeSearchResponse) {
	dropped := map[string]bool{}
	kept := resp.Results[:0:0]
	for _, hit := range resp.Results {
		if belowMinGrade(ctx, normalizeGrade(hit.Metadata[KeyGrade])) {
			dropped[hit.KnowledgeID] = true
			recallExplainerOf(ctx).dropped(explainKnowledge, dropBelowMinGrade, hit.KnowledgeID, hit.Score, 0)
			continue
		}
		hit.Rank = len(kept) + 1
		kept = append(kept, hit)
	}
	if len(dropped) == 0 {
		return
	}
	resp.Results = kept
	chunks := resp.Chunks[:0:0]
	for _, c := range resp.Chunks {
		if !dropped[c.DocumentID] {
			chunks = append(chunks, c)
		}
	}
	resp.Chunks = chunks
	resp.Context = buildGraphRAGContext(chunks)
}

// interleaveStrings appends a and b to out alternately, so neither list's
// best entries wait behind the other's whole list.
func interleaveStrings(out, a, b []string) []string {
	for i := 0; i < len(a) || i < len(b); i++ {
		if i < len(a) {
			out = append(out, a[i])
		}
		if i < len(b) {
			out = append(out, b[i])
		}
	}
	return out
}
