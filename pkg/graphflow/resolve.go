package graphflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// Entity resolution — find duplicate/alias entity nodes, merge the ones the
// evidence is sure about, and link the ones it is not.
//
// Deterministic normalization catches spelling/casing/punctuation variants; a
// fuzzy name comparison catches near-spellings ("Postgres"/"PostgreSQL"); an
// optional LLM proposes acronyms and synonyms. None of those is a verdict on
// its own. Each candidate pair is scored from three pieces of evidence —
// name similarity, shared neighbours, type agreement — and:
//
//	score >= 0.95   merged (MergeEntities repoints every edge, history keeps
//	                the alias with reason "merged")
//	0.85 .. 0.95    linked: a possiblySame edge carrying the evidence, graded
//	                "held" so contract_needs_attention lists it for a person
//	below 0.85      nothing
//
// A merge is destructive and a wrong one is expensive to find: two files both
// called main.go, a planet and an element both called Mercury, merged into one
// node with each other's edges. Spelling alone cannot tell those from real
// aliases; neighbourhoods can, and when they cannot either, a person decides.
// A person's answer is read back on the next pass: a possiblySame edge set to
// _grade=verified is merged, one set to refused is never proposed again.
//
// ResolveMergeAll restores the earlier behaviour — merge every normalized-key
// group and every LLM group, no scoring, no links — for callers that relied
// on it.

// ResolveOptions configures ResolveEntities.
type ResolveOptions struct {
	// LLM, when set, additionally proposes acronym/synonym merges that
	// normalization cannot catch (e.g. K8s ↔ Kubernetes). Optional.
	LLM JSONGenerator
	// DryRun reports the merges it would make without applying them.
	DryRun bool
	// NodeTypes, when set, restricts resolution to entities of those types.
	//
	// Resolution reads a node's content as its name, and a store that holds
	// more than one kind of graph will have names that repeat without being
	// duplicates: a code graph gives each symbol an id built from its path and
	// leaves the bare name as the content, so every package's main.go shares a
	// canonical key. Merging those collapses distinct files into one and
	// repoints their edges. Naming the types that resolution is about is what
	// makes it safe to run over such a store.
	//
	// Empty means every entity participates, which is what callers had before
	// this existed.
	NodeTypes []string

	// Mode chooses between scored link-first resolution (the default) and
	// the earlier merge-everything behaviour.
	Mode ResolveMode
	// MergeThreshold is the score at or above which a pair is merged.
	// Zero means DefaultMergeThreshold.
	MergeThreshold float64
	// LinkThreshold is the score at or above which a pair not merged gets a
	// possiblySame edge. Zero means DefaultLinkThreshold.
	LinkThreshold float64
}

// ResolveMode selects the resolution policy.
type ResolveMode string

const (
	// ResolveLinkFirst scores every candidate pair, merges only above the
	// merge threshold and links the band below it for a person. The default.
	ResolveLinkFirst ResolveMode = ""
	// ResolveMergeAll merges every normalized-key group and every LLM group
	// without scoring, as ResolveEntities did before scoring existed.
	ResolveMergeAll ResolveMode = "merge_all"
)

// Default thresholds for link-first resolution.
const (
	DefaultMergeThreshold = 0.95
	DefaultLinkThreshold  = 0.85
)

// PossiblySameEdgeType is the edge type a link-first pass writes between two
// entities that may be one thing.
const PossiblySameEdgeType = "possiblySame"

// ProducerResolve is recorded as the _source of possiblySame edges and as the
// producer on history rows a resolve merge closes.
const ProducerResolve = "graphflow.resolve_entities"

// ResolveGroup is one set of entities merged into a canonical name.
type ResolveGroup struct {
	Canonical string   `json:"canonical"`
	Aliases   []string `json:"aliases"`
	// Evidence is the scored pairs that put the group together. Empty in
	// ResolveMergeAll mode, which does not score.
	Evidence []ResolveEvidence `json:"evidence,omitempty"`
}

