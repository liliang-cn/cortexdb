package main

// --answer goes one step past retrieval: a language model answers each
// question from what was retrieved, and a second call judges the answer
// against the benchmark's own. The score is the share judged right.
//
// It depends on the two models as much as on the retrieval, so both are named
// in the result, and --answer-from evidence scores the same models given the
// benchmark's own evidence instead: what they reach when retrieval is perfect.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/liliang-cn/cortexdb/v2/internal/cli"
	"github.com/liliang-cn/cortexdb/v2/pkg/graphflow"
)

const (
	fromRetrieved = "retrieved"
	fromEvidence  = "evidence"
)

const answerSystem = `You answer a question about a conversation from excerpts of it. Each excerpt starts with the date it was said on.
Use only the excerpts. Work out relative dates ("last week") from the date of the excerpt that says them, and give the date itself.
Answer in as few words as possible. If the excerpts do not contain the answer, give the best guess they support, or "unknown" when they support none.
Reply with a JSON object: {"answer": "..."}`

const judgeSystem = `You judge an answer to a question about a conversation against the reference answer.
It is correct when it states what the reference states: other wording, another date format, and extra detail that does not contradict it are fine. A date must be the same date or the same period.
It is wrong when it contradicts the reference, leaves out what was asked for, is vaguer than the reference in a way that matters, or says it does not know.
Reply with a JSON object: {"correct": true} or {"correct": false}`

// question is one answer to be made and judged.
type question struct {
	id, category, text, reference string
	excerpts                      []string
}

// answerScore is what a run with --answer adds to the result.
type answerScore struct {
	AnswerModel string  `json:"answer_model"`
	JudgeModel  string  `json:"judge_model"`
	From        string  `json:"from"`
	Excerpts    int     `json:"excerpts,omitempty"`
	Questions   int     `json:"questions"`
	Correct     int     `json:"correct"`
	Accuracy    float64 `json:"accuracy"`
	// Interval is the 95% Wilson interval of Accuracy: what choosing other
	// questions of the same kind could change.
	Interval   [2]float64         `json:"interval_95"`
	ByCategory map[string]float64 `json:"by_category"`
	PerQuery   map[string]bool    `json:"per_query,omitempty"`
}

// answerer makes and judges answers, and remembers every reply on disk: a run
// that stops, at a limit of the user's plan for one, goes on where it was.
type answerer struct {
	answer, judge         graphflow.JSONGenerator
	answerName, judgeName string
	workers               int

	mu    sync.Mutex
	known map[string]json.RawMessage
	file  *os.File
}

func openAnswerer(judgeModel, path string, workers int) (*answerer, error) {
	name := cli.LLMName("")
	a := &answerer{answer: cli.LLM(""), judge: cli.LLM(judgeModel), answerName: name, judgeName: cli.LLMName(judgeModel), workers: workers, known: map[string]json.RawMessage{}}
	if a.answer == nil {
		return nil, errors.New("--answer needs a language model: set CORTEXDB_LLM_BASE_URL and CORTEXDB_LLM_MODEL")
	}
	var err error
	if a.file, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600); err != nil {
		return nil, err
	}
	lines := bufio.NewScanner(a.file)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var l reply
		if json.Unmarshal(lines.Bytes(), &l) == nil { // a line cut off by an interruption is asked for again
			a.known[l.Key] = l.Reply
		}
	}
	return a, lines.Err()
}

type reply struct {
	Key   string          `json:"key"`
	Reply json.RawMessage `json:"reply"`
}

func (a *answerer) close() { _ = a.file.Close() }

// ask returns the model's reply decoded into out, from disk when this very
// question was put to this model before.
func (a *answerer) ask(ctx context.Context, llm graphflow.JSONGenerator, model, system, user string, out any) error {
	sum := sha256.Sum256([]byte(model + "\x00" + system + "\x00" + user))
	key := hex.EncodeToString(sum[:])
	a.mu.Lock()
	raw, ok := a.known[key]
	a.mu.Unlock()
	if ok && json.Unmarshal(raw, out) == nil {
		return nil
	}
	var err error
	for try := 0; try < 3; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(try) * 3 * time.Second):
			}
		}
		var body []byte
		if body, err = llm.GenerateJSON(ctx, system, user); err != nil {
			continue
		}
		if err = json.Unmarshal(body, out); err != nil {
			err = fmt.Errorf("the model's reply is not the JSON asked for: %w", err)
			continue
		}
		var line []byte
		if line, err = json.Marshal(reply{key, body}); err != nil {
			return err
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		a.known[key] = body
		_, err = a.file.Write(append(line, '\n'))
		return err
	}
	return err
}

