package cortexdb

import (
	"context"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

const defaultLexicalVectorDim = 64

// ToolDefinition describes a tool/function that an external LLM can call.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
	// Mutates reports whether calling this tool changes the brain.
	//
	// It exists so authorization can tell a read from a write through the
	// generic CallTool entry point, which otherwise dispatches on an opaque
	// name and forces every tool to be treated as a write — making a read-only
	// key unable to call anything at all, including search.
	//
	// The declaration lives here, next to the tool, rather than in a table
	// beside the policy: a second list would have to be hand-synced with this
	// one, and the failure mode of that drifting is a write classified as a
	// read. The zero value is false, so a definition that forgets to say is
	// claimed to be a read — which is why TestEveryToolDeclaresWhetherItWrites
	// exists to make forgetting impossible rather than merely unlikely.
	Mutates bool `json:"mutates,omitempty"`
	// Idempotent, for a tool that writes, says that calling it again with the
	// same arguments leaves what the brain holds as the first call left it:
	// an upsert on a caller-given id, a delete. A version counter or audit
	// row may still advance. False for a write that appends, mints an id or
	// asks a model, whose repeat writes again.
	Idempotent bool `json:"idempotent,omitempty"`
	// Destructive, for a tool that writes, says it may delete or overwrite
	// stored data, so its previous state is not in the brain afterwards.
	// False for a write that only adds. Both are served as MCP tool
	// annotations (MCPAnnotations) and decided for every writing tool in
	// tool_mutates_test.go, as Mutates is.
	Destructive bool `json:"destructive,omitempty"`
}

// GraphRAGToolbox exposes no-embedder-safe functions for external LLM orchestration.
type GraphRAGToolbox struct {
	db *DB
}

// ToolChunk is a chunk-shaped response used by tool APIs.
type ToolChunk struct {
	ID         string            `json:"id"`
	DocumentID string            `json:"document_id,omitempty"`
	Content    string            `json:"content"`
	Score      float64           `json:"score,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	Entities   []string          `json:"entities,omitempty"`
}

// ToolIngestDocumentRequest stores a document and its chunks without requiring an embedder.
type ToolIngestDocumentRequest struct {
	DocumentID   string            `json:"document_id"`
	Title        string            `json:"title,omitempty"`
	Content      string            `json:"content"`
	SourceURL    string            `json:"source_url,omitempty"`
	Author       string            `json:"author,omitempty"`
	Collection   string            `json:"collection,omitempty"`
	ChunkSize    int               `json:"chunk_size,omitempty"`
	ChunkOverlap int               `json:"chunk_overlap,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
	// Dedupe refuses to store the same content twice under two ids of one
	// collection: when another document of the collection already holds this
	// exact content, nothing is written and the response names it in
	// DuplicateOf.
	Dedupe bool `json:"dedupe,omitempty"`
	// IfAbsent writes only when the brain has no document of this id, and
	// IfSHA256 only when the stored document's content hash
	// (_content_sha256) is this one: a client that reads, checks and then
	// writes is not overtaken by another write. The condition is checked in
	// the write transaction, which every knowledge write and delete of the
	// id waits for (not the typed InsertGraphDocument RPC); a write it
	// refuses changes nothing and fails with
	// ErrPreconditionFailed. The two are not given together
	// (ErrConflictingConditions).
	IfAbsent bool   `json:"if_absent,omitempty"`
	IfSHA256 string `json:"if_sha256,omitempty"`
	// ExpiresAt is an RFC 3339 instant after which the document is left out
	// of every search and removed by the expiry sweep. Empty removes the
	// expiry; absent keeps the one stored, so a re-ingest from the source
	// does not lift a retention rule. A metadata key named expires_at is the
	// caller's and is not read.
	ExpiresAt *string `json:"expires_at,omitempty"`
	// ReviewStatus, ReviewedBy and ReviewedAt decide the review: proposed,
	// accepted or rejected, who decided (the calling key when there is one),
	// and when (now when left out). Left out, the stored decision is kept,
	// whatever the write does with metadata: a decision is never cleared.
	ReviewStatus string `json:"review_status,omitempty"`
	ReviewedBy   string `json:"reviewed_by,omitempty"`
	ReviewedAt   string `json:"reviewed_at,omitempty"`

	// media is set by IngestMedia: the chunks come from the file's derived
	// segments instead of from splitting Content.
	media *mediaPayload
}

