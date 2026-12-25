// Command cortexdb-grpc serves the pkg/cortexdb facade over gRPC.
//
// Configuration (flags override env; .env is loaded when present):
//
//	CORTEXDB_PATH        SQLite file path (default ~/.cortexdb/cortexdb.db)
//	CORTEXDB_GRPC_ADDR   listen address (default 127.0.0.1:47821)
//	CORTEXDB_GRPC_TOKEN  bearer token; empty disables auth
//	OPENAI_BASE_URL      OpenAI-compatible base URL enabling embeddings
//	OPENAI_API_KEY       API key for the embeddings endpoint
//	CORTEXDB_EMBED_MODEL embedding model name (default text-embedding-3-small)
//	CORTEXDB_EMBED_DIM   embedding dimension (default 1536)
//	CORTEXDB_KEY_FILE    JSON file of scoped API keys (replaces the single token)
//	CORTEXDB_BACKUP_DIR  where AdminService.Backup may write
//	CORTEXDB_TLS_CERT    PEM certificate; with CORTEXDB_TLS_KEY, serve TLS
//	CORTEXDB_TLS_KEY     PEM private key for CORTEXDB_TLS_CERT
//	CORTEXDB_ALLOW_NO_AUTH 1 lets a server with no token or keys listen past loopback
//	CORTEXDB_HTTP_ADDR   also serve REST + /metrics + /healthz + /debug/vars here
//	                     (/metrics includes brain_stats: process memory, store size, rows)
//	CORTEXDB_EMBED_PROBE_SECONDS  probe the embedder this often (default 60, 0 off)
//	CORTEXDB_CONFLICT_SCAN_SECONDS run incremental memory conflict scans this often (default 0, off)
//	CORTEXDB_RECALL_LOG  1 keeps a log of recalls (queries included; off by default)
//	CORTEXDB_LOG_FORMAT  text (logfmt, default) or json
//	CORTEXDB_LOG_LEVEL   debug, info (default), warn or error
//
// `cortexdb-grpc -health` probes a server already running at -addr instead of
// starting one, so the same binary is its own liveness check. See deploy/ for
// systemd units and container images that use it.
//
// `cortexdb-grpc -version` prints the version of the binary itself and exits,
// touching no database, no .env and no network. -health reports the version of
// a server that is already running; this reports the version of the file on
// disk, which is the question you have after copying a new binary into place
// and before restarting anything. Without it the only way to tell two builds
// apart was to compare their checksums against a build you still had.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/httpapi"
	"github.com/liliang-cn/cortexdb/v2/pkg/localembed"
	"github.com/liliang-cn/cortexdb/v2/pkg/media"
	"github.com/liliang-cn/cortexdb/v2/pkg/observability"
	"github.com/liliang-cn/cortexdb/v2/pkg/rpcserver"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	// Answered before .env is read and before any path is resolved: the whole
	// point of asking a binary its version is that it works on a machine where
	// nothing else is set up yet.
	if versionRequested(os.Args[1:]) {
		fmt.Println(versionLine)
		return
	}
	_ = godotenv.Load()
	observability.SetupLogsFromEnv()

	var (
		dbPath = flag.String("db", envOr("CORTEXDB_PATH", cortexdb.DefaultDBPath()), "SQLite database path")
		_      = flag.Bool("version", false, "print the version of this binary and exit")
		addr   = flag.String("addr", envOr("CORTEXDB_GRPC_ADDR", "127.0.0.1:47821"), "listen address")
		token  = flag.String("token", "", "bearer token; defaults to $CORTEXDB_GRPC_TOKEN, and -token \"\" disables auth")
		health = flag.Bool("health", false, "probe a server already running at -addr, print its status and exit")
		keys   = flag.String("keys", envOr("CORTEXDB_KEY_FILE", ""), "JSON file of scoped API keys; when set it is the whole policy and -token is ignored")
		backup = flag.String("backup-dir", envOr("CORTEXDB_BACKUP_DIR", ""), "directory AdminService.Backup may write into (default: the directory holding the database)")
		httpAd = flag.String("http-addr", envOr("CORTEXDB_HTTP_ADDR", ""), "also serve REST + /metrics + /debug/vars here; empty disables it")

		tlsCert = flag.String("tls-cert", envOr("CORTEXDB_TLS_CERT", ""), "PEM certificate; with -tls-key, serve gRPC and HTTP over TLS")
		tlsKey  = flag.String("tls-key", envOr("CORTEXDB_TLS_KEY", ""), "PEM private key for -tls-cert")
		noAuth  = flag.Bool("allow-no-auth", os.Getenv(envAllowNoAuth) == "1", "listen past loopback with no token or keys (anyone who can connect has full access)")
	)
	flag.Parse()
	// The token is read from the environment after parsing, not given to the
	// flag as its default: flag prints defaults in -h, and a help screen is
	// no place for a credential.
	if !flagGiven("token") {
		*token = os.Getenv("CORTEXDB_GRPC_TOKEN")
	}

	// The probe opens no database: it is meant to run beside a live server as a
	// container HEALTHCHECK or a systemd health command, where a second process
	// touching the same SQLite file would be the wrong thing to do.
	if *health {
		line, err := probeHealth(context.Background(), *addr, *token, *tlsCert)
		if err != nil {
			log.Fatalf("unhealthy: %v", err)
		}
		log.Print(line)
		return
	}

	// Before the database is opened: a server that will not be started has no
	// business touching it.
	tlsConfig, err := loadTLS(*tlsCert, *tlsKey)
	if err != nil {
		log.Fatal(err)
	}
	for _, listen := range []string{*addr, *httpAd} {
		if listen == "" {
			continue
		}
		if err := checkExposure(listen, *token, *keys, *noAuth); err != nil {
			log.Fatal(err)
		}
	}

	// Metrics wrap authorization rather than sitting inside it, so a denied
	// call is counted too — on a server whose point is scoped keys, denials
	// are the signal an operator most needs.
	metrics := observability.NewRegistry()
	if err := metrics.PublishExpvar("cortexdb"); err != nil {
		log.Fatalf("publish expvar: %v", err)
	}

	var opts []cortexdb.Option
	if baseURL := os.Getenv("OPENAI_BASE_URL"); baseURL != "" {
		model := envOr("CORTEXDB_EMBED_MODEL", "text-embedding-3-small")
		dim, err := strconv.Atoi(envOr("CORTEXDB_EMBED_DIM", "1536"))
		if err != nil {
			log.Fatalf("invalid CORTEXDB_EMBED_DIM: %v", err)
		}
		opts = append(opts, cortexdb.WithEmbedder(newMeteredEmbedder(newOpenAIEmbedder(baseURL, os.Getenv("OPENAI_API_KEY"), model, dim), metrics)))
		log.Printf("embedder: %s (dim=%d) via %s", model, dim, baseURL)
	} else {
		log.Printf("embedder: none (lexical mode)")
	}
	// `cortexdb model use` on this database names the model for every program
	// that opens it.
	opts = append(opts, cortexdb.WithEmbedderResolver(func(name string) (cortexdb.Embedder, error) {
		log.Printf("embedder: %s, the model this database names for itself", name)
		m, err := localembed.FromURL(name)
		if err != nil {
			return nil, err
		}
		e, err := m.Open()
		if err != nil {
			return nil, err
		}
		return newMeteredEmbedder(e, metrics), nil
	}))
	// Model-specific: the default is calibrated on embeddinggemma.
	if v := os.Getenv("CORTEXDB_MEMORY_SEMANTIC_FLOOR"); v != "" {
		floor, err := strconv.ParseFloat(v, 64)
		if err != nil || floor <= 0 || floor >= 1 {
			log.Fatalf("invalid CORTEXDB_MEMORY_SEMANTIC_FLOOR %q: want a cosine between 0 and 1", v)
		}
		opts = append(opts, cortexdb.WithMemorySemanticFloor(floor))
		log.Printf("memory semantic floor: %.3f", floor)
	}
	opts, err = appendReviewGate(opts)
	if err != nil {
		log.Fatal(err)
	}
	floors, err := cortexdb.RelevanceFloorOptionsFromEnv()
	if err != nil {
		log.Fatalf("%v", err)
	}
	opts = append(opts, floors...)
	recallLog, err := cortexdb.RecallLogOptionsFromEnv()
	if err != nil {
		log.Fatalf("%v", err)
	}
	if len(recallLog) > 0 {
		log.Printf("recall log: on (CORTEXDB_RECALL_LOG); queries are stored for CORTEXDB_RECALL_LOG_DAYS")
	}
	opts = append(opts, recallLog...)
	derivers, err := media.OptionsFromEnv()
	if err != nil {
		log.Fatalf("%v", err)
	}
	if len(derivers) > 0 {
		log.Printf("ingest_media: %d deriver option(s) from CORTEXDB_MEDIA_*", len(derivers))
	}
	opts = append(opts, derivers...)

	db, err := openStore(*dbPath, opts...)
	if err != nil {
		log.Fatalf("open cortexdb: %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			log.Printf("close cortexdb: %v", err)
		}
	}()
	registerBrainMetrics(metrics, db)
	if judge, desc := newEnvConflictJudge(); judge != nil {
		db.SetMemoryConflictJudge(judge)
		log.Printf("conflict judge: %s", desc)
	}

	lis, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("listen %s: %v", *addr, err)
	}
	var serverOpts []grpc.ServerOption
	if tlsConfig != nil {
		serverOpts = append(serverOpts, grpc.Creds(credentials.NewTLS(tlsConfig)))
	}
	srv, err := rpcserver.NewWithPolicy(db, rpcserver.Options{
		ServerOptions: serverOpts,
		Token:         *token,
		KeyFile:       *keys,
		DBPath:        *dbPath,
		BackupDir:     *backup,
		// importflow's and graphflow's global-search tools live above the
		// facade, so the toolbox cannot list them; they are served beside it.
		// See import_tools.go and global_search_tools.go.
		ExtraTools: append(importTools(db), globalSearchTools(db)...),
		Interceptors: []grpc.UnaryServerInterceptor{
			rpcserver.MetricsInterceptor(metrics),
			// Inside the metrics, so its stages belong to the call it logs.
			rpcserver.RequestLogInterceptor(rpcserver.TraceOptionsFromEnv()),
		},
	})
	if err != nil {
		// A policy that will not load must stop the process here. Starting
		// anyway would either serve nothing (confusing) or serve everything
		// (worse).
		log.Fatalf("api key policy: %v", err)
	}

	if *httpAd != "" {
		startHTTP(*httpAd, tlsConfig, db, metrics, *token, *keys, *dbPath)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if db.HasEmbedder() {
		if every := envSeconds("CORTEXDB_EMBED_PROBE_SECONDS", 60); every > 0 {
			go probeEmbedderEvery(ctx, db, metrics, every, 10*time.Second)
		}
	}
	if every := envSeconds("CORTEXDB_CONFLICT_SCAN_SECONDS", 0); every > 0 {
		log.Printf("conflict scan schedule: every %s", every)
		go scanConflictsEvery(ctx, db, every, 2*time.Minute, log.Printf)
	}
	go func() {
		<-ctx.Done()
		srv.GracefulStop()
	}()

	// Say which policy is actually in force. "bearer token" printed while a
	// key file was doing the work would be a log that lies about the security
	// posture, which is the one thing a startup line must not do.
	authState := "disabled"
	switch {
	case *keys != "":
		authState = "scoped keys (" + *keys + ")"
	case *token != "":
		authState = "bearer token"
	}
	log.Printf("cortexdb-grpc listening on %s (db=%s, auth=%s)", lis.Addr(), *dbPath, authState)
	if err := srv.Serve(lis); err != nil {
		log.Fatalf("serve: %v", err)
	}
}

