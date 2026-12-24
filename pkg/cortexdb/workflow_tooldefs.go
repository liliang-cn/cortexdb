package cortexdb

// The workflow graph store over MCP: the same calls a Go runtime makes, for
// a runtime in another language or an agent driving a workflow by hand.
//
// Setup: workflow_tool_register, workflow_policy_save, workflow_save. Running:
// workflow_start, workflow_claim, workflow_tool_call_start / _end (or
// workflow_tool_invoke for CortexDB's own writes), workflow_report,
// workflow_cancel. Reading: workflow_get, workflow_list, workflow_observations,
// workflow_tools_list, workflow_policies_list, workflow_definition_get.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// WorkflowDefinitionGetRequest is workflow_definition_get.
type WorkflowDefinitionGetRequest struct {
	Workflow string `json:"workflow"`
}

// WorkflowGetRequest is workflow_get.
type WorkflowGetRequest struct {
	InstanceID string `json:"instance_id"`
}

// WorkflowCancelRequest is workflow_cancel.
type WorkflowCancelRequest struct {
	InstanceID string `json:"instance_id"`
	Reason     string `json:"reason,omitempty"`
}

// WorkflowToolInvokeResponse is what workflow_tool_invoke returns.
type WorkflowToolInvokeResponse struct {
	Result any `json:"result"`
}

// WorkflowToolsListResponse lists the registry.
type WorkflowToolsListResponse struct {
	Tools []WorkflowTool `json:"tools"`
}

// WorkflowPoliciesListResponse lists the policies.
type WorkflowPoliciesListResponse struct {
	Policies []WorkflowPolicy `json:"policies"`
}

// WorkflowToolCallEndResponse is what workflow_tool_call_end returns.
type WorkflowToolCallEndResponse struct {
	Recorded bool `json:"recorded"`
}

func toolJSONSchemaSchema(description string) map[string]any {
	return map[string]any{"type": "object", "description": description, "additionalProperties": true}
}

func toolAnySchema(description string) map[string]any {
	return map[string]any{"description": description}
}

func toolWorkflowMemoryOpSchema(read bool) map[string]any {
	ops := []string{"memory", "knowledge", "entities", "relations"}
	what := "A write, applied when the node reports: memory (memory_save), knowledge (knowledge_save), entities (upsert_entities), relations (upsert_relations). Strings may hold {{input.<path>}} and {{output.<path>}}."
	props := map[string]any{"args": toolMapSchema("The arguments of the CortexDB tool the op maps to.")}
	if read {
		ops = []string{"recall", "expand", "cypher", "find", "verify_claims", "check_sources", "shacl", "history", "conflicts", "paths", "capabilities", "plan_chain", "composites", "skills", "experiences"}
		what = "A read, resolved when the node is claimed: recall (knowledge_memory_recall), expand (expand_graph), cypher (graph_cypher_query), find (find_nodes), verify_claims, check_sources, shacl, history, conflicts, paths (search_paths), capabilities (capability_discover), plan_chain (capability_plan_chain), composites (capability_suggest_composites), skills (skill_discover), or experiences (experience_recall). Strings may hold {{input.<path>}}."
		props["as"] = toolStringSchema("The input property the result is placed under. Required.")
	}
	props["op"] = toolEnumSchema("The operation.", ops...)
	return map[string]any{"type": "object", "description": what, "required": []string{"op"}, "properties": props}
}

func toolWorkflowNodeSchema() map[string]any {
	return toolObjectSchema([]string{"id", "kind"}, map[string]any{
		"id":            toolStringSchema("The node's id: a letter or _, then letters, digits, _ or -."),
		"kind":          toolEnumSchema("What the node does.", WorkflowReasoning, WorkflowExecution, WorkflowDecision, WorkflowValidation),
		"name":          toolStringSchema("What the node does, in words."),
		"after":         toolStringArraySchema("The nodes this one depends on."),
		"tools":         toolStringArraySchema(`Registered tools the node may call: "name" (pinned to its latest version on save) or "name@version". An execution node names at least one.`),
		"input_schema":  toolJSONSchemaSchema("The node's input contract: a JSON Schema of an object."),
		"output_schema": toolJSONSchemaSchema("The JSON Schema its report must meet, and its children's bindings are checked against."),
		"bind":          toolMapSchema(`Input property -> source: "input.<path>" (the instance input) or "<node>.output[.<path>]" (an ancestor's output).`),
		"const":         toolMapSchema("Input property -> a literal value."),
		"memory": toolObjectSchema(nil, map[string]any{
			"reads":  map[string]any{"type": "array", "items": toolWorkflowMemoryOpSchema(true)},
			"writes": map[string]any{"type": "array", "items": toolWorkflowMemoryOpSchema(false)},
		}),
		"branches":  map[string]any{"type": "object", "description": "On a decision: branch -> the nodes it starts, each of which lists the decision in after. At least two.", "additionalProperties": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}},
		"validates": toolStringArraySchema("On a validation: the nodes it checks. Nothing that depends on them runs until it passes."),
		"redo_from": toolStringSchema("On a validation: the node the work goes back to under the rework policy. Default: the first it validates."),
		"checks": map[string]any{
			"type":        "array",
			"description": "On a validation: deterministic vertical-graph verification checks (verify_claims, check_sources, shacl) evaluated on claim.",
			"items": toolObjectSchema([]string{"kind"}, map[string]any{
				"kind":         toolEnumSchema("Verification check kind.", WorkflowCheckVerifyClaims, WorkflowCheckSources, WorkflowCheckSHACL),
				"args":         toolMapSchema("Arguments rendered with {{input.<path>}} templates and passed to the underlying verification tool."),
				"allow_absent": toolBooleanSchema("verify_claims only: when true, absent claims do not fail the check; only contradicted claims fail."),
				"max_uncited":  toolIntegerSchema("check_sources only: maximum unsupported sentences allowed before failing (default 0)."),
			}),
		},
		"auto_validate":  toolBooleanSchema("On a validation with checks: evaluate checks and auto-report the validation verdict during workflow_claim with no LLM call."),
		"priority":       toolIntegerSchema("Orders ready nodes under the priority order, highest first."),
		"thinking":       toolBooleanSchema("Optional per-node interleaved thinking override (true/false)."),
		"model":          toolStringSchema("Optional specialist model ID pinned to this node."),
		"model_tier":     toolStringSchema("Optional logical model tier hint (e.g. fast, mid, strong)."),
		"max_tool_turns": toolIntegerSchema("Optional bounded interleaved reasoning + tool-calling turns for a reasoning node with declared tools."),
		"budget_ms":      toolIntegerSchema("Optional per-node latency budget in milliseconds."),
		"cascade": map[string]any{
			"type":        "array",
			"description": "Optional ordered threshold-based model escalation ladder (fast -> mid -> strong).",
			"items": toolObjectSchema(nil, map[string]any{
				"model":          toolStringSchema("Model ID for this cascade rung."),
				"tier":           toolStringSchema("Logical tier name for this rung."),
				"min_confidence": toolNumberSchema("Minimum confidence in [0,1] required to accept this rung without escalating."),
			}),
		},
	})
}

func toolWorkflowLeaseProperties() map[string]any {
	return map[string]any{
		"instance_id": toolStringSchema("The instance."),
		"node_id":     toolStringSchema("The node."),
		"lease":       toolStringSchema("The lease token workflow_claim gave."),
	}
}

