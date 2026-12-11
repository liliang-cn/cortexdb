package cortexdb

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

// StepGovernance attaches structured compliance metadata to an execution graph
// step node so audits can run directly as graph queries.
type StepGovernance struct {
	AccessRole          string   `json:"access_role,omitempty"`
	DataSources         []string `json:"data_sources,omitempty"`
	PIIAccessed         bool     `json:"pii_accessed,omitempty"`
	HumanReviewRequired bool     `json:"human_review_required,omitempty"`
	RetentionPolicy     string   `json:"retention_policy,omitempty"`
}

// SubgraphPolicy defines fine-grained subgraph-level RBAC with security
// transparency: denied node types and edge types are invisible during traversal
// and lookup, and denied properties are stripped before returning nodes.
type SubgraphPolicy struct {
	AllowNodeTypes     []string            `json:"allow_node_types,omitempty"`
	DenyNodeTypes      []string            `json:"deny_node_types,omitempty"`
	AllowEdgeTypes     []string            `json:"allow_edge_types,omitempty"`
	DenyEdgeTypes      []string            `json:"deny_edge_types,omitempty"`
	DenyReadProperties map[string][]string `json:"deny_read_properties,omitempty"` // nodeType or "*" -> hidden property keys
}

type subgraphPolicyCtxKey struct{}

// WithSubgraphPolicy attaches a SubgraphPolicy to ctx so graph traversals and
// node sanitization enforce fine-grained RBAC transparently.
func WithSubgraphPolicy(ctx context.Context, p *SubgraphPolicy) context.Context {
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, subgraphPolicyCtxKey{}, p)
}

// SubgraphPolicyFromContext retrieves the active SubgraphPolicy from ctx, or nil.
func SubgraphPolicyFromContext(ctx context.Context) *SubgraphPolicy {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(subgraphPolicyCtxKey{}).(*SubgraphPolicy)
	return p
}

// AllowsNode reports whether a node of nodeType is visible under p.
func (p *SubgraphPolicy) AllowsNode(nodeType string) bool {
	if p == nil {
		return true
	}
	if len(p.AllowNodeTypes) > 0 && !sliceContainsFold(p.AllowNodeTypes, nodeType) {
		return false
	}
	if len(p.DenyNodeTypes) > 0 && sliceContainsFold(p.DenyNodeTypes, nodeType) {
		return false
	}
	return true
}

// AllowsEdge reports whether an edge of edgeType may be traversed under p.
func (p *SubgraphPolicy) AllowsEdge(edgeType string) bool {
	if p == nil {
		return true
	}
	if len(p.AllowEdgeTypes) > 0 && !sliceContainsFold(p.AllowEdgeTypes, edgeType) {
		return false
	}
	if len(p.DenyEdgeTypes) > 0 && sliceContainsFold(p.DenyEdgeTypes, edgeType) {
		return false
	}
	return true
}

// SanitizeNode returns a shallow copy of node with any denied properties
// stripped according to DenyReadProperties, or nil if the node type itself is
// disallowed.
func (p *SubgraphPolicy) SanitizeNode(node *graph.GraphNode) *graph.GraphNode {
	if node == nil {
		return nil
	}
	if p == nil {
		return node
	}
	if !p.AllowsNode(node.NodeType) {
		return nil
	}
	if len(p.DenyReadProperties) == 0 || len(node.Properties) == 0 {
		return node
	}
	deny := map[string]bool{}
	for _, k := range p.DenyReadProperties["*"] {
		deny[strings.ToLower(k)] = true
	}
	for nt, keys := range p.DenyReadProperties {
		if strings.EqualFold(nt, node.NodeType) {
			for _, k := range keys {
				deny[strings.ToLower(k)] = true
			}
		}
	}
	if len(deny) == 0 {
		return node
	}
	cp := *node
	cp.Properties = make(map[string]any, len(node.Properties))
	for k, v := range node.Properties {
		if !deny[strings.ToLower(k)] {
			cp.Properties[k] = v
		}
	}
	return &cp
}

