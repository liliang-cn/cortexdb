package cortexdb

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
)

// toolWrites is the deliberate decision for every tool the toolbox defines:
// true when calling it can change the brain, false when it only reads.
//
// It is an expectation table and not a derived list on purpose. Mutates is a
// bool, so its zero value is false, so a tool definition that says nothing
// about itself is claiming to be a read — the one direction that is dangerous,
// because a read-only key would then be handed a write. Reviewer attention is
// not a control for that: the missing line looks like every other definition.
// So the completeness test below fails on any name that is not in this table,
// which makes adding a tool a compile-and-CI-visible decision taken here, in
// the file whose whole subject is which tools write.
var toolWrites = map[string]bool{
	// GraphRAG ingest and graph editing.
	"ingest_document":       true,
	"ingest_media":          true,
	"upsert_entities":       true,
	"upsert_relations":      true,
	"delete_entities":       true,
	"delete_document_graph": true,
	"merge_entities":        true,
	"unmerge_entities":      true,
	// dry_run makes the two deletes above read-only for one argument value,
	// which authorization never sees. A tool that can write is a write.
	"extract_conversation":    true, // persist=true writes graph and knowledge
	"vector_dimension_repair": true, // re-embeds and rewrites vectors unless dry_run
	"apply_inference":         true, // materializes inferred edges

	// Declared inference rules. rules_save writes no edges, but a saved rule
	// is what rules_apply runs by default, so it changes what the brain will
	// infer — that is a write. rules_apply has a dry_run, which makes it
	// read-only for one argument value that authorization never sees; a tool
	// that can write is a write.
	"rules_save":        true,
	"rules_delete":      true,
	"rules_apply":       true,
	"rules_list":        false,
	"inference_explain": false,

	// GraphRAG retrieval. All of these only read what is stored; none of them
	// records the access, caches an embedding, or writes a rendered file.
	"search_text":               false,
	"search_media":              false,
	"search_vector_range":       false,
	"aggregate_metadata":        false,
	"graph_schema":              false,
	"graph_property_values":     false,
	"graph_cypher_query":        false,
	"rank_graph_nodes":          false,
	"predict_graph_edges":       false,
	"graph_statistics":          false,
	"disambiguate_mentions":     false,
	"search_paths":              false,
	"representative_records":    false,
	"cortex_query":              false,
	"search_chunks_by_entities": false,
	"expand_graph":              false,
	"get_nodes":                 false,
	"find_nodes":                false,
	"get_chunks":                false,
	"build_context":             false,
	"search_graphrag_lexical":   false,
	"fact_provenance":           false,
	"uncited_facts":             false,
	"verify_claims":             false,
	"check_against_sources":     false,
	"graph_health":              false,
	"brain_stats":               false,

	// Ontology.
	"ontology_save":         true,
	"ontology_delete":       true,
	"ontology_action_apply": true, // writes, and appends to the audit trail
	"ontology_get":          false,
	"ontology_list":         false,
	"ontology_diff":         false, // compares a candidate, stores nothing
	"ontology_history":      false, // reads the stored versions
	// Reads the graph's vocabulary and proposes a schema for it. A deriver
	// that saved would be a deriver that decided, so it hands the draft back
	// and a person calls ontology_save.
	"ontology_draft":       false,
	"ontology_action_list": false,
	"object_set_resolve":   false,

	// Knowledge.
	"knowledge_save":   true,
	"knowledge_update": true,
	"knowledge_delete": true,
	"knowledge_get":    false,
	"knowledge_search": false,

	// Knowledge graph / RDF.
	"knowledge_graph_namespace_upsert": true,
	"knowledge_graph_upsert":           true,
	"knowledge_graph_delete":           true,
	"knowledge_graph_import":           true,
	"knowledge_graph_infer_refresh":    true,
	// knowledge_graph_query is the trap in this table. CortexDB's SPARQL
	// subset executes INSERT DATA and the DELETE forms, so the tool named
	// "query" rewrites the graph.
	"knowledge_graph_query":               true,
	"knowledge_graph_namespace_list":      false,
	"knowledge_graph_find":                false,
	"knowledge_graph_export":              false,
	"knowledge_graph_shacl_validate":      false,
	"knowledge_graph_shacl_rules":         true,
	"knowledge_graph_infer_summary":       false,
	"knowledge_graph_infer_explain":       false,
	"knowledge_graph_infer_explain_match": false,

	// Scoped agent memory.
	"memory_save":       true,
	"memory_update":     true,
	"memory_delete":     true,
	"memory_get":        false,
	"memory_search":     false,
	"memory_list_all":   false,
	"graph_list_all":    false,
	"graph_export_page": false,

	"memory_standing_rules": false,

	// The knowledge contract. Both read: one counts what is on the shelf, the
	// other lists what needs a person. Neither writes a grade — a producer
	// grades its own records, and a reader that could re-grade them would be
	// able to mark something verified without anything having checked it.
	"contract_tally":           false,
	"contract_needs_attention": false,
	"memory_conflicts_scan":    true, // writes held ConflictReview nodes unless dry_run
	"memory_conflict_resolve":  true, // writes supersede chain and resolution decision

	// The decision ledger. Recording writes a node and its edges; the other
	// two walk what is already there. decision_chain is the one worth saying
	// out loud: it reads a decision's premises and their grades and records
	// nothing about having been asked, which is what lets a read-only key ask
	// why something was done.
	"decision_record":     true,
	"decision_chain":      false,
	"decision_precedents": false,

	// The execution graph. The five that record a run write; run_start also
	// creates the run_id property index the first time. The four reads go
	// through ListNodes, GetNode and GetEdges only.
	"execution_run_start":    true,
	"execution_step_begin":   true,
	"execution_step_end":     true,
	"execution_step_record":  true,
	"execution_run_finish":   true,
	"execution_run_get":      false,
	"execution_runs_list":    false,
	"execution_step_lineage": false,
	"execution_run_replay":   false,
	"execution_cost_stats":   false,

	// The workflow graph store. Every call but the reads writes its tables;
	// a claim leases nodes and a get or a list reads without the lock.
	"workflow_tool_register":        true,
	"workflow_tools_list":           false,
	"workflow_policy_save":          true,
	"workflow_policies_list":        false,
	"workflow_save":                 true,
	"workflow_definition_get":       false,
	"workflow_start":                true,
	"workflow_claim":                true,
	"workflow_report":               true,
	"workflow_tool_call_start":      true,
	"workflow_tool_call_end":        true,
	"workflow_tool_invoke":          true,
	"workflow_fork":                 true,
	"workflow_cancel":               true,
	"workflow_get":                  false,
	"workflow_list":                 false,
	"workflow_observations":         false,
	"capability_discover":           false,
	"capability_plan_chain":         false,
	"capability_suggest_composites": false,
	"skill_save":                    true,
	"skill_discover":                false,
	"skill_observe":                 true,
	"skill_amend":                   true,
	"skill_rollback":                true,
	"eval_record":                   true,
	"eval_list":                     false,
	"experience_save":               true,
	"experience_recall":             false,
	"learning_promote":              true,
	"learning_gc":                   true,
	"evolution_propose":             true,
	"evolution_promote":             true,
	"evolution_rollback":            true,
	"evolution_metrics":             false,
	"memory_tiering":                true,
	"memory_evolve_neighbors":       true,
	"memory_idle_maintenance":       true,
	"graph_link_subject_domain":     true,
	"execution_audit":               false,
	"privacy_pseudonymize":          true,
	"privacy_erase_subject":         true,
	"graph_retention_apply":         true,
	"dual_graph_template_list":      false,
	"dual_graph_template_install":   true,

	// Point-in-time reads. The two that read the past read only what is
	// stored; vacuum_graph is the one operation in the whole temporal
	// machinery that destroys anything, so it is a write — and it has to be,
	// because a read-only key deriving its rights from this table would
	// otherwise be able to erase the record it exists to audit.
	"graph_snapshot": false,
	"graph_diff":     false,
	// A triple's versions, read from kg_triples and kg_triples_history.
	"knowledge_graph_history": false,
	"graph_history":           false,
	"changes_since":           false,
	// The recall log reads its own table; feedback writes a mark into it.
	"recall_log_list":        false,
	"recall_log_get":         false,
	"recall_log_stats":       false,
	"recall_feedback_export": false,
	"recall_feedback":        true,
	"vacuum_graph":           true,
	"sweep_expired":          true,

	// Imported tables. All three read; the query one is held to that by
	// SQLite itself (core.RunGuardedSQLiteRead), and the import that writes
	// them is pkg/importflow, outside this toolbox.
	"imported_tables_list":     false,
	"imported_tables_describe": false,
	"imported_tables_query":    false,

	// KnowledgeMemory facade.
	"knowledge_memory_remember":             true,
	"knowledge_memory_promote_to_knowledge": true,
	"knowledge_memory_consolidate":          true, // persists a summary memory
	// Reflect is a write because a configured KnowledgeMemoryReflector is
	// caller-supplied and nothing in the interface stops it writing. Not
	// decidable from this repository, so: write.
	"knowledge_memory_reflect":               true,
	"knowledge_memory_recall":                false,
	"knowledge_memory_build_context_pack":    false,
	"knowledge_memory_expand_entity_context": false,
	"knowledge_memory_neighbors":             false,
	"knowledge_memory_shortest_path":         false,
}

