package cortexdb

import "context"

func memoryConflictToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        "memory_conflicts_scan",
			Description: "Scan current memories for potential updates without supersedes, contradictions, or duplicates, and raise confirmed findings into contract_needs_attention for review. Never supersedes or deletes memories automatically. Candidates are gathered in order: (1) live single-valued ontology edges with two current values, (2) shared graph entities weighted by rarity, and (3) lexical/vector SearchMemory fallback capped for entity-less memories only. Without a wired MemoryConflictJudge, candidates are returned unlabelled (only deterministic single-valued conflicts are raised when dry_run is false).",
			Mutates:     true,
			Idempotent:  true,
			InputSchema: toolObjectSchema(
				nil,
				map[string]any{
					"since":                     toolStringSchema("Optional RFC 3339 timestamp; only memories created at or after this instant are scanned as new."),
					"scope":                     toolEnumSchema("Optional memory scope filter.", MemoryScopeGlobal, MemoryScopeUser, MemoryScopeSession),
					"user_id":                   toolStringSchema("Optional user ID filter."),
					"namespace":                 toolStringSchema("Optional memory namespace filter."),
					"single_valued":             toolStringArraySchema("Optional extra relation types to check as single-valued in addition to the active ontology."),
					"dry_run":                   toolBooleanSchema("When true, report candidates and judge verdicts without writing any held ConflictReview nodes."),
					"limit":                     toolIntegerSchema("Maximum findings to return (default 50, max 500)."),
					"max_candidates_per_memory": toolIntegerSchema("Maximum shared-entity or similarity candidates kept per new memory (default 5)."),
					"max_fallback_memories":     toolIntegerSchema("Maximum entity-less memories that run the similarity fallback in one scan (default 100)."),
				},
			),
		},
		{
			Name:        "memory_conflict_resolve",
			Description: "Accept or reject a memory conflict finding from contract_needs_attention or memory_conflicts_scan. Accepting writes the supersede chain (keep_new, keep_old, or merge) and marks the review resolved. Rejecting records the decision so the same pair is not raised again.",
			Mutates:     true,
			Destructive: true,
			InputSchema: toolObjectSchema(
				[]string{"decision"},
				map[string]any{
					"review_id":        toolStringSchema("ConflictReview node ID from contract_needs_attention or memory_conflicts_scan."),
					"old_memory_id":    toolStringSchema("Older memory ID (optional when review_id already carries it)."),
					"new_memory_id":    toolStringSchema("Newer memory ID (optional when review_id already carries it)."),
					"decision":         toolEnumSchema("Whether to accept or reject the conflict finding.", "accept", "reject"),
					"action":           toolEnumSchema("For decision=accept: keep_new (default), keep_old, or merge.", string(ConflictRecommendKeepNew), string(ConflictRecommendKeepOld), string(ConflictRecommendMerge)),
					"merged_content":   toolStringSchema("Merged memory text, required when decision=accept and action=merge."),
					"merged_memory_id": toolStringSchema("Optional explicit ID for the merged memory when action=merge."),
					"actor":            toolStringSchema("Who made this review decision (default reviewer)."),
					"reason":           toolStringSchema("Optional reason recorded on the resolved review."),
				},
			),
		},
	}
}

// ScanMemoryConflictsTool answers memory_conflicts_scan.
func (db *DB) ScanMemoryConflictsTool(ctx context.Context, req MemoryConflictsScanRequest) (*MemoryConflictsScanResponse, error) {
	return db.ScanMemoryConflicts(ctx, req)
}

// ResolveMemoryConflictTool answers memory_conflict_resolve.
func (db *DB) ResolveMemoryConflictTool(ctx context.Context, req MemoryConflictResolveRequest) (*MemoryConflictResolveResponse, error) {
	return db.ResolveMemoryConflict(ctx, req)
}
