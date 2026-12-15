package cortexdb

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestRecallLogAndGraphHistoryAndConflictsCoverage(t *testing.T) {
	t.Setenv("CORTEXDB_RECALL_LOG", "1")
	t.Setenv("CORTEXDB_RECALL_LOG_DAYS", "30")

	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "rhc.db")), WithRecallLog(RecallLogOptions{}))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if !db.RecallLogEnabled() {
		t.Fatalf("expected RecallLogEnabled=true")
	}

	// Seed memories & temporal facts.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "m-1",
		Role:     "fact",
		Content:  "Alice works at Acme Corp in Berlin.",
		Entities: []ToolEntityInput{
			{Name: "Alice", Type: "person"},
			{Name: "Acme Corp", Type: "organization"},
		},
		Relations: []ToolRelationInput{
			{From: "Alice", To: "Acme Corp", Type: "works_at", ValidFrom: "2023-01-01T00:00:00Z", ValidTo: "2024-12-31T00:00:00Z"},
		},
	}); err != nil {
		t.Fatalf("SaveMemory m-1: %v", err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "m-2",
		Role:     "fact",
		Content:  "Alice works at Beta Labs in Munich.",
		Entities: []ToolEntityInput{
			{Name: "Alice", Type: "person"},
			{Name: "Beta Labs", Type: "organization"},
		},
		Relations: []ToolRelationInput{
			{From: "Alice", To: "Beta Labs", Type: "works_at", ValidFrom: "2025-01-01T00:00:00Z"},
		},
	}); err != nil {
		t.Fatalf("SaveMemory m-2: %v", err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "m-never",
		Role:     "note",
		Content:  "Completely unrelated gardening tip about tomatoes.",
	}); err != nil {
		t.Fatalf("SaveMemory m-never: %v", err)
	}

	// 1. Trigger recall log writes + ListRecalls + GetRecall + RecallStats + RecallFeedback + ExportRecallFeedback.
	if _, err := db.GraphRAGTools().KnowledgeMemoryRecall(ctx, KnowledgeMemoryRecallRequest{Query: "Where does Alice work?"}); err != nil {
		t.Fatalf("KnowledgeMemoryRecall: %v", err)
	}
	listResp, err := db.ListRecalls(ctx, RecallLogListRequest{Limit: 10})
	if err != nil || len(listResp.Recalls) == 0 {
		t.Fatalf("ListRecalls: err=%v len=%d", err, len(listResp.Recalls))
	}
	firstID := listResp.Recalls[0].ID
	if entry, err := db.GetRecall(ctx, RecallLogGetRequest{RecallID: firstID}); err != nil || entry.ID != firstID {
		t.Fatalf("GetRecall: err=%v entry=%+v", err, entry)
	}
	if _, err := db.RecallFeedback(ctx, RecallFeedbackRequest{
		RecallID: firstID,
		RecordID: "m-1",
		Verdict:  "useful",
		Note:     "returned both employment periods",
	}); err != nil {
		t.Fatalf("RecallFeedback: %v", err)
	}
	if stats, err := db.RecallStats(ctx, RecallStatsRequest{Limit: 5}); err != nil || stats == nil {
		t.Fatalf("RecallStats: err=%v stats=%+v", err, stats)
	}
	if statsOne, err := db.RecallStats(ctx, RecallStatsRequest{RecordID: "m-1"}); err != nil || statsOne == nil {
		t.Fatalf("RecallStats single: err=%v", err)
	}
	if exp, err := db.ExportRecallFeedback(ctx, RecallFeedbackExportRequest{}); err != nil || exp == nil {
		t.Fatalf("ExportRecallFeedback: err=%v", err)
	}

	// 2. GraphHistory with entity resolution, relation filter, and time window.
	if hist, err := db.GraphHistory(ctx, GraphHistoryRequest{Entity: "Alice", Relation: "works_at"}); err != nil || hist == nil {
		t.Fatalf("GraphHistory: err=%v", err)
	}
	fromT := time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC)
	toT := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	if _, err := db.GraphHistory(ctx, GraphHistoryRequest{
		Entity: "Alice",
		From:   fromT,
		To:     toT,
	}); err != nil {
		t.Fatalf("GraphHistory bounded: %v", err)
	}

	// 3. ScanMemoryConflicts with single-valued relation + ResolveMemoryConflict.
	scanResp, err := db.ScanMemoryConflicts(ctx, MemoryConflictsScanRequest{
		SingleValued: []string{"works_at"},
		Limit:        10,
	})
	if err != nil || scanResp == nil {
		t.Fatalf("ScanMemoryConflicts: err=%v", err)
	}
	_, _ = db.ResolveMemoryConflict(ctx, MemoryConflictResolveRequest{
		OldMemoryID: "m-1",
		NewMemoryID: "m-2",
		Decision:    "accept",
		Action:      "keep_new",
	})
}
