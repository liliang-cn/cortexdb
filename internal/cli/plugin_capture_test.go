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
	write(mcp, "#!/bin/sh\nin=$(cat)\nprintf '%s|%s|%s|%s|%s\\n' \"$1\" \"${CORTEXDB_LLM_BASE_URL:-}\" \"${CORTEXDB_LLM_MODEL:-}\" \"$in\" \"${CORTEXDB_SESSION_DIRECTIVE:-}\" >> '"+box.calls+"'\n")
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
