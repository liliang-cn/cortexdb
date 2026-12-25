package localembed

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// encoder is a BERT or XLM-RoBERTa network ready to read token ids.
type encoder struct {
	w         *weights
	words     table
	positions table
	firstPos  int // the position the first token takes
	segment   []float32
	norm      layerNorm
	layers    []encoderLayer
	dim       int
	heads     int
	hidden    int
	vocab     int
	maxTokens int
}

type encoderLayer struct {
	query, key, value, attended linear
	attendedNorm                layerNorm
	widen, narrow               linear
	outNorm                     layerNorm
}

// config is the part of a model's config.json that shapes the network.
type config struct {
	ModelType  string  `json:"model_type"`
	Dim        int     `json:"hidden_size"`
	Layers     int     `json:"num_hidden_layers"`
	Heads      int     `json:"num_attention_heads"`
	Hidden     int     `json:"intermediate_size"`
	Positions  int     `json:"max_position_embeddings"`
	Vocab      int     `json:"vocab_size"`
	Segments   int     `json:"type_vocab_size"`
	Eps        float64 `json:"layer_norm_eps"`
	Activation string  `json:"hidden_act"`
	PosKind    string  `json:"position_embedding_type"`
}

func (c config) check() error {
	minPos := 2
	if c.ModelType == "xlm-roberta" {
		minPos = robertaPad + 3 // robertaPad+1 skipped, plus at least BOS + EOS
	}
	switch {
	case c.ModelType != "bert" && c.ModelType != "xlm-roberta":
		return fmt.Errorf("model type %q is not supported", c.ModelType)
	case c.Activation != "gelu":
		return fmt.Errorf("activation %q is not supported", c.Activation)
	case c.PosKind != "" && c.PosKind != "absolute":
		return fmt.Errorf("position embedding %q is not supported", c.PosKind)
	case c.Dim <= 0 || c.Layers <= 0 || c.Heads <= 0 || c.Hidden <= 0 || c.Positions < minPos || c.Vocab <= 0 || c.Segments <= 0 || c.Dim%c.Heads != 0 || c.Eps < 0 || math.IsNaN(c.Eps) || math.IsInf(c.Eps, 0):
		return errors.New("its dimensions make no network")
	}
	return nil
}

func openEncoder(dir string) (*encoder, error) {
	var c config
	body, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &c); err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}
	w, err := openWeights(filepath.Join(dir, "model.safetensors"))
	if err != nil {
		return nil, err
	}
	e, err := buildEncoder(w, c)
	if err != nil {
		_ = w.unmap()
		return nil, err
	}
	return e, nil
}

func buildEncoder(w *weights, c config) (*encoder, error) {
	e := &encoder{w: w, dim: c.Dim, heads: c.Heads, hidden: c.Hidden, vocab: c.Vocab, maxTokens: c.Positions}
	if c.ModelType == "xlm-roberta" {
		e.firstPos = robertaPad + 1
		e.maxTokens -= e.firstPos
	}
	// The first failure is the one reported; the rest follow from it.
	var failed error
	floats := func(name string, shape ...int) []float32 {
		v, err := w.floats(name, shape...)
		if err != nil && failed == nil {
			failed = err
		}
		return v
	}
	rows := func(name string, n int) table {
		t, err := w.table(name, n, c.Dim)
		if err != nil && failed == nil {
			failed = err
		}
		return t
	}
	dense := func(name string, in, out int) linear {
		return linear{w: floats(name+".weight", out, in), b: floats(name+".bias", out), in: in, out: out}
	}
	norm := func(name string) layerNorm {
		return layerNorm{gain: floats(name+".weight", c.Dim), bias: floats(name+".bias", c.Dim), eps: c.Eps}
	}
	e.words = rows("embeddings.word_embeddings.weight", c.Vocab)
	e.positions = rows("embeddings.position_embeddings.weight", c.Positions)
	if segments := floats("embeddings.token_type_embeddings.weight", c.Segments, c.Dim); segments != nil {
		e.segment = segments[:c.Dim]
	}
	e.norm = norm("embeddings.LayerNorm")
	for i := range c.Layers {
		at := fmt.Sprintf("encoder.layer.%d.", i)
		e.layers = append(e.layers, encoderLayer{
			query:        dense(at+"attention.self.query", c.Dim, c.Dim),
			key:          dense(at+"attention.self.key", c.Dim, c.Dim),
			value:        dense(at+"attention.self.value", c.Dim, c.Dim),
			attended:     dense(at+"attention.output.dense", c.Dim, c.Dim),
			attendedNorm: norm(at + "attention.output.LayerNorm"),
			widen:        dense(at+"intermediate.dense", c.Dim, c.Hidden),
			narrow:       dense(at+"output.dense", c.Hidden, c.Dim),
			outNorm:      norm(at + "output.LayerNorm"),
		})
	}
	if failed != nil {
		return nil, failed
	}
	return e, nil
}

