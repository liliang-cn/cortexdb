package localembed

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// openTiny opens a network from testdata: a tiny one with random weights, the
// real models' tokenizers cut down to a few hundred pieces, and what the
// reference implementations (Hugging Face tokenizers, and transformers on
// PyTorch) make of some texts. The weights of the first are 32-bit, and of the
// second bfloat16 and float16 by turns.
func openTiny(t *testing.T, name string, m Model) (*Embedder, []reference) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name+".tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for r := tar.NewReader(z); ; {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(h.Name)), b, 0o600); err != nil {
			t.Fatal(err)
		}
		m.Files = append(m.Files, File{Name: h.Name})
	}
	m.Name, m.Dim = name, 32
	e, err := m.load(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.net.w.unmap() })
	var want []reference
	b, err := os.ReadFile(filepath.Join(dir, "want.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	return e, want
}

type reference struct {
	Text   string
	IDs    []int32
	Vector []float32
}

func TestModelsMatchTheReference(t *testing.T) {
	ctx := context.Background()
	for name, m := range map[string]Model{
		"bert":        {lowerCase: true, meanPooling: true},
		"xlm-roberta": {},
	} {
		t.Run(name, func(t *testing.T) {
			e, want := openTiny(t, name, m)
			if len(want) < 15 {
				t.Fatalf("%d reference texts", len(want))
			}
			var texts []string
			for _, r := range want {
				texts = append(texts, r.Text)
				if got := e.tok.encode(r.Text, e.net.maxTokens); !slices.Equal(got, r.IDs) {
					t.Errorf("%.40q\n got %v\nwant %v", r.Text, got, r.IDs)
				}
			}
			batch, err := e.EmbedBatch(ctx, texts)
			if err != nil {
				t.Fatal(err)
			}
			for i, r := range want {
				for _, workers := range []int{1, 3} {
					v, err := e.embed(ctx, r.Text, workers)
					if err != nil {
						t.Fatal(err)
					}
					if !slices.Equal(v, batch[i]) {
						t.Errorf("%.40q: %d workers give another vector than a batch", r.Text, workers)
					}
					for j := range v {
						if d := math.Abs(float64(v[j] - r.Vector[j])); d > 5e-6 {
							t.Errorf("%.40q: number %d is off by %.2g", r.Text, j, d)
							break
						}
					}
				}
			}
		})
	}
}

func TestPrefixes(t *testing.T) {
	ctx := context.Background()
	e, _ := openTiny(t, "bert", Model{lowerCase: true, queryPrefix: "hello ", textPrefix: "world "})
	plain := *e
	plain.model.queryPrefix, plain.model.textPrefix = "", ""
	question, _ := e.EmbedQuery(ctx, "the key")
	text, _ := e.Embed(ctx, "the key")
	texts, _ := e.EmbedBatch(ctx, []string{"the key"})
	wantQuestion, _ := plain.Embed(ctx, "hello the key")
	wantText, _ := plain.Embed(ctx, "world the key")
	if !slices.Equal(question, wantQuestion) || !slices.Equal(text, wantText) || !slices.Equal(texts[0], wantText) {
		t.Error("a prefix was left out or put on the wrong side")
	}
}

func TestEmbedStopsWhenAsked(t *testing.T) {
	e, _ := openTiny(t, "bert", Model{lowerCase: true})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.EmbedBatch(ctx, []string{"a", "b", "c"}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

func TestCatalogue(t *testing.T) {
	t.Setenv("CORTEXDB_MODELS_DIR", t.TempDir())
	for _, m := range Models() {
		for _, name := range []string{m.Name, m.Alias, strings.ToUpper(m.Name)} {
			if got, ok := Find(name); !ok || got.Name != m.Name {
				t.Errorf("Find(%q) = %q, %v", name, got.Name, ok)
			}
		}
		if got, err := FromURL(m.URL()); err != nil || got.Name != m.Name {
			t.Errorf("FromURL(%q): %v", m.URL(), err)
		}
		if _, err := m.Open(); !errors.Is(err, ErrNotInstalled) || !strings.Contains(err.Error(), "model install") {
			t.Errorf("a missing model does not say how to install it: %v", err)
		}
		if m.memoryFloor <= 0 || m.knowledgeFloor <= 0 || m.Summary == "" {
			t.Errorf("%s lacks a floor or a summary", m.Name)
		}
	}
	for _, url := range []string{Models()[0].Name, "local://nope@1", "local://" + Models()[0].Name + "@0000"} {
		if _, err := FromURL(url); err == nil {
			t.Errorf("FromURL(%q) did not fail", url)
		}
	}
}

func TestGeluHandlesNaN(t *testing.T) {
	x := []float32{float32(math.NaN()), -10, 0, 10}
	gelu(x)
	if !math.IsNaN(float64(x[0])) {
		t.Fatalf("gelu(NaN) = %v, want NaN", x[0])
	}
	if x[1] != 0 || x[3] != 10 {
		t.Fatalf("unexpected gelu outputs: %v", x)
	}
}

func TestConfigCheckBounds(t *testing.T) {
	valid := config{
		ModelType:  "bert",
		Dim:        32,
		Layers:     1,
		Heads:      4,
		Hidden:     64,
		Positions:  2,
		Vocab:      10,
		Segments:   2,
		Eps:        0,
		Activation: "gelu",
	}
	if err := valid.check(); err != nil {
		t.Fatalf("valid bert config rejected: %v", err)
	}
	badPos := valid
	badPos.Positions = 1
	if err := badPos.check(); err == nil {
		t.Error("bert config with Positions=1 should fail")
	}
	badEps := valid
	badEps.Eps = -1e-5
	if err := badEps.check(); err == nil {
		t.Error("config with negative Eps should fail")
	}
	rob := valid
	rob.ModelType = "xlm-roberta"
	rob.Positions = 3
	if err := rob.check(); err == nil {
		t.Error("xlm-roberta config with Positions=3 should fail")
	}
	rob.Positions = 4
	if err := rob.check(); err != nil {
		t.Fatalf("valid xlm-roberta config with Positions=4 rejected: %v", err)
	}
}

func TestSafetensorsTensorOverflow(t *testing.T) {
	w := &weights{
		tensors: map[string]tensorInfo{
			"mul": {DType: "F32", Shape: []int{1 << 32, 1 << 32}, Offsets: [2]int{0, 0}},
			"f32": {DType: "F32", Shape: []int{math.MaxInt/2 + 1}, Offsets: [2]int{0, 0}},
		},
	}
	if _, _, err := w.tensor("mul", 1<<32, 1<<32); err == nil || !strings.Contains(err.Error(), "overflows") {
		t.Errorf("expected shape overflow error, got %v", err)
	}
	if _, _, err := w.tensor("f32", math.MaxInt/2+1); err == nil || !strings.Contains(err.Error(), "overflows") {
		t.Errorf("expected byte size overflow error, got %v", err)
	}
}

func TestIsHanExtensionEStart(t *testing.T) {
	if !isHan(0x2B820) {
		t.Error("U+2B820 (CJK Extension E start) should be recognized as Han")
	}
	if !isHan(0x2B8FF) {
		t.Error("U+2B8FF (CJK Extension E) should be recognized as Han")
	}
}
