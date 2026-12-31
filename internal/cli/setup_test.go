package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// useHome gives a test a home of its own and no brain in the environment.
func useHome(t *testing.T) string {
	t.Helper()
	withoutTheMachinesModels(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CACHE_HOME", "")
	for _, name := range []string{"CORTEXDB_PATH", "CORTEXDB_REMOTE", "CORTEXDB_GRPC_TOKEN", "CORTEXDB_EMBED_BASE_URL", "OPENAI_BASE_URL", "CORTEXDB_MODELS_DIR", "CORTEXDB_LLM_BASE_URL", "CORTEXDB_LLM_URL"} {
		t.Setenv(name, "")
	}
	return home
}

type fakeSetup struct {
	*setupRun
	out, err bytes.Buffer
	calls    []string
	models   []string
	imports  int
}

// newFakeSetup is a setup whose agents, model and import are recorded, not run.
func newFakeSetup(answers string, exec func(bin string, args []string) (string, error)) *fakeSetup {
	f := &fakeSetup{}
	inv := &invocation{prog: ProgCortexDB, format: "text", stdout: &f.out, stderr: &f.err, interactive: true}
	f.setupRun = &setupRun{inv: inv, in: bufio.NewReader(strings.NewReader(answers)),
		look: func(string) bool { return true },
		exec: func(_ context.Context, bin string, args ...string) (string, error) {
			f.calls = append(f.calls, bin+" "+strings.Join(args, " "))
			return exec(bin, args)
		},
		useModel: func(name string) int { f.models = append(f.models, name); return exitOK },
		importer: func() int { f.imports++; return exitOK },
	}
	return f
}

func TestSetupConnectsAgentsAndTurnsSearchOn(t *testing.T) {
	home := useHome(t)
	f := newFakeSetup("", func(string, []string) (string, error) { return "", nil })
	f.yes = true
	if code := f.run([]string{"claude", "codex"}, "multilingual", false, false); code != exitOK {
		t.Fatalf("exit %d: %s", code, f.err.String())
	}
	calls := strings.Join(f.calls, "\n")
	for _, want := range []string{"claude plugin install cortexdb@cortexdb", "codex plugin add cortexdb@cortexdb", "--sparse"} {
		if !strings.Contains(calls, want) {
			t.Errorf("did not run %q:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "grok") {
		t.Errorf("connected an agent that was not asked for:\n%s", calls)
	}
	if len(f.models) != 1 || f.models[0] != "multilingual" || f.imports != 1 {
		t.Errorf("models %v, imports %d", f.models, f.imports)
	}
	if got, _ := os.ReadFile(filepath.Join(home, ".cache", "cortexdb", "autorecall")); string(got) != "on\n" {
		t.Errorf("autorecall is %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".cortexdb", "cortexdb.db")); err != nil {
		t.Errorf("no brain: %v", err)
	}
}

func TestSetupTakesNoForAnAnswer(t *testing.T) {
	home := useHome(t)
	f := newFakeSetup("n\nn\nn\nn\n", func(string, []string) (string, error) { return "", nil })
	if code := f.run([]string{"claude"}, "multilingual", false, false); code != exitOK {
		t.Fatalf("exit %d: %s", code, f.err.String())
	}
	if len(f.calls) != 1 || len(f.models) != 0 || f.imports != 0 {
		t.Fatalf("calls %v, models %v, imports %d", f.calls, f.models, f.imports)
	}
	if got, _ := os.ReadFile(filepath.Join(home, ".cache", "cortexdb", "autorecall")); string(got) != "off\n" {
		t.Errorf("autorecall is %q", got)
	}
}

func TestSetupLeavesAConnectedAgentAndSaysWhatFailed(t *testing.T) {
	useHome(t)
	f := newFakeSetup("", func(bin string, args []string) (string, error) {
		if bin == "claude" {
			return `[{"id": "cortexdb@cortexdb"}]`, nil
		}
		if args[1] == "list" {
			return "cortexdb@cortexdb  not installed  /x", nil
		}
		return "the network is down", errors.New("exit status 1")
	})
	f.yes = true
	code := f.run([]string{"claude", "codex"}, "none", false, true)
	if code != exitFail || !strings.Contains(f.err.String(), "the network is down") {
		t.Fatalf("exit %d, %q", code, f.err.String())
	}
	if strings.Contains(strings.Join(f.calls, "\n"), "claude plugin install") {
		t.Errorf("reinstalled a connected agent: %v", f.calls)
	}
	if !strings.Contains(f.out.String(), "Claude Code: connected") || strings.Contains(f.out.String(), "Ready") {
		t.Errorf("printed %q", f.out.String())
	}
}

func TestSetupDryRunChangesNothing(t *testing.T) {
	home := useHome(t)
	code, out, errOut := runCLI(t, ProgCortexDB, "setup", "--dry-run", "--agents", "none")
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Fatalf("a dry run left %v", entries)
	}
	if !strings.Contains(out, "+ Search by meaning") {
		t.Errorf("printed %q", out)
	}
}

func TestSetupRefusesWhatItCannotDo(t *testing.T) {
	useHome(t)
	for _, args := range [][]string{{"setup"}, {"setup", "--yes", "--agents", "emacs"}, {"setup", "--yes", "--model", "nope"}, {"--remote", "x:1", "setup", "--yes", "--local"}} {
		if code, _, _ := runCLI(t, ProgCortexDB, args...); code != exitUsage {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

func TestSavedBrainIsUsedUntilSomethingElseNamesOne(t *testing.T) {
	home := useHome(t)
	if err := saveRemote("brain.lan:47821", "s3cret"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"config.json", "token"} {
		info, err := os.Stat(filepath.Join(home, ".cortexdb", name))
		if err != nil {
			t.Fatal(err)
		}
		if os.PathSeparator == '/' && info.Mode().Perm() != 0o600 {
			t.Errorf("%s is %v", name, info.Mode())
		}
	}
	raw, _ := os.ReadFile(savedConfigPath())
	if strings.Contains(string(raw), "s3cret") {
		t.Fatalf("the config holds the token: %s", raw)
	}

	if err := applySavedConfig(); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("CORTEXDB_REMOTE") != "brain.lan:47821" || os.Getenv("CORTEXDB_GRPC_TOKEN") != "s3cret" {
		t.Fatalf("remote %q", os.Getenv("CORTEXDB_REMOTE"))
	}

	t.Setenv("CORTEXDB_REMOTE", "")
	t.Setenv("CORTEXDB_GRPC_TOKEN", "")
	t.Setenv("CORTEXDB_PATH", filepath.Join(home, "other.db"))
	if err := applySavedConfig(); err != nil || os.Getenv("CORTEXDB_REMOTE") != "" {
		t.Fatalf("the saved brain won over CORTEXDB_PATH: %v", err)
	}

	t.Setenv("CORTEXDB_PATH", "")
	if err := forgetRemote(); err != nil {
		t.Fatal(err)
	}
	if err := applySavedConfig(); err != nil || os.Getenv("CORTEXDB_REMOTE") != "" {
		t.Fatalf("a forgotten brain is still used: %v", err)
	}
}

func TestSetupDoesNotSaveABrainItCannotReach(t *testing.T) {
	useHome(t)
	code, _, errOut := runCLI(t, ProgCortexDB, "--remote", "127.0.0.1:1", "setup", "--yes", "--agents", "none", "--no-import")
	if code != exitFail || !strings.Contains(errOut, "127.0.0.1:1") {
		t.Fatalf("exit %d, %q", code, errOut)
	}
	if _, err := os.Stat(savedConfigPath()); err == nil {
		t.Fatal("saved it")
	}
}

func TestReadableOutput(t *testing.T) {
	useHome(t)
	code, out, errOut := runCLI(t, ProgCortexDB, "remember", "--id", "tabs", "Alice prefers tabs")
	if code != exitOK || out != "Saved tabs\n" {
		t.Fatalf("remember: exit %d, %q, %s", code, out, errOut)
	}
	_, out, errOut = runCLI(t, ProgCortexDB, "search", "indentation")
	if out != "no results\n" || !strings.Contains(errOut, "cortexdb model use multilingual") {
		t.Errorf("search printed %q and %q", out, errOut)
	}
	code, out, _ = runCLI(t, ProgCortexDB, "doctor")
	if code != exitOK || !strings.HasPrefix(out, "✓ CortexDB v") {
		t.Errorf("doctor: exit %d, %q", code, out)
	}
	for _, args := range [][]string{{"doctor", "--format", "json"}, {"--doctor"}} {
		_, out, _ = runCLI(t, ProgStdio, args...)
		var report doctorReport
		if err := json.Unmarshal([]byte(out), &report); err != nil || report.Status != "ready" {
			t.Errorf("%v printed %q", args, out)
		}
	}
}

// The query is nearly at right angles to the memory: a cosine of 0.2, under
// the default floor.
func TestAnEmptySearchShowsTheClosest(t *testing.T) {
	useHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input any `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		texts, ok := req.Input.([]any)
		if !ok {
			texts = []any{req.Input}
		}
		var data []map[string]any
		for i, text := range texts {
			vec := []float64{1, 0, 0}
			if text == "indentation" {
				vec = []float64{0.2, 0.98, 0}
			}
			data = append(data, map[string]any{"index": i, "embedding": vec})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()
	t.Setenv("CORTEXDB_EMBED_BASE_URL", srv.URL)
	t.Setenv("CORTEXDB_EMBED_API_KEY", "x")
	t.Setenv("CORTEXDB_EMBED_DIM", "3")
	if code, _, errOut := runCLI(t, ProgCortexDB, "remember", "--id", "tabs", "Alice prefers tabs"); code != exitOK {
		t.Fatal(errOut)
	}
	_, out, errOut := runCLI(t, ProgCortexDB, "search", "indentation")
	if !strings.HasPrefix(out, "no results\nclosest\n") || !strings.Contains(out, "Alice prefers tabs") {
		t.Fatalf("printed %q, %s", out, errOut)
	}
	if strings.Contains(errOut, "model use") {
		t.Errorf("offered a model to a brain that has one: %q", errOut)
	}
}
