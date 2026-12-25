package localembed

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// tokenizer turns a text into the ids of a model's vocabulary, between the
// marks the model expects at either end, no more than limit of them.
type tokenizer interface {
	encode(text string, limit int) []int32
}

// wordPiece is BERT's tokenizer: the text is split at spaces, punctuation and
// Chinese characters, and each word into the longest pieces the vocabulary has.
type wordPiece struct {
	vocab         map[string]int32
	lower         bool
	cls, sep, unk int32
}

// longestWord is the length past which BERT gives a word up as unknown.
const longestWord = 100

func newWordPiece(vocab []byte, lower bool) (*wordPiece, error) {
	t := &wordPiece{vocab: make(map[string]int32, bytes.Count(vocab, []byte{'\n'})+1), lower: lower}
	lines := bufio.NewScanner(bytes.NewReader(vocab))
	for id := int32(0); lines.Scan(); id++ {
		t.vocab[strings.TrimRight(lines.Text(), "\r")] = id
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("vocabulary: %w", err)
	}
	for _, mark := range []struct {
		text string
		id   *int32
	}{{"[CLS]", &t.cls}, {"[SEP]", &t.sep}, {"[UNK]", &t.unk}} {
		id, ok := t.vocab[mark.text]
		if !ok {
			return nil, fmt.Errorf("the vocabulary has no %s", mark.text)
		}
		*mark.id = id
	}
	return t, nil
}

func (t *wordPiece) encode(text string, limit int) []int32 {
	ids := []int32{t.cls}
	t.words(text, func(word string) bool {
		ids = t.pieces(ids, word)
		return len(ids) < limit
	})
	if len(ids) > limit-1 {
		ids = ids[:limit-1]
	}
	return append(ids, t.sep)
}

// words calls yield for each word of the text until it returns false.
func (t *wordPiece) words(text string, yield func(string) bool) {
	if t.lower {
		// Accents come off with the case: decomposed, they are marks of their own.
		text = norm.NFD.String(text)
	}
	var word strings.Builder
	flush := func() bool {
		if word.Len() == 0 {
			return true
		}
		w := word.String()
		word.Reset()
		return yield(w)
	}
	for _, r := range text {
		switch {
		case unicode.IsSpace(r):
			if !flush() {
				return
			}
		case r == 0 || r == utf8.RuneError || unicode.In(r, unicode.C, unicode.Cn):
		case t.lower && unicode.Is(unicode.Mn, r):
		case isHan(r) || isPunct(r):
			if !flush() || !yield(string(r)) {
				return
			}
		default:
			if t.lower {
				r = unicode.ToLower(r)
			}
			word.WriteRune(r)
		}
	}
	flush()
}

// pieces appends a word's pieces, or the unknown mark when some part of it is
// not in the vocabulary.
func (t *wordPiece) pieces(ids []int32, word string) []int32 {
	if len(word) > longestWord && utf8.RuneCountInString(word) > longestWord {
		return append(ids, t.unk)
	}
	start := len(ids)
	var buf [2 + 4*longestWord]byte
	copy(buf[:], "##")
	for i := 0; i < len(word); {
		id, end := int32(-1), len(word)
		for ; end > i; end-- {
			if end < len(word) && !utf8.RuneStart(word[end]) {
				continue
			}
			var ok bool
			if i == 0 {
				id, ok = t.vocab[word[:end]]
			} else {
				id, ok = t.vocab[string(append(buf[:2], word[i:end]...))]
			}
			if ok {
				break
			}
			id = -1
		}
		if id < 0 {
			return append(ids[:start], t.unk)
		}
		ids = append(ids, id)
		i = end
	}
	return ids
}

// isHan reports the characters BERT sets apart as words of their own: the CJK
// ideograph blocks, not kana or hangul.
func isHan(r rune) bool {
	return r >= 0x4E00 && r <= 0x9FFF || r >= 0x3400 && r <= 0x4DBF ||
		r >= 0x20000 && r <= 0x2A6DF || r >= 0x2A700 && r <= 0x2B81F || r >= 0x2B920 && r <= 0x2CEAF ||
		r >= 0xF900 && r <= 0xFAFF || r >= 0x2F800 && r <= 0x2FA1F
}

func isPunct(r rune) bool {
	return r >= '!' && r <= '/' || r >= ':' && r <= '@' || r >= '[' && r <= '`' || r >= '{' && r <= '~' || unicode.IsPunct(r)
}
