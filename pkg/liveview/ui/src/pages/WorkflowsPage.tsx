import { useCallback, useEffect, useMemo, useState } from "react";
import { Link } from "react-router";
import {
  AlertTriangle,
  ArrowUpRight,
  Brain,
  CheckCircle2,
  GitBranch,
  Layers,
  Loader2,
  Play,
  RefreshCw,
  ShieldCheck,
  Wrench,
  XCircle,
} from "lucide-react";
import {
  workflowsApi,
  type CapabilityRecord,
  type DualGraphTemplateSummary,
  type WorkflowDetail,
  type WorkflowInstanceSummary,
  type WorkflowNodeState,
  type WorkflowOverview,
} from "@/api/workflows";
import { Button } from "@/components/ui/button";
import { useText } from "@/lib/i18n";
import { cn } from "@/lib/utils";
import { layoutWorkflowDag, type DagNodeLayout } from "@/lib/workflowLayout";
import { WORKFLOWS_STRINGS, type WorkflowsText } from "@/lib/workflowsStrings";

type Tab = "runs" | "capabilities" | "templates";
type StatusFilter = "" | "running" | "done" | "failed";

function statusTone(state: string): string {
  switch (state) {
    case "done":
      return "border-emerald-500/40 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300";
    case "running":
      return "border-sky-500/45 bg-sky-500/12 text-sky-700 dark:text-sky-300";
    case "ready":
      return "border-amber-500/45 bg-amber-500/12 text-amber-700 dark:text-amber-300";
    case "failed":
      return "border-rose-500/45 bg-rose-500/12 text-rose-700 dark:text-rose-300";
    case "skipped":
    case "cancelled":
      return "border-border bg-muted/60 text-muted-foreground";
    default:
      return "border-border bg-muted/30 text-muted-foreground";
  }
}

function nodeStroke(state: string, selected: boolean): string {
  if (selected) return "stroke-primary";
  switch (state) {
    case "done":
      return "stroke-emerald-500/60";
    case "running":
      return "stroke-sky-500/75";
    case "ready":
      return "stroke-amber-500/70";
    case "failed":
      return "stroke-rose-500/75";
    default:
      return "stroke-border";
  }
}

function KindIcon({ kind, className }: { kind: string; className?: string }) {
  switch (kind) {
    case "reasoning":
      return <Brain className={className} />;
    case "execution":
      return <Play className={className} />;
    case "decision":
      return <GitBranch className={className} />;
    case "validation":
      return <ShieldCheck className={className} />;
    default:
      return <Layers className={className} />;
  }
}

function StateDot({ state }: { state: string }) {
  switch (state) {
    case "done":
      return <CheckCircle2 className="size-3.5 shrink-0 text-emerald-500" />;
    case "failed":
      return <XCircle className="size-3.5 shrink-0 text-rose-500" />;
    case "running":
      return <Loader2 className="size-3.5 shrink-0 animate-spin text-sky-500" />;
    default:
      return <span className={cn("inline-block size-2 shrink-0 rounded-full", state === "ready" ? "bg-amber-500" : "bg-muted-foreground/40")} />;
  }
}

function shortTime(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
}

