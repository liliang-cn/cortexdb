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
		ops = []string{"recall", "expand", "cypher", "find", "verify_claims", "check_sources", "shacl", "history", "conflicts", "paths", "capabilities", "plan_chain", "composites", "skills"}
		what = "A read, resolved when the node is claimed: recall (knowledge_memory_recall), expand (expand_graph), cypher (graph_cypher_query), find (find_nodes), verify_claims, check_sources, shacl, history, conflicts, paths (search_paths), capabilities (capability_discover), plan_chain (capability_plan_chain), composites (capability_suggest_composites), or skills (skill_discover). Strings may hold {{input.<path>}}."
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
		"status":     toolEnumSchema("done (default) or failed.", WorkflowDone, WorkflowFailed),
		"output":     toolMapSchema("The node's result; checked against its output schema."),
		"error":      toolStringSchema("Why a failed attempt failed."),
		"branch":     toolStringSchema("A decision's choice: one of the branches the claim listed."),
		"passed":     toolBooleanSchema("A validation's verdict."),
		"reason":     toolStringSchema("Why a validation did not pass; the node the work goes back to is told."),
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
				"name":          toolStringSchema("The tool's name: letters, digits, _ . : -"),
				"kind":          toolEnumSchema("What kind of side effect.", WorkflowToolAPI, WorkflowToolGraphWrite, WorkflowToolModel),
				"description":   toolStringSchema("What it does."),
				"input_schema":      toolJSONSchemaSchema("JSON Schema of the arguments."),
				"output_schema":     toolJSONSchemaSchema("JSON Schema of the result."),
				"effect":            toolEnumSchema("Default: external for api, write for graph_write, read for model.", WorkflowEffectRead, WorkflowEffectWrite, WorkflowEffectExternal),
				"operates_on":       toolStringArraySchema("Entity or ontology object types this tool can operate on (e.g. [\"Service\", \"Deployment\"]). Projected into the vertical graph as Capability -[:OPERATES_ON]-> ObjectType."),
				"cluster":           toolStringSchema("Functional equivalence cluster for trust-ranked failover (e.g. \"web_search\", \"metrics_query\"). Projected as Capability -[:IN_CLUSTER]-> ToolCluster."),
				"data_trust":        toolEnumSchema("Information flow control (IFC) trust label of outputs produced by this tool.", WorkflowDataTrusted, WorkflowDataUntrusted),
				"inputs":            toolMapSchema("Optional parameter_name -> semantic DataType map (e.g. {\"location\": \"ISO_3166_1_alpha_2\"}). Merged with x-data-type annotations in input_schema."),
				"outputs":           toolMapSchema("Optional output_field -> semantic DataType map (e.g. {\"short_name\": \"ISO_3166_1_alpha_2\"}). Merged with x-data-type annotations in output_schema."),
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
				"min_quality":          toolNumberSchema("Minimum weighted composite quality gate in [0, 1] (default 0.6)."),
				"top_k":                toolIntegerSchema("Maximum skills to return (default 3, max 50)."),
				"include_instructions": toolBooleanSchema("When false (default, L1), omit instructions to prevent prompt bloat; when true (L2), include full instructions."),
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
				"name":               toolStringSchema("The policy's name; not a built-in one."),
				"description":        toolStringSchema("What it is for."),
				"mode":               toolEnumSchema("How ready nodes fire.", WorkflowSequential, WorkflowParallel, WorkflowReplanning),
				"max_concurrency":    toolIntegerSchema("Most nodes running at once (0: no cap)."),
				"kind_concurrency":   toolMapSchema("Node kind -> most of that kind running at once."),
				"order":              toolEnumSchema("topological (default: declared order) or priority.", "topological", "priority"),
				"max_attempts":       toolIntegerSchema("Times a node may run before it fails for good (default 1)."),
				"kind_attempts":      toolMapSchema("Node kind -> attempts for that kind."),
				"backoff_ms":         toolIntegerSchema("Wait before a failed node is ready again, doubled on each attempt."),
				"lease_ms":           toolIntegerSchema("How long a claim holds a node (default 300000)."),
				"on_failure":         toolEnumSchema("What a node that fails for good does.", WorkflowFailInstance, WorkflowSkipDownstream),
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
	if !strings.HasPrefix(name, "workflow_") && !strings.HasPrefix(name, "capability_") && !strings.HasPrefix(name, "skill_") && !strings.HasPrefix(name, "dual_graph_") {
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
