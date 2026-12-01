package cortexdb

func toolRetrievalPlanSchema(description string) map[string]any {
	return map[string]any{
		"type":        "object",
		"description": description,
		"properties": map[string]any{
			"query":             toolStringSchema("Canonical query text for this search plan."),
			"keywords":          toolStringArraySchema("Expanded keywords, aliases, synonyms, abbreviations, and multilingual terms."),
			"alternate_queries": toolStringArraySchema("Alternate phrasings generated from the same goal."),
			"entity_names":      toolStringArraySchema("Structured entity hints to enable graph-aware retrieval."),
			"retrieval_mode":    toolEnumSchema("Preferred retrieval strategy.", RetrievalModeAuto, RetrievalModeLexical, RetrievalModeGraph, RetrievalModePPR),
			"filters":           toolRetrievalFiltersSchema(),
		},
	}
}

func toolRetrievalFiltersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"collection":    toolStringSchema("Optional collection override for this search plan."),
			"document_ids":  toolStringArraySchema("Optional list of document IDs to keep in scope."),
			"review_status": toolStringSchema("Documents only: memories ignore it. Optional review status to keep: proposed, accepted or rejected (accepted also keeps documents with no status); any other value keeps nothing. Left out, every document is served, unless the server runs with the review gate on (CORTEXDB_REVIEW_GATE=1), which hides proposed and rejected ones. Set to proposed to list what waits for review. " + ReviewGateNote),
			"user_id":       toolStringSchema("Optional user ID filter for memory search."),
			"session_id":    toolStringSchema("Optional session ID filter for memory search."),
			"scope":         toolEnumSchema("Optional memory scope.", MemoryScopeGlobal, MemoryScopeUser, MemoryScopeSession),
			"namespace":     toolStringSchema("Optional memory namespace filter."),
			"metadata": map[string]any{
				"type": "object",
				"description": "Documents only. knowledge_search and the knowledge side of a recall apply it to the passages of every lane (a recall's graph facts and profiles are not filtered, as with document_ids); memory_search applies it to the document passages its graph walk crosses; search_text and search_graphrag_lexical refuse it. Memories ignore it. Keeps the documents whose metadata it admits, before any passage is ranked. " +
					`A node is one comparison, {"key": k, "eq": v}, {"key": k, "ne": v} (a document without k also passes), {"key": k, "in": [v, ...]} or {"key": k, "exists": true|false}, ` +
					`or one of {"and": [nodes]}, {"or": [nodes]}, {"not": node}. Keys are top-level names of A-Z a-z 0-9 _ -; values compare as text: document writes store strings, which match alike on every store, while a number, boolean or object another writer stored compares in the store's own text form, which SQLite and PostgreSQL write differently; a JSON null counts as absent. No null and no empty list. ` +
					`Example: {"and": [{"key": "theme", "in": ["security", "deployment"]}, {"not": {"key": "status", "eq": "replaced"}}]}. At most 8 levels, 64 nodes and 256 values in all.`,
			},
		},
	}
}
