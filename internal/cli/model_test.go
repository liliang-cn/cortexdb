package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
