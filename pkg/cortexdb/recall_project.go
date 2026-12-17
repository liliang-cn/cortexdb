package cortexdb

import (
	"context"
	"strings"
	"unicode"
)

const (
	// crossProjectScorePenalty downweights hits explicitly tagged with another
	// project when recall knows the active project and the query does not name
	// that other project.
	crossProjectScorePenalty = 0.55
)

// queryTemplateLabels are line-leading structural field names injected by
// hooks (e.g. "Project: linstor-gui", "Context: <last reply>"). Stripping the
// label prefix before entity extraction keeps generic field names like
// "Context" from becoming high-weight graph walk seeds while keeping the value
// after the colon intact.
var queryTemplateLabels = map[string]struct{}{
	"project":    {},
	"context":    {},
	"cwd":        {},
	"repo":       {},
	"repository": {},
	"workspace":  {},
	"session":    {},
	"branch":     {},
	"prompt":     {},
	"query":      {},
}

// stripQueryTemplateLabels removes known line-start "Label:" prefixes so
// entity extraction inspects the user's words and values, not hook headers.
func stripQueryTemplateLabels(query string) string {
	if !strings.Contains(query, ":") {
		return query
	}
	lines := strings.Split(query, "\n")
	changed := false
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		colon := strings.IndexByte(trimmed, ':')
		if colon <= 0 {
			continue
		}
		label := strings.ToLower(strings.TrimSpace(trimmed[:colon]))
		if _, ok := queryTemplateLabels[label]; ok {
			lines[i] = strings.TrimLeft(trimmed[colon+1:], " \t")
			changed = true
		}
	}
	if !changed {
		return query
	}
	return strings.Join(lines, "\n")
}

type recallProjectKey struct{}

// recallProjectScope carries the active session project for a recall so hits
// explicitly tagged with another project are isolated from pure graph hops and
// downweighted unless the query explicitly names that other project.
type recallProjectScope struct {
	raw        string
	key        string
	queryLower string
	tokens     map[string]struct{}
}

func withRecallProject(ctx context.Context, project, query string) context.Context {
	project = strings.TrimSpace(project)
	key := standingProjectKey(project)
	if key == "" {
		return ctx
	}
	if existing := recallProjectOf(ctx); existing != nil && existing.key == key {
		return ctx
	}
	stripped := stripQueryTemplateLabels(query)
	return context.WithValue(ctx, recallProjectKey{}, &recallProjectScope{
		raw:        project,
		key:        key,
		queryLower: strings.ToLower(stripped),
		tokens:     queryProjectTokenSet(stripped),
	})
}

func recallProjectOf(ctx context.Context) *recallProjectScope {
	if ctx == nil {
		return nil
	}
	ps, _ := ctx.Value(recallProjectKey{}).(*recallProjectScope)
	return ps
}

// isOtherProject reports whether recordProject explicitly names a different
// project (or comma/semicolon-separated list of projects) than the active
// recall project AND none of those projects were explicitly mentioned in the
// query. Records with no project tag (global facts/rules) return false.
func (p *recallProjectScope) isOtherProject(recordProject string) bool {
	if p == nil || p.key == "" {
		return false
	}
	rp := strings.TrimSpace(recordProject)
	if rp == "" {
		return false
	}
	parts := strings.FieldsFunc(rp, func(r rune) bool {
		return r == ',' || r == ';' || r == '|'
	})
	hasNamedProject := false
	for _, part := range parts {
		part = strings.TrimSpace(part)
		rk := standingProjectKey(part)
		if rk == "" {
			continue
		}
		hasNamedProject = true
		if rk == p.key || p.mentions(part, rk) {
			return false
		}
	}
	return hasNamedProject
}

func (p *recallProjectScope) mentions(rawProject, projectKey string) bool {
	if _, ok := p.tokens[projectKey]; ok {
		return true
	}
	// Non-ASCII project names (e.g. CJK) are not space-delimited; fall back to
	// substring matching on the stripped query.
	for _, r := range rawProject {
		if r > unicode.MaxASCII {
			return strings.Contains(p.queryLower, strings.ToLower(rawProject))
		}
	}
	return false
}

// queryProjectTokenSet extracts normalized identifier tokens (and adjacent
// token pairs) from query so "harness-rs", "harnessrs", and "harness rs" all
// match project key "harnessrs" without false-matching inside unrelated words.
func queryProjectTokenSet(query string) map[string]struct{} {
	words := make([]string, 0, 16)
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for _, r := range query {
		switch {
		case r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_'):
			cur.WriteRune(r)
		default:
			flush()
		}
	}
	flush()

	out := make(map[string]struct{}, len(words)*2)
	for i, w := range words {
		if k := standingProjectKey(w); k != "" {
			out[k] = struct{}{}
		}
		if i+1 < len(words) {
			if k := standingProjectKey(w + words[i+1]); k != "" {
				out[k] = struct{}{}
			}
		}
	}
	return out
}

func memoryProjectMeta(meta map[string]any) string {
	if meta == nil {
		return ""
	}
	s, _ := meta["project"].(string)
	return strings.TrimSpace(s)
}

func (db *DB) documentProjectMap(ctx context.Context, docIDs []string) map[string]string {
	if len(docIDs) == 0 {
		return nil
	}
	summaries, err := db.documentSummariesBatch(ctx, docIDs)
	out := make(map[string]string, len(docIDs))
	if err != nil {
		return out
	}
	for _, id := range docIDs {
		if id == "" {
			continue
		}
		if _, seen := out[id]; seen {
			continue
		}
		if doc := summaries[id]; doc != nil {
			out[id] = memoryProjectMeta(doc.Metadata)
		} else {
			out[id] = ""
		}
	}
	return out
}
