package cortexdb

import "time"

// The workflow graph store: the state half of an agent's harness.
//
// A workflow graph says what an agent should do; it does not run itself. The
// harness that runs it has six surfaces, and this store holds five of them for
// any runtime to drive (Agent-Go's cortexbridge.WorkflowRunner is one):
//
//  1. The workflow graph as inspectable state: a definition, an instance of it,
//     the state of every node, and every revision a replan made.
//  2. Advancement under a named policy: sequential, parallel or replanning
//     execution, with ordering, concurrency, retries, leases and gates, applied
//     in one transaction per claim or report.
//  3. A typed tool registry: every side effect a node causes (an API call, a
//     graph write, a model invocation) is a registered tool with an input and
//     an output schema, and a node may call only the tools it names.
//  4. A typed memory interface: what a node reads from and writes to the
//     knowledge graph and memory is declared on the node; reads are resolved
//     into its input when it is claimed, writes are applied when it reports.
//  5. A schema validator: every node's output is checked against its schema,
//     and every edge against the input contract of the node it feeds, when the
//     graph is saved or patched and again when the node reports.
//  6. An append-only observation record of every invocation, tool call, input,
//     output and timing, mirrored into the execution graph (execution.go).
//
// The runtime is the sixth part: it claims a ready node, makes the calls the
// node needs through the registry, and reports the result. The store calls
// nothing itself — no model, no API — so it holds the same with or without an
// embedder, on SQLite and on PostgreSQL.

// The kinds of workflow node.
const (
	// WorkflowReasoning is a node that thinks: a model call that produces a
	// plan, an analysis, an answer. Under the replanning policy mode it may
	// also hand back a patch to the rest of the graph.
	WorkflowReasoning = "reasoning"
	// WorkflowExecution is a node that acts through a tool.
	WorkflowExecution = "execution"
	// WorkflowDecision is a node that chooses one of its declared branches.
	WorkflowDecision = "decision"
	// WorkflowValidation is a node that checks the output of the nodes it
	// names; until it passes, nothing downstream of them runs.
	WorkflowValidation = "validation"
)

// The states of a node in an instance.
const (
	WorkflowPending    = "pending"    // waiting on its parents or a gate
	WorkflowReady      = "ready"      // claimable
	WorkflowRunning    = "running"    // leased to a worker
	WorkflowCommitting = "committing" // reported; its memory writes are being applied
	WorkflowDone       = "done"       // reported, writes applied
	WorkflowFailed     = "failed"     // out of attempts
	WorkflowSkipped    = "skipped"    // on a branch not taken, or below a failure the policy skips
	WorkflowCancelled  = "cancelled"  // removed by a replan, or the instance ended
)

// The states of an instance.
const (
	WorkflowInstanceRunning   = "running"
	WorkflowInstanceCompleted = "completed"
	WorkflowInstanceFailed    = "failed"
	WorkflowInstanceCancelled = "cancelled"
)

// The kinds of registered tool.
const (
	// WorkflowToolAPI is a call out of the process: HTTP, a shell, a service.
	WorkflowToolAPI = "api"
	// WorkflowToolGraphWrite is a write to a knowledge graph.
	WorkflowToolGraphWrite = "graph_write"
	// WorkflowToolModel is a model invocation.
	WorkflowToolModel = "model"
)

// The side-effect classes of a tool.
const (
	WorkflowEffectRead     = "read"     // changes nothing
	WorkflowEffectWrite    = "write"    // changes state the agent owns
	WorkflowEffectExternal = "external" // changes the world outside
)

// Data trust labels for Information Flow Control (IFC / taint tracking).
const (
	WorkflowDataTrusted   = "trusted"
	WorkflowDataUntrusted = "untrusted"
)

// The policy modes.
const (
	// WorkflowSequential fires one ready node at a time.
	WorkflowSequential = "sequential"
	// WorkflowParallel fires every ready node, up to the concurrency caps.
	WorkflowParallel = "parallel"
	// WorkflowReplanning fires like parallel, and lets a reasoning node
	// rewrite the part of the graph that has not started.
	WorkflowReplanning = "replanning"
)