function DagCanvas({
  nodes,
  selectedId,
  onSelect,
  autoCheckLabel,
}: {
  nodes: WorkflowNodeState[];
  selectedId: string | null;
  onSelect: (id: string) => void;
  autoCheckLabel: string;
}) {
  const layout = useMemo(() => layoutWorkflowDag(nodes), [nodes]);
  if (layout.nodes.length === 0) return null;

  return (
    <div className="overflow-auto rounded-lg border bg-muted/15 p-2">
      <svg
        width={layout.width}
        height={layout.height}
        viewBox={`0 0 ${layout.width} ${layout.height}`}
        className="block min-w-full"
      >
        <defs>
          <marker id="wf-arrow" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse">
            <path d="M 0 1.5 L 8.5 5 L 0 8.5 z" className="fill-muted-foreground/60" />
          </marker>
          <marker id="wf-arrow-active" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse">
            <path d="M 0 1.5 L 8.5 5 L 0 8.5 z" className="fill-emerald-500" />
          </marker>
          <marker id="wf-arrow-rework" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse">
            <path d="M 0 1.5 L 8.5 5 L 0 8.5 z" className="fill-amber-500" />
          </marker>
        </defs>

        {layout.edges.map((e) => {
          const isRework = e.kind === "rework";
          const marker = isRework ? "url(#wf-arrow-rework)" : e.active ? "url(#wf-arrow-active)" : "url(#wf-arrow)";
          return (
            <path
              key={e.id}
              d={e.path}
              fill="none"
              strokeWidth={e.active ? 2 : 1.4}
              strokeDasharray={isRework ? "5 4" : e.kind === "branch" && !e.active ? "4 4" : undefined}
              markerEnd={marker}
              className={cn(
                isRework
                  ? e.active
                    ? "stroke-amber-500"
                    : "stroke-amber-500/45"
                  : e.active
                    ? "stroke-emerald-500/80"
                    : "stroke-muted-foreground/40",
              )}
            />
          );
        })}

        {layout.nodes.map((item: DagNodeLayout) => {
          const n = item.node;
          const selected = selectedId === n.id;
          return (
            <g
              key={n.id}
              transform={`translate(${item.x}, ${item.y})`}
              onClick={() => onSelect(n.id)}
              className="cursor-pointer"
            >
              <rect
                width={item.width}
                height={item.height}
                rx={10}
                className={cn(
                  "fill-card transition-colors",
                  nodeStroke(n.state, selected),
                )}
                strokeWidth={selected ? 2.2 : 1.3}
              />
              <foreignObject width={item.width} height={item.height}>
                <div className="flex h-full flex-col justify-between px-3 py-2 text-left">
                  <div className="flex items-center justify-between gap-1.5">
                    <span className="inline-flex min-w-0 items-center gap-1.5 text-xs font-medium text-foreground">
                      <KindIcon kind={n.kind} className="size-3.5 shrink-0 text-muted-foreground" />
                      <span className="truncate font-mono">{n.id}</span>
                    </span>
                    <StateDot state={n.state} />
                  </div>
                  <div className="flex items-center justify-between gap-1 text-[11px] text-muted-foreground">
                    <span className="truncate">{n.kind}</span>
                    <div className="flex items-center gap-1">
                      {n.auto_validate && (
                        <span className="rounded bg-primary/12 px-1 py-0.5 text-[10px] font-medium text-primary">
                          {autoCheckLabel}
                        </span>
                      )}
                      {(n.reworks ?? 0) > 0 && (
                        <span className="rounded bg-amber-500/15 px-1 py-0.5 text-[10px] font-medium text-amber-700 dark:text-amber-300">
                          ×{n.reworks}
                        </span>
                      )}
                    </div>
                  </div>
                </div>
              </foreignObject>
            </g>
          );
        })}
      </svg>
    </div>
  );
}

