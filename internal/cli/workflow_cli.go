package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// The workflow commands read the workflow graph store: the instances, one
// instance's nodes and where each stands, and its record. They go through the
// same tools as everything else, so they read the shared brain when one is
// configured.

func runWorkflowList(inv *invocation, args []string) int {
	vals, _ := parsedFlags(inv.cmd, args)
	callArgs := map[string]any{}
	if v := vals["--workflow"]; len(v) > 0 {
		callArgs["workflow"] = v[len(v)-1]
	}
	if v := vals["--status"]; len(v) > 0 {
		callArgs["status"] = v[len(v)-1]
	}
	return workflowCall(inv, "workflow list", "workflow_list", callArgs, func(w io.Writer, text string) error {
		var resp cortexdb.WorkflowInstancesResponse
		if err := json.Unmarshal([]byte(text), &resp); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "INSTANCE\tWORKFLOW\tSTATUS\tREVISION\tUPDATED")
		for _, s := range resp.Instances {
			fmt.Fprintf(tw, "%s\t%s@%d\t%s\t%d\t%s\n", s.ID, s.DefinitionID, s.DefinitionVersion, s.Status, s.Revision, s.UpdatedAt.Local().Format(time.DateTime))
		}
		return tw.Flush()
	})
}

func runWorkflowGet(inv *invocation, args []string) int {
	id := firstPositional(inv.cmd, args)
	return workflowCall(inv, "workflow get", "workflow_get", map[string]any{"instance_id": id}, func(w io.Writer, text string) error {
		var inst cortexdb.WorkflowInstance
		if err := json.Unmarshal([]byte(text), &inst); err != nil {
			return err
		}
		fmt.Fprintf(w, "%s  %s@%d  %s  policy %s  revision %d\n", inst.ID, inst.DefinitionID, inst.DefinitionVersion, inst.Status, inst.Policy.Name, inst.Revision)
		if inst.Error != "" {
			fmt.Fprintf(w, "error: %s\n", inst.Error)
		}
		fmt.Fprintln(w)
		tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "NODE\tKIND\tSTATE\tATTEMPTS\tDETAIL")
		for _, n := range inst.Nodes {
			detail := n.Waiting
			switch {
			case n.Branch != "":
				detail = "branch " + n.Branch
			case n.Passed != nil && *n.Passed:
				detail = "passed"
			case n.Passed != nil:
				detail = "did not pass"
			case n.Worker != "" && n.State == cortexdb.WorkflowRunning:
				detail = fmt.Sprintf("%s until %s", n.Worker, n.LeaseUntil.Local().Format(time.TimeOnly))
			}
			if n.Error != "" && n.State == cortexdb.WorkflowFailed {
				detail = n.Error
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", n.ID, n.Kind, n.State, n.Attempts, oneLine(detail, 100))
		}
		return tw.Flush()
	})
}

func runWorkflowLog(inv *invocation, args []string) int {
	vals, _ := parsedFlags(inv.cmd, args)
	callArgs := map[string]any{"instance_id": firstPositional(inv.cmd, args), "limit": 1000}
	if v := vals["--node"]; len(v) > 0 {
		callArgs["node_id"] = v[len(v)-1]
	}
	return workflowCall(inv, "workflow log", "workflow_observations", callArgs, func(w io.Writer, text string) error {
		var resp cortexdb.WorkflowObservationsResponse
		if err := json.Unmarshal([]byte(text), &resp); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
		for _, o := range resp.Observations {
			node := o.NodeID
			if node != "" && o.Attempt > 0 {
				node = fmt.Sprintf("%s#%d", node, o.Attempt)
			}
			data := ""
			if len(o.Data) > 0 {
				b, _ := json.Marshal(o.Data)
				data = string(b)
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", o.Seq, o.At.Local().Format("15:04:05.000"), o.Kind, node, oneLine(data, 120))
		}
		if resp.Next != 0 {
			fmt.Fprintf(tw, "…\tmore after seq %d\t\t\t\n", resp.Next)
		}
		return tw.Flush()
	})
}

// workflowCall calls a read tool and prints its result: as JSON under
// --format json, through render otherwise.
func workflowCall(inv *invocation, cmd, tool string, callArgs map[string]any, render func(io.Writer, string) error) int {
	return withTools(inv, cmd, func(ctx context.Context, s *toolSession) error {
		t, err := s.tool(ctx, tool)
		if err != nil {
			return err
		}
		if inv.json() {
			return callAndPrint(ctx, inv, s, t, callArgs, false)
		}
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: t.Name, Arguments: callArgs})
		if err != nil {
			return err
		}
		if !res.IsError && len(res.Content) == 1 {
			if tc, ok := res.Content[0].(*mcp.TextContent); ok {
				return render(inv.stdout, tc.Text)
			}
		}
		return printResult(inv, res)
	})
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}