// SanitizeGraphNodes filters and masks a slice of graph nodes using any
// SubgraphPolicy attached to ctx.
func SanitizeGraphNodes(ctx context.Context, nodes []*graph.GraphNode) []*graph.GraphNode {
	p := SubgraphPolicyFromContext(ctx)
	if p == nil {
		return nodes
	}
	out := make([]*graph.GraphNode, 0, len(nodes))
	for _, n := range nodes {
		if clean := p.SanitizeNode(n); clean != nil {
			out = append(out, clean)
		}
	}
	return out
}

// ExecutionAuditRequest queries execution graph steps by governance metadata.
type ExecutionAuditRequest struct {
	AccessRole          string `json:"access_role,omitempty"`
	ModelID             string `json:"model_id,omitempty"`
	PIIAccessed         *bool  `json:"pii_accessed,omitempty"`
	HumanReviewRequired *bool  `json:"human_review_required,omitempty"`
	RetentionPolicy     string `json:"retention_policy,omitempty"`
	Since               string `json:"since,omitempty"`
	Until               string `json:"until,omitempty"`
	Limit               int    `json:"limit,omitempty"`
}

// ExecutionAuditRecord is one compliance-annotated execution step.
type ExecutionAuditRecord struct {
	RunID               string   `json:"run_id"`
	StepID              string   `json:"step_id"`
	Kind                string   `json:"kind"`
	Name                string   `json:"name"`
	Status              string   `json:"status"`
	ModelID             string   `json:"model_id,omitempty"`
	AccessRole          string   `json:"access_role,omitempty"`
	DataSources         []string `json:"data_sources,omitempty"`
	PIIAccessed         bool     `json:"pii_accessed"`
	HumanReviewRequired bool     `json:"human_review_required"`
	RetentionPolicy     string   `json:"retention_policy,omitempty"`
	Tokens              int64    `json:"tokens,omitempty"`
	CostUSD             float64  `json:"cost_usd,omitempty"`
	StartedAt           string   `json:"started_at,omitempty"`
}

// ExecutionAuditResponse returns matching compliance audit records.
type ExecutionAuditResponse struct {
	Count   int                    `json:"count"`
	Records []ExecutionAuditRecord `json:"records"`
}

// AuditExecutionGovernance queries the execution graph directly as a compliance
// artifact filtered by role, model, PII exposure, human review, and time range.
func (db *DB) AuditExecutionGovernance(ctx context.Context, req ExecutionAuditRequest) (*ExecutionAuditResponse, error) {
	var sinceT, untilT time.Time
	if s := strings.TrimSpace(req.Since); s != "" {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, fmt.Errorf("cortexdb: execution_audit: invalid since %q: %w", s, err)
		}
		sinceT = t
	}
	if u := strings.TrimSpace(req.Until); u != "" {
		t, err := time.Parse(time.RFC3339Nano, u)
		if err != nil {
			return nil, fmt.Errorf("cortexdb: execution_audit: invalid until %q: %w", u, err)
		}
		untilT = t
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 2000 {
		limit = 2000
	}

	runs, err := db.ListRuns(ctx, RunQuery{Limit: limit})
	if err != nil {
		return nil, fmt.Errorf("cortexdb: execution_audit: %w", err)
	}
	records := []ExecutionAuditRecord{}
	for _, run := range runs {
		steps, err := db.runSteps(ctx, run.ID)
		if err != nil {
			return nil, err
		}
		for _, st := range steps {
			var gov StepGovernance
			if st.Governance != nil {
				gov = *st.Governance
			}
			if req.AccessRole != "" && !strings.EqualFold(gov.AccessRole, req.AccessRole) {
				continue
			}
			if req.ModelID != "" && !strings.EqualFold(st.ModelID, req.ModelID) {
				continue
			}
			if req.PIIAccessed != nil && gov.PIIAccessed != *req.PIIAccessed {
				continue
			}
			if req.HumanReviewRequired != nil && gov.HumanReviewRequired != *req.HumanReviewRequired {
				continue
			}
			if req.RetentionPolicy != "" && !strings.EqualFold(gov.RetentionPolicy, req.RetentionPolicy) {
				continue
			}
			if !sinceT.IsZero() && !st.StartedAt.IsZero() && st.StartedAt.Before(sinceT) {
				continue
			}
			if !untilT.IsZero() && !st.StartedAt.IsZero() && st.StartedAt.After(untilT) {
				continue
			}
			records = append(records, ExecutionAuditRecord{
				RunID:               st.RunID,
				StepID:              st.ID,
				Kind:                st.Kind,
				Name:                st.Name,
				Status:              st.Status,
				ModelID:             st.ModelID,
				AccessRole:          gov.AccessRole,
				DataSources:         gov.DataSources,
				PIIAccessed:         gov.PIIAccessed,
				HumanReviewRequired: gov.HumanReviewRequired,
				RetentionPolicy:     gov.RetentionPolicy,
				Tokens:              st.Tokens,
				CostUSD:             st.CostUSD,
				StartedAt:           st.StartedAt.Format(time.RFC3339Nano),
			})
			if len(records) >= limit {
				break
			}
		}
		if len(records) >= limit {
			break
		}
	}
	return &ExecutionAuditResponse{Count: len(records), Records: records}, nil
}

