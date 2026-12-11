package cortexdb

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// The typed memory interface. A node declares what it reads from and writes
// to the knowledge graph and memory; the store does the reading and writing,
// through the same toolbox the MCP surface uses, so a workflow node reaches
// memory by no path an agent could not.
//
// Reads run when the node is claimed, and their results become input
// properties the node's contract checks. Writes are recorded in the outbox
// in the transaction that accepts the report, and applied after it commits.
// Each carries an id that is stable across a retry of the apply (wf:<instance>
// :<node>:<attempt>:<index>), so a crash between the report and the apply is
// mended by applying the outbox again: the same write lands on the same
// record. Every written record carries the instance and node that wrote it.

// workflowMemoryReads maps a read op to the tool it runs.
var workflowMemoryReads = map[string]string{
	"recall":        "knowledge_memory_recall",
	"expand":        "expand_graph",
	"cypher":        "graph_cypher_query",
	"find":          "find_nodes",
	"verify_claims": "verify_claims",
	"check_sources": "check_against_sources",
	"shacl":         "knowledge_graph_shacl_validate",
	"history":       "graph_history",
	"conflicts":     "memory_conflicts_scan",
	"paths":         "search_paths",
	"capabilities":  "capability_discover",
	"plan_chain":    "capability_plan_chain",
	"composites":    "capability_suggest_composites",
	"skills":        "skill_discover",
	"experiences":   "experience_recall",
}

// workflowMemoryWrites maps a write op to the tool it runs.
var workflowMemoryWrites = map[string]string{
	"memory":    "memory_save",
	"knowledge": "knowledge_save",
	"entities":  "upsert_entities",
	"relations": "upsert_relations",
}

