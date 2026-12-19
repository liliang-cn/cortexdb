package cortexdb

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runReviewGateLexicalLimitCheck(t *testing.T, db *DB) {
	t.Helper()
	save := func(id, text, status string) {
		t.Helper()
		req := MemorySaveRequest{
			Scope:        MemoryScopeUser,
			UserID:       "owner",
			MemoryID:     id,
			Content:      text,
			ReviewStatus: status,
		}
		if status == ReviewAccepted || status == ReviewRejected {
			req.ReviewedBy = "fixture"
		}
		if _, err := db.SaveMemory(t.Context(), req); err != nil {
			t.Fatalf("save %s (%s): %v", id, status, err)
		}
	}

	save("visible", "xylometer "+strings.Repeat("ordinary ", 100), ReviewAccepted)
	for n := 1; n <= 22; n++ {
		status := ReviewRejected
		if n > 20 {
			status = ReviewProposed
		}
		save(fmt.Sprintf("hidden-%02d", n), "xylometer", status)
		if n < 19 {
			continue
		}
		r, err := db.SearchMemory(t.Context(), MemorySearchRequest{
			Scope:         MemoryScopeUser,
			UserID:        "owner",
			Query:         "xylometer",
			RetrievalMode: RetrievalModeLexical,
			TopK:          1,
		})
		if err != nil {
			t.Fatalf("%d hidden: SearchMemory: %v", n, err)
		}
		if len(r.Results) != 1 || r.Results[0].Memory.ID != "visible" {
			t.Fatalf("expected visible with %d hidden memories, got %d hits (%+v)", n, len(r.Results), r.Results)
		}
	}

	// Untagged memories (no _review_status) remain eligible alongside accepted ones.
	save("untagged", "quasarlens "+strings.Repeat("ordinary ", 100), "")
	for n := 1; n <= 21; n++ {
		save(fmt.Sprintf("hidden-q-%02d", n), "quasarlens", ReviewProposed)
	}
	r, err := db.SearchMemory(t.Context(), MemorySearchRequest{
		Scope:         MemoryScopeUser,
		UserID:        "owner",
		Query:         "quasarlens",
		RetrievalMode: RetrievalModeLexical,
		TopK:          1,
	})
	if err != nil {
		t.Fatalf("untagged SearchMemory: %v", err)
	}
	if len(r.Results) != 1 || r.Results[0].Memory.ID != "untagged" {
		t.Fatalf("expected untagged with 21 proposed memories, got %+v", r.Results)
	}
}

// Issue #311: under WithReviewGate(), 20+ rejected or proposed memories must
// not fill the lexical SQL candidate pool and hide the only accepted match.
func TestReviewGateLexicalLimit(t *testing.T) {
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "gate.db")), WithReviewGate())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	runReviewGateLexicalLimitCheck(t, db)
}

