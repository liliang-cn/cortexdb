package cortexdb

// Deterministic vertical-graph verification for horizontal workflow validation
// nodes (Dual-Graph Architecture enhancement #1).
//
// A validation node may declare Checks (verify_claims, check_sources, shacl)
// evaluated against the vertical knowledge graph using its bound inputs. When
// AutoValidate is true, ClaimWorkflowNodes runs these checks in-process and
// reports the validation verdict automatically — zero LLM calls required —
// triggering rework back to the upstream reasoning node with exact structured
// failure reasons, or unblocking downstream nodes immediately on pass.

import (
	"context"
	"fmt"
	"strings"
)

const (
	WorkflowCheckVerifyClaims = "verify_claims"
	WorkflowCheckSources      = "check_sources"
	WorkflowCheckSHACL        = "shacl"
)

func isWorkflowGraphCheckKind(kind string) bool {
	switch kind {
	case WorkflowCheckVerifyClaims, WorkflowCheckSources, WorkflowCheckSHACL:
		return true
	}
	return false
}

// evaluateWorkflowGraphChecks executes every vertical-graph check declared on
// a validation node against its resolved input and returns an overall verdict
// plus structured details suitable for node output and rework feedback.
func (db *DB) evaluateWorkflowGraphChecks(ctx context.Context, checks []WorkflowGraphCheck, input map[string]any) (bool, map[string]any, error) {
	allPassed := true
	var failures []string
	results := make([]map[string]any, 0, len(checks))

	for i, check := range checks {
		args, err := renderWorkflowArgs(check.Args, map[string]any{"input": input})
		if err != nil {
			return false, nil, fmt.Errorf("check %d (%s): %w", i, check.Kind, err)
		}
		toolName := workflowMemoryReads[check.Kind]
		rawOut, err := db.callWorkflowMemoryTool(ctx, toolName, args)
		if err != nil {
			return false, nil, fmt.Errorf("check %d (%s): %w", i, check.Kind, err)
		}
		passed, checkFailures := interpretWorkflowGraphCheck(check, rawOut)
		if !passed {
			allPassed = false
			failures = append(failures, checkFailures...)
		}
		results = append(results, map[string]any{
			"index":    i,
			"kind":     check.Kind,
			"passed":   passed,
			"failures": checkFailures,
			"result":   rawOut,
		})
	}

	summary := map[string]any{
		"passed":   allPassed,
		"failures": failures,
		"checks":   results,
	}
	return allPassed, summary, nil
}

func interpretWorkflowGraphCheck(check WorkflowGraphCheck, rawOut any) (bool, []string) {
	m, _ := rawOut.(map[string]any)
	if m == nil {
		return false, []string{fmt.Sprintf("%s returned unexpected output", check.Kind)}
	}
	var failures []string
	switch check.Kind {
	case WorkflowCheckVerifyClaims:
		// VerifyClaimsResult has "verdicts": [{claim, status, reason, ...}]
		items, _ := m["verdicts"].([]any)
		for _, it := range items {
			row, _ := it.(map[string]any)
			if row == nil {
				continue
			}
			status, _ := row["status"].(string)
			reason, _ := row["reason"].(string)
			claimStr := formatClaimSummary(row["claim"])
			switch status {
			case "supported":
				continue
			case "absent":
				if check.AllowAbsent {
					continue
				}
				failures = append(failures, fmt.Sprintf("claim %s is absent (%s)", claimStr, firstNonEmpty(reason, "not found in graph")))
			default:
				failures = append(failures, fmt.Sprintf("claim %s is %s (%s)", claimStr, firstNonEmpty(status, "unsupported"), firstNonEmpty(reason, "contradicted by graph")))
			}
		}
	case WorkflowCheckSources:
		// CheckAgainstSourcesResponse has "results": [{holds, missing, sources_missing}]
		items, _ := m["results"].([]any)
		uncited := 0
		for idx, it := range items {
			row, _ := it.(map[string]any)
			if row == nil {
				continue
			}
			holds, _ := row["holds"].(bool)
			if !holds {
				uncited++
				missing := stringsFromAny(row["missing"])
				srcMissing := stringsFromAny(row["sources_missing"])
				switch {
				case len(srcMissing) > 0:
					failures = append(failures, fmt.Sprintf("sentence %d cites missing sources: %s", idx, strings.Join(srcMissing, ", ")))
				case len(missing) > 0:
					failures = append(failures, fmt.Sprintf("sentence %d has unsupported tokens: %s", idx, strings.Join(missing, ", ")))
				default:
					failures = append(failures, fmt.Sprintf("sentence %d does not hold against cited sources", idx))
				}
			}
		}
		if uncited <= check.MaxUncited {
			return true, nil
		}
	case WorkflowCheckSHACL:
		conforms, ok := m["conforms"].(bool)
		if ok && !conforms {
			if violations, _ := m["results"].([]any); len(violations) > 0 {
				for _, v := range violations {
					if vm, ok := v.(map[string]any); ok {
						msg, _ := vm["message"].(string)
						focus, _ := vm["focus_node"].(string)
						failures = append(failures, fmt.Sprintf("SHACL violation on %s: %s", firstNonEmpty(focus, "node"), firstNonEmpty(msg, "constraint failed")))
					}
				}
			}
			if len(failures) == 0 {
				failures = append(failures, "SHACL validation did not conform")
			}
		}
	}
	return len(failures) == 0, failures
}

func formatClaimSummary(raw any) string {
	cm, _ := raw.(map[string]any)
	if cm == nil {
		return "(claim)"
	}
	s, _ := cm["subject"].(string)
	r, _ := cm["relation"].(string)
	o, _ := cm["object"].(string)
	return strings.TrimSpace(fmt.Sprintf("%s -[%s]-> %s", s, r, o))
}