func workflowToolDefinitions() []ToolDefinition {
	reportProps := toolWorkflowLeaseProperties()
	for k, v := range map[string]any{
		"status":      toolEnumSchema("done (default) or failed.", WorkflowDone, WorkflowFailed),
		"output":      toolMapSchema("The node's result; checked against its output schema."),
		"error":       toolStringSchema("Why a failed attempt failed."),
		"branch":      toolStringSchema("A decision's choice: one of the branches the claim listed."),
		"passed":      toolBooleanSchema("A validation's verdict."),
		"reason":      toolStringSchema("Why a validation did not pass; the node the work goes back to is told."),
		"tokens":      toolIntegerSchema("Tokens the attempt used."),
		"cost_usd":    toolNumberSchema("What the attempt cost."),
		"confidence":  toolNumberSchema("The attempt's confidence in its output, 0..1."),
		"model_id":    toolStringSchema("Model identifier that produced this attempt."),
		"escalations": toolIntegerSchema("Number of cascade escalations performed during this attempt."),
		"patch": toolObjectSchema(nil, map[string]any{
			"add":     map[string]any{"type": "array", "description": "New nodes.", "items": toolWorkflowNodeSchema()},
			"replace": map[string]any{"type": "array", "description": "New definitions of nodes that have not started.", "items": toolWorkflowNodeSchema()},
			"cancel":  toolStringArraySchema("Nodes that have not started, to remove."),
			"reason":  toolStringSchema("Why, in words."),
		}),
	} {
		reportProps[k] = v
	}
	callStart := toolWorkflowLeaseProperties()
	callStart["tool"] = toolStringSchema(`The tool: "name" or "name@version", one the node names.`)
	callStart["args"] = toolMapSchema("The arguments; checked against the tool's input schema before the call.")
	callEnd := toolWorkflowLeaseProperties()
	callEnd["call_id"] = toolStringSchema("The call_id workflow_tool_call_start gave.")
	callEnd["result"] = toolAnySchema("What the tool returned; checked against its output schema unless error is set.")
	callEnd["error"] = toolStringSchema("Why the call failed.")
	callEnd["duration_ms"] = toolIntegerSchema("How long it took. Omit to measure from the start call.")
	callEnd["tokens"] = toolIntegerSchema("Tokens the call used.")
	callEnd["cost_usd"] = toolNumberSchema("What the call cost.")

	return []ToolDefinition{
		{
			Name:    "workflow_tool_register",
			Mutates: true,
			Description: "Register a tool workflow nodes may call: its kind (api, graph_write, model), its side-effect class (read, write, external) and the JSON Schemas of its arguments and result. " +
				"Registering a name again makes a new version; saved workflows keep the version they were checked against.",
			InputSchema: toolObjectSchema([]string{"name", "kind", "input_schema"}, map[string]any{
				"name":              toolStringSchema("The tool's name: letters, digits, _ . : -"),
				"kind":              toolEnumSchema("What kind of side effect.", WorkflowToolAPI, WorkflowToolGraphWrite, WorkflowToolModel),
				"description":       toolStringSchema("What it does."),
				"input_schema":      toolJSONSchemaSchema("JSON Schema of the arguments."),
				"output_schema":     toolJSONSchemaSchema("JSON Schema of the result."),
				"effect":            toolEnumSchema("Default: external for api, write for graph_write, read for model.", WorkflowEffectRead, WorkflowEffectWrite, WorkflowEffectExternal),
				"operates_on":       toolStringArraySchema("Entity or ontology object types this tool can operate on (e.g. [\"Service\", \"Deployment\"]). Projected into the vertical graph as Capability -[:OPERATES_ON]-> ObjectType."),
				"cluster":           toolStringSchema("Functional equivalence cluster for trust-ranked failover (e.g. \"web_search\", \"metrics_query\"). Projected as Capability -[:IN_CLUSTER]-> ToolCluster."),
				"data_trust":        toolEnumSchema("Information flow control (IFC) trust label of outputs produced by this tool.", WorkflowDataTrusted, WorkflowDataUntrusted),
				"inputs":            toolMapSchema("Optional parameter_name -> semantic DataType map (e.g. {\"location\": \"ISO_3166_1_alpha_2\"}). Merged with x-data-type annotations in input_schema."),
				"outputs":           toolMapSchema("Optional output_field -> semantic DataType map (e.g. {\"short_name\": \"ISO_3166_1_alpha_2\"}). Merged with x-data-type annotations in output_schema."),
				"pre_action_shapes": map[string]any{"type": "array", "description": "Optional SHACL triples validated against the knowledge graph before permitting this tool call."},
				"post_write_shapes": map[string]any{"type": "array", "description": "Optional SHACL triples validated after a write tool executes."},
				"requires_approval": toolBooleanSchema("Whether invoking this tool requires human or gate approval."),
			}),
		},
		{
			Name:        "capability_discover",
			Description: "Discover agent capabilities projected into the vertical knowledge graph by entity, object type, functional cluster, trust score floor, effect class, or COLT collaborative partners.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"entity":                    toolStringSchema("Optional entity node ID or name (e.g. checkout-service). Resolves its vertical graph node type and ontology interfaces."),
				"object_type":               toolStringSchema("Optional entity/object type (e.g. Service)."),
				"cluster":                   toolStringSchema("Optional functional cluster filter (e.g. web_search). Results are ordered by verification-based trust_score DESC."),
				"effect":                    toolEnumSchema("Optional side-effect filter.", WorkflowEffectRead, WorkflowEffectWrite, WorkflowEffectExternal),
				"min_trust":                 toolNumberSchema("Optional minimum Laplace-smoothed trust_score floor in [0, 1]."),
				"exclude_approval_required": toolBooleanSchema("When true, omit capabilities that require approval."),
				"include_collaborators":     toolBooleanSchema("When true, also return COLT partner tools frequently co-used with the matched capabilities."),
				"include_schemas":           toolBooleanSchema("When true, include input_schema and output_schema for each capability."),
			}),
		},
		{
			Name:        "capability_plan_chain",
			Description: "Plan a deterministic multi-step tool dependency chain over the vertical capability I/O DataType graph (REQUIRES_INPUT / PRODUCES_OUTPUT) from available DataTypes to a target tool or target DataType.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"target_tool":               toolStringSchema("Target capability/tool name to invoke. Provide exactly one of target_tool or target_type."),
				"target_type":               toolStringSchema("Target semantic output DataType to produce. Provide exactly one of target_tool or target_type."),
				"available_types":           toolStringArraySchema("Semantic DataTypes already available as inputs (e.g. [\"CountryName\"])."),
				"max_depth":                 toolIntegerSchema("Maximum chain length (default 5, max 10)."),
				"min_trust":                 toolNumberSchema("Optional minimum trust_score floor in [0, 1] for candidate tools."),
				"exclude_approval_required": toolBooleanSchema("When true, omit tools requiring approval from the planned chain."),
			}),
		},
		{
			Name:        "capability_suggest_composites",
			Description: "Analyze the COLT CO_USED_WITH graph to suggest composite tool candidates from tool pairs frequently invoked together across workflow instances.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"min_count": toolIntegerSchema("Minimum co-occurrence count across workflow instances (default 2)."),
				"limit":     toolIntegerSchema("Maximum number of suggestions to return (default 10)."),
			}),
		},
		{
			Name:        "skill_save",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Save or update a reusable agent Skill node in the vertical knowledge graph with SkillNet five-dimensional quality ratings (safety, completeness, executability, maintainability, cost_awareness) and USES_TOOL edges to capabilities.",
			InputSchema: toolObjectSchema([]string{"name", "description", "quality"}, map[string]any{
				"name":           toolStringSchema("Unique skill identifier: letters, digits, _ . : -"),
				"description":    toolStringSchema("Concise L1 description used for semantic/lexical discovery."),
				"instructions":   toolStringSchema("Full L2 procedural instructions loaded on demand when include_instructions is true."),
				"tags":           toolStringArraySchema("Optional discovery tags."),
				"required_tools": toolStringArraySchema("Registered capability/tool names this skill orchestrates (projected as USES_TOOL edges)."),
				"source":         toolStringSchema("Origin label such as curated, vendor, or self_generated."),
				"version":        toolStringSchema("Optional skill version string."),
				"quality": toolObjectSchema([]string{"safety", "completeness", "executability", "maintainability", "cost_awareness"}, map[string]any{
					"safety":          toolNumberSchema("Safety rating in [0, 1] (weighted 2x)."),
					"completeness":    toolNumberSchema("Completeness rating in [0, 1]."),
					"executability":   toolNumberSchema("Executability rating in [0, 1] (weighted 2x)."),
					"maintainability": toolNumberSchema("Maintainability rating in [0, 1]."),
					"cost_awareness":  toolNumberSchema("Cost awareness rating in [0, 1]."),
				}),
			}),
		},
		{
			Name:        "skill_discover",
			Description: "Discover quality-gated reusable skills from the vertical knowledge graph, filtering by safety > 0, executability > 0, and composite_quality >= min_quality, ranked by relevance * composite_quality with L1/L2 progressive disclosure.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"query":                toolStringSchema("Natural language task query matched against skill embeddings and metadata."),
				"tags":                 toolStringArraySchema("Optional tags that matched skills must contain."),
				"source":               toolStringSchema("Optional origin filter (e.g. curated, vendor)."),
				"tool":                 toolStringSchema("Optional tool name filter (skills that use this tool)."),
				"task_pattern":         toolStringSchema("Optional task pattern key for performance-based skill routing."),
				"rank_by":              toolEnumSchema("Ranking signal: quality (default, composite quality) or performance (empirical success rate on task_pattern).", SkillRankByQuality, SkillRankByPerformance),
				"min_quality":          toolNumberSchema("Minimum weighted composite quality gate in [0, 1] (default 0.6)."),
				"top_k":                toolIntegerSchema("Maximum skills to return (default 3, max 50)."),
				"include_instructions": toolBooleanSchema("When false (default, L1), omit instructions to prevent prompt bloat; when true (L2), include full instructions."),
			}),
		},
		{
			Name:        "skill_observe",
			Mutates:     true,
			Description: "Record an execution outcome (success/failure) against a Skill node to update empirical overall and per-task-pattern success rates.",
			InputSchema: toolObjectSchema([]string{"skill_name", "outcome"}, map[string]any{
				"skill_name":   toolStringSchema("Name of the skill executed."),
				"task_pattern": toolStringSchema("Optional task pattern category for empirical routing."),
				"outcome":      toolEnumSchema("Execution outcome.", "success", "failure"),
				"error":        toolStringSchema("Optional error message when outcome is failure."),
				"execution_id": toolStringSchema("Optional execution run or workflow instance ID."),
			}),
		},
		{
			Name:        "skill_amend",
			Mutates:     true,
			Destructive: true,
			Description: "Create a versioned, evidence-grounded amendment of an existing Skill node, archiving the prior revision with an AMENDED_FROM lineage edge for instant rollback.",
			InputSchema: toolObjectSchema([]string{"skill_name"}, map[string]any{
				"skill_name":     toolStringSchema("Name of the skill to amend."),
				"description":    toolStringSchema("Updated L1 description (omit to keep current)."),
				"instructions":   toolStringSchema("Updated L2 instructions (omit to keep current)."),
				"tags":           toolStringArraySchema("Optional replacement tags."),
				"required_tools": toolStringArraySchema("Optional replacement required tools."),
				"reason":         toolStringSchema("Why the amendment is being applied."),
				"evidence_ids":   toolStringArraySchema("Execution or diagnostic IDs justifying the amendment."),
			}),
		},
		{
			Name:        "skill_rollback",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Roll back a Skill node to its prior archived SkillRevision snapshot (or a specified revision number).",
			InputSchema: toolObjectSchema([]string{"skill_name"}, map[string]any{
				"skill_name":      toolStringSchema("Name of the skill to roll back."),
				"target_revision": toolIntegerSchema("Optional revision number to restore (defaults to previous revision)."),
				"reason":          toolStringSchema("Optional reason for rolling back."),
			}),
		},
		{
			Name:        "eval_record",
			Mutates:     true,
			Description: "Persist a multi-layer DiagnosticReport node linked to an execution run or fault node and compute its deterministic recommended intervention.",
			InputSchema: toolObjectSchema([]string{"overall_verdict"}, map[string]any{
				"id":                       toolStringSchema("Optional report ID."),
				"execution_id":             toolStringSchema("Execution run ID evaluated."),
				"instance_id":              toolStringSchema("Workflow instance ID evaluated."),
				"task_category":            toolStringSchema("Task category used for longitudinal forgetting metrics."),
				"overall_verdict":          toolEnumSchema("PASS or FAILURE.", EvalVerdictPass, EvalVerdictFailure),
				"layer0_passed":            toolBooleanSchema("Fast grounding gate verdict."),
				"layer0_confidence":        toolNumberSchema("Fast grounding gate confidence in [0,1]."),
				"context_sufficient":       toolBooleanSchema("Context evaluator sufficiency verdict."),
				"context_confidence":       toolNumberSchema("Context evaluator confidence in [0,1]."),
				"missing_information":      toolStringArraySchema("Missing facts identified by the context evaluator."),
				"conflicting_statements":   toolStringArraySchema("Contradictions identified in context."),
				"failure_type":             toolEnumSchema("Failure classification.", EvalFailureNone, EvalFailureContextual, EvalFailureKnowledge, EvalFailureReasoning, EvalFailureFormatViolation),
				"fault_node_id":            toolStringSchema("Node or step ID localized as the fault origin."),
				"knowledge_index":          toolNumberSchema("Factual accuracy index in [0,1]."),
				"infogain_trace":           map[string]any{"type": "array", "items": map[string]any{"type": "number"}},
				"low_infogain_steps":       map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
				"tir_correctness":          toolNumberSchema("Code/graph verification correctness score in [0,1]."),
				"tir_format_compliance":    toolNumberSchema("Format compliance score in [0,1]."),
				"tir_tool_accuracy":        toolNumberSchema("Tool usage accuracy score in [0,1]."),
				"diagnosis":                toolStringSchema("Concise diagnostic summary."),
				"target_nodes":             toolStringArraySchema("Nodes targeted by the recommended intervention."),
				"recommended_intervention": toolStringSchema("Optional explicit intervention override."),
			}),
		},
		{
			Name:        "eval_list",
			Description: "List persisted DiagnosticReport nodes filtered by execution_id, instance_id, task_category, failure_type, or verdict.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"execution_id":  toolStringSchema("Filter by execution run ID."),
				"instance_id":   toolStringSchema("Filter by workflow instance ID."),
				"task_category": toolStringSchema("Filter by task category."),
				"failure_type":  toolStringSchema("Filter by failure type."),
				"verdict":       toolEnumSchema("Filter by verdict.", EvalVerdictPass, EvalVerdictFailure),
				"limit":         toolIntegerSchema("Maximum reports to return (default 50)."),
			}),
		},
		{
			Name:        "experience_save",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Persist an action-level operational experience node (autonomous or curated) for inference-time knowledge augmentation.",
			InputSchema: toolObjectSchema([]string{"task_type", "lesson"}, map[string]any{
				"id":              toolStringSchema("Optional experience ID."),
				"task_type":       toolStringSchema("Category of task (e.g. deployment_diagnosis)."),
				"action_taken":    toolStringSchema("Action or tool invocation performed."),
				"context_summary": toolStringSchema("Relevant input/environment conditions."),
				"outcome":         toolEnumSchema("Observed outcome.", "success", "failure"),
				"lesson":          toolStringSchema("Actionable operational lesson extracted from the step."),
				"source_node_id":  toolStringSchema("Source execution step node ID."),
				"confidence":      toolNumberSchema("Confidence in [0,1] (default 0.75)."),
				"provenance":      toolEnumSchema("autonomous (default) or curated.", ProvenanceAutonomous, ProvenanceCurated),
			}),
		},
		{
			Name:        "experience_recall",
			Description: "Recall relevant action-level operational experiences ranked by similarity, confidence, and recency half-life decay.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"query":          toolStringSchema("Natural language task or error query."),
				"task_type":      toolStringSchema("Optional task_type filter."),
				"outcome":        toolEnumSchema("Optional outcome filter.", "success", "failure"),
				"provenance":     toolEnumSchema("Optional provenance filter.", ProvenanceAutonomous, ProvenanceCurated),
				"min_confidence": toolNumberSchema("Optional minimum confidence floor."),
				"top_k":          toolIntegerSchema("Maximum experiences to return (default 5)."),
				"half_life_days": toolNumberSchema("Recency decay half-life in days (default 90)."),
			}),
		},
		{
			Name:        "learning_promote",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Promote an autonomous operational Experience node into curated Knowledge and link PROMOTED_TO provenance.",
			InputSchema: toolObjectSchema([]string{"experience_id"}, map[string]any{
				"experience_id": toolStringSchema("Experience node ID to promote."),
				"knowledge_id":  toolStringSchema("Optional target curated knowledge ID."),
				"title":         toolStringSchema("Optional curated knowledge title."),
			}),
		},
		{
			Name:        "learning_gc",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Garbage-collect autonomous learning nodes that are promoted, contradicted by newer higher-confidence entries, or unaccessed past max_age_days, reporting the promotion rate.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"max_age_days": toolIntegerSchema("TTL in days for unaccessed autonomous learnings (default 30)."),
				"dry_run":      toolBooleanSchema("When true, report candidates without deleting them."),
			}),
		},
		{
			Name:        "evolution_propose",
			Mutates:     true,
			Description: "Propose a candidate self-improvement (prompt, skill, schema, or tool) with a graduated risk tier and balanced performance/cost/latency utility score.",
			InputSchema: toolObjectSchema([]string{"target_type", "target_id", "summary"}, map[string]any{
				"id":              toolStringSchema("Optional candidate ID."),
				"target_type":     toolEnumSchema("Adaptation target type.", "prompt", "skill", "schema", "tool"),
				"target_id":       toolStringSchema("Target workflow node, skill, or tool ID."),
				"summary":         toolStringSchema("Summary of the proposed change."),
				"risk_tier":       toolEnumSchema("Graduated validation tier.", RiskTierCanary, RiskTierStaging, RiskTierAirlock),
				"diagnostic_id":   toolStringSchema("Triggering DiagnosticReport ID."),
				"performance":     toolNumberSchema("Observed performance score in [0,1]."),
				"cost_usd":        toolNumberSchema("Observed cost in USD."),
				"latency_ms":      toolNumberSchema("Observed latency in milliseconds."),
				"cost_budget_usd": toolNumberSchema("Cost budget ceiling in USD."),
				"time_budget_ms":  toolNumberSchema("Latency budget ceiling in milliseconds."),
				"previous_state":  toolMapSchema("Snapshot of state before the change for rollback."),
				"proposed_state":  toolMapSchema("Proposed new state."),
			}),
		},
		{
			Name:        "evolution_promote",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Promote a proposed evolution candidate after verifying continual-learning forgetting circuit breakers (WF-k and CFR).",
			InputSchema: toolObjectSchema([]string{"candidate_id"}, map[string]any{
				"candidate_id": toolStringSchema("Evolution candidate ID to promote."),
				"reason":       toolStringSchema("Promotion justification."),
				"force":        toolBooleanSchema("Bypass forgetting circuit breaker check."),
			}),
		},
		{
			Name:        "evolution_rollback",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Roll back an evolution candidate and record an immutable decision in the provenance ledger.",
			InputSchema: toolObjectSchema([]string{"candidate_id"}, map[string]any{
				"candidate_id": toolStringSchema("Evolution candidate ID to roll back."),
				"reason":       toolStringSchema("Rollback reason."),
			}),
		},
		{
			Name:        "evolution_metrics",
			Description: "Compute continual-learning anti-forgetting metrics (Windowed Forgetting WF-k, Catastrophic Forgetting Resilience CFR, Expanded Backward Transfer EBWT, Incremental Plasticity IP) and circuit-breaker status.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"window_k":       toolIntegerSchema("Number of recent task categories in the forgetting window (default 5)."),
				"max_forgetting": toolNumberSchema("Windowed forgetting halt threshold (default 0.03)."),
				"min_resilience": toolNumberSchema("Minimum catastrophic forgetting resilience threshold (default 0.90)."),
			}),
		},
		{
			Name:        "memory_tiering",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Enforce a bounded core working memory tier by demoting lower-utility memories to archival storage and promoting frequently recalled archival memories back to core.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"core_limit":          toolIntegerSchema("Maximum number of memories kept in the core tier (default 20)."),
				"promote_min_recalls": toolIntegerSchema("Minimum recall_count to promote an archival memory back to core (default 3)."),
				"half_life_days":      toolNumberSchema("Recency decay half-life in days (default 30)."),
				"dry_run":             toolBooleanSchema("Report planned tier transitions without mutating memories."),
			}),
		},
		{
			Name:        "memory_evolve_neighbors",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Link a memory to related 1-hop neighbor memories via typed evolution edges (refines, contradicts, supports, related_memory) and flag contradicted neighbors for review.",
			InputSchema: toolObjectSchema([]string{"memory_id"}, map[string]any{
				"memory_id":     toolStringSchema("Source memory ID."),
				"relation_type": toolEnumSchema("Evolution link type.", "refines", "contradicts", "supports", "related_memory"),
				"top_k":         toolIntegerSchema("Maximum neighbor memories to link (default 5)."),
				"min_score":     toolNumberSchema("Minimum token overlap threshold in [0,1] (default 0.2)."),
			}),
		},
		{
			Name:        "memory_idle_maintenance",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Run off-hot-path idle maintenance: memory tiering, autonomous learning GC, episode-cluster pattern consolidation with DERIVED_FROM edges, and optional PageRank refresh.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"core_limit":            toolIntegerSchema("Core memory tier cap (default 20)."),
				"learning_max_age_days": toolIntegerSchema("TTL in days for unaccessed autonomous learnings (default 30)."),
				"min_cluster_size":      toolIntegerSchema("Minimum autonomous experiences per task_type to consolidate into a curated pattern (default 3)."),
				"refresh_pagerank":      toolBooleanSchema("When true, proactively refresh cached graph PageRank scores."),
				"dry_run":               toolBooleanSchema("Preview maintenance actions without mutating state."),
			}),
		},
		{
			Name:        "graph_link_subject_domain",
			Mutates:     true,
			Idempotent:  true,
			Description: "Non-destructively link extracted subject-layer nodes (_layer=subject) to curated domain-layer nodes (_layer=domain) via CORRESPONDS_TO edges scored by name similarity, type agreement, and shared neighbors.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"min_confidence": toolNumberSchema("Minimum match confidence in [0,1] (default 0.85)."),
				"dry_run":        toolBooleanSchema("Compute candidate links and metrics without writing edges."),
			}),
		},
		{
			Name:        "execution_audit",
			Description: "Query execution graph steps as a compliance artifact filtered by access_role, model_id, pii_accessed, human_review_required, retention_policy, and time range.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"access_role":           toolStringSchema("Filter by executing access role."),
				"model_id":              toolStringSchema("Filter by model_id."),
				"pii_accessed":          toolBooleanSchema("Filter by PII access flag."),
				"human_review_required": toolBooleanSchema("Filter by human review requirement flag."),
				"retention_policy":      toolStringSchema("Filter by retention policy tag."),
				"since":                 toolStringSchema("RFC 3339 lower bound."),
				"until":                 toolStringSchema("RFC 3339 upper bound."),
				"limit":                 toolIntegerSchema("Maximum audit records to return (default 200)."),
			}),
		},
		{
			Name:        "privacy_pseudonymize",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Store PII attributes in a separated identity_store table and return an opaque UUID safe for storage in the knowledge graph.",
			InputSchema: toolObjectSchema([]string{"subject_key"}, map[string]any{
				"subject_key": toolStringSchema("Unique subject key (e.g. email or customer ID)."),
				"pii":         toolMapSchema("PII attributes stored outside the graph."),
			}),
		},
		{
			Name:        "privacy_erase_subject",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Execute right-to-erasure for a subject in soft mode (O(1) identity_store mask preserving anonymous graph structure) or hard mode (scrubbing live graph, bitemporal history, messages, and recall_log).",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"uuid":        toolStringSchema("Opaque pseudonym UUID returned by privacy_pseudonymize."),
				"subject_key": toolStringSchema("Subject key to erase."),
				"mode":        toolEnumSchema("soft (default) or hard.", "soft", "hard"),
			}),
		},
		{
			Name:        "graph_retention_apply",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Apply differentiated per-node-type retention policies across live graph nodes while protecting high-degree anchor hubs.",
			InputSchema: toolObjectSchema([]string{"rules"}, map[string]any{
				"rules": map[string]any{
					"type": "array",
					"items": toolObjectSchema([]string{"node_type", "max_age_days"}, map[string]any{
						"node_type":         toolStringSchema("Node type to govern."),
						"max_age_days":      toolIntegerSchema("Maximum age in days before retract/purge."),
						"exempt_min_degree": toolIntegerSchema("Optional minimum degree to protect high-degree anchor hubs."),
						"action":            toolEnumSchema("retract (default) or purge.", "retract", "purge"),
					}),
				},
				"dry_run": toolBooleanSchema("Preview affected nodes without modifying the graph."),
			}),
		},
		{
			Name:        "dual_graph_template_list",
			Description: "List built-in Dual-Graph starter templates combining event-centric vertical ontologies, projected capability tools, and horizontal workflow DAGs.",
			InputSchema: toolObjectSchema(nil, map[string]any{}),
		},
		{
			Name:        "dual_graph_template_install",
			Mutates:     true,
			Description: "Install a built-in Dual-Graph starter template (incident_triage, verified_research, or change_impact): vertical ontology schema, capability-projected workflow tools, rework policy, and horizontal workflow DAG.",
			InputSchema: toolObjectSchema([]string{"template"}, map[string]any{
				"template":          toolEnumSchema("Starter template to install.", "incident_triage", "verified_research", "change_impact"),
				"prefix":            toolStringSchema("Optional prefix applied to installed ontology, policy, tool, and workflow IDs."),
				"activate_ontology": toolBooleanSchema("When true, activate the template's vertical ontology schema."),
				"skip_ontology":     toolBooleanSchema("When true, install only the policy, tools, and workflow without modifying ontology schemas."),
			}),
		},
		{
			Name:        "workflow_tools_list",
			Description: "List the registered workflow tools, the latest version of each, with their schemas.",
			InputSchema: toolObjectSchema(nil, map[string]any{}),
		},
		{
			Name:    "workflow_policy_save",
			Mutates: true,
			Description: "Save a named policy a workflow advances under: mode (sequential, parallel, replanning), order, concurrency caps, attempts and backoff, lease length, " +
				"what a failure does (fail_instance or skip_downstream) and what a failed validation does (fail_instance or rework, at most max_rework times). " +
				"Saving a name again makes a new version; running instances keep theirs. sequential, parallel and replanning are built in.",
			InputSchema: toolObjectSchema([]string{"name", "mode"}, map[string]any{
				"name":                toolStringSchema("The policy's name; not a built-in one."),
				"description":         toolStringSchema("What it is for."),
				"mode":                toolEnumSchema("How ready nodes fire.", WorkflowSequential, WorkflowParallel, WorkflowReplanning),
				"max_concurrency":     toolIntegerSchema("Most nodes running at once (0: no cap)."),
				"kind_concurrency":    toolMapSchema("Node kind -> most of that kind running at once."),
				"order":               toolEnumSchema("topological (default: declared order) or priority.", "topological", "priority"),
				"max_attempts":        toolIntegerSchema("Times a node may run before it fails for good (default 1)."),
				"kind_attempts":       toolMapSchema("Node kind -> attempts for that kind."),
				"backoff_ms":          toolIntegerSchema("Wait before a failed node is ready again, doubled on each attempt."),
				"lease_ms":            toolIntegerSchema("How long a claim holds a node (default 300000)."),
				"on_failure":          toolEnumSchema("What a node that fails for good does.", WorkflowFailInstance, WorkflowSkipDownstream),
				"on_validation_fail":  toolEnumSchema("What a failed validation does.", WorkflowFailInstance, WorkflowRework),
				"max_rework":          toolIntegerSchema("Times a validation may send the work back (default 2 under rework)."),
				"on_rework_exhausted": toolEnumSchema("What happens when max_rework is exhausted: fail_instance (default) or continue_partial.", WorkflowFailInstance, WorkflowContinuePartial),
				"deadline_ms":         toolIntegerSchema("Optional workflow-wide SLA latency deadline in milliseconds."),
			}),
		},
		{
			Name:        "workflow_policies_list",
			Description: "List the policies: the built-in ones and the latest version of each saved one.",
			InputSchema: toolObjectSchema(nil, map[string]any{}),
		},
		{
			Name:    "workflow_save",
			Mutates: true,
			Description: "Save a workflow graph of reasoning, execution, decision and validation nodes. It is checked before it is saved: a DAG, every tool registered (and pinned), every schema valid, " +
				"decisions and validations wired, and every binding typed against the output schema of the node it reads. Saving an id again makes a new version.",
			InputSchema: toolObjectSchema([]string{"id", "nodes"}, map[string]any{
				"id":           toolStringSchema("The workflow's id."),
				"description":  toolStringSchema("What it does."),
				"policy":       toolStringSchema(`The policy: "name" or "name@version". Default sequential.`),
				"input_schema": toolJSONSchemaSchema("JSON Schema of an instance's input."),
				"nodes":        map[string]any{"type": "array", "description": "The nodes.", "items": toolWorkflowNodeSchema()},
			}),
		},
		{
			Name:        "workflow_definition_get",
			Description: `Read a saved workflow graph: "id" for its latest version, "id@version" for one.`,
			InputSchema: toolObjectSchema([]string{"workflow"}, map[string]any{"workflow": toolStringSchema(`"id" or "id@version".`)}),
		},
		{
			Name:    "workflow_start",
			Mutates: true,
			Description: "Start an instance of a saved workflow. The workflow and its policy are pinned at their current versions, the input is checked against the workflow's input schema, " +
				"and the nodes with nothing before them become ready. The instance is also a run in the execution graph.",
			InputSchema: toolObjectSchema([]string{"workflow"}, map[string]any{
				"workflow": toolStringSchema(`"id" or "id@version".`),
				"id":       toolStringSchema("Id for the instance. Omit to generate one."),
				"input":    toolMapSchema("The instance's input."),
			}),
		},
		{
			Name:    "workflow_claim",
			Mutates: true,
			Description: "Take ready nodes to run, as many as max and the policy allow. Each comes with a lease, its input (bound from upstream and from its memory reads, checked against its contract), " +
				"the schema its report must meet, the tools it may call, a decision's branches, and whether it may patch the graph. Report each with workflow_report before the lease lapses.",
			InputSchema: toolObjectSchema([]string{"instance_id", "worker"}, map[string]any{
				"instance_id": toolStringSchema("The instance."),
				"worker":      toolStringSchema("Who runs the nodes."),
				"max":         toolIntegerSchema("Most nodes to take (default 1)."),
			}),
		},
		{
			Name:    "workflow_report",
			Mutates: true,
			Description: "Close a claimed node's attempt: done with its output (and a decision's branch, a validation's verdict, a reasoning node's patch under replanning), or failed. " +
				"A report that does not meet the contract is refused and counts as a failed attempt. Its memory writes are applied, and the nodes it frees become ready.",
			InputSchema: toolObjectSchema([]string{"instance_id", "node_id", "lease"}, reportProps),
		},
		{
			Name:    "workflow_tool_call_start",
			Mutates: true,
			Description: "Before a claimed node calls a tool: checks that the node names the tool and the arguments meet its input schema, and records the call. " +
				"Make the call, then workflow_tool_call_end with the call_id. A refused call is recorded too.",
			InputSchema: toolObjectSchema([]string{"instance_id", "node_id", "lease", "tool"}, callStart),
		},
		{
			Name:        "workflow_tool_call_end",
			Mutates:     true,
			Description: "After the call: records the result (checked against the tool's output schema) or the error, with its timing, tokens and cost.",
			InputSchema: toolObjectSchema([]string{"instance_id", "node_id", "lease", "call_id"}, callEnd),
		},
		{
			Name:        "workflow_tool_invoke",
			Mutates:     true,
			Destructive: true,
			Description: "Run one of CortexDB's own writes (memory_save, knowledge_save, upsert_entities, upsert_relations, decision_record) for a claimed node that names it as a graph_write tool: " +
				"checked, run and recorded as one call.",
			InputSchema: toolObjectSchema([]string{"instance_id", "node_id", "lease", "tool"}, callStart),
		},
		{
			Name:    "workflow_fork",
			Mutates: true,
			Description: "Create a new executable workflow instance forked from a checkpointed node boundary of an existing instance. " +
				"Completed upstream nodes keep their outputs/branches/verdicts; from_node_id and its descendants reset to pending so execution resumes from that node.",
			InputSchema: toolObjectSchema([]string{"source_instance_id", "from_node_id"}, map[string]any{
				"source_instance_id": toolStringSchema("Existing workflow instance ID to fork from."),
				"from_node_id":       toolStringSchema("Node ID boundary where re-execution resumes."),
				"id":                 toolStringSchema("Optional ID for the forked instance."),
				"input_overrides":    toolMapSchema("Optional instance input properties to override in the fork."),
				"reason":             toolStringSchema("Optional replay reason attached as rework feedback on from_node_id."),
			}),
		},
		{
			Name:        "workflow_cancel",
			Mutates:     true,
			Destructive: true,
			Description: "End a running instance. Nodes still running lose their leases.",
			InputSchema: toolObjectSchema([]string{"instance_id"}, map[string]any{
				"instance_id": toolStringSchema("The instance."),
				"reason":      toolStringSchema("Why."),
			}),
		},
		{
			Name: "workflow_get",
			Description: "Read an instance whole: its pinned policy, its revision, and every node with its state, attempts, why it is waiting, its output, its branch or verdict, " +
				"who holds it and until when, and its step in the execution graph.",
			InputSchema: toolObjectSchema([]string{"instance_id"}, map[string]any{"instance_id": toolStringSchema("The instance.")}),
		},
		{
			Name:        "workflow_list",
			Description: "List instances, newest first, by workflow or status.",
			InputSchema: toolObjectSchema(nil, map[string]any{
				"workflow": toolStringSchema("Instances of this workflow id."),
				"status":   toolEnumSchema("Instances in this status.", WorkflowInstanceRunning, WorkflowInstanceCompleted, WorkflowInstanceFailed, WorkflowInstanceCancelled),
				"limit":    toolIntegerSchema("Most to return (default 50)."),
				"cursor":   toolStringSchema("next_cursor from the page before."),
			}),
		},
		{
			Name: "workflow_observations",
			Description: "Read an instance's append-only record, oldest first: every claim, report, refusal, tool call, memory read and write, state change and revision, " +
				"with inputs, outputs and timing.",
			InputSchema: toolObjectSchema([]string{"instance_id"}, map[string]any{
				"instance_id": toolStringSchema("The instance."),
				"node_id":     toolStringSchema("Entries about this node."),
				"kind":        toolStringSchema("Entries of this kind: node_claimed, input_resolved, node_reported, tool_started, tool_ended, memory_read, memory_write, transition, revision, …"),
				"after":       toolIntegerSchema("The seq to read after (next from the page before)."),
				"limit":       toolIntegerSchema("Most to return (default 200)."),
			}),
		},
	}
}

