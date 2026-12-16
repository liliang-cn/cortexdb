package cortexdb

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestCJKBigramFTSIndexMatchesAndTracksMutations(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cjk_bi.db")
	db, err := Open(DefaultConfig(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Seed memories (Chinese + pure English).
	for _, m := range []MemorySaveRequest{
		{MemoryID: "m-wechat", Scope: MemoryScopeGlobal, Content: "微信机器人定时检查提醒队列并主动推送消息"},
		{MemoryID: "m-english", Scope: MemoryScopeGlobal, Content: "PostgreSQL connection pool settings for production"},
		{MemoryID: "m-drbd", Scope: MemoryScopeGlobal, Content: "共享大脑 DRBD 主备切换前必须确认所有副本同步"},
	} {
		if _, err := db.SaveMemory(ctx, m); err != nil {
			t.Fatalf("save %s: %v", m.MemoryID, err)
		}
	}
	for _, k := range []KnowledgeSaveRequest{
		{KnowledgeID: "k-wechat", Title: "微信提醒指南", Content: "微信机器人需要配置提醒触发条件才会主动推送给用户"},
		{KnowledgeID: "k-other", Title: "Network", Content: "TCP keepalive tuning for Linux kernels"},
	} {
		if _, err := db.SaveKnowledge(ctx, k); err != nil {
			t.Fatalf("save %s: %v", k.KnowledgeID, err)
		}
	}

	// First CJK recall builds the bigram FTS5 indexes and finds the Chinese rows.
	rec, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
		Query:         "微信机器人为什么不主动发提醒",
		Scope:         MemoryScopeGlobal,
		TopKMemories:  5,
		TopKKnowledge: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Memories) == 0 || rec.Memories[0].Memory.ID != "m-wechat" {
		t.Fatalf("expected m-wechat first, got %+v", rec.Memories)
	}
	if len(rec.Knowledge) == 0 || rec.Knowledge[0].KnowledgeID != "k-wechat" {
		t.Fatalf("expected k-wechat first, got %+v", rec.Knowledge)
	}

	// Pure English rows should not bloat the CJK bigram FTS5 index.
	var indexedMsgs int
	if err := db.queryRow(ctx, `SELECT COUNT(*) FROM `+cjkSpecMessages.fts+`_docsize`).Scan(&indexedMsgs); err != nil {
		t.Fatal(err)
	}
	if indexedMsgs != 2 {
		t.Fatalf("expected 2 CJK-indexed memories (skipping pure-English row), got %d", indexedMsgs)
	}

	// Update a memory: old Chinese phrase must stop matching, new phrase must match.
	newContent := "飞书告警网关定时巡检告警队列并自动分派工单"
	if _, err := db.UpdateMemory(ctx, MemoryUpdateRequest{
		MemoryID: "m-wechat",
		Content:  &newContent,
	}); err != nil {
		t.Fatal(err)
	}
	afterUpdateOld, err := db.SearchMemory(ctx, MemorySearchRequest{
		Query: "微信机器人主动推送提醒",
		Scope: MemoryScopeGlobal,
		TopK:  5,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range afterUpdateOld.Results {
		if h.Memory.ID == "m-wechat" {
			t.Fatalf("updated memory still matched old CJK bigrams: %+v", afterUpdateOld.Results)
		}
	}
	afterUpdateNew, err := db.SearchMemory(ctx, MemorySearchRequest{
		Query: "飞书告警网关自动分派工单",
		Scope: MemoryScopeGlobal,
		TopK:  5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterUpdateNew.Results) == 0 || afterUpdateNew.Results[0].Memory.ID != "m-wechat" {
		t.Fatalf("updated memory did not match new CJK bigrams: %+v", afterUpdateNew.Results)
	}

	// Delete a memory: trigger must clear it from the CJK bigram FTS5 index.
	if _, err := db.DeleteMemory(ctx, MemoryDeleteRequest{MemoryID: "m-wechat"}); err != nil {
		t.Fatal(err)
	}
	afterDelete, err := db.SearchMemory(ctx, MemorySearchRequest{
		Query: "飞书告警网关自动分派工单",
		Scope: MemoryScopeGlobal,
		TopK:  5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterDelete.Results) != 0 {
		t.Fatalf("deleted memory still matched CJK search: %+v", afterDelete.Results)
	}

	// Reopen DB from disk: state table marks it already seeded; existing CJK data stays searchable.
	_ = db.Close()
	db2, err := Open(DefaultConfig(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	reopened, err := db2.SearchMemory(ctx, MemorySearchRequest{
		Query: "共享大脑主备切换副本同步",
		Scope: MemoryScopeGlobal,
		TopK:  5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.Results) == 0 || reopened.Results[0].Memory.ID != "m-drbd" {
		t.Fatalf("reopened DB failed CJK bigram recall: %+v", reopened.Results)
	}
}

func TestMemoryBucketStatsCacheAndTrigramCountMatchScan(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "mem_df.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for i := 0; i < 12; i++ {
		content := fmt.Sprintf("memory item %d about kubernetes pods and networking", i)
		if i < 3 {
			content = fmt.Sprintf("memory item %d about failover quorum checkpoints", i)
		}
		if _, err := db.SaveMemory(ctx, MemorySaveRequest{
			MemoryID: fmt.Sprintf("m-%d", i),
			Scope:    MemoryScopeGlobal,
			Content:  content,
		}); err != nil {
			t.Fatal(err)
		}
	}

	_, bucketID, err := resolveMemoryBucket(MemoryScopeGlobal, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	patterns := []string{"failover", "quorum", "checkpoints"}

	want, err := db.scanCorpusStats(ctx, "content", "messages", "session_id = ?", []any{bucketID}, patterns)
	if err != nil {
		t.Fatal(err)
	}

	tri, indexed, err := db.memoryStatsByTrigrams(ctx, bucketID, patterns)
	if err != nil {
		t.Fatal(err)
	}
	if !indexed {
		t.Fatal("expected memoryStatsByTrigrams to use messages_fts_cjk")
	}
	if tri.n != want.n || tri.df["failover"] != want.df["failover"] || tri.df["quorum"] != want.df["quorum"] {
		t.Fatalf("trigram stats %+v != scan stats %+v", tri, want)
	}

	// First call populates cache; second call hits cache.
	got1, err := db.memoryBucketStatsFor(ctx, bucketID, patterns)
	if err != nil {
		t.Fatal(err)
	}
	got2, err := db.memoryBucketStatsFor(ctx, bucketID, patterns)
	if err != nil {
		t.Fatal(err)
	}
	if got1.n != 12 || got2.n != 12 || got2.df["failover"] != 3 {
		t.Fatalf("unexpected cached memory stats: got1=%+v got2=%+v", got1, got2)
	}

	// Update invalidates version trigger; delete invalidates version trigger.
	rewritten := "completely rewritten memory without the old terms"
	if _, err := db.UpdateMemory(ctx, MemoryUpdateRequest{
		MemoryID: "m-0",
		Content:  &rewritten,
	}); err != nil {
		t.Fatal(err)
	}
	afterUpd, err := db.memoryBucketStatsFor(ctx, bucketID, patterns)
	if err != nil {
		t.Fatal(err)
	}
	if afterUpd.df["failover"] != 2 {
		t.Fatalf("cache did not invalidate on update: df[failover]=%d, want 2", afterUpd.df["failover"])
	}

	if _, err := db.DeleteMemory(ctx, MemoryDeleteRequest{MemoryID: "m-1"}); err != nil {
		t.Fatal(err)
	}
	afterDel, err := db.memoryBucketStatsFor(ctx, bucketID, patterns)
	if err != nil {
		t.Fatal(err)
	}
	if afterDel.n != 11 || afterDel.df["failover"] != 1 {
		t.Fatalf("cache did not invalidate on delete: n=%d df[failover]=%d, want 11 and 1", afterDel.n, afterDel.df["failover"])
	}
}

func TestLexicalGraphAliasExpansionMemoryAndKnowledge(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "aliases.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 1. Equivalence edge: SDS --renamed_to--> Haify.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:  "haify-failover",
		Scope:     MemoryScopeGlobal,
		Content:   "Haify failover quorum uses drbd-reactor promoter on three nodes.",
		Entities:  []ToolEntityInput{{Name: "SDS"}, {Name: "Haify"}},
		Relations: []ToolRelationInput{{From: "SDS", Type: "renamed_to", To: "Haify"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
		KnowledgeID: "haify-doc",
		Title:       "Haify Runbook",
		Content:     "Haify failover quorum runbook explains how to evict the primary replica safely.",
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Stored entity aliases via MergeEntities: "Acme Corp" absorbs "ACME Ltd".
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "acme-billing",
		Scope:    MemoryScopeGlobal,
		Content:  "Acme Corp billing invoices are reconciled every Friday afternoon.",
		Entities: []ToolEntityInput{{Name: "Acme Corp"}, {Name: "ACME Ltd"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GraphRAGTools().MergeEntities(ctx, ToolMergeEntitiesRequest{
		Canonical: "Acme Corp",
		Aliases:   []string{"ACME Ltd"},
	}); err != nil {
		t.Fatal(err)
	}

	// Asking about "SDS" without an embedder finds Haify memory & doc via renamed_to edge.
	rec, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
		Query:         "SDS failover quorum",
		Scope:         MemoryScopeGlobal,
		TopKMemories:  5,
		TopKKnowledge: 5,
		DisableGraph:  true, // pure lexical path proves alias expansion did the work!
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Memories) == 0 || rec.Memories[0].Memory.ID != "haify-failover" {
		t.Fatalf("expected SDS query to find haify-failover via graph alias expansion, got %+v", rec.Memories)
	}
	if len(rec.Knowledge) == 0 || rec.Knowledge[0].KnowledgeID != "haify-doc" {
		t.Fatalf("expected SDS query to find haify-doc via graph alias expansion, got %+v", rec.Knowledge)
	}

	// Asking about merged alias "ACME Ltd" finds "Acme Corp" memory purely lexically.
	acme, err := db.SearchMemory(ctx, MemorySearchRequest{
		Query:        "ACME Ltd billing invoices",
		Scope:        MemoryScopeGlobal,
		TopK:         5,
		DisableGraph: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(acme.Results) == 0 || acme.Results[0].Memory.ID != "acme-billing" {
		t.Fatalf("expected ACME Ltd query to find acme-billing via entity aliases, got %+v", acme.Results)
	}

	// Confined callers must not receive global graph alias expansions.
	confinedCtx := WithCallerScope(ctx, CallerScope{
		Key:    "tenant-a",
		Memory: func(b MemoryBucket) bool { return b.UserID == "u-a" },
	})
	if got := db.expandLexicalGraphAliases(confinedCtx, "SDS failover", nil, nil); len(got) != 0 {
		t.Fatalf("confined caller received global graph aliases: %v", got)
	}
}

func TestRecallWalksWithoutEmbedderAcrossStores(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "lex_walk.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Knowledge hit mentions Ember -> Beacon; memory "handover" shares ZERO words
	// with the query "who owns the mobile app push notifications", connected only via Beacon.
	for _, d := range []KnowledgeSaveRequest{
		{
			KnowledgeID: "ember", Title: "Ember",
			Content:   "Ember is the mobile app. Its push notifications go through Beacon.",
			Entities:  []ToolEntityInput{{Name: "Ember", Type: "Product"}, {Name: "Beacon", Type: "Product"}},
			Relations: []ToolRelationInput{{From: "Ember", Type: "depends_on", To: "Beacon"}},
		},
		{
			KnowledgeID: "beacon-owner", Title: "Beacon",
			Content:   "Beacon is run by Clara Weiss, who carries its pager duty.",
			Entities:  []ToolEntityInput{{Name: "Beacon", Type: "Product"}, {Name: "Clara Weiss", Type: "Person"}},
			Relations: []ToolRelationInput{{From: "Clara Weiss", Type: "owns", To: "Beacon"}},
		},
	} {
		if _, err := db.SaveKnowledge(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:  "handover",
		Scope:     MemoryScopeGlobal,
		Content:   "Clara Weiss handed Beacon over to Omar Haddad on 5 November.",
		Entities:  []ToolEntityInput{{Name: "Clara Weiss", Type: "Person"}, {Name: "Beacon", Type: "Product"}, {Name: "Omar Haddad", Type: "Person"}},
		Relations: []ToolRelationInput{{From: "Omar Haddad", Type: "owns", To: "Beacon"}},
	}); err != nil {
		t.Fatal(err)
	}

	const q = "who owns the mobile app push notifications"

	noGraph, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
		Query: q, Scope: MemoryScopeGlobal, TopKMemories: 3, TopKKnowledge: 3, DisableGraph: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range noGraph.Memories {
		if m.Memory.ID == "handover" {
			t.Fatalf("handover should not appear lexically without graph walk")
		}
	}

	withWalk, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
		Query: q, Scope: MemoryScopeGlobal, TopKMemories: 3, TopKKnowledge: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	var foundHandover bool
	for _, m := range withWalk.Memories {
		if m.Memory.ID == "handover" {
			foundHandover = true
		}
	}
	if !foundHandover {
		t.Fatalf("no-embedder recallWalk did not cross from knowledge hit to handover memory: %+v (%s)", withWalk.Memories, withWalk.MemoryDecision.Reason)
	}
	if !containsString(knowledgeIDs(&KnowledgeSearchResponse{Results: withWalk.Knowledge}), "beacon-owner") {
		t.Fatalf("no-embedder recallWalk did not reach beacon-owner: %+v", withWalk.Knowledge)
	}
	if strings.Contains(withWalk.MemoryDecision.Reason, "vector and graph") {
		t.Fatalf("no-embedder walk reason should say lexical, not vector: %s", withWalk.MemoryDecision.Reason)
	}

	// Unrelated negative query must still return empty.
	empty, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
		Query: "quantum banana toaster recipe", Scope: MemoryScopeGlobal, TopKMemories: 3, TopKKnowledge: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Memories) != 0 || len(empty.Knowledge) != 0 {
		t.Fatalf("unrelated negative query should stay empty, got mem=%d kn=%d", len(empty.Memories), len(empty.Knowledge))
	}
}

func TestMultiFieldTitleAndEntityBoostsInNoEmbedderMode(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "field_boost.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 1. Document title rescue: body omits the exact title words "DRBD Split-Brain Runbook".
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
		KnowledgeID: "doc-title-only",
		Title:       "DRBD Split-Brain Runbook",
		Content:     "Fence the outdated secondary replica before promoting the survivor node.",
	}); err != nil {
		t.Fatal(err)
	}
	// 2. Document title + entity priority over passing body mention.
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
		KnowledgeID: "doc-body-mention",
		Title:       "Weekly Meeting Notes",
		Content:     "Briefly mentioned failover quorum checkpoints during the sync.",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
		KnowledgeID: "doc-title-match",
		Title:       "Failover Quorum Checkpoints Guide",
		Content:     "Briefly mentioned failover quorum checkpoints during the sync.",
		Entities:    []ToolEntityInput{{Name: "Failover"}, {Name: "Quorum"}},
	}); err != nil {
		t.Fatal(err)
	}

	// Title-only rescue finds doc-title-only even though body doesn't repeat "DRBD Split-Brain Runbook".
	rescued, err := db.SearchKnowledge(ctx, KnowledgeSearchRequest{
		Query:         "DRBD split-brain runbook",
		TopK:          5,
		RetrievalMode: RetrievalModeLexical,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rescued.Results) == 0 || rescued.Results[0].KnowledgeID != "doc-title-only" {
		t.Fatalf("expected title-matched doc-title-only first, got %+v", rescued.Results)
	}

	// Identical body text: the doc with matching title + entities must outrank the passing mention.
	ranked, err := db.SearchKnowledge(ctx, KnowledgeSearchRequest{
		Query:         "failover quorum checkpoints",
		TopK:          5,
		RetrievalMode: RetrievalModeLexical,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ranked.Results) < 2 || ranked.Results[0].KnowledgeID != "doc-title-match" {
		t.Fatalf("expected doc-title-match ahead of doc-body-mention, got %+v", ranked.Results)
	}

	// 3. Memory entity + tags multi-field boost on identical body text.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-plain",
		Scope:    MemoryScopeGlobal,
		Content:  "Check the compaction schedule and vacuum thresholds weekly.",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-tagged",
		Scope:    MemoryScopeGlobal,
		Content:  "Check the compaction schedule and vacuum thresholds weekly.",
		Metadata: map[string]any{"title": "Compaction Vacuum Policy", "tags": []string{"compaction", "vacuum"}},
		Entities: []ToolEntityInput{{Name: "Compaction"}, {Name: "Vacuum"}},
	}); err != nil {
		t.Fatal(err)
	}
	memRes, err := db.SearchMemory(ctx, MemorySearchRequest{
		Query:         "compaction vacuum thresholds",
		Scope:         MemoryScopeGlobal,
		TopK:          5,
		RetrievalMode: RetrievalModeLexical,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(memRes.Results) < 2 || memRes.Results[0].Memory.ID != "mem-tagged" {
		t.Fatalf("expected mem-tagged ahead of mem-plain via entity/tag boost, got %+v", memRes.Results)
	}
}

func BenchmarkNoEmbedderCJKBigramVsLikeScan(b *testing.B) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(b.TempDir(), "bench_cjk.db")))
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()

	_, bucketID, err := resolveMemoryBucket(MemoryScopeGlobal, "", "", "")
	if err != nil {
		b.Fatal(err)
	}
	if err := db.ensureMemoryBucket(ctx, bucketID, "", MemoryScopeGlobal, "default"); err != nil {
		b.Fatal(err)
	}

	// Bulk-insert 5,000 rows directly so benchmark setup stays fast.
	if err := db.inTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO messages (id, session_id, role, content, metadata) VALUES (?, ?, 'memory', ?, '{"scope":"global"}')`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := 0; i < 5000; i++ {
			content := fmt.Sprintf("第 %d 条运维日志：常规巡检正常，磁盘温度稳定，网络延迟低于两毫秒，无异常告警。", i)
			if i == 2500 || i == 4200 {
				content = fmt.Sprintf("第 %d 条记录：微信机器人定时扫描提醒任务并主动推送通知给管理员。", i)
			}
			if _, err := stmt.ExecContext(ctx, fmt.Sprintf("m-%05d", i), bucketID, content); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}

	const query = "微信机器人为什么不主动推送提醒"
	q := cjkQueryTerms(query)
	likeClause, likeArgs := cjkLikeClause("m.content", q.terms)

	b.Run("LegacyLIKEScan", func(b *testing.B) {
		args := append([]any{bucketID}, likeArgs...)
		args = append(args, cjkMaxCandidates)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rows, err := db.query(ctx, `
				SELECT m.id, m.content
				FROM messages m
				WHERE m.session_id = ? AND `+likeClause+`
				ORDER BY m.id
				LIMIT ?`, args...)
			if err != nil {
				b.Fatal(err)
			}
			for rows.Next() {
				var id, content string
				_ = rows.Scan(&id, &content)
			}
			_ = rows.Close()
		}
	})

	// Warm the CJK bigram FTS5 index once before measuring steady-state queries.
	if !db.cjkBigramIndexReady(ctx, cjkSpecMessages) {
		b.Fatal("expected CJK bigram FTS5 index ready")
	}
	matchQ := cjkFTSMatchQuery(q.terms)

	b.Run("IndexedCJKBigramFTS5", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rows, err := db.query(ctx, `
				SELECT m.id, m.content
				FROM messages m
				WHERE m.session_id = ? AND m.rowid IN (SELECT rowid FROM `+cjkSpecMessages.fts+` WHERE bigrams MATCH ?)
				ORDER BY m.id
				LIMIT ?`, bucketID, matchQ, cjkMaxCandidates)
			if err != nil {
				b.Fatal(err)
			}
			for rows.Next() {
				var id, content string
				_ = rows.Scan(&id, &content)
			}
			_ = rows.Close()
		}
	})

	patterns := []string{"failover", "quorum", "checkpoints"}
	b.Run("LegacyMemoryDFScan", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := db.scanCorpusStats(ctx, "content", "messages", "session_id = ?", []any{bucketID}, patterns); err != nil {
				b.Fatal(err)
			}
		}
	})

	// Warm memory DF cache once.
	if _, err := db.memoryBucketStatsFor(ctx, bucketID, patterns); err != nil {
		b.Fatal(err)
	}
	b.Run("CachedMemoryDFStats", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := db.memoryBucketStatsFor(ctx, bucketID, patterns); err != nil {
				b.Fatal(err)
			}
		}
	})
}
