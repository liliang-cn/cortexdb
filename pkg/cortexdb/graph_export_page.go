package cortexdb

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// A full read of the entity graph, for an export.
//
// graph_list_all answers "show me the graph": labels, types and degree, and in
// its id walk every page recomputes degree over the whole edge set, which is
// right for a view and quadratic for a dump. An export needs the opposite:
// every field a node and an edge carry, and each page one keyset query. So it
// is a listing of its own, nodes and edges walked separately, each by its
// primary key.
//
// The graph read is the entity graph graph_list_all reads too: chunks and the
// edges that touch a chunk or are has_chunk are left out. A node whose type is
// NULL is an entity here (graph_list_all's `node_type != 'chunk'` drops it,
// while its edges stay), so an export never carries an edge whose end it left
// out.

// GraphExportPageRequest asks for one page of nodes or of edges.
type GraphExportPageRequest struct {
	// Kind is "nodes" or "edges".
	Kind string `json:"kind"`
	// Cursor resumes the walk from a previous page's NextCursor. A cursor of
	// one kind is refused for the other.
	Cursor string `json:"cursor,omitempty"`
	// Limit caps the page (default 500, at most 2000).
	Limit int `json:"limit,omitempty"`
}

// GraphExportNode is a node with what it stores, less its vector.
type GraphExportNode struct {
	ID         string         `json:"id"`
	Type       string         `json:"type,omitempty"`
	Content    string         `json:"content,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
}

// GraphExportEdge is an edge with what it stores, less its vector.
type GraphExportEdge struct {
	ID         string         `json:"id"`
	From       string         `json:"from"`
	To         string         `json:"to"`
	Type       string         `json:"type,omitempty"`
	Weight     float64        `json:"weight"`
	Properties map[string]any `json:"properties,omitempty"`
}

// GraphExportPageResponse is one page. NextCursor is empty on the last one.
type GraphExportPageResponse struct {
	Kind       string            `json:"kind"`
	Nodes      []GraphExportNode `json:"nodes,omitempty"`
	Edges      []GraphExportEdge `json:"edges,omitempty"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

const (
	graphExportKindNodes = "nodes"
	graphExportKindEdges = "edges"

	defaultGraphExportPage = 500
	maxGraphExportPage     = 2000
)

// ExportGraphPage reads one page of the entity graph's nodes or edges, in id
// order, with their content, type, weight and properties.
func (db *DB) ExportGraphPage(ctx context.Context, req GraphExportPageRequest) (*GraphExportPageResponse, error) {
	var kind listingCursorKind
	switch req.Kind {
	case graphExportKindNodes:
		kind = listingCursorKindGraphExportNodes
	case graphExportKindEdges:
		kind = listingCursorKindGraphExportEdges
	default:
		return nil, fmt.Errorf("cortexdb: graph_export_page kind %q: want \"nodes\" or \"edges\"", req.Kind)
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultGraphExportPage
	}
	if limit > maxGraphExportPage {
		limit = maxGraphExportPage
	}
	afterID := ""
	if req.Cursor != "" {
		_, id, err := decodeListingCursor(kind, req.Cursor)
		if err != nil {
			return nil, err
		}
		afterID = id
	}
	if err := db.graph.InitGraphSchema(ctx); err != nil {
		return nil, err
	}

	resp := &GraphExportPageResponse{Kind: req.Kind}
	var last string
	var more bool
	var err error
	if req.Kind == graphExportKindNodes {
		resp.Nodes, more, err = db.exportGraphNodes(ctx, afterID, limit)
		if len(resp.Nodes) > 0 {
			last = resp.Nodes[len(resp.Nodes)-1].ID
		}
	} else {
		resp.Edges, more, err = db.exportGraphEdges(ctx, afterID, limit)
		if len(resp.Edges) > 0 {
			last = resp.Edges[len(resp.Edges)-1].ID
		}
	}
	if err != nil {
		return nil, err
	}
	if more && last != "" {
		resp.NextCursor = encodeListingCursor(kind, time.Time{}, last)
	}
	return resp, nil
}

func (db *DB) exportGraphNodes(ctx context.Context, afterID string, limit int) ([]GraphExportNode, bool, error) {
	rows, err := db.query(ctx,
		`SELECT id, COALESCE(node_type,''), COALESCE(content,''), COALESCE(properties,'')
		 FROM graph_nodes
		 WHERE COALESCE(node_type,'') != 'chunk' AND id > ?
		 ORDER BY id LIMIT ?`, afterID, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	nodes := make([]GraphExportNode, 0, limit)
	for rows.Next() {
		if len(nodes) == limit {
			return nodes, true, rows.Err()
		}
		var n GraphExportNode
		var props string
		if err := rows.Scan(&n.ID, &n.Type, &n.Content, &props); err != nil {
			return nil, false, err
		}
		if n.Properties, err = decodeExportProperties(props); err != nil {
			return nil, false, fmt.Errorf("cortexdb: properties of node %s: %w", n.ID, err)
		}
		nodes = append(nodes, n)
	}
	return nodes, false, rows.Err()
}

func (db *DB) exportGraphEdges(ctx context.Context, afterID string, limit int) ([]GraphExportEdge, bool, error) {
	rows, err := db.query(ctx,
		`SELECT e.id, e.from_node_id, e.to_node_id, COALESCE(e.edge_type,''), COALESCE(e.weight, 1.0), COALESCE(e.properties,'')
		 FROM graph_edges e
		 JOIN graph_nodes f ON f.id = e.from_node_id
		 JOIN graph_nodes t ON t.id = e.to_node_id
		 WHERE COALESCE(e.edge_type,'') != 'has_chunk'
		   AND COALESCE(f.node_type,'') != 'chunk'
		   AND COALESCE(t.node_type,'') != 'chunk'
		   AND e.id > ?
		 ORDER BY e.id LIMIT ?`, afterID, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	edges := make([]GraphExportEdge, 0, limit)
	for rows.Next() {
		if len(edges) == limit {
			return edges, true, rows.Err()
		}
		var e GraphExportEdge
		var weight sql.NullFloat64
		var props string
		if err := rows.Scan(&e.ID, &e.From, &e.To, &e.Type, &weight, &props); err != nil {
			return nil, false, err
		}
		e.Weight = 1
		if weight.Valid {
			e.Weight = weight.Float64
		}
		if e.Properties, err = decodeExportProperties(props); err != nil {
			return nil, false, fmt.Errorf("cortexdb: properties of edge %s: %w", e.ID, err)
		}
		edges = append(edges, e)
	}
	return edges, false, rows.Err()
}

// decodeExportProperties reads a properties column keeping numbers as
// json.Number, so an integer stays an integer past 2^53 and is not confused
// with a float on the way to a typed column.
func decodeExportProperties(raw string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.UseNumber()
	var props map[string]any
	if err := dec.Decode(&props); err != nil {
		return nil, err
	}
	if len(props) == 0 {
		return nil, nil
	}
	return props, nil
}

// DecodeGraphExportPage decodes a graph_export_page reply the way the store
// produced it, numbers kept as json.Number. A plain json.Unmarshal turns every
// number into a float64 and an integer property into a double column.
func DecodeGraphExportPage(data []byte) (*GraphExportPageResponse, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var resp GraphExportPageResponse
	if err := dec.Decode(&resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