// ToolIngestDocumentResponse summarizes lexical ingestion output.
type ToolIngestDocumentResponse struct {
	DocumentNodeID string   `json:"document_node_id"`
	ChunkNodeIDs   []string `json:"chunk_node_ids"`
	Collection     string   `json:"collection"`
	// ContentSHA256 is the hex SHA-256 of the content, also kept on the
	// document as metadata _content_sha256.
	ContentSHA256 string `json:"content_sha256"`
	// Unchanged reports a re-ingest identical to what is stored: nothing was
	// rewritten, the ids are the existing ones.
	Unchanged bool `json:"unchanged,omitempty"`
	// DuplicateOf names the document that already holds this content when
	// Dedupe was asked for; nothing was written.
	DuplicateOf string `json:"duplicate_of,omitempty"`
}

// ToolEntityInput represents an extracted entity and where it was mentioned.
type ToolEntityInput struct {
	ID          string            `json:"id,omitempty"`
	Name        string            `json:"name"`
	Type        string            `json:"type,omitempty"`
	Description string            `json:"description,omitempty"`
	ChunkIDs    []string          `json:"chunk_ids,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// ToolUpsertEntitiesRequest writes entity nodes and mention edges.
type ToolUpsertEntitiesRequest struct {
	DocumentID string            `json:"document_id,omitempty"`
	Entities   []ToolEntityInput `json:"entities"`
}

// ToolUpsertEntitiesResponse summarizes entity writes.
type ToolUpsertEntitiesResponse struct {
	EntityNodeIDs    []string `json:"entity_node_ids"`
	MentionEdgeCount int      `json:"mention_edge_count"`
}

// ToolRelationInput represents a relation extracted by an external LLM.
type ToolRelationInput struct {
	From           string            `json:"from"`
	To             string            `json:"to"`
	Type           string            `json:"type,omitempty"`
	Weight         float64           `json:"weight,omitempty"`
	ChunkIDs       []string          `json:"chunk_ids,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	Inferred       bool              `json:"inferred,omitempty"`
	Provenance     string            `json:"provenance,omitempty"`
	RuleID         string            `json:"rule_id,omitempty"`
	SupportEdgeIDs []string          `json:"support_edge_ids,omitempty"`
	// ValidFrom, ValidTo and At say when the relation was true in the world:
	// RFC 3339, YYYY-MM-DD, YYYY-MM or YYYY. At names the period it happened
	// in, and is not given with the other two. Written to the edge's
	// valid_from/valid_to properties, the interval recall and
	// graphflow.QueryFactsAsOf read (#252). knowledge_save reads the time from
	// the sentence naming both ends when none is given.
	ValidFrom string `json:"valid_from,omitempty"`
	ValidTo   string `json:"valid_to,omitempty"`
	At        string `json:"at,omitempty"`
	// Polarity marks whether the relation asserts a positive fact ("positive"
	// or omitted) or a prohibition/negation ("negative", e.g. dev_server must
	// NOT use port 8080). Negative relations receive distinct edge IDs so they
	// never collide with or overwrite positive edges for the same triple.
	Polarity string `json:"polarity,omitempty"`
}

// ToolUpsertRelationsRequest writes graph edges between entities.
type ToolUpsertRelationsRequest struct {
	DocumentID string              `json:"document_id,omitempty"`
	Relations  []ToolRelationInput `json:"relations"`
}

// ToolUpsertRelationsResponse summarizes written relation edges.
type ToolUpsertRelationsResponse struct {
	EdgeIDs []string `json:"edge_ids"`
	// Written is how many edges reached the store. It is reported because it is not always
	// len(EdgeIDs): an edge whose endpoints do not exist as nodes is rejected by the store, and the
	// batch result carrying that news used to be discarded — a call that wrote nothing returned the
	// ids of everything it had been asked to write.
	Written int `json:"written"`
	// Rejected names the edges the store would not take, so a caller can see which relation had an
	// endpoint that was never created rather than discovering later that the graph has no edges.
	Rejected []string `json:"rejected,omitempty"`
}

// ToolSearchTextRequest performs lexical seed retrieval.
type ToolSearchTextRequest struct {
	Query               string         `json:"query"`
	Collection          string         `json:"collection,omitempty"`
	TopK                int            `json:"top_k,omitempty"`
	Threshold           float64        `json:"threshold,omitempty"`
	Keywords            []string       `json:"keywords,omitempty"`
	AlternateQueries    []string       `json:"alternate_queries,omitempty"`
	RetrievalMode       string         `json:"retrieval_mode,omitempty"`
	DisableGraph        bool           `json:"disable_graph,omitempty"`
	GraphLight          bool           `json:"graph_light,omitempty"`
	MaxEntitiesPerChunk int            `json:"max_entities_per_chunk,omitempty"`
	Plan                *RetrievalPlan `json:"plan,omitempty"`
}

// ToolSearchTextResponse returns chunk hits from lexical retrieval.
type ToolSearchTextResponse struct {
	Plan     RetrievalPlan     `json:"plan"`
	Decision RetrievalDecision `json:"decision"`
	Chunks   []ToolChunk       `json:"chunks"`
}

