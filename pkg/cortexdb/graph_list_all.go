package cortexdb

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"
)

// Bulk graph listing, for the view that needs the whole entity graph rather
// than a neighborhood: the interactive HTML graph.
//
// The existing graph tools all start from something you already know —
// expand_graph needs seed ids, find_nodes needs a name. Rendering the brain
// means reading it whole, and without this the HTML view can only open a local
// database file, which on a machine pointed at a shared brain is the wrong one.
//
// Mirrors memory_list_all: bounded by default, and says so when it truncates.
//
// Two listing modes live here, not one flag on one:
//
//   - No cursor, no Order → the existing behaviour, unchanged. The
//     most-connected core, truncated, no NextCursor. Degree ranking has no
//     stable page boundary, so it cannot also be resumed.
//   - Cursor supplied, or Order "id" → an id-ordered walk with NextCursor, no
//     degree ranking. This is what lets a caller read a graph too big for one
//     response, page by page, without missing or repeating a node.

// GraphListAllRequest asks for the whole meaningful entity graph.
type GraphListAllRequest struct {
	// Limit caps how many nodes come back (0 = defaultGraphListLimit).
	//
	// In degree-ranked mode (no Cursor, no Order) edges are then restricted to
	// those between returned nodes, so the result is always a self-consistent
	// subgraph rather than one with dangling ends. In id-walk mode (Cursor set,
	// or Order "id") that guarantee is weaker — see Order.
	Limit int `json:"limit,omitempty"`
	// Cursor resumes an id-ordered walk. Supplying it implies Order "id".
	Cursor string `json:"cursor,omitempty"`
	// Order selects what a page means. "" (default) keeps the most-connected
	// core, which is what makes a large graph renderable. "id" walks the graph
	// in a stable order so a caller can read all of it. Any other value is
	// rejected with an error — see validateGraphListAllOrder. The match is
	// exact and case-sensitive: "ID" or "Id" is a typo, not a synonym, and is
	// rejected rather than guessed at.
	//
	// These are different operations, not a flag on one: degree ranking and a
	// resumable walk cannot share a page boundary.
	//
	// A single id-walk page is not self-consistent the way a degree-ranked one
	// is: edges are kept when their `from` endpoint is on the page, regardless
	// of where `to` landed, so one page routinely carries edges whose `to` node
	// is on a different page (or not yet fetched). The subgraph is only
	// complete — every node once, every edge once, no dangling ends — once the
	// walk has been read to completion.
	Order string `json:"order,omitempty"`
}

// GraphListAllNode is one node in a bulk listing.
type GraphListAllNode struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Type  string `json:"type,omitempty"`
	// Degree is how many meaningful edges touch this node. The caller ranks by
	// it when it has to show only part of a large graph.
	Degree int `json:"degree"`
}

// GraphListAllEdge is one edge in a bulk listing.
type GraphListAllEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Type string `json:"type,omitempty"`
}

// GraphListAllResponse carries the subgraph and whether it was cut short.
type GraphListAllResponse struct {
	Nodes []GraphListAllNode `json:"nodes"`
	Edges []GraphListAllEdge `json:"edges"`
	// Truncated is true when Limit dropped nodes. A view that silently showed
	// part of a graph would look like the whole one.
	Truncated bool `json:"truncated,omitempty"`
	// TotalNodes is how many meaningful nodes exist, so a truncated caller can
	// report what it is not showing.
	TotalNodes int `json:"total_nodes"`
	// NextCursor is the resume point for the next page. Only set in id order —
	// the degree-ranked core has no stable boundary to resume from.
	NextCursor string `json:"next_cursor,omitempty"`
}

const defaultGraphListLimit = 2000

