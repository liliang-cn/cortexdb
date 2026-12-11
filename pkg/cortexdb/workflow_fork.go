package cortexdb

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// WorkflowForkRequest creates a new executable workflow instance forked from a
// checkpointed node boundary of an existing instance. All ancestor nodes of
// FromNodeID that completed in the source instance retain their recorded
// outputs, branches, and verdicts; FromNodeID and all of its descendants are
// reset to pending so execution resumes cleanly from FromNodeID.
type WorkflowForkRequest struct {
	// SourceInstanceID is the existing instance to fork from.
	SourceInstanceID string `json:"source_instance_id"`
	// FromNodeID is the node boundary where re-execution begins.
	FromNodeID string `json:"from_node_id"`
	// ID names the forked instance (omit to generate one).
	ID string `json:"id,omitempty"`
	// InputOverrides optionally merges/replaces keys in the forked instance's input.
	InputOverrides map[string]any `json:"input_overrides,omitempty"`
	// Reason optionally records why the replay was forked and attaches it as
	// rework feedback on FromNodeID so the node knows what changed.
	Reason string `json:"reason,omitempty"`
}

// ForkWorkflowFromNode creates a new running workflow instance from a
// checkpointed node boundary of an existing instance (executable replay).
func (db *DB) ForkWorkflowFromNode(ctx context.Context, req WorkflowForkRequest) (WorkflowInstance, error) {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return WorkflowInstance{}, err
	}
	srcID := strings.TrimSpace(req.SourceInstanceID)
	fromNode := strings.TrimSpace(req.FromNodeID)
	if srcID == "" || fromNode == "" {
		return WorkflowInstance{}, fmt.Errorf("cortexdb: fork workflow: source_instance_id and from_node_id are required")
	}
	newID := strings.TrimSpace(req.ID)
	if newID == "" {
		newID = generateID()
	}
	if !workflowNamePattern.MatchString(newID) {
		return WorkflowInstance{}, fmt.Errorf("cortexdb: fork workflow: %q is not an instance id", newID)
	}

	err := db.workflowTx(ctx, func(t *wfTx) error {
		srcState, err := loadWFState(ctx, t, srcID)
		if err != nil {
			return err
		}
		if _, ok := srcState.byID[fromNode]; !ok {
			return fmt.Errorf("node %s is not in source instance %s: %w", fromNode, srcID, errWorkflowNotFound)
		}

		// Collect FromNodeID and all its descendants in the DAG.
		reset := map[string]bool{fromNode: true}
		for _, n := range srcState.nodes {
			if n.spec.ID != fromNode && srcState.anc[n.spec.ID][fromNode] {
				reset[n.spec.ID] = true
			}
		}

		// Clone input with optional overrides.
		forkInput := map[string]any{}
		for k, v := range srcState.inst.input {
			forkInput[k] = v
		}
		for k, v := range req.InputOverrides {
			forkInput[k] = v
		}

		now := t.now.UnixMilli()
		inst := &wfInstance{
			id:         newID,
			defID:      srcState.inst.defID,
			defVersion: srcState.inst.defVersion,
			policy:     srcState.inst.policy,
			status:     WorkflowInstanceRunning,
			revision:   0,
			input:      forkInput,
			runID:      "workflow-run:" + newID,
			created:    now,
			updated:    now,
		}
		inputText, err := marshalText(forkInput)
		if err != nil {
			return err
		}
		policyText, err := json.Marshal(inst.policy)
		if err != nil {
			return err
		}
		if _, err := t.exec(ctx, `INSERT INTO workflow_instances (id, definition_id, definition_version, policy, status, input, run_id, created_ms, updated_ms)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			newID, inst.defID, inst.defVersion, string(policyText), inst.status, inputText, inst.runID, now, now); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") || strings.Contains(err.Error(), "duplicate key") {
				return fmt.Errorf("instance %s already exists", newID)
			}
			return err
		}

		nodes := make([]*wfNode, len(srcState.nodes))
		for i, srcNode := range srcState.nodes {
			cloned := &wfNode{
				spec:   srcNode.spec,
				ord:    srcNode.ord,
				state:  WorkflowPending,
				passed: -1,
				fresh:  true,
			}
			if !reset[srcNode.spec.ID] {
				// Preserve completed/skipped/cancelled upstream state so ancestors are not re-executed.
				switch srcNode.state {
				case WorkflowDone, WorkflowSkipped, WorkflowCancelled:
					cloned.state = srcNode.state
					cloned.attempts = srcNode.attempts
					cloned.base = srcNode.base
					cloned.waiting = srcNode.waiting
					cloned.input = srcNode.input
					cloned.output = srcNode.output
					cloned.branch = srcNode.branch
					cloned.passed = srcNode.passed
					cloned.started = srcNode.started
					cloned.ended = srcNode.ended
				}
			} else if srcNode.spec.ID == fromNode && strings.TrimSpace(req.Reason) != "" {
				cloned.rework = map[string]any{
					"forked_from": srcID,
					"reason":      strings.TrimSpace(req.Reason),
				}
			}
			nodes[i] = cloned
		}

		s := newWFState(inst, nodes)
		s.emit(WorkflowObsInstanceStarted, "", 0, map[string]any{
			"workflow":    fmt.Sprintf("%s@%d", inst.defID, inst.defVersion),
			"policy":      workflowPolicyRef(inst.policy),
			"input":       forkInput,
			"forked_from": srcID,
			"from_node":   fromNode,
			"reason":      strings.TrimSpace(req.Reason),
		})
		s.advance(now)
		return saveWFState(ctx, t, s)
	})
	if err != nil {
		return WorkflowInstance{}, fmt.Errorf("cortexdb: fork workflow %s from %s: %w", srcID, fromNode, err)
	}
	return db.GetWorkflowInstance(ctx, newID)
}
