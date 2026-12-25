package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

const conflictJudgeSystemPrompt = `You compare two stored AI-agent memories (OLD and NEW) about the same topic and classify their relationship.
Return ONLY a single JSON object with keys:
  "verdict": one of "update", "contradiction", "duplicate", "compatible"
  "recommendation": one of "keep_new", "keep_old", "merge" (omit or "" if compatible)
  "reason": one concise sentence explaining why.

Definitions:
- "update": NEW replaces or supersedes an older fact in OLD (e.g. a migration, version upgrade, or changed setting).
- "contradiction": OLD and NEW assert mutually incompatible facts without a clear progression.
- "duplicate": OLD and NEW state the same fact in different words.
- "compatible": OLD and NEW are independent or complementary facts that can both remain true.`

type httpConflictJudge struct {
	baseURL string
	model   string
	apiKey  string
	client  *http.Client
}

// newEnvConflictJudge returns an LLM-backed MemoryConflictJudge when
// CORTEXDB_LLM_BASE_URL (or CORTEXDB_LLM_URL) is configured, or nil when unset.
func newEnvConflictJudge() (cortexdb.MemoryConflictJudge, string) {
	baseURL := strings.TrimSpace(os.Getenv("CORTEXDB_LLM_BASE_URL"))
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("CORTEXDB_LLM_URL"))
	}
	if baseURL == "" {
		return nil, ""
	}
	model := envOr("CORTEXDB_LLM_MODEL", "qwen3.5")
	apiKey := strings.TrimSpace(os.Getenv("CORTEXDB_LLM_API_KEY"))
	j := &httpConflictJudge{
		baseURL: strings.TrimRight(baseURL, "/"),
		model:   model,
		apiKey:  apiKey,
		client:  &http.Client{Timeout: 30 * time.Second},
	}
	return j, fmt.Sprintf("%s via %s", model, j.baseURL)
}

