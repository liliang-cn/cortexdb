package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	cortexdbroot "github.com/liliang-cn/cortexdb/v2"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/observability"
	"github.com/liliang-cn/cortexdb/v2/pkg/rpc"
	rpcv1 "github.com/liliang-cn/cortexdb/v2/pkg/rpc/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/metadata"
)

// Shared-brain client mode.
//
// By default this binary opens a LOCAL SQLite file, which several processes on
// one machine can share safely (WAL). That does not extend across machines: a
// SQLite file on a network mount is a corruption hazard, not a shared brain.
//
// So for a brain shared by Claude Code, Codex, a Lima VM and an OpenClaw VM,
// exactly one host runs `cortexdb-grpc` over the real file, and every agent
// elsewhere runs this binary in REMOTE mode: it speaks MCP on stdio to its
// agent and forwards every tool call to that one server over gRPC.
//
//	CORTEXDB_REMOTE      host:port of cortexdb-grpc (enables remote mode)
//	CORTEXDB_GRPC_TOKEN  bearer token, must match the server's
//
// The tool surface is discovered at startup via ToolsService.ListTools and
// proxied generically through CallTool, so every current and future CortexDB
// tool is available remotely without per-tool code here.

// remoteDialTimeout bounds the initial connect + tool discovery.
const remoteDialTimeout = 15 * time.Second

// runRemoteMCPStdio serves MCP on stdio, backed by a remote CortexDB.
func runRemoteMCPStdio(ctx context.Context, addr, token string, tools toolSelection) error {
	conn, err := dialCortexDB(addr, token)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	brain := linkBrain(rpcv1.NewToolsServiceClient(conn), addr, token)
	server, err := newRemoteMCPServer(ctx, brain, addr)
	if err != nil {
		return err
	}
	stampFileVersions(server)
	limitTools(server, tools)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go brain.follow(ctx, server)
	return server.Run(ctx, &mcp.StdioTransport{})
}

// newRemoteMCPServer is the MCP server of remote mode: every tool the brain
// lists, forwarded to it, and the few that are handled on this machine.
func newRemoteMCPServer(ctx context.Context, client rpcv1.ToolsServiceClient, addr string) (*mcp.Server, error) {
	return newRemoteMCPServerWithOptions(ctx, client, addr, true)
}

func newRemoteMCPServerWithOptions(ctx context.Context, client rpcv1.ToolsServiceClient, addr string, includeLocalTools bool) (*mcp.Server, error) {
	discoverCtx, cancel := context.WithTimeout(ctx, remoteDialTimeout)
	defer cancel()
	list, err := client.ListTools(discoverCtx, &rpcv1.ListToolsRequest{})
	if err != nil {
		return nil, fmt.Errorf("discover tools from %s: %w (is cortexdb-grpc running and is CORTEXDB_GRPC_TOKEN correct?)", addr, err)
	}
	if len(list.GetTools()) == 0 {
		return nil, fmt.Errorf("remote %s exposed no tools", addr)
	}

	server := mcp.NewServer(&mcp.Implementation{
		Name:    "cortexdb-graphrag",
		Title:   "CortexDB GraphRAG (shared brain)",
		Version: cortexdbroot.Version,
	}, &mcp.ServerOptions{
		Instructions: remoteMCPInstructions,
	})
	// The id each call is given here goes to the brain with the call
	// (rpc.CallInterceptor), so the brain's trace record and the id this
	// returns in _meta are the same. So does the flow: the call joins the
	// traceparent in the request's params._meta as a span of this bridge,
	// and the brain's span is a child of it.
	server.AddReceivingMiddleware(cortexdb.MCPCallMiddleware(cortexdb.LocalClientInfo()))

	// The brain's catalogue holds the facade's toolbox and what the server
	// offers beside it — importflow's tools (cortexdb-grpc's import_tools.go)
	// — so those are forwarded like any other, and their source text travels
	// inline: the brain opens no path for a caller.
	for _, def := range list.GetTools() {
		addRemoteTool(server, client, def)
	}
	if includeLocalTools {
		addLocalTools(server, client, addr)
	}
	return server, nil
}

