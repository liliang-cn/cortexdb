import type { WorkflowNodeState } from "@/api/workflows";

export interface DagNodeLayout {
  node: WorkflowNodeState;
  layer: number;
  row: number;
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface DagEdgeLayout {
  id: string;
  from: string;
  to: string;
  kind: "dep" | "branch" | "rework";
  label?: string;
  active?: boolean;
  path: string;
}

export interface DagLayout {
  nodes: DagNodeLayout[];
  edges: DagEdgeLayout[];
  width: number;
  height: number;
}

const NODE_W = 196;
const NODE_H = 74;
const COL_GAP = 72;
const ROW_GAP = 28;
const PAD_X = 28;
const PAD_Y = 32;

/**
 * Computes a deterministic left-to-right layered DAG layout for a horizontal
 * workflow graph, including branch labels and curved validation rework edges.
 */
export function layoutWorkflowDag(nodes: readonly WorkflowNodeState[]): DagLayout {
  if (nodes.length === 0) {
    return { nodes: [], edges: [], width: 0, height: 0 };
  }

  const byId = new Map<string, WorkflowNodeState>();
  const order = new Map<string, number>();
  nodes.forEach((n, idx) => {
    byId.set(n.id, n);
    order.set(n.id, idx);
  });

  // Longest-path layering over `after` dependencies.
  const layerOf = new Map<string, number>();
  const visiting = new Set<string>();
  const computeLayer = (id: string): number => {
    const cached = layerOf.get(id);
    if (cached !== undefined) return cached;
    if (visiting.has(id)) return 0;
    visiting.add(id);
    const node = byId.get(id);
    let depth = 0;
    if (node?.after) {
      for (const dep of node.after) {
        if (byId.has(dep)) {
          depth = Math.max(depth, computeLayer(dep) + 1);
        }
      }
    }
    visiting.delete(id);
    layerOf.set(id, depth);
    return depth;
  };

  let maxLayer = 0;
  for (const n of nodes) {
    maxLayer = Math.max(maxLayer, computeLayer(n.id));
  }

  const columns: WorkflowNodeState[][] = Array.from({ length: maxLayer + 1 }, () => []);
  for (const n of nodes) {
    columns[layerOf.get(n.id) ?? 0]!.push(n);
  }
  for (const col of columns) {
    col.sort((a, b) => (order.get(a.id) ?? 0) - (order.get(b.id) ?? 0));
  }

  const maxRows = Math.max(...columns.map((c) => c.length), 1);
  const contentHeight = maxRows * NODE_H + (maxRows - 1) * ROW_GAP;

  const positioned = new Map<string, DagNodeLayout>();
  const nodeLayouts: DagNodeLayout[] = [];
  columns.forEach((col, colIdx) => {
    const colHeight = col.length * NODE_H + (col.length - 1) * ROW_GAP;
    const offsetY = PAD_Y + (contentHeight - colHeight) / 2;
    col.forEach((node, rowIdx) => {
      const item: DagNodeLayout = {
        node,
        layer: colIdx,
        row: rowIdx,
        x: PAD_X + colIdx * (NODE_W + COL_GAP),
        y: offsetY + rowIdx * (NODE_H + ROW_GAP),
        width: NODE_W,
        height: NODE_H,
      };
      positioned.set(node.id, item);
      nodeLayouts.push(item);
    });
  });

  // Collect branch lookup: (decisionId -> childId) => branch name.
  const branchLabel = new Map<string, { name: string; taken: boolean }>();
  for (const n of nodes) {
    if (!n.branches) continue;
    for (const [bName, targets] of Object.entries(n.branches)) {
      for (const target of targets) {
        branchLabel.set(`${n.id}->${target}`, {
          name: bName,
          taken: n.branch === bName,
        });
      }
    }
  }

  const edges: DagEdgeLayout[] = [];
  for (const n of nodes) {
    const dst = positioned.get(n.id);
    if (!dst) continue;
    for (const dep of n.after ?? []) {
      const src = positioned.get(dep);
      if (!src) continue;
      const b = branchLabel.get(`${dep}->${n.id}`);
      const x1 = src.x + src.width;
      const y1 = src.y + src.height / 2;
      const x2 = dst.x;
      const y2 = dst.y + dst.height / 2;
      const dx = Math.max(28, (x2 - x1) * 0.5);
      edges.push({
        id: `dep:${dep}->${n.id}`,
        from: dep,
        to: n.id,
        kind: b ? "branch" : "dep",
        label: b?.name,
        active: b ? b.taken : src.node.state === "done" && n.state !== "skipped",
        path: `M ${x1} ${y1} C ${x1 + dx} ${y1}, ${x2 - dx} ${y2}, ${x2} ${y2}`,
      });
    }

    // Rework back-edge from validation node to its redo_from (or first validated) node.
    if (n.kind === "validation") {
      const targetId = n.redo_from || n.validates?.[0];
      const redo = targetId ? positioned.get(targetId) : undefined;
      if (redo) {
        const x1 = dst.x + dst.width / 2;
        const y1 = dst.y + dst.height;
        const x2 = redo.x + redo.width / 2;
        const y2 = redo.y + redo.height;
        const bendY = Math.max(y1, y2) + 34;
        edges.push({
          id: `rework:${n.id}->${redo.node.id}`,
          from: n.id,
          to: redo.node.id,
          kind: "rework",
          label: n.reworks ? `rework ×${n.reworks}` : "rework",
          active: (n.reworks ?? 0) > 0,
          path: `M ${x1} ${y1} C ${x1} ${bendY}, ${x2} ${bendY}, ${x2} ${y2}`,
        });
      }
    }
  }

  const hasReworkEdge = edges.some((e) => e.kind === "rework");
  const width = PAD_X * 2 + (maxLayer + 1) * NODE_W + maxLayer * COL_GAP;
  const height = PAD_Y * 2 + contentHeight + (hasReworkEdge ? 38 : 0);

  return { nodes: nodeLayouts, edges, width, height };
}
