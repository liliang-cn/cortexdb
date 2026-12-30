package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	cortexdbroot "github.com/liliang-cn/cortexdb/v2"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/localembed"
	rpcv1 "github.com/liliang-cn/cortexdb/v2/pkg/rpc/v1"
)

type doctorReport struct {
	Version         string `json:"version"`
	Mode            string `json:"mode"`
	Database        string `json:"database,omitempty"`
	Remote          string `json:"remote,omitempty"`
	TokenConfigured bool   `json:"token_configured"`
	AutoRecall      string `json:"auto_recall"`
	Capture         string `json:"capture"`
	// Search says what the brain is searched with: words, the environment's
	// embedder, or a model of its own.
	Search   string `json:"search,omitempty"`
	Status   string `json:"status"`
	Tools    int    `json:"tools,omitempty"`
	SelfTest string `json:"self_test,omitempty"`
	// Waiting and Refused count the saves made while a shared brain was away:
	// see `cortexdb outbox list`.
	Waiting int    `json:"waiting_saves,omitempty"`
	Refused int    `json:"refused_saves,omitempty"`
	Note    string `json:"note,omitempty"`
	Error   string `json:"error,omitempty"`
}

// localCheckTimeout bounds the integrity check, which reads every page: at
// the ~90 MB/s measured on a cluster node, the network timeout this used to
// share (15s) reported any healthy brain over about 1.3 GB as failed.
const localCheckTimeout = 10 * time.Minute

// sqliteReadonlyDirectory is SQLITE_READONLY_DIRECTORY: a WAL database whose
// directory cannot be written, with no -shm file for a reader to attach to.
const sqliteReadonlyDirectory = 1544

// runDoctor prints JSON to --format json and to `cortexdb-mcp-stdio --doctor`,
// whose output scripts read.
func runDoctor(inv *invocation, args []string) error {
	selfTest := false
	for _, arg := range args {
		if arg != "--self-test" {
			return fmt.Errorf("unknown doctor option %q", arg)
		}
		selfTest = true
	}
	report, err := inspectBrain(context.Background())
	if selfTest {
		testCtx, testCancel := context.WithTimeout(context.Background(), localCheckTimeout)
		defer testCancel()
		if testErr := doctorSelfTest(testCtx); testErr != nil {
			report.SelfTest = "failed"
			if err == nil {
				err = testErr
			}
		} else {
			report.SelfTest = "passed"
		}
	}
	if err != nil {
		report.Status = "failed"
		report.Error = err.Error()
	}
	if !inv.json() && !inv.legacy {
		writeDoctor(inv.stdout, report)
		return err
	}
	if encodeErr := json.NewEncoder(inv.stdout).Encode(report); encodeErr != nil {
		return encodeErr
	}
	return err
}

// hookCacheDir is where the plugin's hook scripts keep this machine's answers.
func hookCacheDir() string {
	cache := os.Getenv("XDG_CACHE_HOME")
	if cache == "" {
		home, _ := os.UserHomeDir()
		cache = filepath.Join(home, ".cache")
	}
	return filepath.Join(cache, "cortexdb")
}

// captureState says whether a finished session is distilled into memories,
// and by what: the decision bin/cortexdb-session-end makes, in its order.
func captureState() string {
	data, _ := os.ReadFile(filepath.Join(hookCacheDir(), "autocapture"))
	answer := strings.Fields(string(data))
	if len(answer) > 0 && strings.HasPrefix(answer[0], "off") {
		return "disabled"
	}
	if base := firstEnv("CORTEXDB_LLM_BASE_URL", "CORTEXDB_LLM_URL"); base != "" {
		return "enabled (CORTEXDB_LLM_BASE_URL)"
	}
	if len(answer) > 1 && answer[0] == "on" && answer[1] == "cli://claude" {
		if _, err := exec.LookPath("claude"); err != nil {
			return "enabled (cli://claude, but claude command not found in PATH)"
		}
		return "enabled (claude command, Claude Code sessions)"
	}
	return "not_configured"
}