function NodeInspector({
  node,
  verticalRefs,
  observations,
  t,
}: {
  node: WorkflowNodeState;
  verticalRefs: string[];
  observations: WorkflowDetail["observations"];
  t: WorkflowsText;
}) {
  const nodeObs = useMemo(() => observations.filter((o) => o.node_id === node.id), [observations, node.id]);

  return (
    <div className="flex flex-col gap-3 rounded-lg border bg-card p-3.5 text-sm">
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="flex items-center gap-1.5 font-mono text-sm font-semibold">
            <KindIcon kind={node.kind} className="size-4 text-muted-foreground" />
            <span className="truncate">{node.id}</span>
          </div>
          {node.name && <div className="mt-0.5 text-xs text-muted-foreground">{node.name}</div>}
        </div>
        <span className={cn("shrink-0 rounded-full border px-2 py-0.5 text-xs font-medium", statusTone(node.state))}>
          {node.state}
        </span>
      </div>

      <div className="grid grid-cols-2 gap-2 text-xs">
        <div className="rounded-md bg-muted/40 px-2.5 py-1.5">
          <div className="text-muted-foreground">{t.attempts}</div>
          <div className="font-mono font-medium">{node.attempts}</div>
        </div>
        <div className="rounded-md bg-muted/40 px-2.5 py-1.5">
          <div className="text-muted-foreground">{t.reworks}</div>
          <div className="font-mono font-medium">{node.reworks ?? 0}</div>
        </div>
      </div>

      {verticalRefs.length > 0 && (
        <div>
          <div className="mb-1.5 text-xs font-medium text-muted-foreground">{t.verticalLinks}</div>
          <div className="flex flex-wrap gap-1.5">
            {verticalRefs.map((ref) => (
              <div key={ref} className="inline-flex items-center gap-1 rounded-md border bg-muted/30 px-2 py-1 text-xs">
                <span className="max-w-44 truncate font-mono">{ref}</span>
                <Link
                  to={`/entity?id=${encodeURIComponent(ref)}`}
                  className="inline-flex items-center gap-0.5 text-primary hover:underline"
                  title={t.openEntity}
                >
                  {t.openEntity}
                  <ArrowUpRight className="size-3" />
                </Link>
                <span className="text-muted-foreground/50">·</span>
                <Link
                  to={`/?focus=${encodeURIComponent(ref)}`}
                  className="inline-flex items-center gap-0.5 text-primary hover:underline"
                  title={t.openGraph}
                >
                  {t.openGraph}
                </Link>
              </div>
            ))}
          </div>
        </div>
      )}

      {node.tools && node.tools.length > 0 && (
        <div>
          <div className="mb-1 text-xs font-medium text-muted-foreground">{t.tools}</div>
          <div className="flex flex-wrap gap-1.5">
            {node.tools.map((tool) => (
              <span key={tool} className="inline-flex items-center gap-1 rounded border bg-muted/30 px-2 py-0.5 font-mono text-xs">
                <Wrench className="size-3 text-muted-foreground" />
                {tool}
              </span>
            ))}
          </div>
        </div>
      )}

      {node.checks && node.checks.length > 0 && (
        <div>
          <div className="mb-1 text-xs font-medium text-muted-foreground">{t.checks}</div>
          <div className="flex flex-wrap gap-1.5">
            {node.checks.map((c, idx) => (
              <span key={`${c.kind}-${idx}`} className="inline-flex items-center gap-1 rounded border border-primary/30 bg-primary/10 px-2 py-0.5 font-mono text-xs text-primary">
                <ShieldCheck className="size-3" />
                {c.kind}
              </span>
            ))}
          </div>
        </div>
      )}

      {node.memory?.reads && node.memory.reads.length > 0 && (
        <div>
          <div className="mb-1 text-xs font-medium text-muted-foreground">{t.memoryReads}</div>
          <div className="flex flex-wrap gap-1.5">
            {node.memory.reads.map((r, i) => (
              <span key={`${r.op}-${i}`} className="rounded border bg-muted/30 px-2 py-0.5 font-mono text-xs">
                {r.op}{r.as ? ` → ${r.as}` : ""}
              </span>
            ))}
          </div>
        </div>
      )}

      {node.memory?.writes && node.memory.writes.length > 0 && (
        <div>
          <div className="mb-1 text-xs font-medium text-muted-foreground">{t.memoryWrites}</div>
          <div className="flex flex-wrap gap-1.5">
            {node.memory.writes.map((w, i) => (
              <span key={`${w.op}-${i}`} className="rounded border bg-muted/30 px-2 py-0.5 font-mono text-xs">
                {w.op}
              </span>
            ))}
          </div>
        </div>
      )}

      {node.rework && Object.keys(node.rework).length > 0 && (
        <div className="rounded-md border border-amber-500/40 bg-amber-500/10 p-2.5 text-xs">
          <div className="mb-1 flex items-center gap-1 font-medium text-amber-700 dark:text-amber-300">
            <AlertTriangle className="size-3.5" />
            {t.reworkReason}
          </div>
          <pre className="overflow-auto whitespace-pre-wrap font-mono text-[11px]">
            {JSON.stringify(node.rework, null, 2)}
          </pre>
        </div>
      )}

      {node.error && (
        <div className="rounded-md border border-rose-500/40 bg-rose-500/10 p-2.5 text-xs text-rose-700 dark:text-rose-300">
          <div className="mb-1 font-medium">{t.error}</div>
          <div className="font-mono">{node.error}</div>
        </div>
      )}

      {node.output && Object.keys(node.output).length > 0 && (
        <div>
          <div className="mb-1 text-xs font-medium text-muted-foreground">{t.output}</div>
          <pre className="max-h-52 overflow-auto rounded-md border bg-muted/30 p-2.5 font-mono text-[11px]">
            {JSON.stringify(node.output, null, 2)}
          </pre>
        </div>
      )}

      {nodeObs.length > 0 && (
        <div>
          <div className="mb-1 text-xs font-medium text-muted-foreground">
            {t.observations} ({nodeObs.length})
          </div>
          <div className="flex max-h-48 flex-col gap-1 overflow-auto">
            {nodeObs.map((o) => (
              <div key={o.seq} className="flex items-center justify-between rounded border bg-muted/20 px-2 py-1 font-mono text-[11px]">
                <span>{o.kind}</span>
                <span className="text-muted-foreground">{shortTime(o.at)}</span>
              </div>
            ))}
          </div>
        </div>
      )}
    </div>
  );
}

