package localembed

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// ErrNotInstalled is returned by Open for a model whose files are not on this
// machine.
var ErrNotInstalled = errors.New("the model is not installed on this machine")

// Embedder turns texts into vectors with a model running in this process. It
// is a cortexdb.Embedder and a cortexdb.QueryEmbedder, and safe for
// concurrent use.
type Embedder struct {
	model   Model
	net     *encoder
	tok     tokenizer
	workers int
}

var (
	openMu sync.Mutex
	opened = map[string]*Embedder{}
)

// Open loads the model. Its weights are mapped once in a process however often
// it is opened, and stay mapped until the process ends.
func (m Model) Open() (*Embedder, error) {
	dir, err := m.dir()
	if err != nil {
		return nil, err
	}
	openMu.Lock()
	defer openMu.Unlock()
	if e := opened[dir]; e != nil {
		return e, nil
	}
	if name := m.missing(dir); name != "" {
		return nil, fmt.Errorf("%w: %s (%s); run `cortexdb model install %s`", ErrNotInstalled, m.Name, name, m.Name)
	}
	e, err := m.load(dir)
	if err != nil {
		return nil, fmt.Errorf("model %s: %w", m.Name, err)
	}
	opened[dir] = e
	return e, nil
}

func (m Model) load(dir string) (*Embedder, error) {
	tok, err := m.tokenizer(dir)
	if err != nil {
		return nil, err
	}
	net, err := openEncoder(dir)
	if err != nil {
		return nil, err
	}
	if m.Dim != net.dim {
		_ = net.w.unmap()
		return nil, fmt.Errorf("its vectors have %d numbers, want %d", net.dim, m.Dim)
	}
	return &Embedder{model: m, net: net, tok: tok, workers: workers()}, nil
}

func (m Model) tokenizer(dir string) (tokenizer, error) {
	for _, f := range m.Files {
		switch f.Name {
		case "vocab.txt":
			b, err := os.ReadFile(filepath.Join(dir, f.Name))
			if err != nil {
				return nil, err
			}
			return newWordPiece(b, m.lowerCase)
		case "sentencepiece.bpe.model":
			b, err := os.ReadFile(filepath.Join(dir, f.Name))
			if err != nil {
				return nil, err
			}
			return newUnigram(b)
		}
	}
	return nil, errors.New("it lists no vocabulary")
}

// workers is how many goroutines one call may use: CORTEXDB_EMBED_THREADS, or
// half the processors. The other half belongs to whatever the machine is being
// used for, and on a laptop is mostly the slow cores, which hold the fast ones
// up when the work is dealt out evenly.
func workers() int {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("CORTEXDB_EMBED_THREADS"))); err == nil && n > 0 {
		return n
	}
	return max(1, runtime.GOMAXPROCS(0)/2)
}

// Model is the name of the model the vectors come from.
func (e *Embedder) Model() string { return e.model.Name }

// Dim is how many numbers a vector has.
func (e *Embedder) Dim() int { return e.model.Dim }

// RelevanceFloors returns the cosines a memory and a knowledge chunk must reach
// to be an answer, on this model's scale.
func (e *Embedder) RelevanceFloors() (memory, knowledge float64) {
	return e.model.memoryFloor, e.model.knowledgeFloor
}

// Embed returns the vector of a text to be found.
func (e *Embedder) Embed(ctx context.Context, text string) ([]float32, error) {
	return e.embed(ctx, e.model.textPrefix+text, e.workers)
}

// EmbedQuery returns the vector of a question, to be compared with the
// vectors Embed gives.
func (e *Embedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	return e.embed(ctx, e.model.queryPrefix+text, e.workers)
}

// EmbedBatch returns the vectors of several texts to be found.
func (e *Embedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out, errs := make([][]float32, len(texts)), make([]error, len(texts))
	// Many texts go one to a worker, which wastes nothing on handing rows
	// around; a few go one after the other, each on every worker.
	side, inner := e.workers, 1
	if len(texts) < e.workers {
		side, inner = 1, e.workers
	}
	each(len(texts), side, func(i int) {
		out[i], errs[i] = e.embed(ctx, e.model.textPrefix+texts[i], inner)
	})
	if i := slices.IndexFunc(errs, func(err error) bool { return err != nil }); i >= 0 {
		return nil, errs[i]
	}
	return out, nil
}

func (e *Embedder) embed(ctx context.Context, text string, workers int) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ids := e.tok.encode(text, e.net.maxTokens)
	rows := e.net.run(ids, workers)
	v := make([]float32, e.net.dim)
	if e.model.meanPooling {
		for ; len(rows) > 0; rows = rows[len(v):] {
			addTo(v, rows)
		}
	} else {
		copy(v, rows)
	}
	var sum float64
	for _, a := range v {
		sum += float64(a) * float64(a)
	}
	if sum == 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return nil, fmt.Errorf("model %s gave no usable vector", e.model.Name)
	}
	inv := float32(1 / math.Sqrt(sum))
	for i := range v {
		v[i] *= inv
	}
	return v, nil
}