func (t *GraphRAGToolbox) callWorkflowTool(ctx context.Context, name string, input json.RawMessage) (any, bool, error) {
	if !strings.HasPrefix(name, "workflow_") &&
		!strings.HasPrefix(name, "capability_") &&
		!strings.HasPrefix(name, "skill_") &&
		!strings.HasPrefix(name, "eval_") &&
		!strings.HasPrefix(name, "experience_") &&
		!strings.HasPrefix(name, "learning_") &&
		!strings.HasPrefix(name, "evolution_") &&
		name != "memory_tiering" &&
		name != "memory_evolve_neighbors" &&
		name != "memory_idle_maintenance" &&
		name != "graph_link_subject_domain" &&
		name != "execution_audit" &&
		!strings.HasPrefix(name, "privacy_") &&
		name != "graph_retention_apply" &&
		!strings.HasPrefix(name, "dual_graph_") {
		return nil, false, nil
	}
	decode := func(v any) error {
		if err := json.Unmarshal(input, v); err != nil {
			return fmt.Errorf("decode %s: %w", name, err)
		}
		return nil
	}
	call := func(v any, fn func() (any, error)) (any, bool, error) {
		if err := decode(v); err != nil {
			return nil, true, err
		}
		resp, err := fn()
		return resp, true, err
	}
	db := t.db
	switch name {
	case "workflow_tool_register":
		var req WorkflowTool
		return call(&req, func() (any, error) { return db.RegisterWorkflowTool(ctx, req) })
	case "workflow_tools_list":
		tools, err := db.ListWorkflowTools(ctx)
		return WorkflowToolsListResponse{Tools: tools}, true, err
	case "workflow_policy_save":
		var req WorkflowPolicy
		return call(&req, func() (any, error) { return db.SaveWorkflowPolicy(ctx, req) })
	case "workflow_policies_list":
		ps, err := db.ListWorkflowPolicies(ctx)
		return WorkflowPoliciesListResponse{Policies: ps}, true, err
	case "workflow_save":
		var req WorkflowDefinition
		return call(&req, func() (any, error) { return db.SaveWorkflowDefinition(ctx, req) })
	case "workflow_definition_get":
		var req WorkflowDefinitionGetRequest
		return call(&req, func() (any, error) { return db.GetWorkflowDefinition(ctx, req.Workflow) })
	case "workflow_start":
		var req WorkflowStartRequest
		return call(&req, func() (any, error) { return db.StartWorkflow(ctx, req) })
	case "workflow_claim":
		var req WorkflowClaimRequest
		return call(&req, func() (any, error) { return db.ClaimWorkflowNodes(ctx, req) })
	case "workflow_report":
		var req WorkflowReportRequest
		return call(&req, func() (any, error) { return db.ReportWorkflowNode(ctx, req) })
	case "workflow_tool_call_start":
		var req WorkflowToolCallStart
		return call(&req, func() (any, error) { return db.StartWorkflowToolCall(ctx, req) })
	case "workflow_tool_call_end":
		var req WorkflowToolCallEnd
		return call(&req, func() (any, error) {
			return WorkflowToolCallEndResponse{Recorded: true}, db.EndWorkflowToolCall(ctx, req)
		})
	case "workflow_tool_invoke":
		var req WorkflowToolCallStart
		return call(&req, func() (any, error) {
			res, err := db.InvokeWorkflowTool(ctx, req)
			return WorkflowToolInvokeResponse{Result: res}, err
		})
	case "workflow_fork":
		var req WorkflowForkRequest
		return call(&req, func() (any, error) { return db.ForkWorkflowFromNode(ctx, req) })
	case "workflow_cancel":
		var req WorkflowCancelRequest
		return call(&req, func() (any, error) { return db.CancelWorkflow(ctx, req.InstanceID, req.Reason) })
	case "workflow_get":
		var req WorkflowGetRequest
		return call(&req, func() (any, error) { return db.GetWorkflowInstance(ctx, req.InstanceID) })
	case "workflow_list":
		var req WorkflowInstancesRequest
		return call(&req, func() (any, error) { return db.ListWorkflowInstances(ctx, req) })
	case "workflow_observations":
		var req WorkflowObservationsRequest
		return call(&req, func() (any, error) { return db.ListWorkflowObservations(ctx, req) })
	case "capability_discover":
		var req CapabilityDiscoverRequest
		return call(&req, func() (any, error) { return db.DiscoverCapabilities(ctx, req) })
	case "capability_plan_chain":
		var req CapabilityPlanChainRequest
		return call(&req, func() (any, error) { return db.PlanCapabilityChain(ctx, req) })
	case "capability_suggest_composites":
		var req CapabilitySuggestCompositesRequest
		return call(&req, func() (any, error) { return db.SuggestCompositeCapabilities(ctx, req) })
	case "skill_save":
		var req SkillSaveRequest
		return call(&req, func() (any, error) { return db.SaveSkill(ctx, req) })
	case "skill_discover":
		var req SkillDiscoverRequest
		return call(&req, func() (any, error) { return db.DiscoverSkills(ctx, req) })
	case "skill_observe":
		var req SkillObserveRequest
		return call(&req, func() (any, error) { return db.ObserveSkill(ctx, req) })
	case "skill_amend":
		var req SkillAmendRequest
		return call(&req, func() (any, error) { return db.AmendSkill(ctx, req) })
	case "skill_rollback":
		var req SkillRollbackRequest
		return call(&req, func() (any, error) { return db.RollbackSkill(ctx, req) })
	case "eval_record":
		var req DiagnosticReport
		return call(&req, func() (any, error) { return db.RecordEvaluation(ctx, req) })
	case "eval_list":
		var req EvalListRequest
		return call(&req, func() (any, error) { return db.ListEvaluations(ctx, req) })
	case "experience_save":
		var req AgentExperience
		return call(&req, func() (any, error) { return db.SaveExperience(ctx, req) })
	case "experience_recall":
		var req ExperienceRecallRequest
		return call(&req, func() (any, error) { return db.RecallExperiences(ctx, req) })
	case "learning_promote":
		var req LearningPromoteRequest
		return call(&req, func() (any, error) { return db.PromoteLearning(ctx, req) })
	case "learning_gc":
		var req LearningGCRequest
		return call(&req, func() (any, error) { return db.RunLearningGC(ctx, req) })
	case "evolution_propose":
		var req EvolutionCandidate
		return call(&req, func() (any, error) { return db.ProposeEvolution(ctx, req) })
	case "evolution_promote":
		var req EvolutionPromoteRequest
		return call(&req, func() (any, error) { return db.PromoteEvolution(ctx, req) })
	case "evolution_rollback":
		var req EvolutionRollbackRequest
		return call(&req, func() (any, error) { return db.RollbackEvolution(ctx, req) })
	case "evolution_metrics":
		var req EvolutionMetricsRequest
		return call(&req, func() (any, error) { return db.ComputeForgettingMetrics(ctx, req) })
	case "memory_tiering":
		var req MemoryTieringRequest
		return call(&req, func() (any, error) { return db.RunMemoryTiering(ctx, req) })
	case "memory_evolve_neighbors":
		var req MemoryEvolveNeighborsRequest
		return call(&req, func() (any, error) { return db.EvolveMemoryNeighbors(ctx, req) })
	case "memory_idle_maintenance":
		var req IdleMaintenanceRequest
		return call(&req, func() (any, error) { return db.RunIdleMaintenance(ctx, req) })
	case "graph_link_subject_domain":
		var req SubjectLinkRequest
		return call(&req, func() (any, error) { return db.LinkSubjectToDomain(ctx, req) })
	case "execution_audit":
		var req ExecutionAuditRequest
		return call(&req, func() (any, error) { return db.AuditExecutionGovernance(ctx, req) })
	case "privacy_pseudonymize":
		var req PseudonymizeRequest
		return call(&req, func() (any, error) { return db.PseudonymizeSubject(ctx, req) })
	case "privacy_erase_subject":
		var req EraseSubjectRequest
		return call(&req, func() (any, error) { return db.EraseSubject(ctx, req) })
	case "graph_retention_apply":
		var req GraphRetentionRequest
		return call(&req, func() (any, error) { return db.ApplyGraphRetention(ctx, req) })
	case "dual_graph_template_list":
		return DualGraphTemplateListResponse{Templates: ListDualGraphTemplates()}, true, nil
	case "dual_graph_template_install":
		var req DualGraphTemplateInstallRequest
		return call(&req, func() (any, error) { return db.InstallDualGraphTemplate(ctx, req) })
	}
	return nil, false, nil
}