// WorkflowTool is a registered tool: what a node may invoke, and the
// contract of its arguments and result.
type WorkflowTool struct {
	// Name and Version identify the tool. Registering a name again makes a
	// new version; a node pins the version it was saved against.
	Name    string `json:"name"`
	Version int    `json:"version,omitempty"`
	// Kind is api, graph_write or model.
	Kind        string `json:"kind"`
	Description string `json:"description,omitempty"`
	// InputSchema and OutputSchema are JSON Schemas of the arguments and the
	// result.
	InputSchema  map[string]any `json:"input_schema"`
	OutputSchema map[string]any `json:"output_schema,omitempty"`
	// Effect is read, write or external.
	Effect string `json:"effect,omitempty"`
	// OperatesOn lists entity/object types in the vertical knowledge graph that
	// this tool can inspect or mutate (e.g. ["Service", "Deployment"]).
	// Projected as Capability -[:OPERATES_ON]-> ObjectType in the vertical graph.
	OperatesOn []string `json:"operates_on,omitempty"`
	// RequiresApproval marks tools that require human or gate approval before
	// execution.
	RequiresApproval bool `json:"requires_approval,omitempty"`
	// Cluster groups functionally equivalent tools (e.g. "web_search",
	// "metrics_query") for trust-ranked failover and discovery.
	Cluster string `json:"cluster,omitempty"`
	// DataTrust declares the default trust label ("trusted" or "untrusted")
	// of data produced by this tool for Information Flow Control.
	DataTrust string `json:"data_trust,omitempty"`
	// Inputs maps input parameter names to semantic DataType names (e.g.
	// {"location": "ISO_3166_1_alpha_2"}). Properties declaring "x-data-type"
	// in InputSchema are also extracted automatically.
	Inputs map[string]string `json:"inputs,omitempty"`
	// Outputs maps output field names to semantic DataType names (e.g.
	// {"short_name": "ISO_3166_1_alpha_2"}). Properties declaring "x-data-type"
	// in OutputSchema are also extracted automatically.
	Outputs map[string]string `json:"outputs,omitempty"`
	// PreActionShapes is an optional SHACL shapes slice validated against
	// the knowledge graph before permitting this tool call.
	PreActionShapes []KnowledgeGraphTriple `json:"pre_action_shapes,omitempty"`
	// PostWriteShapes is an optional SHACL shapes slice validated after
	// a write tool executes.
	PostWriteShapes []KnowledgeGraphTriple `json:"post_write_shapes,omitempty"`
	CreatedAt       time.Time              `json:"created_at,omitzero"`
}

// WorkflowPolicy is a named, versioned rule set the graph advances under.
type WorkflowPolicy struct {
	Name        string `json:"name"`
	Version     int    `json:"version,omitempty"`
	Description string `json:"description,omitempty"`
	// Mode is sequential, parallel or replanning.
	Mode string `json:"mode"`
	// MaxConcurrency caps how many nodes run at once (0 = no cap; sequential
	// is always 1). KindConcurrency caps one kind of node.
	MaxConcurrency  int            `json:"max_concurrency,omitempty"`
	KindConcurrency map[string]int `json:"kind_concurrency,omitempty"`
	// Order is topological (the default: the order the nodes were declared
	// in, which the store checks is topological) or priority (a node's
	// Priority first, highest first, then that order).
	Order string `json:"order,omitempty"`
	// MaxAttempts is how many times a node may run before it fails for good
	// (default 1: no retry); KindAttempts overrides it for one kind.
	MaxAttempts  int            `json:"max_attempts,omitempty"`
	KindAttempts map[string]int `json:"kind_attempts,omitempty"`
	// BackoffMS is how long a failed node waits before it is ready again,
	// doubled on each attempt.
	BackoffMS int64 `json:"backoff_ms,omitempty"`
	// LeaseMS is how long a claim holds a node before another worker may
	// take it (default 300000, five minutes).
	LeaseMS int64 `json:"lease_ms,omitempty"`
	// OnFailure is what a node that fails for good does to the instance:
	// fail_instance (the default) ends it, skip_downstream skips what
	// depends on the node and lets the rest go on.
	OnFailure string `json:"on_failure,omitempty"`
	// OnValidationFail is what a failed validation does: fail_instance (the
	// default), or rework, which sends the work back to the node the
	// validation names in RedoFrom, at most MaxRework times.
	OnValidationFail string `json:"on_validation_fail,omitempty"`
	MaxRework        int    `json:"max_rework,omitempty"`
	// OnReworkExhausted controls what happens once MaxRework is spent:
	// fail_instance (default) ends the instance; continue_partial marks the
	// validation done (with passed=false) so downstream fallback/synthesis
	// nodes can still run on partial evidence.
	OnReworkExhausted string `json:"on_rework_exhausted,omitempty"`
	// DeadlineMS is an optional workflow-wide SLA latency budget in ms.
	DeadlineMS int64     `json:"deadline_ms,omitempty"`
	Builtin    bool      `json:"builtin,omitempty"`
	CreatedAt  time.Time `json:"created_at,omitzero"`
}

