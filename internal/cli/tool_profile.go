package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// The tools an agent is shown.
//
// Everything CortexDB does is a tool, some 180 of them. Their definitions run
// to about 45,000 tokens, which a host that loads every tool puts in front of
// every conversation, and some hosts refuse a list that long. So serve lists
// the tools everyday work needs and puts the rest behind three more:
// find_tools searches the whole catalogue, and call_read_tool and
// call_write_tool run what it finds.
//
// Nothing is taken off the server. A tool that is not listed still answers to
// its name, `cortexdb tool` reaches all of them, and CORTEXDB_TOOLS=all lists
// them all again.

// toolsEnv chooses what serve lists: "core" (the default), "all", or tool
// names and patterns separated by commas, as in "core,workflow_*".
const toolsEnv = "CORTEXDB_TOOLS"

// coreTools is what CORTEXDB_TOOLS=core lists: recall, the two stores an agent
// writes to, and reading the graph. A tool belongs here when the plugin's
// standing directive or most sessions call it; the rest are one find_tools
// away.
var coreTools = []string{
	"knowledge_memory_recall",
	"memory_save",
	"memory_update",
	"memory_delete",
	"memory_get",
	"memory_search",
	"memory_standing_rules",
	"knowledge_save",
	"knowledge_search",
	"knowledge_get",
	"graph_schema",
	"graph_cypher_query",
	"expand_graph",
	"recall_feedback",
	"contract_needs_attention",
	// The cortexdb-live mod calls these two itself, and a host lets a mod call
	// only the tools it was given.
	"graph_statistics",
	"ontology_list",
}

const (
	findToolsName = "find_tools"
	// Two callers rather than one, so that what a host is told of each is
	// true: a user who lets read-only tools run unasked has not agreed to a
	// delete, and one tool that could do both would have to be annotated as
	// the worst it can do.
	callReadToolName  = "call_read_tool"
	callWriteToolName = "call_write_tool"
)

// toolSelection is a parsed CORTEXDB_TOOLS.
type toolSelection struct {
	all      bool
	patterns []string
}

func parseToolSelection(spec string) (toolSelection, error) {
	fields := strings.FieldsFunc(spec, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	if len(fields) == 0 {
		fields = []string{"core"}
	}
	var sel toolSelection
	for _, f := range fields {
		switch f {
		case "all", "*":
			sel.all = true
		case "core":
			sel.patterns = append(sel.patterns, coreTools...)
		default:
			if _, err := path.Match(f, ""); err != nil {
				return toolSelection{}, fmt.Errorf("%s: %q is not a tool name or a pattern like workflow_*", toolsEnv, f)
			}
			sel.patterns = append(sel.patterns, f)
		}
	}
	return sel, nil
}

func (s toolSelection) lists(name string) bool {
	if s.all {
		return true
	}
	for _, p := range s.patterns {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

// toolGate stands in front of a server and decides which of its tools are
// listed. It reads the catalogue from the server each time rather than keeping
// one, so it cannot disagree with what the server would run.
type toolGate struct {
	sel    toolSelection
	next   atomic.Pointer[mcp.MethodHandler]
	warned sync.Once
}

// limitTools makes server list the selected tools and the three that reach the
// others. Selecting all leaves the server as it is.
func limitTools(server *mcp.Server, sel toolSelection) {
	if sel.all {
		return
	}
	g := &toolGate{sel: sel}
	server.AddTool(findToolsTool(), g.findTools)
	// The gate answers these two before the server is asked; the handlers are
	// what they need to be listed.
	unreachable := func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return toolFailure("the call did not pass the tool gate"), nil
	}
	server.AddTool(callToolTool(callReadToolName), unreachable)
	server.AddTool(callToolTool(callWriteToolName), unreachable)
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		n := next
		g.next.Store(&n)
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			return g.handle(ctx, next, method, req)
		}
	})
}

func (g *toolGate) handle(ctx context.Context, next mcp.MethodHandler, method string, req mcp.Request) (mcp.Result, error) {
	switch method {
	case "tools/list":
		res, err := next(ctx, method, req)
		if list, ok := res.(*mcp.ListToolsResult); ok && list != nil && err == nil {
			return g.listed(list), nil
		}
		return res, err
	case "tools/call":
		if call, ok := req.(*mcp.CallToolRequest); ok && call.Params != nil && isGateCall(call.Params.Name) {
			return g.call(ctx, next, call)
		}
	case "initialize", "server/discover":
		res, err := next(ctx, method, req)
		switch r := res.(type) {
		case *mcp.InitializeResult:
			if r != nil {
				r.Instructions = joinInstructions(r.Instructions)
			}
		case *mcp.DiscoverResult:
			if r != nil {
				r.Instructions = joinInstructions(r.Instructions)
			}
		}
		return res, err
	}
	return next(ctx, method, req)
}

const gateInstructions = "Only the everyday tools are listed. CortexDB has many more: SPARQL and RDF, ontologies, inference, workflows, execution records, imports, history, maintenance. " +
	"Search them with find_tools, then run one by name with call_read_tool, or call_write_tool if it changes anything. A tool named above that is not in your list is reached the same way."

