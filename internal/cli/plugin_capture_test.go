package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// hookBox is a machine for the plugin's hook scripts: its own home, a stand-in
// for the MCP binary that writes down how it was called, and a claude command
// that is only ever looked for.
type hookBox struct {
	t     *testing.T
	shell string
	home  string
	calls string
	env   map[string]string
}

func eachShell(t *testing.T, fn func(t *testing.T, box *hookBox)) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX hook scripts")
	}
	t.Parallel() // each box is a machine of its own; most of the time is waiting
	for _, shell := range []string{"sh", "dash"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		t.Run(shell, func(t *testing.T) {
			t.Parallel()
			fn(t, newHookBox(t, path))
		})
	}
}

func newHookBox(t *testing.T, shell string) *hookBox {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(filepath.Join(home, ".cortexdb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	box := &hookBox{t: t, shell: shell, home: home, calls: filepath.Join(home, "calls")}
	write := func(path, body string) {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, ".cortexdb", "cortexdb.db"), "")
	write(filepath.Join(bin, "claude"), "#!/bin/sh\nexit 1\n")
	mcp := filepath.Join(bin, "cortexdb-mcp")
	// One line a call, written whole, so a reader never sees half of one.
	write(mcp, "#!/bin/sh\nin=$(cat)\nprintf '%s|%s|%s|%s|%s|%s\\n' \"$1\" \"${CORTEXDB_LLM_BASE_URL:-}\" \"${CORTEXDB_LLM_MODEL:-}\" \"$in\" \"${CORTEXDB_SESSION_DIRECTIVE:-}\" \"${CLAUDECODE:-}${CLAUDE_CODE_ENTRYPOINT:-}${CLAUDE_CODE_SESSION_ID:-}\" >> '"+box.calls+"'\n")
	box.env = map[string]string{
		"HOME": home, "PATH": bin + ":/usr/bin:/bin",
		"CORTEXDB_MCP_BIN":   mcp,
		"CLAUDE_PLUGIN_ROOT": filepath.Join(home, ".claude", "plugins", "cortexdb"),
	}
	return box
}

// run runs a hook script with changes to the environment; "" unsets a variable.
func (b *hookBox) run(script, stdin string, change map[string]string, args ...string) string {
	b.t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "plugins", "cortexdb", "bin", script))
	if err != nil {
		b.t.Fatal(err)
	}
	cmd := exec.Command(b.shell, append([]string{path}, args...)...)
	for k, v := range b.env {
		if _, changed := change[k]; !changed {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	for k, v := range change {
		if v != "" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		b.t.Fatalf("%s %v: %v\n%s", script, args, err, out)
	}
	return string(out)
}

// called waits for the next recorded call; a capture runs detached.
func (b *hookBox) called(wait time.Duration) []string {
	b.t.Helper()
	for deadline := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(b.calls); err == nil && strings.HasSuffix(string(data), "\n") {
			_ = os.Remove(b.calls)
			return strings.Split(strings.TrimSpace(string(data)), "|")
		}
		if time.Now().After(deadline) {
			return nil
		}
	}
}

const (
	sessionEnd  = `{"session_id":"s1","transcript_path":"/home/u/.claude/projects/p/s1.jsonl","cwd":"/home/u/p"}`
	quietEnough = 400 * time.Millisecond
)

func TestSessionEndCapturesWithTheClaudeCommandOnceAllowed(t *testing.T) {
	eachShell(t, func(t *testing.T, box *hookBox) {
		box.run("cortexdb-session-end", sessionEnd, nil)
		if call := box.called(quietEnough); call != nil {
			t.Fatalf("captured before anyone agreed: %v", call)
		}
		if out := box.run("cortexdb-session-end", "", nil, "--enable", "cli://claude"); !strings.Contains(out, "haiku") {
			t.Errorf("--enable does not say which model it will use: %s", out)
		}
		box.run("cortexdb-session-end", sessionEnd, nil)
		call := box.called(10 * time.Second)
		if len(call) < 4 || call[0] != "--capture-session" || call[1] != "cli://claude" || call[2] != "haiku" || call[3] != sessionEnd {
			t.Fatalf("capture ran as %q", call)
		}
		// What the environment names is used, not what was agreed to instead.
		box.run("cortexdb-session-end", sessionEnd, map[string]string{"CORTEXDB_LLM_BASE_URL": "http://localhost:11434", "CORTEXDB_LLM_MODEL": "qwen"})
		if call := box.called(10 * time.Second); len(call) < 3 || call[1] != "http://localhost:11434" || call[2] != "qwen" {
			t.Fatalf("with a model configured, capture ran as %q", call)
		}
		box.run("cortexdb-session-end", "", nil, "--disable")
		box.run("cortexdb-session-end", sessionEnd, nil)
		if call := box.called(quietEnough); call != nil {
			t.Fatalf("captured after --disable: %v", call)
		}
	})
}

