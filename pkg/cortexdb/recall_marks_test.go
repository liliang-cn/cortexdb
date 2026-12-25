package cortexdb

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

func recalledIDs(t *testing.T, db *DB, ctx context.Context, query string) (id string, memories []string) {
	t.Helper()
	resp, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{Query: query, TopKMemories: 5, DisableKnowledge: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range resp.Memories {
		memories = append(memories, m.Memory.ID)
	}
	log, err := db.ListRecalls(ctx, RecallLogListRequest{Limit: 1})
	if err != nil || len(log.Recalls) == 0 {
		t.Fatalf("recall log: %v", err)
	}
	return log.Recalls[0].ID, memories
}

func TestAMarkMovesTheRecordWhenTheQuestionComesBack(t *testing.T) {
	for _, brain := range changeBrains(t, WithRecallLog(RecallLogOptions{})) {
		t.Run(brain.name, func(t *testing.T) {
			db, ctx := brain.db, context.Background()
			for i, text := range []string{
				"The staging database backup runs at three in the morning.",
				"The staging database backup is kept for thirty days.",
				"The staging database backup goes to the second region.",
				"The staging database backup is encrypted with the team key.",
			} {
				if _, err := db.SaveMemory(ctx, MemorySaveRequest{MemoryID: fmt.Sprint("m", i), Scope: MemoryScopeGlobal, Content: text}); err != nil {
					t.Fatal(err)
				}
			}
			const query = "staging database backup"
			recall, before := recalledIDs(t, db, ctx, query)
			if len(before) != 4 {
				t.Fatalf("recalled %v", before)
			}
			mark := func(id, verdict string) {
				t.Helper()
				if _, err := db.RecallFeedback(ctx, RecallFeedbackRequest{RecallID: recall, RecordID: id, Verdict: verdict}); err != nil {
					t.Fatal(err)
				}
			}
			first, last := before[0], before[3]
			mark(first, RecallVerdictNoise)
			_, after := recalledIDs(t, db, ctx, query)
			if slices.Index(after, first) != 2 || len(after) != 4 {
				t.Errorf("noise at the top: %v became %v", before, after)
			}
			mark(first, RecallVerdictClear)
			if _, after := recalledIDs(t, db, ctx, query); !slices.Equal(after, before) {
				t.Errorf("a cleared mark still counts: %v became %v", before, after)
			}
			mark(last, RecallVerdictUseful)
			if _, after := recalledIDs(t, db, ctx, query); slices.Index(after, last) != 1 {
				t.Errorf("useful at the end: %v became %v", before, after)
			}
			// About something else, one mark moves nothing.
			_, plain := recalledIDs(t, db, ctx, "encrypted region thirty morning")
			mark(last, RecallVerdictClear)
			if _, without := recalledIDs(t, db, ctx, "encrypted region thirty morning"); !slices.Equal(plain, without) {
				t.Errorf("for another question the mark made %v of %v", plain, without)
			}
		})
	}
}

func TestMarksMoveKnowledgeAndItsChunksTogether(t *testing.T) {
	ctx := context.Background()
	db := openBrain(t, t.TempDir()+"/brain.db", WithRecallLog(RecallLogOptions{}))
	for i, text := range []string{"Release notes list every change.", "Release notes are written on Friday, before the release goes out."} {
		if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: fmt.Sprint("k", i), Content: text}); err != nil {
			t.Fatal(err)
		}
	}
	recall := func() *KnowledgeMemoryRecallResponse {
		t.Helper()
		resp, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{Query: "release notes", DisableMemory: true})
		if err != nil || len(resp.Knowledge) != 2 {
			t.Fatalf("%v: %d hits", err, len(resp.Knowledge))
		}
		return resp
	}
	top := recall().Knowledge[0].KnowledgeID
	log, err := db.ListRecalls(ctx, RecallLogListRequest{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecallFeedback(ctx, RecallFeedbackRequest{RecallID: log.Recalls[0].ID, RecordID: top, Verdict: RecallVerdictNoise}); err != nil {
		t.Fatal(err)
	}
	after := recall()
	if after.Knowledge[1].KnowledgeID != top || after.Chunks[len(after.Chunks)-1].DocumentID != top {
		t.Errorf("%s was marked noise and is still ahead", top)
	}
}

func TestSeveralMarksCountForAnyQuestionAndStayBounded(t *testing.T) {
	ids := []string{"a", "b", "c", "d", "e", "f"}
	if got := movedByMarks(ids, map[string]float64{"a": -1.27}); !slices.Equal(got, []int{1, 0, 2, 3, 4, 5}) {
		t.Errorf("one place down: %v", got)
	}
	if got := movedByMarks(ids, map[string]float64{"a": -0.45}); got != nil {
		t.Errorf("less than a place moved something: %v", got)
	}
	if got := movedByMarks(ids, map[string]float64{"f": markMaxShift}); slices.Index(got, 5) != 3 {
		t.Errorf("up by the most: %v", got)
	}
}
