package cortexdb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// MetadataFilter keeps the documents whose metadata it admits. It is the
// JSON object a caller sends: a node is either one boolean operator over
// other nodes ({"and": [...]}, {"or": [...]}, {"not": {...}}) or one
// comparison on one key ({"key": k, "eq": v}, "ne", "in": [...], "exists":
// true|false). Values compare as text: document writes store strings, which
// match exactly; a value another writer stored as a JSON number, boolean or
// object compares in the store's own text form, and a JSON null is absent.
//
// It is a plain object rather than a recursive struct so that every surface
// that reflects request types into a schema (MCP tools, memoryflow) sees an
// object, not a cycle.
//
// knowledge_search applies it to the passages a search may score, before any
// of them is ranked, so every retrieval lane and the fill of top_k see the
// same population. Memories ignore it.
type MetadataFilter map[string]any

// metadataNode is a MetadataFilter read and checked.
type metadataNode struct {
	And []metadataNode `json:"and,omitempty"`
	Or  []metadataNode `json:"or,omitempty"`
	Not *metadataNode  `json:"not,omitempty"`

	Key string `json:"key,omitempty"`
	// Eq keeps the documents whose value for Key is this one.
	Eq *string `json:"eq,omitempty"`
	// Ne keeps the documents whose value for Key is not this one, those
	// without the key included.
	Ne *string `json:"ne,omitempty"`
	// In keeps the documents whose value for Key is one of these.
	In []string `json:"in,omitempty"`
	// Exists keeps the documents that carry Key (true) or do not (false).
	Exists *bool `json:"exists,omitempty"`
}

const (
	metadataFilterMaxDepth  = 8
	metadataFilterMaxNodes  = 64
	metadataFilterMaxValues = 256
	metadataFilterMaxKey    = 64
)

// A key is a plain top-level name: no dot, which SQLite would read as a
// path, and no quote, since the dialects write the key into the SQL.
var metadataFilterKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Validate refuses a filter that is not one operator per node, uses a name
// other than and, or, not, key, eq, ne, in, exists, gives one of them a value
// of the wrong type, names a key outside [A-Za-z0-9_-], or exceeds the bounds.
// A nil filter is valid.
func (f MetadataFilter) Validate() error {
	_, err := f.parse()
	return err
}