// --- PII Pseudonymization & Subject Erasure ----------------------------------

func (db *DB) ensureIdentityStoreSchema(ctx context.Context) error {
	_, err := db.exec(ctx, `CREATE TABLE IF NOT EXISTS identity_store (
		uuid TEXT PRIMARY KEY,
		subject_key TEXT NOT NULL UNIQUE,
		pii_json TEXT NOT NULL,
		masked INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		masked_at TEXT
	)`)
	return err
}

// PseudonymizeRequest stores PII fields in the separated identity_store table
// and returns an opaque UUID token safe for storage in the knowledge graph.
type PseudonymizeRequest struct {
	SubjectKey string         `json:"subject_key"`
	PII        map[string]any `json:"pii"`
}

// PseudonymizeResponse returns the opaque pseudonym UUID for the subject.
type PseudonymizeResponse struct {
	UUID       string `json:"uuid"`
	SubjectKey string `json:"subject_key"`
	Created    bool   `json:"created"`
}

// PseudonymizeSubject maps a subject key + PII attributes into an opaque UUID
// stored outside the graph so soft erasure is O(1).
func (db *DB) PseudonymizeSubject(ctx context.Context, req PseudonymizeRequest) (*PseudonymizeResponse, error) {
	key := strings.TrimSpace(req.SubjectKey)
	if key == "" {
		return nil, fmt.Errorf("cortexdb: privacy_pseudonymize: subject_key is required")
	}
	if err := db.ensureIdentityStoreSchema(ctx); err != nil {
		return nil, fmt.Errorf("cortexdb: privacy_pseudonymize: schema: %w", err)
	}
	piiBytes, err := json.Marshal(req.PII)
	if err != nil {
		return nil, err
	}
	var existingUUID string
	if err := db.queryRow(ctx, `SELECT uuid FROM identity_store WHERE subject_key = ?`, key).Scan(&existingUUID); err == nil && existingUUID != "" {
		_, err = db.exec(ctx, `UPDATE identity_store SET pii_json = ?, masked = 0, masked_at = NULL WHERE uuid = ?`, string(piiBytes), existingUUID)
		if err != nil {
			return nil, err
		}
		return &PseudonymizeResponse{UUID: existingUUID, SubjectKey: key, Created: false}, nil
	}
	uid := "subj:" + generateID()
	_, err = db.exec(ctx, `INSERT INTO identity_store (uuid, subject_key, pii_json, masked, created_at) VALUES (?, ?, ?, 0, ?)`,
		uid, key, string(piiBytes), time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, fmt.Errorf("cortexdb: privacy_pseudonymize: insert: %w", err)
	}
	return &PseudonymizeResponse{UUID: uid, SubjectKey: key, Created: true}, nil
}

