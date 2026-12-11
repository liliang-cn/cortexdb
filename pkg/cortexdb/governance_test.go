package cortexdb

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

func TestSubgraphRBACComplianceAuditPrivacyErasureAndRetention(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "governance.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// 1. Subgraph RBAC & Property Masking with Security Transparency.
	_ = db.Graph().UpsertNode(ctx, &graph.GraphNode{
		ID: "svc:checkout", NodeType: "Service", Content: "checkout-service",
		Properties: map[string]any{"name": "checkout-service", "status": "healthy", "cost_per_hour": 420.5},
	})
	_ = db.Graph().UpsertNode(ctx, &graph.GraphNode{
		ID: "sec:vault", NodeType: "Secret", Content: "prod-vault-key",
		Properties: map[string]any{"name": "prod-vault-key"},
	})
	_ = db.Graph().UpsertEdge(ctx, &graph.GraphEdge{
		ID: "e_sec", FromNodeID: "svc:checkout", ToNodeID: "sec:vault", EdgeType: "READS_SECRET", Weight: 1,
	})

	pol := &SubgraphPolicy{
		DenyNodeTypes:      []string{"Secret"},
		DenyReadProperties: map[string][]string{"Service": {"cost_per_hour"}},
	}
	pCtx := WithSubgraphPolicy(ctx, pol)
	// walkAdmit hides Secret nodes completely during traversal.
	nbrs, err := db.walkNeighbors(pCtx, "svc:checkout", graph.TraversalOptions{MaxDepth: 2, Direction: "both"})
	if err != nil {
		t.Fatalf("walkNeighbors under policy: %v", err)
	}
	if len(nbrs) != 0 {
		t.Fatalf("expected Secret node invisible under SubgraphPolicy, got %+v", nbrs)
	}
	// SanitizeGraphNodes strips cost_per_hour while retaining name & status.
	svcNode, _ := db.Graph().GetNode(ctx, "svc:checkout")
	sanitized := SanitizeGraphNodes(pCtx, []*graph.GraphNode{svcNode})
	if len(sanitized) != 1 || sanitized[0].Properties["status"] != "healthy" {
		t.Fatalf("unexpected sanitized node: %+v", sanitized)
	}
	if _, leaked := sanitized[0].Properties["cost_per_hour"]; leaked {
		t.Fatalf("expected cost_per_hour stripped by DenyReadProperties")
	}

	// 2. Execution Graph Compliance Metadata & Audit Query.
	run, err := db.StartRun(ctx, RunStart{Task: "deploy audit", Agent: "sre-agent"})
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	if _, err := db.RecordStep(ctx, StepStart{RunID: run.ID, Kind: StepKindLLMCall, Name: "approve_change"}, StepEnd{
		Status:  ExecutionDone,
		ModelID: "deepseek-flash",
		Tokens:  800,
		CostUSD: 0.0002,
		Governance: &StepGovernance{
			AccessRole:          "sre_oncall",
			DataSources:         []string{"metrics", "customer_tickets"},
			PIIAccessed:         true,
			HumanReviewRequired: true,
			RetentionPolicy:     "soc2_7yr",
		},
	}); err != nil {
		t.Fatalf("record step: %v", err)
	}
	piiTrue := true
	audit, err := db.AuditExecutionGovernance(ctx, ExecutionAuditRequest{
		AccessRole:  "sre_oncall",
		PIIAccessed: &piiTrue,
	})
	if err != nil || audit.Count != 1 || !audit.Records[0].HumanReviewRequired || audit.Records[0].RetentionPolicy != "soc2_7yr" {
		t.Fatalf("unexpected execution audit: err=%v audit=%+v", err, audit)
	}

	// 3. PII Pseudonymization (soft mask + hard erasure across live & history).
	pseudo, err := db.PseudonymizeSubject(ctx, PseudonymizeRequest{
		SubjectKey: "alice@example.com",
		PII:        map[string]any{"name": "Alice Smith", "email": "alice@example.com"},
	})
	if err != nil || pseudo.UUID == "" {
		t.Fatalf("pseudonymize: err=%v resp=%+v", err, pseudo)
	}
	_ = db.Graph().UpsertNode(ctx, &graph.GraphNode{ID: pseudo.UUID, NodeType: "Customer", Content: pseudo.UUID})

	soft, err := db.EraseSubject(ctx, EraseSubjectRequest{UUID: pseudo.UUID, Mode: "soft"})
	if err != nil || !soft.IdentityMasked {
		t.Fatalf("soft erase: err=%v resp=%+v", err, soft)
	}
	// Graph node still exists anonymously after soft erase.
	if n, err := db.Graph().GetNode(ctx, pseudo.UUID); err != nil || n == nil {
		t.Fatalf("expected anonymous graph node preserved on soft erase")
	}
	// Hard erase scrubs live graph node too.
	hard, err := db.EraseSubject(ctx, EraseSubjectRequest{UUID: pseudo.UUID, Mode: "hard"})
	if err != nil || hard.NodesDeleted == 0 {
		t.Fatalf("hard erase: err=%v resp=%+v", err, hard)
	}
	if n, err := db.Graph().GetNode(ctx, pseudo.UUID); err == nil && n != nil {
		t.Fatalf("expected graph node deleted on hard erase")
	}

	// 4. Differentiated Per-Type Graph Retention preserving high-degree hubs.
	oldTS := time.Now().UTC().Add(-60 * 24 * time.Hour).Format(time.RFC3339)
	_ = db.Graph().UpsertNode(ctx, &graph.GraphNode{ID: "snap:leaf", NodeType: "Snapshot", Content: "old leaf", Properties: map[string]any{"created_at": oldTS}})
	_ = db.Graph().UpsertNode(ctx, &graph.GraphNode{ID: "snap:hub", NodeType: "Snapshot", Content: "old hub", Properties: map[string]any{"created_at": oldTS}})
	// Backdate created_at directly in graph_nodes so CreatedAt reflects 60 days old.
	_, _ = db.exec(ctx, `UPDATE graph_nodes SET created_at = ? WHERE id IN ('snap:leaf', 'snap:hub')`, oldTS)
	for i := 0; i < 4; i++ {
		nbrID := "anchor:" + string(rune('a'+i))
		_ = db.Graph().UpsertNode(ctx, &graph.GraphNode{ID: nbrID, NodeType: "Service", Content: nbrID})
		_ = db.Graph().UpsertEdge(ctx, &graph.GraphEdge{ID: "ehub:" + nbrID, FromNodeID: "snap:hub", ToNodeID: nbrID, EdgeType: "OBSERVED", Weight: 1})
	}
	ret, err := db.ApplyGraphRetention(ctx, GraphRetentionRequest{
		Rules: []GraphRetentionRule{
			{NodeType: "Snapshot", MaxAgeDays: 30, ExemptMinDegree: 3, Action: "purge"},
		},
	})
	if err != nil || ret.AffectedCount != 1 || ret.HubsPreserved != 1 || ret.AffectedIDs[0] != "snap:leaf" {
		t.Fatalf("unexpected retention result: err=%v ret=%+v", err, ret)
	}
}