// ResolveEvidence is one scored candidate pair and what the score rests on.
type ResolveEvidence struct {
	A   string `json:"a"`
	B   string `json:"b"`
	AID string `json:"a_id"`
	BID string `json:"b_id"`
	// NameSimilarity is 1 for identical names, 0.97 for names equal after
	// case/space/punctuation normalization, and otherwise a Jaro-Winkler
	// similarity of the normalized names capped at 0.92 — spelling alone
	// never merges two names that are spelled differently.
	NameSimilarity float64 `json:"name_similarity"`
	// SharedNeighbours counts nodes both entities are connected to;
	// NeighbourJaccard is that over the union of their neighbours. Both zero
	// when either entity has no neighbours, which is no evidence either way.
	SharedNeighbours int     `json:"shared_neighbours"`
	NeighbourJaccard float64 `json:"neighbour_jaccard"`
	// NeighboursDisjoint is true when both have neighbours and share none —
	// the signature of two different things with one name.
	NeighboursDisjoint bool `json:"neighbours_disjoint,omitempty"`
	// TypeAgreement is 1 for the same node type and 0.9 when one side is
	// untyped. Different declared types are never candidates.
	TypeAgreement float64 `json:"type_agreement"`
	// LLMProposed is true when the model grouped the pair.
	LLMProposed bool `json:"llm_proposed,omitempty"`
	// Confirmed is true when a person graded an earlier possiblySame link
	// between the pair as verified.
	Confirmed bool    `json:"confirmed,omitempty"`
	Score     float64 `json:"score"`
}

// ResolveReport summarizes an entity-resolution pass.
type ResolveReport struct {
	EntitiesBefore int            `json:"entities_before"`
	EntitiesMerged int            `json:"entities_merged"` // alias nodes removed
	Groups         []ResolveGroup `json:"groups"`
	// EntitiesLinked counts possiblySame links written (or, in a dry run,
	// that would be); Links is each with its evidence.
	EntitiesLinked int               `json:"entities_linked"`
	Links          []ResolveEvidence `json:"links,omitempty"`
	Mode           string            `json:"mode,omitempty"`
	DryRun         bool              `json:"dry_run,omitempty"`
}

type entityInfo struct {
	id         string
	name       string
	nodeType   string
	degree     int
	canonKey   string
	canonRunes []rune
}

// ResolveEntities finds duplicate/alias entities, merges the pairs whose
// evidence scores at or above the merge threshold and links the band below it
// with possiblySame edges for a person to confirm. Returns what it did (or
// would do, when DryRun). ResolveMergeAll restores unscored merging.
func ResolveEntities(ctx context.Context, db *cortexdb.DB, opts ResolveOptions) (*ResolveReport, error) {
	if db == nil {
		return nil, fmt.Errorf("graphflow: resolve: nil db")
	}
	switch opts.Mode {
	case ResolveLinkFirst:
		return resolveLinkFirst(ctx, db, opts)
	case ResolveMergeAll:
		return resolveMergeAll(ctx, db, opts)
	default:
		return nil, fmt.Errorf("graphflow: resolve: unknown mode %q", opts.Mode)
	}
}

// resolveMergeAll is the unscored behaviour: every normalized-key group and
// every LLM group is merged.
func resolveMergeAll(ctx context.Context, db *cortexdb.DB, opts ResolveOptions) (*ResolveReport, error) {
	entities := loadEntityInfos(ctx, db, opts.NodeTypes)
	report := &ResolveReport{EntitiesBefore: len(entities), DryRun: opts.DryRun, Mode: string(ResolveMergeAll)}
	if len(entities) < 2 {
		return report, nil
	}

	byID := make(map[string]entityInfo, len(entities))
	byName := make(map[string]entityInfo, len(entities)) // lower(name) -> info
	for _, e := range entities {
		byID[e.id] = e
		byName[strings.ToLower(e.name)] = e
	}

	// Track which entities are already claimed by a merge group so a name is
	// never merged twice.
	claimed := make(map[string]struct{})

	// 1. Deterministic: group by normalized key (case/space/punctuation-insensitive).
	keyGroups := make(map[string][]entityInfo)
	var keyOrder []string
	for _, e := range entities {
		// Keyed by type as well as spelling: two nodes of different types are
		// two things, whatever they are called. A DRBD graph holds "Primary"
		// the state and "primary" the node one key apart, and merging them puts
		// a role where a machine belongs — every has_state edge then ends at a
		// Node. Spelling decides whether two names are the same name; it cannot
		// decide whether two things are the same thing, and the type already
		// does. Untyped nodes share the empty type and still meet each other.
		if e.canonKey == "" {
			continue
		}
		k := e.nodeType + "\x00" + e.canonKey
		if _, seen := keyGroups[k]; !seen {
			keyOrder = append(keyOrder, k)
		}
		keyGroups[k] = append(keyGroups[k], e)
	}
	groups := make([][]entityInfo, 0)
	for _, k := range keyOrder {
		g := keyGroups[k]
		if len(g) < 2 {
			continue
		}
		groups = append(groups, g)
		for _, e := range g {
			claimed[e.id] = struct{}{}
		}
	}

	// 2. Optional LLM: acronym/synonym groups that normalization missed.
	if opts.LLM != nil {
		for _, g := range llmAliasGroups(ctx, opts.LLM, entities, byName, claimed) {
			groups = append(groups, g)
			for _, e := range g {
				claimed[e.id] = struct{}{}
			}
		}
	}

	// 3. Merge each group into its canonical (highest degree, tie → longer name).
	for _, g := range groups {
		canonical := pickCanonical(g)
		aliases := make([]entityInfo, 0, len(g)-1)
		for _, e := range g {
			if e.id != canonical.id {
				aliases = append(aliases, e)
			}
		}
		if len(aliases) == 0 {
			continue
		}
		aliasNames := make([]string, len(aliases))
		aliasIDs := make([]string, len(aliases))
		for i, a := range aliases {
			aliasNames[i] = a.name
			aliasIDs[i] = a.id
		}
		report.Groups = append(report.Groups, ResolveGroup{Canonical: canonical.name, Aliases: aliasNames})
		report.EntitiesMerged += len(aliases)

		if opts.DryRun {
			continue
		}
		if err := db.Graph().MergeEntities(resolveMergeContext(ctx, canonical.id), canonical.id, aliasIDs); err != nil {
			return nil, fmt.Errorf("graphflow: resolve merge %q: %w", canonical.name, err)
		}
		recordAliases(ctx, db, canonical.id, aliasNames)
	}

	if !opts.DryRun && report.EntitiesMerged > 0 {
		if err := dedupeEntityEdges(ctx, db); err != nil {
			return nil, err
		}
	}
	return report, nil
}

