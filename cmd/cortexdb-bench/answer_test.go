package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/eval"
)

// scriptedLLM answers from what is in the excerpts and judges by equality.
type scriptedLLM struct {
	calls atomic.Int64
	limit int64 // calls after which it fails; 0 for never
}

func (s *scriptedLLM) GenerateJSON(_ context.Context, system, user string) ([]byte, error) {
	if n := s.calls.Add(1); s.limit > 0 && n > s.limit {
		return nil, errors.New("usage limit reached")
	}
	if system == judgeSystem {
		var ref, got string
		for _, l := range strings.Split(user, "\n") {
			if v, ok := strings.CutPrefix(l, "Reference answer: "); ok {
				ref = v
			}
			if v, ok := strings.CutPrefix(l, "Answer to judge: "); ok {
				got = v
			}
		}
		return json.Marshal(map[string]bool{"correct": ref == got})
	}
	if strings.Contains(user, "in 2022") {
		return []byte(`{"answer": 2022}`), nil // a number, as models do
	}
	return []byte(`{"answer": "unknown"}`), nil
}

func newTestAnswerer(t *testing.T, llm *scriptedLLM, path string) *answerer {
	t.Helper()
	t.Setenv("CORTEXDB_LLM_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("CORTEXDB_LLM_MODEL", "scripted")
	a, err := openAnswerer("", path, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	a.answer, a.judge = llm, llm
	return a
}

func TestAnswersAreJudgedAndRemembered(t *testing.T) {
	questions := []question{
		{"q1", "category-2", "When did she paint it?", "2022", []string{"[2 May] Ana: I painted it in 2022"}},
		{"q2", "category-1", "What is her cat called?", "Miso", []string{"[2 May] Ana: hello"}},
	}
	path := filepath.Join(t.TempDir(), "answers.jsonl")

	// Stopped by a limit: no score, and what was answered is kept.
	first := &scriptedLLM{limit: 2}
	if s, err := newTestAnswerer(t, first, path).score(context.Background(), questions, fromRetrieved); err == nil || s != nil || !strings.Contains(err.Error(), "stopped after 1 of 2") {
		t.Fatalf("%+v, %v", s, err)
	}
	second := &scriptedLLM{}
	s, err := newTestAnswerer(t, second, path).score(context.Background(), questions, fromRetrieved)
	if err != nil {
		t.Fatal(err)
	}
	if n := second.calls.Load(); n != 2 {
		t.Errorf("the second run made %d calls, want the 2 the first did not", n)
	}
	if s.Correct != 1 || s.Accuracy != 0.5 || s.ByCategory["category-2"] != 1 || s.ByCategory["category-1"] != 0 || s.AnswerModel != "scripted" {
		t.Errorf("%+v", s)
	}
	if s.Interval[0] >= 0.5 || s.Interval[1] <= 0.5 {
		t.Errorf("interval %v", s.Interval)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", info, err)
	}
}

func TestScoreFloors(t *testing.T) {
	mins, err := parseMins("recall@10=0.6, mrr=0.4")
	if err != nil {
		t.Fatal(err)
	}
	r := &eval.Report{RecallAtK: map[int]float64{10: 0.61}, MRR: 0.41}
	if err := checkMins(mins, r); err != nil {
		t.Error(err)
	}
	r.RecallAtK[10] = 0.59
	if err := checkMins(mins, r); err == nil || !strings.Contains(err.Error(), "recall@10 is 0.5900") {
		t.Error(err)
	}
	// A cutoff that was not scored must not pass.
	if err := checkMins(map[string]float64{"recall@20": 0.1}, r); err == nil {
		t.Error("recall@20 passed without a score")
	}
	for _, bad := range []string{"recall=0.6", "speed@1=2", "mrr", "recall@10=x"} {
		if _, err := parseMins(bad); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}