// ToolSearchChunksByEntitiesRequest finds chunks connected to the given entities.
type ToolSearchChunksByEntitiesRequest struct {
	EntityNames []string `json:"entity_names"`
	TopK        int      `json:"top_k,omitempty"`
	MaxHops     int      `json:"max_hops,omitempty"`
}

// ToolSearchChunksByEntitiesResponse returns chunks linked to entity nodes.
type ToolSearchChunksByEntitiesResponse struct {
	Chunks []ToolChunk `json:"chunks"`
}

// ToolExpandGraphRequest expands a graph neighborhood.
type ToolExpandGraphRequest struct {
	NodeIDs   []string `json:"node_ids"`
	MaxHops   int      `json:"max_hops,omitempty"`
	EdgeTypes []string `json:"edge_types,omitempty"`
	NodeTypes []string `json:"node_types,omitempty"`
	Limit     int      `json:"limit,omitempty"`
	// RelationPolicies weights and depth-caps relation types, keyed by type
	// ("*" for every unlisted type). When set, each start node's neighbours
	// are scored — relation-weight product / (hops + 1), best path — Limit
	// keeps the best rather than the first found, and Scores is returned.
	// Unset, expansion is exactly what it was.
	RelationPolicies graph.RelationPolicies `json:"relation_policies,omitempty"`
	// AsOf expands the graph as it stood at this RFC 3339 instant.
	AsOf string `json:"as_of,omitempty"`
	// Boundary constrains the traversal to a contextual domain or time window
	// (hub stop types, excluded node/edge types, property equality, time range).
	Boundary *GraphBoundary `json:"boundary,omitempty"`
	// IncludeVectors keeps each node's embedding in the answer; left out by
	// default, as an agent has no use for hundreds of floats per node.
	IncludeVectors bool `json:"include_vectors,omitempty"`
}

// ToolExpandGraphResponse returns a subgraph around the requested nodes.
type ToolExpandGraphResponse struct {
	Nodes []*graph.GraphNode `json:"nodes"`
	Edges []*graph.GraphEdge `json:"edges"`
	// Scores is each reached node's best score over the start nodes; only
	// present when relation_policies was given.
	Scores map[string]float64 `json:"scores,omitempty"`
	// Support is, for each scored node but the seeds, the edges the caller
	// is served that give it its score over a served path (see
	// graph.ScoredNeighbor), from the seed that gave the best score; a node
	// without such an edge has none. The response may still leave out the
	// nodes on the way (node_types). Only set when relation_policies was
	// given, and left out when no node has a support.
	Support map[string]int `json:"support,omitempty"`
}

// ToolGetNodesRequest fetches graph nodes by ID.
type ToolGetNodesRequest struct {
	NodeIDs []string `json:"node_ids"`
	// IncludeVectors keeps each node's embedding in the answer; left out by
	// default, as an agent has no use for hundreds of floats per node.
	IncludeVectors bool `json:"include_vectors,omitempty"`
}

// ToolGetNodesResponse returns graph nodes.
type ToolGetNodesResponse struct {
	Nodes []*graph.GraphNode `json:"nodes"`
}

// ToolFindNodesRequest looks graph nodes up by what they are called.
type ToolFindNodesRequest struct {
	Names []string `json:"names"`
	// Optional filter, e.g. []string{"Concept"}. Empty means any type.
	NodeTypes []string `json:"node_types,omitempty"`
	// Per-name cap. Zero means the default.
	Limit int `json:"limit,omitempty"`
	// SkipChunks leaves chunks out of the match: a chunk is a passage, and one
	// that mentions a name matches it by containment. Chunk text, most of a
	// store's content, is then not decoded. A chunk is a node whose id
	// begins "chunk:", as ingest names them; document nodes, whose content is
	// their title or, untitled, their text, are still matched.
	SkipChunks bool `json:"skip_chunks,omitempty"`
	// IncludeVectors keeps each node's embedding in the answer; left out by
	// default, as an agent has no use for hundreds of floats per node.
	IncludeVectors bool `json:"include_vectors,omitempty"`
}

// ToolFindNodesResponse returns what each requested name resolved to.
type ToolFindNodesResponse struct {
	Matches []ToolNodeNameMatch `json:"matches"`
}

// ToolNodeNameMatch is one requested name and the nodes it found, best first.
type ToolNodeNameMatch struct {
	Name  string             `json:"name"`
	Nodes []*graph.GraphNode `json:"nodes"`
	// How the best node was found: "exact", "fold" (case/space/punctuation
	// collapsed), "alias" (entity resolution recorded the name as an alias of
	// this entity) or "contains", strongest first. Reported because they
	// carry very different confidence, and a caller acting on a "contains" hit
	// should be able to choose not to.
	Match string `json:"match,omitempty"`
}

