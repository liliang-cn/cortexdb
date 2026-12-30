package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/localembed"
)

const (
	setupRepo   = "liliang-cn/cortexdb"
	setupPlugin = "cortexdb@cortexdb"
	// setupModel is the model setup offers: the one that is right without
	// knowing which languages the brain will hold.
	setupModel = "multilingual"
	// agentCLITimeout bounds one call of an agent's own command line. Adding
	// a marketplace clones the repository, which takes minutes on a slow link.
	agentCLITimeout = 10 * time.Minute
)

// setupAgent is an agent setup can connect by running its command line.
type setupAgent struct {
	name, bin, label string
	// list prints the installed plugins; installed reads that output.
	list      []string
	installed func(out string) bool
	install   [][]string
}

var setupAgents = []setupAgent{
	{name: "claude", bin: "claude", label: "Claude Code",
		list:      []string{"plugin", "list", "--json"},
		installed: func(out string) bool { return strings.Contains(out, `"`+setupPlugin+`"`) },
		// Sparse: Claude Code gives a clone two minutes, which the whole
		// repository does not make on a slow link.
		install: [][]string{{"plugin", "marketplace", "add", setupRepo, "--sparse", ".claude-plugin", "plugins/cortexdb", "plugins/cortexdb-live"},
			{"plugin", "install", setupPlugin}}},
	{name: "codex", bin: "codex", label: "Codex",
		// Lists what a marketplace offers too, marked "not installed".
		list: []string{"plugin", "list"},
		installed: func(out string) bool {
			for line := range strings.Lines(out) {
				if strings.Contains(line, setupPlugin) {
					return !strings.Contains(line, "not installed")
				}
			}
			return false
		},
		install: [][]string{{"plugin", "marketplace", "add", setupRepo, "--sparse", ".agents", "--sparse", "plugins/cortexdb"},
			{"plugin", "add", setupPlugin}}},
	{name: "grok", bin: "grok", label: "Grok Build",
		list:      []string{"plugin", "list"},
		installed: func(out string) bool { return strings.Contains(out, "cortexdb") },
		install:   [][]string{{"plugin", "marketplace", "add", setupRepo}, {"plugin", "install", "cortexdb", "--trust"}}},
}

func setupAgentNames() string {
	var names []string
	for _, a := range setupAgents {
		names = append(names, a.name)
	}
	return strings.Join(names, ",")
}

// setupRun is one run of setup; the fields after inv are replaced in tests.
type setupRun struct {
	inv      *invocation
	in       *bufio.Reader
	yes, dry bool
	look     func(bin string) bool
	exec     func(ctx context.Context, bin string, args ...string) (string, error)
	useModel func(name string) int
	importer func() int
	failed   bool
}

func runAgentCLI(ctx context.Context, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, agentCLITimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return string(out), err
}

func (s *setupRun) say(format string, args ...any) { fmt.Fprintf(s.inv.stdout, format+"\n", args...) }

// warn reports a step that did not work. Setup goes on: the others are still
// worth doing, and the exit code says one failed.
func (s *setupRun) warn(format string, args ...any) {
	s.failed = true
	fmt.Fprintf(s.inv.stderr, "✗ "+format+"\n", args...)
}

// ask is a yes/no question whose Enter means yes.
func (s *setupRun) ask(format string, args ...any) bool {
	if s.yes || s.dry {
		return true
	}
	fmt.Fprintf(s.inv.stderr, format+" [Y/n] ", args...)
	line, err := s.in.ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "", "y", "yes":
		return true
	}
	return false
}

