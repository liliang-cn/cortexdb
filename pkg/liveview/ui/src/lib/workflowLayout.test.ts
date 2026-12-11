import { describe, expect, it } from "vitest";
import type { WorkflowNodeState } from "@/api/workflows";
import { layoutWorkflowDag } from "./workflowLayout";

describe("layoutWorkflowDag", () => {
  it("layers parallel roots, downstream joins, branches, and validation rework edges", () => {
    const nodes: WorkflowNodeState[] = [
      { id: "gather", kind: "reasoning", state: "done", attempts: 1 },
      { id: "signals", kind: "execution", state: "done", attempts: 1 },
      { id: "diagnose", kind: "reasoning", after: ["gather", "signals"], state: "done", attempts: 2 },
      {
        id: "verify",
        kind: "validation",
        after: ["diagnose"],
        validates: ["diagnose"],
        redo_from: "diagnose",
        reworks: 1,
        state: "done",
        attempts: 2,
      },
      {
        id: "decide",
        kind: "decision",
        after: ["verify"],
        branches: { remediate: ["runbook"], escalate: ["page"] },
        branch: "remediate",
        state: "done",
        attempts: 1,
      },
      { id: "runbook", kind: "execution", after: ["decide"], state: "running", attempts: 1 },
      { id: "page", kind: "execution", after: ["decide"], state: "skipped", attempts: 0 },
    ];

    const layout = layoutWorkflowDag(nodes);
    expect(layout.nodes).toHaveLength(7);

    const byId = new Map(layout.nodes.map((n) => [n.node.id, n]));
    expect(byId.get("gather")?.layer).toBe(0);
    expect(byId.get("signals")?.layer).toBe(0);
    expect(byId.get("diagnose")?.layer).toBe(1);
    expect(byId.get("verify")?.layer).toBe(2);
    expect(byId.get("decide")?.layer).toBe(3);
    expect(byId.get("runbook")?.layer).toBe(4);
    expect(byId.get("page")?.layer).toBe(4);

    const rework = layout.edges.find((e) => e.kind === "rework");
    expect(rework).toBeDefined();
    expect(rework?.from).toBe("verify");
    expect(rework?.to).toBe("diagnose");
    expect(rework?.active).toBe(true);

    const taken = layout.edges.find((e) => e.from === "decide" && e.to === "runbook");
    const skipped = layout.edges.find((e) => e.from === "decide" && e.to === "page");
    expect(taken?.kind).toBe("branch");
    expect(taken?.active).toBe(true);
    expect(skipped?.active).toBe(false);
  });

  it("handles empty workflow graphs", () => {
    const layout = layoutWorkflowDag([]);
    expect(layout.nodes).toEqual([]);
    expect(layout.edges).toEqual([]);
    expect(layout.width).toBe(0);
  });
});
