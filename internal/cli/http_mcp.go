package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/graphflow"
	"github.com/liliang-cn/cortexdb/v2/pkg/importflow"
	rpcv1 "github.com/liliang-cn/cortexdb/v2/pkg/rpc/v1"
)

const (
	envMCPHTTPAddr         = "CORTEXDB_MCP_HTTP_ADDR"
	envMCPPublicURL        = "CORTEXDB_MCP_PUBLIC_URL"
	envMCPToken            = "CORTEXDB_MCP_TOKEN"
	envOAuthClientID       = "CORTEXDB_OAUTH_CLIENT_ID"
	envOAuthClientSecret   = "CORTEXDB_OAUTH_CLIENT_SECRET"
	envOAuthRedirectURIs   = "CORTEXDB_OAUTH_REDIRECT_URIS"
	envOAuthAllowDCR       = "CORTEXDB_OAUTH_ALLOW_DCR"
	envMCPStateDir         = "CORTEXDB_MCP_STATE_DIR"
	envMCPAllowNoAuth      = "CORTEXDB_ALLOW_NO_AUTH"
	mcpHTTPMaxRequestBytes = 4 << 20 // 4 MiB
)

type httpMCPConfig struct {
	ListenAddr        string
	PublicURL         string
	Token             string
	OAuthClientID     string
	OAuthClientSecret string
	OAuthRedirectURIs []string
	AllowDCR          bool
	AllowStaticToken  bool
	StateDir          string
	AllowNoAuth       bool
	Tools             toolSelection
}

func parseServeHTTPConfig(args []string) (httpMCPConfig, bool, error) {
	cfg := httpMCPConfig{
		ListenAddr:        strings.TrimSpace(os.Getenv(envMCPHTTPAddr)),
		PublicURL:         strings.TrimSpace(os.Getenv(envMCPPublicURL)),
		Token:             strings.TrimSpace(os.Getenv(envMCPToken)),
		OAuthClientID:     strings.TrimSpace(os.Getenv(envOAuthClientID)),
		OAuthClientSecret: strings.TrimSpace(os.Getenv(envOAuthClientSecret)),
		OAuthRedirectURIs: splitCSV(os.Getenv(envOAuthRedirectURIs)),
		AllowDCR:          os.Getenv(envOAuthAllowDCR) == "1",
		AllowStaticToken:  true,
		StateDir:          strings.TrimSpace(os.Getenv(envMCPStateDir)),
		AllowNoAuth:       os.Getenv(envMCPAllowNoAuth) == "1",
	}

	dcrFlagSet := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--tools":
			if i+1 < len(args) {
				i++
				_ = os.Setenv(toolsEnv, args[i])
			}
		case "--http":
			if i+1 < len(args) {
				i++
				cfg.ListenAddr = strings.TrimSpace(args[i])
			}
		case "--public-url":
			if i+1 < len(args) {
				i++
				cfg.PublicURL = strings.TrimSpace(args[i])
			}
		case "--token-file":
			if i+1 < len(args) {
				i++
				v, err := readSecretFile(args[i])
				if err != nil {
					return cfg, false, fmt.Errorf("--token-file: %w", err)
				}
				cfg.Token = v
			}
		case "--oauth-client-id":
			if i+1 < len(args) {
				i++
				cfg.OAuthClientID = strings.TrimSpace(args[i])
			}
		case "--oauth-client-secret-file":
			if i+1 < len(args) {
				i++
				v, err := readSecretFile(args[i])
				if err != nil {
					return cfg, false, fmt.Errorf("--oauth-client-secret-file: %w", err)
				}
				cfg.OAuthClientSecret = v
			}
		case "--oauth-redirect-uris":
			if i+1 < len(args) {
				i++
				cfg.OAuthRedirectURIs = splitCSV(args[i])
			}
		case "--allow-dcr":
			cfg.AllowDCR = true
			dcrFlagSet = true
		case "--oauth-only":
			cfg.AllowStaticToken = false
		case "--state-dir":
			if i+1 < len(args) {
				i++
				cfg.StateDir = strings.TrimSpace(args[i])
			}
		case "--allow-no-auth":
			cfg.AllowNoAuth = true
		}
	}

	if cfg.ListenAddr == "" {
		return cfg, false, nil
	}
	// If no pre-registered OAuth client is configured, enable DCR so OAuth
	// clients can still complete discovery; when a pre-registered client IS
	// configured, keep DCR off by default unless explicitly requested.
	if cfg.Token != "" && cfg.OAuthClientID == "" && !dcrFlagSet && os.Getenv(envOAuthAllowDCR) == "" {
		cfg.AllowDCR = true
	}
	tools, err := parseToolSelection(os.Getenv(toolsEnv))
	if err != nil {
		return cfg, true, err
	}
	cfg.Tools = tools
	return cfg, true, nil
}

