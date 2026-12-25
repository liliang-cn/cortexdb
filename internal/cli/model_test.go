package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/localembed"
)

func saveOne(t *testing.T, path string) {
	t.Helper()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.SaveMemory(context.Background(), cortexdb.MemorySaveRequest{MemoryID: "m1", Scope: cortexdb.MemoryScopeGlobal, Content: "The deploy key rotates monthly."}); err != nil {
		t.Fatal(err)
	}
}

func useNoEmbedder(t *testing.T) {
	t.Helper()
	t.Setenv("CORTEXDB_MODELS_DIR", t.TempDir())
	t.Setenv("CORTEXDB_EMBED_BASE_URL", "")
	t.Setenv("OPENAI_BASE_URL", "")
}

func TestModelCommandsWithoutAModel(t *testing.T) {
	path := useLocalBrain(t)
	useNoEmbedder(t)
	code, out, _ := runCLI(t, ProgCortexDB, "model", "list")
	if code != exitOK || !strings.Contains(out, "not installed") || !strings.Contains(out, "words only") {
		t.Errorf("list: %d %s", code, out)
	}
	saveOne(t, path)
	code, out, errOut := runCLI(t, ProgCortexDB, "model", "use", "english", "--dry-run")
	if code != exitOK || !strings.Contains(out, "1 memories") {
		t.Errorf("dry run: %d %s%s", code, out, errOut)
	}
	if m, _ := localembed.Find("english"); m.Installed() {
		t.Error("the dry run installed the model")
	}
	for _, c := range []struct {
		args []string
		code int
		says string
	}{
		{[]string{"model", "use", "nope"}, exitUsage, "multilingual, english"},
		{[]string{"model", "use", "env"}, exitFail, "CORTEXDB_EMBED_BASE_URL"},
		{[]string{"model", "install", "english", "--from", t.TempDir()}, exitFail, "config.json"},
		{[]string{"model", "use"}, exitUsage, "NAME"},
	} {
		if code, out, errOut := runCLI(t, ProgCortexDB, c.args...); code != c.code || !strings.Contains(out+errOut, c.says) {
			t.Errorf("%v: %d %s%s", c.args, code, out, errOut)
		}
	}
	t.Setenv("CORTEXDB_REMOTE", "brain.example:47821")
	if code, _, errOut := runCLI(t, ProgCortexDB, "model", "use", "english"); code != exitFail || !strings.Contains(errOut, "restart cortexdb-grpc") {
		t.Errorf("on a shared brain: %d %s", code, errOut)
	}
}

