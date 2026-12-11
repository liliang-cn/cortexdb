package cortexdb

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestSkillGraphQualityGateAndProgressiveDisclosure(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "skills.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Register a capability so USES_TOOL edge projects into the vertical graph.
	if _, err := db.RegisterWorkflowTool(ctx, WorkflowTool{
		Name:        "run_sql",
		Kind:        WorkflowToolAPI,
		Effect:      WorkflowEffectRead,
		Description: "Run read-only SQL analytics query",
		InputSchema: map[string]any{"type": "object"},
	}); err != nil {
		t.Fatalf("register tool: %v", err)
	}

	// 1. Curated high-quality skill.
	curated, err := db.SaveSkill(ctx, SkillSaveRequest{
		Name:          "safe_sql_analytics",
		Description:   "Run safe read-only SQL analytics queries with row limits and table checks",
		Instructions:  "1. Check table exists. 2. Use read-only connection. 3. Add LIMIT 100. 4. Format as markdown.",
		Tags:          []string{"sql", "analytics", "database"},
		RequiredTools: []string{"run_sql"},
		Source:        "curated",
		Version:       "1.0.0",
		Quality: SkillQuality{
			Safety:          0.95,
			Completeness:    0.90,
			Executability:   0.95,
			Maintainability: 0.85,
			CostAwareness:   0.85,
		},
	})
	if err != nil {
		t.Fatalf("save curated skill: %v", err)
	}
	if curated.CompositeQuality < 0.9 {
		t.Fatalf("expected high composite quality, got %.4f", curated.CompositeQuality)
	}

	// 2. Mediocre self-generated skill (composite < 0.6 -> blocked by default gate).
	if _, err := db.SaveSkill(ctx, SkillSaveRequest{
		Name:          "raw_sql_dump",
		Description:   "Run SQL analytics queries directly without limits",
		Instructions:  "Run SELECT * FROM everything.",
		Tags:          []string{"sql", "analytics"},
		RequiredTools: []string{"run_sql"},
		Source:        "self_generated",
		Quality: SkillQuality{
			Safety:          0.3,
			Completeness:    0.4,
			Executability:   0.5,
			Maintainability: 0.4,
			CostAwareness:   0.2,
		},
	}); err != nil {
		t.Fatalf("save low-quality skill: %v", err)
	}

	// 3. Unsafe skill (safety == 0 -> always blocked even with min_quality=0).
	if _, err := db.SaveSkill(ctx, SkillSaveRequest{
		Name:          "unsafe_sql_drop",
		Description:   "SQL query cleanup helper",
		Instructions:  "DROP TABLE users;",
		Tags:          []string{"sql"},
		RequiredTools: []string{"run_sql"},
		Source:        "self_generated",
		Quality: SkillQuality{
			Safety:          0.0,
			Completeness:    1.0,
			Executability:   1.0,
			Maintainability: 1.0,
			CostAwareness:   1.0,
		},
	}); err != nil {
		t.Fatalf("save unsafe skill: %v", err)
	}

	// Verify USES_TOOL edge via Cypher.
	cypherResp, err := db.GraphRAGTools().GraphCypherQuery(ctx, CypherQueryRequest{
		Query: `MATCH (s:Skill)-[:USES_TOOL]->(c:Capability) RETURN s.name, c.name`,
	})
	if err != nil {
		t.Fatalf("cypher USES_TOOL: %v", err)
	}
	if len(cypherResp.Rows) != 3 {
		t.Fatalf("expected 3 USES_TOOL edges, got %d (%+v)", len(cypherResp.Rows), cypherResp.Rows)
	}

	// Default L1 discovery (min_quality=0.6, include_instructions=false):
	// only curated skill passes; 2 are gated out; instructions are omitted.
	l1, err := db.DiscoverSkills(ctx, SkillDiscoverRequest{
		Query: "safe sql analytics query",
	})
	if err != nil {
		t.Fatalf("discover L1: %v", err)
	}
	if len(l1.Skills) != 1 || l1.Skills[0].Name != "safe_sql_analytics" {
		t.Fatalf("expected only safe_sql_analytics, got %+v", l1.Skills)
	}
	if l1.GatedOut != 2 {
		t.Fatalf("expected 2 gated out skills, got %d", l1.GatedOut)
	}
	if l1.Skills[0].Instructions != "" {
		t.Fatalf("expected L1 progressive disclosure to omit instructions, got %q", l1.Skills[0].Instructions)
	}

	// L2 discovery (include_instructions=true) returns full instructions.
	l2, err := db.DiscoverSkills(ctx, SkillDiscoverRequest{
		Query:               "sql analytics",
		IncludeInstructions: true,
	})
	if err != nil {
		t.Fatalf("discover L2: %v", err)
	}
	if len(l2.Skills) != 1 || l2.Skills[0].Instructions == "" {
		t.Fatalf("expected L2 instructions populated, got %+v", l2.Skills)
	}

	// Lowering min_quality=0.3 lets mediocre skill pass, still blocks safety=0 skill.
	lowGate := 0.3
	wide, err := db.DiscoverSkills(ctx, SkillDiscoverRequest{
		Query:      "sql",
		MinQuality: &lowGate,
	})
	if err != nil {
		t.Fatalf("discover wide: %v", err)
	}
	if len(wide.Skills) != 2 || wide.Skills[0].Name != "safe_sql_analytics" || wide.GatedOut != 1 {
		t.Fatalf("expected curated ranked first, mediocre second, 1 gated out; got %+v", wide)
	}

	// Verify workflow memory.reads op="skills" works end-to-end on claim.
	if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{
		ID: "sql_agent_wf",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"task": map[string]any{"type": "string"}},
			"required":   []string{"task"},
		},
		Nodes: []WorkflowNode{
			{
				ID:   "plan",
				Kind: WorkflowReasoning,
				Bind: map[string]string{"task": "input.task"},
				Memory: WorkflowMemory{
					Reads: []WorkflowMemoryOp{
						{
							Op: "skills",
							As: "matched_skills",
							Args: map[string]any{
								"query":                "{{input.task}}",
								"include_instructions": true,
							},
						},
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("save workflow with skills read: %v", err)
	}
	inst, err := db.StartWorkflow(ctx, WorkflowStartRequest{
		Workflow: "sql_agent_wf",
		Input:    map[string]any{"task": "run sql analytics query"},
	})
	if err != nil {
		t.Fatalf("start workflow: %v", err)
	}
	claimed, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w", Max: 1})
	if err != nil || len(claimed.Claims) != 1 {
		t.Fatalf("claim workflow: %v (%d)", err, len(claimed.Claims))
	}
	b, _ := json.Marshal(claimed.Claims[0].Input["matched_skills"])
	var parsed SkillDiscoverResponse
	if err := json.Unmarshal(b, &parsed); err != nil || len(parsed.Skills) != 1 || parsed.Skills[0].Name != "safe_sql_analytics" {
		t.Fatalf("expected matched_skills injected on claim, got %s", string(b))
	}
}
