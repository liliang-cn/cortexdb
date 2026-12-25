package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"time"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/localembed"
)

// openLocalModel opens the model a brain names for itself.
func openLocalModel(name string) (cortexdb.Embedder, error) {
	m, err := localembed.FromURL(name)
	if err != nil {
		return nil, err
	}
	return m.Open()
}

func brainPath() string {
	if path := os.Getenv("CORTEXDB_PATH"); path != "" {
		return path
	}
	return cortexdb.DefaultDBPath()
}

func modelNames() string {
	var names []string
	for _, m := range localembed.Models() {
		names = append(names, m.Alias)
	}
	return strings.Join(names, ", ")
}

func (inv *invocation) fail(err error) int {
	fmt.Fprintf(inv.stderr, "%s: %v\n", inv.prog, err)
	return exitFail
}

// note is for the person watching, not for whatever reads the output.
func (inv *invocation) note(format string, args ...any) {
	if !inv.quiet {
		fmt.Fprintf(inv.stderr, format+"\n", args...)
	}
}

type modelRow struct {
	Name      string `json:"name"`
	Alias     string `json:"alias"`
	Summary   string `json:"summary"`
	Languages string `json:"languages"`
	License   string `json:"license"`
	SizeMB    int64  `json:"size_mb"`
	Installed bool   `json:"installed"`
	InUse     bool   `json:"in_use"`
}

func runModelList(inv *invocation, _ []string) int {
	inUse, where := "", ""
	if remote := os.Getenv("CORTEXDB_REMOTE"); remote != "" {
		where = "The shared brain at " + remote + " chooses its own model, on its server."
	} else {
		rec, err := brainModel(brainPath())
		if err != nil {
			return inv.fail(err)
		}
		switch {
		case rec != nil:
			inUse = rec.Name
			where = "This brain is searched with " + rec.Name + "."
		case envEmbedderName() != "":
			where = "This brain is searched with " + envEmbedderName() + ", from the environment."
		default:
			where = "This brain is searched by words only. `cortexdb model use NAME` adds search by meaning."
		}
	}
	var rows []modelRow
	for _, m := range localembed.Models() {
		rows = append(rows, modelRow{Name: m.Name, Alias: m.Alias, Summary: m.Summary, Languages: m.Languages, License: m.License,
			SizeMB: m.Size() / 1e6, Installed: m.Installed(), InUse: m.URL() == inUse})
	}
	if inv.json() {
		return inv.printJSON(map[string]any{"models": rows, "status": where})
	}
	for _, r := range rows {
		state := "not installed"
		if r.Installed {
			state = "installed"
		}
		if r.InUse {
			state = "in use"
		}
		fmt.Fprintf(inv.stdout, "%-13s %s, %d MB, %s, %s\n%13s %s\n", r.Alias, r.Name, r.SizeMB, r.License, state, "", r.Summary)
	}
	fmt.Fprintln(inv.stdout, "\n"+where)
	return 0
}

func (inv *invocation) printJSON(v any) int {
	enc := json.NewEncoder(inv.stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return inv.fail(err)
	}
	return 0
}

// envEmbedderName is the model the environment configures, or "".
func envEmbedderName() string {
	if e := cortexdb.EmbedderFromEnv(); e != nil {
		return e.Model()
	}
	return ""
}

func isPostgres(path string) bool {
	return strings.HasPrefix(path, "postgres://") || strings.HasPrefix(path, "postgresql://")
}