// EraseSubjectRequest performs right-to-erasure in "soft" mode (O(1) identity
// store masking leaving anonymous graph topology intact) or "hard" mode
// (scrubbing live graph, history tables, memories, documents, and recall logs).
type EraseSubjectRequest struct {
	UUID       string `json:"uuid,omitempty"`
	SubjectKey string `json:"subject_key,omitempty"`
	Mode       string `json:"mode,omitempty"` // "soft" (default) | "hard"
}

// EraseSubjectResponse reports what records were masked or permanently scrubbed.
type EraseSubjectResponse struct {
	UUID            string `json:"uuid,omitempty"`
	SubjectKey      string `json:"subject_key,omitempty"`
	Mode            string `json:"mode"`
	IdentityMasked  bool   `json:"identity_masked"`
	NodesDeleted    int    `json:"nodes_deleted,omitempty"`
	HistoryDeleted  int    `json:"history_deleted,omitempty"`
	MessagesDeleted int    `json:"messages_deleted,omitempty"`
	RecallScrubbed  int    `json:"recall_scrubbed,omitempty"`
}

// EraseSubject executes soft or hard erasure for a pseudonymized subject or node ID.
func (db *DB) EraseSubject(ctx context.Context, req EraseSubjectRequest) (*EraseSubjectResponse, error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "soft"
	}
	if mode != "soft" && mode != "hard" {
		return nil, fmt.Errorf("cortexdb: privacy_erase_subject: mode %q must be soft or hard", req.Mode)
	}
	if err := db.ensureIdentityStoreSchema(ctx); err != nil {
		return nil, err
	}

	uid := strings.TrimSpace(req.UUID)
	key := strings.TrimSpace(req.SubjectKey)
	if uid == "" && key == "" {
		return nil, fmt.Errorf("cortexdb: privacy_erase_subject: uuid or subject_key is required")
	}
	if uid == "" && key != "" {
		_ = db.queryRow(ctx, `SELECT uuid FROM identity_store WHERE subject_key = ?`, key).Scan(&uid)
	} else if key == "" && uid != "" {
		_ = db.queryRow(ctx, `SELECT subject_key FROM identity_store WHERE uuid = ?`, uid).Scan(&key)
	}

	resp := &EraseSubjectResponse{UUID: uid, SubjectKey: key, Mode: mode}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if mode == "soft" {
		if uid != "" {
			res, err := db.exec(ctx, `UPDATE identity_store SET pii_json = '{}', masked = 1, masked_at = ? WHERE uuid = ?`, now, uid)
			if err == nil {
				if n, _ := res.RowsAffected(); n > 0 {
					resp.IdentityMasked = true
				}
			}
		}
		return resp, nil
	}

	// Hard erasure: scrub identity_store, live graph, bitemporal history, messages, and recall_log.
	if uid != "" {
		if res, err := db.exec(ctx, `DELETE FROM identity_store WHERE uuid = ?`, uid); err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				resp.IdentityMasked = true
			}
		}
	}
	tokens := []string{}
	if uid != "" {
		tokens = append(tokens, uid)
	}
	if key != "" && key != uid {
		tokens = append(tokens, key)
	}
	for _, tok := range tokens {
		if res, err := db.exec(ctx, `DELETE FROM graph_edges WHERE from_node_id = ? OR to_node_id = ?`, tok, tok); err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				resp.NodesDeleted += int(n)
			}
		}
		if res, err := db.exec(ctx, `DELETE FROM graph_nodes WHERE id = ?`, tok); err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				resp.NodesDeleted += int(n)
			}
		}
		if res, err := db.exec(ctx, `DELETE FROM graph_edge_history WHERE from_node_id = ? OR to_node_id = ?`, tok, tok); err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				resp.HistoryDeleted += int(n)
			}
		}
		if res, err := db.exec(ctx, `DELETE FROM graph_node_history WHERE id = ?`, tok); err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				resp.HistoryDeleted += int(n)
			}
		}
		like := "%" + tok + "%"
		if res, err := db.exec(ctx, `DELETE FROM messages WHERE content LIKE ? OR metadata LIKE ?`, like, like); err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				resp.MessagesDeleted += int(n)
			}
		}
		if res, err := db.exec(ctx, `DELETE FROM recall_log WHERE query LIKE ?`, like); err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				resp.RecallScrubbed += int(n)
			}
		}
	}
	return resp, nil
}