func joinInstructions(own string) string {
	if strings.TrimSpace(own) == "" {
		return gateInstructions
	}
	return own + "\n\n" + gateInstructions
}

func isGateTool(name string) bool { return name == findToolsName || isGateCall(name) }
func isGateCall(name string) bool { return name == callReadToolName || name == callWriteToolName }

// listed is a page of the server's list with the unselected tools left out.
func (g *toolGate) listed(page *mcp.ListToolsResult) *mcp.ListToolsResult {
	out := *page
	out.Tools = make([]*mcp.Tool, 0, len(coreTools)+3)
	for _, t := range page.Tools {
		if isGateTool(t.Name) || g.sel.lists(t.Name) || (t.Name == "codex_activity" && codexHost()) {
			out.Tools = append(out.Tools, t)
		}
	}
	if page.NextCursor == "" {
		g.warned.Do(func() { g.warnUnknown(page.Tools) })
	}
	return &out
}

// warnUnknown says which of the names asked for are no tool. A misspelt one
// must not stop the server, and must not go unsaid either.
func (g *toolGate) warnUnknown(tools []*mcp.Tool) {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	for _, p := range g.sel.patterns {
		known := false
		for _, n := range names {
			if ok, _ := path.Match(p, n); ok {
				known = true
				break
			}
		}
		if !known {
			log.Printf("cortexdb: %s names no tool %q%s", toolsEnv, p, suggest(p, names))
		}
	}
}

// catalogue is every tool of the server except the gate's own, by name.
func (g *toolGate) catalogue(ctx context.Context, next mcp.MethodHandler, session *mcp.ServerSession) ([]*mcp.Tool, error) {
	if next == nil {
		if p := g.next.Load(); p != nil {
			next = *p
		}
	}
	if next == nil {
		return nil, fmt.Errorf("tool gate not initialized")
	}
	var out []*mcp.Tool
	cursor := ""
	for {
		res, err := next(ctx, "tools/list", &mcp.ListToolsRequest{Session: session, Params: &mcp.ListToolsParams{Cursor: cursor}})
		if err != nil {
			return nil, err
		}
		page, ok := res.(*mcp.ListToolsResult)
		if !ok || page == nil {
			return nil, fmt.Errorf("the tool list came back as %T", res)
		}
		for _, t := range page.Tools {
			if !isGateTool(t.Name) {
				out = append(out, t)
			}
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func callToolTool(name string) *mcp.Tool {
	def := cortexdb.ToolDefinition{Idempotent: true}
	what := "Run a CortexDB tool that is not in your list and only reads. Find its name and arguments with find_tools. A tool that changes anything is refused here: use call_write_tool."
	if name == callWriteToolName {
		def = cortexdb.ToolDefinition{Mutates: true, Destructive: true}
		what = "Run a CortexDB tool that is not in your list and changes the brain: saves, updates, deletes, imports, workflow steps. Find its name and arguments with find_tools; its effect is stated there."
	}
	return &mcp.Tool{
		Name:        name,
		Description: what,
		Annotations: def.MCPAnnotations(),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":      map[string]any{"type": "string", "description": "The tool's name, as find_tools gives it."},
				"arguments": map[string]any{"type": "object", "description": "The tool's own arguments, as its input_schema describes them."},
			},
			"required": []string{"name"},
		},
	}
}

// call runs the tool a call_read_tool or call_write_tool names. The call goes
// on under the tool's own name, so its arguments are checked, its key is
// authorized and its call is logged exactly as if it had been listed.
func (g *toolGate) call(ctx context.Context, next mcp.MethodHandler, req *mcp.CallToolRequest) (mcp.Result, error) {
	via := req.Params.Name
	var in struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
		return toolFailure(fmt.Sprintf("%s takes {\"name\": ..., \"arguments\": {...}}: %v", via, err)), nil
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return toolFailure(via + " needs the name of the tool to run; find_tools searches them"), nil
	}
	tools, err := g.catalogue(ctx, next, req.Session)
	if err != nil {
		return nil, err
	}
	var target *mcp.Tool
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
		if t.Name == in.Name {
			target = t
		}
	}
	if target == nil {
		return toolFailure(fmt.Sprintf("no tool %q%s; find_tools searches them", in.Name, suggest(in.Name, names))), nil
	}
	// A tool that does not say what it does to the brain, as an older shared
	// brain's do not, is not assumed to be harmless.
	if via == callReadToolName && effect(target) != "read-only" {
		return toolFailure(fmt.Sprintf("%s is not read-only (%s): run it with %s", in.Name, effect(target), callWriteToolName)), nil
	}
	args, ok := plainArguments(in.Arguments)
	if !ok {
		return toolFailure(via + ": arguments must be a JSON object"), nil
	}
	params := *req.Params
	params.Name = in.Name
	params.Arguments = args
	forwarded := *req
	forwarded.Params = &params
	return next(ctx, "tools/call", &forwarded)
}

