package cortexdb

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"

	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// Graph-driven lexical query expansion using stored entity aliases and
// equivalence edges (no hardcoded synonym word lists).
//
// In no-embedder / lexical mode, a user asking about "SDS" misses documents
// written after it was renamed to "Haify", and vice versa. CortexDB already
// stores both signals in the graph:
//   1. Entity `aliases` properties (from merge_entities / entity resolution),
//      indexed by idx_graph_nodes_aliased.
//   2. Equivalence relations (`renamed_to`, `same_as`, `alias_of`, `aka`,
//      `also_known_as`) between entity:* nodes.
//
// The bidirectional lookup map is cached in memory on DB keyed by the graph
// version state (graphAnswerState), so steady-state lexical queries pay an
// O(tokens) map lookup and zero SQL or JSON overhead until the graph changes.
// Confined keys skip this expansion so tenant boundaries stay intact.

const (
	maxLexicalAliasExpansions = 8
	maxLexicalAliasNGram      = 3
)

type lexicalAliasCache struct {
	mu             sync.RWMutex
	edgeIndexReady bool
	valid          bool
	state          graphAnswerState
	idx            *lexicalAliasIndex
}

// ensureLexicalAliasEdgeIndex installs the lowercase expression index on
// graph_edges(LOWER(edge_type)) once per SQLite DB so case-insensitive
// equivalence-edge lookups seek an index instead of scanning graph_edges.
func (db *DB) ensureLexicalAliasEdgeIndex(ctx context.Context) {
	if d := db.Dialect(); d != nil && d.Kind() == sqldialect.Postgres {
		return
	}
	c := &db.lexicalAliases
	c.mu.RLock()
	ready := c.edgeIndexReady
	c.mu.RUnlock()
	if ready {
		return
	}
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return
	}
	if _, err := db.exec(ctx, `CREATE INDEX IF NOT EXISTS idx_edges_type_lower ON graph_edges(LOWER(edge_type))`); err != nil {
		return
	}
	c.mu.Lock()
	c.edgeIndexReady = true
	c.mu.Unlock()
}

type lexicalAliasIndex struct {
	// byKey maps entityAliasKey(name) -> distinct equivalent display names
	// (sorted for deterministic expansion). Read-only once built.
	byKey map[string][]string
}