// startHTTP serves the REST API, the metrics endpoint and expvar on one
// listener.
//
// It used to refuse to start alongside a key file, because pkg/httpapi knew
// only a single bearer token and serving it beside a confined gRPC port would
// have handed out unscoped — or with no token set, unauthenticated — exactly
// what the other port confines. httpapi now reads the same policy, so the two
// doors take the same key and the refusal is gone. Both ports are handed the
// identical Options, which is the property worth keeping: a deployment must not
// be securable to two different degrees depending on which one you knock on.
func startHTTP(addr string, tlsConfig *tls.Config, db *cortexdb.DB, metrics *observability.Registry, token, keyFile, dbPath string) {
	mux, err := httpMux(db, metrics, httpapi.Options{Token: token, KeyFile: keyFile, DBPath: dbPath})
	if err != nil {
		log.Fatalf("http api key policy: %v", err)
	}
	server := newHTTPServer(addr, mux, tlsConfig.Clone())
	go func() {
		log.Printf("http listening on %s (REST /v1, metrics /metrics, health /healthz, expvar /debug/vars)", addr)
		serve := server.ListenAndServe
		if tlsConfig != nil {
			serve = func() error { return server.ListenAndServeTLS("", "") }
		}
		if err := serve(); err != nil {
			log.Fatalf("http serve: %v", err)
		}
	}()
}

