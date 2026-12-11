package cortexdb

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestCapabilityPlanChainNESTFUL(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "chain.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Register NESTFUL-style tools:
	// get_country_details: CountryName -> ISO_3166_1_alpha_2 (via x-data-type)
	// get_covid_stats: ISO_3166_1_alpha_2 -> CovidStats (via explicit Inputs/Outputs)
	// format_health_brief: CovidStats -> HealthBrief
	for _, tool := range []WorkflowTool{
		{
			Name:        "get_country_details",
			Kind:        WorkflowToolAPI,
			Effect:      WorkflowEffectRead,
			Description: "Resolve country name to ISO country code",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"country_name": map[string]any{"type": "string", "x-data-type": "CountryName"},
				},
			},
			OutputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"short_name": map[string]any{"type": "string", "x-data-type": "ISO_3166_1_alpha_2"},
				},
			},
		},
		{
			Name:        "get_covid_stats",
			Kind:        WorkflowToolAPI,
			Effect:      WorkflowEffectRead,
			Description: "Fetch COVID statistics by ISO alpha-2 country code",
			Inputs:      map[string]string{"location": "ISO_3166_1_alpha_2"},
			Outputs:     map[string]string{"stats": "CovidStats"},
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"location": map[string]any{"type": "string"}},
			},
		},
		{
			Name:        "format_health_brief",
			Kind:        WorkflowToolModel,
			Effect:      WorkflowEffectRead,
			Description: "Summarize COVID stats into a brief",
			Inputs:      map[string]string{"stats": "CovidStats"},
			Outputs:     map[string]string{"brief": "HealthBrief"},
			InputSchema: map[string]any{"type": "object"},
		},
	} {
		if _, err := db.RegisterWorkflowTool(ctx, tool); err != nil {
			t.Fatalf("register %s: %v", tool.Name, err)
		}
	}

	// Verify DataType edges exist in the vertical graph via Cypher.
	cypherResp, err := db.GraphRAGTools().GraphCypherQuery(ctx, CypherQueryRequest{
		Query: `MATCH (a:Capability)-[:PRODUCES_OUTPUT]->(dt:DataType)<-[:REQUIRES_INPUT]-(b:Capability) RETURN a.name, dt.name, b.name`,
	})
	if err != nil {
		t.Fatalf("cypher query: %v", err)
	}
	if len(cypherResp.Rows) != 2 {
		t.Fatalf("expected 2 DataType dependency links, got %d (%+v)", len(cypherResp.Rows), cypherResp.Rows)
	}

	// Plan chain to target_tool = "get_covid_stats" given ["CountryName"].
	plan, err := db.PlanCapabilityChain(ctx, CapabilityPlanChainRequest{
		TargetTool:     "get_covid_stats",
		AvailableTypes: []string{"CountryName"},
	})
	if err != nil {
		t.Fatalf("plan chain: %v", err)
	}
	if !plan.Found || len(plan.Steps) != 2 {
		t.Fatalf("expected 2-step chain, got found=%v steps=%+v", plan.Found, plan.Steps)
	}
	if plan.Steps[0].Tool != "get_country_details" || plan.Steps[0].Bindings["country_name"] != "input:CountryName" {
		t.Fatalf("unexpected step 0: %+v", plan.Steps[0])
	}
	if plan.Steps[1].Tool != "get_covid_stats" || plan.Steps[1].Bindings["location"] != "get_country_details.short_name" {
		t.Fatalf("unexpected step 1: %+v", plan.Steps[1])
	}

	// Plan chain to target_type = "HealthBrief" given ["CountryName"] (3 steps).
	plan3, err := db.PlanCapabilityChain(ctx, CapabilityPlanChainRequest{
		TargetType:     "HealthBrief",
		AvailableTypes: []string{"CountryName"},
	})
	if err != nil {
		t.Fatalf("plan 3-step chain: %v", err)
	}
	if !plan3.Found || len(plan3.Steps) != 3 {
		t.Fatalf("expected 3-step chain, got found=%v steps=%+v", plan3.Found, plan3.Steps)
	}
	if plan3.Steps[2].Tool != "format_health_brief" || plan3.Steps[2].Bindings["stats"] != "get_covid_stats.stats" {
		t.Fatalf("unexpected step 2: %+v", plan3.Steps[2])
	}

	// Unsatisfiable chain reports missing types.
	miss, err := db.PlanCapabilityChain(ctx, CapabilityPlanChainRequest{
		TargetTool:     "get_covid_stats",
		AvailableTypes: []string{},
	})
	if err != nil {
		t.Fatalf("plan missing chain: %v", err)
	}
	if miss.Found || len(miss.MissingTypes) != 1 || miss.MissingTypes[0] != "ISO_3166_1_alpha_2" {
		t.Fatalf("expected missing ISO_3166_1_alpha_2, got %+v", miss)
	}
}

