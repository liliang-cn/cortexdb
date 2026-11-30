// The process's memory over the readings this page has taken: the live heap
// and what the runtime holds from the OS, two lines on one scale.

import { useId } from "react";
import type { Lang } from "@/lib/i18n";
import { formatBytes, type MemoryPoint } from "@/lib/stats";
import { formatTime } from "@/lib/time";

const W = 600;
const H = 140;
const PAD = { top: 8, right: 8, bottom: 18, left: 8 };

export function MemoryChart({ points, lang, heapLabel, sysLabel }: { points: MemoryPoint[]; lang: Lang; heapLabel: string; sysLabel: string }) {
  const id = useId();
  const max = Math.max(1, ...points.map((p) => Math.max(p.heap, p.sys))) * 1.1;
  const t0 = points[0]?.at ?? 0;
  const t1 = points[points.length - 1]?.at ?? 1;
  const span = Math.max(1, t1 - t0);
  const x = (at: number) => PAD.left + ((at - t0) / span) * (W - PAD.left - PAD.right);
  const y = (v: number) => PAD.top + (1 - v / max) * (H - PAD.top - PAD.bottom);
  const line = (key: "heap" | "sys") => points.map((p, i) => `${i === 0 ? "M" : "L"}${x(p.at).toFixed(1)},${y(p[key]).toFixed(1)}`).join("");
  const area = points.length > 1 ? `${line("heap")}L${x(t1).toFixed(1)},${y(0)}L${x(t0).toFixed(1)},${y(0)}Z` : "";
  const latest = points[points.length - 1];

  return (
    <figure className="min-w-0">
      <div className="mb-2 flex flex-wrap gap-x-4 gap-y-1 text-xs">
        <span className="inline-flex items-center gap-1.5">
          <span aria-hidden className="h-0.5 w-3 rounded" style={{ background: "var(--chart-1)" }} />
          {heapLabel}
          {latest && <span className="tabular-nums text-muted-foreground">{formatBytes(latest.heap, lang)}</span>}
        </span>
        <span className="inline-flex items-center gap-1.5">
          <span aria-hidden className="h-0.5 w-3 rounded" style={{ background: "var(--chart-2)" }} />
          {sysLabel}
          {latest && <span className="tabular-nums text-muted-foreground">{formatBytes(latest.sys, lang)}</span>}
        </span>
      </div>
      <svg viewBox={`0 0 ${W} ${H}`} className="h-36 w-full" role="img" aria-label={`${heapLabel}, ${sysLabel}`} preserveAspectRatio="none">
        <defs>
          <linearGradient id={`${id}-fill`} x1="0" x2="0" y1="0" y2="1">
            <stop offset="0%" stopColor="var(--chart-1)" stopOpacity="0.18" />
            <stop offset="100%" stopColor="var(--chart-1)" stopOpacity="0" />
          </linearGradient>
        </defs>
        {[0.25, 0.5, 0.75].map((f) => (
          <line key={f} x1={PAD.left} x2={W - PAD.right} y1={y(max * f)} y2={y(max * f)} stroke="var(--border)" strokeDasharray="3 4" vectorEffect="non-scaling-stroke" />
        ))}
        <line x1={PAD.left} x2={W - PAD.right} y1={y(0)} y2={y(0)} stroke="var(--border)" vectorEffect="non-scaling-stroke" />
        {area && <path d={area} fill={`url(#${id}-fill)`} />}
        {points.length > 1 && (
          <>
            <path d={line("sys")} fill="none" stroke="var(--chart-2)" strokeWidth={1.75} vectorEffect="non-scaling-stroke" strokeLinejoin="round" />
            <path d={line("heap")} fill="none" stroke="var(--chart-1)" strokeWidth={1.75} vectorEffect="non-scaling-stroke" strokeLinejoin="round" />
          </>
        )}
      </svg>
      {points.length > 1 && (
        <div className="mt-1 flex justify-between text-[11px] tabular-nums text-muted-foreground">
          <span>{formatTime(lang, t0)}</span>
          <span>{formatTime(lang, t1)}</span>
        </div>
      )}
    </figure>
  );
}