func (j *httpConflictJudge) Judge(ctx context.Context, pair cortexdb.MemoryConflictCandidate) (cortexdb.MemoryConflictJudgment, error) {
	userPrompt := fmt.Sprintf("OLD (%s, created %s):\n%s\n\nNEW (%s, created %s):\n%s\n",
		pair.OldMemory.ID, pair.OldMemory.CreatedAt.UTC().Format(time.RFC3339), pair.OldMemory.Content,
		pair.NewMemory.ID, pair.NewMemory.CreatedAt.UTC().Format(time.RFC3339), pair.NewMemory.Content)

	isOpenAI := strings.HasSuffix(j.baseURL, "/v1") || strings.Contains(j.baseURL, "/v1/")
	var endpoint string
	var body any
	if isOpenAI {
		endpoint = j.baseURL + "/chat/completions"
		body = map[string]any{
			"model":       j.model,
			"temperature": 0,
			"messages": []map[string]string{
				{"role": "system", "content": conflictJudgeSystemPrompt},
				{"role": "user", "content": userPrompt},
			},
		}
	} else {
		// Bare Ollama host uses native /api/chat with think:false so reasoning
		// models answer fast with clean JSON.
		endpoint = j.baseURL + "/api/chat"
		body = map[string]any{
			"model":  j.model,
			"stream": false,
			"think":  false,
			"format": "json",
			"options": map[string]any{
				"temperature": 0,
			},
			"messages": []map[string]string{
				{"role": "system", "content": conflictJudgeSystemPrompt},
				{"role": "user", "content": userPrompt},
			},
		}
	}

	rawBody, err := json.Marshal(body)
	if err != nil {
		return cortexdb.MemoryConflictJudgment{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return cortexdb.MemoryConflictJudgment{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if j.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+j.apiKey)
	}

	resp, err := j.client.Do(req)
	if err != nil {
		return cortexdb.MemoryConflictJudgment{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return cortexdb.MemoryConflictJudgment{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return cortexdb.MemoryConflictJudgment{}, fmt.Errorf("conflict judge HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	text, err := extractJudgeText(respBytes, isOpenAI)
	if err != nil {
		return cortexdb.MemoryConflictJudgment{}, err
	}
	return parseConflictJudgment(text)
}

func extractJudgeText(respBytes []byte, isOpenAI bool) (string, error) {
	if isOpenAI {
		var out struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(respBytes, &out); err != nil {
			return "", fmt.Errorf("decode openai response: %w", err)
		}
		if len(out.Choices) == 0 {
			return "", fmt.Errorf("empty openai choices")
		}
		return out.Choices[0].Message.Content, nil
	}
	var out struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return "", fmt.Errorf("decode ollama response: %w", err)
	}
	return out.Message.Content, nil
}

func parseConflictJudgment(raw string) (cortexdb.MemoryConflictJudgment, error) {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexByte(s, '{'); idx >= 0 {
		if end := strings.LastIndexByte(s, '}'); end > idx {
			s = s[idx : end+1]
		}
	}
	var parsed struct {
		Verdict        string `json:"verdict"`
		Recommendation string `json:"recommendation"`
		Reason         string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(s), &parsed); err != nil {
		return cortexdb.MemoryConflictJudgment{}, fmt.Errorf("parse judge json: %w", err)
	}
	verdict := cortexdb.MemoryConflictVerdict(strings.ToLower(strings.TrimSpace(parsed.Verdict)))
	switch verdict {
	case cortexdb.ConflictVerdictUpdate, cortexdb.ConflictVerdictContradiction,
		cortexdb.ConflictVerdictDuplicate, cortexdb.ConflictVerdictCompatible:
	default:
		return cortexdb.MemoryConflictJudgment{}, fmt.Errorf("unexpected judge verdict %q", parsed.Verdict)
	}
	rec := cortexdb.MemoryConflictRecommendation(strings.ToLower(strings.TrimSpace(parsed.Recommendation)))
	switch rec {
	case "", cortexdb.ConflictRecommendKeepNew, cortexdb.ConflictRecommendKeepOld, cortexdb.ConflictRecommendMerge:
	default:
		rec = ""
	}
	return cortexdb.MemoryConflictJudgment{
		Verdict:        verdict,
		Recommendation: rec,
		Reason:         strings.TrimSpace(parsed.Reason),
	}, nil
}

// conflictScanOverlap keeps a 2-second lookback margin across ticks so
// whole-second CURRENT_TIMESTAMP truncation or concurrent commits cannot be
// skipped between scans.
const conflictScanOverlap = 2 * time.Second

// scanConflictsEvery runs incremental memory conflict scans on a ticker until
// ctx is canceled, advancing its since watermark after each successful scan.
func scanConflictsEvery(ctx context.Context, db *cortexdb.DB, every, timeout time.Duration, logf func(string, ...any)) {
	if every <= 0 || db == nil {
		return
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	watermark := time.Now().UTC().Add(-max(every, conflictScanOverlap))
	ticker := time.NewTicker(every)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			scanStart := time.Now().UTC()
			runCtx, cancel := context.WithTimeout(ctx, timeout)
			res, err := db.ScanMemoryConflicts(runCtx, cortexdb.MemoryConflictsScanRequest{
				Since: watermark.Format(time.RFC3339),
			})
			cancel()
			if err != nil {
				if logf != nil && ctx.Err() == nil {
					logf("conflict scan: %v", err)
				}
				continue
			}
			watermark = scanStart.Add(-conflictScanOverlap)
			if logf != nil && (res.Raised > 0 || len(res.Findings) > 0) {
				logf("conflict scan: scanned=%d findings=%d raised=%d judge_calls=%d (sv=%d ent=%d sim=%d)",
					res.ScannedMemories, len(res.Findings), res.Raised, res.JudgeCalls,
					res.CandidatesSingleValued, res.CandidatesSharedEntities, res.CandidatesSimilarity)
			}
		}
	}
}