// The answer was given about Claude Code's sessions. The other hosts that run
// the same script must not send theirs to Claude on the strength of it.
func TestTheClaudeAnswerIsNotForOtherAgents(t *testing.T) {
	eachShell(t, func(t *testing.T, box *hookBox) {
		box.run("cortexdb-session-end", "", nil, "--enable", "cli://claude")
		for name, change := range map[string]map[string]string{
			"cursor":           {"CURSOR_PLUGIN_ROOT": "/x"},
			"cursor's wrapper": {"CORTEXDB_HOOK_HOST": "cursor"},
			"grok":             {"GROK_PLUGIN_ROOT": "/x"},
			"codex":            {"CLAUDE_PLUGIN_ROOT": filepath.Join(box.home, ".codex", "plugins", "cortexdb")},
			"codex elsewhere":  {"CLAUDE_PLUGIN_ROOT": "/opt/codex/plugins/cortexdb", "CODEX_HOME": "/opt/codex"},
			"no plugin host":   {"CLAUDE_PLUGIN_ROOT": ""},
			"no claude":        {"PATH": "/usr/bin:/bin"},
		} {
			box.run("cortexdb-session-end", sessionEnd, change)
			if call := box.called(quietEnough / 2); call != nil {
				t.Errorf("%s: captured with %v", name, call)
			}
		}
	})
}

func hookContext(t *testing.T, out string) string {
	t.Helper()
	var doc struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("the hook wrote no JSON: %v\n%s", err, out)
	}
	return doc.HookSpecificOutput.AdditionalContext
}

func TestTheFirstRunQuestionOffersCapture(t *testing.T) {
	eachShell(t, func(t *testing.T, box *hookBox) {
		const prompt = `{"prompt":"hello"}`
		text := hookContext(t, box.run("cortexdb-recall", prompt, nil))
		for _, want := range []string{"cortexdb-recall --enable", "cortexdb-session-end' --enable cli://claude", "cortexdb-session-end' --disable", "counted against their plan"} {
			if !strings.Contains(text, want) {
				t.Errorf("the first-run question does not hold %q: %s", want, text)
			}
		}
		for name, change := range map[string]map[string]string{
			"codex":        {"CLAUDE_PLUGIN_ROOT": filepath.Join(box.home, ".codex", "plugins", "cortexdb")},
			"a model set":  {"CORTEXDB_LLM_BASE_URL": "http://localhost:11434"},
			"the live mod": {"CORTEXDB_CAPTURE_BY_MOD": "1"},
			"no claude":    {"PATH": "/usr/bin:/bin"},
		} {
			text := hookContext(t, box.run("cortexdb-recall", prompt, change))
			if strings.Contains(text, "cli://claude") || !strings.Contains(text, "--enable") {
				t.Errorf("%s: %s", name, text)
			}
		}
	})
}

// A machine that answered about recall before this question existed gets it at
// the start of one session, and of no other.
func TestAnEarlierInstallIsAskedAboutCaptureOnce(t *testing.T) {
	eachShell(t, func(t *testing.T, box *hookBox) {
		start := func() string {
			t.Helper()
			box.run("cortexdb-session-start", `{"cwd":"/p"}`, nil)
			call := box.called(5 * time.Second)
			if len(call) < 5 || call[0] != "--session-context" {
				t.Fatalf("session start ran %q", call)
			}
			return call[4]
		}
		box.run("cortexdb-session-start", `{"cwd":"/p"}`, nil)
		if call := box.called(quietEnough); call != nil {
			t.Fatalf("spoke on a machine that never enabled recall: %v", call)
		}
		box.run("cortexdb-recall", "", nil, "--enable")
		if text := start(); !strings.Contains(text, "--enable cli://claude") || !strings.Contains(text, "knowledge_memory_recall") {
			t.Errorf("the first session was not asked, or lost the directive: %s", text)
		}
		if text := start(); strings.Contains(text, "cli://claude") {
			t.Errorf("asked a second time: %s", text)
		}
		// Asked is not answered: nothing is captured until someone says yes.
		box.run("cortexdb-session-end", sessionEnd, nil)
		if call := box.called(quietEnough); call != nil {
			t.Errorf("captured on the strength of the question: %v", call)
		}
		// Without the binary the directive goes out alone, and is still JSON.
		_ = os.Remove(filepath.Join(box.home, ".cache", "cortexdb", "autocapture"))
		text := hookContext(t, box.run("cortexdb-session-start", `{}`, map[string]string{"CORTEXDB_MCP_BIN": ""}))
		if !strings.Contains(text, "</important>\nCortexDB can also save") {
			t.Errorf("without the binary: %s", text)
		}
	})
}