// resolveMergeContext marks the history rows a resolve merge closes.
func resolveMergeContext(ctx context.Context, canonicalID string) context.Context {
	return graph.WithInvalidation(ctx, graph.Invalidation{
		Reason: graph.ReasonMerged, SupersededBy: canonicalID, Producer: ProducerResolve})
}

// canonicalKey normalizes a name to a case/space/punctuation-insensitive key,
// so "CortexDB", "cortexdb", "Cortex DB", "cortex-db" collapse together.
//
// A leading dash survives, because a flag is not a spelling of an identifier.
// Dropping it collapsed "--read-only" onto "ReadOnly" and merged them under
// whichever won, so the graph could no longer tell the thing you paste into a
// shell from the field of the same idea — which is the one property a CLI's
// help text is ingested for. Two spellings of one flag still meet: only the
// dash is preserved, not the punctuation after it.
func canonicalKey(name string) string {
	var b strings.Builder
	if strings.HasPrefix(strings.TrimSpace(name), "-") {
		b.WriteRune('-')
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// pickCanonical chooses the surviving node: highest degree, then longest name
// (a fuller proper noun like "Kubernetes" over "K8s"), then lexical.
func pickCanonical(group []entityInfo) entityInfo {
	best := group[0]
	for _, e := range group[1:] {
		switch {
		case e.degree != best.degree:
			if e.degree > best.degree {
				best = e
			}
		case len([]rune(e.name)) != len([]rune(best.name)):
			if len([]rune(e.name)) > len([]rune(best.name)) {
				best = e
			}
		default:
			if e.name < best.name {
				best = e
			}
		}
	}
	return best
}

// loadEntityInfos returns every entity node with its display name and degree.
func loadEntityInfos(ctx context.Context, db *cortexdb.DB, nodeTypes []string) []entityInfo {
	entities, _, _ := loadEntityInfosWithNeighbours(ctx, db, nodeTypes, false)
	return entities
}

// loadEntityInfosWithNeighbours loads entity metadata, degrees, and optionally
// per-entity neighbour sets in one unified covering-index pass over entity edges.
func loadEntityInfosWithNeighbours(ctx context.Context, db *cortexdb.DB, nodeTypes []string, needNeighbours bool) ([]entityInfo, map[string]map[string]struct{}, error) {
	degree, neighbours, err := loadEntityTopology(ctx, db, needNeighbours)
	if err != nil {
		return nil, nil, err
	}
	query := `SELECT id, COALESCE(content,''), COALESCE(node_type,'') FROM graph_nodes WHERE ` + sqldialect.PrefixRangeClause(db.Dialect(), "id", "entity:")
	args := make([]any, 0, len(nodeTypes))
	if len(nodeTypes) > 0 {
		query += ` AND node_type IN (` + strings.TrimSuffix(strings.Repeat("?,", len(nodeTypes)), ",") + `)`
		for _, t := range nodeTypes {
			args = append(args, t)
		}
	}
	rows, err := db.SQL().QueryContext(ctx, db.Dialect().Rebind(query), args...)
	if err != nil {
		return nil, neighbours, nil
	}
	defer func() { _ = rows.Close() }()
	out := make([]entityInfo, 0)
	for rows.Next() {
		var id, content, nodeType string
		if err := rows.Scan(&id, &content, &nodeType); err != nil {
			return out, neighbours, nil
		}
		name := strings.TrimSpace(content)
		if name == "" {
			name = trimEntityPrefix(id)
		}
		ck := canonicalKey(name)
		out = append(out, entityInfo{
			id:         id,
			name:       name,
			nodeType:   nodeType,
			degree:     degree[id],
			canonKey:   ck,
			canonRunes: []rune(ck),
		})
	}
	// Stable order for deterministic canonical selection / output.
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out, neighbours, nil
}

// loadEntityTopology scans only edges touching entity:* nodes via covering
// indexes idx_edges_walk_from and idx_edges_walk_to, skipping possiblySame
// edges and visiting each touching edge exactly once.
func loadEntityTopology(ctx context.Context, db *cortexdb.DB, needNeighbours bool) (map[string]int, map[string]map[string]struct{}, error) {
	degree := make(map[string]int)
	var neighbours map[string]map[string]struct{}
	if needNeighbours {
		neighbours = make(map[string]map[string]struct{})
	}
	link := func(a, b string) {
		if neighbours[a] == nil {
			neighbours[a] = make(map[string]struct{})
		}
		neighbours[a][b] = struct{}{}
	}

	scanRange := func(col string, skipFromEntity bool) error {
		q := `SELECT from_node_id, to_node_id, edge_type FROM graph_edges WHERE ` +
			sqldialect.PrefixRangeClause(db.Dialect(), col, "entity:")
		rows, err := db.SQL().QueryContext(ctx, db.Dialect().Rebind(q))
		if err != nil {
			return fmt.Errorf("graphflow: resolve: topology: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				f, t  string
				etype sql.NullString
			)
			if err := rows.Scan(&f, &t, &etype); err != nil {
				return fmt.Errorf("graphflow: resolve: topology: %w", err)
			}
			if etype.Valid && etype.String == PossiblySameEdgeType {
				continue
			}
			fromIsEntity := !skipFromEntity || strings.HasPrefix(f, "entity:")
			if skipFromEntity && fromIsEntity {
				// Already processed in the from_node_id range scan.
				continue
			}
			toIsEntity := skipFromEntity || strings.HasPrefix(t, "entity:")
			if fromIsEntity {
				degree[f]++
			}
			if toIsEntity {
				degree[t]++
			}
			if needNeighbours && f != t {
				if fromIsEntity {
					link(f, t)
				}
				if toIsEntity {
					link(t, f)
				}
			}
		}
		return rows.Err()
	}

	if err := scanRange("from_node_id", false); err != nil {
		return nil, nil, err
	}
	if err := scanRange("to_node_id", true); err != nil {
		return nil, nil, err
	}
	return degree, neighbours, nil
}

const resolveSystemPrompt = "You find entities that refer to the SAME real-world thing under different names " +
	"(acronyms, abbreviations, synonyms, plural forms, and cross-language names, " +
	"e.g. K8s = Kubernetes, Postgres = PostgreSQL, VM = VMs, \u674e\u5458\u5916 = Liang Li). " +
	"ONLY group names that are truly the same entity — never merely related ones. " +
	"Use the canonical (fullest, most standard) name as the canonical. " +
	"Return JSON only: {\"groups\":[{\"canonical\":\"…\",\"aliases\":[\"…\"]}]}. Omit singletons."

// llmAliasGroups asks the LLM for acronym/synonym alias groups among the
// not-yet-claimed entities, and maps proposed names back to existing nodes.
func llmAliasGroups(ctx context.Context, llm JSONGenerator, entities []entityInfo, byName map[string]entityInfo, claimed map[string]struct{}) [][]entityInfo {
	names := make([]string, 0, len(entities))
	for _, e := range entities {
		if _, done := claimed[e.id]; done {
			continue
		}
		names = append(names, e.name)
	}
	if len(names) < 2 {
		return nil
	}
	user := "Entities:\n" + strings.Join(names, "\n") + "\n\nGroup the ones that are the same entity. JSON only."
	raw, err := llm.GenerateJSON(ctx, resolveSystemPrompt, user)
	if err != nil {
		return nil
	}
	obj, err := extractJSONObject(raw)
	if err != nil {
		return nil
	}
	var parsed struct {
		Groups []struct {
			Canonical string   `json:"canonical"`
			Aliases   []string `json:"aliases"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(obj, &parsed); err != nil {
		return nil
	}
	out := make([][]entityInfo, 0)
	for _, g := range parsed.Groups {
		members := make([]entityInfo, 0)
		seen := make(map[string]struct{})
		// The model proposes synonyms by name: it is right about the words and
		// blind to the types. "primary" is a fine synonym for "Primary" and a
		// terrible merge of a node into a state. The first member fixes the
		// type of the group, and anything of another type is a different thing
		// that happens to be called something similar.
		groupType := ""
		for _, nm := range append([]string{g.Canonical}, g.Aliases...) {
			info, ok := byName[strings.ToLower(strings.TrimSpace(nm))]
			if !ok {
				continue
			}
			if _, dup := seen[info.id]; dup {
				continue
			}
			if _, done := claimed[info.id]; done {
				continue
			}
			if len(members) == 0 {
				groupType = info.nodeType
			} else if info.nodeType != groupType {
				continue
			}
			seen[info.id] = struct{}{}
			members = append(members, info)
		}
		if len(members) >= 2 {
			out = append(out, members)
		}
	}
	return out
}

// recordAliases stores the merged alias names on the canonical node's
// properties, so the canonicalization is inspectable (and future-searchable).
func recordAliases(ctx context.Context, db *cortexdb.DB, canonicalID string, aliases []string) {
	node, err := db.Graph().GetNode(ctx, canonicalID)
	if err != nil || node == nil {
		return
	}
	if node.Properties == nil {
		node.Properties = map[string]interface{}{}
	}
	existing := map[string]struct{}{}
	if prev, ok := node.Properties["aliases"].([]interface{}); ok {
		for _, a := range prev {
			if s, ok := a.(string); ok {
				existing[s] = struct{}{}
			}
		}
	}
	merged := make([]string, 0, len(existing)+len(aliases))
	for s := range existing {
		merged = append(merged, s)
	}
	for _, a := range aliases {
		if _, ok := existing[a]; !ok {
			merged = append(merged, a)
			existing[a] = struct{}{}
		}
	}
	sort.Strings(merged)
	node.Properties["aliases"] = merged
	_ = db.Graph().UpsertNode(ctx, node)
}

// dedupeEntityEdges retracts duplicate entity↔entity edges (same from/to/type)
// left behind after repointing, keeping the lowest id per group. Through
// RetractEdgeAt, so each dropped duplicate stays in history with reason
// "merged" rather than vanishing.
func dedupeEntityEdges(ctx context.Context, db *cortexdb.DB) error {
	rows, err := db.SQL().QueryContext(ctx, `
		SELECT id, from_node_id, to_node_id, COALESCE(edge_type, '')
		FROM graph_edges
		WHERE `+sqldialect.PrefixRangeClause(db.Dialect(), "from_node_id", "entity:")+`
		  AND `+sqldialect.PrefixRangeClause(db.Dialect(), "to_node_id", "entity:")+`
		ORDER BY from_node_id, to_node_id, edge_type, id`)
	if err != nil {
		return fmt.Errorf("graphflow: resolve: dedupe: %w", err)
	}
	var dupes []string
	var lastKey string
	for rows.Next() {
		var id, from, to, typ string
		if err := rows.Scan(&id, &from, &to, &typ); err != nil {
			_ = rows.Close()
			return fmt.Errorf("graphflow: resolve: dedupe: %w", err)
		}
		key := from + "\x00" + to + "\x00" + typ
		if key == lastKey {
			dupes = append(dupes, id)
		}
		lastKey = key
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("graphflow: resolve: dedupe: %w", err)
	}
	if len(dupes) == 0 {
		return nil
	}
	dctx := graph.WithInvalidation(ctx, graph.Invalidation{Reason: graph.ReasonMerged, Producer: ProducerResolve})
	if _, err := db.Graph().DeleteEdgesBatch(dctx, dupes); err != nil {
		return fmt.Errorf("graphflow: resolve: dedupe: %w", err)
	}
	return nil
}
