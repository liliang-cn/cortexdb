package cortexdb

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

const defaultGraphRAGCollection = "graphrag_chunks"

const (
	// RetrievalModeAuto enables lightweight heuristics to decide whether graph expansion is worth the cost.
	RetrievalModeAuto = "auto"
	// RetrievalModeLexical disables graph expansion and uses only lexical/vector seed retrieval plus packing.
	RetrievalModeLexical = "lexical"
	// RetrievalModeGraph always enables graph expansion and entity enrichment.
	RetrievalModeGraph = "graph"
	// RetrievalModeHybrid fuses vector and lexical retrieval with reciprocal
	// rank fusion. It is what SearchKnowledge uses under auto when an embedder is
	// available, so exact-keyword and semantic matches are combined.
	RetrievalModeHybrid = "hybrid"
)

// GraphRAGDocument is the source unit ingested into the GraphRAG workflow.
type GraphRAGDocument struct {
	ID       string
	Title    string
	Content  string
	Metadata map[string]string
}

// GraphEntity describes an extracted entity.
type GraphEntity struct {
	Name string
	Type string
}

// GraphRelationship describes a directed relationship between entities.
type GraphRelationship struct {
	From   string
	To     string
	Type   string
	Weight float64
	// ValidFrom, ValidTo and At say when the relation was true, as the text
	// states it: RFC 3339, YYYY-MM-DD, YYYY-MM or YYYY. At names the period
	// it happened in. Left empty, the time is read from the sentence naming
	// both ends, when it states one (#252).
	ValidFrom string
	ValidTo   string
	At        string
}

// GraphExtraction holds entities and relationships extracted from text.
type GraphExtraction struct {
	Entities      []GraphEntity
	Relationships []GraphRelationship
}

// GraphRAGExtractor extracts entities and relationships from text.
type GraphRAGExtractor interface {
	Extract(ctx context.Context, text string) (*GraphExtraction, error)
}

// GraphRAGIngestOptions controls GraphRAG ingestion behavior.
type GraphRAGIngestOptions struct {
	Collection   string
	ChunkSize    int
	ChunkOverlap int
	Extractor    GraphRAGExtractor
}

// GraphRAGIngestResult summarizes the graph artifacts created during ingestion.
type GraphRAGIngestResult struct {
	DocumentNodeID string
	ChunkNodeIDs   []string
	EntityNodeIDs  []string
}

// GraphRAGQueryOptions controls GraphRAG retrieval behavior.
type GraphRAGQueryOptions struct {
	Collection          string
	TopK                int
	MaxHops             int
	MaxRelatedChunks    int
	MaxContextChunks    int
	MaxContextChars     int
	PerDocumentLimit    int
	Rerank              bool
	DisableRerank       bool
	DiversityLambda     float64
	DisableGraph        bool
	RetrievalMode       string
	GraphLight          bool
	MaxExpansionSeeds   int
	MaxTraversalNodes   int
	MaxEntitiesPerChunk int
	Plan                *RetrievalPlan
	// EmbedText, when non-empty, is embedded for the vector query instead of the
	// raw query (HyDE). The raw query still drives lexical and graph scoring;
	// only the semantic seed vector comes from this hypothetical answer passage.
	EmbedText string
	// ChunkWindow widens every retrieved chunk to the chunks either side of it
	// in the same document — i-1, i, i+1 at a window of 1 — before the context
	// is assembled, so a passage that starts mid-argument or says "she" where
	// the name was a sentence earlier arrives whole.
	//
	// Zero, the default, widens nothing and leaves the chunks, their order and
	// the assembled context exactly as they were before widening existed. The
	// neighbours it pulls in are context and not hits: they are never scored,
	// never reranked, and never counted against TopK. See chunk_window.go.
	ChunkWindow int
	// ReturnPaths also runs path retrieval (see SearchPaths) between the
	// plan's entity names — or, when the plan names none, the entities the
	// top three chunks mention — and returns the chains in Result.Paths.
	// Off by default; the chunks, their order and the context are the same
	// either way.
	ReturnPaths bool
	// PathMaxDepth, RelationPolicies and MaxPaths bound that path search;
	// zero values take SearchPaths' defaults (3 hops, 10 paths, no policy).
	PathMaxDepth     int
	RelationPolicies graph.RelationPolicies
	MaxPaths         int
}