// The values of OnFailure, OnValidationFail and OnReworkExhausted.
const (
	WorkflowFailInstance    = "fail_instance"
	WorkflowSkipDownstream  = "skip_downstream"
	WorkflowRework          = "rework"
	WorkflowContinuePartial = "continue_partial"
)

// WorkflowCascadeTier defines one step in a threshold-based model
// cascade ladder (fast -> mid -> strong) attached to a workflow node.
type WorkflowCascadeTier struct {
	Model         string  `json:"model,omitempty"`
	Tier          string  `json:"tier,omitempty"`
	MinConfidence float64 `json:"min_confidence,omitempty"`
}

// WorkflowDefinition is a workflow graph as saved: the plan an instance is
// started from.
type WorkflowDefinition struct {
	ID          string `json:"id"`
	Version     int    `json:"version,omitempty"`
	Description string `json:"description,omitempty"`
	// Policy names the policy instances advance under: "name" (its latest
	// version, pinned when an instance starts) or "name@version". Default
	// sequential.
	Policy string `json:"policy,omitempty"`
	// InputSchema is the JSON Schema of the instance's input.
	InputSchema map[string]any `json:"input_schema,omitempty"`
	Nodes       []WorkflowNode `json:"nodes"`
	CreatedAt   time.Time      `json:"created_at,omitzero"`
}

// WorkflowNode is one node of a workflow graph.
type WorkflowNode struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Name says what the node does, in words.
	Name string `json:"name,omitempty"`
	// After lists the nodes this one depends on.
	After []string `json:"after,omitempty"`
	// Tools are the registered tools the node may call: "name" (pinned to
	// its latest version when the graph is saved) or "name@version".
	Tools []string `json:"tools,omitempty"`
	// InputSchema is the node's input contract (a JSON Schema of an object),
	// and OutputSchema the schema of what it reports.
	InputSchema  map[string]any `json:"input_schema,omitempty"`
	OutputSchema map[string]any `json:"output_schema,omitempty"`
	// Bind fills input properties from upstream: "input.<path>" is the
	// instance's input, "<node>.output.<path>" an ancestor's output ("<node>
	// .output" for all of it). Const fills them with literal values.
	Bind  map[string]string `json:"bind,omitempty"`
	Const map[string]any    `json:"const,omitempty"`
	// Memory is what the node reads and writes through the memory interface.
	Memory WorkflowMemory `json:"memory,omitzero"`
	// Branches, on a decision node, maps each branch to the nodes it starts.
	// Each of those must list the decision in After; the branches not taken
	// are skipped.
	Branches map[string][]string `json:"branches,omitempty"`
	// Validates, on a validation node, names the nodes it checks: nothing
	// that depends on them runs until it passes. RedoFrom names the node the
	// work goes back to when it fails under the rework policy (default: the
	// first node it validates).
	Validates []string `json:"validates,omitempty"`
	RedoFrom  string   `json:"redo_from,omitempty"`
	// Checks, on a validation node, are deterministic vertical-graph
	// verification rules (verify_claims, check_sources, shacl) evaluated
	// against the node's resolved input. When AutoValidate is true, Claim
	// evaluates Checks and reports the validation verdict automatically with
	// no LLM call, triggering rework on failure or unblocking downstream on
	// success.
	Checks       []WorkflowGraphCheck `json:"checks,omitempty"`
	AutoValidate bool                 `json:"auto_validate,omitempty"`
	// Priority orders ready nodes under the priority order, highest first.
	Priority int `json:"priority,omitempty"`
	// Thinking overrides per-node interleaved thinking (nil = runner default).
	Thinking *bool `json:"thinking,omitempty"`
	// Model pins this node to a specific specialist model ID.
	Model string `json:"model,omitempty"`
	// ModelTier selects a logical model tier (e.g. "fast", "mid", "strong").
	ModelTier string `json:"model_tier,omitempty"`
	// Cascade defines an ordered threshold-based model escalation ladder for this node.
	Cascade []WorkflowCascadeTier `json:"cascade,omitempty"`
	// MaxToolTurns enables a bounded interleaved reasoning + tool-calling loop
	// inside a reasoning node when > 0 and Tools are declared.
	MaxToolTurns int `json:"max_tool_turns,omitempty"`
	// BudgetMS sets a per-node latency budget in milliseconds.
	BudgetMS int64 `json:"budget_ms,omitempty"`
}