// parse reads the filter into its tree and checks it; nil for no filter.
func (f MetadataFilter) parse() (*metadataNode, error) {
	// An empty object, like an absent one, is no constraint.
	if len(f) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return nil, fmt.Errorf("metadata filter: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var n metadataNode
	if err := dec.Decode(&n); err != nil {
		return nil, fmt.Errorf("metadata filter: %w", err)
	}
	// The decoder matches names in any case, drops a name given null or an
	// empty list, and reads a null in a list as "", without a word; refuse
	// those instead. raw has just been decoded, so it reads again.
	var tree any
	_ = json.Unmarshal(raw, &tree)
	if err := checkMembers(tree); err != nil {
		return nil, fmt.Errorf("metadata filter: %w", err)
	}
	var count metadataCount
	if err := n.validate(1, &count); err != nil {
		return nil, fmt.Errorf("metadata filter: %w", err)
	}
	return &n, nil
}

// metadataNames are the only names a node takes, spelled exactly.
var metadataNames = map[string]bool{"and": true, "or": true, "not": true, "key": true, "eq": true, "ne": true, "in": true, "exists": true}

// checkMembers refuses, anywhere in a filter, a name other than the
// metadataNames in their exact spelling, a null value and an empty list.
func checkMembers(v any) error {
	switch v := v.(type) {
	case nil:
		return errors.New("null is not a value")
	case []any:
		if len(v) == 0 {
			return errors.New("an empty list admits nothing; leave the name out")
		}
		for _, x := range v {
			if err := checkMembers(x); err != nil {
				return err
			}
		}
	case map[string]any:
		for name, x := range v {
			if !metadataNames[name] {
				return fmt.Errorf("unknown name %q", name)
			}
			if err := checkMembers(x); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	return nil
}

// metadataCount bounds a whole filter: its nodes and the values of all its
// in lists together.
type metadataCount struct{ nodes, values int }

func (f *metadataNode) validate(depth int, count *metadataCount) error {
	count.nodes++
	count.values += len(f.In)
	if depth > metadataFilterMaxDepth {
		return fmt.Errorf("at most %d levels", metadataFilterMaxDepth)
	}
	if count.nodes > metadataFilterMaxNodes {
		return fmt.Errorf("at most %d nodes", metadataFilterMaxNodes)
	}
	ops := 0
	for _, set := range []bool{len(f.And) > 0, len(f.Or) > 0, f.Not != nil, f.Eq != nil, f.Ne != nil, len(f.In) > 0, f.Exists != nil} {
		if set {
			ops++
		}
	}
	comparison := f.Eq != nil || f.Ne != nil || len(f.In) > 0 || f.Exists != nil
	if ops != 1 || (f.Key != "" && !comparison) {
		return errors.New("each node takes exactly one operator: and, or, not, or a key with one of eq, ne, in, exists")
	}
	if !comparison {
		for _, children := range [][]metadataNode{f.And, f.Or} {
			for i := range children {
				if err := children[i].validate(depth+1, count); err != nil {
					return err
				}
			}
		}
		if f.Not != nil {
			return f.Not.validate(depth+1, count)
		}
		return nil
	}
	if f.Key == "" {
		return errors.New("a comparison needs a key")
	}
	if len(f.Key) > metadataFilterMaxKey || !metadataFilterKey.MatchString(f.Key) {
		return fmt.Errorf("key %q: at most %d of A-Z a-z 0-9 _ -", f.Key, metadataFilterMaxKey)
	}
	if count.values > metadataFilterMaxValues {
		return fmt.Errorf("at most %d values in all", metadataFilterMaxValues)
	}
	return nil
}

// sql compiles a validated filter into a predicate on column, with its
// arguments in order. Every value is bound; the key, checked by Validate,
// is the only text written into the query.
func (f *metadataNode) sql(d sqldialect.Dialect, column string) (string, []any) {
	join := func(children []metadataNode, sep string) (string, []any) {
		parts := make([]string, len(children))
		var args []any
		for i := range children {
			p, a := children[i].sql(d, column)
			parts[i] = "(" + p + ")"
			args = append(args, a...)
		}
		return strings.Join(parts, sep), args
	}
	switch {
	case len(f.And) > 0:
		return join(f.And, " AND ")
	case len(f.Or) > 0:
		return join(f.Or, " OR ")
	case f.Not != nil:
		p, a := f.Not.sql(d, column)
		// A comparison on a missing key is NULL, and NOT NULL is NULL:
		// COALESCE makes the inner test false so its negation holds.
		return "NOT COALESCE((" + p + "), FALSE)", a
	}
	value := "CAST(" + d.JSONTextGuarded(column, f.Key) + " AS TEXT)"
	switch {
	case f.Eq != nil:
		return value + " = ?", []any{*f.Eq}
	case f.Ne != nil:
		return "(" + value + " IS NULL OR " + value + " <> ?)", []any{*f.Ne}
	case len(f.In) > 0:
		marks, args := sqlPlaceholders(f.In)
		return value + " IN (" + marks + ")", args
	case *f.Exists:
		return value + " IS NOT NULL", nil
	default:
		return value + " IS NULL", nil
	}
}

// requirePassageScope refuses a metadata filter where no passage scope holds
// it. knowledge_search builds that scope before it calls the lanes; a tool
// that reaches a lane without it would answer as if the filter were absent.
func requirePassageScope(ctx context.Context, filters *RetrievalFilters) error {
	if filters == nil || len(filters.Metadata) == 0 || pprScopeOf(ctx) != nil {
		return nil
	}
	return errors.New("filters.metadata is applied by knowledge_search; this tool does not take it")
}
