package cortexdb

import (
	"context"
	"fmt"
	"strings"
)

// DualGraphTemplateSummary describes one built-in Dual-Graph starter template
// combining an event-centric vertical ontology, projected capability tools,
// and a horizontal workflow DAG.
type DualGraphTemplateSummary struct {
	Name            string   `json:"name"`
	Title           string   `json:"title"`
	Description     string   `json:"description"`
	OntologySchema  string   `json:"ontology_schema"`
	ObjectTypes     []string `json:"object_types"`
	LinkTypes       []string `json:"link_types"`
	WorkflowID      string   `json:"workflow_id"`
	PolicyName      string   `json:"policy_name"`
	Tools           []string `json:"tools"`
	WorkflowNodeIDs []string `json:"workflow_node_ids"`
}

// DualGraphTemplateListResponse returns the available built-in templates.
type DualGraphTemplateListResponse struct {
	Templates []DualGraphTemplateSummary `json:"templates"`
}

// DualGraphTemplateInstallRequest installs a built-in Dual-Graph starter
// template (vertical ontology + capability tools + policy + workflow DAG).
type DualGraphTemplateInstallRequest struct {
	Template         string `json:"template"`
	Prefix           string `json:"prefix,omitempty"`
	ActivateOntology bool   `json:"activate_ontology,omitempty"`
	SkipOntology     bool   `json:"skip_ontology,omitempty"`
}

// DualGraphTemplateInstallResponse reports the installed Dual-Graph artifacts.
type DualGraphTemplateInstallResponse struct {
	Template         string   `json:"template"`
	OntologySchemaID string   `json:"ontology_schema_id,omitempty"`
	OntologyVersion  int      `json:"ontology_version,omitempty"`
	OntologyActive   bool     `json:"ontology_active,omitempty"`
	PolicyName       string   `json:"policy_name"`
	PolicyVersion    int      `json:"policy_version"`
	Tools            []string `json:"tools"`
	WorkflowID       string   `json:"workflow_id"`
	WorkflowVersion  int      `json:"workflow_version"`
}

type dualGraphTemplateSpec struct {
	summary  DualGraphTemplateSummary
	ontology OntologySchema
	policy   WorkflowPolicy
	tools    []WorkflowTool
	workflow WorkflowDefinition
}

// ListDualGraphTemplates returns metadata for all built-in Dual-Graph starter
// templates.
func ListDualGraphTemplates() []DualGraphTemplateSummary {
	specs := builtinDualGraphTemplates()
	out := make([]DualGraphTemplateSummary, 0, len(specs))
	for _, s := range specs {
		out = append(out, s.summary)
	}
	return out
}

// InstallDualGraphTemplate idempotently installs a built-in Dual-Graph starter
// template: its vertical ontology schema, capability-projected workflow tools,
// rework policy, and horizontal workflow DAG.
func (db *DB) InstallDualGraphTemplate(ctx context.Context, req DualGraphTemplateInstallRequest) (*DualGraphTemplateInstallResponse, error) {
	name := strings.TrimSpace(req.Template)
	var spec *dualGraphTemplateSpec
	for _, candidate := range builtinDualGraphTemplates() {
		if candidate.summary.Name == name {
			c := candidate
			spec = &c
			break
		}
	}
	if spec == nil {
		return nil, fmt.Errorf("cortexdb: dual_graph_template_install: unknown template %q (available: incident_triage, verified_research, change_impact)", req.Template)
	}

	prefix := strings.TrimSpace(req.Prefix)
	prefixed := func(id string) string {
		if prefix == "" {
			return id
		}
		return prefix + "_" + id
	}

	resp := &DualGraphTemplateInstallResponse{
		Template: spec.summary.Name,
		Tools:    make([]string, 0, len(spec.tools)),
	}

	// 1. Install vertical ontology schema.
	if !req.SkipOntology {
		schema := spec.ontology
		schema.SchemaID = prefixed(schema.SchemaID)
		saved, err := db.SaveOntologySchema(ctx, OntologySaveRequest{
			Schema:   schema,
			Activate: req.ActivateOntology,
		})
		if err != nil {
			return nil, fmt.Errorf("cortexdb: install template %s: ontology: %w", name, err)
		}
		resp.OntologySchemaID = saved.Schema.SchemaID
		resp.OntologyVersion = saved.Schema.Version
		resp.OntologyActive = saved.Schema.Active
	}

	// 2. Install rework policy.
	policy := spec.policy
	policy.Name = prefixed(policy.Name)
	savedPolicy, err := db.SaveWorkflowPolicy(ctx, policy)
	if err != nil {
		return nil, fmt.Errorf("cortexdb: install template %s: policy: %w", name, err)
	}
	resp.PolicyName = savedPolicy.Name
	resp.PolicyVersion = savedPolicy.Version

	// 3. Register tools (automatically projecting Capability nodes into the vertical graph).
	toolRename := map[string]string{}
	for _, tool := range spec.tools {
		orig := tool.Name
		tool.Name = prefixed(tool.Name)
		toolRename[orig] = tool.Name
		savedTool, err := db.RegisterWorkflowTool(ctx, tool)
		if err != nil {
			return nil, fmt.Errorf("cortexdb: install template %s: tool %s: %w", name, tool.Name, err)
		}
		resp.Tools = append(resp.Tools, fmt.Sprintf("%s@%d", savedTool.Name, savedTool.Version))
	}

	// 4. Save horizontal workflow DAG.
	wf := spec.workflow
	wf.ID = prefixed(wf.ID)
	wf.Policy = savedPolicy.Name
	nodes := make([]WorkflowNode, len(wf.Nodes))
	copy(nodes, wf.Nodes)
	for i := range nodes {
		if len(nodes[i].Tools) > 0 {
			renamed := make([]string, len(nodes[i].Tools))
			for j, t := range nodes[i].Tools {
				if mapped, ok := toolRename[t]; ok {
					renamed[j] = mapped
				} else {
					renamed[j] = t
				}
			}
			nodes[i].Tools = renamed
		}
	}
	wf.Nodes = nodes
	savedWF, err := db.SaveWorkflowDefinition(ctx, wf)
	if err != nil {
		return nil, fmt.Errorf("cortexdb: install template %s: workflow: %w", name, err)
	}
	resp.WorkflowID = savedWF.ID
	resp.WorkflowVersion = savedWF.Version
	return resp, nil
}