// WorkflowGraphCheck is one deterministic vertical-graph check attached to a
// validation node.
type WorkflowGraphCheck struct {
	// Kind is "verify_claims", "check_sources", or "shacl".
	Kind string `json:"kind"`
	// Args are passed to the underlying CortexDB verification tool after
	// rendering {{input.<path>}} templates.
	Args map[string]any `json:"args,omitempty"`
	// AllowAbsent (verify_claims only): when true, absent claims do not fail
	// the check and only contradicted claims fail it.
	AllowAbsent bool `json:"allow_absent,omitempty"`
	// MaxUncited (check_sources only): maximum unsupported sentences allowed
	// before failing (default 0).
	MaxUncited int `json:"max_uncited,omitempty"`
}

// WorkflowMemory is a node's declared reads and writes.
type WorkflowMemory struct {
	Reads  []WorkflowMemoryOp `json:"reads,omitempty"`
	Writes []WorkflowMemoryOp `json:"writes,omitempty"`
}

// WorkflowMemoryOp is one read or write. Args are the arguments of the
// CortexDB call it maps to; a string argument may hold {{input.<path>}} (the
// node's resolved input) and, in a write, {{output.<path>}} (what the node
// reported). A string that is one template whole takes the value's type.
type WorkflowMemoryOp struct {
	// Op is the operation. Reads: recall (knowledge_memory_recall), expand
	// (expand_graph), cypher (graph_cypher_query), find (find_nodes). Writes:
	// memory (memory_save), knowledge (knowledge_save), entities
	// (upsert_entities), relations (upsert_relations).
	Op   string         `json:"op"`
	Args map[string]any `json:"args,omitempty"`
	// As is the input property a read's result is placed under.
	As string `json:"as,omitempty"`
}

