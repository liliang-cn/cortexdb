package cortexdb

import (
	"context"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

// KnowledgeMemoryRememberRequest stores one episodic memory item.
type KnowledgeMemoryRememberRequest = MemorySaveRequest

// KnowledgeMemoryRememberResponse returns the stored memory item.
type KnowledgeMemoryRememberResponse = MemorySaveResponse

// KnowledgeMemoryRecallRequest retrieves a fused view across episodic memory and durable knowledge.
type KnowledgeMemoryRecallRequest struct {
	Query            string   `json:"query"`
	UserID           string   `json:"user_id,omitempty"`
	SessionID        string   `json:"session_id,omitempty"`
	Scope            string   `json:"scope,omitempty"`
	Namespace        string   `json:"namespace,omitempty"`
	Collection       string   `json:"collection,omitempty"`
	// Project names the active project for this recall. Records explicitly
	// tagged with a different project are excluded from pure graph-only hops
	// and downweighted unless the query explicitly names that other project.
	Project          string   `json:"project,omitempty"`
	TopKMemories     int      `json:"top_k_memories,omitempty"`
	TopKKnowledge    int      `json:"top_k_knowledge,omitempty"`
	MaxMemoryItems   int      `json:"max_memory_items,omitempty"`
	MaxMemoryChars   int      `json:"max_memory_chars,omitempty"`
	Keywords         []string `json:"keywords,omitempty"`
	AlternateQueries []string `json:"alternate_queries,omitempty"`
	EntityNames      []string `json:"entity_names,omitempty"`
	RetrievalMode    string   `json:"retrieval_mode,omitempty"`
	DisableMemory    bool     `json:"disable_memory,omitempty"`
	DisableKnowledge bool     `json:"disable_knowledge,omitempty"`
	DisableGraph     bool     `json:"disable_graph,omitempty"`
	GraphLight       bool     `json:"graph_light,omitempty"`
	MaxHops          int      `json:"max_hops,omitempty"`
	MaxRelatedChunks int      `json:"max_related_chunks,omitempty"`
	MaxContextChunks int      `json:"max_context_chunks,omitempty"`
	MaxContextChars  int      `json:"max_context_chars,omitempty"`
	// MaxProfileChars is the entity profiles' own budget in the context
	// pack, in total, on top of MaxContextChars rather than out of it: 0 is
	// DefaultMaxProfileChars, a negative value leaves the profiles out (#260).
	MaxProfileChars     int            `json:"max_profile_chars,omitempty"`
	PerDocumentLimit    int            `json:"per_document_limit,omitempty"`
	ChunkWindow         int            `json:"chunk_window,omitempty"`
	MaxExpansionSeeds   int            `json:"max_expansion_seeds,omitempty"`
	MaxTraversalNodes   int            `json:"max_traversal_nodes,omitempty"`
	MaxEntitiesPerChunk int            `json:"max_entities_per_chunk,omitempty"`
	Plan                *RetrievalPlan `json:"plan,omitempty"`
	// Detail is "full" (the default) or "index": the same hits, each cut to
	// its first line, for a caller that picks what to read before reading it.
	Detail string `json:"detail,omitempty"`
	// PPR tunes retrieval_mode "ppr" for both the memory and the knowledge
	// half of the recall; ignored by every other mode.
	PPR *PPRRetrievalOptions `json:"ppr,omitempty"`
	// Explain asks for the account of the recall in the response: the plan,
	// each retriever's candidates with raw scores, what each floor dropped,
	// and the hits (RecallExplain).
	Explain bool `json:"explain,omitempty"`
	// MinGrade leaves out memories and documents known less well than this
	// grade (verified > self_consistent > asserted = untagged > held >
	// refused) — "only what was checked" when the answer will be acted on.
	MinGrade string `json:"min_grade,omitempty"`
	// Planner is how the caller made the plan — "model", "fallback: timeout"
	// — kept in the account so a poor plan can be told from a poor search.
	Planner string `json:"planner,omitempty"`
	// AsOf recalls memories as the store stood at this RFC 3339 instant:
	// memories saved after it are not seen, and one superseded after it is
	// still current. It applies to the memory half; knowledge and graph
	// facts answer as now. Read-only.
	AsOf string `json:"as_of,omitempty"`
}

// KnowledgeMemoryContextSection is one debug-friendly part of a built context pack.
type KnowledgeMemoryContextSection struct {
	Kind      string   `json:"kind"`
	Title     string   `json:"title,omitempty"`
	Text      string   `json:"text"`
	SourceIDs []string `json:"source_ids,omitempty"`
}

// KnowledgeMemoryContextPack is the assembled prompt/context payload plus source attribution.
type KnowledgeMemoryContextPack struct {
	Query        string                          `json:"query"`
	Text         string                          `json:"text"`
	Sections     []KnowledgeMemoryContextSection `json:"sections,omitempty"`
	MemoryIDs    []string                        `json:"memory_ids,omitempty"`
	KnowledgeIDs []string                        `json:"knowledge_ids,omitempty"`
	ChunkIDs     []string                        `json:"chunk_ids,omitempty"`
	Entities     []string                        `json:"entities,omitempty"`
}

// KnowledgeMemoryRecallResponse returns fused memory, knowledge, graph chunks, and packed context.
type KnowledgeMemoryRecallResponse struct {
	Query string `json:"query"`
	// Profiles are the kept accounts of the entities the query names, put in
	// the context pack ahead of the chunks (#253).
	Profiles          []EntityProfile            `json:"profiles,omitempty"`
	MemoryPlan        RetrievalPlan              `json:"memory_plan"`
	MemoryDecision    RetrievalDecision          `json:"memory_decision"`
	KnowledgePlan     RetrievalPlan              `json:"knowledge_plan"`
	KnowledgeDecision RetrievalDecision          `json:"knowledge_decision"`
	Memories          []MemorySearchHit          `json:"memories,omitempty"`
	Knowledge         []KnowledgeSearchHit       `json:"knowledge,omitempty"`
	Chunks            []GraphRAGChunkResult      `json:"chunks,omitempty"`
	Entities          []string                   `json:"entities,omitempty"`
	GraphFacts        []KnowledgeMemoryGraphFact `json:"graph_facts,omitempty"`
	// GraphEntities are the entities the graph walk ranked highest, best
	// first: with an embedder, recall walks the entity graph from what the
	// vector search found and ranks by both (#272).
	GraphEntities []string                   `json:"graph_entities,omitempty"`
	ContextPack   KnowledgeMemoryContextPack `json:"context_pack"`
	// Detail is "index" when the hits were cut to their first lines.
	Detail string `json:"detail,omitempty"`
	// Degraded names what did not run as it should have, from either half:
	// "embedder_unreachable" means the answer came from keyword search only
	// because the query could not be embedded. Empty when nothing was.
	Degraded []string `json:"degraded,omitempty"`
	// Explain is the account of the recall, when the request asked for it.
	Explain *RecallExplain `json:"explain,omitempty"`
}

// KnowledgeMemoryGraphFact is a single entity↔entity relation surfaced from the
// knowledge graph during recall, e.g. {Subject: "Alice", Predicate: "uses",
// Object: "Apollo"}. These come from graph edges (edge-accurate) rather than
// lexical chunk matching, so relational questions are answered reliably even
// without an embedder.
type KnowledgeMemoryGraphFact struct {
	Subject   string `json:"subject"`
	Predicate string `json:"predicate"`
	Object    string `json:"object"`
	SubjectID string `json:"subject_id,omitempty"`
	ObjectID  string `json:"object_id,omitempty"`
	// ValidFrom and ValidTo are when the fact was true, as its source says
	// (RFC 3339; ValidTo exclusive). Empty when the source states no time.
	// A fact with a ValidTo has ended, or another replaced it (#252).
	ValidFrom string `json:"valid_from,omitempty"`
	ValidTo   string `json:"valid_to,omitempty"`
	// Polarity is "negative" for negated/prohibited relations (rendered as
	// "Subject —NOT predicate→ Object"), omitted for positive relations.
	Polarity string `json:"polarity,omitempty"`
}

// KnowledgeMemoryBuildContextPackRequest retrieves and assembles a context pack from the KnowledgeMemory.
type KnowledgeMemoryBuildContextPackRequest = KnowledgeMemoryRecallRequest

// KnowledgeMemoryBuildContextPackResponse returns the assembled context pack plus source diagnostics.
type KnowledgeMemoryBuildContextPackResponse = KnowledgeMemoryRecallResponse

// KnowledgeMemoryPromoteToKnowledgeRequest promotes one or more memories into durable knowledge.
type KnowledgeMemoryPromoteToKnowledgeRequest struct {
	MemoryIDs    []string            `json:"memory_ids,omitempty"`
	KnowledgeID  string              `json:"knowledge_id,omitempty"`
	Title        string              `json:"title,omitempty"`
	SourceURL    string              `json:"source_url,omitempty"`
	Author       string              `json:"author,omitempty"`
	Collection   string              `json:"collection,omitempty"`
	ChunkSize    int                 `json:"chunk_size,omitempty"`
	ChunkOverlap int                 `json:"chunk_overlap,omitempty"`
	JoinWith     string              `json:"join_with,omitempty"`
	Metadata     map[string]string   `json:"metadata,omitempty"`
	Entities     []ToolEntityInput   `json:"entities,omitempty"`
	Relations    []ToolRelationInput `json:"relations,omitempty"`
}

// KnowledgeMemoryPromoteToKnowledgeResponse returns the saved knowledge plus source memories.
type KnowledgeMemoryPromoteToKnowledgeResponse struct {
	Knowledge       KnowledgeRecord `json:"knowledge"`
	Memories        []MemoryRecord  `json:"memories,omitempty"`
	DocumentNodeID  string          `json:"document_node_id,omitempty"`
	EntityNodeIDs   []string        `json:"entity_node_ids,omitempty"`
	RelationEdgeIDs []string        `json:"relation_edge_ids,omitempty"`
}

// KnowledgeMemoryExpandEntityContextRequest expands graph context around one or more entities.
type KnowledgeMemoryExpandEntityContextRequest struct {
	// MaxProfileChars is as on KnowledgeMemoryRecallRequest.
	MaxProfileChars     int      `json:"max_profile_chars,omitempty"`
	EntityIDs           []string `json:"entity_ids,omitempty"`
	EntityNames         []string `json:"entity_names,omitempty"`
	MaxHops             int      `json:"max_hops,omitempty"`
	EdgeTypes           []string `json:"edge_types,omitempty"`
	NodeTypes           []string `json:"node_types,omitempty"`
	Limit               int      `json:"limit,omitempty"`
	TopKChunks          int      `json:"top_k_chunks,omitempty"`
	MaxContextChunks    int      `json:"max_context_chunks,omitempty"`
	MaxContextChars     int      `json:"max_context_chars,omitempty"`
	PerDocumentLimit    int      `json:"per_document_limit,omitempty"`
	ChunkWindow         int      `json:"chunk_window,omitempty"`
	RetrievalMode       string   `json:"retrieval_mode,omitempty"`
	DisableGraph        bool     `json:"disable_graph,omitempty"`
	GraphLight          bool     `json:"graph_light,omitempty"`
	MaxEntitiesPerChunk int      `json:"max_entities_per_chunk,omitempty"`
}

// KnowledgeMemoryExpandEntityContextResponse returns the expanded subgraph and packed chunk context.
type KnowledgeMemoryExpandEntityContextResponse struct {
	EntityNodeIDs []string              `json:"entity_node_ids,omitempty"`
	Nodes         []*graph.GraphNode    `json:"nodes,omitempty"`
	Edges         []*graph.GraphEdge    `json:"edges,omitempty"`
	Chunks        []GraphRAGChunkResult `json:"chunks,omitempty"`
	// Profiles are the kept accounts of the entities asked about (#253).
	Profiles    []EntityProfile            `json:"profiles,omitempty"`
	ContextPack KnowledgeMemoryContextPack `json:"context_pack"`
}

// KnowledgeMemoryNeighborsRequest expands neighbors around one node or entity.
type KnowledgeMemoryNeighborsRequest struct {
	NodeID     string   `json:"node_id,omitempty"`
	EntityName string   `json:"entity_name,omitempty"`
	MaxDepth   int      `json:"max_depth,omitempty"`
	EdgeTypes  []string `json:"edge_types,omitempty"`
	NodeTypes  []string `json:"node_types,omitempty"`
	Direction  string   `json:"direction,omitempty"`
	Limit      int      `json:"limit,omitempty"`
}

// KnowledgeMemoryNeighborsResponse returns a resolved node ID and its neighbors.
type KnowledgeMemoryNeighborsResponse struct {
	ResolvedNodeID string             `json:"resolved_node_id"`
	Neighbors      []*graph.GraphNode `json:"neighbors,omitempty"`
}

// KnowledgeMemoryShortestPathRequest resolves and traverses a shortest path between two nodes/entities.
type KnowledgeMemoryShortestPathRequest struct {
	FromNodeID     string `json:"from_node_id,omitempty"`
	ToNodeID       string `json:"to_node_id,omitempty"`
	FromEntityName string `json:"from_entity_name,omitempty"`
	ToEntityName   string `json:"to_entity_name,omitempty"`
}

// KnowledgeMemoryShortestPathResponse contains the resolved IDs and path result.
type KnowledgeMemoryShortestPathResponse struct {
	FromNodeID string            `json:"from_node_id"`
	ToNodeID   string            `json:"to_node_id"`
	Path       *graph.PathResult `json:"path,omitempty"`
}

// KnowledgeMemoryReflectRequest collects sources and synthesizes a reflection.
type KnowledgeMemoryReflectRequest struct {
	Recall          KnowledgeMemoryRecallRequest `json:"recall"`
	Instructions    string                       `json:"instructions,omitempty"`
	MaxSummaryChars int                          `json:"max_summary_chars,omitempty"`
	MaxFacts        int                          `json:"max_facts,omitempty"`
	MaxThemes       int                          `json:"max_themes,omitempty"`
}

// KnowledgeMemoryReflection is a synthesized summary over retrieved memories and knowledge.
type KnowledgeMemoryReflection struct {
	Summary            string                     `json:"summary"`
	Themes             []string                   `json:"themes,omitempty"`
	Entities           []string                   `json:"entities,omitempty"`
	Facts              []string                   `json:"facts,omitempty"`
	SourceMemoryIDs    []string                   `json:"source_memory_ids,omitempty"`
	SourceKnowledgeIDs []string                   `json:"source_knowledge_ids,omitempty"`
	SourceChunkIDs     []string                   `json:"source_chunk_ids,omitempty"`
	ContextPack        KnowledgeMemoryContextPack `json:"context_pack"`
}

// KnowledgeMemoryReflectInput is the structured input passed to a pluggable reflector.
type KnowledgeMemoryReflectInput struct {
	Recall KnowledgeMemoryRecallResponse `json:"recall"`
}

// KnowledgeMemoryReflector synthesizes higher-order reflections on top of CortexDB retrieval results.
type KnowledgeMemoryReflector interface {
	Reflect(ctx context.Context, req KnowledgeMemoryReflectRequest, input KnowledgeMemoryReflectInput) (*KnowledgeMemoryReflection, error)
}

// KnowledgeMemoryReflectResponse contains the reflection and its retrieval inputs.
type KnowledgeMemoryReflectResponse struct {
	Reflection KnowledgeMemoryReflection     `json:"reflection"`
	Recall     KnowledgeMemoryRecallResponse `json:"recall"`
}

// KnowledgeMemoryConsolidateRequest reflects over sources, persists a summary memory, and can optionally promote it to knowledge.
type KnowledgeMemoryConsolidateRequest struct {
	Reflect            KnowledgeMemoryReflectRequest             `json:"reflect"`
	MemoryID           string                                    `json:"memory_id,omitempty"`
	UserID             string                                    `json:"user_id,omitempty"`
	SessionID          string                                    `json:"session_id,omitempty"`
	Scope              string                                    `json:"scope,omitempty"`
	Namespace          string                                    `json:"namespace,omitempty"`
	Role               string                                    `json:"role,omitempty"`
	Metadata           map[string]any                            `json:"metadata,omitempty"`
	Importance         float64                                   `json:"importance,omitempty"`
	TTLSeconds         int                                       `json:"ttl_seconds,omitempty"`
	PromoteToKnowledge bool                                      `json:"promote_to_knowledge,omitempty"`
	Promotion          *KnowledgeMemoryPromoteToKnowledgeRequest `json:"promotion,omitempty"`
}

// KnowledgeMemoryConsolidateResponse contains the saved summary memory and optional promoted knowledge.
type KnowledgeMemoryConsolidateResponse struct {
	Reflection KnowledgeMemoryReflection     `json:"reflection"`
	Recall     KnowledgeMemoryRecallResponse `json:"recall"`
	Memory     MemoryRecord                  `json:"memory"`
	Knowledge  *KnowledgeRecord              `json:"knowledge,omitempty"`
}