func TestCapabilityTrustScoreClusterAndCOLT(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "trust_colt.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Register two tools in the same cluster ("price_lookup") plus a partner ("convert_currency").
	for _, tool := range []WorkflowTool{
		{
			Name:        "price_primary",
			Kind:        WorkflowToolAPI,
			Effect:      WorkflowEffectRead,
			Cluster:     "price_lookup",
			DataTrust:   WorkflowDataUntrusted,
			Outputs:     map[string]string{"amount_usd": "MoneyUSD"},
			InputSchema: map[string]any{"type": "object"},
		},
		{
			Name:        "price_backup",
			Kind:        WorkflowToolAPI,
			Effect:      WorkflowEffectRead,
			Cluster:     "price_lookup",
			DataTrust:   WorkflowDataTrusted,
			Outputs:     map[string]string{"amount_usd": "MoneyUSD"},
			InputSchema: map[string]any{"type": "object"},
		},
		{
			Name:        "convert_currency",
			Kind:        WorkflowToolAPI,
			Effect:      WorkflowEffectRead,
			Cluster:     "fx",
			Inputs:      map[string]string{"amount": "MoneyUSD"},
			Outputs:     map[string]string{"amount_cny": "MoneyCNY"},
			InputSchema: map[string]any{"type": "object"},
		},
	} {
		if _, err := db.RegisterWorkflowTool(ctx, tool); err != nil {
			t.Fatalf("register %s: %v", tool.Name, err)
		}
	}

	// Save a simple execution workflow using all three tools.
	if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{
		ID: "quote_flow",
		Nodes: []WorkflowNode{
			{
				ID:    "run_quote",
				Kind:  WorkflowExecution,
				Tools: []string{"price_primary", "price_backup", "convert_currency"},
			},
		},
	}); err != nil {
		t.Fatalf("save workflow: %v", err)
	}

	// Simulate 3 workflow instances:
	// - price_primary fails twice and succeeds once (low trust)
	// - price_backup succeeds 3 times (high trust)
	// - convert_currency succeeds 3 times alongside price_backup (COLT co-use = 3)
	for i := 0; i < 3; i++ {
		inst, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "quote_flow"})
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		claimed, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w", Max: 1})
		if err != nil || len(claimed.Claims) != 1 {
			t.Fatalf("claim %d: %v (%d)", i, err, len(claimed.Claims))
		}
		lease := claimed.Claims[0].Lease

		// price_primary: fails on i=0,1; succeeds on i=2
		c1, err := db.StartWorkflowToolCall(ctx, WorkflowToolCallStart{
			InstanceID: inst.ID, NodeID: "run_quote", Lease: lease, Tool: "price_primary", Args: map[string]any{},
		})
		if err != nil {
			t.Fatalf("start c1: %v", err)
		}
		end1 := WorkflowToolCallEnd{InstanceID: inst.ID, NodeID: "run_quote", Lease: lease, CallID: c1.CallID, DurationMS: 120}
		if i < 2 {
			end1.Error = "upstream 503"
		} else {
			end1.Result = map[string]any{"amount_usd": 100}
		}
		if err := db.EndWorkflowToolCall(ctx, end1); err != nil {
			t.Fatalf("end c1: %v", err)
		}

		// price_backup: always succeeds
		c2, err := db.StartWorkflowToolCall(ctx, WorkflowToolCallStart{
			InstanceID: inst.ID, NodeID: "run_quote", Lease: lease, Tool: "price_backup", Args: map[string]any{},
		})
		if err != nil {
			t.Fatalf("start c2: %v", err)
		}
		if err := db.EndWorkflowToolCall(ctx, WorkflowToolCallEnd{
			InstanceID: inst.ID, NodeID: "run_quote", Lease: lease, CallID: c2.CallID, Result: map[string]any{"amount_usd": 100}, DurationMS: 40,
		}); err != nil {
			t.Fatalf("end c2: %v", err)
		}

		// convert_currency: always succeeds
		c3, err := db.StartWorkflowToolCall(ctx, WorkflowToolCallStart{
			InstanceID: inst.ID, NodeID: "run_quote", Lease: lease, Tool: "convert_currency", Args: map[string]any{},
		})
		if err != nil {
			t.Fatalf("start c3: %v", err)
		}
		if err := db.EndWorkflowToolCall(ctx, WorkflowToolCallEnd{
			InstanceID: inst.ID, NodeID: "run_quote", Lease: lease, CallID: c3.CallID, Result: map[string]any{"amount_cny": 720}, DurationMS: 25,
		}); err != nil {
			t.Fatalf("end c3: %v", err)
		}
	}

	// Discover cluster="price_lookup": price_backup must rank above price_primary by trust_score.
	disc, err := db.DiscoverCapabilities(ctx, CapabilityDiscoverRequest{
		Cluster:              "price_lookup",
		IncludeCollaborators: true,
	})
	if err != nil {
		t.Fatalf("discover cluster: %v", err)
	}
	if len(disc.Capabilities) != 2 {
		t.Fatalf("expected 2 cluster capabilities, got %d", len(disc.Capabilities))
	}
	if disc.Capabilities[0].Name != "price_backup" || disc.Capabilities[1].Name != "price_primary" {
		t.Fatalf("expected trust ranking [price_backup, price_primary], got %+v", disc.Capabilities)
	}
	if disc.Capabilities[0].TrustScore <= 0.6 || disc.Capabilities[1].TrustScore >= 0.5 {
		t.Fatalf("unexpected trust scores: backup=%.4f primary=%.4f", disc.Capabilities[0].TrustScore, disc.Capabilities[1].TrustScore)
	}
	if disc.Capabilities[0].UsageCount != 3 || disc.Capabilities[0].SuccessCount != 3 || disc.Capabilities[0].AvgLatencyMS != 40 {
		t.Fatalf("unexpected backup telemetry: %+v", disc.Capabilities[0])
	}
	// Collaborators should include convert_currency!
	foundFX := false
	for _, col := range disc.Collaborators {
		if col.Name == "convert_currency" {
			foundFX = true
		}
	}
	if !foundFX {
		t.Fatalf("expected convert_currency in COLT collaborators, got %+v", disc.Collaborators)
	}

	// MinTrust=0.6 should exclude flaky price_primary.
	trustedOnly, err := db.DiscoverCapabilities(ctx, CapabilityDiscoverRequest{
		Cluster:  "price_lookup",
		MinTrust: 0.6,
	})
	if err != nil {
		t.Fatalf("discover min_trust: %v", err)
	}
	if len(trustedOnly.Capabilities) != 1 || trustedOnly.Capabilities[0].Name != "price_backup" {
		t.Fatalf("expected only price_backup above min_trust 0.6, got %+v", trustedOnly.Capabilities)
	}

	// SuggestCompositeCapabilities should surface (convert_currency, price_backup) with shared MoneyUSD type.
	comp, err := db.SuggestCompositeCapabilities(ctx, CapabilitySuggestCompositesRequest{MinCount: 2})
	if err != nil {
		t.Fatalf("suggest composites: %v", err)
	}
	if len(comp.Suggestions) == 0 {
		t.Fatalf("expected composite suggestions, got none")
	}
	foundShared := false
	for _, s := range comp.Suggestions {
		if s.CoUseCount >= 3 && len(s.SharedTypes) > 0 && s.SharedTypes[0] == "MoneyUSD" {
			foundShared = true
		}
	}
	if !foundShared {
		t.Fatalf("expected composite suggestion with co_use>=3 and shared MoneyUSD, got %+v", comp.Suggestions)
	}

	// Verify toolbox dispatch for both new read tools.
	raw, err := db.GraphRAGTools().Call(ctx, "capability_suggest_composites", json.RawMessage(`{"min_count":2}`))
	if err != nil || raw == nil {
		t.Fatalf("toolbox capability_suggest_composites: %v", err)
	}
}