func inspectBrain(ctx context.Context) (doctorReport, error) {
	report := doctorReport{Version: cortexdbroot.Version, Mode: "local", Status: "ready", AutoRecall: "not_configured", Capture: captureState()}
	if data, err := os.ReadFile(filepath.Join(hookCacheDir(), "autorecall")); err == nil {
		report.AutoRecall = "disabled"
		if strings.HasPrefix(string(data), "on") {
			report.AutoRecall = "enabled"
		}
	}
	if remote := strings.TrimSpace(os.Getenv("CORTEXDB_REMOTE")); remote != "" {
		report.Mode, report.Remote = "remote", remote
		token := os.Getenv("CORTEXDB_GRPC_TOKEN")
		report.TokenConfigured = token != ""
		link := linkBrain(nil, remote, token)
		report.Waiting, report.Refused = waiting(link.outbox()), waiting(link.refused())
		conn, err := dialCortexDB(remote, token)
		if err != nil {
			return report, err
		}
		defer conn.Close()
		rctx, cancel := context.WithTimeout(ctx, remoteDialTimeout)
		defer cancel()
		// Count what serve exposes: the brain's tools plus the ones this
		// machine handles itself, the same list `tool list` prints.
		server, err := newRemoteMCPServer(rctx, rpcv1.NewToolsServiceClient(conn), remote)
		if err != nil {
			return report, err
		}
		session, err := connectToolSession(rctx, server, func() {})
		if err != nil {
			return report, err
		}
		defer session.close()
		tools, err := session.tools(rctx)
		if err != nil {
			return report, err
		}
		report.Tools = len(tools)
		return report, nil
	}
	path := os.Getenv("CORTEXDB_PATH")
	if path == "" {
		path = cortexdb.DefaultDBPath()
	}
	if strings.HasPrefix(path, "postgres://") || strings.HasPrefix(path, "postgresql://") {
		report.Mode = "postgres"
		return report, fmt.Errorf("direct PostgreSQL diagnostics are not supported; configure CORTEXDB_REMOTE to diagnose a shared-brain server")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return report, err
	}
	report.Database = absolute
	report.Search = searchState("")
	if _, err := os.Stat(absolute); os.IsNotExist(err) {
		report.Status = "not_initialized"
		return report, nil
	} else if err != nil {
		return report, err
	}
	cctx, cancel := context.WithTimeout(ctx, localCheckTimeout)
	defer cancel()
	immutable := false
	err = checkSQLite(cctx, absolute, false)
	if isReadonlyDirectory(err) {
		// Healthy, just not openable the usual way. Immutable skips the -shm
		// a WAL reader needs; no writer can be active without one, so the file
		// is all there is to read.
		report.Note = "directory is not writable; checked the database file as immutable"
		immutable = true
		err = checkSQLite(cctx, absolute, true)
	}
	if err == nil {
		report.Search = searchState(recordedModel(cctx, absolute, immutable))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return report, fmt.Errorf("integrity check did not finish within %s", localCheckTimeout)
	}
	return report, err
}

// recordedModel is the embedding model the brain names for itself, or "". A
// brain from before it could name one has no such table.
func recordedModel(ctx context.Context, path string, immutable bool) string {
	query := "mode=ro"
	if immutable {
		query += "&immutable=1"
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: query}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return ""
	}
	defer db.Close()
	var value string
	if db.QueryRowContext(ctx, `SELECT value FROM brain_settings WHERE key = 'embedder'`).Scan(&value) != nil {
		return ""
	}
	var rec cortexdb.EmbedderRecord
	if json.Unmarshal([]byte(value), &rec) != nil {
		return ""
	}
	return rec.Name
}

func searchState(model string) string {
	if model == "" {
		if env := envEmbedderName(); env != "" {
			return "words and meaning, with " + env + " from the environment"
		}
		return "words only; `cortexdb model use multilingual` adds search by meaning"
	}
	m, err := localembed.FromURL(model)
	switch {
	case err != nil:
		return "words only: " + err.Error()
	case !m.Installed():
		return "words only: this brain uses " + m.Name + ", which is not installed here; run `cortexdb model install " + m.Alias + "`"
	}
	return "words and meaning, with " + m.Name
}

// checkSQLite runs the integrity and schema checks over a read-only
// connection, which can neither create nor migrate a brain.
func checkSQLite(ctx context.Context, path string, immutable bool) error {
	query := "mode=ro"
	if immutable {
		query += "&immutable=1"
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: query}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	var integrity string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&integrity); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if integrity != "ok" {
		return fmt.Errorf("SQLite integrity check: %s", integrity)
	}
	var tables int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name IN ('messages', 'embeddings')").Scan(&tables); err != nil {
		return err
	}
	if tables != 2 {
		return fmt.Errorf("database is missing CortexDB memory/storage tables")
	}
	return nil
}

func isReadonlyDirectory(err error) bool {
	var coded interface{ Code() int }
	return errors.As(err, &coded) && coded.Code() == sqliteReadonlyDirectory
}

func doctorSelfTest(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "cortexdb-doctor-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "brain.db")
	db, err := cortexdb.Open(cortexdb.DefaultConfig(path))
	if err != nil {
		return err
	}
	_, err = db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "doctor", Content: "CortexDB diagnostic editor is Neovim."})
	closeErr := db.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	db, err = cortexdb.Open(cortexdb.DefaultConfig(path))
	if err != nil {
		return err
	}
	defer db.Close()
	result, err := db.SearchMemory(ctx, cortexdb.MemorySearchRequest{Query: "diagnostic editor Neovim", RetrievalMode: cortexdb.RetrievalModeLexical})
	if err != nil {
		return err
	}
	if len(result.Results) == 0 || result.Results[0].Memory.ID != "doctor" || result.Results[0].Memory.Content != "CortexDB diagnostic editor is Neovim." {
		return fmt.Errorf("self-test memory was not recalled after reopening")
	}
	return nil
}
