package cortexdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Saving a workflow graph, and the checks a patch to a running one passes
// too: the graph is a DAG, every tool it names is registered (and pinned to
// the version it was checked against), every schema compiles, decisions and
// validations are wired the way their gates need, and every edge carries what
// the node at its end requires — the schema validator's half that runs
// before anything executes.

var workflowNodeIDPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,63}$`)

// SaveWorkflowDefinition checks a workflow graph and saves it as the next
// version of its id. Tool names are pinned to their latest versions.
func (db *DB) SaveWorkflowDefinition(ctx context.Context, def WorkflowDefinition) (WorkflowDefinition, error) {
	def.ID = strings.TrimSpace(def.ID)
	if !workflowNamePattern.MatchString(def.ID) {
		return WorkflowDefinition{}, fmt.Errorf("cortexdb: save workflow: %q is not an id", def.ID)
	}
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return WorkflowDefinition{}, err
	}
	if _, err := getWorkflowPolicy(ctx, db.queryRow, def.Policy); err != nil {
		return WorkflowDefinition{}, fmt.Errorf("cortexdb: save workflow %s: %w", def.ID, err)
	}
	if len(def.InputSchema) > 0 {
		if _, err := compileWorkflowSchema(def.InputSchema); err != nil {
			return WorkflowDefinition{}, fmt.Errorf("cortexdb: save workflow %s: input schema: %w", def.ID, err)
		}
	}
	nodes, err := checkWorkflowGraph(ctx, db.queryRow, def.InputSchema, def.Nodes)
	if err != nil {
		return WorkflowDefinition{}, fmt.Errorf("cortexdb: save workflow %s: %w", def.ID, err)
	}
	def.Nodes = nodes
	err = db.workflowTx(ctx, func(t *wfTx) error {
		var latest sql.NullInt64
		if err := t.queryRow(ctx, `SELECT MAX(version) FROM workflow_definitions WHERE id = ?`, def.ID).Scan(&latest); err != nil {
			return err
		}
		def.Version = int(latest.Int64) + 1
		def.CreatedAt = t.now.Truncate(time.Millisecond)
		spec, err := json.Marshal(def)
		if err != nil {
			return err
		}
		_, err = t.exec(ctx, `INSERT INTO workflow_definitions (id, version, spec, created_ms) VALUES (?, ?, ?, ?)`,
			def.ID, def.Version, string(spec), t.now.UnixMilli())
		return err
	})
	if err != nil {
		return WorkflowDefinition{}, fmt.Errorf("cortexdb: save workflow %s: %w", def.ID, err)
	}
	return def, nil
}

// GetWorkflowDefinition reads "id" (its latest version) or "id@version".
func (db *DB) GetWorkflowDefinition(ctx context.Context, ref string) (WorkflowDefinition, error) {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return WorkflowDefinition{}, err
	}
	return getWorkflowDefinition(ctx, db.queryRow, ref)
}

func getWorkflowDefinition(ctx context.Context, queryRow rowQuerier, ref string) (WorkflowDefinition, error) {
	id, version, err := splitWorkflowRef(ref)
	if err != nil {
		return WorkflowDefinition{}, fmt.Errorf("cortexdb: workflow %w", err)
	}
	var spec string
	if version == 0 {
		err = queryRow(ctx, `SELECT spec FROM workflow_definitions WHERE id = ? ORDER BY version DESC LIMIT 1`, id).Scan(&spec)
	} else {
		err = queryRow(ctx, `SELECT spec FROM workflow_definitions WHERE id = ? AND version = ?`, id, version).Scan(&spec)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return WorkflowDefinition{}, fmt.Errorf("cortexdb: workflow %s is not saved: %w", ref, errWorkflowNotFound)
	}
	if err != nil {
		return WorkflowDefinition{}, err
	}
	var def WorkflowDefinition
	if err := json.Unmarshal([]byte(spec), &def); err != nil {
		return WorkflowDefinition{}, err
	}
	return def, nil
}

// checkWorkflowGraph checks a whole graph and returns its nodes in run order
// (topological, the declared order wherever dependencies allow), with tool
// names pinned.
func checkWorkflowGraph(ctx context.Context, queryRow rowQuerier, input map[string]any, nodes []WorkflowNode) ([]WorkflowNode, error) {
	if len(nodes) == 0 {
		return nil, fmt.Errorf("a workflow needs at least one node")
	}
	byID := make(map[string]*WorkflowNode, len(nodes))
	out := make([]WorkflowNode, len(nodes))
	copy(out, nodes)
	for i := range out {
		n := &out[i]
		n.ID = strings.TrimSpace(n.ID)
		if !workflowNodeIDPattern.MatchString(n.ID) || n.ID == "input" {
			return nil, fmt.Errorf("node %q: an id is a letter or _ then letters, digits, _ or -, and not \"input\"", n.ID)
		}
		if _, dup := byID[n.ID]; dup {
			return nil, fmt.Errorf("node %s is declared twice", n.ID)
		}
		if !isWorkflowKind(n.Kind) {
			return nil, fmt.Errorf("node %s: kind %q: want reasoning, execution, decision or validation", n.ID, n.Kind)
		}
		byID[n.ID] = n
	}
	for i := range out {
		n := &out[i]
		for _, p := range n.After {
			if _, ok := byID[p]; !ok {
				return nil, fmt.Errorf("node %s comes after %s, which is not in the graph", n.ID, p)
			}
			if p == n.ID {
				return nil, fmt.Errorf("node %s comes after itself", n.ID)
			}
		}
	}
	order, err := workflowTopoOrder(out)
	if err != nil {
		return nil, err
	}
	sorted := make([]WorkflowNode, 0, len(out))
	for _, i := range order {
		sorted = append(sorted, out[i])
	}
	byID = make(map[string]*WorkflowNode, len(sorted))
	for i := range sorted {
		byID[sorted[i].ID] = &sorted[i]
	}
	ancestors := workflowAncestors(sorted)

	branchOf := map[string]string{}
	for i := range sorted {
		n := &sorted[i]
		if err := checkWorkflowNode(ctx, queryRow, input, n, byID, ancestors[n.ID]); err != nil {
			return nil, fmt.Errorf("node %s: %w", n.ID, err)
		}
		for branch, starts := range n.Branches {
			for _, s := range starts {
				if prev, taken := branchOf[s]; taken {
					return nil, fmt.Errorf("node %s starts two branches (%s and %s:%s)", s, prev, n.ID, branch)
				}
				branchOf[s] = n.ID + ":" + branch
			}
		}
	}
	return sorted, nil
}

func checkWorkflowNode(ctx context.Context, queryRow rowQuerier, input map[string]any, n *WorkflowNode, byID map[string]*WorkflowNode, ancestors map[string]bool) error {
	for _, schema := range []struct {
		name string
		s    map[string]any
	}{{"input schema", n.InputSchema}, {"output schema", n.OutputSchema}} {
		if len(schema.s) == 0 {
			continue
		}
		if _, err := compileWorkflowSchema(schema.s); err != nil {
			return fmt.Errorf("%s: %w", schema.name, err)
		}
	}
	if len(n.InputSchema) > 0 && !schemaAllowsType(n.InputSchema, "object") {
		return fmt.Errorf("the input schema must describe an object: the input is a set of named properties")
	}

	// Tools: registered, pinned.
	if n.Kind == WorkflowExecution && len(n.Tools) == 0 {
		return fmt.Errorf("an execution node names the tools it may call")
	}
	pinned := make([]string, 0, len(n.Tools))
	for _, ref := range n.Tools {
		tool, err := getWorkflowTool(ctx, queryRow, ref)
		if err != nil {
			return err
		}
		p := fmt.Sprintf("%s@%d", tool.Name, tool.Version)
		if !slices.Contains(pinned, p) {
			pinned = append(pinned, p)
		}
	}
	n.Tools = pinned

	// Decisions and validations.
	if n.Kind == WorkflowDecision {
		if len(n.Branches) < 2 {
			return fmt.Errorf("a decision declares at least two branches")
		}
		for branch, starts := range n.Branches {
			if strings.TrimSpace(branch) == "" || len(starts) == 0 {
				return fmt.Errorf("branch %q names no node", branch)
			}
			for _, s := range starts {
				child, ok := byID[s]
				if !ok {
					return fmt.Errorf("branch %s starts at %s, which is not in the graph", branch, s)
				}
				if !slices.Contains(child.After, n.ID) {
					return fmt.Errorf("branch %s starts at %s, which does not come after %s", branch, s, n.ID)
				}
			}
		}
	} else if len(n.Branches) > 0 {
		return fmt.Errorf("only a decision has branches")
	}
	if n.Kind == WorkflowValidation {
		if len(n.Validates) == 0 {
			return fmt.Errorf("a validation names the nodes it checks")
		}
		for _, v := range n.Validates {
			if !ancestors[v] {
				return fmt.Errorf("it validates %s, which does not come before it", v)
			}
		}
		if n.RedoFrom != "" && !ancestors[n.RedoFrom] {
			return fmt.Errorf("it redoes from %s, which does not come before it", n.RedoFrom)
		}
		if n.AutoValidate && len(n.Checks) == 0 {
			return fmt.Errorf("auto_validate requires at least one vertical-graph check")
		}
		for i, c := range n.Checks {
			if !isWorkflowGraphCheckKind(c.Kind) {
				return fmt.Errorf("check %d: kind %q: want verify_claims, check_sources or shacl", i, c.Kind)
			}
			if c.MaxUncited < 0 {
				return fmt.Errorf("check %d: max_uncited must be >= 0", i)
			}
			if err := checkWorkflowTemplates(c.Args, false); err != nil {
				return fmt.Errorf("check %d: %w", i, err)
			}
		}
	} else if len(n.Validates) > 0 || n.RedoFrom != "" || len(n.Checks) > 0 || n.AutoValidate {
		return fmt.Errorf("only a validation validates")
	}

	// Memory.
	provided := map[string]bool{}
	for i, op := range n.Memory.Reads {
		if _, ok := workflowMemoryReads[op.Op]; !ok {
			return fmt.Errorf("memory read %d: op %q: want recall, expand, cypher, find, verify_claims, check_sources, shacl, history, conflicts, paths, capabilities, plan_chain, composites, skills or experiences", i, op.Op)
		}
		if !workflowNodeIDPattern.MatchString(op.As) {
			return fmt.Errorf("memory read %d: \"as\" names the input property its result goes under", i)
		}
		if provided[op.As] {
			return fmt.Errorf("memory read %d: input property %s is filled twice", i, op.As)
		}
		provided[op.As] = true
		if err := checkWorkflowTemplates(op.Args, false); err != nil {
			return fmt.Errorf("memory read %d: %w", i, err)
		}
	}
	for i, op := range n.Memory.Writes {
		if _, ok := workflowMemoryWrites[op.Op]; !ok {
			return fmt.Errorf("memory write %d: op %q: want memory, knowledge, entities or relations", i, op.Op)
		}
		if op.As != "" {
			return fmt.Errorf("memory write %d: \"as\" is for a read", i)
		}
		if err := checkWorkflowTemplates(op.Args, true); err != nil {
			return fmt.Errorf("memory write %d: %w", i, err)
		}
		if len(n.OutputSchema) == 0 && workflowTemplatesUse(op.Args, "output") {
			return fmt.Errorf("memory write %d reads the output, and the node declares no output schema", i)
		}
	}

	// Bindings: each from an ancestor's declared output, of a type the
	// input contract takes.
	for prop, src := range n.Bind {
		if provided[prop] {
			return fmt.Errorf("input property %s is filled twice", prop)
		}
		provided[prop] = true
		from, err := workflowBindingSchema(src, input, byID, ancestors)
		if err != nil {
			return fmt.Errorf("bind %s: %w", prop, err)
		}
		want, declared := schemaProperty(n.InputSchema, prop)
		if len(n.InputSchema) > 0 && !declared && !schemaAllowsAdditional(n.InputSchema) {
			return fmt.Errorf("bind %s: the input schema has no property %s", prop, prop)
		}
		if declared && !workflowTypesCompatible(from, want) {
			return fmt.Errorf("bind %s: %s gives %s, the input contract wants %s", prop, src, schemaTypeWords(from), schemaTypeWords(want))
		}
	}
	for prop, value := range n.Const {
		if provided[prop] {
			return fmt.Errorf("input property %s is filled twice", prop)
		}
		provided[prop] = true
		if want, declared := schemaProperty(n.InputSchema, prop); declared {
			if err := validateWorkflowValue(want, value); err != nil {
				return fmt.Errorf("const %s: %w", prop, err)
			}
		}
	}
	if n.Kind == WorkflowValidation {
		provided["validated"] = true
	}
	for _, req := range schemaRequired(n.InputSchema) {
		if !provided[req] {
			return fmt.Errorf("the input contract requires %s, and nothing binds it", req)
		}
	}
	return nil
}

// workflowBindingSchema is the schema of what a binding source gives.
func workflowBindingSchema(src string, input map[string]any, byID map[string]*WorkflowNode, ancestors map[string]bool) (map[string]any, error) {
	parts := strings.Split(strings.TrimSpace(src), ".")
	if parts[0] == "input" {
		if len(input) == 0 {
			return nil, fmt.Errorf("%s reads the instance input, and the workflow declares no input schema", src)
		}
		s, ok := schemaAt(input, parts[1:])
		if !ok {
			return nil, fmt.Errorf("the workflow's input schema has no %s", strings.Join(parts[1:], "."))
		}
		return s, nil
	}
	if len(parts) < 2 || parts[1] != "output" {
		return nil, fmt.Errorf("%q: want input.<path> or <node>.output[.<path>]", src)
	}
	from, ok := byID[parts[0]]
	if !ok {
		return nil, fmt.Errorf("%s is not in the graph", parts[0])
	}
	if !ancestors[from.ID] {
		return nil, fmt.Errorf("%s does not come before it, so its output is not there to read", from.ID)
	}
	if len(from.OutputSchema) == 0 {
		return nil, fmt.Errorf("%s declares no output schema, so what it gives cannot be checked", from.ID)
	}
	s, ok := schemaAt(from.OutputSchema, parts[2:])
	if !ok {
		return nil, fmt.Errorf("%s's output schema has no %s", from.ID, strings.Join(parts[2:], "."))
	}
	return s, nil
}

// workflowTopoOrder orders the nodes so each comes after its parents, keeping
// the declared order wherever that holds, and refuses a cycle.
func workflowTopoOrder(nodes []WorkflowNode) ([]int, error) {
	index := make(map[string]int, len(nodes))
	for i, n := range nodes {
		index[n.ID] = i
	}
	indegree := make([]int, len(nodes))
	children := make([][]int, len(nodes))
	for i, n := range nodes {
		for _, p := range n.After {
			pi := index[p]
			children[pi] = append(children[pi], i)
			indegree[i]++
		}
	}
	ready := []int{}
	for i := range nodes {
		if indegree[i] == 0 {
			ready = append(ready, i)
		}
	}
	order := make([]int, 0, len(nodes))
	for len(ready) > 0 {
		sort.Ints(ready)
		i := ready[0]
		ready = ready[1:]
		order = append(order, i)
		for _, c := range children[i] {
			indegree[c]--
			if indegree[c] == 0 {
				ready = append(ready, c)
			}
		}
	}
	if len(order) != len(nodes) {
		stuck := []string{}
		for i := range nodes {
			if indegree[i] > 0 {
				stuck = append(stuck, nodes[i].ID)
			}
		}
		return nil, fmt.Errorf("the graph has a cycle through %s", strings.Join(stuck, ", "))
	}
	return order, nil
}

// workflowAncestors maps each node to every node it depends on, directly or
// not. The nodes must be in topological order.
func workflowAncestors(nodes []WorkflowNode) map[string]map[string]bool {
	out := make(map[string]map[string]bool, len(nodes))
	for _, n := range nodes {
		set := map[string]bool{}
		for _, p := range n.After {
			set[p] = true
			for a := range out[p] {
				set[a] = true
			}
		}
		out[n.ID] = set
	}
	return out
}

// --- Schema reading --------------------------------------------------------

// schemaAt walks object properties down a path.
func schemaAt(schema map[string]any, path []string) (map[string]any, bool) {
	cur := schema
	for _, p := range path {
		if p == "" {
			return nil, false
		}
		next, ok := schemaProperty(cur, p)
		if !ok {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func schemaProperty(schema map[string]any, name string) (map[string]any, bool) {
	props, _ := schema["properties"].(map[string]any)
	p, ok := props[name].(map[string]any)
	return p, ok
}

func schemaRequired(schema map[string]any) []string {
	var out []string
	switch r := schema["required"].(type) {
	case []any:
		for _, v := range r {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
	case []string:
		out = append(out, r...)
	}
	return out
}

func schemaAllowsAdditional(schema map[string]any) bool {
	v, ok := schema["additionalProperties"]
	if !ok {
		return true
	}
	if b, isBool := v.(bool); isBool {
		return b
	}
	return true
}

// schemaTypes is the set of JSON types a schema names (empty: any).
func schemaTypes(schema map[string]any) []string {
	switch t := schema["type"].(type) {
	case string:
		return []string{t}
	case []any:
		out := []string{}
		for _, v := range t {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return t
	}
	return nil
}

func schemaAllowsType(schema map[string]any, typ string) bool {
	types := schemaTypes(schema)
	return len(types) == 0 || slices.Contains(types, typ)
}

// workflowTypesCompatible reports whether every value the source schema
// allows has a type the target allows. An integer is a number.
func workflowTypesCompatible(from, to map[string]any) bool {
	want := schemaTypes(to)
	if len(want) == 0 {
		return true
	}
	have := schemaTypes(from)
	if len(have) == 0 {
		return false
	}
	for _, h := range have {
		if slices.Contains(want, h) || (h == "integer" && slices.Contains(want, "number")) {
			continue
		}
		return false
	}
	return true
}

func schemaTypeWords(schema map[string]any) string {
	types := schemaTypes(schema)
	if len(types) == 0 {
		return "a value of any type"
	}
	return strings.Join(types, " or ")
}