// brainModel reads which model the brain at path names, without creating one.
func brainModel(path string) (*cortexdb.EmbedderRecord, error) {
	if !isPostgres(path) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	db, err := cortexdb.Open(cortexdb.DefaultConfig(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	return db.RecordedEmbedder(context.Background())
}

func (inv *invocation) findModel(name string) (localembed.Model, bool) {
	m, ok := localembed.Find(name)
	if !ok {
		fmt.Fprintf(inv.stderr, "%s: there is no model %q; the models are %s\n", inv.prog, name, modelNames())
	}
	return m, ok
}

func (inv *invocation) install(ctx context.Context, m localembed.Model, from string) error {
	wasInstalled := m.Installed()
	announced := false
	if from == "" && !wasInstalled {
		inv.note("Downloading %s (%d MB, %s) from Hugging Face", m.Name, m.Size()/1e6, m.License)
		announced = true
	}
	show := inv.progress()
	changed := !wasInstalled || from != ""
	err := m.Install(ctx, localembed.InstallOptions{From: from, Progress: func(file string, done, total int64) {
		changed = true
		if !announced && from == "" {
			inv.note("Downloading %s (%d MB, %s) from Hugging Face", m.Name, m.Size()/1e6, m.License)
			announced = true
		}
		show(file, done, total, "MB", 1e6)
	}})
	show("", 0, 0, "", 1)
	if err != nil {
		return err
	}
	if changed {
		dir, _ := localembed.Dir()
		inv.note("Installed %s in %s", m.Name, dir)
	}
	return nil
}

// progress draws one line that is written over, on a terminal only.
func (inv *invocation) progress() func(what string, done, total int64, unit string, scale int64) {
	var last time.Time
	drawn := false
	return func(what string, done, total int64, unit string, scale int64) {
		if inv.quiet || !inv.interactive {
			return
		}
		if what == "" {
			if drawn {
				_, _ = io.WriteString(inv.stderr, "\r\x1b[K")
			}
			return
		}
		if time.Since(last) < 200*time.Millisecond {
			return
		}
		last, drawn = time.Now(), true
		fmt.Fprintf(inv.stderr, "\r\x1b[K%s: %d of %d %s", what, done/scale, total/scale, unit)
	}
}

func interruptible() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

func runModelInstall(inv *invocation, args []string) int {
	m, ok := inv.findModel(positionals(inv.cmd, args)[0])
	if !ok {
		return exitUsage
	}
	from, _ := flagArg(args, "--from")
	ctx, stop := interruptible()
	defer stop()
	if err := inv.install(ctx, m, from); err != nil {
		return inv.fail(err)
	}
	fmt.Fprintf(inv.stdout, "%s is installed. Use it with: cortexdb model use %s\n", m.Name, m.Alias)
	return 0
}

func runModelRemove(inv *invocation, args []string) int {
	m, ok := inv.findModel(positionals(inv.cmd, args)[0])
	if !ok {
		return exitUsage
	}
	if os.Getenv("CORTEXDB_REMOTE") == "" {
		if rec, err := brainModel(brainPath()); err != nil {
			return inv.fail(err)
		} else if rec != nil && rec.Name == m.URL() {
			return inv.fail(fmt.Errorf("this brain uses %s; run `cortexdb model use none` first", m.Name))
		}
	}
	if err := m.Remove(); err != nil {
		return inv.fail(err)
	}
	fmt.Fprintf(inv.stdout, "Removed %s from this machine.\n", m.Name)
	return 0
}

func runModelUse(inv *invocation, args []string) int {
	name, dryRun := positionals(inv.cmd, args)[0], slices.Contains(args, "--dry-run")
	if remote := os.Getenv("CORTEXDB_REMOTE"); remote != "" {
		return inv.fail(fmt.Errorf("the model of the shared brain at %s is set where its database is: run this there, then restart cortexdb-grpc", remote))
	}
	path := brainPath()
	ctx, stop := interruptible()
	defer stop()

	if name == "none" {
		return inv.forgetModel(ctx, path, dryRun)
	}
	var embedder cortexdb.Embedder
	record := ""
	if name == "env" {
		e := cortexdb.EmbedderFromEnv()
		if e == nil {
			return inv.fail(errors.New("the environment configures no embedder; set CORTEXDB_EMBED_BASE_URL"))
		}
		embedder, name = e, e.Model()+" (from the environment)"
	} else {
		m, ok := inv.findModel(name)
		if !ok {
			return exitUsage
		}
		if !dryRun {
			if err := inv.install(ctx, m, ""); err != nil {
				return inv.fail(err)
			}
		}
		name, record = m.Name, m.URL()
		if m.Installed() {
			e, err := m.Open()
			if err != nil {
				return inv.fail(err)
			}
			embedder = e
		} else {
			embedder = widthOnly(m.Dim)
		}
	}

	if dryRun && !isPostgres(path) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			plan := &cortexdb.SwitchReport{}
			if inv.json() {
				return inv.printJSON(plan)
			}
			fmt.Fprintf(inv.stdout, "Would embed 0 memories, 0 knowledge chunks and 0 graph nodes (0 texts) with %s.\n", name)
			return 0
		}
	}

	db, err := cortexdb.Open(cortexdb.DefaultConfig(path))
	if err != nil {
		return inv.fail(err)
	}
	defer func() { _ = db.Close() }()
	plan, err := db.SwitchEmbedder(ctx, record, embedder, cortexdb.SwitchOptions{DryRun: true})
	if err != nil {
		return inv.fail(err)
	}
	what := fmt.Sprintf("%d memories, %d knowledge chunks and %d graph nodes", plan.Memories, plan.Chunks, plan.Nodes)
	if dryRun {
		if inv.json() {
			return inv.printJSON(plan)
		}
		fmt.Fprintf(inv.stdout, "Would embed %s (%d texts) with %s.\n", what, plan.Texts, name)
		return 0
	}
	if plan.Texts > 0 {
		inv.note("Embedding %s with %s. The brain works as before until this is done.", what, name)
	}
	show := inv.progress()
	report, err := db.SwitchEmbedder(ctx, record, embedder, cortexdb.SwitchOptions{Progress: func(done, total int) {
		show("texts", int64(done), int64(total), "embedded", 1)
	}})
	show("", 0, 0, "", 1)
	if err != nil && report == nil {
		return inv.fail(fmt.Errorf("%w; the brain is as it was", err))
	}
	if err != nil {
		return inv.fail(err)
	}
	if report.Others > 0 {
		inv.note("%d vectors that another program stored here were left as they are.", report.Others)
	}
	if inv.json() {
		return inv.printJSON(report)
	}
	fmt.Fprintf(inv.stdout, "This brain is now searched with %s. Agent sessions and servers that are already running need a restart to use it.\n", name)
	return 0
}