function CapabilitiesView({ items, t }: { items: CapabilityRecord[]; t: WorkflowsText }) {
  if (items.length === 0) {
    return <div className="rounded-lg border bg-card p-6 text-center text-sm text-muted-foreground">{t.noCapabilities}</div>;
  }
  return (
    <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
      {items.map((cap) => (
        <div key={cap.node_id} className="flex flex-col justify-between gap-2.5 rounded-lg border bg-card p-3.5">
          <div>
            <div className="flex items-center justify-between gap-2">
              <span className="truncate font-mono text-sm font-semibold">{cap.name}</span>
              <span
                className={cn(
                  "shrink-0 rounded-full border px-2 py-0.5 text-[11px] font-medium",
                  cap.requires_approval
                    ? "border-amber-500/45 bg-amber-500/12 text-amber-700 dark:text-amber-300"
                    : "border-emerald-500/40 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300",
                )}
              >
                {cap.requires_approval ? t.approvalRequired : t.safe}
              </span>
            </div>
            <div className="mt-1 flex items-center gap-1.5 font-mono text-xs text-muted-foreground">
              <span>{cap.kind}</span>
              <span>·</span>
              <span>{cap.effect}</span>
              <span>·</span>
              <span>v{cap.version}</span>
            </div>
            {cap.operates_on && cap.operates_on.length > 0 && (
              <div className="mt-2 flex flex-wrap gap-1">
                {cap.operates_on.map((ot) => (
                  <span key={ot} className="rounded border bg-muted/35 px-1.5 py-0.5 font-mono text-[11px]">
                    {ot}
                  </span>
                ))}
              </div>
            )}
          </div>
          <div className="flex items-center justify-end gap-2 border-t pt-2 text-xs">
            <Link to={`/entity?id=${encodeURIComponent(cap.node_id)}`} className="inline-flex items-center gap-0.5 text-primary hover:underline">
              {t.openEntity}
              <ArrowUpRight className="size-3" />
            </Link>
            <Link to={`/?focus=${encodeURIComponent(cap.node_id)}`} className="inline-flex items-center gap-0.5 text-primary hover:underline">
              {t.openGraph}
              <ArrowUpRight className="size-3" />
            </Link>
          </div>
        </div>
      ))}
    </div>
  );
}