// With the review gate disabled, rejected/proposed memories are still plain
// searchable records and shorter rejected rows rank ahead of longer ones.
func TestReviewGateDisabledLexicalPreservesBehavior(t *testing.T) {
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "nogate.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	save := func(id, text, status string) {
		t.Helper()
		_, err := db.SaveMemory(t.Context(), MemorySaveRequest{
			Scope:        MemoryScopeUser,
			UserID:       "owner",
			MemoryID:     id,
			Content:      text,
			ReviewStatus: status,
			ReviewedBy:   "fixture",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	save("accepted-long", "xylometer "+strings.Repeat("ordinary ", 100), ReviewAccepted)
	save("rejected-short", "xylometer", ReviewRejected)

	r, err := db.SearchMemory(t.Context(), MemorySearchRequest{
		Scope:         MemoryScopeUser,
		UserID:        "owner",
		Query:         "xylometer",
		RetrievalMode: RetrievalModeLexical,
		TopK:          2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Results) != 2 || r.Results[0].Memory.ID != "rejected-short" {
		t.Fatalf("with gate disabled expected rejected-short first among 2 hits, got %+v", r.Results)
	}
}

// Issue #311: both the 2-char CJK BelowTrigramFloor fallback and the CJK bigram
// candidate query must apply the review gate before SQL LIMIT.
func TestReviewGateLexicalCJKAndBelowTrigramFloorLimit(t *testing.T) {
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "gate-cjk.db")), WithReviewGate())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	// 1. Two-character CJK query (BelowTrigramFloor path, pool = 20).
	for n := 1; n <= 25; n++ {
		if _, err := db.SaveMemory(ctx, MemorySaveRequest{
			Scope:        MemoryScopeUser,
			UserID:       "owner",
			MemoryID:     fmt.Sprintf("a-rej-%02d", n),
			Content:      "风控规则告警",
			ReviewStatus: ReviewRejected,
			ReviewedBy:   "fixture",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		Scope:        MemoryScopeUser,
		UserID:       "owner",
		MemoryID:     "z-acc-fk",
		Content:      "风控规则需要定期复核并记录结果",
		ReviewStatus: ReviewAccepted,
		ReviewedBy:   "fixture",
	}); err != nil {
		t.Fatal(err)
	}

	r2, err := db.SearchMemory(ctx, MemorySearchRequest{
		Scope:         MemoryScopeUser,
		UserID:        "owner",
		Query:         "风控",
		RetrievalMode: RetrievalModeLexical,
		TopK:          1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(r2.Results) != 1 || r2.Results[0].Memory.ID != "z-acc-fk" {
		t.Fatalf("expected z-acc-fk for 2-char CJK query past 25 rejected rows, got %+v", r2.Results)
	}

	// 2. Longer CJK query hitting searchMemoryCJK (cjkMaxCandidates = 200).
	_, bucketID, err := resolveMemoryBucket(MemoryScopeUser, "cjkowner", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ensureMemoryBucket(ctx, bucketID, "cjkowner", MemoryScopeUser, "default"); err != nil {
		t.Fatal(err)
	}
	// Bulk-insert rejected CJK rows directly in one tx so the test stays fast under -race.
	if err := db.inTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO messages (id, session_id, role, content, metadata) VALUES (?, ?, 'memory', ?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		meta := `{"scope":"user","user_id":"cjkowner","_review_status":"rejected","_reviewed_by":"fixture"}`
		for n := 1; n <= cjkMaxCandidates+10; n++ {
			if _, err := stmt.ExecContext(ctx, fmt.Sprintf("a-cjk-rej-%03d", n), bucketID, "微信机器人主动推送通知提醒", meta); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		Scope:        MemoryScopeUser,
		UserID:       "cjkowner",
		MemoryID:     "z-cjk-acc",
		Content:      "微信机器人定时扫描并主动推送提醒给管理员",
		ReviewStatus: ReviewAccepted,
		ReviewedBy:   "fixture",
	}); err != nil {
		t.Fatal(err)
	}

	rCJK, err := db.SearchMemory(ctx, MemorySearchRequest{
		Scope:         MemoryScopeUser,
		UserID:        "cjkowner",
		Query:         "微信机器人主动推送提醒",
		RetrievalMode: RetrievalModeLexical,
		TopK:          1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rCJK.Results) != 1 || rCJK.Results[0].Memory.ID != "z-cjk-acc" {
		t.Fatalf("expected z-cjk-acc past %d rejected CJK rows, got %+v", cjkMaxCandidates+10, rCJK.Results)
	}
}

func TestReviewGateLexicalLimitOnPostgres(t *testing.T) {
	if os.Getenv("CORTEXDB_TEST_POSTGRES") == "" {
		t.Skip("CORTEXDB_TEST_POSTGRES unset — PostgreSQL is NOT covered by this run")
	}
	db := openPostgresBrainWith(t, 4, WithReviewGate())
	runReviewGateLexicalLimitCheck(t, db)
}