func (inv *invocation) forgetModel(ctx context.Context, path string, dryRun bool) int {
	rec, err := brainModel(path)
	if err != nil {
		return inv.fail(err)
	}
	after := "by words only"
	if env := envEmbedderName(); env != "" {
		after = "with " + env + " from the environment, once `cortexdb model use env` has embedded it"
	}
	if rec == nil {
		msg := "This brain names no model already."
		if inv.json() {
			return inv.printJSON(map[string]any{"model": "", "changed": false, "dry_run": dryRun, "status": msg})
		}
		fmt.Fprintln(inv.stdout, msg)
		return 0
	}
	if dryRun {
		msg := fmt.Sprintf("Would stop using %s; the brain would be searched %s.", rec.Name, after)
		if inv.json() {
			return inv.printJSON(map[string]any{"model": rec.Name, "changed": false, "dry_run": true, "status": msg})
		}
		fmt.Fprintln(inv.stdout, msg)
		return 0
	}
	db, err := cortexdb.Open(cortexdb.DefaultConfig(path))
	if err != nil {
		return inv.fail(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.ForgetEmbedder(ctx); err != nil {
		return inv.fail(err)
	}
	msg := fmt.Sprintf("This brain is now searched %s.", after)
	if inv.json() {
		return inv.printJSON(map[string]any{"model": "", "previous": rec.Name, "changed": true, "status": msg})
	}
	fmt.Fprintln(inv.stdout, msg)
	return 0
}

// widthOnly stands for a model that is not installed, to count what it would
// have to embed.
type widthOnly int

func (w widthOnly) Dim() int { return int(w) }
func (w widthOnly) Embed(context.Context, string) ([]float32, error) {
	return nil, localembed.ErrNotInstalled
}
func (w widthOnly) EmbedBatch(context.Context, []string) ([][]float32, error) {
	return nil, localembed.ErrNotInstalled
}
