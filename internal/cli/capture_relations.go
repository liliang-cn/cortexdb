package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

const maxCapturedRelationsPerFact = 3

var capturePredicatePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,40}$`)

var captureWeakPredicates = map[string]struct{}{
	"related_to":      {},
	"related":         {},
	"co_occurs":       {},
	"mentions":        {},
	"associated_with": {},
	"linked_to":       {},
}

var captureNegativePredicates = map[string]struct{}{
	"forbids":   {},
	"avoids":    {},
	"prohibits": {},
	"disallows": {},
	"blocks":    {},
}

// capturedRelation is one directed entity-to-entity relation extracted with a
// captured memory fact, with optional event-time bounds and polarity.
type capturedRelation struct {
	From      string `json:"from"`
	Type      string `json:"type"`
	To        string `json:"to"`
	ValidFrom string `json:"valid_from,omitempty"`
	ValidTo   string `json:"valid_to,omitempty"`
	Polarity  string `json:"polarity,omitempty"`
}

// relationSanitizeStats counts how many raw extracted relations passed or were
// filtered by each guardrail.
type relationSanitizeStats struct {
	Raw               int
	Kept              int
	NegativeKept      int
	DroppedUngrounded int
	DroppedPredicate  int
	DroppedDuplicate  int
	DroppedCap        int
	InvalidTimes      int
}

// normalizeCapturedPredicate canonicalizes a relation predicate into snake_case.
func normalizeCapturedPredicate(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return ""
	}
	var b strings.Builder
	prevUnderscore := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevUnderscore = false
		case r == '_' || r == '-' || r == ' ' || r == '/' || r == '.':
			if !prevUnderscore && b.Len() > 0 {
				b.WriteByte('_')
				prevUnderscore = true
			}
		}
	}
	return strings.Trim(b.String(), "_")
}

// parseCapturedEventTime validates the four event-time formats CortexDB accepts
// (RFC 3339, YYYY-MM-DD, YYYY-MM, YYYY) and returns its start instant for
// ordering checks.
func parseCapturedEventTime(raw string) (time.Time, bool) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse("2006-01", v); err == nil {
		return t.UTC(), true
	}
	if len(v) == 4 {
		if y, err := strconv.Atoi(v); err == nil && y >= 1800 && y <= 2200 {
			return time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC), true
		}
	}
	return time.Time{}, false
}

// sanitizeCapturedFactRelations enforces strict grounding, predicate discipline,
// deduplication, per-fact caps, and event-time validation on LLM-extracted
// relations so auto-capture never pollutes the graph with hallucinated or
// fragmented edges.
func sanitizeCapturedFactRelations(f *capturedFact, vocab cortexdb.ExtractorTypeVocabulary) relationSanitizeStats {
	var st relationSanitizeStats
	if f == nil || len(f.Relations) == 0 {
		return st
	}
	st.Raw = len(f.Relations)

	entityByLower := make(map[string]string, len(f.Entities))
	for _, e := range f.Entities {
		name := strings.TrimSpace(e.Name)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, exists := entityByLower[key]; !exists {
			entityByLower[key] = name
		}
	}

	type relKey struct{ from, typ, to, polarity string }
	seen := make(map[relKey]struct{}, len(f.Relations))
	kept := make([]capturedRelation, 0, min(len(f.Relations), maxCapturedRelationsPerFact))

	for _, rel := range f.Relations {
		fromCanon, okFrom := entityByLower[strings.ToLower(strings.TrimSpace(rel.From))]
		toCanon, okTo := entityByLower[strings.ToLower(strings.TrimSpace(rel.To))]
		if !okFrom || !okTo || strings.EqualFold(fromCanon, toCanon) {
			st.DroppedUngrounded++
			continue
		}

		pred := ""
		if vocab.HasLinks() {
			if apiName, ok := vocab.CanonicalLink(rel.Type); ok {
				pred = apiName
			} else if norm := normalizeCapturedPredicate(rel.Type); norm != "" {
				if apiName, ok := vocab.CanonicalLink(norm); ok {
					pred = apiName
				}
			}
			if pred == "" {
				st.DroppedPredicate++
				continue
			}
		} else {
			pred = normalizeCapturedPredicate(rel.Type)
			if pred == "" || !capturePredicatePattern.MatchString(pred) {
				st.DroppedPredicate++
				continue
			}
			if _, weak := captureWeakPredicates[pred]; weak {
				st.DroppedPredicate++
				continue
			}
		}

		polarity := ""
		if strings.EqualFold(strings.TrimSpace(rel.Polarity), cortexdb.RelationPolarityNegative) {
			polarity = cortexdb.RelationPolarityNegative
		}
		_, negPred := captureNegativePredicates[strings.ToLower(pred)]
		// Avoid double negation ("NOT forbids"): inherently negative verbs carry
		// the negation in the predicate itself.
		if negPred {
			polarity = ""
		}

		rk := relKey{
			from:     strings.ToLower(fromCanon),
			typ:      strings.ToLower(pred),
			to:       strings.ToLower(toCanon),
			polarity: polarity,
		}
		if _, dup := seen[rk]; dup {
			st.DroppedDuplicate++
			continue
		}
		if len(kept) >= maxCapturedRelationsPerFact {
			st.DroppedCap++
			continue
		}
		seen[rk] = struct{}{}

		vf := strings.TrimSpace(rel.ValidFrom)
		vt := strings.TrimSpace(rel.ValidTo)
		var fromT, toT time.Time
		var okVF, okVT bool
		if vf != "" {
			fromT, okVF = parseCapturedEventTime(vf)
			if !okVF {
				vf = ""
				st.InvalidTimes++
			}
		}
		if vt != "" {
			toT, okVT = parseCapturedEventTime(vt)
			if !okVT {
				vt = ""
				st.InvalidTimes++
			}
		}
		if okVF && okVT && !toT.After(fromT) {
			vt = ""
			st.InvalidTimes++
		}

		if negPred || polarity == cortexdb.RelationPolarityNegative {
			st.NegativeKept++
		}
		kept = append(kept, capturedRelation{
			From:      fromCanon,
			Type:      pred,
			To:        toCanon,
			ValidFrom: vf,
			ValidTo:   vt,
			Polarity:  polarity,
		})
	}

	st.Kept = len(kept)
	f.Relations = kept
	return st
}

// captureMetrics records quantitative observability metrics for one capture run.
type captureMetrics struct {
	Timestamp                  string `json:"timestamp"`
	SessionID                  string `json:"session_id"`
	Project                    string `json:"project,omitempty"`
	UserTurns                  int    `json:"user_turns"`
	DryRun                     bool   `json:"dry_run,omitempty"`
	DurationMS                 int64  `json:"duration_ms"`
	FactsExtracted             int    `json:"facts_extracted"`
	MemoriesSaved              int    `json:"memories_saved"`
	MemoriesSkippedDup         int    `json:"memories_skipped_dup"`
	MemoriesSkippedOutdated    int    `json:"memories_skipped_outdated"`
	MemoriesRetired            int    `json:"memories_retired"`
	EntitiesSaved              int    `json:"entities_saved"`
	StandingRulesSaved         int    `json:"standing_rules_saved"`
	RelationsRaw               int    `json:"relations_raw"`
	RelationsKept              int    `json:"relations_kept"`
	NegativeRelationsKept      int    `json:"negative_relations_kept"`
	RelationsSaved             int    `json:"relations_saved"`
	NegativeRelationsSaved     int    `json:"negative_relations_saved"`
	RelationsTimed             int    `json:"relations_timed"`
	RelationsDroppedUngrounded int    `json:"relations_dropped_ungrounded,omitempty"`
	RelationsDroppedPredicate  int    `json:"relations_dropped_predicate,omitempty"`
	RelationsDroppedDuplicate  int    `json:"relations_dropped_duplicate,omitempty"`
	RelationsDroppedCap        int    `json:"relations_dropped_cap,omitempty"`
	SupersededEdgesClosed      int    `json:"superseded_edges_closed"`
	SupersededEdgesPreserved   int    `json:"superseded_edges_preserved"`
	SupersedesLinksWritten     int    `json:"supersedes_links_written"`
}

func (m captureMetrics) summaryLine() string {
	dropped := m.RelationsDroppedUngrounded + m.RelationsDroppedPredicate + m.RelationsDroppedDuplicate + m.RelationsDroppedCap
	return fmt.Sprintf(
		"capture: %d memories from %d user turns (%d rules, %d retired, %d dup, %d outdated), %d entities, %d/%d relations kept (%d saved, %d negative, %d timed, %d dropped), %d superseded edges closed (%d preserved, %d supersedes links) in %dms",
		m.MemoriesSaved, m.UserTurns, m.StandingRulesSaved, m.MemoriesRetired, m.MemoriesSkippedDup, m.MemoriesSkippedOutdated,
		m.EntitiesSaved, m.RelationsKept, m.RelationsRaw, m.RelationsSaved, m.NegativeRelationsSaved, m.RelationsTimed, dropped,
		m.SupersededEdgesClosed, m.SupersededEdgesPreserved, m.SupersedesLinksWritten, m.DurationMS,
	)
}

func captureMetricsPath() string {
	cacheRoot := os.Getenv("XDG_CACHE_HOME")
	if strings.TrimSpace(cacheRoot) == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		cacheRoot = filepath.Join(home, ".cache")
	}
	return filepath.Join(cacheRoot, "cortexdb", "capture-metrics.jsonl")
}

// recordCaptureMetrics appends one JSONL metrics line for offline analysis.
// Best-effort: logging must never fail a capture run.
func recordCaptureMetrics(m captureMetrics) {
	p := captureMetricsPath()
	if p == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	line, err := json.Marshal(m)
	if err != nil {
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = f.Write(append(line, '\n'))
}

// memoryResponseSaver is an optional interface implemented by localBrain and
// remoteBrain so callers can observe MemorySaveResponse.GraphSync counts without
// changing the minimal brainClient interface used by mocks.
type memoryResponseSaver interface {
	SaveMemoryWithResponse(ctx context.Context, req cortexdb.MemorySaveRequest) (*cortexdb.MemorySaveResponse, error)
}

func saveMemoryObserving(ctx context.Context, w brainClient, req cortexdb.MemorySaveRequest) (*cortexdb.MemorySaveResponse, error) {
	if s, ok := w.(memoryResponseSaver); ok {
		return s.SaveMemoryWithResponse(ctx, req)
	}
	if err := w.SaveMemory(ctx, req); err != nil {
		return nil, err
	}
	return nil, nil
}
