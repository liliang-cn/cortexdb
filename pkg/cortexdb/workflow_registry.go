package cortexdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
)

// The typed tool registry and the named policies: both versioned, both
// stored as data, so a run can say which contract and which rules it ran
// under and a later version changes nothing that already started.

var workflowNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// splitWorkflowRef reads "name" or "name@version".
func splitWorkflowRef(ref string) (string, int, error) {
	ref = strings.TrimSpace(ref)
	name, ver, found := strings.Cut(ref, "@")
	if !workflowNamePattern.MatchString(name) {
		return "", 0, fmt.Errorf("%q is not a name (letters, digits, _ . : -)", ref)
	}
	if !found {
		return name, 0, nil
	}
	v, err := strconv.Atoi(ver)
	if err != nil || v < 1 || strconv.Itoa(v) != ver {
		return "", 0, fmt.Errorf("%q: the version after @ is not a whole number from 1", ref)
	}
	return name, v, nil
}

// --- Schemas ---------------------------------------------------------------

// workflowSchemas caches compiled schemas by their text: a node's contract is
// checked on every claim and report.
var workflowSchemas sync.Map // string -> *jsonschema.Resolved

// compileWorkflowSchema compiles a JSON Schema given as a map.
func compileWorkflowSchema(schema map[string]any) (*jsonschema.Resolved, error) {
	text, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	if r, ok := workflowSchemas.Load(string(text)); ok {
		return r.(*jsonschema.Resolved), nil
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(text, &s); err != nil {
		return nil, fmt.Errorf("not a JSON Schema: %w", err)
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("not a JSON Schema: %w", err)
	}
	workflowSchemas.Store(string(text), resolved)
	return resolved, nil
}

// validateWorkflowValue checks a value against a schema. The value is read
// back as plain JSON first, so a Go struct or a json.Number is checked the
// way it will be stored.
func validateWorkflowValue(schema map[string]any, value any) error {
	if len(schema) == 0 {
		return nil
	}
	resolved, err := compileWorkflowSchema(schema)
	if err != nil {
		return err
	}
	text, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var plain any
	if err := json.Unmarshal(text, &plain); err != nil {
		return err
	}
	return resolved.Validate(plain)
}

// --- Tools -----------------------------------------------------------------

// RegisterWorkflowTool adds a tool to the registry, as a new version when the
// name is taken. The schemas are compiled now: a broken one is refused here,
// not at the first call.
func (db *DB) RegisterWorkflowTool(ctx context.Context, tool WorkflowTool) (WorkflowTool, error) {
	tool.Name = strings.TrimSpace(tool.Name)
	if !workflowNamePattern.MatchString(tool.Name) {
		return WorkflowTool{}, fmt.Errorf("cortexdb: register tool: %q is not a name (letters, digits, _ . : -)", tool.Name)
	}
	switch tool.Kind {
	case WorkflowToolAPI, WorkflowToolGraphWrite, WorkflowToolModel:
	default:
		return WorkflowTool{}, fmt.Errorf("cortexdb: register tool %s: kind %q: want api, graph_write or model", tool.Name, tool.Kind)
	}
	if tool.Effect == "" {
		tool.Effect = map[string]string{WorkflowToolAPI: WorkflowEffectExternal, WorkflowToolGraphWrite: WorkflowEffectWrite, WorkflowToolModel: WorkflowEffectRead}[tool.Kind]
	}
	switch tool.Effect {
	case WorkflowEffectRead, WorkflowEffectWrite, WorkflowEffectExternal:
	default:
		return WorkflowTool{}, fmt.Errorf("cortexdb: register tool %s: effect %q: want read, write or external", tool.Name, tool.Effect)
	}
	if len(tool.InputSchema) == 0 {
		return WorkflowTool{}, fmt.Errorf("cortexdb: register tool %s: an input schema is required", tool.Name)
	}
	if _, err := compileWorkflowSchema(tool.InputSchema); err != nil {
		return WorkflowTool{}, fmt.Errorf("cortexdb: register tool %s: input schema: %w", tool.Name, err)
	}
	if len(tool.OutputSchema) > 0 {
		if _, err := compileWorkflowSchema(tool.OutputSchema); err != nil {
			return WorkflowTool{}, fmt.Errorf("cortexdb: register tool %s: output schema: %w", tool.Name, err)
		}
	}
	tool.Cluster = strings.TrimSpace(tool.Cluster)
	tool.DataTrust = strings.ToLower(strings.TrimSpace(tool.DataTrust))
	switch tool.DataTrust {
	case "", WorkflowDataTrusted, WorkflowDataUntrusted:
	default:
		return WorkflowTool{}, fmt.Errorf("cortexdb: register tool %s: data_trust %q: want trusted or untrusted", tool.Name, tool.DataTrust)
	}
	tool.OperatesOn = normalizeCapabilityTargets(tool.OperatesOn)
	tool.Inputs = mergeCapabilityDataTypes(tool.Inputs, tool.InputSchema)
	tool.Outputs = mergeCapabilityDataTypes(tool.Outputs, tool.OutputSchema)
	err := db.workflowTx(ctx, func(t *wfTx) error {
		var latest sql.NullInt64
		if err := t.queryRow(ctx, `SELECT MAX(version) FROM workflow_tools WHERE name = ?`, tool.Name).Scan(&latest); err != nil {
			return err
		}
		tool.Version = int(latest.Int64) + 1
		tool.CreatedAt = t.now.Truncate(time.Millisecond)
		spec, err := json.Marshal(tool)
		if err != nil {
			return err
		}
		_, err = t.exec(ctx, `INSERT INTO workflow_tools (name, version, spec, created_ms) VALUES (?, ?, ?, ?)`,
			tool.Name, tool.Version, string(spec), t.now.UnixMilli())
		return err
	})
	if err != nil {
		return WorkflowTool{}, fmt.Errorf("cortexdb: register tool %s: %w", tool.Name, err)
	}
	if err := db.ProjectWorkflowToolCapability(ctx, tool); err != nil {
		return WorkflowTool{}, fmt.Errorf("cortexdb: register tool %s: %w", tool.Name, err)
	}
	return tool, nil
}

// GetWorkflowTool reads "name" (its latest version) or "name@version".
func (db *DB) GetWorkflowTool(ctx context.Context, ref string) (WorkflowTool, error) {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return WorkflowTool{}, err
	}
	return getWorkflowTool(ctx, db.queryRow, ref)
}