var workflowTemplate = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_.-]*)\s*\}\}`)

// checkWorkflowTemplates refuses a template that reads anything but the
// node's input (and, in a write, its output).
func checkWorkflowTemplates(args map[string]any, write bool) error {
	var bad error
	walkWorkflowStrings(args, func(s string) {
		for _, m := range workflowTemplate.FindAllStringSubmatch(s, -1) {
			root, _, _ := strings.Cut(m[1], ".")
			if root == "input" || (write && root == "output") {
				continue
			}
			if bad == nil {
				want := "{{input.<path>}}"
				if write {
					want += " or {{output.<path>}}"
				}
				bad = fmt.Errorf("template {{%s}}: want %s", m[1], want)
			}
		}
	})
	return bad
}

// workflowTemplatesUse reports whether any template reads root.
func workflowTemplatesUse(args map[string]any, root string) bool {
	used := false
	walkWorkflowStrings(args, func(s string) {
		for _, m := range workflowTemplate.FindAllStringSubmatch(s, -1) {
			if r, _, _ := strings.Cut(m[1], "."); r == root {
				used = true
			}
		}
	})
	return used
}

func walkWorkflowStrings(v any, fn func(string)) {
	switch x := v.(type) {
	case string:
		fn(x)
	case map[string]any:
		for _, e := range x {
			walkWorkflowStrings(e, fn)
		}
	case []any:
		for _, e := range x {
			walkWorkflowStrings(e, fn)
		}
	}
}

// renderWorkflowArgs fills the templates. A string that is one template whole
// takes the value's own type; a template inside a longer string is written
// as text (JSON for anything but a string). A path that is not there is an
// error: a write with a hole in it is not the write the node declared.
func renderWorkflowArgs(args map[string]any, scope map[string]any) (map[string]any, error) {
	out, err := renderWorkflowValue(args, scope)
	if err != nil {
		return nil, err
	}
	m, _ := out.(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func renderWorkflowValue(v any, scope map[string]any) (any, error) {
	switch x := v.(type) {
	case string:
		if m := workflowTemplate.FindStringSubmatchIndex(x); m != nil && m[0] == 0 && m[1] == len(x) {
			return lookupWorkflowPath(scope, x[m[2]:m[3]])
		}
		var bad error
		s := workflowTemplate.ReplaceAllStringFunc(x, func(t string) string {
			path := workflowTemplate.FindStringSubmatch(t)[1]
			val, err := lookupWorkflowPath(scope, path)
			if err != nil {
				if bad == nil {
					bad = err
				}
				return ""
			}
			if s, ok := val.(string); ok {
				return s
			}
			b, _ := json.Marshal(val)
			return string(b)
		})
		return s, bad
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			r, err := renderWorkflowValue(e, scope)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			r, err := renderWorkflowValue(e, scope)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	}
	return v, nil
}

// lookupWorkflowPath reads a dotted path through objects. An array index is
// a number segment.
func lookupWorkflowPath(scope map[string]any, path string) (any, error) {
	var cur any = scope
	for _, seg := range strings.Split(path, ".") {
		switch c := cur.(type) {
		case map[string]any:
			next, ok := c[seg]
			if !ok {
				return nil, fmt.Errorf("{{%s}}: %s is not there", path, seg)
			}
			cur = next
		case []any:
			var i int
			if _, err := fmt.Sscanf(seg, "%d", &i); err != nil || i < 0 || i >= len(c) {
				return nil, fmt.Errorf("{{%s}}: %s is not an index of a list of %d", path, seg, len(c))
			}
			cur = c[i]
		default:
			return nil, fmt.Errorf("{{%s}}: %s is not inside an object", path, seg)
		}
	}
	return cur, nil
}

// runWorkflowRead resolves one declared read.
func (db *DB) runWorkflowRead(ctx context.Context, op WorkflowMemoryOp, input map[string]any) (any, error) {
	args, err := renderWorkflowArgs(op.Args, map[string]any{"input": input})
	if err != nil {
		return nil, err
	}
	// A read op must never mutate the store.
	if op.Op == "conflicts" {
		args["dry_run"] = true
	}
	return db.callWorkflowMemoryTool(ctx, workflowMemoryReads[op.Op], args)
}

// workflowWriteArgs is a declared write, rendered, with its stable id and its
// provenance in place.
func workflowWriteArgs(op WorkflowMemoryOp, input, output map[string]any, instanceID, nodeID string, attempt, idx int) (map[string]any, error) {
	args, err := renderWorkflowArgs(op.Args, map[string]any{"input": input, "output": output})
	if err != nil {
		return nil, err
	}
	if err := stampWorkflowWrite(op.Op, args, instanceID, nodeID, attempt, fmt.Sprintf("wf:%s:%s:%d:%d", instanceID, nodeID, attempt, idx)); err != nil {
		return nil, err
	}
	return args, nil
}

// stampWorkflowWrite gives a write the store makes for a node its stable id,
// when the write names none, and the node's provenance.
func stampWorkflowWrite(op string, args map[string]any, instanceID, nodeID string, attempt int, stable string) error {
	prov := map[string]any{"workflow_instance": instanceID, "workflow_node": nodeID, "workflow_attempt": fmt.Sprint(attempt)}
	stamp := func(m map[string]any) {
		meta, _ := m["metadata"].(map[string]any)
		if meta == nil {
			meta = map[string]any{}
		}
		for k, v := range prov {
			meta[k] = v
		}
		m["metadata"] = meta
	}
	switch op {
	case "memory":
		if s, _ := args["memory_id"].(string); s == "" {
			args["memory_id"] = stable
		}
		stamp(args)
	case "knowledge":
		if s, _ := args["knowledge_id"].(string); s == "" {
			args["knowledge_id"] = stable
		}
		stamp(args)
	case "entities", "relations":
		// Entities are keyed by their names and relations by their ends and
		// type, so a second apply rewrites the same records.
		list, _ := args[op].([]any)
		if len(list) == 0 {
			return fmt.Errorf("%s: the write names no %s", op, op)
		}
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				stamp(m)
			}
		}
	}
	return nil
}

// callWorkflowMemoryTool runs a toolbox tool on plain JSON arguments and
// returns its result as plain JSON.
func (db *DB) callWorkflowMemoryTool(ctx context.Context, tool string, args map[string]any) (any, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	resp, err := db.GraphRAGTools().Call(ctx, tool, raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", tool, err)
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return nil, err
	}
	var plain any
	if err := json.Unmarshal(b, &plain); err != nil {
		return nil, err
	}
	return plain, nil
}