function TemplatesView({ items, t }: { items: DualGraphTemplateSummary[]; t: WorkflowsText }) {
  return (
    <div className="grid gap-3 lg:grid-cols-3">
      {items.map((tmpl) => (
        <div key={tmpl.name} className="flex flex-col gap-3 rounded-lg border bg-card p-4">
          <div className="flex items-start justify-between gap-2">
            <div>
              <div className="text-sm font-semibold">{tmpl.title}</div>
              <div className="font-mono text-xs text-muted-foreground">{tmpl.name}</div>
            </div>
            <span className="rounded border bg-muted/40 px-2 py-0.5 font-mono text-[11px]">{tmpl.policy_name}</span>
          </div>

          <div>
            <div className="mb-1 text-xs font-medium text-muted-foreground">{t.objectTypes}</div>
            <div className="flex flex-wrap gap-1">
              {tmpl.object_types.map((ot) => (
                <span key={ot} className="rounded border bg-muted/30 px-1.5 py-0.5 font-mono text-[11px]">{ot}</span>
              ))}
            </div>
          </div>

          <div>
            <div className="mb-1 text-xs font-medium text-muted-foreground">{t.linkTypes}</div>
            <div className="flex flex-wrap gap-1">
              {tmpl.link_types.map((lt) => (
                <span key={lt} className="rounded border bg-muted/20 px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">{lt}</span>
              ))}
            </div>
          </div>

          <div>
            <div className="mb-1 text-xs font-medium text-muted-foreground">{t.workflowNodes}</div>
            <div className="flex flex-wrap items-center gap-1 font-mono text-[11px]">
              {tmpl.workflow_node_ids.map((n, idx) => (
                <span key={n} className="inline-flex items-center gap-1">
                  <span className="rounded border bg-primary/10 px-1.5 py-0.5 text-primary">{n}</span>
                  {idx < tmpl.workflow_node_ids.length - 1 && <span className="text-muted-foreground">→</span>}
                </span>
              ))}
            </div>
          </div>
        </div>
      ))}
    </div>
  );
}