type rowQuerier func(ctx context.Context, q string, args ...any) *sql.Row

func getWorkflowTool(ctx context.Context, queryRow rowQuerier, ref string) (WorkflowTool, error) {
	name, version, err := splitWorkflowRef(ref)
	if err != nil {
		return WorkflowTool{}, fmt.Errorf("cortexdb: tool %w", err)
	}
	var spec string
	if version == 0 {
		err = queryRow(ctx, `SELECT spec FROM workflow_tools WHERE name = ? ORDER BY version DESC LIMIT 1`, name).Scan(&spec)
	} else {
		err = queryRow(ctx, `SELECT spec FROM workflow_tools WHERE name = ? AND version = ?`, name, version).Scan(&spec)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return WorkflowTool{}, fmt.Errorf("cortexdb: tool %s is not registered: %w", ref, errWorkflowNotFound)
	}
	if err != nil {
		return WorkflowTool{}, err
	}
	var tool WorkflowTool
	if err := json.Unmarshal([]byte(spec), &tool); err != nil {
		return WorkflowTool{}, fmt.Errorf("cortexdb: tool %s: %w", ref, err)
	}
	return tool, nil
}

// ListWorkflowTools lists the latest version of every registered tool, by
// name.
func (db *DB) ListWorkflowTools(ctx context.Context) ([]WorkflowTool, error) {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := db.query(ctx, `SELECT t.spec FROM workflow_tools t
		WHERE t.version = (SELECT MAX(version) FROM workflow_tools u WHERE u.name = t.name)
		ORDER BY t.name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	tools := []WorkflowTool{}
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		var tool WorkflowTool
		if err := json.Unmarshal([]byte(spec), &tool); err != nil {
			return nil, err
		}
		tools = append(tools, tool)
	}
	return tools, rows.Err()
}

// --- Policies --------------------------------------------------------------

// The built-in policies, version 0: always there, never saved over.
var builtinWorkflowPolicies = map[string]WorkflowPolicy{
	WorkflowSequential: {Name: WorkflowSequential, Mode: WorkflowSequential, Builtin: true,
		Description: "one ready node at a time, in declared order; a failure ends the instance"},
	WorkflowParallel: {Name: WorkflowParallel, Mode: WorkflowParallel, Builtin: true,
		Description: "every ready node at once; a failure ends the instance"},
	WorkflowReplanning: {Name: WorkflowReplanning, Mode: WorkflowReplanning, Builtin: true,
		Description: "every ready node at once; a reasoning node may rewrite the part of the graph that has not started"},
}

// normalizeWorkflowPolicy fills defaults and refuses what does not hold
// together.
func normalizeWorkflowPolicy(p WorkflowPolicy) (WorkflowPolicy, error) {
	switch p.Mode {
	case WorkflowSequential, WorkflowParallel, WorkflowReplanning:
	default:
		return p, fmt.Errorf("mode %q: want sequential, parallel or replanning", p.Mode)
	}
	if p.Order == "" {
		p.Order = "topological"
	}
	if p.Order != "topological" && p.Order != "priority" {
		return p, fmt.Errorf("order %q: want topological or priority", p.Order)
	}
	if p.MaxConcurrency < 0 || p.MaxAttempts < 0 || p.BackoffMS < 0 || p.LeaseMS < 0 || p.MaxRework < 0 || p.DeadlineMS < 0 {
		return p, fmt.Errorf("a count or a duration is negative")
	}
	if p.OnReworkExhausted != "" && p.OnReworkExhausted != WorkflowFailInstance && p.OnReworkExhausted != WorkflowContinuePartial {
		return p, fmt.Errorf("on_rework_exhausted %q: want fail_instance or continue_partial", p.OnReworkExhausted)
	}
	for kind, n := range p.KindConcurrency {
		if !isWorkflowKind(kind) || n < 0 {
			return p, fmt.Errorf("kind_concurrency %s=%d: want a node kind and a count from 0", kind, n)
		}
	}
	for kind, n := range p.KindAttempts {
		if !isWorkflowKind(kind) || n < 1 {
			return p, fmt.Errorf("kind_attempts %s=%d: want a node kind and a count from 1", kind, n)
		}
	}
	if p.MaxAttempts == 0 {
		p.MaxAttempts = 1
	}
	if p.LeaseMS == 0 {
		p.LeaseMS = 300_000
	}
	if p.OnFailure == "" {
		p.OnFailure = WorkflowFailInstance
	}
	if p.OnFailure != WorkflowFailInstance && p.OnFailure != WorkflowSkipDownstream {
		return p, fmt.Errorf("on_failure %q: want fail_instance or skip_downstream", p.OnFailure)
	}
	if p.OnValidationFail == "" {
		p.OnValidationFail = WorkflowFailInstance
	}
	if p.OnValidationFail != WorkflowFailInstance && p.OnValidationFail != WorkflowRework {
		return p, fmt.Errorf("on_validation_fail %q: want fail_instance or rework", p.OnValidationFail)
	}
	if p.OnValidationFail == WorkflowRework && p.MaxRework == 0 {
		p.MaxRework = 2
	}
	return p, nil
}

func isWorkflowKind(k string) bool {
	switch k {
	case WorkflowReasoning, WorkflowExecution, WorkflowDecision, WorkflowValidation:
		return true
	}
	return false
}

// SaveWorkflowPolicy saves a policy, as a new version when the name is taken.
// The names of the built-in policies are refused.
func (db *DB) SaveWorkflowPolicy(ctx context.Context, p WorkflowPolicy) (WorkflowPolicy, error) {
	p.Name = strings.TrimSpace(p.Name)
	if !workflowNamePattern.MatchString(p.Name) {
		return WorkflowPolicy{}, fmt.Errorf("cortexdb: save policy: %q is not a name", p.Name)
	}
	if _, builtin := builtinWorkflowPolicies[p.Name]; builtin {
		return WorkflowPolicy{}, fmt.Errorf("cortexdb: save policy: %s is a built-in policy; save yours under another name", p.Name)
	}
	p.Builtin = false
	normalized, err := normalizeWorkflowPolicy(p)
	if err != nil {
		return WorkflowPolicy{}, fmt.Errorf("cortexdb: save policy %s: %w", p.Name, err)
	}
	err = db.workflowTx(ctx, func(t *wfTx) error {
		var latest sql.NullInt64
		if err := t.queryRow(ctx, `SELECT MAX(version) FROM workflow_policies WHERE name = ?`, p.Name).Scan(&latest); err != nil {
			return err
		}
		normalized.Version = int(latest.Int64) + 1
		normalized.CreatedAt = t.now.Truncate(time.Millisecond)
		spec, err := json.Marshal(normalized)
		if err != nil {
			return err
		}
		_, err = t.exec(ctx, `INSERT INTO workflow_policies (name, version, spec, created_ms) VALUES (?, ?, ?, ?)`,
			normalized.Name, normalized.Version, string(spec), t.now.UnixMilli())
		return err
	})
	if err != nil {
		return WorkflowPolicy{}, fmt.Errorf("cortexdb: save policy %s: %w", p.Name, err)
	}
	return normalized, nil
}

// GetWorkflowPolicy reads "name" (its latest version) or "name@version". A
// built-in policy is version 0.
func (db *DB) GetWorkflowPolicy(ctx context.Context, ref string) (WorkflowPolicy, error) {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return WorkflowPolicy{}, err
	}
	return getWorkflowPolicy(ctx, db.queryRow, ref)
}

func getWorkflowPolicy(ctx context.Context, queryRow rowQuerier, ref string) (WorkflowPolicy, error) {
	if strings.TrimSpace(ref) == "" {
		ref = WorkflowSequential
	}
	name, version, err := splitWorkflowRef(strings.TrimSuffix(ref, "@0"))
	if err != nil {
		return WorkflowPolicy{}, fmt.Errorf("cortexdb: policy %w", err)
	}
	if p, ok := builtinWorkflowPolicies[name]; ok {
		if version != 0 {
			return WorkflowPolicy{}, fmt.Errorf("cortexdb: policy %s is built in and has no version %d", name, version)
		}
		return normalizeWorkflowPolicy(p)
	}
	var spec string
	if version == 0 {
		err = queryRow(ctx, `SELECT spec FROM workflow_policies WHERE name = ? ORDER BY version DESC LIMIT 1`, name).Scan(&spec)
	} else {
		err = queryRow(ctx, `SELECT spec FROM workflow_policies WHERE name = ? AND version = ?`, name, version).Scan(&spec)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return WorkflowPolicy{}, fmt.Errorf("cortexdb: policy %s is not saved: %w", ref, errWorkflowNotFound)
	}
	if err != nil {
		return WorkflowPolicy{}, err
	}
	var p WorkflowPolicy
	if err := json.Unmarshal([]byte(spec), &p); err != nil {
		return WorkflowPolicy{}, err
	}
	return p, nil
}

// ListWorkflowPolicies lists the built-in policies and the latest version of
// every saved one, by name.
func (db *DB) ListWorkflowPolicies(ctx context.Context) ([]WorkflowPolicy, error) {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return nil, err
	}
	out := []WorkflowPolicy{}
	for _, p := range builtinWorkflowPolicies {
		n, _ := normalizeWorkflowPolicy(p)
		out = append(out, n)
	}
	rows, err := db.query(ctx, `SELECT p.spec FROM workflow_policies p
		WHERE p.version = (SELECT MAX(version) FROM workflow_policies q WHERE q.name = p.name)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		var p WorkflowPolicy
		if err := json.Unmarshal([]byte(spec), &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, rows.Err()
}

// workflowPolicyRef is the pinned spelling of a policy.
func workflowPolicyRef(p WorkflowPolicy) string {
	if p.Builtin {
		return p.Name
	}
	return fmt.Sprintf("%s@%d", p.Name, p.Version)
}