func (db *DB) loadLexicalAliasIndex(ctx context.Context) (*lexicalAliasIndex, error) {
	compute := func() (*lexicalAliasIndex, error) {
		groups := make(map[string]map[string]string) // key -> (otherKey -> displayName)
		linkGroup := func(names []string) {
			type item struct {
				key  string
				name string
			}
			uniq := make([]item, 0, len(names))
			seen := make(map[string]struct{}, len(names))
			for _, raw := range names {
				name := strings.TrimSpace(raw)
				key := entityAliasKey(name)
				if key == "" {
					continue
				}
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
				uniq = append(uniq, item{key: key, name: name})
			}
			if len(uniq) < 2 {
				return
			}
			for _, a := range uniq {
				m := groups[a.key]
				if m == nil {
					m = make(map[string]string, len(uniq)-1)
					groups[a.key] = m
				}
				for _, b := range uniq {
					if a.key == b.key {
						continue
					}
					if _, exists := m[b.key]; !exists {
						m[b.key] = b.name
					}
				}
			}
		}

		// 1. Entity nodes with stored aliases property (uses idx_graph_nodes_aliased).
		d := db.Dialect()
		aliasSQL := `SELECT id, COALESCE(content, ''), properties FROM graph_nodes WHERE ` +
			sqldialect.PrefixRangeClause(d, "id", EntityNodeIDPrefix) +
			` AND properties LIKE '%"aliases"%' ORDER BY id`
		rows, err := db.query(ctx, aliasSQL)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, content, properties string
			if err := rows.Scan(&id, &content, &properties); err != nil {
				_ = rows.Close()
				return nil, err
			}
			var props struct {
				Aliases []string `json:"aliases"`
			}
			if json.Unmarshal([]byte(properties), &props) != nil || len(props.Aliases) == 0 {
				continue
			}
			canonical := strings.TrimSpace(content)
			if canonical == "" {
				canonical = entityLabelFromID(id)
			}
			all := make([]string, 0, len(props.Aliases)+1)
			if canonical != "" {
				all = append(all, canonical)
			}
			all = append(all, props.Aliases...)
			linkGroup(all)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()

		// 2. Equivalence edges between entity nodes (renamed_to, same_as, alias_of, aka, also_known_as).
		// Case-insensitive match backed by idx_edges_type_lower on SQLite.
		db.ensureLexicalAliasEdgeIndex(ctx)
		edgeSQL := `SELECT e.from_node_id, COALESCE(nf.content, ''), e.to_node_id, COALESCE(nt.content, '')
			FROM graph_edges e
			LEFT JOIN graph_nodes nf ON nf.id = e.from_node_id
			LEFT JOIN graph_nodes nt ON nt.id = e.to_node_id
			WHERE LOWER(e.edge_type) IN ('renamed_to', 'same_as', 'alias_of', 'aka', 'also_known_as')`
		erows, err := db.query(ctx, edgeSQL)
		if err != nil {
			return nil, err
		}
		for erows.Next() {
			var fromID, fromContent, toID, toContent string
			if err := erows.Scan(&fromID, &fromContent, &toID, &toContent); err != nil {
				_ = erows.Close()
				return nil, err
			}
			if !strings.HasPrefix(fromID, EntityNodeIDPrefix) || !strings.HasPrefix(toID, EntityNodeIDPrefix) {
				continue
			}
			fromName := strings.TrimSpace(fromContent)
			if fromName == "" {
				fromName = entityLabelFromID(fromID)
			}
			toName := strings.TrimSpace(toContent)
			if toName == "" {
				toName = entityLabelFromID(toID)
			}
			linkGroup([]string{fromName, toName})
		}
		if err := erows.Err(); err != nil {
			_ = erows.Close()
			return nil, err
		}
		_ = erows.Close()

		idx := &lexicalAliasIndex{byKey: make(map[string][]string, len(groups))}
		for k, others := range groups {
			list := make([]string, 0, len(others))
			for _, name := range others {
				list = append(list, name)
			}
			sort.Strings(list)
			idx.byKey[k] = list
		}
		return idx, nil
	}

	if !db.graphAnswerCacheReady(ctx) {
		return compute()
	}

	var state graphAnswerState
	if err := db.queryRow(ctx, `SELECT (SELECT version FROM `+graphAnswerVersionTable+` WHERE id = 1),
		(SELECT COALESCE(MAX(rowid), 0) FROM graph_nodes),
		(SELECT COALESCE(MAX(rowid), 0) FROM graph_edges)`).Scan(&state.version, &state.maxNode, &state.maxEdge); err != nil {
		return compute()
	}

	cache := &db.lexicalAliases
	cache.mu.RLock()
	if cache.valid && cache.state == state {
		idx := cache.idx
		cache.mu.RUnlock()
		return idx, nil
	}
	cache.mu.RUnlock()

	idx, err := compute()
	if err != nil {
		return nil, err
	}

	cache.mu.Lock()
	if !cache.valid ||
		state.version > cache.state.version ||
		(state.version == cache.state.version && (state.maxNode >= cache.state.maxNode && state.maxEdge >= cache.state.maxEdge)) {
		cache.state = state
		cache.idx = idx
		cache.valid = true
	}
	cache.mu.Unlock()
	return idx, nil
}

// expandLexicalGraphAliases returns additional keyword terms derived strictly
// from the graph's stored entity aliases and equivalence edges for terms
// present in query, entityNames, or keywords.
func (db *DB) expandLexicalGraphAliases(ctx context.Context, query string, entityNames, keywords []string) []string {
	if _, confined := callerScopeOf(ctx); confined {
		return nil
	}
	idx, err := db.loadLexicalAliasIndex(ctx)
	if err != nil || idx == nil || len(idx.byKey) == 0 {
		return nil
	}

	// Keys already present in the query or caller keywords are skipped from
	// expansion output so we only append genuinely new equivalent names.
	have := make(map[string]struct{}, len(keywords)+len(entityNames)+16)
	var lookupKeys []string
	addLookup := func(raw string) {
		k := entityAliasKey(raw)
		if k == "" {
			return
		}
		if _, ok := have[k]; ok {
			return
		}
		have[k] = struct{}{}
		lookupKeys = append(lookupKeys, k)
	}

	for _, name := range entityNames {
		addLookup(name)
	}
	for _, kw := range keywords {
		addLookup(kw)
	}

	stripped := stripQueryTemplateLabels(query)
	tokens := queryEntityTokens(stripped)
	for i := range tokens {
		for n := 1; n <= maxLexicalAliasNGram && i+n <= len(tokens); n++ {
			if n == 1 && !tokens[i].cjk && !plausibleSingleTokenEntity(tokens[i]) {
				continue
			}
			addLookup(joinEntityTokens(tokens[i : i+n]))
		}
	}

	var expanded []string
	added := make(map[string]struct{})
	for _, k := range lookupKeys {
		for _, alias := range idx.byKey[k] {
			ak := entityAliasKey(alias)
			if ak == "" {
				continue
			}
			if _, ok := have[ak]; ok {
				continue
			}
			if _, ok := added[ak]; ok {
				continue
			}
			added[ak] = struct{}{}
			expanded = append(expanded, alias)
			if len(expanded) >= maxLexicalAliasExpansions {
				return expanded
			}
		}
	}
	return expanded
}
