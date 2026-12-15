package cortexdb

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/observability"
)

func TestStripQueryTemplateLabels(t *testing.T) {
	in := "commit to main with chore message\n\nProject: linstor-gui\nContext: Existing changelog format is fine.\nEmber: mobile push service"
	got := stripQueryTemplateLabels(in)
	want := "commit to main with chore message\n\nlinstor-gui\nExisting changelog format is fine.\nEmber: mobile push service"
	if got != want {
		t.Fatalf("stripQueryTemplateLabels =\n%q\nwant\n%q", got, want)
	}

	plain := "who owns Beacon?"
	if stripQueryTemplateLabels(plain) != plain {
		t.Fatalf("plain query modified: %q", stripQueryTemplateLabels(plain))
	}
}

func TestRecallProjectScopeMultiProjectTags(t *testing.T) {
	ctx := withRecallProject(context.Background(), "CortexDB", "check recall hook dedup")
	ps := recallProjectOf(ctx)
	if ps.isOtherProject("") {
		t.Fatal("empty project tag should not be treated as other project")
	}
	if ps.isOtherProject("cortexdb") || ps.isOtherProject("CortexDB,agent-go") {
		t.Fatal("matching project in comma-separated list should not be treated as other project")
	}
	if !ps.isOtherProject("superai-desktop,agent-go") {
		t.Fatal("unrelated comma-separated projects should be treated as other project")
	}
	ctxExplicit := withRecallProject(context.Background(), "CortexDB", "how does agent-go handle tasks?")
	if recallProjectOf(ctxExplicit).isOtherProject("superai-desktop,agent-go") {
		t.Fatal("explicitly mentioned project in comma-separated list should not be penalized")
	}
}