// toolCount is what the toolbox holds today. Asserted separately from the
// table so that a tool added without a decision cannot slip through by sharing
// a name with one already listed, and so that a tool quietly disappearing is
// noticed too. Change it in the same commit that adds the tool and its row.
const toolCount = 167

// TestEveryToolDeclaresWhetherItWrites is the test the Mutates doc comment
// promises: it makes forgetting impossible rather than merely unlikely.
//
// Without it, the failure is silent in the worst direction. A new tool that
// writes and never sets Mutates is classified as a read by pkg/authz, and every
// read-only key on every shared brain can call it — with nothing in the build,
// the tests, or the diff to say so.
func TestEveryToolDeclaresWhetherItWrites(t *testing.T) {
	definitions := ToolDefinitions()
	if len(definitions) != toolCount {
		t.Errorf("the toolbox defines %d tools, toolCount says %d; a tool was added or removed "+
			"without a decision about whether it writes", len(definitions), toolCount)
	}

	seen := make(map[string]struct{}, len(definitions))
	for _, d := range definitions {
		if _, dup := seen[d.Name]; dup {
			t.Errorf("%s is defined twice; the policy would keep whichever came last", d.Name)
		}
		seen[d.Name] = struct{}{}

		want, decided := toolWrites[d.Name]
		if !decided {
			t.Errorf("%s is defined but nobody decided whether it writes; add it to toolWrites in "+
				"this file after reading what it calls, and set Mutates to match. Mutates defaults "+
				"to false, so leaving it out claims the tool is a read", d.Name)
			continue
		}
		if d.Mutates != want {
			t.Errorf("%s declares Mutates=%v, this table says %v", d.Name, d.Mutates, want)
		}
	}

	stale := make([]string, 0)
	for name := range toolWrites {
		if _, ok := seen[name]; !ok {
			stale = append(stale, name)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Errorf("toolWrites decides about tools that no longer exist: %v — drop the rows", stale)
	}
}

// TestTheToolboxIsMostlyReadsSoReadOnlyKeysAreWorthHaving is a sanity floor,
// not an assertion about an exact split. The point of deriving authorization
// from Mutates was that a read-only key can do useful work; if a change ever
// left almost every tool a write, the feature would be back where it started
// and this says so instead of leaving it to be noticed in production.
func TestTheToolboxIsMostlyReadsSoReadOnlyKeysAreWorthHaving(t *testing.T) {
	reads, writes := 0, 0
	for _, d := range ToolDefinitions() {
		if d.Mutates {
			writes++
			continue
		}
		reads++
	}
	if reads <= writes {
		t.Fatalf("%d reads against %d writes: a read-only key can reach less than half the toolbox", reads, writes)
	}
}

// TestEveryDefinedToolIsReachableThroughCall closes the gap between the
// catalogue and the dispatcher.
//
// Definitions is what /v1/tools publishes and what authorization is derived
// from; Call is what every non-MCP caller reaches — the REST port, the gRPC
// ToolCall, and anything embedding the toolbox. The MCP server does not go
// through Call at all: it registers each handler against the definition
// directly, so a tool can be registered there, listed everywhere, and still be
// unreachable over both ports without a single test failing. Three were:
// fact_provenance, uncited_facts and vector_dimension_repair.
//
// The input here is deliberately malformed. A name the switch knows fails at
// json.Unmarshal and comes back as "decode <name>"; a name it does not know
// comes back as "unknown tool" without touching the database. So this walks
// the whole catalogue, including the writes, and executes none of it.
func TestEveryDefinedToolIsReachableThroughCall(t *testing.T) {
	box := &GraphRAGToolbox{}
	unreachable := make([]string, 0)
	for _, d := range box.Definitions() {
		name := d.Name
		func() {
			// A dispatched tool on a toolbox with no database may panic before
			// it ever decodes; that is still proof the name is reachable.
			defer func() { _ = recover() }()
			if _, err := box.Call(context.Background(), name, json.RawMessage("{")); err != nil {
				if strings.Contains(strings.ToLower(err.Error()), "unknown tool") {
					unreachable = append(unreachable, name)
				}
			}
		}()
	}
	sort.Strings(unreachable)
	if len(unreachable) > 0 {
		t.Errorf("defined and listed but not dispatchable through Call: %v — "+
			"registering a tool with the MCP server is not enough, add the case", unreachable)
	}
}

// toolEffects decides, for every tool that writes, whether repeating a call
// with the same arguments writes again (Idempotent) and whether it may delete
// or overwrite what was stored (Destructive). Served as MCP annotations
// (#255), so a client can resend an interrupted idempotent write and must
// confirm a destructive one.
var toolEffects = map[string]struct{ idempotent, destructive bool }{
	"ingest_document": {true, true}, "ingest_media": {true, true},
	"upsert_entities": {true, true}, "upsert_relations": {true, true},
	"delete_entities": {true, true}, "delete_document_graph": {true, true},
	"merge_entities": {false, true}, "unmerge_entities": {false, true},
	"extract_conversation":    {false, true},
	"vector_dimension_repair": {true, true},
	"apply_inference":         {false, false}, // adds inferred edges
	"rules_save":              {true, true}, "rules_delete": {true, true}, "rules_apply": {false, true},
	"ontology_save":   {false, true}, // a new version per save
	"ontology_delete": {true, true}, "ontology_action_apply": {false, true},
	"knowledge_save": {true, true}, "knowledge_update": {true, true}, "knowledge_delete": {true, true},
	"knowledge_graph_namespace_upsert": {true, true}, "knowledge_graph_upsert": {true, true},
	"knowledge_graph_delete": {true, true}, "knowledge_graph_import": {true, true},
	"knowledge_graph_infer_refresh": {true, true},
	"knowledge_graph_query":         {false, true}, // a SPARQL update may delete
	"knowledge_graph_shacl_rules":   {true, true},
	"memory_save":                   {true, true}, "memory_update": {true, true}, "memory_delete": {true, true},
	"memory_conflicts_scan":   {true, false}, // raises idempotent held review nodes; never supersedes or deletes
	"memory_conflict_resolve": {false, true}, // accept supersedes memories and mutates review state
	"decision_record":         {false, false}, "execution_run_start": {false, false},
	"execution_step_begin": {false, false}, "execution_step_end": {false, false},
	"execution_step_record": {false, false}, "execution_run_finish": {false, false},
	"workflow_tool_register": {false, false}, "workflow_policy_save": {false, false}, "workflow_save": {false, false},
	"workflow_start": {false, false}, "workflow_claim": {false, false}, "workflow_report": {false, false},
	"workflow_tool_call_start": {false, false}, "workflow_tool_call_end": {false, false},
	"workflow_tool_invoke": {false, true}, "workflow_fork": {false, false}, "workflow_cancel": {false, true},
	"dual_graph_template_install": {false, false},
	"skill_save":                  {true, true},
	"skill_observe":               {false, false},
	"skill_amend":                 {false, true},
	"skill_rollback":              {true, true},
	"eval_record":                 {false, false},
	"experience_save":             {true, true},
	"learning_promote":            {true, true},
	"learning_gc":                 {true, true},
	"evolution_propose":           {false, false},
	"evolution_promote":           {true, true},
	"evolution_rollback":          {true, true},
	"memory_tiering":              {true, true},
	"memory_evolve_neighbors":     {true, true},
	"memory_idle_maintenance":     {true, true},
	"graph_link_subject_domain":   {true, false},
	"privacy_pseudonymize":        {true, true},
	"privacy_erase_subject":       {true, true},
	"graph_retention_apply":       {true, true},
	"recall_feedback":             {false, false},
	"vacuum_graph":                {true, true}, "sweep_expired": {true, true},
	"knowledge_memory_remember": {false, true}, "knowledge_memory_promote_to_knowledge": {false, true},
	"knowledge_memory_consolidate": {false, true}, "knowledge_memory_reflect": {false, false},
}

func TestEveryWritingToolDeclaresItsEffects(t *testing.T) {
	for _, d := range ToolDefinitions() {
		want, decided := toolEffects[d.Name]
		if !d.Mutates {
			if decided || d.Idempotent || d.Destructive {
				t.Errorf("%s does not write; it has no write effects to declare", d.Name)
			}
			if a := d.MCPAnnotations(); !a.ReadOnlyHint || !a.IdempotentHint {
				t.Errorf("%s is a read served as %+v", d.Name, a)
			}
			continue
		}
		if !decided {
			t.Errorf("%s writes but toolEffects does not say whether it is idempotent or destructive", d.Name)
			continue
		}
		if d.Idempotent != want.idempotent || d.Destructive != want.destructive {
			t.Errorf("%s declares idempotent=%v destructive=%v, the table says %v %v", d.Name, d.Idempotent, d.Destructive, want.idempotent, want.destructive)
		}
		a := d.MCPAnnotations()
		if a.ReadOnlyHint || a.IdempotentHint != want.idempotent || a.DestructiveHint == nil || *a.DestructiveHint != want.destructive {
			t.Errorf("%s is served as %+v", d.Name, a)
		}
	}
}