// plainArguments is the arguments object of a wrapped call. Models often write
// a nested object as a string of JSON; that is read as the object it spells.
func plainArguments(raw json.RawMessage) (json.RawMessage, bool) {
	var text string
	if json.Unmarshal(raw, &text) == nil && json.Valid([]byte(text)) {
		raw = json.RawMessage(text)
	}
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return json.RawMessage("{}"), true
	}
	if s[0] != '{' {
		return nil, false
	}
	return raw, true
}

func toolFailure(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}

const (
	findToolsDefault = 5
	findToolsMax     = 20
)

func findToolsTool() *mcp.Tool {
	return &mcp.Tool{
		Name: findToolsName,
		Description: "Search every CortexDB tool, including the ones not in your list. Pass query, a few words for what you want to do, and get the best matches with their effect and input_schema; " +
			"or names, to get exactly those tools; or neither, for every tool's name and one line about it. Run what you find with call_read_tool or call_write_tool.",
		Annotations: cortexdb.ToolDefinition{Idempotent: true}.MCPAnnotations(),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "What you want to do, in English: \"shortest path between two entities\"."},
				"names": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Exact tool names to describe."},
				"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": findToolsMax, "description": fmt.Sprintf("Matches to return (default %d).", findToolsDefault)},
			},
		},
	}
}

// foundTool is one tool as find_tools describes it.
type foundTool struct {
	Name        string `json:"name"`
	Effect      string `json:"effect"`
	Description string `json:"description"`
	InputSchema any    `json:"input_schema,omitempty"`
}

func (g *toolGate) findTools(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in struct {
		Query string   `json:"query"`
		Names []string `json:"names"`
		Limit int      `json:"limit"`
	}
	if raw := req.Params.Arguments; len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return toolFailure(fmt.Sprintf("find_tools: %v", err)), nil
		}
	}
	tools, err := g.catalogue(ctx, nil, req.Session)
	if err != nil {
		return nil, err
	}
	out := struct {
		Tools   []foundTool `json:"tools"`
		Unknown []string    `json:"unknown,omitempty"`
		Total   int         `json:"total"`
	}{Tools: []foundTool{}, Total: len(tools)}
	describe := func(t *mcp.Tool) {
		out.Tools = append(out.Tools, foundTool{Name: t.Name, Effect: effect(t), Description: t.Description, InputSchema: t.InputSchema})
	}
	switch {
	case len(in.Names) > 0:
		byName := make(map[string]*mcp.Tool, len(tools))
		for _, t := range tools {
			byName[t.Name] = t
		}
		for _, n := range in.Names {
			if t := byName[strings.TrimSpace(n)]; t != nil {
				describe(t)
			} else {
				out.Unknown = append(out.Unknown, n)
			}
		}
	case strings.TrimSpace(in.Query) != "":
		limit := in.Limit
		if limit <= 0 {
			limit = findToolsDefault
		}
		for _, t := range rankTools(tools, in.Query, min(limit, findToolsMax)) {
			describe(t)
		}
	default:
		for _, t := range tools {
			out.Tools = append(out.Tools, foundTool{Name: t.Name, Effect: effect(t), Description: firstSentence(t.Description)})
		}
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(body)}}}, nil
}

// rankTools orders tools by how much of the query their name and description
// cover, a word counting for more the fewer tools use it, and three times as
// much in the name.
func rankTools(tools []*mcp.Tool, query string, limit int) []*mcp.Tool {
	words := toolWords(query)
	type doc struct{ name, text []string }
	docs := make([]doc, len(tools))
	uses := make([]int, len(words))
	for i, t := range tools {
		docs[i] = doc{name: toolWords(t.Name), text: toolWords(t.Description)}
		for w, word := range words {
			if inName(docs[i].name, word) || hasWord(docs[i].text, word) {
				uses[w]++
			}
		}
	}
	type scored struct {
		tool  *mcp.Tool
		score float64
	}
	var ranked []scored
	for i, t := range tools {
		score := 0.0
		for w, word := range words {
			rarity := math.Log(1 + float64(len(tools))/float64(1+uses[w]))
			switch {
			case inName(docs[i].name, word):
				score += 3 * rarity
			case hasWord(docs[i].text, word):
				score += rarity
			}
		}
		if score > 0 {
			ranked = append(ranked, scored{t, score})
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })
	out := make([]*mcp.Tool, 0, limit)
	for _, r := range ranked {
		if len(out) == limit {
			break
		}
		out = append(out, r.tool)
	}
	return out
}

func toolWords(s string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len(w) > 1 && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}

// inName is hasWord for the parts of a tool's name, where words are also run
// together: "import" finds importflow_run. In a description the same rule would
// have it find "importance".
func inName(parts []string, word string) bool {
	for _, p := range parts {
		if len(word) >= 4 && strings.HasPrefix(p, word) {
			return true
		}
	}
	return hasWord(parts, word)
}

// hasWord reports whether words holds word or a form of it: "paths" finds
// "path", "erase" finds "erases".
func hasWord(words []string, word string) bool {
	for _, w := range words {
		short, long := w, word
		if len(short) > len(long) {
			short, long = long, short
		}
		if short == long || (len(short) >= 4 && len(long)-len(short) <= 3 && strings.HasPrefix(long, short)) {
			return true
		}
	}
	return false
}