// WorkflowInstance is a running (or finished) workflow, read back whole.
type WorkflowInstance struct {
	ID                string         `json:"id"`
	DefinitionID      string         `json:"definition_id"`
	DefinitionVersion int            `json:"definition_version"`
	Policy            WorkflowPolicy `json:"policy"`
	Status            string         `json:"status"`
	// Revision counts the patches applied to the graph (0: as defined).
	Revision int                 `json:"revision"`
	Input    map[string]any      `json:"input,omitempty"`
	Error    string              `json:"error,omitempty"`
	Nodes    []WorkflowNodeState `json:"nodes"`
	// RunID is the instance's run in the execution graph.
	RunID     string    `json:"run_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// WorkflowNodeState is a node of an instance: its definition and where it
// stands.
type WorkflowNodeState struct {
	WorkflowNode
	State    string `json:"state"`
	Attempts int    `json:"attempts"`
	// Waiting says why a pending node is not ready, or why a node was
	// skipped or cancelled.
	Waiting string         `json:"waiting,omitempty"`
	Output  map[string]any `json:"output,omitempty"`
	Error   string         `json:"error,omitempty"`
	// Branch is the branch a decision took; Passed is a validation's verdict.
	Branch string `json:"branch,omitempty"`
	Passed *bool  `json:"passed,omitempty"`
	// Worker holds a running node's lease until LeaseUntil.
	Worker     string    `json:"worker,omitempty"`
	LeaseUntil time.Time `json:"lease_until,omitzero"`
	ReadyAt    time.Time `json:"ready_at,omitzero"`
	// AddedIn is the revision that added the node (0: the definition).
	AddedIn   int       `json:"added_in,omitempty"`
	StartedAt time.Time `json:"started_at,omitzero"`
	EndedAt   time.Time `json:"ended_at,omitzero"`
	// StepID is the node's current attempt in the execution graph.
	StepID string `json:"step_id,omitempty"`
	// Reworks counts the times this validation sent the work back; Rework,
	// on the node it went back to, says why.
	Reworks int            `json:"reworks,omitempty"`
	Rework  map[string]any `json:"rework,omitempty"`
}

// WorkflowClaimRequest asks for ready nodes to run.
type WorkflowClaimRequest struct {
	InstanceID string `json:"instance_id"`
	// Worker names who runs them; it holds their leases.
	Worker string `json:"worker"`
	// Max caps how many come back (default 1). The policy may give fewer.
	Max int `json:"max,omitempty"`
}

// WorkflowClaim is a node handed to a worker.
type WorkflowClaim struct {
	InstanceID string `json:"instance_id"`
	NodeID     string `json:"node_id"`
	Kind       string `json:"kind"`
	Name       string `json:"name,omitempty"`
	Attempt    int    `json:"attempt"`
	// Lease is the token every call about this attempt carries.
	Lease      string    `json:"lease"`
	LeaseUntil time.Time `json:"lease_until"`
	// Input is the node's input, resolved from its bindings and its memory
	// reads, and checked against its contract.
	Input map[string]any `json:"input"`
	// OutputSchema is the schema the report must meet.
	OutputSchema map[string]any `json:"output_schema,omitempty"`
	// Tools are the tools the node may call, with their schemas.
	Tools []WorkflowTool `json:"tools,omitempty"`
	// Branches are a decision's choices; Validates the nodes a validation
	// checks, with their outputs in Input under "validated".
	Branches  []string `json:"branches,omitempty"`
	Validates []string `json:"validates,omitempty"`
	// Replan is true when the policy lets this node return a patch.
	Replan bool `json:"replan,omitempty"`
	// Rework, when a validation sent the work back here, says which one and
	// why.
	Rework map[string]any `json:"rework,omitempty"`
	// Model routing, thinking, tool-loop, and SLA budget knobs copied
	// from the node spec and policy so the runtime needs no extra DB fetch.
	Thinking     *bool                 `json:"thinking,omitempty"`
	Model        string                `json:"model,omitempty"`
	ModelTier    string                `json:"model_tier,omitempty"`
	Cascade      []WorkflowCascadeTier `json:"cascade,omitempty"`
	MaxToolTurns int                   `json:"max_tool_turns,omitempty"`
	BudgetMS     int64                 `json:"budget_ms,omitempty"`
	DeadlineMS   int64                 `json:"deadline_ms,omitempty"`
}

// WorkflowClaimResponse is what a claim gave out, and why not more.
type WorkflowClaimResponse struct {
	Claims []WorkflowClaim `json:"claims"`
	Status string          `json:"status"`
	// Waiting says why nothing more was given: every node done, the
	// concurrency cap reached, nodes pending on their parents.
	Waiting string `json:"waiting,omitempty"`
}

// WorkflowReportRequest closes an attempt.
type WorkflowReportRequest struct {
	InstanceID string `json:"instance_id"`
	NodeID     string `json:"node_id"`
	Lease      string `json:"lease"`
	// Status is done (the default) or failed.
	Status string `json:"status,omitempty"`
	// Output is checked against the node's output schema.
	Output map[string]any `json:"output,omitempty"`
	Error  string         `json:"error,omitempty"`
	// Branch is a decision's choice; Passed and Reason a validation's
	// verdict.
	Branch string `json:"branch,omitempty"`
	Passed *bool  `json:"passed,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Patch, from a reasoning node under the replanning mode, rewrites the
	// part of the graph that has not started.
	Patch *WorkflowPatch `json:"patch,omitempty"`
	// Tokens, CostUSD, Confidence, ModelID and Escalations record what the
	// attempt cost, how sure it was, which model answered, and how many cascade
	// escalations occurred.
	Tokens      int64           `json:"tokens,omitempty"`
	CostUSD     float64         `json:"cost_usd,omitempty"`
	Confidence  *float64        `json:"confidence,omitempty"`
	ModelID     string          `json:"model_id,omitempty"`
	Escalations int             `json:"escalations,omitempty"`
	Governance  *StepGovernance `json:"governance,omitempty"`
}