func runSetup(inv *invocation, args []string) int {
	vals, bools := parsedFlags(inv.cmd, args)
	last := func(name string) (string, bool) {
		if v := vals[name]; len(v) > 0 {
			return v[len(v)-1], true
		}
		return "", false
	}
	s := &setupRun{inv: inv, in: bufio.NewReader(inv.stdin), yes: bools["--yes"], dry: bools["--dry-run"],
		look: func(bin string) bool { _, err := exec.LookPath(bin); return err == nil },
		exec: runAgentCLI}
	s.useModel = func(name string) int { return s.command([]string{"model", "use"}, name) }
	s.importer = func() int { return s.command([]string{"import", "agent-memory"}) }

	agents, model := []string(nil), setupModel
	if v, ok := last("--agents"); ok && v != "none" {
		for _, name := range strings.Split(v, ",") {
			name = strings.TrimSpace(name)
			if !slices.ContainsFunc(setupAgents, func(a setupAgent) bool { return a.name == name }) {
				return inv.usageError(inv.cmd, fmt.Sprintf("--agents takes %s or none, not %q", setupAgentNames(), name))
			}
			agents = append(agents, name)
		}
	} else if !ok {
		for _, a := range setupAgents {
			if s.look(a.bin) {
				agents = append(agents, a.name)
			}
		}
	}
	if v, ok := last("--model"); ok {
		if _, known := localembed.Find(v); !known && v != "none" {
			return inv.usageError(inv.cmd, fmt.Sprintf("--model takes %s or none, not %q", modelNames(), v))
		}
		model = v
	}
	if bools["--local"] && inv.remoteFlag {
		return inv.usageError(inv.cmd, "--local and --remote name two brains: pass one")
	}
	if !s.yes && !s.dry && !inv.interactive {
		return inv.usageError(inv.cmd, "setup asks questions; without a terminal pass --yes")
	}
	return s.run(agents, model, bools["--local"], bools["--no-import"])
}

// command runs another of the CLI's commands as part of setup.
func (s *setupRun) command(path []string, args ...string) int {
	sub := *s.inv
	sub.cmd, _ = lookupCommand(path)
	return sub.cmd.run(&sub, args)
}

func (s *setupRun) run(agents []string, model string, local, noImport bool) int {
	ctx, stop := interruptible()
	defer stop()

	if !s.brain(ctx, local) {
		return exitFail
	}
	for _, a := range setupAgents {
		if ctx.Err() == nil && slices.Contains(agents, a.name) {
			s.connect(ctx, a)
		}
	}
	if len(agents) == 0 {
		s.say("- No agent to connect (%s)", setupAgentNames())
	}
	if ctx.Err() == nil {
		s.search(model)
		s.recall()
		if !noImport {
			s.importMemory()
		}
	}
	if ctx.Err() != nil {
		return s.inv.fail(errors.New("interrupted; run setup again to go on"))
	}
	if s.dry {
		return exitOK
	}
	if s.failed {
		return exitFail
	}
	s.say("\nReady. Restart your agents.")
	return exitOK
}

// brain settles which brain this machine uses, and stops setup when it cannot
// be opened: nothing after it would work.
func (s *setupRun) brain(ctx context.Context, local bool) bool {
	if local && !s.dry {
		if err := forgetRemote(); err != nil {
			s.warn("%v", err)
			return false
		}
	}
	if local {
		_ = os.Unsetenv("CORTEXDB_REMOTE")
		_ = os.Unsetenv("CORTEXDB_GRPC_TOKEN")
	}
	remote := strings.TrimSpace(os.Getenv("CORTEXDB_REMOTE"))
	if remote == "" {
		if !s.dry {
			if err := s.openLocal(); err != nil {
				s.warn("Brain: %v", err)
				return false
			}
		}
		s.say("✓ Brain: %s", brainPath())
		return true
	}
	if s.dry {
		s.say("✓ Brain: %s", remote)
		return true
	}
	if _, err := inspectBrain(ctx); err != nil {
		s.warn("Brain: %s: %v", remote, err)
		return false
	}
	if s.inv.remoteFlag {
		if err := saveRemote(remote, os.Getenv("CORTEXDB_GRPC_TOKEN")); err != nil {
			s.warn("Brain: %v", err)
			return false
		}
	}
	s.say("✓ Brain: %s", remote)
	return true
}

func (s *setupRun) openLocal() error {
	db, err := openBrainDB(brainPath())
	if err != nil {
		return err
	}
	return db.Close()
}

