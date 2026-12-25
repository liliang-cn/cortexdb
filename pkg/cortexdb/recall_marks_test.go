package cortexdb

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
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
	if after.Knowledge[0].Rank != 1 || after.Knowledge[1].Rank != 2 {
		t.Errorf("ranks after mark reorder = [%d, %d], want [1, 2]", after.Knowledge[0].Rank, after.Knowledge[1].Rank)
	}
	firstText := map[string]string{
		"k0": "Release notes list every change.",
		"k1": "Release notes are written on Friday, before the release goes out.",
	}
	promoted := after.Knowledge[0].KnowledgeID
	posPromoted := strings.Index(after.ContextPack.Text, firstText[promoted])
	posDemoted := strings.Index(after.ContextPack.Text, firstText[top])
	if posPromoted < 0 || posDemoted < 0 || posPromoted >= posDemoted {
		t.Errorf("ContextPack.Text did not reflect mark reordering (promoted=%d demoted=%d):\n%s", posPromoted, posDemoted, after.ContextPack.Text)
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

func TestMarksRespectCallerScopeIsolation(t *testing.T) {
	ctx := context.Background()
	db := openBrain(t, t.TempDir()+"/brain.db", WithRecallLog(RecallLogOptions{}))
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
	confined := func(key string) context.Context {
		return WithCallerScope(WithWriter(ctx, key), CallerScope{
			Key:       key,
			Memory:    func(MemoryBucket) bool { return true },
			Knowledge: func(string) bool { return true },
		})
	}
	alice := confined("alice")
	bob := confined("bob")
	namelessConfined := WithCallerScope(ctx, CallerScope{
		Key:       "",
		Memory:    func(MemoryBucket) bool { return true },
		Knowledge: func(string) bool { return true },
	})
	operator := WithWriter(ctx, "operator")

	const query = "staging database backup"
	_, baseline := recalledIDs(t, db, ctx, query)
	if len(baseline) != 4 {
		t.Fatalf("baseline = %v", baseline)
	}

	// Confined alice marks the top hit as noise: only alice's rankings move;
	// bob, unconfined operator, and unkeyed callers are unaffected.
	aliceRecall, aliceBefore := recalledIDs(t, db, alice, query)
	if _, err := db.RecallFeedback(alice, RecallFeedbackRequest{RecallID: aliceRecall, RecordID: aliceBefore[0], Verdict: RecallVerdictNoise}); err != nil {
		t.Fatal(err)
	}
	_, aliceAfter := recalledIDs(t, db, alice, query)
	if aliceAfter[0] == aliceBefore[0] {
		t.Fatalf("alice's own noise mark did not move %s: %v", aliceBefore[0], aliceAfter)
	}
	for name, otherCtx := range map[string]context.Context{
		"bob":      bob,
		"unkeyed":  ctx,
		"operator": operator,
	} {
		if _, got := recalledIDs(t, db, otherCtx, query); !slices.Equal(got, baseline) {
			t.Errorf("alice's confined mark polluted %s: got %v, want %v", name, got, baseline)
		}
	}

	// Unkeyed caller marks the top hit as noise: moves for unkeyed, but a
	// confined caller with an empty Key must never match key_id = ''.
	unkeyedRecall, unkeyedBefore := recalledIDs(t, db, ctx, query)
	if _, err := db.RecallFeedback(ctx, RecallFeedbackRequest{RecallID: unkeyedRecall, RecordID: unkeyedBefore[0], Verdict: RecallVerdictNoise}); err != nil {
		t.Fatal(err)
	}
	_, unkeyedAfter := recalledIDs(t, db, ctx, query)
	if unkeyedAfter[0] == unkeyedBefore[0] {
		t.Fatalf("unkeyed noise mark did not move %s: %v", unkeyedBefore[0], unkeyedAfter)
	}
	if shifts := db.markShifts(namelessConfined, explainMemory, query, baseline); len(shifts) != 0 {
		t.Errorf("confined caller with empty Key matched feedback: %v", shifts)
	}
	if _, got := recalledIDs(t, db, operator, query); !slices.Equal(got, baseline) {
		t.Errorf("unkeyed mark polluted operator: got %v, want %v", got, baseline)
	}
}

func TestMarkShiftsBatchesLargeIDLists(t *testing.T) {
	ctx := context.Background()
	db := openBrain(t, t.TempDir()+"/brain.db", WithRecallLog(RecallLogOptions{}))
	if err := db.ensureRecallLog(ctx); err != nil {
		t.Fatal(err)
	}
	const target = "m-1100"
	if _, err := db.exec(ctx, `INSERT INTO recall_feedback (recall_id, record_id, kind, verdict, note, key_id, query, plan, ts_ms)
		VALUES (?, ?, ?, ?, '', '', ?, '', ?)`,
		"r1", target, explainMemory, RecallVerdictUseful, "staging database backup", time.Now().UTC().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 1200)
	for i := range ids {
		ids[i] = fmt.Sprintf("m-%04d", i)
	}
	shifts := db.markShifts(ctx, explainMemory, "staging database backup", ids)
	if shifts[target] <= 0 {
		t.Fatalf("batched markShifts missed %s: %v", target, shifts)
	}
}

func TestMarkShiftsIgnoreStaleFeedbackAfterDocumentEdit(t *testing.T) {
	ctx := context.Background()
	db := openBrain(t, t.TempDir()+"/brain.db", WithRecallLog(RecallLogOptions{}))
	for i, text := range []string{"Release notes list every change.", "Release notes are written on Friday, before the release goes out."} {
		if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: fmt.Sprint("k", i), Content: text}); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{Query: "release notes", DisableMemory: true})
	if err != nil || len(resp.Knowledge) != 2 {
		t.Fatalf("%v: %d hits", err, len(resp.Knowledge))
	}
	top := resp.Knowledge[0].KnowledgeID
	log, err := db.ListRecalls(ctx, RecallLogListRequest{Limit: 1})
	if err != nil || len(log.Recalls) == 0 {
		t.Fatalf("list recalls: %v", err)
	}
	if _, err := db.RecallFeedback(ctx, RecallFeedbackRequest{RecallID: log.Recalls[0].ID, RecordID: top, Verdict: RecallVerdictNoise}); err != nil {
		t.Fatal(err)
	}
	// Backdate the feedback so it predates the document's updated_at.
	olderMs := time.Now().UTC().Add(-10 * time.Second).UnixMilli()
	if _, err := db.exec(ctx, `UPDATE recall_feedback SET ts_ms = ? WHERE record_id = ?`, olderMs, top); err != nil {
		t.Fatal(err)
	}
	if shifts := db.markShifts(ctx, explainKnowledge, "release notes", []string{"k0", "k1"}); len(shifts) != 0 {
		t.Fatalf("stale feedback older than document updated_at still applied: %v", shifts)
	}
}