func readSecretFile(p string) (string, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", fmt.Errorf("%s is empty", p)
	}
	return v, nil
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func checkMCPHTTPExposure(cfg httpMCPConfig) error {
	if cfg.Token != "" || cfg.AllowNoAuth {
		return nil
	}
	if isLoopbackListenAddr(cfg.ListenAddr) {
		return nil
	}
	return fmt.Errorf("%s is reachable from other machines and no access token is set: "+
		"pass --token-file (%s), listen on 127.0.0.1, or pass --allow-no-auth (%s=1)",
		cfg.ListenAddr, envMCPToken, envMCPAllowNoAuth)
}

func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// buildHTTPMCPHandler mounts the Streamable HTTP MCP server at /mcp, OAuth 2.1
// discovery & authorization endpoints when Token is set, and /healthz.
func buildHTTPMCPHandler(server *mcp.Server, cfg httpMCPConfig) (http.Handler, error) {
	if err := checkMCPHTTPExposure(cfg); err != nil {
		return nil, err
	}

	var mcpHandler http.Handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
		// Replaced by hostAllowlistMiddleware below, which enforces an exact
		// public Host allowlist while working behind reverse proxies on loopback.
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        mcpHTTPMaxRequestBytes,
	})

	mux := http.NewServeMux()
	if cfg.Token != "" {
		publicURL := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
		if publicURL == "" {
			publicURL = "http://" + cfg.ListenAddr
		}
		oa, err := newOAuthServer(oauthConfig{
			PublicURL:        publicURL,
			MasterToken:      cfg.Token,
			ClientID:         cfg.OAuthClientID,
			ClientSecret:     cfg.OAuthClientSecret,
			RedirectPatterns: cfg.OAuthRedirectURIs,
			AllowDCR:         cfg.AllowDCR,
			AllowStaticToken: cfg.AllowStaticToken,
			StateDir:         cfg.StateDir,
		})
		if err != nil {
			return nil, err
		}
		oa.register(mux)
		mcpHandler = auth.RequireBearerToken(oa.verifyBearer, &auth.RequireBearerTokenOptions{
			ResourceMetadataURL: oa.resourceMetadataURL(),
			Scopes:              []string{oauthScope},
			ClockSkew:           30 * time.Second,
		})(mcpHandler)
	}

	mux.Handle("/mcp", mcpHandler)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})

	return requestLogMiddleware(hostAllowlistMiddleware(cfg.ListenAddr, cfg.PublicURL, mux)), nil
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// requestLogMiddleware logs method, path (never query parameters or auth
// headers), and status code for diagnosing remote MCP/OAuth handshakes safely.
func requestLogMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Printf("cortexdb mcp http: %s %s -> %d (host=%s)", r.Method, r.URL.Path, rec.status, r.Host)
	})
}

