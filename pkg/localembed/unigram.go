package localembed

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"
)

// unigram is the SentencePiece tokenizer of the XLM-RoBERTa models: of all the
// ways to cut a text into pieces of the vocabulary, the one whose pieces are
// likeliest together. A space is part of the piece it precedes, written ▁.
type unigram struct {
	pieces  map[string]piece
	longest int     // bytes in the longest piece
	unknown float32 // score of a character no piece covers
	chars   charMap
}

type piece struct {
	id    int32
	score float32
}

// The ids XLM-RoBERTa puts before SentencePiece's own, which are shifted by
// one to make room.
const (
	robertaBOS = 0
	robertaEOS = 2
	robertaUNK = 3
	robertaPad = 1 // positions count from just after it
)

const spaceMark = "▁"

// newUnigram reads a sentencepiece.bpe.model file, a protocol buffer. The
// pieces point into data, which must not change.
func newUnigram(data []byte) (*unigram, error) {
	t := &unigram{pieces: make(map[string]piece, 1<<18)}
	lowest := float32(math.MaxFloat32)
	next := int32(0)
	err := eachField(data, func(num protowire.Number, body []byte, _ uint64) error {
		switch num {
		case 1: // pieces
			text, score, kind := "", float32(0), uint64(1)
			if err := eachField(body, func(num protowire.Number, b []byte, v uint64) error {
				switch num {
				case 1:
					text = unsafe.String(unsafe.SliceData(b), len(b))
				case 2:
					score = math.Float32frombits(uint32(v))
				case 3:
					kind = v
				}
				return nil
			}); err != nil {
				return err
			}
			id := next + 1
			next++
			if kind != 1 && kind != 4 || text == "" { // only normal and user-defined pieces match text
				return nil
			}
			t.pieces[text] = piece{id, score}
			t.longest = max(t.longest, len(text))
			lowest = min(lowest, score)
		case 3: // how the text is normalized first
			return eachField(body, func(num protowire.Number, b []byte, _ uint64) error {
				if num == 2 {
					return t.chars.parse(b)
				}
				return nil
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("sentencepiece model: %w", err)
	}
	if len(t.pieces) == 0 {
		return nil, errors.New("sentencepiece model: it holds no pieces")
	}
	t.unknown = lowest - 10
	return t, nil
}

// eachField calls fn for the fields of a protocol buffer message: body for a
// length-delimited one, v for a number.
func eachField(b []byte, fn func(num protowire.Number, body []byte, v uint64) error) error {
	for len(b) > 0 {
		num, kind, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		var body []byte
		var v uint64
		switch kind {
		case protowire.BytesType:
			body, n = protowire.ConsumeBytes(b)
		case protowire.VarintType:
			v, n = protowire.ConsumeVarint(b)
		case protowire.Fixed32Type:
			var f uint32
			f, n = protowire.ConsumeFixed32(b)
			v = uint64(f)
		default:
			n = protowire.ConsumeFieldValue(num, kind, b)
		}
		if n < 0 {
			return protowire.ParseError(n)
		}
		if err := fn(num, body, v); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

func (t *unigram) encode(text string, limit int) []int32 {
	ids := []int32{robertaBOS}
	// Words are independent — no piece has a space inside — so each is cut on
	// its own and a long text stops where the limit does.
	for word := range strings.FieldsSeq(t.chars.normalize(text)) {
		ids = t.cut(ids, spaceMark+word)
		if len(ids) >= limit {
			break
		}
	}
	if len(ids) > limit-1 {
		ids = ids[:limit-1]
	}
	return append(ids, robertaEOS)
}

// cut appends the likeliest pieces of a word (Viterbi's algorithm).
func (t *unigram) cut(ids []int32, word string) []int32 {
	type step struct {
		score float32
		from  int32 // where the piece ending here starts
		id    int32
	}
	best := make([]step, len(word)+1)
	for i := 1; i <= len(word); i++ {
		best[i].score = float32(math.Inf(-1))
	}
	for i := 0; i < len(word); {
		_, size := utf8.DecodeRuneInString(word[i:])
		covered := false
		for end := i + size; end <= len(word) && end-i <= t.longest; {
			if p, ok := t.pieces[word[i:end]]; ok {
				if s := best[i].score + p.score; s > best[end].score {
					best[end] = step{s, int32(i), p.id}
				}
				covered = covered || end == i+size
			}
			if end == len(word) {
				break
			}
			_, n := utf8.DecodeRuneInString(word[end:])
			end += n
		}
		if !covered {
			if s := best[i].score + t.unknown; s > best[i+size].score {
				best[i+size] = step{s, int32(i), robertaUNK}
			}
		}
		i += size
	}
	start := len(ids)
	for at := int32(len(word)); at > 0; at = best[at].from {
		id := best[at].id
		// Neighbouring unknown characters count as one.
		if id == robertaUNK && len(ids) > start && ids[len(ids)-1] == robertaUNK {
			continue
		}
		ids = append(ids, id)
	}
	for i, j := start, len(ids)-1; i < j; i, j = i+1, j-1 {
		ids[i], ids[j] = ids[j], ids[i]
	}
	return ids
}

// charMap is SentencePiece's precompiled normalization: full-width letters to
// plain ones, ligatures to their letters, odd spaces to a space. It is a trie
// of the sequences to replace, in the double-array form of the darts-clone
// library, and the replacements it leads to, each ended by a zero byte.
type charMap struct {
	trie []uint32
	text []byte
}

func (m *charMap) parse(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if len(b) < 4 {
		return errors.New("its character map is cut short")
	}
	size := binary.LittleEndian.Uint32(b)
	if uint64(size) > uint64(len(b)-4) || size%4 != 0 {
		return errors.New("its character map is damaged")
	}
	m.trie = make([]uint32, size/4)
	for i := range m.trie {
		m.trie[i] = binary.LittleEndian.Uint32(b[4+4*i:])
	}
	m.text = b[4+size:]
	return nil
}

func (m *charMap) normalize(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	for len(s) > 0 {
		if to, n := m.prefix(s); n > 0 {
			out.Write(to)
			s = s[n:]
			continue
		}
		r, n := utf8.DecodeRuneInString(s)
		out.WriteRune(r) // U+FFFD for a byte that is not UTF-8
		s = s[n:]
	}
	return out.String()
}

// prefix returns the replacement for the longest start of s the map knows, and
// how many bytes of s it replaces; 0 when there is none.
func (m *charMap) prefix(s string) (to []byte, n int) {
	if len(m.trie) == 0 {
		return nil, 0
	}
	offset := func(unit uint32) uint32 { return unit >> 10 << (unit & (1 << 9) >> 6) }
	at := offset(m.trie[0])
	value := uint32(0)
	for i := 0; i < len(s) && s[i] != 0; i++ {
		at ^= uint32(s[i])
		if int(at) >= len(m.trie) {
			break
		}
		unit := m.trie[at]
		if unit&(1<<31|0xff) != uint32(s[i]) {
			break
		}
		at ^= offset(unit)
		if int(at) >= len(m.trie) {
			break
		}
		if unit>>8&1 == 1 {
			value, n = m.trie[at]&(1<<31-1), i+1
		}
	}
	if n == 0 || int(value) >= len(m.text) {
		return nil, 0
	}
	to = m.text[value:]
	for i, c := range to {
		if c == 0 {
			return to[:i], n
		}
	}
	return to, n
}
