package cortexdb

// Scanning current memories for contradictions, silent updates, and duplicates,
// and putting confirmed findings up for human review (issue #230, step 3).
//
// Candidate generation runs in the order measured on large brains:
//   1. single_valued_unenforced: live edges on link types the active ontology
//      (or caller) declares single-valued that still hold two live values for
//      the same subject. Certain and cheap.
//   2. shared_entities: memory:<id> -> mentions -> entity -> mentions ->
//      memory:<id>, scoped to the same bucket and ranked by entity IDF so
//      project-wide hub entities do not flood the judge.
//   3. similarity: SearchMemory fallback, capped, ONLY for memories that have
//      no entity mentions in the graph.
//
// Review is never automatic: scanning writes only held ConflictReview nodes
// into contract_needs_attention and never supersedes or deletes a memory.
// ResolveMemoryConflict applies an explicit accept (writing the #229 supersede
// chain) or reject (persisting the decision so the same pair is not raised
// again).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

const (
	// StateNeedsReviewConflict marks a ConflictReview raised by
	// memory_conflicts_scan.
	StateNeedsReviewConflict = "needs_review:conflict"
	// StateConflictAccepted marks a ConflictReview whose finding was accepted.
	StateConflictAccepted = "resolved:accepted"
	// StateConflictRejected marks a ConflictReview whose finding was rejected
	// so future scans skip the same pair.
	StateConflictRejected = "resolved:rejected"

	// CandidateSourceSingleValued identifies candidates found from live
	// single-valued ontology edges that have two current objects.
	CandidateSourceSingleValued = "single_valued_unenforced"
	// CandidateSourceSharedEntities identifies candidates found via shared
	// graph entity mentions.
	CandidateSourceSharedEntities = "shared_entities"
	// CandidateSourceSimilarity identifies candidates found via lexical/vector
	// SearchMemory fallback for entity-less memories.
	CandidateSourceSimilarity = "similarity"

	defaultConflictScanLimit         = 50
	maxConflictScanLimit             = 500
	defaultMaxCandidatesPerMemory    = 5
	defaultMaxFallbackMemories       = 100
	conflictEntityHubProjectMinDF    = 15
	conflictEntityHubOnlyProjectMin  = 20
	conflictEntityHubGenericMinDF    = 200
)

// MemoryConflictVerdict is the classification a MemoryConflictJudge assigns to
// a candidate pair of memories.
type MemoryConflictVerdict string

const (
	ConflictVerdictUpdate        MemoryConflictVerdict = "update"
	ConflictVerdictContradiction MemoryConflictVerdict = "contradiction"
	ConflictVerdictDuplicate     MemoryConflictVerdict = "duplicate"
	ConflictVerdictCompatible    MemoryConflictVerdict = "compatible"
)

// MemoryConflictRecommendation is the action a judge proposes for a conflict.
type MemoryConflictRecommendation string

const (
	ConflictRecommendKeepNew MemoryConflictRecommendation = "keep_new"
	ConflictRecommendKeepOld MemoryConflictRecommendation = "keep_old"
	ConflictRecommendMerge   MemoryConflictRecommendation = "merge"
)

// MemoryConflictCandidate is one candidate pair of current memories handed to
// a MemoryConflictJudge.
type MemoryConflictCandidate struct {
	OldMemory      MemoryRecord `json:"old_memory"`
	NewMemory      MemoryRecord `json:"new_memory"`
	Source         string       `json:"source"`
	SharedEntities []string     `json:"shared_entities,omitempty"`
	RelationType   string       `json:"relation_type,omitempty"`
	Score          float64      `json:"score,omitempty"`
}

// MemoryConflictJudgment is a judge's verdict on one candidate pair.
type MemoryConflictJudgment struct {
	Verdict        MemoryConflictVerdict        `json:"verdict"`
	Recommendation MemoryConflictRecommendation `json:"recommendation,omitempty"`
	Reason         string                       `json:"reason"`
}

// MemoryConflictJudge labels a candidate pair of memories. Defined here with
// no LLM SDK dependency so callers or servers can wire any model or rule-based
// judge.
type MemoryConflictJudge interface {
	Judge(ctx context.Context, pair MemoryConflictCandidate) (MemoryConflictJudgment, error)
}

// SetMemoryConflictJudge sets the default judge used by ScanMemoryConflicts
// when the request does not provide one. Pass nil to clear.
func (db *DB) SetMemoryConflictJudge(j MemoryConflictJudge) {
	if db == nil {
		return
	}
	db.conflictJudgeMu.Lock()
	db.conflictJudge = j
	db.conflictJudgeMu.Unlock()
}

// MemoryConflictJudge returns the configured default conflict judge, or nil.
func (db *DB) MemoryConflictJudge() MemoryConflictJudge {
	if db == nil {
		return nil
	}
	db.conflictJudgeMu.RLock()
	j := db.conflictJudge
	db.conflictJudgeMu.RUnlock()
	return j
}