// hostAllowlistMiddleware blocks DNS-rebinding requests whose Host header does
// not match the configured public URL or listen address.
func hostAllowlistMiddleware(listenAddr, publicURL string, next http.Handler) http.Handler {
	allowed := map[string]struct{}{}
	addHost := func(h string) {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			return
		}
		allowed[h] = struct{}{}
		if hostOnly, _, err := net.SplitHostPort(h); err == nil && hostOnly != "" {
			allowed[hostOnly] = struct{}{}
		}
	}
	if publicURL != "" {
		if u, err := url.Parse(publicURL); err == nil && u.Host != "" {
			addHost(u.Host)
		}
	} else {
		addHost(listenAddr)
		addHost("localhost")
		addHost("127.0.0.1")
		addHost("::1")
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqHost := strings.ToLower(strings.TrimSpace(r.Host))
		hostOnly := reqHost
		if h, _, err := net.SplitHostPort(reqHost); err == nil {
			hostOnly = h
		}
		// Local probes against /healthz are always allowed from loopback.
		if r.URL.Path == "/healthz" && isLoopbackHost(hostOnly) {
			next.ServeHTTP(w, r)
			return
		}
		if _, ok := allowed[reqHost]; ok {
			next.ServeHTTP(w, r)
			return
		}
		if _, ok := allowed[hostOnly]; ok {
			next.ServeHTTP(w, r)
			return
		}
		http.Error(w, "Forbidden: invalid Host header", http.StatusForbidden)
	})
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// serveHTTP runs Streamable HTTP MCP (with optional built-in OAuth 2.1) backed
// by either a remote cortexdb-grpc server or a local database.
//
// Security boundary: unlike stdio mode, HTTP mode NEVER registers local
// filesystem or server-spawning tools (render_graph_html, serve_graph_3d,
// codex_activity, import_agent_memory, importflow local file access).
func serveHTTP(cfg httpMCPConfig) int {
	if err := checkMCPHTTPExposure(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "cortexdb: %v\n", err)
		return exitUsage
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var (
		server  *mcp.Server
		cleanup func()
	)

	if remote := strings.TrimSpace(os.Getenv("CORTEXDB_REMOTE")); remote != "" {
		conn, err := dialCortexDB(remote, os.Getenv("CORTEXDB_GRPC_TOKEN"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "cortexdb: %v\n", err)
			return exitFail
		}
		brain := linkBrain(rpcv1.NewToolsServiceClient(conn), remote, os.Getenv("CORTEXDB_GRPC_TOKEN"))
		srv, err := newRemoteMCPServerWithOptions(ctx, brain, remote, false)
		if err != nil {
			_ = conn.Close()
			fmt.Fprintf(os.Stderr, "cortexdb: %v\n", err)
			return exitFail
		}
		limitTools(srv, cfg.Tools)
		go brain.follow(ctx, srv)
		server = srv
		cleanup = func() { _ = conn.Close() }
	} else {
		dbPath := localDBPath()
		db, err := openBrainDB(dbPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cortexdb: open cortexdb: %v\n", err)
			return exitFail
		}
		srv := newLocalHTTPMCPServer(db)
		limitTools(srv, cfg.Tools)
		server = srv
		cleanup = func() {
			if closeErr := db.Close(); closeErr != nil {
				log.Printf("close cortexdb: %v", closeErr)
			}
		}
	}
	defer cleanup()

	handler, err := buildHTTPMCPHandler(server, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cortexdb: %v\n", err)
		return exitUsage
	}

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	lis, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cortexdb: listen %s: %v\n", cfg.ListenAddr, err)
		return exitFail
	}

	authMode := "none"
	if cfg.Token != "" {
		if cfg.OAuthClientID != "" && !cfg.AllowDCR {
			authMode = "oauth2.1 (pre-registered client)"
		} else if cfg.OAuthClientID != "" {
			authMode = "oauth2.1 (pre-registered + dcr)"
		} else {
			authMode = "oauth2.1 (dcr)"
		}
	}
	log.Printf("cortexdb mcp http listening on %s (endpoint=/mcp, auth=%s)", lis.Addr(), authMode)

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(lis)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return exitOK
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "cortexdb: http serve: %v\n", err)
			return exitFail
		}
		return exitOK
	}
}

// newLocalHTTPMCPServer exposes only database-scoped MCP tools over HTTP —
// never local filesystem tools or port-opening tools.
func newLocalHTTPMCPServer(db *cortexdb.DB) *mcp.Server {
	server := db.NewMCPServer(cortexdb.MCPServerOptions{})
	llm := newOrganizeLLM()
	graphflow.AddGlobalSearchMCPTools(server, db, llm)
	importflow.AddMCPTools(server, importflow.NewToolbox(importflow.New(db, importflow.WithLLM(llm))))
	return server
}