// run reads the tokens and returns one row of dim numbers for each, using up
// to workers goroutines.
func (e *encoder) run(ids []int32, workers int) []float32 {
	n, d := len(ids), e.dim
	x := make([]float32, n*d)
	pos := make([]float32, d)
	for i, id := range ids {
		r := x[i*d : (i+1)*d]
		if int(id) >= e.vocab { // a vocabulary file longer than the network's table
			id = 0
		}
		e.words.row(r, int(id))
		e.positions.row(pos, e.firstPos+i)
		for j := range r {
			r[j] += pos[j] + e.segment[j]
		}
	}
	e.norm.apply(x)

	// Attention works head by head, so the queries, keys and values are kept
	// that way: one matrix per head, tokens as rows. The values are turned on
	// their side, which makes mixing them a product of long rows too.
	q, k, v := make([]float32, n*d), make([]float32, n*d), make([]float32, n*d)
	size := d / e.heads
	for i := range e.layers {
		l := &e.layers[i]
		split(n, workers, func(lo, hi int) {
			rows, y := x[lo*d:hi*d], make([]float32, (hi-lo)*d)
			byHead := func(to []float32) {
				for h := range e.heads {
					for t := lo; t < hi; t++ {
						copy(to[(h*n+t)*size:(h*n+t+1)*size], y[(t-lo)*d+h*size:])
					}
				}
			}
			l.query.into(y, rows)
			byHead(q)
			l.key.into(y, rows)
			byHead(k)
			l.value.into(y, rows)
			for t := lo; t < hi; t++ {
				for j, a := range y[(t-lo)*d : (t-lo+1)*d] {
					v[j*n+t] = a
				}
			}
		})
		// The rest needs only a token's own row and every token's key and
		// value, so each worker takes its rows through to the layer's end.
		split(n, workers, func(lo, hi int) {
			rows := x[lo*d : hi*d]
			mixed := make([]float32, len(rows))
			e.attend(mixed, q, k, v, lo, hi, n)
			out := make([]float32, len(rows))
			l.attended.into(out, mixed)
			addTo(rows, out)
			l.attendedNorm.apply(rows)
			wide := make([]float32, (hi-lo)*e.hidden)
			l.widen.into(wide, rows)
			gelu(wide)
			l.narrow.into(out, wide)
			addTo(rows, out)
			l.outNorm.apply(rows)
		})
	}
	return x
}

// attend writes, for tokens lo to hi of n, the values of all tokens mixed by
// how well each one's key answers the token's query, head by head.
func (e *encoder) attend(out, q, k, v []float32, lo, hi, n int) {
	d, size := e.dim, e.dim/e.heads
	scale := float32(1 / math.Sqrt(float64(size)))
	share, mixed := make([]float32, (hi-lo)*n), make([]float32, (hi-lo)*size)
	for h := range e.heads {
		mulInto(share, q[(h*n+lo)*size:(h*n+hi)*size], k[h*n*size:(h+1)*n*size], hi-lo, size, n)
		for i := range hi - lo {
			r := share[i*n : (i+1)*n]
			for j := range r {
				r[j] *= scale
			}
			softmax(r)
		}
		mulInto(mixed, share, v[h*size*n:(h+1)*size*n], hi-lo, n, size)
		for i := range hi - lo {
			copy(out[i*d+h*size:], mixed[i*size:(i+1)*size])
		}
	}
}

// split runs fn over n rows in up to workers contiguous parts at once. The
// parts are whole blocks of the matrix kernel, which is slower on what is left.
func split(n, workers int, fn func(lo, hi int)) {
	const block = 4
	parts := min(workers, (n+block-1)/block)
	if parts <= 1 {
		fn(0, n)
		return
	}
	var wg sync.WaitGroup
	blocks := (n + block - 1) / block
	for p := 1; p < parts; p++ {
		lo, hi := p*blocks/parts*block, min(n, (p+1)*blocks/parts*block)
		wg.Go(func() { fn(lo, hi) })
	}
	fn(0, min(n, blocks/parts*block))
	wg.Wait()
}

// each runs fn for 0 to n-1, up to workers at once, each taking the next.
func each(n, workers int, fn func(i int)) {
	var next atomic.Int64
	work := func() {
		for i := int(next.Add(1)) - 1; i < n; i = int(next.Add(1)) - 1 {
			fn(i)
		}
	}
	var wg sync.WaitGroup
	for range min(workers, n) - 1 {
		wg.Go(work)
	}
	work()
	wg.Wait()
}