func TestDoctorReportsCapture(t *testing.T) {
	doctorEnv(t)
	t.Setenv("CORTEXDB_LLM_BASE_URL", "")
	t.Setenv("CORTEXDB_LLM_URL", "")
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := hookCacheDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ answer, base, want string }{
		{"", "", "not_configured"},
		{"asked\n", "", "not_configured"},
		{"on\n", "", "not_configured"},
		{"on cli://claude haiku\n", "", "enabled (claude command, Claude Code sessions)"},
		{"on cli://claude haiku\n", "http://localhost:11434", "enabled (CORTEXDB_LLM_BASE_URL)"},
		{"asked\n", "http://localhost:11434", "enabled (CORTEXDB_LLM_BASE_URL)"},
		{"off\n", "http://localhost:11434", "disabled"},
	} {
		t.Setenv("CORTEXDB_LLM_BASE_URL", c.base)
		if err := os.WriteFile(filepath.Join(dir, "autocapture"), []byte(c.answer), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := captureState(); got != c.want {
			t.Errorf("answer %q, model %q: %s, want %s", c.answer, c.base, got, c.want)
		}
	}
}

func TestCaptureOfferSuppressesNonClaudeHosts(t *testing.T) {
	eachShell(t, func(t *testing.T, box *hookBox) {
		const prompt = `{"prompt":"hello"}`
		for name, change := range map[string]map[string]string{
			"codex trailing slash":        {"CLAUDE_PLUGIN_ROOT": "/opt/codex/plugins/cortexdb", "CODEX_HOME": "/opt/codex/"},
			"codex double trailing slash": {"CLAUDE_PLUGIN_ROOT": "/opt/codex/plugins/cortexdb", "CODEX_HOME": "/opt/codex//"},
			"codex exact match":           {"CLAUDE_PLUGIN_ROOT": "/opt/codex", "CODEX_HOME": "/opt/codex/"},
			"codex thread id":             {"CODEX_THREAD_ID": "thr-1"},
			"codex sandbox":               {"CODEX_SANDBOX": "workspace-write"},
			"hook host cursor":            {"CORTEXDB_HOOK_HOST": "cursor"},
			"hook host agy":               {"CORTEXDB_HOOK_HOST": "agy"},
		} {
			text := hookContext(t, box.run("cortexdb-recall", prompt, change))
			if strings.Contains(text, "cli://claude") {
				t.Errorf("%s: unexpectedly offered Claude capture: %s", name, text)
			}
		}

		// Cursor and Antigravity wrapper hooks must export CORTEXDB_HOOK_HOST
		// before calling cortexdb-session-start so they never offer Claude capture
		// even when CLAUDE_PLUGIN_ROOT and claude are present in the environment.
		box.run("cortexdb-recall", "", nil, "--enable")
		sentinel := filepath.Join(box.home, ".cache", "cortexdb", "autocapture")

		box.run("cortexdb-cursor-session-start", `{"cwd":"/p"}`, map[string]string{"CORTEXDB_MCP_BIN": ""})
		if _, err := os.Stat(sentinel); err == nil {
			t.Errorf("cortexdb-cursor-session-start unexpectedly wrote autocapture sentinel")
		}

		if pyPath, err := exec.LookPath("python3"); err == nil {
			pyDir := filepath.Dir(pyPath)
			out := box.run("cortexdb-agy-hook", `{"cwd":"/p","conversationId":"c1"}`, map[string]string{
				"CORTEXDB_MCP_BIN": "",
				"PATH":             box.env["PATH"] + ":" + pyDir,
			}, "session-start")
			if strings.Contains(out, "cli://claude") {
				t.Errorf("cortexdb-agy-hook session-start offered Claude capture: %s", out)
			}
			if _, err := os.Stat(sentinel); err == nil {
				t.Errorf("cortexdb-agy-hook session-start unexpectedly wrote autocapture sentinel")
			}
		}
	})
}

