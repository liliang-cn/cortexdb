package cortexdb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Writing the entity graph out for Neo4j.
//
// Two forms, one mapping:
//
//   - csv: nodes.csv and relationships.csv for `neo4j-admin database import
//     full`, the bulk loader into an empty database. Properties are typed
//     columns (long, double, boolean, string and their arrays), so a number
//     stays a number in Neo4j.
//   - cypher: import.cypher for cypher-shell, into a database that already
//     runs. MERGE on ids, so a second run updates rather than duplicates.
//
// In both, every node carries the label CortexNode and the node's type as a
// second label, and its id, content and properties as properties; every edge
// becomes a relationship of its type with its id, weight and properties.
// Vectors are not written. A property value Neo4j cannot hold (an object, a
// list of mixed or nested values) is written as its JSON text, and a column
// whose values disagree in kind becomes a string column the same way.
//
// The nodes are walked before the edges, and an edge whose end was not among
// the nodes written (a node added while the export ran) is left out and
// counted, rather than written for Neo4j to fail or drop.

// Neo4jNodeLabel is the label every exported node carries, the one the
// uniqueness constraint on id and every MATCH of the Cypher script name.
const Neo4jNodeLabel = "CortexNode"

// neo4jDefaultRelType is the type of an edge stored without one: Neo4j has
// no untyped relationship.
const neo4jDefaultRelType = "RELATED_TO"

// neo4jArrayDelimiter separates labels and array elements in the CSV. Not
// neo4j-admin's default ';', which is common in text: the unit separator,
// which text does not carry. The import command names it.
const neo4jArrayDelimiter = "\x1f"

// Neo4jExportOptions says where and in which form to write.
type Neo4jExportOptions struct {
	// Dir is created if missing. Files of the same name in it are replaced.
	Dir string
	// Format is "csv" (default) or "cypher".
	Format string
	// PageSize is how many rows each page read asks for (default 500).
	PageSize int
}

// Neo4jExportResult says what was written.
type Neo4jExportResult struct {
	Format        string   `json:"format"`
	Files         []string `json:"files"`
	Nodes         int      `json:"nodes"`
	Relationships int      `json:"relationships"`
	// SkippedRelationships counts edges left out because an end was not among
	// the nodes written.
	SkippedRelationships int `json:"skipped_relationships,omitempty"`
	// ImportCommand is the command that loads the files, with the options the
	// files need.
	ImportCommand string `json:"import_command"`
}

// GraphExportPager reads one page of the entity graph: DB.ExportGraphPage, or
// graph_export_page called on a server.
type GraphExportPager func(ctx context.Context, req GraphExportPageRequest) (*GraphExportPageResponse, error)

// ExportNeo4j writes the entity graph of this store for Neo4j.
func (db *DB) ExportNeo4j(ctx context.Context, opts Neo4jExportOptions) (*Neo4jExportResult, error) {
	return WriteNeo4jExport(ctx, db.ExportGraphPage, opts)
}

// WriteNeo4jExport writes for Neo4j the entity graph the pager reads, so the
// same files come from a local store and from a shared brain.
func WriteNeo4jExport(ctx context.Context, pager GraphExportPager, opts Neo4jExportOptions) (*Neo4jExportResult, error) {
	format := opts.Format
	if format == "" {
		format = "csv"
	}
	if format != "csv" && format != "cypher" {
		return nil, fmt.Errorf("cortexdb: neo4j export format %q: want csv or cypher", opts.Format)
	}
	if strings.TrimSpace(opts.Dir) == "" {
		return nil, fmt.Errorf("cortexdb: neo4j export needs a directory")
	}
	// Absolute, so the printed command loads the files from wherever it is run.
	dir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	w := &neo4jWalk{pager: pager, pageSize: opts.PageSize}
	if format == "cypher" {
		return w.writeCypher(ctx, dir)
	}
	return w.writeCSV(ctx, dir)
}

type neo4jWalk struct {
	pager    GraphExportPager
	pageSize int
}