// GraphRAGChunkResult is a retrieved chunk plus graph context.
type GraphRAGChunkResult struct {
	ID          string
	DocumentID  string
	Content     string
	Score       float64
	BaseScore   float64
	RerankScore float64
	// VectorScore and LexicalScore are what each retriever thought of this
	// chunk, kept because Score is a reciprocal-rank-fusion value that is
	// right to order by and wrong to read: at k=60 the top three results
	// score 1/61, 1/62 and 1/63 whatever the corpus. VectorRank and
	// LexicalRank are the chunk's 1-based position in each list; zero means
	// that retriever never returned it, which is not the same as scoring it
	// zero. Populated only by hybrid retrieval.
	VectorScore  float64
	LexicalScore float64
	VectorRank   int
	LexicalRank  int
	// MediaScore and MediaRank are the media vector search's cosine and
	// position (media_vectors.go), zero when it did not return the chunk.
	MediaScore float64
	MediaRank  int
	Entities   []string
}

// GraphRAGQueryResult contains the assembled GraphRAG retrieval output.
type GraphRAGQueryResult struct {
	Query    string
	Plan     RetrievalPlan
	Decision RetrievalDecision
	Chunks   []GraphRAGChunkResult
	Entities []string
	// GraphEntities are the entities the graph walk ranked highest, best
	// first, when auto search walked the graph from its hits (#272).
	GraphEntities []string `json:",omitempty"`
	Context       string
	// Windows is populated only when GraphRAGQueryOptions.ChunkWindow asked for
	// widening. It is the same text Context carries, but structured: one entry
	// per contiguous run of chunks, each segment marked as the chunk that
	// matched or as a neighbour brought along for continuity. Chunks stays the
	// hits alone, so a caller reading it sees no difference.
	Windows []GraphRAGChunkWindow
	// Paths is populated only when GraphRAGQueryOptions.ReturnPaths asked for
	// it: chains of facts among the query's entities, each edge citing its
	// source chunks.
	Paths []RetrievedPath `json:",omitempty"`
	// Degraded names what did not run as it should have (see
	// DegradedEmbedderUnreachable).
	Degraded []string `json:",omitempty"`
}