func (s *setupRun) connect(ctx context.Context, a setupAgent) {
	if !s.look(a.bin) {
		s.warn("%s: no `%s` command here", a.label, a.bin)
		return
	}
	if out, err := s.exec(ctx, a.bin, a.list...); err == nil && a.installed(out) {
		s.say("✓ %s: connected", a.label)
		return
	}
	if s.dry {
		s.say("+ %s", a.label)
		return
	}
	if !s.ask("Connect %s?", a.label) {
		s.say("- %s", a.label)
		return
	}
	s.inv.note("Connecting %s…", a.label)
	for i, args := range a.install {
		out, err := s.exec(ctx, a.bin, args...)
		// A marketplace that is there already is an error to some of them;
		// whether it is usable shows in the install that follows.
		if err != nil && i == len(a.install)-1 {
			s.warn("%s: %v\n%s", a.label, err, strings.TrimSpace(lastLines(out, 5)))
			return
		}
	}
	s.say("✓ %s: connected", a.label)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// search turns on search by meaning, unless the brain has a model already.
func (s *setupRun) search(model string) {
	if os.Getenv("CORTEXDB_REMOTE") != "" {
		return // the server's to choose
	}
	if rec, err := brainModel(brainPath()); err == nil && rec != nil {
		s.say("✓ Search by meaning: on")
		return
	}
	if envEmbedderName() != "" {
		s.say("✓ Search by meaning: %s", envEmbedderName())
		return
	}
	if model == "none" {
		s.say("- Search by meaning")
		return
	}
	m, _ := localembed.Find(model)
	if s.dry {
		s.say("+ Search by meaning: %s, %d MB", m.Alias, m.Size()/1e6)
		return
	}
	size := fmt.Sprintf("%d MB download", m.Size()/1e6)
	if m.Installed() {
		size = "installed"
	}
	if !s.ask("Search by meaning? (%s, runs on this machine)", size) {
		s.say("- Search by meaning")
		return
	}
	if s.useModel(model) != exitOK {
		s.warn("Search by meaning: try again with `cortexdb model use %s`", model)
		return
	}
	s.say("✓ Search by meaning: on")
}

// recall answers the question the plugin would ask in the first session.
func (s *setupRun) recall() {
	path := filepath.Join(hookCacheDir(), "autorecall")
	if data, err := os.ReadFile(path); err == nil {
		state := "off"
		if strings.HasPrefix(string(data), "on") {
			state = "on"
		}
		s.say("✓ Recall before each prompt: %s", state)
		return
	}
	if s.dry {
		s.say("+ Recall before each prompt")
		return
	}
	answer := "off"
	if s.ask("Recall memories before each prompt?") {
		answer = "on"
	}
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err == nil {
		err = os.WriteFile(path, []byte(answer+"\n"), 0o644)
	}
	if err != nil {
		s.warn("Recall before each prompt: %v", err)
		return
	}
	s.say("✓ Recall before each prompt: %s", answer)
}

// importMemory brings in the notes agents already keep on this machine. Into a
// shared brain others would read them, so --yes alone does not do it.
func (s *setupRun) importMemory() {
	remote := os.Getenv("CORTEXDB_REMOTE")
	if remote != "" && (s.yes || s.dry) {
		s.say("- Import existing notes: cortexdb import agent-memory")
		return
	}
	if s.dry {
		s.say("+ Import existing notes")
		return
	}
	where := ""
	if remote != "" {
		where = " into the shared brain"
	}
	if !s.ask("Import the notes Claude Code and Codex already keep%s?", where) {
		s.say("- Import existing notes")
		return
	}
	if s.importer() != exitOK {
		s.warn("Import existing notes: try again with `cortexdb import agent-memory`")
	}
}

// writeDoctor prints a doctor report for a person.
func writeDoctor(w io.Writer, r doctorReport) {
	mark := "✓"
	if r.Status == "failed" {
		mark = "✗"
	}
	brain := r.Database
	if r.Remote != "" {
		brain = r.Remote
	}
	if brain == "" {
		brain = r.Mode
	}
	fmt.Fprintf(w, "%s CortexDB v%s: %s\n", mark, r.Version, strings.ReplaceAll(r.Status, "_", " "))
	row := func(name, value string) {
		if value != "" {
			fmt.Fprintf(w, "  %-9s %s\n", name, strings.ReplaceAll(value, "not_configured", "not set"))
		}
	}
	row("Brain", brain)
	row("Search", r.Search)
	row("Recall", r.AutoRecall)
	row("Capture", r.Capture)
	if r.Tools > 0 {
		row("Tools", fmt.Sprint(r.Tools))
	}
	if r.Waiting+r.Refused > 0 {
		row("Outbox", fmt.Sprintf("%d waiting, %d refused (cortexdb outbox list)", r.Waiting, r.Refused))
	}
	row("Self-test", r.SelfTest)
	row("Note", r.Note)
	row("Error", r.Error)
	if r.Status == "not_initialized" {
		fmt.Fprintln(w, "\nRun: cortexdb setup")
	}
}