// validateGraphListAllOrder rejects any Order other than "" and "id" before
// ListGraphAll picks a mode. Order is a free string, and the mode branch only
// ever tests it against the literal "id" — anything else, including a
// plausible-looking typo like "ID" or "asc", used to fall through to
// degree-ranked mode silently. That mode never sets NextCursor, so the
// caller's response looked well-formed (Truncated: true) while giving no way
// to resume: the same "I stopped and cannot tell you how to continue"
// failure a malformed cursor is already rejected for, re-triggered one field
// over. The comparison is exact and case-sensitive, matching the one the mode
// branch itself uses, so accepting a value here never means something
// different from what routes the request in ListGraphAll.
func validateGraphListAllOrder(order string) error {
	if order == "" || order == "id" {
		return nil
	}
	return fmt.Errorf("cortexdb: invalid graph_list_all order %q: must be \"\" or \"id\"", order)
}

// has_chunk carries document layout, never meaning between entities, so it is
// skipped by name. "next" is not: it is the obvious name for one thing
// following another, and skipping the type outright meant a caller who modelled
// a sequence got its nodes back with every link between them missing. Chunk
// endpoints are what make an edge structural, so those are filtered instead.

// ListGraphAll returns the meaningful entity graph: every non-chunk node and
// the edges between them, excluding edges that only wire chunks. When the
// node count exceeds the limit it keeps the most-connected core, which is what
// makes a large graph readable rather than an arbitrary slice of it.
//
// Supplying a cursor, or asking for Order "id", switches to an id-ordered walk
// instead: see listGraphPageByID.
func (db *DB) ListGraphAll(ctx context.Context, req GraphListAllRequest) (*GraphListAllResponse, error) {
	if err := validateGraphListAllOrder(req.Order); err != nil {
		return nil, err
	}
	if req.Cursor != "" || req.Order == "id" {
		return db.listGraphPageByID(ctx, req)
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultGraphListLimit
	}
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return nil, err
	}

	// Edges first: they give every node its degree.
	raw, degree, err := db.listGraphEdgesAndDegree(ctx)
	if err != nil {
		return nil, err
	}

	nodeRows, err := db.query(ctx,
		// Ordered so the listing is the same graph twice, not just the same
		// nodes: this is what a caller renders, and an unordered read gives
		// PostgreSQL licence to hand back a different arrangement each time.
		`SELECT id, COALESCE(content,''), COALESCE(node_type,'')
		 FROM graph_nodes WHERE node_type != 'chunk'
		 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	all := make([]GraphListAllNode, 0)
	for nodeRows.Next() {
		var id, content, ntype string
		if err := nodeRows.Scan(&id, &content, &ntype); err != nil {
			_ = nodeRows.Close()
			return nil, err
		}
		label := content
		if label == "" {
			label = trimGraphNodePrefix(id)
		}
		all = append(all, GraphListAllNode{ID: id, Label: label, Type: ntype, Degree: degree[id]})
	}
	if err := nodeRows.Err(); err != nil {
		_ = nodeRows.Close()
		return nil, err
	}
	_ = nodeRows.Close()

	resp := &GraphListAllResponse{TotalNodes: len(all)}

	// Keep the most-connected core when the graph is larger than the limit.
	if len(all) > limit {
		sortGraphNodesByDegree(all)
		all = all[:limit]
		resp.Truncated = true
	}

	kept := make(map[string]struct{}, len(all))
	for _, n := range all {
		kept[n.ID] = struct{}{}
	}
	edges := make([]GraphListAllEdge, 0, len(raw))
	for _, e := range raw {
		if _, ok := kept[e.from]; !ok {
			continue
		}
		if _, ok := kept[e.to]; !ok {
			continue
		}
		edges = append(edges, GraphListAllEdge{From: e.from, To: e.to, Type: e.etype})
	}

	resp.Nodes = all
	resp.Edges = edges
	return resp, nil
}

// listGraphPageByID walks the entity graph in id order so a caller can read all
// of it. Each page carries the edges whose `from` endpoint is on that page, so
// a complete walk yields every node once and every edge once. Only edges
// touching nodes on the current page are read (through idx_edges_walk_from and
// idx_edges_walk_to), so paging does not scan the whole edge table per page.
func (db *DB) listGraphPageByID(ctx context.Context, req GraphListAllRequest) (*GraphListAllResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = defaultGraphListLimit
	}
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return nil, err
	}

	afterID := ""
	if req.Cursor != "" {
		_, id, err := decodeListingCursor(listingCursorKindGraph, req.Cursor)
		if err != nil {
			return nil, err
		}
		afterID = id
	}

	var (
		rows *sql.Rows
		qErr error
	)
	const nodeBase = `SELECT id, COALESCE(content,''), COALESCE(node_type,'')
		 FROM graph_nodes WHERE node_type != 'chunk'`
	if afterID != "" {
		rows, qErr = db.query(ctx, nodeBase+` AND id > ? ORDER BY id LIMIT ?`, afterID, limit+1)
	} else {
		rows, qErr = db.query(ctx, nodeBase+` ORDER BY id LIMIT ?`, limit+1)
	}
	if qErr != nil {
		return nil, qErr
	}
	defer func() { _ = rows.Close() }()

	page := make([]GraphListAllNode, 0, limit)
	pageIDs := make([]string, 0, limit)
	more := false
	for rows.Next() {
		var id, content, ntype string
		if err := rows.Scan(&id, &content, &ntype); err != nil {
			return nil, err
		}
		if len(page) == limit {
			more = true
			break
		}
		label := content
		if label == "" {
			label = trimGraphNodePrefix(id)
		}
		page = append(page, GraphListAllNode{ID: id, Label: label, Type: ntype})
		pageIDs = append(pageIDs, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	edges, degree, err := db.listGraphPageEdgesAndDegree(ctx, pageIDs)
	if err != nil {
		return nil, err
	}
	for i := range page {
		page[i].Degree = degree[page[i].ID]
	}

	total, err := db.countGraphEntityNodes(ctx)
	if err != nil {
		return nil, err
	}
	resp := &GraphListAllResponse{Nodes: page, Edges: edges, TotalNodes: total}
	if more && len(page) > 0 {
		resp.Truncated = true
		resp.NextCursor = encodeListingCursor(listingCursorKindGraph, time.Time{}, page[len(page)-1].ID)
	}
	return resp, nil
}

// listGraphPageEdgesAndDegree reads outgoing meaningful edges and graph-wide
// degree (outgoing + incoming meaningful edges) for only the nodes in pageIDs,
// batched to stay well below SQLite's bind parameter limit.
func (db *DB) listGraphPageEdgesAndDegree(ctx context.Context, pageIDs []string) ([]GraphListAllEdge, map[string]int, error) {
	edges := make([]GraphListAllEdge, 0)
	degree := make(map[string]int, len(pageIDs))
	if len(pageIDs) == 0 {
		return edges, degree, nil
	}
	const batchSize = 400
	for start := 0; start < len(pageIDs); start += batchSize {
		batch := pageIDs[start:min(start+batchSize, len(pageIDs))]
		holes, args := sqlPlaceholders(batch)

		// Outgoing edges for this page's nodes (seeks idx_edges_walk_from).
		// pageIDs are already filtered to node_type != 'chunk'.
		outRows, err := db.query(ctx, db.Dialect().Rebind(`
			SELECT e.from_node_id, COALESCE(e.edge_type,''), e.to_node_id
			FROM graph_edges e
			JOIN graph_nodes t ON t.id = e.to_node_id
			WHERE e.from_node_id IN (`+holes+`)
			  AND e.edge_type != 'has_chunk'
			  AND COALESCE(t.node_type,'') != 'chunk'
			ORDER BY e.from_node_id, e.to_node_id, e.edge_type`), args...)
		if err != nil {
			return nil, nil, err
		}
		for outRows.Next() {
			var from, etype, to string
			if err := outRows.Scan(&from, &etype, &to); err != nil {
				_ = outRows.Close()
				return nil, nil, err
			}
			edges = append(edges, GraphListAllEdge{From: from, To: to, Type: etype})
			degree[from]++
		}
		if err := outRows.Err(); err != nil {
			_ = outRows.Close()
			return nil, nil, err
		}
		_ = outRows.Close()

		// Incoming edge counts for this page's nodes (seeks idx_edges_walk_to).
		inRows, err := db.query(ctx, db.Dialect().Rebind(`
			SELECT e.to_node_id, COUNT(*)
			FROM graph_edges e
			JOIN graph_nodes f ON f.id = e.from_node_id
			WHERE e.to_node_id IN (`+holes+`)
			  AND e.edge_type != 'has_chunk'
			  AND COALESCE(f.node_type,'') != 'chunk'
			GROUP BY e.to_node_id`), args...)
		if err != nil {
			return nil, nil, err
		}
		for inRows.Next() {
			var to string
			var cnt int
			if err := inRows.Scan(&to, &cnt); err != nil {
				_ = inRows.Close()
				return nil, nil, err
			}
			degree[to] += cnt
		}
		if err := inRows.Err(); err != nil {
			_ = inRows.Close()
			return nil, nil, err
		}
		_ = inRows.Close()
	}
	return edges, degree, nil
}

// countGraphEntityNodes counts the non-chunk nodes, cached against the file's
// graph version so paging through a large graph does not recount every page.
func (db *DB) countGraphEntityNodes(ctx context.Context) (int, error) {
	res, err := cachedGraphAnswer(ctx, db, "graph_entity_node_count", "", func() (*int, error) {
		row := db.queryRow(ctx, `SELECT COUNT(*) FROM graph_nodes WHERE node_type != 'chunk'`)
		var n int
		if err := row.Scan(&n); err != nil {
			return nil, err
		}
		return &n, nil
	})
	if err != nil {
		return 0, err
	}
	return *res, nil
}

// rawEdge is one meaningful edge, before it is narrowed to a page.
type rawEdge struct{ from, etype, to string }

// listGraphEdgesAndDegree reads every meaningful edge and the degree it gives
// each node. Degree is a property of the graph, not of the page a node lands
// on, so both listing modes compute it over the whole edge set.
func (db *DB) listGraphEdgesAndDegree(ctx context.Context) ([]rawEdge, map[string]int, error) {
	edgeRows, err := db.query(ctx,
		`SELECT e.from_node_id, COALESCE(e.edge_type,''), e.to_node_id
		 FROM graph_edges e
		 JOIN graph_nodes f ON f.id = e.from_node_id
		 JOIN graph_nodes t ON t.id = e.to_node_id
		 WHERE e.edge_type != 'has_chunk'
		   AND COALESCE(f.node_type,'') != 'chunk'
		   AND COALESCE(t.node_type,'') != 'chunk'
		 ORDER BY e.from_node_id, e.to_node_id, e.edge_type`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = edgeRows.Close() }()

	raw := make([]rawEdge, 0)
	degree := make(map[string]int)
	for edgeRows.Next() {
		var e rawEdge
		if err := edgeRows.Scan(&e.from, &e.etype, &e.to); err != nil {
			return nil, nil, err
		}
		raw = append(raw, e)
		degree[e.from]++
		degree[e.to]++
	}
	if err := edgeRows.Err(); err != nil {
		return nil, nil, err
	}
	return raw, degree, nil
}

// sortGraphNodesByDegree orders most-connected first, breaking ties by id so a
// truncated listing is stable across calls.
func sortGraphNodesByDegree(nodes []GraphListAllNode) {
	sort.SliceStable(nodes, func(i, j int) bool {
		if nodes[i].Degree != nodes[j].Degree {
			return nodes[i].Degree > nodes[j].Degree
		}
		return nodes[i].ID < nodes[j].ID
	})
}

func trimGraphNodePrefix(id string) string {
	for i := 0; i < len(id); i++ {
		if id[i] == ':' && i+1 < len(id) {
			return id[i+1:]
		}
	}
	return id
}