func TestRecallTemplateContextLabelDoesNotSeedGraphWalk(t *testing.T) {
	ctx := context.Background()
	embedder := newKeywordEmbedder("commit", "main", "chore", "changelog", "mr", "workflow", "smb", "intranet")
	cfg := DefaultConfig(filepath.Join(t.TempDir(), "template_seed.db"))
	cfg.Dimensions = embedder.Dim()
	db, err := Open(cfg, WithEmbedder(embedder), WithRecallLog(RecallLogOptions{}))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Seed linstor-gui memories that match the user's actual commit/changelog query.
	for _, m := range []MemorySaveRequest{
		{
			MemoryID: "gui-changelog-1", Scope: MemoryScopeGlobal,
			Content:  "linstor-gui commit changelog format uses Unreleased on main branch.",
			Metadata: map[string]any{"project": "linstor-gui"},
			Entities: []ToolEntityInput{{Name: "CHANGELOG"}, {Name: "linstor-gui", Type: "project"}},
		},
		{
			MemoryID: "gui-commit-2", Scope: MemoryScopeGlobal,
			Content:  "linstor-gui chore commit messages on main follow conventional commits.",
			Metadata: map[string]any{"project": "linstor-gui"},
			Entities: []ToolEntityInput{{Name: "linstor-gui", Type: "project"}},
		},
		{
			MemoryID: "gui-mr-3", Scope: MemoryScopeGlobal,
			Content:  "linstor-gui mr workflow commit checks changelog before main merge.",
			Metadata: map[string]any{"project": "linstor-gui"},
			Entities: []ToolEntityInput{{Name: "linstor-gui", Type: "project"}},
		},
		// Unrelated harness-rs memory mentioning a "CONTEXT" entity (like Context.metadata).
		{
			MemoryID: "harness-rs-direction", Scope: MemoryScopeGlobal,
			Content:  "harness-rs SMB intranet single-machine deployment uses Context metadata.",
			Metadata: map[string]any{"project": "harness-rs"},
			Entities: []ToolEntityInput{{Name: "CONTEXT"}, {Name: "harness-rs", Type: "project"}},
		},
	} {
		if _, err := db.SaveMemory(ctx, m); err != nil {
			t.Fatalf("save %s: %v", m.MemoryID, err)
		}
	}

	// Simulate an observability call whose client defaulted to a wrong cwd ("cortexdb")
	// while the recall request explicitly passes Project: "linstor-gui".
	callCtx, call := observability.WithCall(ctx, "")
	call.SetClient(observability.ClientInfo{Host: "mac", Project: "cortexdb"})

	query := "commit to main branch using chore commit message\n\nProject: linstor-gui\nContext: changelog format is fine"
	resp, err := db.KnowledgeMemory().Recall(callCtx, KnowledgeMemoryRecallRequest{
		Query:         query,
		Project:       "linstor-gui",
		EntityNames:   []string{"linstor-gui"},
		Scope:         MemoryScopeGlobal,
		TopKMemories:  3,
		TopKKnowledge: 3,
		Explain:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range resp.Memories {
		if h.Memory.ID == "harness-rs-direction" {
			t.Fatalf("cross-project harness-rs memory leaked via Context template label: %+v", resp.Memories)
		}
	}
	if resp.Explain != nil && resp.Explain.Memory != nil {
		for _, seed := range resp.Explain.Memory.WalkSeeds {
			if strings.EqualFold(seed.Name, "CONTEXT") || strings.EqualFold(seed.Name, "PROJECT") {
				t.Fatalf("template label polluted walk seeds: %+v", resp.Explain.Memory.WalkSeeds)
			}
		}
	}
	list, err := db.ListRecalls(ctx, RecallLogListRequest{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Recalls) != 1 || list.Recalls[0].Project != "linstor-gui" {
		t.Fatalf("recall log project = %+v, want linstor-gui", list.Recalls)
	}
}

func TestRecallIsolatesCrossProjectPureGraphHopsAndDownweightsCrossProject(t *testing.T) {
	ctx := context.Background()
	embedder := newKeywordEmbedder("commit", "main", "chore", "changelog", "release", "tag", "smb", "intranet")
	cfg := DefaultConfig(filepath.Join(t.TempDir(), "project_iso.db"))
	cfg.Dimensions = embedder.Dim()
	db, err := Open(cfg, WithEmbedder(embedder))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Both projects share a legitimate domain entity "ReleaseBot", so a graph walk
	// from linstor-gui's hit can reach harness-rs in one hop.
	for _, m := range []MemorySaveRequest{
		{
			MemoryID: "gui-commit", Scope: MemoryScopeGlobal,
			Content:  "linstor-gui commit to main with chore message via ReleaseBot.",
			Metadata: map[string]any{"project": "linstor-gui"},
			Entities: []ToolEntityInput{{Name: "ReleaseBot"}, {Name: "linstor-gui", Type: "project"}},
		},
		{
			MemoryID: "global-rule", Scope: MemoryScopeGlobal,
			Content:  "Global commit rule: never add co-author on main commits.",
			Metadata: map[string]any{"type": "rule"},
		},
		{
			MemoryID: "harness-graph-hop", Scope: MemoryScopeGlobal,
			Content:  "harness-rs SMB intranet architecture uses ReleaseBot internally.",
			Metadata: map[string]any{"project": "harness-rs"},
			Entities: []ToolEntityInput{{Name: "ReleaseBot"}, {Name: "harness-rs", Type: "project"}},
		},
	} {
		if _, err := db.SaveMemory(ctx, m); err != nil {
			t.Fatalf("save %s: %v", m.MemoryID, err)
		}
	}

	// Knowledge docs: one in linstor-gui, one vague match in harness-rs, one global.
	for _, k := range []KnowledgeSaveRequest{
		{
			KnowledgeID: "gui-doc", Title: "linstor-gui commit guide",
			Content:  "linstor-gui commit chore changelog main branch release workflow.",
			Metadata: map[string]string{"project": "linstor-gui"},
			Entities: []ToolEntityInput{{Name: "ReleaseBot"}},
		},
		{
			KnowledgeID: "harness-doc-vague", Title: "harness-rs release",
			Content:  "harness-rs SMB intranet single-machine deployment commit tag.",
			Metadata: map[string]string{"project": "harness-rs"},
			Entities: []ToolEntityInput{{Name: "ReleaseBot"}},
		},
	} {
		if _, err := db.SaveKnowledge(ctx, k); err != nil {
			t.Fatalf("save knowledge %s: %v", k.KnowledgeID, err)
		}
	}

	// 1. Query in linstor-gui without mentioning harness-rs: pure graph hop to
	// harness-graph-hop must be blocked, and gui-doc must lead knowledge.
	rec, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
		Query:         "commit chore message on main changelog",
		Project:       "linstor-gui",
		Scope:         MemoryScopeGlobal,
		TopKMemories:  5,
		TopKKnowledge: 5,
		Explain:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range rec.Memories {
		if h.Memory.ID == "harness-graph-hop" {
			t.Fatalf("pure graph hop pulled cross-project memory: %+v", rec.Memories)
		}
	}
	var gotGlobal bool
	for _, h := range rec.Memories {
		if h.Memory.ID == "global-rule" {
			gotGlobal = true
		}
	}
	if !gotGlobal {
		t.Fatalf("untagged global memory should still be recalled: %+v", rec.Memories)
	}
	if len(rec.Knowledge) == 0 || rec.Knowledge[0].KnowledgeID != "gui-doc" {
		t.Fatalf("same-project knowledge should lead, got %+v", rec.Knowledge)
	}
	for _, k := range rec.Knowledge {
		if k.KnowledgeID == "harness-doc-vague" {
			t.Fatalf("vague cross-project knowledge should be dropped below floor after penalty, got %+v", rec.Knowledge)
		}
	}

	// 2. Query from linstor-gui that EXPLICITLY mentions harness-rs: cross-project
	// penalty/isolation must lift so the user can ask about harness-rs from any workspace.
	explicit, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
		Query:         "how does harness-rs SMB intranet release work",
		Project:       "linstor-gui",
		Scope:         MemoryScopeGlobal,
		TopKMemories:  5,
		TopKKnowledge: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	var foundHarnessMem, foundHarnessDoc bool
	for _, h := range explicit.Memories {
		if h.Memory.ID == "harness-graph-hop" {
			foundHarnessMem = true
		}
	}
	for _, k := range explicit.Knowledge {
		if k.KnowledgeID == "harness-doc-vague" {
			foundHarnessDoc = true
		}
	}
	if !foundHarnessMem || !foundHarnessDoc {
		t.Fatalf("explicitly named other project should be recallable (mem=%v doc=%v)", foundHarnessMem, foundHarnessDoc)
	}
}

func TestFuseWalkRankingsCapsPureGraphDiscoveryBelowTop3Vector(t *testing.T) {
	passages := map[string]*pprRankedPassage{
		"vec-1":      {id: "vec-1", firstRank: 1, firstScore: 0.73},
		"vec-2":      {id: "vec-2", firstRank: 2, firstScore: 0.71},
		"vec-3":      {id: "vec-3", firstRank: 3, firstScore: 0.69},
		"vec-4":      {id: "vec-4", firstRank: 4, firstScore: 0.67},
		"graph-only": {id: "graph-only", pprRank: 1, pprMass: 0.9},
	}
	got := fuseWalkRankings(passages)
	order := make([]string, len(got))
	for i, p := range got {
		order[i] = p.id
	}
	want := []string{"vec-1", "vec-2", "vec-3", "graph-only", "vec-4"}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
}