// InsertGraphDocument ingests a document into the vector store and graph store for GraphRAG retrieval.
func (db *DB) InsertGraphDocument(ctx context.Context, doc GraphRAGDocument, opts GraphRAGIngestOptions) (*GraphRAGIngestResult, error) {
	if db.embedder == nil {
		return nil, ErrEmbedderNotConfigured
	}
	if doc.ID == "" {
		return nil, fmt.Errorf("cortexdb: graph document ID cannot be empty")
	}
	if strings.TrimSpace(doc.Content) == "" {
		return nil, ErrEmptyText
	}
	// Signed as ingest_document signs.
	doc.Metadata = signedCopy(ctx, doc.Metadata)

	applyGraphRAGIngestDefaults(&opts)
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return nil, fmt.Errorf("init graph schema: %w", err)
	}
	if err := db.ensureGraphRAGCollection(ctx, opts.Collection); err != nil {
		return nil, err
	}

	chunks := splitGraphRAGText(doc.Content, opts.ChunkSize, opts.ChunkOverlap)
	if len(chunks) == 0 {
		return nil, ErrEmptyText
	}

	chunkVectors, err := db.embedder.EmbedBatch(ctx, chunks)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEmbeddingFailed, err)
	}

	documentNodeID := graphDocumentNodeID(doc.ID)
	documentVector := averageVectors(chunkVectors, db.embedder.Dim())

	documentRecord := &core.Document{
		ID:      doc.ID,
		Title:   doc.Title,
		Content: doc.Content,
		Version: 1,
	}
	if err := db.upsertGraphRAGDocumentRecord(ctx, documentRecord); err != nil {
		return nil, err
	}

	documentNode := &graph.GraphNode{
		ID:       documentNodeID,
		Vector:   documentVector,
		Content:  firstNonEmpty(doc.Title, doc.Content),
		NodeType: "document",
		Properties: map[string]interface{}{
			"document_id": doc.ID,
			"title":       doc.Title,
		},
	}
	if err := db.graph.UpsertNode(ctx, documentNode); err != nil {
		return nil, fmt.Errorf("upsert document node: %w", err)
	}

	embeddings := make([]*core.Embedding, 0, len(chunks))
	chunkNodes := make([]*graph.GraphNode, 0, len(chunks))
	edges := make([]*graph.GraphEdge, 0, len(chunks)*3)
	chunkNodeIDs := make([]string, 0, len(chunks))

	entityTexts := make(map[string]GraphEntity)
	entityMentions := make(map[string]map[string]struct{})
	relationshipKeys := make(map[string]graph.GraphEdge)
	// The ids derived from names, which follow the aliases entity
	// resolution recorded (knowledge_alias_follow.go).
	var named entityNameWrites

	extractor := opts.Extractor
	if extractor == nil {
		extractor = defaultGraphRAGExtractor{}
	}

	for i, chunk := range chunks {
		chunkID := graphChunkNodeID(doc.ID, i)
		chunkNodeIDs = append(chunkNodeIDs, chunkID)

		metadata := map[string]string{
			"graph_kind":  "chunk",
			"document_id": doc.ID,
			"chunk_index": fmt.Sprintf("%d", i),
			"title":       doc.Title,
		}
		for k, v := range doc.Metadata {
			if slices.Contains(EngineDocumentKeys(), k) || slices.Contains(mediaKeys, k) {
				continue
			}
			metadata[k] = v
		}

		embeddings = append(embeddings, &core.Embedding{
			ID:         chunkID,
			Collection: opts.Collection,
			Vector:     chunkVectors[i],
			Content:    chunk,
			DocID:      doc.ID,
			Metadata:   metadata,
		})

		chunkNodes = append(chunkNodes, &graph.GraphNode{
			ID:       chunkID,
			Vector:   chunkVectors[i],
			Content:  chunk,
			NodeType: "chunk",
			Properties: map[string]interface{}{
				"document_id": doc.ID,
				"chunk_index": i,
				"title":       doc.Title,
			},
		})

		edges = append(edges, &graph.GraphEdge{
			ID:         fmt.Sprintf("edge:doc_chunk:%s:%d", doc.ID, i),
			FromNodeID: documentNodeID,
			ToNodeID:   chunkID,
			EdgeType:   "has_chunk",
			Weight:     1.0,
		})
		if i > 0 {
			edges = append(edges, &graph.GraphEdge{
				ID:         fmt.Sprintf("edge:chunk_next:%s:%d", doc.ID, i),
				FromNodeID: graphChunkNodeID(doc.ID, i-1),
				ToNodeID:   chunkID,
				EdgeType:   "next",
				Weight:     1.0,
			})
		}

		extraction, err := extractor.Extract(ctx, chunk)
		if err != nil {
			return nil, fmt.Errorf("extract graph entities: %w", err)
		}
		if extraction == nil {
			continue
		}

		for _, entity := range extraction.Entities {
			if strings.TrimSpace(entity.Name) == "" {
				continue
			}
			entityID := graphEntityNodeID(entity.Name)
			entityTexts[entityID] = GraphEntity{
				Name: entity.Name,
				Type: firstNonEmpty(entity.Type, "entity"),
			}
			if entityMentions[chunkID] == nil {
				entityMentions[chunkID] = make(map[string]struct{})
			}
			entityMentions[chunkID][entityID] = struct{}{}
		}

		for _, rel := range extraction.Relationships {
			if strings.TrimSpace(rel.From) == "" || strings.TrimSpace(rel.To) == "" {
				continue
			}
			fromID := graphEntityNodeID(rel.From)
			toID := graphEntityNodeID(rel.To)
			named.named(rel.From, fromID)
			named.named(rel.To, toID)
			relType := firstNonEmpty(rel.Type, "related_to")
			weight := rel.Weight
			if weight == 0 {
				weight = 1.0
			}
			key := fmt.Sprintf("%s|%s|%s|%s", chunkID, fromID, toID, relType)
			props := map[string]interface{}{
				"source_chunk_id": chunkID,
				"document_id":     doc.ID,
			}
			// A time the extractor got wrong is not the document's fault:
			// the relation is kept without one.
			if from, to, err := relationEventTime(rel.ValidFrom, rel.ValidTo, rel.At, rel.From, rel.To, relType, chunk, nil); err == nil {
				setEventTime(props, from, to)
			}
			relationshipKeys[key] = graph.GraphEdge{
				ID:         fmt.Sprintf("edge:rel:%s:%s:%s:%s", chunkID, fromID, toID, relType),
				FromNodeID: fromID,
				ToNodeID:   toID,
				EdgeType:   relType,
				Weight:     weight,
				Properties: props,
			}
		}
	}

	// The title names what every chunk of the document is about; see
	// title_entity.go.
	if entity, ok := documentTitleEntity(doc.Title); ok {
		entityID := graphEntityNodeID(entity.Name)
		if _, seen := entityTexts[entityID]; !seen {
			entityTexts[entityID] = entity
		}
		for _, chunkID := range chunkNodeIDs {
			if entityMentions[chunkID] == nil {
				entityMentions[chunkID] = make(map[string]struct{})
			}
			entityMentions[chunkID][entityID] = struct{}{}
		}
	}

	if err := db.validateExtractedGraphData(ctx, entityTexts, relationshipKeys); err != nil {
		return nil, fmt.Errorf("validate extracted graph data: %w", err)
	}
	named.namedEntities(entityTexts)
	follow, err := db.readEntityAliasFollow(ctx, db.SQL(), db.graph.GetNodesBatch, named)
	if err != nil {
		return nil, err
	}
	if follow != nil {
		if err := follow.standing(ctx, db.graph.GetNodesBatch); err != nil {
			return nil, err
		}
	}

	if err := db.store.UpsertBatch(ctx, embeddings); err != nil {
		return nil, fmt.Errorf("upsert graphrag embeddings: %w", err)
	}
	chunkNodeResult, err := db.graph.UpsertNodesBatch(ctx, chunkNodes)
	if err != nil {
		return nil, fmt.Errorf("upsert chunk graph nodes: %w", err)
	}
	// A batch reports rejected rows in its result, not in err. Ignoring it is how
	// an ingest that wrote nothing still answered "ok".
	if err := chunkNodeResult.Err(); err != nil {
		return nil, fmt.Errorf("upsert chunk graph nodes: %w", err)
	}

	entityNodeIDs := make([]string, 0, len(entityTexts))
	if len(entityTexts) > 0 {
		entityNames := make([]string, 0, len(entityTexts))
		idOrder := make([]string, 0, len(entityTexts))
		for entityID, entity := range entityTexts {
			idOrder = append(idOrder, entityID)
			entityNames = append(entityNames, entity.Name)
		}

		entityVectors, err := db.embedder.EmbedBatch(ctx, entityNames)
		if err != nil {
			return nil, fmt.Errorf("embed entities: %w", err)
		}

		entityNodes := make([]*graph.GraphNode, 0, len(entityNames))
		for i, entityID := range idOrder {
			entity := entityTexts[entityID]
			entityNodeIDs = append(entityNodeIDs, entityID)
			entityNodes = append(entityNodes, &graph.GraphNode{
				ID:       entityID,
				Vector:   entityVectors[i],
				Content:  entity.Name,
				NodeType: entity.Type,
				Properties: map[string]interface{}{
					"name": entity.Name,
					"type": entity.Type,
				},
			})
		}
		// The same rule as every other entity write: a mention carries a name
		// and a type and must not wipe what a fuller write established.
		prior, err := db.mergePriorEntityProperties(ctx, entityNodes)
		if err != nil {
			return nil, err
		}
		mergeEntityCollections(entityNodes, prior, opts.Collection, nil)
		if follow != nil {
			entityNodes, _, _, _ = follow.apply(entityNodes, nil)
			entityNodeIDs = uniqueSortedStrings(follow.followedIDs(entityNodeIDs, nil, nil))
		}
		entityNodeResult, err := db.graph.UpsertNodesBatch(ctx, entityNodes)
		if err != nil {
			return nil, fmt.Errorf("upsert entity nodes: %w", err)
		}
		if err := entityNodeResult.Err(); err != nil {
			return nil, fmt.Errorf("upsert entity nodes: %w", err)
		}

		for chunkID, mentioned := range entityMentions {
			for entityID := range mentioned {
				edges = append(edges, &graph.GraphEdge{
					ID:         fmt.Sprintf("edge:mention:%s:%s", chunkID, entityID),
					FromNodeID: chunkID,
					ToNodeID:   entityID,
					EdgeType:   "mentions",
					Weight:     1.0,
				})
			}
		}
	}

	if len(relationshipKeys) > 0 {
		keys := make([]string, 0, len(relationshipKeys))
		for key := range relationshipKeys {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			rel := relationshipKeys[key]
			relCopy := rel
			edges = append(edges, &relCopy)
		}
	}

	if follow != nil {
		_, edges, _, _ = follow.apply(nil, edges)
	}
	if len(edges) > 0 {
		edgeResult, err := db.graph.UpsertEdgesBatch(ctx, edges)
		if err != nil {
			return nil, fmt.Errorf("upsert graph edges: %w", err)
		}
		if err := edgeResult.Err(); err != nil {
			return nil, fmt.Errorf("upsert graph edges: %w", err)
		}
	}

	return &GraphRAGIngestResult{
		DocumentNodeID: documentNodeID,
		ChunkNodeIDs:   chunkNodeIDs,
		EntityNodeIDs:  entityNodeIDs,
	}, nil
}