// each calls fn with every page of one kind, and refuses a server that hands
// back the cursor it was given: that walk would never end.
func (w *neo4jWalk) each(ctx context.Context, kind string, fn func(*GraphExportPageResponse) error) error {
	cursor := ""
	for {
		page, err := w.pager(ctx, GraphExportPageRequest{Kind: kind, Cursor: cursor, Limit: w.pageSize})
		if err != nil {
			return fmt.Errorf("read %s: %w", kind, err)
		}
		if err := fn(page); err != nil {
			return err
		}
		if page.NextCursor == "" {
			return nil
		}
		if page.NextCursor == cursor {
			return fmt.Errorf("read %s: the cursor did not advance", kind)
		}
		cursor = page.NextCursor
	}
}

// --- CSV -------------------------------------------------------------------

// The CSV header is written before the rows and names every column with its
// type, which is known only once every row has been seen. So each walk goes
// to a spool file first, one JSON line per row, and the CSV is written from it.

func (w *neo4jWalk) writeCSV(ctx context.Context, dir string) (*Neo4jExportResult, error) {
	res := &Neo4jExportResult{Format: "csv"}
	ids := make(map[string]struct{})

	nodeCols := newNeo4jColumns()
	nodeSpool, err := newNeo4jSpool(dir)
	if err != nil {
		return nil, err
	}
	defer nodeSpool.remove()
	if err := w.each(ctx, graphExportKindNodes, func(p *GraphExportPageResponse) error {
		for _, n := range p.Nodes {
			if _, dup := ids[n.ID]; dup {
				continue
			}
			ids[n.ID] = struct{}{}
			nodeCols.observe(n.Properties)
			if err := nodeSpool.add(n); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	relCols := newNeo4jColumns()
	relSpool, err := newNeo4jSpool(dir)
	if err != nil {
		return nil, err
	}
	defer relSpool.remove()
	seen := make(map[string]struct{})
	if err := w.each(ctx, graphExportKindEdges, func(p *GraphExportPageResponse) error {
		for _, e := range p.Edges {
			if _, dup := seen[e.ID]; dup {
				continue
			}
			seen[e.ID] = struct{}{}
			_, from := ids[e.From]
			_, to := ids[e.To]
			if !from || !to {
				res.SkippedRelationships++
				continue
			}
			relCols.observe(e.Properties)
			if err := relSpool.add(e); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	nodesPath := filepath.Join(dir, "nodes.csv")
	nodeFixed := []string{"id:ID", ":LABEL", "content"}
	nodeNames := nodeCols.names(map[string]bool{"id": true, "content": true})
	n, err := writeNeo4jCSV(nodesPath, nodeSpool, nodeFixed, nodeCols, nodeNames, func(line []byte, props *map[string]any) ([]string, error) {
		var node GraphExportNode
		if err := decodeSpoolLine(line, &node); err != nil {
			return nil, err
		}
		*props = node.Properties
		return []string{node.ID, neo4jCSVLabels(node.Type), node.Content}, nil
	})
	if err != nil {
		return nil, err
	}
	res.Nodes = n

	relsPath := filepath.Join(dir, "relationships.csv")
	relFixed := []string{":START_ID", ":END_ID", ":TYPE", "id", "weight:double"}
	relNames := relCols.names(map[string]bool{"id": true, "weight": true})
	r, err := writeNeo4jCSV(relsPath, relSpool, relFixed, relCols, relNames, func(line []byte, props *map[string]any) ([]string, error) {
		var edge GraphExportEdge
		if err := decodeSpoolLine(line, &edge); err != nil {
			return nil, err
		}
		*props = edge.Properties
		return []string{edge.From, edge.To, neo4jCSVToken(edge.Type, neo4jDefaultRelType), edge.ID, formatNeo4jDouble(edge.Weight)}, nil
	})
	if err != nil {
		return nil, err
	}
	res.Relationships = r
	res.Files = []string{nodesPath, relsPath}
	res.ImportCommand = fmt.Sprintf(
		"neo4j-admin database import full neo4j --nodes=%s --relationships=%s --array-delimiter=U+001F --multiline-fields=true",
		shellQuote(nodesPath), shellQuote(relsPath))
	return res, nil
}

func writeNeo4jCSV(path string, spool *neo4jSpool, fixed []string, cols *neo4jColumns, names map[string]string,
	row func(line []byte, props *map[string]any) ([]string, error)) (int, error) {
	keys := cols.keys()
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	buf := bufio.NewWriterSize(f, 1<<20)
	out := csv.NewWriter(buf)
	header := append([]string(nil), fixed...)
	for _, k := range keys {
		header = append(header, names[k]+":"+cols.kind(k).header())
	}
	if err := out.Write(header); err != nil {
		_ = f.Close()
		return 0, err
	}
	count := 0
	err = spool.each(func(line []byte) error {
		var props map[string]any
		record, err := row(line, &props)
		if err != nil {
			return err
		}
		for _, k := range keys {
			record = append(record, cols.kind(k).csvCell(props[k]))
		}
		count++
		return out.Write(record)
	})
	if err == nil {
		out.Flush()
		err = out.Error()
	}
	if err == nil {
		err = buf.Flush()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return count, err
}

// neo4jCSVLabels is the :LABEL cell: CortexNode, and the type when there is one.
func neo4jCSVLabels(nodeType string) string {
	t := neo4jCSVToken(nodeType, "")
	if t == "" || t == Neo4jNodeLabel {
		return Neo4jNodeLabel
	}
	return Neo4jNodeLabel + neo4jArrayDelimiter + t
}

// neo4jCSVToken is a label or type as a CSV cell: the delimiter is the one
// character it cannot hold.
func neo4jCSVToken(s, fallback string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, neo4jArrayDelimiter, " "))
	if s == "" {
		return fallback
	}
	return s
}

// --- Cypher ----------------------------------------------------------------

// neo4jCypherBatch is how many rows one UNWIND statement carries.
const neo4jCypherBatch = 500

func (w *neo4jWalk) writeCypher(ctx context.Context, dir string) (*Neo4jExportResult, error) {
	res := &Neo4jExportResult{Format: "cypher"}
	path := filepath.Join(dir, "import.cypher")
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	out := bufio.NewWriterSize(f, 1<<20)
	fail := func(err error) (*Neo4jExportResult, error) {
		_ = f.Close()
		return nil, err
	}
	fmt.Fprintf(out, "CREATE CONSTRAINT cortexdb_node_id IF NOT EXISTS FOR (n:%s) REQUIRE n.id IS UNIQUE;\n", Neo4jNodeLabel)

	ids := make(map[string]struct{})
	if err := w.each(ctx, graphExportKindNodes, func(p *GraphExportPageResponse) error {
		groups := map[string][]string{}
		for _, n := range p.Nodes {
			if _, dup := ids[n.ID]; dup {
				continue
			}
			ids[n.ID] = struct{}{}
			props := map[string]any{}
			if n.Content != "" {
				props["content"] = n.Content
			}
			for k, v := range n.Properties {
				props[neo4jCypherName(k, n.Properties, map[string]bool{"id": true, "content": true})] = v
			}
			label := strings.TrimSpace(n.Type)
			if label == Neo4jNodeLabel {
				label = ""
			}
			groups[label] = append(groups[label], "{id: "+cypherString(n.ID)+", props: "+cypherMap(props)+"}")
			res.Nodes++
		}
		return writeCypherGroups(out, groups, func(label string) string {
			set := "SET n += row.props"
			if label != "" {
				set += ", n:" + cypherName(label)
			}
			return "MERGE (n:" + Neo4jNodeLabel + " {id: row.id}) " + set
		})
	}); err != nil {
		return fail(err)
	}

	seen := make(map[string]struct{})
	if err := w.each(ctx, graphExportKindEdges, func(p *GraphExportPageResponse) error {
		groups := map[string][]string{}
		for _, e := range p.Edges {
			if _, dup := seen[e.ID]; dup {
				continue
			}
			seen[e.ID] = struct{}{}
			_, from := ids[e.From]
			_, to := ids[e.To]
			if !from || !to {
				res.SkippedRelationships++
				continue
			}
			props := map[string]any{"weight": e.Weight}
			for k, v := range e.Properties {
				props[neo4jCypherName(k, e.Properties, map[string]bool{"id": true, "weight": true})] = v
			}
			typ := strings.TrimSpace(e.Type)
			if typ == "" {
				typ = neo4jDefaultRelType
			}
			groups[typ] = append(groups[typ], "{id: "+cypherString(e.ID)+", from: "+cypherString(e.From)+", to: "+cypherString(e.To)+", props: "+cypherMap(props)+"}")
			res.Relationships++
		}
		return writeCypherGroups(out, groups, func(typ string) string {
			return "MATCH (a:" + Neo4jNodeLabel + " {id: row.from}) MATCH (b:" + Neo4jNodeLabel + " {id: row.to}) " +
				"MERGE (a)-[r:" + cypherName(typ) + " {id: row.id}]->(b) SET r += row.props"
		})
	}); err != nil {
		return fail(err)
	}
	if err := out.Flush(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	res.Files = []string{path}
	res.ImportCommand = "cypher-shell -a neo4j://localhost:7687 -u neo4j -f " + shellQuote(path)
	return res, nil
}

// writeCypherGroups writes one UNWIND statement per batch of each group, the
// groups in name order so the script is the same for the same graph.
func writeCypherGroups(out *bufio.Writer, groups map[string][]string, body func(name string) string) error {
	names := make([]string, 0, len(groups))
	for name := range groups {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		rows := groups[name]
		for start := 0; start < len(rows); start += neo4jCypherBatch {
			end := min(start+neo4jCypherBatch, len(rows))
			if _, err := fmt.Fprintf(out, "UNWIND [%s] AS row %s;\n", strings.Join(rows[start:end], ", "), body(name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// neo4jCypherName is the name a property key is written under: the key, or
// prop_<key> when the key is one the export writes itself (and prop_ again
// while that name is a key of the same map too).
func neo4jCypherName(key string, all map[string]any, reserved map[string]bool) string {
	if !reserved[key] {
		return key
	}
	name := "prop_" + key
	for {
		if _, taken := all[name]; !taken && !reserved[name] {
			return name
		}
		name = "prop_" + name
	}
}

// cypherName quotes a label, type or key with backticks.
func cypherName(s string) string {
	return "`" + strings.ReplaceAll(s, "`", "``") + "`"
}

// cypherMap is a map literal of the values Neo4j can store, keys in order. A
// null is left out: Neo4j has no null property.
func cypherMap(m map[string]any) string {
	keys := make([]string, 0, len(m))
	for k, v := range m {
		if v != nil {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(cypherName(k))
		b.WriteString(": ")
		b.WriteString(cypherValue(m[k]))
	}
	b.WriteByte('}')
	return b.String()
}

// cypherValue is a property value as a literal: a scalar as itself, a list of
// one kind of scalar as a list, anything else as its JSON text.
func cypherValue(v any) string {
	kind := neo4jKindOf(v)
	switch kind {
	case neo4jBool, neo4jLong, neo4jDouble, neo4jString:
		return cypherScalar(kind, v)
	case neo4jBoolList, neo4jLongList, neo4jDoubleList, neo4jStringList:
		items := v.([]any)
		parts := make([]string, len(items))
		for i, item := range items {
			parts[i] = cypherScalar(kind.element(), item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case neo4jEmptyList:
		return "[]"
	default:
		return cypherString(jsonText(v))
	}
}

func cypherScalar(kind neo4jKind, v any) string {
	switch kind {
	case neo4jBool:
		return strconv.FormatBool(v.(bool))
	case neo4jLong:
		return longText(v)
	case neo4jDouble:
		s := formatNeo4jDouble(toFloat(v))
		if !strings.ContainsAny(s, ".eE") {
			s += ".0"
		}
		return s
	default:
		return cypherString(v.(string))
	}
}

// cypherString is a single-quoted string literal.
func cypherString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// --- Property kinds --------------------------------------------------------

// neo4jKind is what Neo4j can store a value as.
type neo4jKind int

const (
	neo4jNone       neo4jKind = iota // null, or a list with nothing in it
	neo4jBool                        // boolean
	neo4jLong                        // an integer that fits 64 bits
	neo4jDouble                      // any other number
	neo4jString                      // string
	neo4jBoolList                    // boolean[]
	neo4jLongList                    // long[]
	neo4jDoubleList                  // double[]
	neo4jStringList                  // string[]
	neo4jJSON                        // anything else, written as JSON text
	neo4jEmptyList                   // [], which fits any list column
)

func (k neo4jKind) element() neo4jKind {
	switch k {
	case neo4jBoolList:
		return neo4jBool
	case neo4jLongList:
		return neo4jLong
	case neo4jDoubleList:
		return neo4jDouble
	case neo4jStringList:
		return neo4jString
	}
	return neo4jNone
}

func (k neo4jKind) list() neo4jKind {
	switch k {
	case neo4jBool:
		return neo4jBoolList
	case neo4jLong:
		return neo4jLongList
	case neo4jDouble:
		return neo4jDoubleList
	case neo4jString:
		return neo4jStringList
	}
	return neo4jJSON
}

func (k neo4jKind) header() string {
	switch k {
	case neo4jBool:
		return "boolean"
	case neo4jLong:
		return "long"
	case neo4jDouble:
		return "double"
	case neo4jBoolList:
		return "boolean[]"
	case neo4jLongList:
		return "long[]"
	case neo4jDoubleList:
		return "double[]"
	case neo4jStringList, neo4jEmptyList:
		return "string[]"
	}
	return "string"
}

// neo4jKindOf is the kind of one value.
func neo4jKindOf(v any) neo4jKind {
	switch x := v.(type) {
	case nil:
		return neo4jNone
	case bool:
		return neo4jBool
	case string:
		return neo4jString
	case json.Number:
		if _, err := strconv.ParseInt(string(x), 10, 64); err == nil {
			return neo4jLong
		}
		if f, err := x.Float64(); err == nil && !math.IsInf(f, 0) {
			return neo4jDouble
		}
		return neo4jString
	case float64, float32:
		// A Go float is a double even when it is whole: the store's own pages
		// carry json.Number, so a float here was put by a caller as a float,
		// as an edge's weight is.
		return neo4jDouble
	case int, int8, int16, int32, int64, uint8, uint16, uint32:
		return neo4jLong
	case []any:
		if len(x) == 0 {
			return neo4jEmptyList
		}
		elem := neo4jNone
		for _, item := range x {
			k := neo4jKindOf(item)
			if k < neo4jBool || k > neo4jString {
				return neo4jJSON
			}
			elem = mergeNeo4jScalar(elem, k)
			if elem == neo4jJSON {
				return neo4jJSON
			}
		}
		return elem.list()
	}
	return neo4jJSON
}

// mergeNeo4jScalar is the kind that holds both: an integer and a fraction
// make a double, anything else that differs does not fit one scalar kind.
func mergeNeo4jScalar(a, b neo4jKind) neo4jKind {
	switch {
	case a == neo4jNone:
		return b
	case a == b:
		return a
	case (a == neo4jLong && b == neo4jDouble) || (a == neo4jDouble && b == neo4jLong):
		return neo4jDouble
	}
	return neo4jJSON
}

// mergeNeo4jKind is the column kind that holds both kinds of value. When they
// do not fit one Neo4j type the column is a string of each value's text.
func mergeNeo4jKind(a, b neo4jKind) neo4jKind {
	switch {
	case b == neo4jNone:
		return a
	case a == neo4jNone:
		return b
	case a == b:
		return a
	case a == neo4jEmptyList && b >= neo4jBoolList && b <= neo4jStringList:
		return b
	case b == neo4jEmptyList && a >= neo4jBoolList && a <= neo4jStringList:
		return a
	case a >= neo4jBool && a <= neo4jString && b >= neo4jBool && b <= neo4jString:
		if m := mergeNeo4jScalar(a, b); m != neo4jJSON {
			return m
		}
	case a >= neo4jBoolList && a <= neo4jStringList && b >= neo4jBoolList && b <= neo4jStringList:
		if m := mergeNeo4jScalar(a.element(), b.element()); m != neo4jJSON {
			return m.list()
		}
	}
	return neo4jJSON
}

// csvCell is a value written into a column of this kind. A value the column
// does not hold as itself is written as its text, which is what a string
// column of mixed values holds.
func (k neo4jKind) csvCell(v any) string {
	if v == nil {
		return ""
	}
	switch k {
	case neo4jBool:
		return strconv.FormatBool(v.(bool))
	case neo4jLong:
		return longText(v)
	case neo4jDouble:
		return formatNeo4jDouble(toFloat(v))
	case neo4jBoolList, neo4jLongList, neo4jDoubleList, neo4jStringList, neo4jEmptyList:
		items := v.([]any)
		elem := k.element()
		parts := make([]string, len(items))
		for i, item := range items {
			if elem == neo4jNone {
				elem = neo4jString
			}
			parts[i] = elem.csvCell(item)
		}
		return strings.Join(parts, neo4jArrayDelimiter)
	}
	if s, ok := v.(string); ok {
		return s
	}
	return jsonText(v)
}

// neo4jColumns gathers the property keys of a walk and the kind each column
// must have to hold every value seen under it.
type neo4jColumns struct {
	kinds map[string]neo4jKind
}

func newNeo4jColumns() *neo4jColumns { return &neo4jColumns{kinds: map[string]neo4jKind{}} }

func (c *neo4jColumns) observe(props map[string]any) {
	for k, v := range props {
		kind := neo4jKindOf(v)
		// A string list whose text holds the delimiter would split in two:
		// such a column is written as JSON text instead.
		if kind == neo4jStringList {
			for _, item := range v.([]any) {
				if strings.Contains(item.(string), neo4jArrayDelimiter) {
					kind = neo4jJSON
					break
				}
			}
		}
		prev, ok := c.kinds[k]
		if !ok {
			c.kinds[k] = kind
			continue
		}
		c.kinds[k] = mergeNeo4jKind(prev, kind)
	}
}

func (c *neo4jColumns) kind(key string) neo4jKind {
	k := c.kinds[key]
	if k == neo4jNone {
		return neo4jString
	}
	return k
}

func (c *neo4jColumns) keys() []string {
	keys := make([]string, 0, len(c.kinds))
	for k := range c.kinds {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// names maps each key to its header name: ':' cannot be in a CSV header name
// (it starts the type), and a reserved name or a name another key already
// took gets prop_ in front.
func (c *neo4jColumns) names(reserved map[string]bool) map[string]string {
	taken := map[string]bool{}
	for r := range reserved {
		taken[r] = true
	}
	keys := c.keys()
	out := make(map[string]string, len(keys))
	// Keys that need no change keep their name first, so a rename never takes
	// a name a key had as itself.
	for _, k := range keys {
		if !strings.Contains(k, ":") && !reserved[k] {
			out[k] = k
			taken[k] = true
		}
	}
	for _, k := range keys {
		if _, done := out[k]; done {
			continue
		}
		name := strings.ReplaceAll(k, ":", "_")
		if taken[name] {
			name = "prop_" + name
		}
		for taken[name] {
			name = "prop_" + name
		}
		out[k] = name
		taken[name] = true
	}
	return out
}

// --- Spool -----------------------------------------------------------------

type neo4jSpool struct {
	f *os.File
	w *bufio.Writer
}

func newNeo4jSpool(dir string) (*neo4jSpool, error) {
	f, err := os.CreateTemp(dir, ".cortexdb-neo4j-*.jsonl")
	if err != nil {
		return nil, err
	}
	return &neo4jSpool{f: f, w: bufio.NewWriterSize(f, 1<<20)}, nil
}

func (s *neo4jSpool) add(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := s.w.Write(data); err != nil {
		return err
	}
	return s.w.WriteByte('\n')
}

func (s *neo4jSpool) each(fn func(line []byte) error) error {
	if err := s.w.Flush(); err != nil {
		return err
	}
	if _, err := s.f.Seek(0, 0); err != nil {
		return err
	}
	r := bufio.NewReaderSize(s.f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			if ferr := fn(line); ferr != nil {
				return ferr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (s *neo4jSpool) remove() {
	_ = s.f.Close()
	_ = os.Remove(s.f.Name())
}

func decodeSpoolLine(line []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	return dec.Decode(v)
}

// --- Values ----------------------------------------------------------------

func longText(v any) string {
	switch x := v.(type) {
	case json.Number:
		return string(x)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case float32:
		return strconv.FormatInt(int64(x), 10)
	}
	return fmt.Sprint(v)
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case int32:
		return float64(x)
	}
	return 0
}

func formatNeo4jDouble(f float64) string {
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func jsonText(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(data)
}

// shellQuote quotes a path for the printed command when it needs it.
func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`!*?[]{}()<>|&;#~") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