export function WorkflowsPage() {
  const t = useText(WORKFLOWS_STRINGS);
  const [tab, setTab] = useState<Tab>("runs");
  const [statusFilter, setStatusFilter] = useState<StatusFilter>("");
  const [overview, setOverview] = useState<WorkflowOverview | null>(null);
  const [selectedRunId, setSelectedRunId] = useState<string | null>(null);
  const [detail, setDetail] = useState<WorkflowDetail | null>(null);
  const [selectedNodeId, setSelectedNodeId] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  const loadOverview = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    setError(null);
    try {
      const data = await workflowsApi.overview(statusFilter ? { status: statusFilter } : undefined, signal);
      setOverview(data);
      setSelectedRunId((prev) => {
        if (prev && data.instances.some((i) => i.id === prev)) return prev;
        return data.instances[0]?.id ?? null;
      });
    } catch (err) {
      if (err instanceof DOMException && err.name === "AbortError") return;
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoading(false);
    }
  }, [statusFilter]);

  useEffect(() => {
    const ctrl = new AbortController();
    void loadOverview(ctrl.signal);
    return () => ctrl.abort();
  }, [loadOverview]);

  useEffect(() => {
    if (!selectedRunId) {
      setDetail(null);
      setSelectedNodeId(null);
      return;
    }
    const ctrl = new AbortController();
    workflowsApi
      .get(selectedRunId, ctrl.signal)
      .then((d) => {
        setDetail(d);
        setSelectedNodeId((prev) => {
          if (prev && d.instance.nodes.some((n) => n.id === prev)) return prev;
          return d.instance.nodes[0]?.id ?? null;
        });
      })
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") return;
        setError(err instanceof Error ? err.message : String(err));
      });
    return () => ctrl.abort();
  }, [selectedRunId]);

  const selectedNode = useMemo(
    () => detail?.instance.nodes.find((n) => n.id === selectedNodeId) ?? null,
    [detail, selectedNodeId],
  );

  return (
    <div className="mx-auto flex max-w-[1440px] flex-col gap-4 p-4 sm:p-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="inline-flex rounded-lg border bg-muted/40 p-0.5 text-sm">
          {(["runs", "capabilities", "templates"] as const).map((k) => (
            <button
              key={k}
              type="button"
              onClick={() => setTab(k)}
              className={cn(
                "rounded-md px-3 py-1.5 font-medium transition-colors",
                tab === k ? "bg-background text-foreground shadow-xs" : "text-muted-foreground hover:text-foreground",
              )}
            >
              {t[k]}
              {overview && (
                <span className="ml-1.5 font-mono text-xs text-muted-foreground">
                  {k === "runs"
                    ? overview.instances.length
                    : k === "capabilities"
                      ? overview.capabilities.length
                      : overview.templates.length}
                </span>
              )}
            </button>
          ))}
        </div>

        <Button variant="outline" size="sm" onClick={() => void loadOverview()} disabled={loading}>
          <RefreshCw className={cn("mr-1.5 size-3.5", loading && "animate-spin")} />
          {t.refresh}
        </Button>
      </div>

      {error && (
        <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-sm text-rose-700 dark:text-rose-300">
          {error}
        </div>
      )}

      {tab === "capabilities" && <CapabilitiesView items={overview?.capabilities ?? []} t={t} />}
      {tab === "templates" && <TemplatesView items={overview?.templates ?? []} t={t} />}

      {tab === "runs" && (
        <div className="grid gap-4 lg:grid-cols-[260px_minmax(0,1fr)_340px]">
          <div className="flex flex-col gap-2">
            <div className="flex flex-wrap gap-1">
              {(["", "running", "done", "failed"] as const).map((st) => (
                <button
                  key={st || "all"}
                  type="button"
                  onClick={() => setStatusFilter(st)}
                  className={cn(
                    "rounded-full border px-2.5 py-0.5 text-xs transition-colors",
                    statusFilter === st
                      ? "border-primary bg-primary/12 text-primary"
                      : "border-border text-muted-foreground hover:text-foreground",
                  )}
                >
                  {st === "" ? t.all : t[st]}
                </button>
              ))}
            </div>

            <div className="flex flex-col gap-1.5">
              {(overview?.instances ?? []).length === 0 ? (
                <div className="rounded-lg border bg-card p-4 text-center text-xs text-muted-foreground">
                  {t.noRuns}
                </div>
              ) : (
                (overview?.instances ?? []).map((inst: WorkflowInstanceSummary) => (
                  <button
                    key={inst.id}
                    type="button"
                    onClick={() => setSelectedRunId(inst.id)}
                    className={cn(
                      "flex flex-col gap-1 rounded-lg border p-2.5 text-left transition-colors",
                      selectedRunId === inst.id ? "border-primary bg-primary/5" : "bg-card hover:bg-muted/40",
                    )}
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="truncate font-mono text-xs font-semibold">{inst.definition_id}</span>
                      <span className={cn("shrink-0 rounded-full border px-1.5 py-0.5 text-[10px] font-medium", statusTone(inst.status))}>
                        {inst.status}
                      </span>
                    </div>
                    <div className="flex items-center justify-between font-mono text-[11px] text-muted-foreground">
                      <span className="truncate">{inst.id}</span>
                      <span>v{inst.definition_version}</span>
                    </div>
                  </button>
                ))
              )}
            </div>
          </div>

          <div className="flex min-w-0 flex-col gap-3">
            {detail ? (
              <>
                <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border bg-card px-3.5 py-2.5 text-xs">
                  <div className="flex items-center gap-2 font-mono">
                    <span className="font-semibold text-foreground">{detail.instance.definition_id}</span>
                    <span className="text-muted-foreground">v{detail.instance.definition_version}</span>
                    <span className="text-muted-foreground">·</span>
                    <span>{t.policy}: {detail.instance.policy.name} ({detail.instance.policy.mode})</span>
                  </div>
                  <span className={cn("rounded-full border px-2 py-0.5 font-medium", statusTone(detail.instance.status))}>
                    {detail.instance.status}
                  </span>
                </div>

                <DagCanvas
                  nodes={detail.instance.nodes}
                  selectedId={selectedNodeId}
                  onSelect={setSelectedNodeId}
                  autoCheckLabel={t.autoCheck}
                />
              </>
            ) : (
              <div className="flex min-h-60 items-center justify-center rounded-lg border bg-card text-sm text-muted-foreground">
                {t.selectRun}
              </div>
            )}
          </div>

          <div>
            {selectedNode ? (
              <NodeInspector
                node={selectedNode}
                verticalRefs={detail?.vertical_refs?.[selectedNode.id] ?? []}
                observations={detail?.observations ?? []}
                t={t}
              />
            ) : (
              <div className="flex min-h-60 items-center justify-center rounded-lg border bg-card text-sm text-muted-foreground">
                {t.inspector}
              </div>
            )}
          </div>
        </div>
      )}
    </div>
  );
}