// SearchGraphRAG performs seed chunk retrieval plus graph neighborhood expansion.
func (db *DB) SearchGraphRAG(ctx context.Context, query string, opts GraphRAGQueryOptions) (*GraphRAGQueryResult, error) {
	result, err := db.searchGraphRAG(ctx, query, opts)
	if err != nil {
		return nil, err
	}
	if err := db.attachGraphRAGPaths(ctx, result, opts); err != nil {
		return nil, fmt.Errorf("search paths: %w", err)
	}
	return result, nil
}

func (db *DB) searchGraphRAG(ctx context.Context, query string, opts GraphRAGQueryOptions) (*GraphRAGQueryResult, error) {
	if opts.Plan != nil {
		if err := requirePassageScope(ctx, opts.Plan.Filters); err != nil {
			return nil, err
		}
	}
	if db.embedder == nil {
		return nil, ErrEmbedderNotConfigured
	}

	resolution := resolveRetrievalPlan(retrievalPlanInput{
		Query:               query,
		Plan:                opts.Plan,
		RetrievalMode:       opts.RetrievalMode,
		DisableGraph:        opts.DisableGraph,
		Filters:             &RetrievalFilters{Collection: opts.Collection},
		SupportsGraph:       true,
		EmptyQueryUsesGraph: false,
		// This path always has an embedder, so auto should report/behave as
		// semantic rather than falling back to lexical.
		PreferSemantic: true,
	})
	query = resolution.Plan.Query
	if strings.TrimSpace(query) == "" {
		return nil, ErrEmptyText
	}

	opts.Collection = applyRetrievalPlanCollection(opts.Collection, resolution.Plan.Filters)
	opts.RetrievalMode = resolution.Plan.RetrievalMode
	applyGraphRAGQueryDefaults(&opts)
	// HyDE: embed a hypothetical answer passage when one was supplied, so the
	// vector seed search matches passages by semantic content rather than by
	// question phrasing. The raw query still drives QueryText (lexical) below.
	// Being an answer, it is embedded as one.
	hypothetical := strings.TrimSpace(opts.EmbedText) != ""
	// Bounded like a memory recall's when a keyword search runs beside this
	// one (searchKnowledgeHybrid): it answers when this gives up, and a model
	// that takes eight seconds otherwise takes the whole recall with it. A
	// caller with nothing to fall back on waits for the model as before.
	embedCtx := ctx
	if keywordFallback(ctx) {
		var cancelEmbed context.CancelFunc
		embedCtx, cancelEmbed = context.WithTimeout(ctx, queryEmbedTimeout)
		defer cancelEmbed()
	}
	var queryVector []float32
	var err error
	if hypothetical {
		queryVector, err = db.embedder.Embed(embedCtx, opts.EmbedText)
	} else {
		queryVector, err = embedQuery(embedCtx, db.embedder, query)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEmbeddingFailed, err)
	}

	// The gate refills only the places expired rows took, and the rows of
	// another status than the plan asks for; the plan's other filters then
	// keep what they keep of those seeds, as on main, so a pin to a few
	// documents does not read past top_k to find them.
	seeds, err := db.gatedSearchFor(ctx, opts.TopK, reviewStatusOf(resolution.Plan.Filters), func(k int) ([]core.ScoredEmbedding, error) {
		return db.store.Search(ctx, queryVector, core.SearchOptions{Collection: opts.Collection, TopK: k, QueryText: query})
	})
	if err != nil {
		return nil, fmt.Errorf("search graphrag seeds: %w", err)
	}
	seeds = slices.DeleteFunc(seeds, func(seed core.ScoredEmbedding) bool {
		return !allowDocumentID(resolution.Plan.Filters, seed.DocID)
	})

	result := &GraphRAGQueryResult{
		Query:    query,
		Plan:     resolution.Plan,
		Decision: resolution.Decision,
	}
	if len(seeds) == 0 {
		return result, nil
	}

	useGraph := resolution.Decision.UseGraph

	chunkResults := make(map[string]*GraphRAGChunkResult)
	entitySet := make(map[string]struct{})
	seedIDs := make(map[string]struct{})
	seedOrder := make([]string, 0, len(seeds))

	for _, seed := range seeds {
		chunkResults[seed.ID] = &GraphRAGChunkResult{
			ID:         seed.ID,
			DocumentID: seed.DocID,
			Content:    seed.Content,
			Score:      seed.Score,
		}
		seedIDs[seed.ID] = struct{}{}
		seedOrder = append(seedOrder, seed.ID)
	}

	if !useGraph {
		// Naming what a chunk mentions is not graph expansion, and it does not
		// wait for the expansion decision. Expansion walks hops and costs
		// something; this is one batched lookup of the mention edges, and it
		// is what lets a caller go from a passage to the objects it is about.
		// It used to be skipped with the rest, so auto mode — the common case,
		// a lowercase question with no "entity-like" capitals — returned every
		// chunk with an empty entity list.
		// Unless the caller opted out: an explicit lexical mode or DisableGraph
		// means "do not touch the graph", and that contract stands. The rule
		// is the one the chunk-loading tools already use.
		if shouldLoadChunkEntities(opts.RetrievalMode, opts.DisableGraph, "") {
			names, err := db.chunkEntityNamesBatch(ctx, seedOrder, opts.MaxEntitiesPerChunk)
			if err != nil {
				return nil, fmt.Errorf("load chunk entities: %w", err)
			}
			for chunkID, chunk := range chunkResults {
				chunk.Entities = names[chunkID]
				for _, entityName := range chunk.Entities {
					entitySet[entityName] = struct{}{}
				}
			}
			result.Entities = sortedKeys(entitySet)
		}
		seedChunkList := make([]GraphRAGChunkResult, 0, len(seeds))
		for _, seed := range seeds {
			if chunk, ok := chunkResults[seed.ID]; ok {
				chunk.BaseScore = chunk.Score
				seedChunkList = append(seedChunkList, *chunk)
			}
		}
		result.Chunks = append(result.Chunks, seedChunkList...)
		if opts.Rerank {
			result.Chunks = db.rerankGraphRAGChunks(ctx, query, result.Chunks, opts)
		} else {
			sort.Slice(result.Chunks, func(i, j int) bool { return result.Chunks[i].Score > result.Chunks[j].Score })
			for i := range result.Chunks {
				result.Chunks[i].RerankScore = result.Chunks[i].Score
			}
		}
		result.Chunks = packGraphRAGContext(result.Chunks, opts)
		result.Context = buildGraphRAGContext(result.Chunks)
		if err := db.widenGraphRAGContext(ctx, result, opts); err != nil {
			return nil, err
		}
		return result, nil
	}

	expandedEntities, err := db.expandGraphChunkNeighborhoods(ctx, chunkResults, seedOrder, opts, resolution.Plan.Filters)
	if err != nil {
		return nil, fmt.Errorf("expand graph neighborhood: %w", err)
	}
	for entityName := range expandedEntities {
		entitySet[entityName] = struct{}{}
	}

	chunkIDs := make([]string, 0, len(chunkResults))
	for chunkID := range chunkResults {
		chunkIDs = append(chunkIDs, chunkID)
	}
	entityNamesByChunk, err := db.chunkEntityNamesBatch(ctx, chunkIDs, opts.MaxEntitiesPerChunk)
	if err != nil {
		return nil, fmt.Errorf("load chunk entities: %w", err)
	}
	for chunkID, chunk := range chunkResults {
		chunk.Entities = entityNamesByChunk[chunkID]
		for _, entityName := range chunk.Entities {
			entitySet[entityName] = struct{}{}
		}
	}

	seedChunkList := make([]GraphRAGChunkResult, 0, len(seeds))
	relatedChunkList := make([]GraphRAGChunkResult, 0, len(chunkResults))
	for _, seed := range seeds {
		if chunk, ok := chunkResults[seed.ID]; ok {
			chunk.BaseScore = chunk.Score
			seedChunkList = append(seedChunkList, *chunk)
		}
	}
	for chunkID, chunk := range chunkResults {
		if _, ok := seedIDs[chunkID]; ok {
			continue
		}
		chunk.BaseScore = chunk.Score
		relatedChunkList = append(relatedChunkList, *chunk)
	}
	sort.Slice(relatedChunkList, func(i, j int) bool { return relatedChunkList[i].Score > relatedChunkList[j].Score })
	if len(relatedChunkList) > opts.MaxRelatedChunks {
		relatedChunkList = relatedChunkList[:opts.MaxRelatedChunks]
	}

	result.Chunks = append(result.Chunks, seedChunkList...)
	result.Chunks = append(result.Chunks, relatedChunkList...)
	if opts.Rerank {
		result.Chunks = db.rerankGraphRAGChunks(ctx, query, result.Chunks, opts)
	} else {
		sort.Slice(result.Chunks, func(i, j int) bool { return result.Chunks[i].Score > result.Chunks[j].Score })
		for i := range result.Chunks {
			result.Chunks[i].RerankScore = result.Chunks[i].Score
		}
	}
	result.Chunks = packGraphRAGContext(result.Chunks, opts)

	result.Entities = sortedKeys(entitySet)
	result.Context = buildGraphRAGContext(result.Chunks)
	if err := db.widenGraphRAGContext(ctx, result, opts); err != nil {
		return nil, err
	}
	return result, nil
}
