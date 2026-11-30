// The Stats page's arithmetic: byte sizes, durations, the order the stores are
// listed in, and the readings kept for the memory chart.

import type { BrainStats, StatsReading } from "@/api/stats";
import { localeOf, type Lang } from "@/lib/i18n";

/** How many readings the memory chart keeps: ten minutes at the server's two-second feed. */
export const HISTORY_LIMIT = 300;

const UNITS = ["B", "KiB", "MiB", "GiB", "TiB"] as const;

/** Bytes in the largest binary unit that keeps the number at or above 1. */
export function formatBytes(bytes: number, lang: Lang): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return "0 B";
  let i = 0;
  let v = bytes;
  while (v >= 1024 && i < UNITS.length - 1) {
    v /= 1024;
    i++;
  }
  const digits = i === 0 || v >= 100 ? 0 : v >= 10 ? 1 : 2;
  return `${new Intl.NumberFormat(localeOf(lang), { maximumFractionDigits: digits }).format(v)} ${UNITS[i]}`;
}

/** A duration as its two largest units: 3d 4h, 5h 12m, 7m 30s, 45s. */
export function formatUptime(seconds: number, lang: Lang): string {
  const s = Math.max(0, Math.floor(seconds));
  const units: [number, string, string][] = [
    [86_400, "d", "天"],
    [3_600, "h", "小时"],
    [60, "m", "分"],
    [1, "s", "秒"],
  ];
  const parts: string[] = [];
  let rest = s;
  for (const [size, en, zh] of units) {
    const n = Math.floor(rest / size);
    if (n > 0 || (size === 1 && parts.length === 0)) {
      parts.push(lang === "zh" ? `${n} ${zh}` : `${n}${en}`);
      rest -= n * size;
    }
    if (parts.length === 2) break;
  }
  return parts.join(lang === "zh" ? " " : " ");
}

/** The stores in the order the page lists them; any the server adds later follow, by name. */
export const RECORD_ORDER = ["memories", "documents", "chunks", "nodes", "edges", "triples", "sessions", "collections"] as const;

export function orderedRecords(records: Record<string, number>): [string, number][] {
  const known = RECORD_ORDER.filter((k) => k in records).map((k) => [k, records[k]] as [string, number]);
  const extra = Object.keys(records)
    .filter((k) => !(RECORD_ORDER as readonly string[]).includes(k))
    .sort()
    .map((k) => [k, records[k]] as [string, number]);
  return [...known, ...extra];
}

/** The share of the SQLite file that is free pages, 0 to 1; null when the backend has no pages. */
export function freeShare(s: BrainStats["storage"]): number | null {
  if (!s.page_count || s.page_count <= 0) return null;
  return Math.min(1, Math.max(0, (s.freelist_pages ?? 0) / s.page_count));
}

/** One point of the memory chart. */
export interface MemoryPoint {
  at: number;
  heap: number;
  sys: number;
}

/**
 * The history with a new reading appended, oldest dropped past the limit. A
 * reading of another source, or one from a process that restarted (its start
 * moved), starts the history again: a line across a restart would draw a drop
 * the process never made.
 */
export function pushReading(history: MemoryPoint[], prev: StatsReading | null, next: StatsReading, limit = HISTORY_LIMIT): MemoryPoint[] {
  const restarted = prev !== null && (prev.source !== next.source || prev.stats.started_at !== next.stats.started_at);
  const base = restarted ? [] : history;
  const tail = base[base.length - 1];
  if (tail && tail.at >= next.at) return base;
  const point = { at: next.at, heap: next.stats.process.heap_alloc_bytes, sys: next.stats.process.sys_bytes };
  const out = [...base, point];
  return out.length > limit ? out.slice(out.length - limit) : out;
}