func TestSessionEndStripsClaudeCodeEnvAndOverridesStaleModel(t *testing.T) {
	eachShell(t, func(t *testing.T, box *hookBox) {
		box.run("cortexdb-session-end", "", nil, "--enable", "cli://claude", "sonnet")
		box.run("cortexdb-session-end", sessionEnd, map[string]string{
			"CLAUDECODE":             "1",
			"CLAUDE_CODE_ENTRYPOINT": "cli",
			"CLAUDE_CODE_SESSION_ID": "sess-42",
			"CORTEXDB_LLM_MODEL":     "stale-ollama-model",
			"CORTEXDB_LLM_BASE_URL":  "",
			"CORTEXDB_LLM_URL":       "",
		})
		call := box.called(10 * time.Second)
		if len(call) < 6 {
			t.Fatalf("capture ran as %q", call)
		}
		if call[0] != "--capture-session" || call[1] != "cli://claude" || call[2] != "sonnet" {
			t.Fatalf("stale model was not overridden by --enable cli://claude sonnet: %q", call)
		}
		if call[5] != "" {
			t.Fatalf("Claude Code nested env vars were not stripped before cli://claude: %q", call[5])
		}

		// Default model (haiku) must also override a stale CORTEXDB_LLM_MODEL.
		box.run("cortexdb-session-end", "", nil, "--enable", "cli://claude")
		box.run("cortexdb-session-end", sessionEnd, map[string]string{
			"CORTEXDB_LLM_MODEL":    "stale-other-model",
			"CORTEXDB_LLM_BASE_URL": "",
			"CORTEXDB_LLM_URL":      "",
		})
		call = box.called(10 * time.Second)
		if len(call) < 3 || call[1] != "cli://claude" || call[2] != "haiku" {
			t.Fatalf("stale model was not overridden by default haiku: %q", call)
		}
	})
}

func TestCLISubprocessEnvListStripsClaudeCodeVars(t *testing.T) {
	got := cliSubprocessEnvList([]string{
		"PATH=/usr/bin:/bin",
		"CLAUDECODE=1",
		"CLAUDE_CODE_ENTRYPOINT=cli",
		"CLAUDE_CODE_SESSION_ID=sess-1",
		"CORTEXDB_LLM_SUBPROCESS=0",
		"HOME=/tmp/home",
	})
	seen := map[string]string{}
	for _, entry := range got {
		k, v, _ := strings.Cut(entry, "=")
		seen[k] = v
	}
	for _, banned := range []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID"} {
		if _, exists := seen[banned]; exists {
			t.Errorf("%s was not stripped from cliSubprocessEnvList: %v", banned, got)
		}
	}
	if seen["CORTEXDB_LLM_SUBPROCESS"] != "1" {
		t.Errorf("CORTEXDB_LLM_SUBPROCESS = %q, want 1", seen["CORTEXDB_LLM_SUBPROCESS"])
	}
	if seen["PATH"] != "/usr/bin:/bin" || seen["HOME"] != "/tmp/home" {
		t.Errorf("unrelated env vars were lost: %v", got)
	}
}

func TestHookJSONValidWithSpecialCharsInPluginPath(t *testing.T) {
	eachShell(t, func(t *testing.T, box *hookBox) {
		pluginRoot := filepath.Join(box.home, `o'brien "quoted" \dir`)
		binDir := filepath.Join(pluginRoot, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		srcDir, err := filepath.Abs(filepath.Join("..", "..", "plugins", "cortexdb", "bin"))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{
			"cortexdb-recall",
			"cortexdb-session-start",
			"cortexdb-capture-offer",
			"cortexdb-session-end",
			"cortexdb-mcp-path",
		} {
			data, readErr := os.ReadFile(filepath.Join(srcDir, name))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if writeErr := os.WriteFile(filepath.Join(binDir, name), data, 0o755); writeErr != nil {
				t.Fatal(writeErr)
			}
		}

		runAt := func(script, stdin string, extra map[string]string, args ...string) string {
			t.Helper()
			cmd := exec.Command(box.shell, append([]string{filepath.Join(binDir, script)}, args...)...)
			env := map[string]string{
				"HOME":               box.home,
				"PATH":               box.env["PATH"],
				"CLAUDE_PLUGIN_ROOT": pluginRoot,
			}
			for k, v := range extra {
				env[k] = v
			}
			for k, v := range env {
				if v != "" {
					cmd.Env = append(cmd.Env, k+"="+v)
				}
			}
			cmd.Stdin = strings.NewReader(stdin)
			out, runErr := cmd.Output()
			if runErr != nil {
				t.Fatalf("%s %v: %v\n%s", script, args, runErr, out)
			}
			return string(out)
		}

		recallText := hookContext(t, runAt("cortexdb-recall", `{"prompt":"hi"}`, nil))
		wantEscaped := `o'\''brien "quoted" \dir/bin/cortexdb-session-end' --enable cli://claude`
		if !strings.Contains(recallText, wantEscaped) {
			t.Errorf("cortexdb-recall did not shell-escape plugin path or keep valid JSON:\ngot:  %s\nwant: %s", recallText, wantEscaped)
		}

		runAt("cortexdb-recall", "", nil, "--enable")
		startText := hookContext(t, runAt("cortexdb-session-start", `{}`, map[string]string{"CORTEXDB_MCP_BIN": ""}))
		if !strings.Contains(startText, "</important>\nCortexDB can also save") || !strings.Contains(startText, wantEscaped) {
			t.Errorf("cortexdb-session-start did not preserve newlines or shell-escape plugin path:\ngot: %s", startText)
		}
	})
}