func (a *answerer) judged(ctx context.Context, q question) (bool, error) {
	var user strings.Builder
	user.WriteString("Excerpts:\n")
	for _, e := range q.excerpts {
		user.WriteString("- " + strings.ReplaceAll(strings.TrimSpace(e), "\n", " ") + "\n")
	}
	user.WriteString("\nQuestion: " + q.text)
	var said struct {
		Answer any `json:"answer"`
	}
	if err := a.ask(ctx, a.answer, a.answerName, answerSystem, user.String(), &said); err != nil {
		return false, fmt.Errorf("answer: %w", err)
	}
	if said.Answer == nil || strings.TrimSpace(fmt.Sprint(said.Answer)) == "" {
		return false, nil
	}
	var verdict struct {
		Correct *bool `json:"correct"`
	}
	if err := a.ask(ctx, a.judge, a.judgeName, judgeSystem, fmt.Sprintf("Question: %s\nReference answer: %s\nAnswer to judge: %v", q.text, q.reference, said.Answer), &verdict); err != nil {
		return false, fmt.Errorf("judge: %w", err)
	}
	if verdict.Correct == nil {
		return false, errors.New("judge: the reply has no verdict")
	}
	return *verdict.Correct, nil
}

// score answers and judges every question. It gives no score for a part of
// them: the ones that failed would not be a random part.
func (a *answerer) score(ctx context.Context, questions []question, from string) (*answerScore, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	todo := make(chan question)
	var mu sync.Mutex
	var failed error
	right, asked, correct := map[string]bool{}, map[string]int{}, map[string]int{}
	var workers sync.WaitGroup
	for range a.workers {
		workers.Go(func() {
			for q := range todo {
				ok, err := a.judged(ctx, q)
				mu.Lock()
				if err != nil {
					if failed == nil {
						failed = fmt.Errorf("%s: %w", q.id, err)
					}
					cancel()
				} else {
					right[q.id] = ok
					asked[q.category]++
					if ok {
						correct[q.category]++
					}
					if len(right)%50 == 0 {
						logf("  %d/%d answered", len(right), len(questions))
					}
				}
				mu.Unlock()
			}
		})
	}
feed:
	for _, q := range questions {
		select {
		case todo <- q:
		case <-ctx.Done():
			break feed
		}
	}
	close(todo)
	workers.Wait()
	if failed == nil {
		failed = ctx.Err()
	}
	if failed != nil {
		return nil, fmt.Errorf("stopped after %d of %d questions, which are kept; run the same command to go on: %w", len(right), len(questions), failed)
	}
	s := &answerScore{AnswerModel: a.answerName, JudgeModel: a.judgeName, From: from, Questions: len(questions), ByCategory: map[string]float64{}, PerQuery: right}
	for category, n := range asked {
		s.Correct += correct[category]
		s.ByCategory[category] = float64(correct[category]) / float64(n)
	}
	if s.Questions > 0 {
		s.Accuracy = float64(s.Correct) / float64(s.Questions)
		s.Interval = wilson(s.Correct, s.Questions)
	}
	return s, nil
}

func wilson(correct, n int) [2]float64 {
	const z = 1.959964
	p, m := float64(correct)/float64(n), float64(n)
	mid := (p + z*z/(2*m)) / (1 + z*z/m)
	half := z / (1 + z*z/m) * math.Sqrt(p*(1-p)/m+z*z/(4*m*m))
	return [2]float64{mid - half, mid + half}
}

func (s *answerScore) summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n[answers] %d of %d right: %.1f%% (95%% interval %.1f-%.1f%%); answered by %s from %s, judged by %s\n",
		s.Correct, s.Questions, 100*s.Accuracy, 100*s.Interval[0], 100*s.Interval[1], s.AnswerModel, s.From, s.JudgeModel)
	for _, c := range sortedKeys(s.ByCategory) {
		fmt.Fprintf(&b, "  %-12s %.1f%%\n", c, 100*s.ByCategory[c])
	}
	return b.String()
}