// ToolGetChunksRequest fetches chunk records by chunk ID.
type ToolGetChunksRequest struct {
	ChunkIDs            []string `json:"chunk_ids"`
	RetrievalMode       string   `json:"retrieval_mode,omitempty"`
	DisableGraph        bool     `json:"disable_graph,omitempty"`
	GraphLight          bool     `json:"graph_light,omitempty"`
	MaxEntitiesPerChunk int      `json:"max_entities_per_chunk,omitempty"`
}

// ToolGetChunksResponse returns chunk records.
type ToolGetChunksResponse struct {
	Chunks []ToolChunk `json:"chunks"`
}

// ToolBuildContextRequest packs chunk text into a prompt context budget.
type ToolBuildContextRequest struct {
	ChunkIDs            []string `json:"chunk_ids"`
	MaxContextChunks    int      `json:"max_context_chunks,omitempty"`
	MaxContextChars     int      `json:"max_context_chars,omitempty"`
	PerDocumentLimit    int      `json:"per_document_limit,omitempty"`
	ChunkWindow         int      `json:"chunk_window,omitempty"`
	RetrievalMode       string   `json:"retrieval_mode,omitempty"`
	DisableGraph        bool     `json:"disable_graph,omitempty"`
	GraphLight          bool     `json:"graph_light,omitempty"`
	MaxEntitiesPerChunk int      `json:"max_entities_per_chunk,omitempty"`
}

// ToolBuildContextResponse returns packed chunks and the assembled context.
type ToolBuildContextResponse struct {
	Chunks  []GraphRAGChunkResult `json:"chunks"`
	Context string                `json:"context"`
}

// ToolSearchGraphRAGLexicalRequest performs no-embedder GraphRAG retrieval.
type ToolSearchGraphRAGLexicalRequest struct {
	Query               string         `json:"query"`
	Collection          string         `json:"collection,omitempty"`
	TopK                int            `json:"top_k,omitempty"`
	MaxHops             int            `json:"max_hops,omitempty"`
	MaxRelatedChunks    int            `json:"max_related_chunks,omitempty"`
	MaxContextChunks    int            `json:"max_context_chunks,omitempty"`
	MaxContextChars     int            `json:"max_context_chars,omitempty"`
	PerDocumentLimit    int            `json:"per_document_limit,omitempty"`
	ChunkWindow         int            `json:"chunk_window,omitempty"`
	DisableRerank       bool           `json:"disable_rerank,omitempty"`
	DiversityLambda     float64        `json:"diversity_lambda,omitempty"`
	EntityNames         []string       `json:"entity_names,omitempty"`
	Keywords            []string       `json:"keywords,omitempty"`
	AlternateQueries    []string       `json:"alternate_queries,omitempty"`
	RetrievalMode       string         `json:"retrieval_mode,omitempty"`
	DisableGraph        bool           `json:"disable_graph,omitempty"`
	GraphLight          bool           `json:"graph_light,omitempty"`
	MaxExpansionSeeds   int            `json:"max_expansion_seeds,omitempty"`
	MaxTraversalNodes   int            `json:"max_traversal_nodes,omitempty"`
	MaxEntitiesPerChunk int            `json:"max_entities_per_chunk,omitempty"`
	Plan                *RetrievalPlan `json:"plan,omitempty"`
	// ReturnPaths adds path retrieval among the query's entities; see
	// GraphRAGQueryOptions.ReturnPaths. The three below bound it.
	ReturnPaths      bool                   `json:"return_paths,omitempty"`
	PathMaxDepth     int                    `json:"path_max_depth,omitempty"`
	RelationPolicies graph.RelationPolicies `json:"relation_policies,omitempty"`
	MaxPaths         int                    `json:"max_paths,omitempty"`
}

// HasEmbedder reports whether the DB has an in-process embedder configured.
func (db *DB) HasEmbedder() bool {
	return db.embedder != nil
}

// GraphRAGTools returns the tool/function surface intended for external LLM orchestration.
func (db *DB) GraphRAGTools() *GraphRAGToolbox {
	return &GraphRAGToolbox{db: db}
}

// Query runs the composable CortexDB Query API through the toolbox surface.
func (t *GraphRAGToolbox) Query(ctx context.Context, req QueryRequest) (*QueryResponse, error) {
	return t.db.Query(ctx, req)
}

func (r ToolIngestDocumentRequest) review() reviewFields {
	return reviewFields{Status: r.ReviewStatus, By: r.ReviewedBy, At: r.ReviewedAt}
}
