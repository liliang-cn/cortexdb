package cortexdb

import (
	"context"
	"log/slog"

	cortexdbroot "github.com/liliang-cn/cortexdb/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultMCPServerName  = "cortexdb-graphrag"
	defaultMCPServerTitle = "CortexDB GraphRAG"
)

// MCPServerOptions configures the CortexDB MCP server wrapper.
type MCPServerOptions struct {
	Implementation *mcp.Implementation
	Instructions   string
	Logger         *slog.Logger
}

// NewMCPServer returns an MCP server that exposes the GraphRAG tool surface.
func (db *DB) NewMCPServer(opts MCPServerOptions) *mcp.Server {
	impl := opts.Implementation
	if impl == nil {
		impl = &mcp.Implementation{
			Name:    defaultMCPServerName,
			Title:   defaultMCPServerTitle,
			Version: cortexdbroot.Version,
		}
	}

	instructions := opts.Instructions
	if instructions == "" {
		instructions = defaultMCPInstructions
	}

	server := mcp.NewServer(impl, &mcp.ServerOptions{
		Instructions: instructions,
		Logger:       opts.Logger,
	})
	server.AddReceivingMiddleware(MCPCallMiddleware(LocalClientInfo()))

	toolbox := db.GraphRAGTools()
	definitions := make(map[string]ToolDefinition, len(toolbox.Definitions()))
	for _, definition := range toolbox.Definitions() {
		definitions[definition.Name] = definition
	}
	addInferenceMCPTools(server, definitions, toolbox)
	addRuleMCPTools(server, definitions, toolbox)
	addOntologyMCPTools(server, definitions, toolbox)
	// --- decision ledger (pkg/cortexdb/decision_tooldefs.go) ---
	addDecisionMCPTools(server, definitions, db)
	addExecutionMCPTools(server, definitions, db)
	addWorkflowMCPTools(server, definitions, db)
	// --- end decision ledger ---
	// --- point-in-time reads (pkg/cortexdb/temporal_tooldefs.go) ---
	addTemporalMCPTools(server, definitions, db)
	addKnowledgeGraphHistoryMCPTool(server, definitions, db)
	addExpiryMCPTools(server, definitions, db)
	addMediaMCPTools(server, definitions, toolbox)
	// --- end point-in-time reads ---
	addMergeMCPTools(server, definitions, toolbox)
	addChangeMCPTools(server, definitions, db)
	addRecallLogMCPTools(server, definitions, db)
	addImportedTablesMCPTools(server, definitions, toolbox)

	addGraphRAGMCPTool(server, definitions["ingest_document"], func(ctx context.Context, req ToolIngestDocumentRequest) (ToolIngestDocumentResponse, error) {
		resp, err := toolbox.IngestDocument(ctx, req)
		if err != nil {
			return ToolIngestDocumentResponse{}, err
		}
		if resp == nil {
			return ToolIngestDocumentResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["upsert_entities"], func(ctx context.Context, req ToolUpsertEntitiesRequest) (ToolUpsertEntitiesResponse, error) {
		resp, err := toolbox.UpsertEntities(ctx, req)
		if err != nil {
			return ToolUpsertEntitiesResponse{}, err
		}
		if resp == nil {
			return ToolUpsertEntitiesResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["delete_entities"], func(ctx context.Context, req ToolDeleteEntitiesRequest) (ToolDeleteEntitiesResponse, error) {
		resp, err := toolbox.DeleteEntities(ctx, req)
		if err != nil || resp == nil {
			return ToolDeleteEntitiesResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["delete_document_graph"], func(ctx context.Context, req ToolDeleteDocumentGraphRequest) (ToolDeleteDocumentGraphResponse, error) {
		resp, err := toolbox.DeleteDocumentGraph(ctx, req)
		if err != nil || resp == nil {
			return ToolDeleteDocumentGraphResponse{}, err
		}
		return *resp, nil
	})

	addGraphRAGMCPTool(server, definitions["upsert_relations"], func(ctx context.Context, req ToolUpsertRelationsRequest) (ToolUpsertRelationsResponse, error) {
		resp, err := toolbox.UpsertRelations(ctx, req)
		if err != nil {
			return ToolUpsertRelationsResponse{}, err
		}
		if resp == nil {
			return ToolUpsertRelationsResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["search_text"], func(ctx context.Context, req ToolSearchTextRequest) (ToolSearchTextResponse, error) {
		resp, err := toolbox.SearchText(ctx, req)
		if err != nil {
			return ToolSearchTextResponse{}, err
		}
		if resp == nil {
			return ToolSearchTextResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["cortex_query"], func(ctx context.Context, req QueryRequest) (QueryResponse, error) {
		resp, err := toolbox.Query(ctx, req)
		if err != nil {
			return QueryResponse{}, err
		}
		if resp == nil {
			return QueryResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["graph_schema"], func(ctx context.Context, req GraphSchemaRequest) (GraphSchemaResponse, error) {
		res, err := toolbox.GraphSchema(ctx, req)
		if err != nil {
			return GraphSchemaResponse{}, err
		}
		return *res, nil
	})
	addGraphRAGMCPTool(server, definitions["graph_property_values"], func(ctx context.Context, req GraphPropertyValuesRequest) (GraphPropertyValuesResponse, error) {
		res, err := toolbox.GraphPropertyValues(ctx, req)
		if err != nil {
			return GraphPropertyValuesResponse{}, err
		}
		return *res, nil
	})
	addGraphRAGMCPTool(server, definitions["graph_cypher_query"], func(ctx context.Context, req CypherQueryRequest) (CypherQueryResponse, error) {
		res, err := toolbox.GraphCypherQuery(ctx, req)
		if err != nil {
			return CypherQueryResponse{}, err
		}
		return *res, nil
	})
	addGraphRAGMCPTool(server, definitions["rank_graph_nodes"], func(ctx context.Context, req ToolRankGraphNodesRequest) (ToolRankGraphNodesResponse, error) {
		res, err := toolbox.RankGraphNodes(ctx, req)
		if err != nil {
			return ToolRankGraphNodesResponse{}, err
		}
		return *res, nil
	})
	addGraphRAGMCPTool(server, definitions["predict_graph_edges"], func(ctx context.Context, req ToolPredictGraphEdgesRequest) (ToolPredictGraphEdgesResponse, error) {
		res, err := toolbox.PredictGraphEdges(ctx, req)
		if err != nil {
			return ToolPredictGraphEdgesResponse{}, err
		}
		return *res, nil
	})
	addGraphRAGMCPTool(server, definitions["graph_statistics"], func(ctx context.Context, req ToolGraphStatisticsRequest) (ToolGraphStatisticsResponse, error) {
		res, err := toolbox.GraphStatistics(ctx, req)
		if err != nil {
			return ToolGraphStatisticsResponse{}, err
		}
		return *res, nil
	})
	addGraphRAGMCPTool(server, definitions["brain_stats"], func(ctx context.Context, _ BrainStatsRequest) (BrainStats, error) {
		res, err := db.BrainStats(ctx)
		if err != nil {
			return BrainStats{}, err
		}
		return *res, nil
	})
	addGraphRAGMCPTool(server, definitions["disambiguate_mentions"], func(ctx context.Context, req ToolDisambiguateMentionsRequest) (DisambiguationResult, error) {
		res, err := toolbox.DisambiguateMentions(ctx, req)
		if err != nil {
			return DisambiguationResult{}, err
		}
		return *res, nil
	})
	addGraphRAGMCPTool(server, definitions["aggregate_metadata"], func(ctx context.Context, req ToolAggregateMetadataRequest) (ToolAggregateMetadataResponse, error) {
		res, err := toolbox.AggregateMetadata(ctx, req)
		if err != nil {
			return ToolAggregateMetadataResponse{}, err
		}
		return *res, nil
	})
	addGraphRAGMCPTool(server, definitions["representative_records"], func(ctx context.Context, req ToolRepresentativeRecordsRequest) (ToolRepresentativeRecordsResponse, error) {
		res, err := toolbox.RepresentativeRecords(ctx, req)
		if err != nil {
			return ToolRepresentativeRecordsResponse{}, err
		}
		return *res, nil
	})
	addGraphRAGMCPTool(server, definitions["search_vector_range"], func(ctx context.Context, req ToolSearchVectorRangeRequest) (ToolSearchVectorRangeResponse, error) {
		resp, err := toolbox.SearchVectorRange(ctx, req)
		if err != nil {
			return ToolSearchVectorRangeResponse{}, err
		}
		if resp == nil {
			return ToolSearchVectorRangeResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["search_chunks_by_entities"], func(ctx context.Context, req ToolSearchChunksByEntitiesRequest) (ToolSearchChunksByEntitiesResponse, error) {
		resp, err := toolbox.SearchChunksByEntities(ctx, req)
		if err != nil {
			return ToolSearchChunksByEntitiesResponse{}, err
		}
		if resp == nil {
			return ToolSearchChunksByEntitiesResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["search_paths"], func(ctx context.Context, req ToolSearchPathsRequest) (ToolSearchPathsResponse, error) {
		resp, err := toolbox.SearchPaths(ctx, req)
		if err != nil {
			return ToolSearchPathsResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["expand_graph"], func(ctx context.Context, req ToolExpandGraphRequest) (ToolExpandGraphResponse, error) {
		resp, err := toolbox.ExpandGraph(ctx, req)
		if err != nil {
			return ToolExpandGraphResponse{}, err
		}
		if resp == nil {
			return ToolExpandGraphResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["get_nodes"], func(ctx context.Context, req ToolGetNodesRequest) (ToolGetNodesResponse, error) {
		resp, err := toolbox.GetNodes(ctx, req)
		if err != nil {
			return ToolGetNodesResponse{}, err
		}
		if resp == nil {
			return ToolGetNodesResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["find_nodes"], func(ctx context.Context, req ToolFindNodesRequest) (ToolFindNodesResponse, error) {
		resp, err := toolbox.FindNodes(ctx, req)
		if err != nil {
			return ToolFindNodesResponse{}, err
		}
		if resp == nil {
			return ToolFindNodesResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["get_chunks"], func(ctx context.Context, req ToolGetChunksRequest) (ToolGetChunksResponse, error) {
		resp, err := toolbox.GetChunks(ctx, req)
		if err != nil {
			return ToolGetChunksResponse{}, err
		}
		if resp == nil {
			return ToolGetChunksResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["fact_provenance"], func(ctx context.Context, req ToolFactProvenanceRequest) (ToolFactProvenanceResponse, error) {
		return db.FactProvenanceTool(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["verify_claims"], func(ctx context.Context, req ToolVerifyClaimsRequest) (VerifyClaimsResult, error) {
		return db.VerifyClaimsTool(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["check_against_sources"], func(ctx context.Context, req CheckAgainstSourcesRequest) (CheckAgainstSourcesResponse, error) {
		return db.CheckAgainstSources(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["graph_health"], func(ctx context.Context, req ToolGraphHealthRequest) (GraphHealthReport, error) {
		return db.GraphHealthTool(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["uncited_facts"], func(ctx context.Context, req ToolUncitedFactsRequest) (ToolUncitedFactsResponse, error) {
		return db.UncitedFactsTool(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["build_context"], func(ctx context.Context, req ToolBuildContextRequest) (ToolBuildContextResponse, error) {
		resp, err := toolbox.BuildContext(ctx, req)
		if err != nil {
			return ToolBuildContextResponse{}, err
		}
		if resp == nil {
			return ToolBuildContextResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["extract_conversation"], func(ctx context.Context, req ToolExtractConversationRequest) (ToolExtractConversationResponse, error) {
		resp, err := toolbox.ExtractConversation(ctx, req)
		if err != nil {
			return ToolExtractConversationResponse{}, err
		}
		if resp == nil {
			return ToolExtractConversationResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["search_graphrag_lexical"], func(ctx context.Context, req ToolSearchGraphRAGLexicalRequest) (GraphRAGQueryResult, error) {
		resp, err := toolbox.SearchGraphRAGLexical(ctx, req)
		if err != nil {
			return GraphRAGQueryResult{}, err
		}
		if resp == nil {
			return GraphRAGQueryResult{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["vector_dimension_repair"], func(ctx context.Context, req VectorDimensionRepairRequest) (VectorDimensionRepairResponse, error) {
		resp, err := db.RepairVectorDimensions(ctx, req)
		if err != nil {
			if resp != nil {
				return *resp, err
			}
			return VectorDimensionRepairResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_save"], func(ctx context.Context, req KnowledgeSaveRequest) (KnowledgeSaveResponse, error) {
		resp, err := toolbox.SaveKnowledge(ctx, req)
		if err != nil {
			return KnowledgeSaveResponse{}, err
		}
		if resp == nil {
			return KnowledgeSaveResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_update"], func(ctx context.Context, req KnowledgeUpdateRequest) (KnowledgeSaveResponse, error) {
		resp, err := toolbox.UpdateKnowledge(ctx, req)
		if err != nil {
			return KnowledgeSaveResponse{}, err
		}
		if resp == nil {
			return KnowledgeSaveResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_get"], func(ctx context.Context, req KnowledgeGetRequest) (KnowledgeGetResponse, error) {
		resp, err := toolbox.GetKnowledge(ctx, req)
		if err != nil {
			return KnowledgeGetResponse{}, err
		}
		if resp == nil {
			return KnowledgeGetResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_search"], func(ctx context.Context, req KnowledgeSearchRequest) (KnowledgeSearchResponse, error) {
		resp, err := toolbox.SearchKnowledge(ctx, req)
		if err != nil {
			return KnowledgeSearchResponse{}, err
		}
		if resp == nil {
			return KnowledgeSearchResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_delete"], func(ctx context.Context, req KnowledgeDeleteRequest) (KnowledgeDeleteResponse, error) {
		resp, err := toolbox.DeleteKnowledge(ctx, req)
		if err != nil {
			return KnowledgeDeleteResponse{}, err
		}
		if resp == nil {
			return KnowledgeDeleteResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_namespace_upsert"], func(ctx context.Context, req KnowledgeGraphNamespaceUpsertRequest) (KnowledgeGraphNamespaceUpsertResponse, error) {
		resp, err := toolbox.UpsertKnowledgeNamespace(ctx, req)
		if err != nil {
			return KnowledgeGraphNamespaceUpsertResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphNamespaceUpsertResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_namespace_list"], func(ctx context.Context, _ struct{}) (KnowledgeGraphNamespaceListResponse, error) {
		resp, err := toolbox.ListKnowledgeNamespaces(ctx)
		if err != nil {
			return KnowledgeGraphNamespaceListResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphNamespaceListResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_upsert"], func(ctx context.Context, req KnowledgeGraphUpsertRequest) (KnowledgeGraphUpsertResponse, error) {
		resp, err := toolbox.UpsertKnowledgeGraph(ctx, req)
		if err != nil {
			return KnowledgeGraphUpsertResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphUpsertResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_find"], func(ctx context.Context, req KnowledgeGraphFindRequest) (KnowledgeGraphFindResponse, error) {
		resp, err := toolbox.FindKnowledgeGraph(ctx, req)
		if err != nil {
			return KnowledgeGraphFindResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphFindResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_delete"], func(ctx context.Context, req KnowledgeGraphDeleteRequest) (KnowledgeGraphDeleteResponse, error) {
		resp, err := toolbox.DeleteKnowledgeGraph(ctx, req)
		if err != nil {
			return KnowledgeGraphDeleteResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphDeleteResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_import"], func(ctx context.Context, req KnowledgeGraphImportRequest) (KnowledgeGraphImportResponse, error) {
		resp, err := toolbox.ImportKnowledgeGraph(ctx, req)
		if err != nil {
			return KnowledgeGraphImportResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphImportResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_export"], func(ctx context.Context, req KnowledgeGraphExportRequest) (KnowledgeGraphExportResponse, error) {
		resp, err := toolbox.ExportKnowledgeGraph(ctx, req)
		if err != nil {
			return KnowledgeGraphExportResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphExportResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_query"], func(ctx context.Context, req KnowledgeGraphQueryRequest) (KnowledgeGraphQueryResponse, error) {
		resp, err := toolbox.QueryKnowledgeGraph(ctx, req)
		if err != nil {
			return KnowledgeGraphQueryResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphQueryResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_shacl_validate"], func(ctx context.Context, req KnowledgeGraphSHACLValidateRequest) (KnowledgeGraphSHACLValidateResponse, error) {
		resp, err := toolbox.ValidateKnowledgeGraphSHACL(ctx, req)
		if err != nil {
			return KnowledgeGraphSHACLValidateResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphSHACLValidateResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_shacl_rules"], func(ctx context.Context, req KnowledgeGraphSHACLRulesRequest) (KnowledgeGraphSHACLRulesResponse, error) {
		resp, err := toolbox.ApplyKnowledgeGraphSHACLRules(ctx, req)
		if err != nil {
			return KnowledgeGraphSHACLRulesResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphSHACLRulesResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_infer_refresh"], func(ctx context.Context, req KnowledgeGraphInferenceRefreshRequest) (KnowledgeGraphInferenceRefreshResponse, error) {
		resp, err := toolbox.RefreshKnowledgeGraphInference(ctx, req)
		if err != nil {
			return KnowledgeGraphInferenceRefreshResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphInferenceRefreshResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_infer_summary"], func(ctx context.Context, req KnowledgeGraphInferenceSummaryRequest) (KnowledgeGraphInferenceSummaryResponse, error) {
		resp, err := toolbox.SummarizeKnowledgeGraphInference(ctx, req)
		if err != nil {
			return KnowledgeGraphInferenceSummaryResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphInferenceSummaryResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_infer_explain"], func(ctx context.Context, req KnowledgeGraphInferenceExplainRequest) (KnowledgeGraphInferenceExplainResponse, error) {
		resp, err := toolbox.ExplainKnowledgeGraphInference(ctx, req)
		if err != nil {
			return KnowledgeGraphInferenceExplainResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphInferenceExplainResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_graph_infer_explain_match"], func(ctx context.Context, req KnowledgeGraphInferenceExplainMatchRequest) (KnowledgeGraphInferenceExplainMatchResponse, error) {
		resp, err := toolbox.ExplainKnowledgeGraphInferenceMatch(ctx, req)
		if err != nil {
			return KnowledgeGraphInferenceExplainMatchResponse{}, err
		}
		if resp == nil {
			return KnowledgeGraphInferenceExplainMatchResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["memory_save"], func(ctx context.Context, req MemorySaveRequest) (MemorySaveResponse, error) {
		resp, err := toolbox.SaveMemory(ctx, req)
		if err != nil {
			return MemorySaveResponse{}, err
		}
		if resp == nil {
			return MemorySaveResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["memory_update"], func(ctx context.Context, req MemoryUpdateRequest) (MemorySaveResponse, error) {
		resp, err := toolbox.UpdateMemory(ctx, req)
		if err != nil {
			return MemorySaveResponse{}, err
		}
		if resp == nil {
			return MemorySaveResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["contract_tally"], func(ctx context.Context, req ContractTallyRequest) (ContractTally, error) {
		return db.ContractTallyTool(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["contract_needs_attention"], func(ctx context.Context, req NeedsAttentionRequest) (NeedsAttentionResponse, error) {
		return db.NeedsAttentionTool(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["memory_conflicts_scan"], func(ctx context.Context, req MemoryConflictsScanRequest) (MemoryConflictsScanResponse, error) {
		resp, err := db.ScanMemoryConflictsTool(ctx, req)
		if err != nil || resp == nil {
			return MemoryConflictsScanResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["memory_conflict_resolve"], func(ctx context.Context, req MemoryConflictResolveRequest) (MemoryConflictResolveResponse, error) {
		resp, err := db.ResolveMemoryConflictTool(ctx, req)
		if err != nil || resp == nil {
			return MemoryConflictResolveResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["graph_list_all"], func(ctx context.Context, req GraphListAllRequest) (GraphListAllResponse, error) {
		resp, err := db.ListGraphAll(ctx, req)
		if err != nil || resp == nil {
			return GraphListAllResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["graph_export_page"], func(ctx context.Context, req GraphExportPageRequest) (GraphExportPageResponse, error) {
		resp, err := db.ExportGraphPage(ctx, req)
		if err != nil || resp == nil {
			return GraphExportPageResponse{}, err
		}
		return *resp, nil
	})

	addGraphRAGMCPTool(server, definitions["memory_standing_rules"], func(ctx context.Context, req StandingRulesRequest) (StandingRulesResponse, error) {
		resp, err := db.StandingRules(ctx, req)
		if err != nil || resp == nil {
			return StandingRulesResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["memory_list_all"], func(ctx context.Context, req MemoryListAllRequest) (MemoryListAllResponse, error) {
		resp, err := db.ListAllMemoriesPaged(ctx, req)
		if err != nil || resp == nil {
			return MemoryListAllResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["memory_get"], func(ctx context.Context, req MemoryGetRequest) (MemoryGetResponse, error) {
		resp, err := toolbox.GetMemory(ctx, req)
		if err != nil {
			return MemoryGetResponse{}, err
		}
		if resp == nil {
			return MemoryGetResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["memory_search"], func(ctx context.Context, req MemorySearchRequest) (MemorySearchResponse, error) {
		resp, err := toolbox.SearchMemory(ctx, req)
		if err != nil {
			return MemorySearchResponse{}, err
		}
		if resp == nil {
			return MemorySearchResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["memory_delete"], func(ctx context.Context, req MemoryDeleteRequest) (MemoryDeleteResponse, error) {
		resp, err := toolbox.DeleteMemory(ctx, req)
		if err != nil {
			return MemoryDeleteResponse{}, err
		}
		if resp == nil {
			return MemoryDeleteResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_memory_remember"], func(ctx context.Context, req KnowledgeMemoryRememberRequest) (KnowledgeMemoryRememberResponse, error) {
		resp, err := toolbox.KnowledgeMemoryRemember(ctx, req)
		if err != nil {
			return KnowledgeMemoryRememberResponse{}, err
		}
		if resp == nil {
			return KnowledgeMemoryRememberResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_memory_recall"], func(ctx context.Context, req KnowledgeMemoryRecallRequest) (KnowledgeMemoryRecallResponse, error) {
		resp, err := toolbox.KnowledgeMemoryRecall(ctx, req)
		if err != nil {
			return KnowledgeMemoryRecallResponse{}, err
		}
		if resp == nil {
			return KnowledgeMemoryRecallResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_memory_build_context_pack"], func(ctx context.Context, req KnowledgeMemoryBuildContextPackRequest) (KnowledgeMemoryBuildContextPackResponse, error) {
		resp, err := toolbox.KnowledgeMemoryBuildContextPack(ctx, req)
		if err != nil {
			return KnowledgeMemoryBuildContextPackResponse{}, err
		}
		if resp == nil {
			return KnowledgeMemoryBuildContextPackResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_memory_promote_to_knowledge"], func(ctx context.Context, req KnowledgeMemoryPromoteToKnowledgeRequest) (KnowledgeMemoryPromoteToKnowledgeResponse, error) {
		resp, err := toolbox.KnowledgeMemoryPromoteToKnowledge(ctx, req)
		if err != nil {
			return KnowledgeMemoryPromoteToKnowledgeResponse{}, err
		}
		if resp == nil {
			return KnowledgeMemoryPromoteToKnowledgeResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_memory_expand_entity_context"], func(ctx context.Context, req KnowledgeMemoryExpandEntityContextRequest) (KnowledgeMemoryExpandEntityContextResponse, error) {
		resp, err := toolbox.KnowledgeMemoryExpandEntityContext(ctx, req)
		if err != nil {
			return KnowledgeMemoryExpandEntityContextResponse{}, err
		}
		if resp == nil {
			return KnowledgeMemoryExpandEntityContextResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_memory_neighbors"], func(ctx context.Context, req KnowledgeMemoryNeighborsRequest) (KnowledgeMemoryNeighborsResponse, error) {
		resp, err := toolbox.KnowledgeMemoryNeighbors(ctx, req)
		if err != nil {
			return KnowledgeMemoryNeighborsResponse{}, err
		}
		if resp == nil {
			return KnowledgeMemoryNeighborsResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_memory_shortest_path"], func(ctx context.Context, req KnowledgeMemoryShortestPathRequest) (KnowledgeMemoryShortestPathResponse, error) {
		resp, err := toolbox.KnowledgeMemoryShortestPath(ctx, req)
		if err != nil {
			return KnowledgeMemoryShortestPathResponse{}, err
		}
		if resp == nil {
			return KnowledgeMemoryShortestPathResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_memory_reflect"], func(ctx context.Context, req KnowledgeMemoryReflectRequest) (KnowledgeMemoryReflectResponse, error) {
		resp, err := toolbox.KnowledgeMemoryReflect(ctx, req)
		if err != nil {
			return KnowledgeMemoryReflectResponse{}, err
		}
		if resp == nil {
			return KnowledgeMemoryReflectResponse{}, nil
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["knowledge_memory_consolidate"], func(ctx context.Context, req KnowledgeMemoryConsolidateRequest) (KnowledgeMemoryConsolidateResponse, error) {
		resp, err := toolbox.KnowledgeMemoryConsolidate(ctx, req)
		if err != nil {
			return KnowledgeMemoryConsolidateResponse{}, err
		}
		if resp == nil {
			return KnowledgeMemoryConsolidateResponse{}, nil
		}
		return *resp, nil
	})

	return server
}

// RunMCPStdio runs the CortexDB MCP server over stdin/stdout.
func (db *DB) RunMCPStdio(ctx context.Context, opts MCPServerOptions) error {
	return db.NewMCPServer(opts).Run(ctx, &mcp.StdioTransport{})
}

func addGraphRAGMCPTool[In, Out any](server *mcp.Server, definition ToolDefinition, handler func(context.Context, In) (Out, error)) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        definition.Name,
		Description: definition.Description,
		Annotations: definition.MCPAnnotations(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input In) (*mcp.CallToolResult, Out, error) {
		output, err := handler(ctx, input)
		if err != nil {
			var zero Out
			return nil, zero, err
		}
		return nil, output, nil
	})
}

const defaultMCPInstructions = "Prefer the high-level knowledge_memory_* tools when you want CortexDB to act as a unified KnowledgeMemory across episodic memory, durable knowledge, graph expansion, reflection, and context packing. Use knowledge_* and memory_* when you need lower-level direct control over those individual stores. Use ontology_* to define the active entity and relation schema when you want validated knowledge-graph writes; use apply_inference to materialize deterministic inferred edges with provenance; fall back to the lower-level GraphRAG tools only when you need finer control. For search and recall, prefer sending a structured plan object that includes query, keywords, alternate_queries, entity_names, retrieval_mode, and filters. First expand the user's goal into many keywords, aliases, synonyms, abbreviations, and multilingual variants, then pass them through the plan or the legacy keywords and alternate_queries fields. Supply entity_names when known so graph expansion can recover results even if lexical seeds are sparse. Prefer retrieval_mode=lexical|graph|auto to control graph cost. When latency matters, set graph_light=true and optionally cap max_expansion_seeds, max_traversal_nodes, and max_entities_per_chunk. disable_graph remains only as a legacy compatibility alias."