// addLocalTools registers the tools of remote mode that run on this machine.
func addLocalTools(server *mcp.Server, client rpcv1.ToolsServiceClient, addr string) {
	// Registered after the proxied ones and handled here rather than forwarded:
	// the caller wants the rendered file on its own filesystem. See
	// graph_html_tool.go.
	addRenderGraphHTMLTool(server)
	addServeGraph3DTool(server)
	addCodexActivityTool(server)
	addSideGraphTools(server, sideGraphs_)
	// Also handled here: the files it imports are on this machine, not the
	// brain's. See import_agent.go.
	addImportAgentMemoryTool(server, remoteBrain{client}, addr)
}

// addRemoteTool registers one discovered remote tool, forwarding calls over
// gRPC. The server's own JSON schema is passed through unchanged so the agent
// sees exactly the same tool contract as in local mode.
func addRemoteTool(server *mcp.Server, client rpcv1.ToolsServiceClient, def *rpcv1.ToolDefinition) {
	name := def.GetName()
	tool := &mcp.Tool{
		Name:        name,
		Description: def.GetDescription(),
	}
	// A server older than the field says nothing of the tool's effects, and
	// the tool is served without annotations, as before (#255).
	if def.Mutates != nil {
		tool.Annotations = cortexdb.ToolDefinition{Mutates: def.GetMutates(), Idempotent: def.GetIdempotent(), Destructive: def.GetDestructive()}.MCPAnnotations()
	}
	if schema := strings.TrimSpace(def.GetInputSchemaJson()); schema != "" {
		var parsed any
		if err := json.Unmarshal([]byte(schema), &parsed); err == nil {
			tool.InputSchema = parsed
		}
	}

	server.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := "{}"
		if raw := req.Params.Arguments; len(raw) > 0 {
			args = string(raw)
		}
		resp, err := client.CallTool(ctx, &rpcv1.CallToolRequest{Name: name, ArgsJson: args})
		if err != nil {
			log.Printf("cortexdb remote: %s failed, request_id=%s trace_id=%s span_id=%s: %v", name, observability.RequestID(ctx), observability.TraceID(ctx), observability.SpanID(ctx), err)
			return nil, fmt.Errorf("remote tool %s: %w", name, err)
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: resp.GetResultJson()}},
		}, nil
	})
}

// dialCortexDB opens a gRPC connection, attaching the bearer token to every
// call when one is configured.
//
// host:port is plaintext, for loopback, the LAN or a tailnet, where the token
// is the access control; https://host is TLS, for a brain published behind a
// TLS-terminating proxy (rpc.Endpoint).
func dialCortexDB(addr, token string) (*grpc.ClientConn, error) {
	target, creds, err := rpc.Endpoint(addr)
	if err != nil {
		return nil, err
	}
	opts := append(rpc.DialOptions(), grpc.WithTransportCredentials(creds),
		// Up to two minutes between tries by default, all of which would fail
		// after the brain is back.
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoff.Config{BaseDelay: time.Second, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 10 * time.Second}, MinConnectTimeout: 5 * time.Second}))
	if token != "" {
		opts = append(opts, grpc.WithUnaryInterceptor(bearerInterceptor(token)))
	}
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("connect to cortexdb at %s: %w", addr, err)
	}
	return conn, nil
}

// bearerInterceptor attaches `authorization: Bearer <token>` to every call,
// matching the server's authInterceptor.
func bearerInterceptor(token string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

const remoteMCPInstructions = "This CortexDB is a SHARED BRAIN: the same memory and knowledge graph is used by every agent and machine connected to it, so what you save here is visible to the others, and what you recall may have been written by them. " +
	"Prefer the high-level knowledge_memory_* tools for unified recall across episodic memory, durable knowledge, and graph expansion. Use knowledge_* and memory_* for direct control of those stores. " +
	"For search, send a structured plan with query, keywords, alternate_queries, entity_names, and retrieval_mode; expand the goal into many keywords, aliases, synonyms and multilingual variants first. " +
	"Supply entity_names when known so graph expansion can recover results even if lexical seeds are sparse."