// httpMux is the REST listener's routes. /healthz alone answers without a
// key, for the probes that hold none.
func httpMux(db *cortexdb.DB, metrics *observability.Registry, opts httpapi.Options) (*http.ServeMux, error) {
	api, err := httpapi.NewWithPolicy(db, opts)
	if err != nil {
		return nil, err
	}
	// Group operator endpoints behind one GuardOperator so -keys creates a
	// single KeySource for them instead of one per route.
	opMux := http.NewServeMux()
	opMux.Handle("/metrics", metrics.Handler())
	opMux.Handle("/debug/vars", expvarHandler())
	operator, err := httpapi.GuardOperator(opts, opMux)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/v1/", api)
	mux.Handle("/metrics", operator)
	mux.Handle("/debug/vars", operator)
	mux.Handle("/healthz", healthHandler(db, opts.DBPath))
	return mux, nil
}

// envSeconds reads a whole number of seconds; 0 turns the thing off.
func envSeconds(key string, fallback int) time.Duration {
	n, err := strconv.Atoi(envOr(key, strconv.Itoa(fallback)))
	if err != nil || n < 0 {
		log.Fatalf("invalid %s: want a whole number of seconds", key)
	}
	return time.Duration(n) * time.Second
}

// flagGiven reports whether a flag was set on the command line.
func flagGiven(name string) bool {
	given := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			given = true
		}
	})
	return given
}