func dualGraphReworkPolicy() WorkflowPolicy {
	return WorkflowPolicy{
		Name:             "dual-graph-rework",
		Description:      "Parallel execution with deterministic validation rework up to 2 attempts.",
		Mode:             WorkflowParallel,
		MaxConcurrency:   4,
		MaxAttempts:      2,
		OnFailure:        WorkflowFailInstance,
		OnValidationFail: WorkflowRework,
		MaxRework:        2,
	}
}

func dualGraphClaimsSchema() map[string]any {
	return map[string]any{
		"type":        "array",
		"description": "Structured (subject, relation, object) claims verified against the vertical knowledge graph.",
		"items": map[string]any{
			"type":     "object",
			"required": []any{"subject", "relation", "object"},
			"properties": map[string]any{
				"subject":  map[string]any{"type": "string", "description": "Subject entity name or node ID (e.g. checkout-service or svc:checkout)."},
				"relation": map[string]any{"type": "string", "description": "Graph edge/relation type (e.g. DEPENDS_ON, USES_DATABASE, DEPLOYED_TO)."},
				"object":   map[string]any{"type": "string", "description": "Object entity name or node ID (e.g. payments-db or prod)."},
			},
		},
	}
}

func dualGraphCitedSentencesSchema() map[string]any {
	return map[string]any{
		"type":        "array",
		"description": "Sentences verified deterministically against their cited document or chunk IDs.",
		"items": map[string]any{
			"type":     "object",
			"required": []any{"text", "sources"},
			"properties": map[string]any{
				"text":    map[string]any{"type": "string", "description": "Single factual sentence."},
				"sources": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Cited document or chunk IDs."},
			},
		},
	}
}

func builtinDualGraphTemplates() []dualGraphTemplateSpec {
	return []dualGraphTemplateSpec{
		incidentTriageTemplate(),
		verifiedResearchTemplate(),
		changeImpactTemplate(),
	}
}