// --- Per-Type Graph Retention Policies ---------------------------------------

// GraphRetentionRule defines differentiated retention per node_type with hub protection.
type GraphRetentionRule struct {
	NodeType        string `json:"node_type"`
	MaxAgeDays      int    `json:"max_age_days"`
	ExemptMinDegree int    `json:"exempt_min_degree,omitempty"` // protect anchor hubs with degree >= this floor
	Action          string `json:"action,omitempty"`            // "retract" (default) | "purge"
}

// GraphRetentionRequest applies differentiated retention rules across live graph nodes.
type GraphRetentionRequest struct {
	Rules  []GraphRetentionRule `json:"rules"`
	DryRun bool                 `json:"dry_run,omitempty"`
}

// GraphRetentionResponse summarizes nodes affected and hubs preserved.
type GraphRetentionResponse struct {
	Evaluated     int      `json:"evaluated"`
	AffectedCount int      `json:"affected_count"`
	HubsPreserved int      `json:"hubs_preserved"`
	AffectedIDs   []string `json:"affected_ids,omitempty"`
	DryRun        bool     `json:"dry_run,omitempty"`
}

// ApplyGraphRetention enforces per-node-type retention policies while preserving
// high-degree anchor hub nodes.
func (db *DB) ApplyGraphRetention(ctx context.Context, req GraphRetentionRequest) (*GraphRetentionResponse, error) {
	now := time.Now().UTC()
	resp := &GraphRetentionResponse{DryRun: req.DryRun}
	for _, rule := range req.Rules {
		nt := strings.TrimSpace(rule.NodeType)
		if nt == "" || rule.MaxAgeDays <= 0 {
			continue
		}
		action := strings.ToLower(strings.TrimSpace(rule.Action))
		if action == "" {
			action = "retract"
		}
		nodes, err := db.graph.ListNodes(ctx, &graph.GraphFilter{NodeTypes: []string{nt}})
		if err != nil {
			return nil, fmt.Errorf("cortexdb: graph_retention_apply: list %s: %w", nt, err)
		}
		cutoff := now.Add(-time.Duration(rule.MaxAgeDays) * 24 * time.Hour)
		var toProcess []string
		for _, n := range nodes {
			if n == nil {
				continue
			}
			resp.Evaluated++
			created := n.CreatedAt
			if created.IsZero() {
				if ts := propString(n.Properties, "created_at"); ts != "" {
					if parsed, ok := parseHealthTimestamp(ts); ok {
						created = parsed
					}
				}
			}
			if created.IsZero() || !created.Before(cutoff) {
				continue
			}
			if rule.ExemptMinDegree > 0 {
				if edges, err := db.graph.GetEdges(ctx, n.ID, "both"); err == nil && len(edges) >= rule.ExemptMinDegree {
					resp.HubsPreserved++
					continue
				}
			}
			toProcess = append(toProcess, n.ID)
		}
		resp.AffectedIDs = append(resp.AffectedIDs, toProcess...)
		if !req.DryRun && len(toProcess) > 0 {
			if action == "purge" {
				for _, id := range toProcess {
					_ = db.graph.DeleteNode(ctx, id)
				}
			} else {
				_, _, _ = db.graph.RetractNodes(ctx, toProcess)
			}
		}
	}
	sort.Strings(resp.AffectedIDs)
	resp.AffectedCount = len(resp.AffectedIDs)
	return resp, nil
}
