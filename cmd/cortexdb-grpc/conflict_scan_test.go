package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func TestHTTPConflictJudgeOpenAIAndOllama(t *testing.T) {
	ctx := context.Background()

	t.Run("openai", func(t *testing.T) {
		var gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				t.Errorf("path = %q, want /v1/chat/completions", r.URL.Path)
			}
			gotAuth = r.Header.Get("Authorization")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"content": "```json\n{\"verdict\":\"update\",\"recommendation\":\"keep_new\",\"reason\":\"Kustomize replaced Helm.\"}\n```",
					},
				}},
			})
		}))
		defer srv.Close()

		j := &httpConflictJudge{baseURL: srv.URL + "/v1", model: "gpt-test", apiKey: "secret", client: srv.Client()}
		got, err := j.Judge(ctx, cortexdb.MemoryConflictCandidate{
			OldMemory: cortexdb.MemoryRecord{ID: "m1", Content: "Deploy with Helm"},
			NewMemory: cortexdb.MemoryRecord{ID: "m2", Content: "Deploy with Kustomize"},
		})
		if err != nil {
			t.Fatalf("Judge(openai): %v", err)
		}
		if gotAuth != "Bearer secret" {
			t.Errorf("Authorization = %q, want Bearer secret", gotAuth)
		}
		if got.Verdict != cortexdb.ConflictVerdictUpdate || got.Recommendation != cortexdb.ConflictRecommendKeepNew {
			t.Fatalf("unexpected judgment: %+v", got)
		}
	})

	t.Run("ollama", func(t *testing.T) {
		var sawThinkFalse bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/chat" {
				t.Errorf("path = %q, want /api/chat", r.URL.Path)
			}
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if v, ok := req["think"].(bool); ok && !v {
				sawThinkFalse = true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": map[string]any{
					"content": `{"verdict":"compatible","reason":"Both facts can hold."}`,
				},
			})
		}))
		defer srv.Close()

		j := &httpConflictJudge{baseURL: srv.URL, model: "qwen3.5", client: srv.Client()}
		got, err := j.Judge(ctx, cortexdb.MemoryConflictCandidate{
			OldMemory: cortexdb.MemoryRecord{ID: "m1", Content: "Auth is in Go"},
			NewMemory: cortexdb.MemoryRecord{ID: "m2", Content: "Auth uses JWT"},
		})
		if err != nil {
			t.Fatalf("Judge(ollama): %v", err)
		}
		if !sawThinkFalse {
			t.Errorf("expected think:false on ollama /api/chat request")
		}
		if got.Verdict != cortexdb.ConflictVerdictCompatible {
			t.Fatalf("unexpected judgment: %+v", got)
		}
	})
}

type staticScheduleJudge struct {
	calls atomic.Int32
}

func (j *staticScheduleJudge) Judge(_ context.Context, _ cortexdb.MemoryConflictCandidate) (cortexdb.MemoryConflictJudgment, error) {
	j.calls.Add(1)
	return cortexdb.MemoryConflictJudgment{
		Verdict:        cortexdb.ConflictVerdictUpdate,
		Recommendation: cortexdb.ConflictRecommendKeepNew,
		Reason:         "newer deployment tool replaces older one",
	}, nil
}

func TestScanConflictsEveryRaisesFindingsAndStopsCleanly(t *testing.T) {
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "sched.db")))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	judge := &staticScheduleJudge{}
	db.SetMemoryConflictJudge(judge)

	baseCtx := context.Background()
	if _, err := db.SaveMemory(baseCtx, cortexdb.MemorySaveRequest{
		MemoryID: "s1", Scope: cortexdb.MemoryScopeGlobal,
		Content:  "Deploy with Helm.",
		Entities: []cortexdb.ToolEntityInput{{Name: "payments", Type: "Service"}},
	}); err != nil {
		t.Fatalf("save s1: %v", err)
	}
	if _, err := db.SaveMemory(baseCtx, cortexdb.MemorySaveRequest{
		MemoryID: "s2", Scope: cortexdb.MemoryScopeGlobal,
		Content:  "Deploy with Kustomize.",
		Entities: []cortexdb.ToolEntityInput{{Name: "payments", Type: "Service"}},
	}); err != nil {
		t.Fatalf("save s2: %v", err)
	}

	ctx, cancel := context.WithCancel(baseCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The first scan looks one interval back, and memories are dated to the
		// whole second: a shorter interval misses them when the second turns
		// between the saves and the scan.
		scanConflictsEvery(ctx, db, 2*time.Second, 5*time.Second, nil)
	}()

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if judge.calls.Load() > 0 {
			recs, err := db.NeedsAttention(baseCtx, 10)
			if err == nil && len(recs) == 1 {
				cancel()
				<-done
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel()
	<-done
	t.Fatalf("scheduled scan did not raise conflict finding in time (judge calls=%d)", judge.calls.Load())
}