func incidentTriageTemplate() dualGraphTemplateSpec {
	strProp := func(name string, required bool) OntologyProperty {
		return OntologyProperty{
			APIName:  name,
			DataType: OntologyDataType{Kind: OntologyDataString},
			Required: required,
		}
	}
	tsProp := func(name string) OntologyProperty {
		return OntologyProperty{
			APIName:  name,
			DataType: OntologyDataType{Kind: OntologyDataTimestamp},
		}
	}

	ontology := OntologySchema{
		SchemaID:    "dual-graph-incident-triage",
		Name:        "Event-Centric Incident Triage Ontology",
		Description: "Infrastructure and event-centric vertical knowledge graph schema for services, deployments, incidents, environments, and runbooks.",
		Enforcement: OntologyEnforcementVocabulary,
		InterfaceTypes: []OntologyInterfaceType{
			{
				APIName:     "Component",
				DisplayName: "Component",
				Description: "Any deployable runtime component (service or database).",
				Properties: []OntologyProperty{
					strProp("name", true),
					strProp("env", false),
					strProp("status", false),
				},
			},
		},
		ObjectTypes: []OntologyObjectType{
			{
				APIName:       "Service",
				PrimaryKey:    "name",
				TitleProperty: "name",
				Implements:    []string{"Component"},
				Properties:    []OntologyProperty{strProp("name", true), strProp("version", false), strProp("env", false), strProp("status", false)},
			},
			{
				APIName:       "Database",
				PrimaryKey:    "name",
				TitleProperty: "name",
				Implements:    []string{"Component"},
				Properties:    []OntologyProperty{strProp("name", true), strProp("engine", false), strProp("env", false), strProp("status", false)},
			},
			{
				APIName:       "Environment",
				PrimaryKey:    "name",
				TitleProperty: "name",
				Properties:    []OntologyProperty{strProp("name", true), strProp("tier", false)},
			},
			{
				APIName:       "Deployment",
				PrimaryKey:    "deployment_id",
				TitleProperty: "deployment_id",
				Description:   "Event-centric deployment node carrying version and timestamp.",
				Properties:    []OntologyProperty{strProp("deployment_id", true), strProp("version", false), strProp("status", false), tsProp("timestamp")},
			},
			{
				APIName:       "Incident",
				PrimaryKey:    "incident_id",
				TitleProperty: "incident_id",
				Description:   "Event-centric incident node linked to affected components, deployments, and runbooks.",
				Properties:    []OntologyProperty{strProp("incident_id", true), strProp("severity", false), strProp("summary", false), tsProp("started_at"), tsProp("resolved_at")},
			},
			{
				APIName:       "Runbook",
				PrimaryKey:    "runbook_id",
				TitleProperty: "title",
				Properties:    []OntologyProperty{strProp("runbook_id", true), strProp("title", false), strProp("risk_level", false)},
			},
		},
		LinkTypes: []OntologyLinkType{
			{
				APIName: "DEPENDS_ON",
				A:       OntologyLinkSide{APIName: "depends_on", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
				B:       OntologyLinkSide{APIName: "depended_on_by", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
			},
			{
				APIName: "USES_DATABASE",
				A:       OntologyLinkSide{APIName: "uses_database", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
				B:       OntologyLinkSide{APIName: "used_by_service", ObjectTypeAPIName: "Database", Cardinality: OntologyCardinalityMany},
			},
			{
				APIName: "DEPLOYED_TO",
				A:       OntologyLinkSide{APIName: "deployed_to", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
				B:       OntologyLinkSide{APIName: "hosts_service", ObjectTypeAPIName: "Environment", Cardinality: OntologyCardinalityMany},
			},
			{
				APIName: "DEPLOYED",
				A:       OntologyLinkSide{APIName: "deployed_service", ObjectTypeAPIName: "Deployment", Cardinality: OntologyCardinalityOne},
				B:       OntologyLinkSide{APIName: "deployments", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
			},
			{
				APIName: "PRECEDED_BY",
				A:       OntologyLinkSide{APIName: "preceded_by", ObjectTypeAPIName: "Deployment", Cardinality: OntologyCardinalityOne},
				B:       OntologyLinkSide{APIName: "followed_by", ObjectTypeAPIName: "Deployment", Cardinality: OntologyCardinalityOne},
			},
			{
				APIName: "CAUSED_BY",
				A:       OntologyLinkSide{APIName: "caused_by", ObjectTypeAPIName: "Incident", Cardinality: OntologyCardinalityMany},
				B:       OntologyLinkSide{APIName: "caused_incident", ObjectTypeAPIName: "Deployment", Cardinality: OntologyCardinalityMany},
			},
			{
				APIName: "AFFECTED",
				A:       OntologyLinkSide{APIName: "affected_service", ObjectTypeAPIName: "Incident", Cardinality: OntologyCardinalityMany},
				B:       OntologyLinkSide{APIName: "incidents", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
			},
			{
				APIName: "MITIGATED_BY",
				A:       OntologyLinkSide{APIName: "mitigated_by", ObjectTypeAPIName: "Incident", Cardinality: OntologyCardinalityMany},
				B:       OntologyLinkSide{APIName: "mitigates", ObjectTypeAPIName: "Runbook", Cardinality: OntologyCardinalityMany},
			},
		},
	}

	tools := []WorkflowTool{
		{
			Name:             "query_metrics",
			Kind:             WorkflowToolAPI,
			Effect:           WorkflowEffectRead,
			Description:      "Fetch latency, error rate, and saturation metrics for a component.",
			OperatesOn:       []string{"Service", "Database"},
			RequiresApproval: false,
			InputSchema: map[string]any{
				"type":       "object",
				"required":   []any{"service_id"},
				"properties": map[string]any{"service_id": map[string]any{"type": "string"}, "window_minutes": map[string]any{"type": "integer"}},
			},
		},
		{
			Name:             "run_diagnostic",
			Kind:             WorkflowToolAPI,
			Effect:           WorkflowEffectRead,
			Description:      "Run read-only health and dependency probes against a service or database.",
			OperatesOn:       []string{"Service", "Database"},
			RequiresApproval: false,
			InputSchema: map[string]any{
				"type":       "object",
				"required":   []any{"service_id"},
				"properties": map[string]any{"service_id": map[string]any{"type": "string"}},
			},
		},
		{
			Name:             "execute_runbook",
			Kind:             WorkflowToolAPI,
			Effect:           WorkflowEffectExternal,
			Description:      "Execute an approved remediation runbook (rollback, restart, or traffic shift).",
			OperatesOn:       []string{"Service", "Incident", "Runbook"},
			RequiresApproval: true,
			InputSchema: map[string]any{
				"type":       "object",
				"required":   []any{"runbook_id", "service_id"},
				"properties": map[string]any{"runbook_id": map[string]any{"type": "string"}, "service_id": map[string]any{"type": "string"}},
			},
		},
		{
			Name:             "escalate_incident",
			Kind:             WorkflowToolAPI,
			Effect:           WorkflowEffectExternal,
			Description:      "Page the owning on-call engineer with verified incident findings.",
			OperatesOn:       []string{"Incident"},
			RequiresApproval: false,
			InputSchema: map[string]any{
				"type":       "object",
				"required":   []any{"incident_id", "summary"},
				"properties": map[string]any{"incident_id": map[string]any{"type": "string"}, "summary": map[string]any{"type": "string"}},
			},
		},
	}

	wf := WorkflowDefinition{
		ID:          "incident-triage",
		Description: "Dual-graph incident triage: bounded vertical graph context + parallel live telemetry + deterministic claim verification + remediation branching.",
		InputSchema: map[string]any{
			"type":     "object",
			"required": []any{"incident_id", "service_id", "env"},
			"properties": map[string]any{
				"incident_id": map[string]any{"type": "string"},
				"service_id":  map[string]any{"type": "string"},
				"env":         map[string]any{"type": "string"},
			},
		},
		Nodes: []WorkflowNode{
			{
				ID:   "gather_context",
				Kind: WorkflowReasoning,
				Name: "Gather bounded vertical graph topology and capabilities",
				Bind: map[string]string{
					"service_id": "input.service_id",
					"env":        "input.env",
				},
				Memory: WorkflowMemory{
					Reads: []WorkflowMemoryOp{
						{
							As: "topology",
							Op: "expand",
							Args: map[string]any{
								"node_ids": []any{"{{input.service_id}}"},
								"max_hops": 2,
								"boundary": map[string]any{
									"stop_node_types":    []any{"Environment"},
									"exclude_edge_types": []any{"co_occurs"},
									"property_equals":    map[string]any{"env": "{{input.env}}"},
								},
							},
						},
						{
							As:   "capabilities",
							Op:   "capabilities",
							Args: map[string]any{"entity": "{{input.service_id}}"},
						},
					},
				},
				OutputSchema: map[string]any{
					"type":       "object",
					"required":   []any{"context_summary"},
					"properties": map[string]any{"context_summary": map[string]any{"type": "string"}},
				},
			},
			{
				ID:    "collect_signals",
				Kind:  WorkflowExecution,
				Name:  "Query live metrics and diagnostics in parallel",
				Tools: []string{"query_metrics", "run_diagnostic"},
				Bind:  map[string]string{"service_id": "input.service_id"},
				OutputSchema: map[string]any{
					"type":       "object",
					"required":   []any{"signals"},
					"properties": map[string]any{"signals": map[string]any{"type": "object"}},
				},
			},
			{
				ID:    "diagnose",
				Kind:  WorkflowReasoning,
				Name:  "Synthesize root-cause diagnosis and structured (subject, relation, object) claims using exact entity names and edge types (DEPENDS_ON, USES_DATABASE, DEPLOYED_TO)",
				After: []string{"gather_context", "collect_signals"},
				Bind: map[string]string{
					"context_summary": "gather_context.output.context_summary",
					"signals":         "collect_signals.output.signals",
				},
				OutputSchema: map[string]any{
					"type":     "object",
					"required": []any{"root_cause", "claims"},
					"properties": map[string]any{
						"root_cause": map[string]any{"type": "string"},
						"claims":     dualGraphClaimsSchema(),
						"runbook_id": map[string]any{"type": "string"},
					},
				},
			},
			{
				ID:           "verify_diagnosis",
				Kind:         WorkflowValidation,
				Name:         "Verify diagnosis claims against the vertical knowledge graph",
				After:        []string{"diagnose"},
				Validates:    []string{"diagnose"},
				RedoFrom:     "diagnose",
				AutoValidate: true,
				Bind:         map[string]string{"claims": "diagnose.output.claims"},
				Checks: []WorkflowGraphCheck{
					{
						Kind:        WorkflowCheckVerifyClaims,
						AllowAbsent: true,
						Args:        map[string]any{"claims": "{{input.claims}}"},
					},
				},
			},
			{
				ID:    "decide_remediation",
				Kind:  WorkflowDecision,
				Name:  "Choose automated runbook remediation or on-call escalation",
				After: []string{"verify_diagnosis"},
				Bind:  map[string]string{"root_cause": "diagnose.output.root_cause"},
				Branches: map[string][]string{
					"remediate": {"apply_runbook"},
					"escalate":  {"escalate"},
				},
			},
			{
				ID:    "apply_runbook",
				Kind:  WorkflowExecution,
				Name:  "Execute approved remediation runbook and record outcome",
				After: []string{"decide_remediation"},
				Tools: []string{"execute_runbook"},
				Bind: map[string]string{
					"incident_id": "input.incident_id",
					"service_id":  "input.service_id",
					"root_cause":  "diagnose.output.root_cause",
				},
				Memory: WorkflowMemory{
					Writes: []WorkflowMemoryOp{
						{
							Op: "memory",
							Args: map[string]any{
								"memory_id": "incident:{{input.incident_id}}:resolution",
								"content":   "Incident {{input.incident_id}} on {{input.service_id}} remediated: {{input.root_cause}}",
								"namespace": "incidents",
							},
						},
					},
				},
			},
			{
				ID:    "escalate",
				Kind:  WorkflowExecution,
				Name:  "Escalate verified diagnosis to on-call",
				After: []string{"decide_remediation"},
				Tools: []string{"escalate_incident"},
				Bind: map[string]string{
					"incident_id": "input.incident_id",
					"root_cause":  "diagnose.output.root_cause",
				},
			},
		},
	}

	return dualGraphTemplateSpec{
		summary: DualGraphTemplateSummary{
			Name:            "incident_triage",
			Title:           "Incident Triage (Event-Centric SRE)",
			Description:     "Event-centric infrastructure ontology, bounded topology expansion, capability discovery, deterministic claim verification, and remediation branching.",
			OntologySchema:  ontology.SchemaID,
			ObjectTypes:     []string{"Service", "Database", "Environment", "Deployment", "Incident", "Runbook"},
			LinkTypes:       []string{"DEPENDS_ON", "USES_DATABASE", "DEPLOYED_TO", "DEPLOYED", "PRECEDED_BY", "CAUSED_BY", "AFFECTED", "MITIGATED_BY"},
			WorkflowID:      wf.ID,
			PolicyName:      "dual-graph-rework",
			Tools:           []string{"query_metrics", "run_diagnostic", "execute_runbook", "escalate_incident"},
			WorkflowNodeIDs: []string{"gather_context", "collect_signals", "diagnose", "verify_diagnosis", "decide_remediation", "apply_runbook", "escalate"},
		},
		ontology: ontology,
		policy:   dualGraphReworkPolicy(),
		tools:    tools,
		workflow: wf,
	}
}

func verifiedResearchTemplate() dualGraphTemplateSpec {
	strProp := func(name string, required bool) OntologyProperty {
		return OntologyProperty{
			APIName:  name,
			DataType: OntologyDataType{Kind: OntologyDataString},
			Required: required,
		}
	}

	ontology := OntologySchema{
		SchemaID:    "dual-graph-verified-research",
		Name:        "Verified Research Ontology",
		Description: "Evidence-backed research ontology tracking topics, source documents, claims, and findings.",
		Enforcement: OntologyEnforcementVocabulary,
		ObjectTypes: []OntologyObjectType{
			{APIName: "Topic", PrimaryKey: "name", TitleProperty: "name", Properties: []OntologyProperty{strProp("name", true)}},
			{APIName: "SourceDocument", PrimaryKey: "doc_id", TitleProperty: "title", Properties: []OntologyProperty{strProp("doc_id", true), strProp("title", false)}},
			{APIName: "Finding", PrimaryKey: "finding_id", TitleProperty: "summary", Properties: []OntologyProperty{strProp("finding_id", true), strProp("summary", false)}},
		},
		LinkTypes: []OntologyLinkType{
			{
				APIName: "SUPPORTED_BY",
				A:       OntologyLinkSide{APIName: "supported_by", ObjectTypeAPIName: "Finding", Cardinality: OntologyCardinalityMany},
				B:       OntologyLinkSide{APIName: "supports", ObjectTypeAPIName: "SourceDocument", Cardinality: OntologyCardinalityMany},
			},
			{
				APIName: "ABOUT",
				A:       OntologyLinkSide{APIName: "about", ObjectTypeAPIName: "Finding", Cardinality: OntologyCardinalityMany},
				B:       OntologyLinkSide{APIName: "findings", ObjectTypeAPIName: "Topic", Cardinality: OntologyCardinalityMany},
			},
		},
	}

	tools := []WorkflowTool{
		{
			Name:             "publish_finding",
			Kind:             WorkflowToolGraphWrite,
			Effect:           WorkflowEffectWrite,
			Description:      "Publish a source-verified research finding.",
			OperatesOn:       []string{"Finding", "Topic"},
			RequiresApproval: false,
			InputSchema: map[string]any{
				"type":       "object",
				"required":   []any{"finding_id", "summary"},
				"properties": map[string]any{"finding_id": map[string]any{"type": "string"}, "summary": map[string]any{"type": "string"}},
			},
		},
	}

	wf := WorkflowDefinition{
		ID:          "verified-research",
		Description: "Dual-graph research pipeline: hybrid recall + conflict check -> grounded draft -> deterministic check_sources validation with rework -> durable memory writeback.",
		InputSchema: map[string]any{
			"type":     "object",
			"required": []any{"finding_id", "question"},
			"properties": map[string]any{
				"finding_id": map[string]any{"type": "string"},
				"question":   map[string]any{"type": "string"},
			},
		},
		Nodes: []WorkflowNode{
			{
				ID:   "retrieve_evidence",
				Kind: WorkflowReasoning,
				Name: "Recall vertical graph evidence and check memory conflicts",
				Bind: map[string]string{"question": "input.question"},
				Memory: WorkflowMemory{
					Reads: []WorkflowMemoryOp{
						{As: "evidence", Op: "recall", Args: map[string]any{"query": "{{input.question}}", "top_k": 8}},
						{As: "conflicts", Op: "conflicts", Args: map[string]any{"dry_run": true}},
					},
				},
				OutputSchema: map[string]any{
					"type":       "object",
					"required":   []any{"notes"},
					"properties": map[string]any{"notes": map[string]any{"type": "string"}},
				},
			},
			{
				ID:    "draft_answer",
				Kind:  WorkflowReasoning,
				Name:  "Draft cited sentences backed by retrieved sources",
				After: []string{"retrieve_evidence"},
				Bind:  map[string]string{"notes": "retrieve_evidence.output.notes"},
				OutputSchema: map[string]any{
					"type":     "object",
					"required": []any{"summary", "sentences"},
					"properties": map[string]any{
						"summary":   map[string]any{"type": "string"},
						"sentences": dualGraphCitedSentencesSchema(),
					},
				},
			},
			{
				ID:           "verify_sources",
				Kind:         WorkflowValidation,
				Name:         "Deterministically verify every drafted sentence against cited sources",
				After:        []string{"draft_answer"},
				Validates:    []string{"draft_answer"},
				RedoFrom:     "draft_answer",
				AutoValidate: true,
				Bind:         map[string]string{"sentences": "draft_answer.output.sentences"},
				Checks: []WorkflowGraphCheck{
					{
						Kind:       WorkflowCheckSources,
						MaxUncited: 0,
						Args:       map[string]any{"sentences": "{{input.sentences}}"},
					},
				},
			},
			{
				ID:    "record_finding",
				Kind:  WorkflowExecution,
				Name:  "Persist verified finding into CortexDB memory",
				After: []string{"verify_sources"},
				Tools: []string{"publish_finding"},
				Bind: map[string]string{
					"finding_id": "input.finding_id",
					"summary":    "draft_answer.output.summary",
				},
				Memory: WorkflowMemory{
					Writes: []WorkflowMemoryOp{
						{
							Op: "memory",
							Args: map[string]any{
								"memory_id": "finding:{{input.finding_id}}",
								"content":   "{{input.summary}}",
								"namespace": "research",
							},
						},
					},
				},
			},
		},
	}

	return dualGraphTemplateSpec{
		summary: DualGraphTemplateSummary{
			Name:            "verified_research",
			Title:           "Verified Research (Grounded RAG)",
			Description:     "Hybrid recall + conflict awareness, cited drafting, deterministic check_sources validation with automatic rework, and durable memory writeback.",
			OntologySchema:  ontology.SchemaID,
			ObjectTypes:     []string{"Topic", "SourceDocument", "Finding"},
			LinkTypes:       []string{"SUPPORTED_BY", "ABOUT"},
			WorkflowID:      wf.ID,
			PolicyName:      "dual-graph-rework",
			Tools:           []string{"publish_finding"},
			WorkflowNodeIDs: []string{"retrieve_evidence", "draft_answer", "verify_sources", "record_finding"},
		},
		ontology: ontology,
		policy:   dualGraphReworkPolicy(),
		tools:    tools,
		workflow: wf,
	}
}

func changeImpactTemplate() dualGraphTemplateSpec {
	strProp := func(name string, required bool) OntologyProperty {
		return OntologyProperty{
			APIName:  name,
			DataType: OntologyDataType{Kind: OntologyDataString},
			Required: required,
		}
	}

	ontology := OntologySchema{
		SchemaID:    "dual-graph-change-impact",
		Name:        "Change Impact & Rollout Gate Ontology",
		Description: "Pre-deployment blast-radius analysis ontology linking change requests, services, databases, and environments.",
		Enforcement: OntologyEnforcementVocabulary,
		ObjectTypes: []OntologyObjectType{
			{APIName: "Service", PrimaryKey: "name", TitleProperty: "name", Properties: []OntologyProperty{strProp("name", true), strProp("env", false)}},
			{APIName: "Database", PrimaryKey: "name", TitleProperty: "name", Properties: []OntologyProperty{strProp("name", true), strProp("env", false)}},
			{APIName: "Environment", PrimaryKey: "name", TitleProperty: "name", Properties: []OntologyProperty{strProp("name", true)}},
			{APIName: "ChangeRequest", PrimaryKey: "change_id", TitleProperty: "change_id", Properties: []OntologyProperty{strProp("change_id", true), strProp("risk_level", false)}},
		},
		LinkTypes: []OntologyLinkType{
			{
				APIName: "DEPENDS_ON",
				A:       OntologyLinkSide{APIName: "depends_on", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
				B:       OntologyLinkSide{APIName: "depended_on_by", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
			},
			{
				APIName: "USES_DATABASE",
				A:       OntologyLinkSide{APIName: "uses_database", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
				B:       OntologyLinkSide{APIName: "used_by", ObjectTypeAPIName: "Database", Cardinality: OntologyCardinalityMany},
			},
			{
				APIName: "DEPLOYED_TO",
				A:       OntologyLinkSide{APIName: "deployed_to", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
				B:       OntologyLinkSide{APIName: "hosts", ObjectTypeAPIName: "Environment", Cardinality: OntologyCardinalityMany},
			},
			{
				APIName: "TARGETS",
				A:       OntologyLinkSide{APIName: "targets", ObjectTypeAPIName: "ChangeRequest", Cardinality: OntologyCardinalityMany},
				B:       OntologyLinkSide{APIName: "targeted_by", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
			},
		},
	}

	tools := []WorkflowTool{
		{
			Name:             "approve_rollout",
			Kind:             WorkflowToolAPI,
			Effect:           WorkflowEffectExternal,
			Description:      "Approve and trigger progressive rollout for a change request.",
			OperatesOn:       []string{"ChangeRequest", "Service"},
			RequiresApproval: true,
			InputSchema: map[string]any{
				"type":       "object",
				"required":   []any{"change_id"},
				"properties": map[string]any{"change_id": map[string]any{"type": "string"}},
			},
		},
		{
			Name:             "hold_rollout",
			Kind:             WorkflowToolGraphWrite,
			Effect:           WorkflowEffectWrite,
			Description:      "Hold a change request pending risk mitigation.",
			OperatesOn:       []string{"ChangeRequest"},
			RequiresApproval: false,
			InputSchema: map[string]any{
				"type":       "object",
				"required":   []any{"change_id", "reason"},
				"properties": map[string]any{"change_id": map[string]any{"type": "string"}, "reason": map[string]any{"type": "string"}},
			},
		},
	}

	wf := WorkflowDefinition{
		ID:          "change-impact",
		Description: "Pre-deployment blast-radius analysis: bounded dependency traversal + temporal history -> risk assessment -> claim verification -> rollout gate.",
		InputSchema: map[string]any{
			"type":     "object",
			"required": []any{"change_id", "service_id", "env"},
			"properties": map[string]any{
				"change_id":  map[string]any{"type": "string"},
				"service_id": map[string]any{"type": "string"},
				"env":        map[string]any{"type": "string"},
			},
		},
		Nodes: []WorkflowNode{
			{
				ID:   "map_blast_radius",
				Kind: WorkflowReasoning,
				Name: "Map transitive dependencies within environment boundary",
				Bind: map[string]string{
					"service_id": "input.service_id",
					"env":        "input.env",
				},
				Memory: WorkflowMemory{
					Reads: []WorkflowMemoryOp{
						{
							As: "blast_radius",
							Op: "expand",
							Args: map[string]any{
								"node_ids": []any{"{{input.service_id}}"},
								"max_hops": 3,
								"boundary": map[string]any{
									"stop_node_types":    []any{"Environment"},
									"exclude_edge_types": []any{"co_occurs"},
									"property_equals":    map[string]any{"env": "{{input.env}}"},
								},
							},
						},
						{
							As:   "history",
							Op:   "history",
							Args: map[string]any{"entity": "{{input.service_id}}"},
						},
					},
				},
				OutputSchema: map[string]any{
					"type":       "object",
					"required":   []any{"affected_services"},
					"properties": map[string]any{"affected_services": map[string]any{"type": "array"}},
				},
			},
			{
				ID:    "assess_risk",
				Kind:  WorkflowReasoning,
				Name:  "Score change risk and articulate verifiable dependency claims",
				After: []string{"map_blast_radius"},
				Bind:  map[string]string{"affected_services": "map_blast_radius.output.affected_services"},
				OutputSchema: map[string]any{
					"type":     "object",
					"required": []any{"risk_level", "claims"},
					"properties": map[string]any{
						"risk_level": map[string]any{"type": "string"},
						"claims":     dualGraphClaimsSchema(),
					},
				},
			},
			{
				ID:           "verify_assumptions",
				Kind:         WorkflowValidation,
				Name:         "Verify dependency assumptions against vertical graph",
				After:        []string{"assess_risk"},
				Validates:    []string{"assess_risk"},
				RedoFrom:     "assess_risk",
				AutoValidate: true,
				Bind:         map[string]string{"claims": "assess_risk.output.claims"},
				Checks: []WorkflowGraphCheck{
					{
						Kind:        WorkflowCheckVerifyClaims,
						AllowAbsent: true,
						Args:        map[string]any{"claims": "{{input.claims}}"},
					},
				},
			},
			{
				ID:    "decide_rollout",
				Kind:  WorkflowDecision,
				Name:  "Decide whether to proceed with rollout or hold",
				After: []string{"verify_assumptions"},
				Bind:  map[string]string{"risk_level": "assess_risk.output.risk_level"},
				Branches: map[string][]string{
					"proceed": {"proceed_rollout"},
					"hold":    {"hold_change"},
				},
			},
			{
				ID:    "proceed_rollout",
				Kind:  WorkflowExecution,
				Name:  "Approve progressive rollout",
				After: []string{"decide_rollout"},
				Tools: []string{"approve_rollout"},
				Bind:  map[string]string{"change_id": "input.change_id"},
			},
			{
				ID:    "hold_change",
				Kind:  WorkflowExecution,
				Name:  "Hold rollout pending mitigation",
				After: []string{"decide_rollout"},
				Tools: []string{"hold_rollout"},
				Bind: map[string]string{
					"change_id":  "input.change_id",
					"risk_level": "assess_risk.output.risk_level",
				},
			},
		},
	}

	return dualGraphTemplateSpec{
		summary: DualGraphTemplateSummary{
			Name:            "change_impact",
			Title:           "Change Impact (Blast Radius Gate)",
			Description:     "Pre-deployment blast-radius mapping with environment boundaries, temporal history, claim verification, and rollout gating.",
			OntologySchema:  ontology.SchemaID,
			ObjectTypes:     []string{"Service", "Database", "Environment", "ChangeRequest"},
			LinkTypes:       []string{"DEPENDS_ON", "USES_DATABASE", "DEPLOYED_TO", "TARGETS"},
			WorkflowID:      wf.ID,
			PolicyName:      "dual-graph-rework",
			Tools:           []string{"approve_rollout", "hold_rollout"},
			WorkflowNodeIDs: []string{"map_blast_radius", "assess_risk", "verify_assumptions", "decide_rollout", "proceed_rollout", "hold_change"},
		},
		ontology: ontology,
		policy:   dualGraphReworkPolicy(),
		tools:    tools,
		workflow: wf,
	}
}