func addWorkflowMCPTools(server *mcp.Server, definitions map[string]ToolDefinition, db *DB) {
	addGraphRAGMCPTool(server, definitions["workflow_tool_register"], func(ctx context.Context, req WorkflowTool) (WorkflowTool, error) {
		return db.RegisterWorkflowTool(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["workflow_tools_list"], func(ctx context.Context, _ struct{}) (WorkflowToolsListResponse, error) {
		tools, err := db.ListWorkflowTools(ctx)
		return WorkflowToolsListResponse{Tools: tools}, err
	})
	addGraphRAGMCPTool(server, definitions["workflow_policy_save"], func(ctx context.Context, req WorkflowPolicy) (WorkflowPolicy, error) {
		return db.SaveWorkflowPolicy(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["workflow_policies_list"], func(ctx context.Context, _ struct{}) (WorkflowPoliciesListResponse, error) {
		ps, err := db.ListWorkflowPolicies(ctx)
		return WorkflowPoliciesListResponse{Policies: ps}, err
	})
	addGraphRAGMCPTool(server, definitions["workflow_save"], func(ctx context.Context, req WorkflowDefinition) (WorkflowDefinition, error) {
		return db.SaveWorkflowDefinition(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["workflow_definition_get"], func(ctx context.Context, req WorkflowDefinitionGetRequest) (WorkflowDefinition, error) {
		return db.GetWorkflowDefinition(ctx, req.Workflow)
	})
	addGraphRAGMCPTool(server, definitions["workflow_start"], func(ctx context.Context, req WorkflowStartRequest) (WorkflowInstance, error) {
		return db.StartWorkflow(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["workflow_claim"], func(ctx context.Context, req WorkflowClaimRequest) (WorkflowClaimResponse, error) {
		return db.ClaimWorkflowNodes(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["workflow_report"], func(ctx context.Context, req WorkflowReportRequest) (WorkflowReportResponse, error) {
		return db.ReportWorkflowNode(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["workflow_tool_call_start"], func(ctx context.Context, req WorkflowToolCallStart) (WorkflowToolCall, error) {
		return db.StartWorkflowToolCall(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["workflow_tool_call_end"], func(ctx context.Context, req WorkflowToolCallEnd) (WorkflowToolCallEndResponse, error) {
		return WorkflowToolCallEndResponse{Recorded: true}, db.EndWorkflowToolCall(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["workflow_tool_invoke"], func(ctx context.Context, req WorkflowToolCallStart) (WorkflowToolInvokeResponse, error) {
		res, err := db.InvokeWorkflowTool(ctx, req)
		return WorkflowToolInvokeResponse{Result: res}, err
	})
	addGraphRAGMCPTool(server, definitions["workflow_fork"], func(ctx context.Context, req WorkflowForkRequest) (WorkflowInstance, error) {
		return db.ForkWorkflowFromNode(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["workflow_cancel"], func(ctx context.Context, req WorkflowCancelRequest) (WorkflowInstance, error) {
		return db.CancelWorkflow(ctx, req.InstanceID, req.Reason)
	})
	addGraphRAGMCPTool(server, definitions["workflow_get"], func(ctx context.Context, req WorkflowGetRequest) (WorkflowInstance, error) {
		return db.GetWorkflowInstance(ctx, req.InstanceID)
	})
	addGraphRAGMCPTool(server, definitions["workflow_list"], func(ctx context.Context, req WorkflowInstancesRequest) (WorkflowInstancesResponse, error) {
		return db.ListWorkflowInstances(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["workflow_observations"], func(ctx context.Context, req WorkflowObservationsRequest) (WorkflowObservationsResponse, error) {
		return db.ListWorkflowObservations(ctx, req)
	})
	addGraphRAGMCPTool(server, definitions["capability_discover"], func(ctx context.Context, req CapabilityDiscoverRequest) (CapabilityDiscoverResponse, error) {
		resp, err := db.DiscoverCapabilities(ctx, req)
		if err != nil || resp == nil {
			return CapabilityDiscoverResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["capability_plan_chain"], func(ctx context.Context, req CapabilityPlanChainRequest) (CapabilityPlanChainResponse, error) {
		resp, err := db.PlanCapabilityChain(ctx, req)
		if err != nil || resp == nil {
			return CapabilityPlanChainResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["capability_suggest_composites"], func(ctx context.Context, req CapabilitySuggestCompositesRequest) (CapabilitySuggestCompositesResponse, error) {
		resp, err := db.SuggestCompositeCapabilities(ctx, req)
		if err != nil || resp == nil {
			return CapabilitySuggestCompositesResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["skill_save"], func(ctx context.Context, req SkillSaveRequest) (SkillRecord, error) {
		resp, err := db.SaveSkill(ctx, req)
		if err != nil || resp == nil {
			return SkillRecord{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["skill_discover"], func(ctx context.Context, req SkillDiscoverRequest) (SkillDiscoverResponse, error) {
		resp, err := db.DiscoverSkills(ctx, req)
		if err != nil || resp == nil {
			return SkillDiscoverResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["skill_observe"], func(ctx context.Context, req SkillObserveRequest) (SkillObserveResponse, error) {
		resp, err := db.ObserveSkill(ctx, req)
		if err != nil || resp == nil {
			return SkillObserveResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["skill_amend"], func(ctx context.Context, req SkillAmendRequest) (SkillRecord, error) {
		resp, err := db.AmendSkill(ctx, req)
		if err != nil || resp == nil {
			return SkillRecord{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["skill_rollback"], func(ctx context.Context, req SkillRollbackRequest) (SkillRecord, error) {
		resp, err := db.RollbackSkill(ctx, req)
		if err != nil || resp == nil {
			return SkillRecord{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["eval_record"], func(ctx context.Context, req DiagnosticReport) (DiagnosticReport, error) {
		resp, err := db.RecordEvaluation(ctx, req)
		if err != nil || resp == nil {
			return DiagnosticReport{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["eval_list"], func(ctx context.Context, req EvalListRequest) (EvalListResponse, error) {
		resp, err := db.ListEvaluations(ctx, req)
		if err != nil || resp == nil {
			return EvalListResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["experience_save"], func(ctx context.Context, req AgentExperience) (AgentExperience, error) {
		resp, err := db.SaveExperience(ctx, req)
		if err != nil || resp == nil {
			return AgentExperience{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["experience_recall"], func(ctx context.Context, req ExperienceRecallRequest) (ExperienceRecallResponse, error) {
		resp, err := db.RecallExperiences(ctx, req)
		if err != nil || resp == nil {
			return ExperienceRecallResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["learning_promote"], func(ctx context.Context, req LearningPromoteRequest) (LearningPromoteResponse, error) {
		resp, err := db.PromoteLearning(ctx, req)
		if err != nil || resp == nil {
			return LearningPromoteResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["learning_gc"], func(ctx context.Context, req LearningGCRequest) (LearningGCResponse, error) {
		resp, err := db.RunLearningGC(ctx, req)
		if err != nil || resp == nil {
			return LearningGCResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["evolution_propose"], func(ctx context.Context, req EvolutionCandidate) (EvolutionCandidate, error) {
		resp, err := db.ProposeEvolution(ctx, req)
		if err != nil || resp == nil {
			return EvolutionCandidate{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["evolution_promote"], func(ctx context.Context, req EvolutionPromoteRequest) (EvolutionCandidate, error) {
		resp, err := db.PromoteEvolution(ctx, req)
		if err != nil || resp == nil {
			return EvolutionCandidate{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["evolution_rollback"], func(ctx context.Context, req EvolutionRollbackRequest) (EvolutionCandidate, error) {
		resp, err := db.RollbackEvolution(ctx, req)
		if err != nil || resp == nil {
			return EvolutionCandidate{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["evolution_metrics"], func(ctx context.Context, req EvolutionMetricsRequest) (EvolutionMetricsResponse, error) {
		resp, err := db.ComputeForgettingMetrics(ctx, req)
		if err != nil || resp == nil {
			return EvolutionMetricsResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["memory_tiering"], func(ctx context.Context, req MemoryTieringRequest) (MemoryTieringResponse, error) {
		resp, err := db.RunMemoryTiering(ctx, req)
		if err != nil || resp == nil {
			return MemoryTieringResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["memory_evolve_neighbors"], func(ctx context.Context, req MemoryEvolveNeighborsRequest) (MemoryEvolveNeighborsResponse, error) {
		resp, err := db.EvolveMemoryNeighbors(ctx, req)
		if err != nil || resp == nil {
			return MemoryEvolveNeighborsResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["memory_idle_maintenance"], func(ctx context.Context, req IdleMaintenanceRequest) (IdleMaintenanceResponse, error) {
		resp, err := db.RunIdleMaintenance(ctx, req)
		if err != nil || resp == nil {
			return IdleMaintenanceResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["graph_link_subject_domain"], func(ctx context.Context, req SubjectLinkRequest) (SubjectLinkResponse, error) {
		resp, err := db.LinkSubjectToDomain(ctx, req)
		if err != nil || resp == nil {
			return SubjectLinkResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["execution_audit"], func(ctx context.Context, req ExecutionAuditRequest) (ExecutionAuditResponse, error) {
		resp, err := db.AuditExecutionGovernance(ctx, req)
		if err != nil || resp == nil {
			return ExecutionAuditResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["privacy_pseudonymize"], func(ctx context.Context, req PseudonymizeRequest) (PseudonymizeResponse, error) {
		resp, err := db.PseudonymizeSubject(ctx, req)
		if err != nil || resp == nil {
			return PseudonymizeResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["privacy_erase_subject"], func(ctx context.Context, req EraseSubjectRequest) (EraseSubjectResponse, error) {
		resp, err := db.EraseSubject(ctx, req)
		if err != nil || resp == nil {
			return EraseSubjectResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["graph_retention_apply"], func(ctx context.Context, req GraphRetentionRequest) (GraphRetentionResponse, error) {
		resp, err := db.ApplyGraphRetention(ctx, req)
		if err != nil || resp == nil {
			return GraphRetentionResponse{}, err
		}
		return *resp, nil
	})
	addGraphRAGMCPTool(server, definitions["dual_graph_template_list"], func(ctx context.Context, _ struct{}) (DualGraphTemplateListResponse, error) {
		return DualGraphTemplateListResponse{Templates: ListDualGraphTemplates()}, nil
	})
	addGraphRAGMCPTool(server, definitions["dual_graph_template_install"], func(ctx context.Context, req DualGraphTemplateInstallRequest) (DualGraphTemplateInstallResponse, error) {
		resp, err := db.InstallDualGraphTemplate(ctx, req)
		if err != nil || resp == nil {
			return DualGraphTemplateInstallResponse{}, err
		}
		return *resp, nil
	})
}