// MemoryConflictsScanRequest configures ScanMemoryConflicts.
type MemoryConflictsScanRequest struct {
	// Since limits new memories to those created at or after this RFC 3339
	// instant. Empty scans all current memories in scope.
	Since string `json:"since,omitempty"`
	// Scope, UserID, and Namespace narrow the scan.
	Scope     string `json:"scope,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	// SingleValued names extra relation types to check as single-valued in
	// addition to the active ontology's ONE link types.
	SingleValued []string `json:"single_valued,omitempty"`
	// DryRun reports candidates and judge verdicts without writing any
	// ConflictReview nodes into contract_needs_attention.
	DryRun bool `json:"dry_run,omitempty"`
	// Limit caps findings returned (default 50, max 500).
	Limit int `json:"limit,omitempty"`
	// MaxCandidatesPerMemory caps Tier 2 and Tier 3 candidates kept per new
	// memory (default 5).
	MaxCandidatesPerMemory int `json:"max_candidates_per_memory,omitempty"`
	// MaxFallbackMemories caps how many entity-less memories run Tier 3
	// SearchMemory fallback in one scan (default 100).
	MaxFallbackMemories int `json:"max_fallback_memories,omitempty"`
	// Judge optionally overrides DB.MemoryConflictJudge() for this call.
	Judge MemoryConflictJudge `json:"-"`
}

// MemoryConflictFinding is one candidate or judged conflict returned by
// ScanMemoryConflicts.
type MemoryConflictFinding struct {
	PairKey        string                       `json:"pair_key"`
	ReviewID       string                       `json:"review_id,omitempty"`
	OldMemoryID    string                       `json:"old_memory_id"`
	NewMemoryID    string                       `json:"new_memory_id"`
	OldExcerpt     string                       `json:"old_excerpt"`
	NewExcerpt     string                       `json:"new_excerpt"`
	OldCreatedAt   string                       `json:"old_created_at,omitempty"`
	NewCreatedAt   string                       `json:"new_created_at,omitempty"`
	Source         string                       `json:"source"`
	SharedEntities []string                     `json:"shared_entities,omitempty"`
	RelationType   string                       `json:"relation_type,omitempty"`
	Score          float64                      `json:"score,omitempty"`
	Verdict        MemoryConflictVerdict        `json:"verdict,omitempty"`
	Recommendation MemoryConflictRecommendation `json:"recommendation,omitempty"`
	Reason         string                       `json:"reason,omitempty"`
	Raised         bool                         `json:"raised,omitempty"`
}

// MemoryConflictsScanResponse reports the candidates, verdicts, and raised
// review counts from one scan.
type MemoryConflictsScanResponse struct {
	ScannedMemories          int                     `json:"scanned_memories"`
	CandidatesSingleValued   int                     `json:"candidates_single_valued"`
	CandidatesSharedEntities int                     `json:"candidates_shared_entities"`
	CandidatesSimilarity     int                     `json:"candidates_similarity"`
	JudgeCalls               int                     `json:"judge_calls"`
	Raised                   int                     `json:"raised"`
	SkippedDecided           int                     `json:"skipped_decided"`
	DryRun                   bool                    `json:"dry_run,omitempty"`
	JudgeWired               bool                    `json:"judge_wired"`
	Findings                 []MemoryConflictFinding `json:"findings"`
}

// MemoryConflictResolveRequest accepts or rejects a raised conflict finding or
// candidate pair.
type MemoryConflictResolveRequest struct {
	// ReviewID names a ConflictReview node from contract_needs_attention or
	// memory_conflicts_scan. Alternatively pass OldMemoryID + NewMemoryID.
	ReviewID       string `json:"review_id,omitempty"`
	OldMemoryID    string `json:"old_memory_id,omitempty"`
	NewMemoryID    string `json:"new_memory_id,omitempty"`
	// Decision is "accept" or "reject".
	Decision       string `json:"decision"`
	// Action for Decision=="accept": "keep_new" (default), "keep_old", or "merge".
	Action         string `json:"action,omitempty"`
	// MergedContent is required when Action=="merge".
	MergedContent  string `json:"merged_content,omitempty"`
	// MergedMemoryID optionally names the new merged memory.
	MergedMemoryID string `json:"merged_memory_id,omitempty"`
	// Actor records who decided (default "reviewer").
	Actor          string `json:"actor,omitempty"`
	// Reason records why the finding was accepted or rejected.
	Reason         string `json:"reason,omitempty"`
}

// MemoryConflictResolveResponse reports what ResolveMemoryConflict recorded.
type MemoryConflictResolveResponse struct {
	ReviewID        string   `json:"review_id"`
	PairKey         string   `json:"pair_key"`
	Decision        string   `json:"decision"`
	Action          string   `json:"action,omitempty"`
	KeptMemoryID    string   `json:"kept_memory_id,omitempty"`
	SupersededIDs   []string `json:"superseded_ids,omitempty"`
	MergedMemoryID  string   `json:"merged_memory_id,omitempty"`
}

type activeMemoryEntry struct {
	rec    MemoryRecord
	bucket MemoryBucket
}

// ScanMemoryConflicts scans current memories in scope for conflicting, updated,
// or duplicate pairs and puts confirmed findings into contract_needs_attention.
func (db *DB) ScanMemoryConflicts(ctx context.Context, req MemoryConflictsScanRequest) (*MemoryConflictsScanResponse, error) {
	if db == nil {
		return nil, fmt.Errorf("memory_conflicts_scan: nil db")
	}
	var since time.Time
	if s := strings.TrimSpace(req.Since); s != "" {
		parsed, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return nil, fmt.Errorf("memory_conflicts_scan: invalid since %q (want RFC 3339): %w", s, err)
		}
		since = parsed.UTC()
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultConflictScanLimit
	}
	if limit > maxConflictScanLimit {
		limit = maxConflictScanLimit
	}
	maxPerMem := req.MaxCandidatesPerMemory
	if maxPerMem <= 0 {
		maxPerMem = defaultMaxCandidatesPerMemory
	}
	maxFallback := req.MaxFallbackMemories
	if maxFallback <= 0 {
		maxFallback = defaultMaxFallbackMemories
	}

	judge := req.Judge
	if judge == nil {
		judge = db.MemoryConflictJudge()
	}

	allRows, err := db.ListAllMemories(ctx)
	if err != nil {
		return nil, fmt.Errorf("memory_conflicts_scan: list memories: %w", err)
	}

	scopeFilter := strings.TrimSpace(req.Scope)
	userFilter := strings.TrimSpace(req.UserID)
	nsFilter := strings.TrimSpace(req.Namespace)
	if nsFilter != "" {
		nsFilter = normalizeMemoryNamespace(nsFilter)
	}
	callerScope, hasCallerScope := callerScopeOf(ctx)

	active := make(map[string]activeMemoryEntry, len(allRows))
	newMems := make([]activeMemoryEntry, 0, len(allRows))
	for _, rec := range allRows {
		if memorySuperseded(rec) {
			continue
		}
		bucket := MemoryBucket{
			UserID:    rec.UserID,
			Scope:     rec.Scope,
			Namespace: normalizeMemoryNamespace(rec.Namespace),
		}
		if hasCallerScope && callerScope.Memory != nil && !callerScope.Memory(bucket) {
			continue
		}
		if scopeFilter != "" && bucket.Scope != scopeFilter {
			continue
		}
		if userFilter != "" && bucket.UserID != userFilter {
			continue
		}
		if nsFilter != "" && bucket.Namespace != nsFilter {
			continue
		}
		entry := activeMemoryEntry{rec: rec, bucket: bucket}
		active[rec.ID] = entry
		if since.IsZero() || !rec.CreatedAt.UTC().Before(since) {
			newMems = append(newMems, entry)
		}
	}
	// Newest first so recent writes are always inspected within the cap.
	sort.Slice(newMems, func(i, j int) bool {
		if !newMems[i].rec.CreatedAt.Equal(newMems[j].rec.CreatedAt) {
			return newMems[i].rec.CreatedAt.After(newMems[j].rec.CreatedAt)
		}
		return newMems[i].rec.ID > newMems[j].rec.ID
	})

	resp := &MemoryConflictsScanResponse{
		ScannedMemories: len(newMems),
		DryRun:          req.DryRun,
		JudgeWired:      judge != nil,
		Findings:        []MemoryConflictFinding{},
	}
	if len(newMems) == 0 || len(active) < 2 {
		return resp, nil
	}

	newSet := make(map[string]bool, len(newMems))
	for _, m := range newMems {
		newSet[m.rec.ID] = true
	}

	decidedPairs, err := db.loadDecidedConflictPairs(ctx)
	if err != nil {
		return nil, fmt.Errorf("memory_conflicts_scan: load prior reviews: %w", err)
	}

	seenPairs := map[string]bool{}
	candidates := make([]MemoryConflictCandidate, 0, min(limit, len(newMems)*2))
	addCandidate := func(a, b activeMemoryEntry, source string, relType string, shared []string, score float64) bool {
		if a.rec.ID == b.rec.ID || a.bucket != b.bucket {
			return false
		}
		if !newSet[a.rec.ID] && !newSet[b.rec.ID] {
			return false
		}
		pk := canonicalMemoryPairKey(a.rec.ID, b.rec.ID)
		if decidedPairs[pk] {
			if !seenPairs[pk] {
				seenPairs[pk] = true
				resp.SkippedDecided++
			}
			return false
		}
		if seenPairs[pk] {
			return false
		}
		seenPairs[pk] = true

		oldRec, newRec := orderMemoryPair(a.rec, b.rec)
		candidates = append(candidates, MemoryConflictCandidate{
			OldMemory:      oldRec,
			NewMemory:      newRec,
			Source:         source,
			RelationType:   relType,
			SharedEntities: shared,
			Score:          score,
		})
		return true
	}

	// Tier 1: single_valued_unenforced pairs on ontology single-valued link types.
	if err := db.collectSingleValuedConflictCandidates(ctx, req.SingleValued, active, func(a, b activeMemoryEntry, relType string) {
		if addCandidate(a, b, CandidateSourceSingleValued, relType, nil, 1.0) {
			resp.CandidatesSingleValued++
		}
	}); err != nil {
		return nil, fmt.Errorf("memory_conflicts_scan: single-valued tier: %w", err)
	}

	// Tier 2: shared entities (memory: -> mentions -> entity -> mentions -> memory:).
	memHasEntity, err := db.collectSharedEntityCandidates(ctx, active, newMems, maxPerMem, func(a, b activeMemoryEntry, shared []string, score float64) {
		if addCandidate(a, b, CandidateSourceSharedEntities, "", shared, score) {
			resp.CandidatesSharedEntities++
		}
	})
	if err != nil {
		return nil, fmt.Errorf("memory_conflicts_scan: shared-entity tier: %w", err)
	}

	// Tier 3: lexical/vector SearchMemory fallback, capped, ONLY for memories
	// with no entity mentions.
	fallbackRun := 0
	for _, m := range newMems {
		if memHasEntity[m.rec.ID] {
			continue
		}
		if fallbackRun >= maxFallback {
			break
		}
		query := strings.TrimSpace(m.rec.Content)
		if query == "" {
			continue
		}
		fallbackRun++
		sr, err := db.SearchMemory(ctx, MemorySearchRequest{
			Query:     query,
			Scope:     m.bucket.Scope,
			UserID:    m.bucket.UserID,
			Namespace: m.bucket.Namespace,
			TopK:      maxPerMem + 2,
		})
		if err != nil || sr == nil {
			continue
		}
		addedForMem := 0
		for _, hit := range sr.Results {
			if addedForMem >= maxPerMem {
				break
			}
			other, ok := active[hit.Memory.ID]
			if !ok || other.rec.ID == m.rec.ID {
				continue
			}
			if addCandidate(m, other, CandidateSourceSimilarity, "", nil, hit.Score) {
				resp.CandidatesSimilarity++
				addedForMem++
			}
		}
	}

	// Apply limit after tier ordering (Tier 1 -> Tier 2 -> Tier 3).
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}

	now := time.Now().UTC()
	var reviewNodes []*graph.GraphNode

	for _, cand := range candidates {
		pk := canonicalMemoryPairKey(cand.OldMemory.ID, cand.NewMemory.ID)
		finding := MemoryConflictFinding{
			PairKey:        pk,
			OldMemoryID:    cand.OldMemory.ID,
			NewMemoryID:    cand.NewMemory.ID,
			OldExcerpt:     clipReviewExcerpt(cand.OldMemory.Content, 140),
			NewExcerpt:     clipReviewExcerpt(cand.NewMemory.Content, 140),
			OldCreatedAt:   formatOptionalTime(cand.OldMemory.CreatedAt),
			NewCreatedAt:   formatOptionalTime(cand.NewMemory.CreatedAt),
			Source:         cand.Source,
			SharedEntities: cand.SharedEntities,
			RelationType:   cand.RelationType,
			Score:          math.Round(cand.Score*1000) / 1000,
		}

		shouldRaise := false
		if judge != nil {
			resp.JudgeCalls++
			j, err := judge.Judge(ctx, cand)
			if err != nil {
				return nil, fmt.Errorf("memory_conflicts_scan: judge pair %s: %w", pk, err)
			}
			finding.Verdict = j.Verdict
			finding.Recommendation = j.Recommendation
			finding.Reason = strings.TrimSpace(j.Reason)
			if j.Verdict != "" && j.Verdict != ConflictVerdictCompatible {
				shouldRaise = true
			}
		} else if cand.Source == CandidateSourceSingleValued {
			// Deterministic single-valued conflicts have a clear schema reason
			// even when no LLM judge is wired.
			finding.Reason = fmt.Sprintf("Both memories assert live values for single-valued relation %q.", cand.RelationType)
			shouldRaise = true
		}

		if shouldRaise && !req.DryRun {
			reviewID := conflictPairReviewNodeID(pk)
			node, err := db.buildPairConflictReviewNode(ctx, reviewID, pk, cand, finding, judge != nil, now)
			if err != nil {
				return nil, err
			}
			reviewNodes = append(reviewNodes, node)
			finding.ReviewID = reviewID
			finding.Raised = true
		}
		resp.Findings = append(resp.Findings, finding)
	}

	if len(reviewNodes) > 0 {
		if err := db.graph.InitGraphSchema(ctx); err != nil {
			return nil, fmt.Errorf("memory_conflicts_scan: init graph schema: %w", err)
		}
		res, err := db.graph.UpsertNodesBatch(ctx, reviewNodes)
		if err != nil {
			return nil, fmt.Errorf("memory_conflicts_scan: upsert review nodes: %w", err)
		}
		if err := res.Err(); err != nil {
			return nil, fmt.Errorf("memory_conflicts_scan: %w", err)
		}
		resp.Raised = res.SuccessCount
	}

	return resp, nil
}

// ResolveMemoryConflict accepts or rejects a conflict finding. Accepting writes
// the #229 supersede chain; rejecting records the decision so future scans skip
// the same pair.
func (db *DB) ResolveMemoryConflict(ctx context.Context, req MemoryConflictResolveRequest) (*MemoryConflictResolveResponse, error) {
	if db == nil {
		return nil, fmt.Errorf("memory_conflict_resolve: nil db")
	}
	decision := strings.ToLower(strings.TrimSpace(req.Decision))
	if decision != "accept" && decision != "reject" {
		return nil, fmt.Errorf("memory_conflict_resolve: decision must be \"accept\" or \"reject\", got %q", req.Decision)
	}

	reviewID := strings.TrimSpace(req.ReviewID)
	oldID := strings.TrimSpace(req.OldMemoryID)
	newID := strings.TrimSpace(req.NewMemoryID)

	var existingNode *graph.GraphNode
	if reviewID != "" {
		if err := db.graph.InitGraphSchema(ctx); err != nil {
			return nil, fmt.Errorf("memory_conflict_resolve: init graph schema: %w", err)
		}
		node, err := db.graph.GetNode(ctx, reviewID)
		if err != nil {
			return nil, fmt.Errorf("memory_conflict_resolve: review %q not found: %w", reviewID, err)
		}
		existingNode = node
		if oldID == "" {
			oldID = firstNonEmpty(
				stringProp(node.Properties, "old_memory_id"),
				targetMemoryIDFromReview(node.Properties),
			)
		}
		if newID == "" {
			newID = firstNonEmpty(
				stringProp(node.Properties, "new_memory_id"),
				firstStringFromProp(node.Properties, "closing_memory_ids"),
			)
		}
	}

	if oldID == "" || newID == "" {
		return nil, fmt.Errorf("memory_conflict_resolve: old_memory_id and new_memory_id are required (directly or on review_id)")
	}
	if oldID == newID {
		return nil, fmt.Errorf("memory_conflict_resolve: old_memory_id and new_memory_id must differ")
	}

	oldRow, err := db.loadMemoryRow(ctx, oldID)
	if err != nil {
		return nil, fmt.Errorf("memory_conflict_resolve: old memory %q: %w", oldID, err)
	}
	newRow, err := db.loadMemoryRow(ctx, newID)
	if err != nil {
		return nil, fmt.Errorf("memory_conflict_resolve: new memory %q: %w", newID, err)
	}

	// Confined keys can only resolve memories inside their permitted buckets.
	if scope, ok := callerScopeOf(ctx); ok && scope.Memory != nil {
		for _, row := range []*memoryRow{oldRow, newRow} {
			bucket := MemoryBucket{
				UserID:    row.record.UserID,
				Scope:     row.record.Scope,
				Namespace: normalizeMemoryNamespace(row.record.Namespace),
			}
			if !scope.Memory(bucket) {
				return nil, errMemoryBucketWithheld
			}
		}
	}

	pk := canonicalMemoryPairKey(oldID, newID)
	if reviewID == "" {
		reviewID = conflictPairReviewNodeID(pk)
	}
	actor := firstNonEmpty(strings.TrimSpace(req.Actor), "reviewer")
	reason := strings.TrimSpace(req.Reason)

	out := &MemoryConflictResolveResponse{
		ReviewID: reviewID,
		PairKey:  pk,
		Decision: decision,
	}

	state := StateConflictRejected
	switch decision {
	case "accept":
		state = StateConflictAccepted
		action := strings.ToLower(strings.TrimSpace(req.Action))
		if action == "" {
			action = string(ConflictRecommendKeepNew)
		}
		out.Action = action
		switch MemoryConflictRecommendation(action) {
		case ConflictRecommendKeepNew:
			if err := db.markMemoriesSuperseded(ctx, newID, []string{oldID}); err != nil {
				return nil, fmt.Errorf("memory_conflict_resolve: supersede %s by %s: %w", oldID, newID, err)
			}
			out.KeptMemoryID = newID
			out.SupersededIDs = []string{oldID}
			if reason == "" {
				reason = fmt.Sprintf("Accepted conflict review (keep_new): %s supersedes %s.", newID, oldID)
			}
		case ConflictRecommendKeepOld:
			if err := db.markMemoriesSuperseded(ctx, oldID, []string{newID}); err != nil {
				return nil, fmt.Errorf("memory_conflict_resolve: supersede %s by %s: %w", newID, oldID, err)
			}
			out.KeptMemoryID = oldID
			out.SupersededIDs = []string{newID}
			if reason == "" {
				reason = fmt.Sprintf("Accepted conflict review (keep_old): %s supersedes %s.", oldID, newID)
			}
		case ConflictRecommendMerge:
			mergedContent := strings.TrimSpace(req.MergedContent)
			if mergedContent == "" {
				return nil, fmt.Errorf("memory_conflict_resolve: merged_content is required when action is \"merge\"")
			}
			mergedID := strings.TrimSpace(req.MergedMemoryID)
			if mergedID == "" {
				mergedID = "merged:" + shortHashHex(pk+":"+time.Now().UTC().Format(time.RFC3339Nano))
			}
			saveReq := MemorySaveRequest{
				MemoryID:   mergedID,
				UserID:     newRow.record.UserID,
				Scope:      newRow.record.Scope,
				Namespace:  newRow.record.Namespace,
				Content:    mergedContent,
				Supersedes: []string{oldID, newID},
			}
			if _, err := db.SaveMemory(ctx, saveReq); err != nil {
				return nil, fmt.Errorf("memory_conflict_resolve: save merged memory: %w", err)
			}
			out.KeptMemoryID = mergedID
			out.MergedMemoryID = mergedID
			out.SupersededIDs = []string{oldID, newID}
			if reason == "" {
				reason = fmt.Sprintf("Accepted conflict review (merge): %s supersedes %s and %s.", mergedID, oldID, newID)
			}
		default:
			return nil, fmt.Errorf("memory_conflict_resolve: unknown action %q (want keep_new, keep_old, or merge)", action)
		}
	case "reject":
		if reason == "" {
			reason = fmt.Sprintf("Rejected conflict review for pair (%s, %s); will not raise again.", oldID, newID)
		}
	}

	now := time.Now().UTC()
	props := map[string]interface{}{}
	content := fmt.Sprintf("Resolved conflict review (%s) for memories %q and %q: %s", decision, oldID, newID, reason)
	if existingNode != nil {
		for k, v := range existingNode.Properties {
			props[k] = v
		}
		if strings.TrimSpace(existingNode.Content) != "" {
			content = existingNode.Content
		}
	}
	meta := map[string]string{
		KeySource:   "memory:" + oldID,
		KeyProducer: ProducerHuman,
		KeyGrade:    GradeVerified,
		KeyState:    state,
		KeyAt:       now.Format(time.RFC3339),
		KeyBy:       actor,
		KeyWhy:      reason,
	}
	if err := ValidateContract(meta); err != nil {
		return nil, fmt.Errorf("memory_conflict_resolve: %w", err)
	}
	for k, v := range meta {
		props[k] = v
	}
	props["pair_key"] = pk
	props["old_memory_id"] = oldID
	props["new_memory_id"] = newID
	props["resolution"] = decision
	if out.Action != "" {
		props["resolution_action"] = out.Action
	}

	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return nil, fmt.Errorf("memory_conflict_resolve: init graph schema: %w", err)
	}
	vector, err := db.decisionVector(ctx, content)
	if err != nil {
		return nil, fmt.Errorf("memory_conflict_resolve: vector: %w", err)
	}
	if err := db.graph.UpsertNode(ctx, &graph.GraphNode{
		ID:         reviewID,
		Vector:     vector,
		Content:    content,
		NodeType:   ConflictReviewNodeType,
		Properties: props,
	}); err != nil {
		return nil, fmt.Errorf("memory_conflict_resolve: update review node: %w", err)
	}
	return out, nil
}

func (db *DB) loadDecidedConflictPairs(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return out, nil
	}
	pairExpr := db.Dialect().JSONTextGuarded("properties", "pair_key")
	stateExpr := db.Dialect().JSONTextGuarded("properties", KeyState)
	rows, err := db.query(ctx, `
		SELECT `+pairExpr+`, `+stateExpr+`
		FROM graph_nodes
		WHERE node_type = ? AND `+pairExpr+` IS NOT NULL`,
		ConflictReviewNodeType)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var pk, state string
		if err := rows.Scan(&pk, &state); err != nil {
			return nil, err
		}
		if pk != "" {
			out[pk] = true
		}
	}
	return out, rows.Err()
}

func (db *DB) collectSingleValuedConflictCandidates(
	ctx context.Context,
	extraSingleValued []string,
	active map[string]activeMemoryEntry,
	emit func(a, b activeMemoryEntry, relType string),
) error {
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return nil
	}
	svTypes := map[string]bool{}
	if schema, err := db.loadActiveOntologySchema(ctx); err == nil && schema != nil {
		for _, link := range schema.LinkTypes {
			if link.A.Cardinality == OntologyCardinalityOne || link.B.Cardinality == OntologyCardinalityOne {
				if name := strings.TrimSpace(link.APIName); name != "" {
					svTypes[name] = true
					svTypes[normalizeOntologyLabel(name)] = true
				}
			}
		}
	}
	for _, r := range extraSingleValued {
		if r = strings.TrimSpace(r); r != "" {
			svTypes[r] = true
			svTypes[normalizeOntologyLabel(r)] = true
		}
	}
	if len(svTypes) == 0 {
		return nil
	}

	types := make([]string, 0, len(svTypes))
	for t := range svTypes {
		types = append(types, t)
	}
	sort.Strings(types)

	marks := make([]string, len(types))
	args := make([]any, len(types))
	for i, t := range types {
		marks[i], args[i] = "?", t
	}
	closedMarker := db.Dialect().JSONTextGuarded("properties", "valid_to")
	rows, err := db.query(ctx, `
		SELECT from_node_id, to_node_id, edge_type, COALESCE(properties, '')
		FROM graph_edges
		WHERE edge_type IN (`+strings.Join(marks, ",")+`)
		  AND `+closedMarker+` IS NULL
		ORDER BY from_node_id, edge_type, to_node_id`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	type groupKey struct {
		from     string
		edgeType string
	}
	type edgeSupport struct {
		toNodeID string
		memIDs   []string
	}
	groups := map[groupKey][]edgeSupport{}
	var groupOrder []groupKey

	for rows.Next() {
		var fromID, toID, edgeType, propsRaw string
		if err := rows.Scan(&fromID, &toID, &edgeType, &propsRaw); err != nil {
			return err
		}
		if propsRaw == "" {
			continue
		}
		var props map[string]any
		if err := json.Unmarshal([]byte(propsRaw), &props); err != nil {
			continue
		}
		var mems []string
		for _, cid := range stringsFromAny(props["chunk_ids"]) {
			if memID, ok := memoryIDFromGraphNode(cid); ok {
				if _, isLive := active[memID]; isLive {
					mems = append(mems, memID)
				}
			}
		}
		if len(mems) == 0 {
			continue
		}
		k := groupKey{from: fromID, edgeType: edgeType}
		if _, exists := groups[k]; !exists {
			groupOrder = append(groupOrder, k)
		}
		groups[k] = append(groups[k], edgeSupport{toNodeID: toID, memIDs: mems})
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, k := range groupOrder {
		items := groups[k]
		if len(items) < 2 {
			continue
		}
		for i := 0; i < len(items); i++ {
			for j := i + 1; j < len(items); j++ {
				if items[i].toNodeID == items[j].toNodeID {
					continue
				}
				for _, mA := range items[i].memIDs {
					for _, mB := range items[j].memIDs {
						emit(active[mA], active[mB], k.edgeType)
					}
				}
			}
		}
	}
	return nil
}

func (db *DB) collectSharedEntityCandidates(
	ctx context.Context,
	active map[string]activeMemoryEntry,
	newMems []activeMemoryEntry,
	maxPerMem int,
	emit func(a, b activeMemoryEntry, shared []string, score float64),
) (map[string]bool, error) {
	memHasEntity := make(map[string]bool, len(active))
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return memHasEntity, nil
	}

	// Range scan on from_node_id ('memory:%') so chunk mentions are never read.
	rows, err := db.query(ctx, `
		SELECT e.from_node_id, e.to_node_id, COALESCE(n.node_type, ''), COALESCE(`+db.Dialect().JSONTextGuarded("n.properties", "name")+`, '')
		FROM graph_edges e
		LEFT JOIN graph_nodes n ON n.id = e.to_node_id
		WHERE e.edge_type = 'mentions'
		  AND e.from_node_id >= 'memory:'
		  AND e.from_node_id < 'memory;'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	memEntities := map[string][]string{}
	entityMems := map[string][]string{}
	entityType := map[string]string{}
	entityName := map[string]string{}
	seenEdge := map[[2]string]bool{}

	for rows.Next() {
		var fromID, toID, nType, nName string
		if err := rows.Scan(&fromID, &toID, &nType, &nName); err != nil {
			return nil, err
		}
		memID, ok := memoryIDFromGraphNode(fromID)
		if !ok {
			continue
		}
		if _, isLive := active[memID]; !isLive {
			continue
		}
		key := [2]string{memID, toID}
		if seenEdge[key] {
			continue
		}
		seenEdge[key] = true
		memHasEntity[memID] = true
		memEntities[memID] = append(memEntities[memID], toID)
		entityMems[toID] = append(entityMems[toID], memID)
		if nType != "" {
			entityType[toID] = nType
		}
		if nName != "" {
			entityName[toID] = nName
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	totalWithEntities := len(memEntities)
	if totalWithEntities < 2 {
		return memHasEntity, nil
	}

	type scoredNeighbor struct {
		memID      string
		score      float64
		shared     []string
		nonHubHits int
	}

	for _, nm := range newMems {
		ents := memEntities[nm.rec.ID]
		if len(ents) == 0 {
			continue
		}
		neighbors := map[string]*scoredNeighbor{}
		for _, eid := range ents {
			peers := entityMems[eid]
			df := len(peers)
			if df < 2 {
				continue
			}
			isProject := strings.EqualFold(entityType[eid], "project")
			isHub := (isProject && df > conflictEntityHubOnlyProjectMin) || df > conflictEntityHubGenericMinDF
			idf := math.Log(1.0 + float64(totalWithEntities)/float64(df))
			if isProject && df > conflictEntityHubProjectMinDF {
				idf *= 0.15
			}
			label := entityName[eid]
			if label == "" {
				label = strings.TrimPrefix(eid, "entity:")
			}
			for _, peerID := range peers {
				if peerID == nm.rec.ID {
					continue
				}
				peer, ok := active[peerID]
				if !ok || peer.bucket != nm.bucket {
					continue
				}
				sn := neighbors[peerID]
				if sn == nil {
					sn = &scoredNeighbor{memID: peerID}
					neighbors[peerID] = sn
				}
				sn.score += idf
				sn.shared = append(sn.shared, label)
				if !isHub {
					sn.nonHubHits++
				}
			}
		}
		if len(neighbors) == 0 {
			continue
		}

		ranked := make([]*scoredNeighbor, 0, len(neighbors))
		for _, sn := range neighbors {
			// On large brains, sharing only a single high-degree hub (e.g. a
			// project node mentioned by hundreds of memories) is too broad to
			// constitute a candidate pair on its own.
			if sn.nonHubHits == 0 && len(sn.shared) == 1 {
				continue
			}
			sort.Strings(sn.shared)
			ranked = append(ranked, sn)
		}
		sort.Slice(ranked, func(i, j int) bool {
			if ranked[i].score != ranked[j].score {
				return ranked[i].score > ranked[j].score
			}
			a := active[ranked[i].memID].rec
			b := active[ranked[j].memID].rec
			if !a.CreatedAt.Equal(b.CreatedAt) {
				return a.CreatedAt.After(b.CreatedAt)
			}
			return a.ID > b.ID
		})
		if len(ranked) > maxPerMem {
			ranked = ranked[:maxPerMem]
		}
		for _, sn := range ranked {
			emit(nm, active[sn.memID], sn.shared, sn.score)
		}
	}

	return memHasEntity, nil
}

func (db *DB) buildPairConflictReviewNode(
	ctx context.Context,
	reviewID, pairKey string,
	cand MemoryConflictCandidate,
	finding MemoryConflictFinding,
	judged bool,
	at time.Time,
) (*graph.GraphNode, error) {
	producer := ProducerCompiled
	if judged {
		producer = ProducerLLMExtract
	}
	why := finding.Reason
	if why == "" {
		why = fmt.Sprintf("Potential %s between memory %q and memory %q (%s).",
			firstNonEmpty(string(finding.Verdict), "conflict"), cand.OldMemory.ID, cand.NewMemory.ID, cand.Source)
	}
	if finding.Verdict != "" {
		prefix := fmt.Sprintf("[%s", finding.Verdict)
		if finding.Recommendation != "" {
			prefix += " · recommend " + string(finding.Recommendation)
		}
		prefix += "] "
		if !strings.HasPrefix(why, "[") {
			why = prefix + why
		}
	}

	meta := map[string]string{
		KeySource:   "memory:" + cand.OldMemory.ID,
		KeyProducer: producer,
		KeyGrade:    GradeHeld,
		KeyState:    StateNeedsReviewConflict,
		KeyAt:       at.Format(time.RFC3339),
		KeyWhy:      why,
	}
	if err := ValidateContract(meta); err != nil {
		return nil, fmt.Errorf("memory_conflicts_scan: %w", err)
	}

	content := fmt.Sprintf("Memory conflict (%s): %q vs %q — old: %s | new: %s",
		firstNonEmpty(string(finding.Verdict), cand.Source),
		cand.OldMemory.ID, cand.NewMemory.ID,
		finding.OldExcerpt, finding.NewExcerpt)

	props := map[string]interface{}{
		"pair_key":         pairKey,
		"old_memory_id":    cand.OldMemory.ID,
		"new_memory_id":    cand.NewMemory.ID,
		"candidate_source": cand.Source,
	}
	if finding.Verdict != "" {
		props["verdict"] = string(finding.Verdict)
	}
	if finding.Recommendation != "" {
		props["recommendation"] = string(finding.Recommendation)
	}
	if cand.RelationType != "" {
		props["relation_type"] = cand.RelationType
	}
	if len(cand.SharedEntities) > 0 {
		props["shared_entities"] = cand.SharedEntities
	}
	for k, v := range meta {
		props[k] = v
	}

	vector, err := db.decisionVector(ctx, content)
	if err != nil {
		return nil, fmt.Errorf("memory_conflicts_scan: vector: %w", err)
	}
	return &graph.GraphNode{
		ID:         reviewID,
		Vector:     vector,
		Content:    content,
		NodeType:   ConflictReviewNodeType,
		Properties: props,
	}, nil
}

func canonicalMemoryPairKey(a, b string) string {
	if a > b {
		a, b = b, a
	}
	return a + "\x00" + b
}

func orderMemoryPair(a, b MemoryRecord) (oldRec, newRec MemoryRecord) {
	if a.CreatedAt.Before(b.CreatedAt) {
		return a, b
	}
	if b.CreatedAt.Before(a.CreatedAt) {
		return b, a
	}
	if a.ID <= b.ID {
		return a, b
	}
	return b, a
}

func conflictPairReviewNodeID(pairKey string) string {
	return ConflictReviewIDPrefix + "pair:" + shortHashHex(pairKey)
}

func shortHashHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:16]
}

func clipReviewExcerpt(text string, maxRunes int) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	return string(runes[:maxRunes-1]) + "…"
}

func formatOptionalTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func stringProp(props map[string]interface{}, key string) string {
	if props == nil {
		return ""
	}
	s, _ := props[key].(string)
	return strings.TrimSpace(s)
}

func firstStringFromProp(props map[string]interface{}, key string) string {
	if props == nil {
		return ""
	}
	vals := stringsFromAny(props[key])
	if len(vals) == 0 {
		return ""
	}
	return strings.TrimSpace(vals[0])
}

func targetMemoryIDFromReview(props map[string]interface{}) string {
	if stringProp(props, "target_kind") == "memory" {
		return stringProp(props, "target_id")
	}
	return ""
}