// WorkflowPatch rewrites the nodes of an instance that have not started.
type WorkflowPatch struct {
	// Add are new nodes; Replace are new definitions of pending or ready
	// nodes; Cancel removes pending or ready nodes.
	Add     []WorkflowNode `json:"add,omitempty"`
	Replace []WorkflowNode `json:"replace,omitempty"`
	Cancel  []string       `json:"cancel,omitempty"`
	// Reason says why, in words.
	Reason string `json:"reason,omitempty"`
}

// WorkflowReportResponse is the instance after the report.
type WorkflowReportResponse struct {
	Status string `json:"status"`
	// Ready are the nodes the report made ready.
	Ready []string `json:"ready,omitempty"`
	// Revision is the graph's revision after a patch.
	Revision int `json:"revision"`
}

// WorkflowToolCallStart is a node about to call a tool: the arguments are
// checked before the side effect happens.
type WorkflowToolCallStart struct {
	InstanceID string         `json:"instance_id"`
	NodeID     string         `json:"node_id"`
	Lease      string         `json:"lease"`
	Tool       string         `json:"tool"`
	Args       map[string]any `json:"args,omitempty"`
}

// WorkflowToolCall is a call the store has accepted.
type WorkflowToolCall struct {
	CallID string       `json:"call_id"`
	Tool   WorkflowTool `json:"tool"`
	// Attempt is the attempt of the node the call belongs to.
	Attempt int `json:"attempt"`
}

// WorkflowToolCallEnd closes a tool call.
type WorkflowToolCallEnd struct {
	InstanceID string `json:"instance_id"`
	NodeID     string `json:"node_id"`
	Lease      string `json:"lease"`
	CallID     string `json:"call_id"`
	// Result is checked against the tool's output schema unless Error says
	// the call failed.
	Result     any     `json:"result,omitempty"`
	Error      string  `json:"error,omitempty"`
	DurationMS int64   `json:"duration_ms,omitempty"`
	Tokens     int64   `json:"tokens,omitempty"`
	CostUSD    float64 `json:"cost_usd,omitempty"`
}

// WorkflowObservation is one entry of an instance's append-only record.
type WorkflowObservation struct {
	Seq        int64          `json:"seq"`
	InstanceID string         `json:"instance_id"`
	At         time.Time      `json:"at"`
	Kind       string         `json:"kind"`
	NodeID     string         `json:"node_id,omitempty"`
	Attempt    int            `json:"attempt,omitempty"`
	Data       map[string]any `json:"data,omitempty"`
}

// The kinds of observation.
const (
	WorkflowObsInstanceStarted  = "instance_started"
	WorkflowObsInstanceFinished = "instance_finished"
	WorkflowObsNodeClaimed      = "node_claimed"
	WorkflowObsNodeReported     = "node_reported"
	WorkflowObsNodeRefused      = "report_refused"
	WorkflowObsLeaseExpired     = "lease_expired"
	WorkflowObsToolStarted      = "tool_started"
	WorkflowObsToolEnded        = "tool_ended"
	WorkflowObsToolRefused      = "tool_refused"
	WorkflowObsInputResolved    = "input_resolved"
	WorkflowObsMemoryRead       = "memory_read"
	WorkflowObsMemoryWrite      = "memory_write"
	WorkflowObsTransition       = "transition"
	WorkflowObsRevision         = "revision"
)