// A brain that names a model says so, keeps answering where the model is
// missing, will not have it removed, and can be told to stop using it.
func TestModelOfABrain(t *testing.T) {
	path := useLocalBrain(t)
	useNoEmbedder(t)
	saveOne(t, path)
	m := localembed.Models()[0]
	db, err := cortexdb.Open(cortexdb.DefaultConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SwitchEmbedder(context.Background(), m.URL(), wordEmbedder(m.Dim), cortexdb.SwitchOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	report, err := inspectBrain(context.Background())
	if err != nil || !strings.Contains(report.Search, "model install "+m.Alias) {
		t.Errorf("doctor says %q (%v)", report.Search, err)
	}
	if code, out, errOut := runCLI(t, ProgCortexDB, "tool", "call", "memory_search", "--arg", "query=deploy key rotates", "--arg", "scope=global"); code != exitOK || !strings.Contains(out, "rotates monthly") {
		t.Errorf("search without the model: %d %s%s", code, out, errOut)
	}
	if code, _, errOut := runCLI(t, ProgCortexDB, "model", "remove", m.Name); code != exitFail || !strings.Contains(errOut, "model use none") {
		t.Errorf("remove: %d %s", code, errOut)
	}
	if code, out, errOut := runCLI(t, ProgCortexDB, "model", "use", "none"); code != exitOK || !strings.Contains(out, "by words only") {
		t.Errorf("use none: %d %s%s", code, out, errOut)
	}
	if rec, err := brainModel(path); err != nil || rec != nil {
		t.Errorf("the brain still names %+v (%v)", rec, err)
	}
}

func TestModelUseEnv(t *testing.T) {
	path := useLocalBrain(t)
	useNoEmbedder(t)
	saveOne(t, path)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Input any }
		_ = json.NewDecoder(r.Body).Decode(&req)
		n := 1
		if list, ok := req.Input.([]any); ok {
			n = len(list)
		}
		data := make([]map[string]any, n)
		for i := range data {
			data[i] = map[string]any{"index": i, "embedding": []float32{0.5, -0.5, 0.5, 0.5}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()
	t.Setenv("CORTEXDB_EMBED_BASE_URL", srv.URL)
	t.Setenv("CORTEXDB_EMBED_API_KEY", "x")
	t.Setenv("CORTEXDB_EMBED_MODEL", "stub-model")
	t.Setenv("CORTEXDB_EMBED_DIM", "4")
	code, out, errOut := runCLI(t, ProgCortexDB, "model", "use", "env", "--format", "json")
	var report cortexdb.SwitchReport
	if err := json.Unmarshal([]byte(out), &report); code != exitOK || err != nil || report.Memories != 1 {
		t.Errorf("use env: %d %v %s%s", code, err, out, errOut)
	}
}

// wordEmbedder gives every text the same vector.
type wordEmbedder int

func (w wordEmbedder) Dim() int { return int(w) }
func (w wordEmbedder) Embed(context.Context, string) ([]float32, error) {
	v := make([]float32, w)
	v[0], v[1] = 0.8, -0.6
	return v, nil
}
func (w wordEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i], _ = w.Embed(ctx, "")
	}
	return out, nil
}

func TestModelUseDryRunDoesNotCreateMissingBrain(t *testing.T) {
	path := useLocalBrain(t)
	useNoEmbedder(t)
	code, out, errOut := runCLI(t, ProgCortexDB, "model", "use", "english", "--dry-run")
	if code != exitOK || !strings.Contains(out, "0 memories") {
		t.Fatalf("dry run on missing db: %d %s%s", code, out, errOut)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("dry run created missing DB file: %v", err)
	}
}

func TestModelForgetHonorsJSONFormat(t *testing.T) {
	path := useLocalBrain(t)
	useNoEmbedder(t)
	saveOne(t, path)

	// Already no model -> JSON output.
	code, out, errOut := runCLI(t, ProgCortexDB, "model", "use", "none", "--format", "json")
	var resp map[string]any
	if err := json.Unmarshal([]byte(out), &resp); code != exitOK || err != nil || resp["changed"] != false {
		t.Fatalf("forget already-none json: code=%d err=%v out=%s errOut=%s", code, err, out, errOut)
	}

	// Configure a model, then test dry-run JSON and real forget JSON.
	m := localembed.Models()[0]
	db, err := cortexdb.Open(cortexdb.DefaultConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SwitchEmbedder(context.Background(), m.URL(), wordEmbedder(m.Dim), cortexdb.SwitchOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	code, out, errOut = runCLI(t, ProgCortexDB, "model", "use", "none", "--dry-run", "--format", "json")
	resp = nil
	if err := json.Unmarshal([]byte(out), &resp); code != exitOK || err != nil || resp["dry_run"] != true || resp["model"] != m.URL() {
		t.Fatalf("forget dry-run json: code=%d err=%v out=%s errOut=%s", code, err, out, errOut)
	}

	code, out, errOut = runCLI(t, ProgCortexDB, "model", "use", "none", "--format", "json")
	resp = nil
	if err := json.Unmarshal([]byte(out), &resp); code != exitOK || err != nil || resp["changed"] != true || resp["previous"] != m.URL() {
		t.Fatalf("forget json: code=%d err=%v out=%s errOut=%s", code, err, out, errOut)
	}
}

func TestModelInstallVerifiesCorruptSameSizeFiles(t *testing.T) {
	modelsDir := t.TempDir()
	t.Setenv("CORTEXDB_MODELS_DIR", modelsDir)
	m := localembed.Models()[1] // english
	modelDir := filepath.Join(modelsDir, m.Name)
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create same-size dummy files so size-only m.Installed() returns true,
	// while SHA-256 verification fails.
	for _, f := range m.Files {
		file, err := os.Create(filepath.Join(modelDir, f.Name))
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Truncate(f.Size); err != nil {
			_ = file.Close()
			t.Fatal(err)
		}
		_ = file.Close()
	}
	if !m.Installed() {
		t.Fatal("expected size-only Installed() to be true for same-size files")
	}
	// Point HF_ENDPOINT to a server that returns 404 so we can observe that
	// `model install` actually verified checksums and attempted to re-fetch
	// instead of returning early.
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	t.Setenv("HF_ENDPOINT", srv.URL)
	code, _, errOut := runCLI(t, ProgCortexDB, "model", "install", m.Alias)
	if code != exitFail || !strings.Contains(errOut, "404") {
		t.Fatalf("expected checksum mismatch to trigger re-download (404), got code=%d errOut=%s", code, errOut)
	}
}

func TestDoctorReadOnlyDirReadsRecordedModelAndChecksClaudePath(t *testing.T) {
	t.Run("captureState reports missing claude binary", func(t *testing.T) {
		cacheDir := t.TempDir()
		t.Setenv("XDG_CACHE_HOME", cacheDir)
		t.Setenv("CORTEXDB_LLM_BASE_URL", "")
		t.Setenv("CORTEXDB_LLM_URL", "")
		t.Setenv("PATH", t.TempDir())
		dir := filepath.Join(cacheDir, "cortexdb")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "autocapture"), []byte("on cli://claude\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got := captureState()
		if !strings.Contains(got, "not found") {
			t.Fatalf("captureState() = %q, want missing claude warning", got)
		}
	})

	t.Run("recordedModel works on read-only directory with immutable=1", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs POSIX permissions enforced on this user")
		}
		path := useLocalBrain(t)
		useNoEmbedder(t)
		saveOne(t, path)
		m := localembed.Models()[0]
		db, err := cortexdb.Open(cortexdb.DefaultConfig(path))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.SwitchEmbedder(context.Background(), m.URL(), wordEmbedder(m.Dim), cortexdb.SwitchOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQL().Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(path + "-shm")
		_ = os.Remove(path + "-wal")
		dir := filepath.Dir(path)
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

		report, err := inspectBrain(context.Background())
		if err != nil || report.Status != "ready" {
			t.Fatalf("inspectBrain on ro dir: report=%+v err=%v", report, err)
		}
		if !strings.Contains(report.Search, m.Name) {
			t.Fatalf("inspectBrain on ro dir lost recorded model: Search=%q", report.Search)
		}
	})
}
