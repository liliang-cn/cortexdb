package cortexdb

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPCoverageSweep(t *testing.T) {
	t.Setenv("CORTEXDB_RECALL_LOG", "1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "mcp_sweep.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := db.NewMCPServer(MCPServerOptions{})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Run(ctx, serverTransport)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "cov-client", Version: "v1"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	callOK := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      name,
			Arguments: args,
		})
		if err != nil {
			t.Fatalf("tool %s transport error: %v", name, err)
		}
		if res.IsError {
			raw, _ := json.Marshal(res.Content)
			t.Fatalf("tool %s returned tool error: %s", name, string(raw))
		}
		return res
	}
	callAny := func(name string, args map[string]any) {
		t.Helper()
		_, _ = session.CallTool(ctx, &mcp.CallToolParams{
			Name:      name,
			Arguments: args,
		})
	}

	// 1. Document ingest, entity/relation upsert, graph queries & analytics.
	callOK("ingest_document", map[string]any{
		"document_id": "doc-1",
		"title":       "Service Topology",
		"content":     "Alice owns checkout-service which depends on payments-db.",
	})
	entRes := callOK("upsert_entities", map[string]any{
		"document_id": "doc-1",
		"entities": []map[string]any{
			{"id": "entity:alice", "name": "Alice", "type": "person", "chunk_ids": []string{"chunk:doc-1:0"}},
			{"id": "entity:checkout", "name": "checkout-service", "type": "service", "chunk_ids": []string{"chunk:doc-1:0"}},
			{"id": "entity:payments", "name": "payments-db", "type": "database", "chunk_ids": []string{"chunk:doc-1:0"}},
			{"id": "entity:bob", "name": "Bob", "type": "person", "metadata": map[string]string{"team": "infra"}},
			{"id": "entity:temp", "name": "TempNode", "type": "service"},
		},
	})
	aliceID, checkoutID, paymentsID, tempID := "entity:alice", "entity:checkout", "entity:payments", "entity:temp"
	if entRes.StructuredContent != nil {
		raw, _ := json.Marshal(entRes.StructuredContent)
		var out ToolUpsertEntitiesResponse
		if json.Unmarshal(raw, &out) == nil && len(out.EntityNodeIDs) >= 5 {
			aliceID = out.EntityNodeIDs[0]
			checkoutID = out.EntityNodeIDs[1]
			paymentsID = out.EntityNodeIDs[2]
			tempID = out.EntityNodeIDs[4]
		}
	}
	relRes := callOK("upsert_relations", map[string]any{
		"document_id": "doc-1",
		"relations": []map[string]any{
			{"from": aliceID, "to": checkoutID, "type": "owns"},
			{"from": checkoutID, "to": paymentsID, "type": "depends_on"},
			{"from": "entity:bob", "to": paymentsID, "type": "maintains"},
		},
	})
	var edgeID string
	if relRes.StructuredContent != nil {
		raw, _ := json.Marshal(relRes.StructuredContent)
		var out ToolUpsertRelationsResponse
		if json.Unmarshal(raw, &out) == nil && len(out.EdgeIDs) > 0 {
			edgeID = out.EdgeIDs[0]
		}
	}

	callOK("search_text", map[string]any{"query": "checkout-service", "top_k": 5})
	callOK("cortex_query", map[string]any{"query": "checkout-service"})
	callOK("graph_schema", map[string]any{})
	callOK("graph_property_values", map[string]any{"key": "team"})
	callOK("graph_cypher_query", map[string]any{"query": "MATCH (n) RETURN n.name LIMIT 5"})
	callOK("rank_graph_nodes", map[string]any{"top_n": 5})
	callOK("predict_graph_edges", map[string]any{"node_id": aliceID, "max_results": 5})
	callOK("graph_statistics", map[string]any{})
	callOK("brain_stats", map[string]any{})
	callOK("disambiguate_mentions", map[string]any{"mentions": []string{"Alice", "checkout-service"}})
	callOK("aggregate_metadata", map[string]any{"type": "count", "field": "type"})
	callOK("representative_records", map[string]any{"group_by": "type", "max_per_group": 2})
	callAny("search_vector_range", map[string]any{"query": "checkout", "min_score": 0.1})
	callOK("search_chunks_by_entities", map[string]any{"entity_names": []string{"Alice"}})
	callOK("search_paths", map[string]any{"node_ids": []string{aliceID, paymentsID}, "max_depth": 3})
	callOK("expand_graph", map[string]any{"node_ids": []string{aliceID}, "max_hops": 2})
	callOK("get_nodes", map[string]any{"node_ids": []string{aliceID, checkoutID}})
	callOK("find_nodes", map[string]any{"names": []string{"Alice"}, "limit": 5})
	callOK("get_chunks", map[string]any{"chunk_ids": []string{"chunk:doc-1:0"}})
	if edgeID != "" {
		callOK("fact_provenance", map[string]any{"edge_id": edgeID})
	} else {
		callAny("fact_provenance", map[string]any{"edge_id": "missing"})
	}
	callOK("verify_claims", map[string]any{
		"claims": []map[string]any{
			{"subject": "Alice", "relation": "owns", "object": "checkout-service"},
		},
	})
	callOK("check_against_sources", map[string]any{
		"sentences": []map[string]any{
			{"text": "Alice owns checkout-service.", "sources": []string{"doc-1"}},
		},
	})
	callOK("graph_health", map[string]any{})
	callOK("uncited_facts", map[string]any{"limit": 10})
	callOK("build_context", map[string]any{"chunk_ids": []string{"chunk:doc-1:0"}})
	callOK("extract_conversation", map[string]any{
		"text": "Alice owns checkout-service and Bob maintains payments-db.",
	})
	callOK("search_graphrag_lexical", map[string]any{"query": "checkout-service", "top_k": 5})
	callAny("vector_dimension_repair", map[string]any{"dry_run": true})
	callOK("graph_list_all", map[string]any{"limit": 10})
	callOK("graph_export_page", map[string]any{"kind": "nodes", "limit": 10})

	// 2. Knowledge CRUD.
	callOK("knowledge_save", map[string]any{
		"knowledge_id": "know-1",
		"title":        "Runbook",
		"content":      "Restart checkout-service when latency spikes.",
	})
	callOK("knowledge_update", map[string]any{
		"knowledge_id": "know-1",
		"title":        "Runbook v2",
		"content":      "Check payments-db before restarting checkout-service.",
	})
	callOK("knowledge_get", map[string]any{"knowledge_id": "know-1"})
	callOK("knowledge_search", map[string]any{"query": "checkout-service", "top_k": 5})

	// 3. RDF / KnowledgeGraph + SHACL + RDFS inference tools.
	callOK("knowledge_graph_namespace_upsert", map[string]any{
		"prefix": "ex",
		"uri":    "http://example.org/",
	})
	callOK("knowledge_graph_namespace_list", map[string]any{})
	triple := map[string]any{
		"subject":   map[string]any{"kind": "iri", "value": "ex:Alice"},
		"predicate": map[string]any{"kind": "iri", "value": "ex:owns"},
		"object":    map[string]any{"kind": "iri", "value": "ex:Checkout"},
	}
	callOK("knowledge_graph_upsert", map[string]any{
		"triples": []map[string]any{
			triple,
			{
				"subject":   map[string]any{"kind": "iri", "value": "ex:Checkout"},
				"predicate": map[string]any{"kind": "iri", "value": "rdf:type"},
				"object":    map[string]any{"kind": "iri", "value": "ex:Service"},
			},
		},
	})
	callOK("knowledge_graph_find", map[string]any{
		"pattern": map[string]any{
			"subject": map[string]any{"kind": "iri", "value": "ex:Alice"},
		},
	})
	callOK("knowledge_graph_export", map[string]any{"format": "turtle"})
	callOK("knowledge_graph_import", map[string]any{
		"format":  "ntriples",
		"content": "<http://example.org/Bob> <http://example.org/maintains> <http://example.org/PaymentsDB> .\n",
	})
	callOK("knowledge_graph_query", map[string]any{
		"query": "SELECT ?s ?o WHERE { ?s <http://example.org/owns> ?o }",
	})
	callOK("knowledge_graph_infer_refresh", map[string]any{})
	callOK("knowledge_graph_infer_summary", map[string]any{})
	callAny("knowledge_graph_infer_explain", map[string]any{"triple": triple})
	callOK("knowledge_graph_infer_explain_match", map[string]any{
		"pattern": map[string]any{
			"subject": map[string]any{"kind": "iri", "value": "ex:Alice"},
		},
	})
	callAny("knowledge_graph_shacl_validate", map[string]any{
		"shapes": `@prefix sh: <http://www.w3.org/ns/shacl#> . @prefix ex: <http://example.org/> . ex:S a sh:NodeShape ; sh:targetClass ex:Service .`,
	})
	callAny("knowledge_graph_shacl_rules", map[string]any{
		"shapes": `@prefix sh: <http://www.w3.org/ns/shacl#> . @prefix ex: <http://example.org/> . ex:S a sh:NodeShape ; sh:targetClass ex:Service .`,
	})
	callOK("knowledge_graph_delete", map[string]any{
		"triples": []map[string]any{triple},
	})

	// 4. Memory CRUD, conflicts, standing rules, contracts.
	callOK("memory_save", map[string]any{
		"memory_id": "mem-1",
		"user_id":   "u1",
		"content":   "Always run tests with race detector before pushing.",
		"role":      "rule",
	})
	callOK("memory_update", map[string]any{
		"memory_id": "mem-1",
		"content":   "Always run go test -race before pushing.",
	})
	callOK("memory_get", map[string]any{"memory_id": "mem-1"})
	callOK("memory_search", map[string]any{"query": "race detector", "user_id": "u1"})
	callOK("memory_standing_rules", map[string]any{"max_rules": 10})
	callOK("memory_list_all", map[string]any{"limit": 10})
	callOK("memory_conflicts_scan", map[string]any{"limit": 10})
	callAny("memory_conflict_resolve", map[string]any{"winner_id": "mem-1", "loser_id": "mem-missing"})
	callOK("contract_tally", map[string]any{})
	callOK("contract_needs_attention", map[string]any{})

	// 5. High-level KnowledgeMemory facade tools.
	callOK("knowledge_memory_remember", map[string]any{
		"memory_id": "km-1",
		"user_id":   "u1",
		"content":   "Alice deployed checkout-service v2 to production.",
	})
	callOK("knowledge_memory_recall", map[string]any{
		"query":   "checkout-service",
		"user_id": "u1",
	})
	callOK("knowledge_memory_build_context_pack", map[string]any{
		"query":   "checkout-service",
		"user_id": "u1",
	})
	callOK("knowledge_memory_promote_to_knowledge", map[string]any{
		"memory_ids":   []string{"km-1"},
		"knowledge_id": "know-promoted-1",
		"title":        "Checkout Deploy",
	})
	callOK("knowledge_memory_expand_entity_context", map[string]any{
		"entity_names": []string{"Alice"},
	})
	callOK("knowledge_memory_neighbors", map[string]any{
		"node_id": aliceID,
	})
	callOK("knowledge_memory_shortest_path", map[string]any{
		"from_node_id": aliceID,
		"to_node_id":   paymentsID,
	})
	callOK("knowledge_memory_reflect", map[string]any{
		"recall": map[string]any{"query": "checkout-service", "user_id": "u1"},
	})
	callOK("knowledge_memory_consolidate", map[string]any{
		"reflect": map[string]any{
			"recall": map[string]any{"query": "checkout-service", "user_id": "u1"},
		},
		"user_id": "u1",
	})

	// 6. Temporal, changes, merge, recall log, workflow, decision, execution, rules, ontology.
	callOK("graph_history", map[string]any{"entity": aliceID})
	callOK("graph_snapshot", map[string]any{"as_of": "2030-01-01T00:00:00Z"})
	callOK("changes_since", map[string]any{"after": 0, "limit": 10})
	callOK("sweep_expired", map[string]any{"dry_run": true})
	callAny("recall_log_list", map[string]any{"limit": 10})
	callAny("recall_log_stats", map[string]any{})
	callOK("workflow_list", map[string]any{"limit": 10})
	callOK("workflow_tools_list", map[string]any{})
	callOK("workflow_policies_list", map[string]any{})
	callOK("execution_runs_list", map[string]any{"limit": 10})
	callOK("rules_list", map[string]any{})
	callOK("ontology_list", map[string]any{})
	callAny("decision_precedents", map[string]any{"topic": "checkout"})

	// 7. Deletions + error paths to exercise error returns in MCP adapters.
	callOK("delete_entities", map[string]any{"names": []string{tempID}})
	callOK("delete_document_graph", map[string]any{"document_id": "doc-1"})
	callOK("knowledge_delete", map[string]any{"knowledge_id": "know-1"})
	callOK("memory_delete", map[string]any{"memory_id": "mem-1"})

	// Trigger validation error branches on adapters.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"ingest_document", map[string]any{}},
		{"upsert_entities", map[string]any{}},
		{"upsert_relations", map[string]any{}},
		{"delete_entities", map[string]any{}},
		{"delete_document_graph", map[string]any{}},
		{"search_text", map[string]any{}},
		{"cortex_query", map[string]any{}},
		{"graph_property_values", map[string]any{}},
		{"graph_cypher_query", map[string]any{"query": "INVALID CYPHER"}},
		{"predict_graph_edges", map[string]any{}},
		{"aggregate_metadata", map[string]any{}},
		{"search_paths", map[string]any{}},
		{"expand_graph", map[string]any{}},
		{"get_nodes", map[string]any{}},
		{"find_nodes", map[string]any{}},
		{"get_chunks", map[string]any{}},
		{"build_context", map[string]any{}},
		{"extract_conversation", map[string]any{}},
		{"search_graphrag_lexical", map[string]any{}},
		{"knowledge_save", map[string]any{}},
		{"knowledge_update", map[string]any{}},
		{"knowledge_get", map[string]any{}},
		{"knowledge_search", map[string]any{}},
		{"knowledge_delete", map[string]any{}},
		{"knowledge_graph_namespace_upsert", map[string]any{}},
		{"knowledge_graph_upsert", map[string]any{}},
		{"knowledge_graph_delete", map[string]any{}},
		{"knowledge_graph_import", map[string]any{}},
		{"knowledge_graph_query", map[string]any{"query": "INVALID SPARQL"}},
		{"memory_save", map[string]any{}},
		{"memory_update", map[string]any{}},
		{"memory_get", map[string]any{}},
		{"memory_search", map[string]any{}},
		{"memory_delete", map[string]any{}},
		{"knowledge_memory_remember", map[string]any{}},
		{"knowledge_memory_recall", map[string]any{}},
		{"knowledge_memory_build_context_pack", map[string]any{}},
		{"knowledge_memory_promote_to_knowledge", map[string]any{}},
		{"knowledge_memory_expand_entity_context", map[string]any{}},
		{"knowledge_memory_neighbors", map[string]any{}},
		{"knowledge_memory_shortest_path", map[string]any{}},
		{"knowledge_memory_reflect", map[string]any{}},
		{"knowledge_memory_consolidate", map[string]any{}},
		// Exercise remaining MCP tool adapters (ontology, inference, rules, workflow, execution, decision, temporal, merge, imported tables).
		{"ontology_save", map[string]any{"name": "default"}},
		{"ontology_get", map[string]any{"name": "default"}},
		{"ontology_history", map[string]any{"name": "default"}},
		{"ontology_diff", map[string]any{"from_version": 1, "to_version": 1}},
		{"ontology_draft", map[string]any{}},
		{"ontology_delete", map[string]any{"name": "missing"}},
		{"ontology_action_list", map[string]any{}},
		{"ontology_action_apply", map[string]any{}},
		{"apply_inference", map[string]any{}},
		{"inference_explain", map[string]any{}},
		{"build_community_hierarchy", map[string]any{}},
		{"global_search", map[string]any{"query": "checkout"}},
		{"object_set_resolve", map[string]any{}},
		{"rules_save", map[string]any{}},
		{"rules_apply", map[string]any{}},
		{"rules_delete", map[string]any{"rule_id": "missing"}},
		{"decision_record", map[string]any{"title": "Use PostgreSQL", "rationale": "ACID"}},
		{"decision_chain", map[string]any{"decision_id": "missing"}},
		{"execution_run_start", map[string]any{"name": "sweep-run"}},
		{"execution_step_begin", map[string]any{"run_id": "missing", "name": "s1"}},
		{"execution_step_end", map[string]any{"step_id": "missing", "status": "completed"}},
		{"execution_step_record", map[string]any{"run_id": "missing", "name": "s1"}},
		{"execution_run_finish", map[string]any{"run_id": "missing", "status": "completed"}},
		{"execution_run_get", map[string]any{"run_id": "missing"}},
		{"execution_run_replay", map[string]any{"run_id": "missing"}},
		{"execution_step_lineage", map[string]any{"step_id": "missing"}},
		{"workflow_save", map[string]any{}},
		{"workflow_definition_get", map[string]any{"workflow_id": "missing"}},
		{"workflow_start", map[string]any{"workflow_id": "missing"}},
		{"workflow_get", map[string]any{"run_id": "missing"}},
		{"workflow_claim", map[string]any{"run_id": "missing", "worker_id": "w1"}},
		{"workflow_report", map[string]any{"run_id": "missing", "node_id": "n1", "worker_id": "w1", "status": "completed"}},
		{"workflow_cancel", map[string]any{"run_id": "missing"}},
		{"workflow_observations", map[string]any{"run_id": "missing"}},
		{"workflow_tool_register", map[string]any{"name": "t1"}},
		{"workflow_tool_call_start", map[string]any{"run_id": "missing", "node_id": "n1", "tool_name": "t1"}},
		{"workflow_tool_call_end", map[string]any{"call_id": "missing", "status": "ok"}},
		{"workflow_tool_invoke", map[string]any{"tool_name": "missing"}},
		{"workflow_policy_save", map[string]any{}},
		{"capability_discover", map[string]any{"query": "checkout"}},
		{"dual_graph_template_list", map[string]any{}},
		{"dual_graph_template_install", map[string]any{"template_id": "missing"}},
		{"side_graph_list", map[string]any{}},
		{"side_graph_write", map[string]any{"name": "sg1", "nodes": []map[string]any{}}},
		{"side_graph_read", map[string]any{"name": "sg1"}},
		{"side_graph_drop", map[string]any{"name": "sg1"}},
		{"graph_diff", map[string]any{"from": "2020-01-01T00:00:00Z", "to": "2030-01-01T00:00:00Z"}},
		{"vacuum_graph", map[string]any{"dry_run": true}},
		{"merge_entities", map[string]any{"target_id": aliceID, "source_ids": []string{}}},
		{"unmerge_entities", map[string]any{"merge_id": "missing"}},
		{"imported_tables_list", map[string]any{}},
		{"imported_tables_describe", map[string]any{"table": "missing"}},
		{"imported_tables_query", map[string]any{"sql": "SELECT 1"}},
		{"recall_log_get", map[string]any{"id": 1}},
		{"recall_feedback", map[string]any{"log_id": 1, "useful": true}},
		{"recall_feedback_export", map[string]any{}},
		{"knowledge_graph_history", map[string]any{}},
		{"search_media", map[string]any{"query": "test"}},
		{"ingest_media", map[string]any{}},
	} {
		callAny(tc.name, tc.args)
	}

	// Exercise Toolbox.Call dispatchers for rule, temporal, decision, execution, workflow, and recall_log tools.
	tb := db.GraphRAGTools()
	for _, name := range []string{
		"rules_list", "rules_save", "rules_apply", "rules_delete",
		"graph_snapshot", "graph_diff", "vacuum_graph", "graph_history",
		"decision_record", "decision_chain", "decision_precedents",
		"execution_run_start", "execution_runs_list", "execution_run_get",
		"workflow_list", "workflow_tools_list", "workflow_policies_list",
		"recall_log_list", "recall_log_stats",
		"imported_tables_list",
		"merge_entities", "changes_since", "sweep_expired",
	} {
		_, _ = tb.Call(ctx, name, json.RawMessage(`{}`))
	}

	cancel()
	<-errCh
}
