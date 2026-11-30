// The stats page: what the brain holds and what keeping it open costs, as the
// server pushes brain_stats over /api/stats/stream. For a shared brain the
// process is the server's.

import type { ReactNode } from "react";
import { Empty, Page, PageHeader } from "@/components/Page";
import { BarList, ChartCard, Stat } from "@/components/analysis/parts";
import { MemoryChart } from "@/components/stats/MemoryChart";
import { Skeleton } from "@/components/ui/skeleton";
import { useLang } from "@/lib/i18n";
import { formatBytes, formatUptime, freeShare, orderedRecords } from "@/lib/stats";
import { STATS_TEXT } from "@/lib/statsStrings";
import { formatDateTime, formatNumber, formatTime } from "@/lib/time";
import { useStats, type StatsLink } from "@/lib/useStats";
import { cn } from "@/lib/utils";

function Rows({ rows }: { rows: [string, ReactNode][] }) {
  return (
    <dl className="grid grid-cols-[minmax(0,1fr)_auto] gap-x-4 gap-y-2 text-sm">
      {rows.map(([label, value]) => (
        <div key={label} className="contents">
          <dt className="truncate text-muted-foreground">{label}</dt>
          <dd className="truncate text-right font-medium tabular-nums">{value}</dd>
        </div>
      ))}
    </dl>
  );
}

function StatsSkeleton({ label }: { label: string }) {
  return (
    <div aria-busy aria-label={label} className="space-y-3">
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-5">
        {Array.from({ length: 5 }, (_, i) => (
          <Skeleton key={i} className="h-[88px] rounded-xl" />
        ))}
      </div>
      <div className="grid gap-3 lg:grid-cols-2">
        {Array.from({ length: 4 }, (_, i) => (
          <Skeleton key={i} className="h-64 rounded-xl" />
        ))}
      </div>
    </div>
  );
}

function LinkBadge({ ok, label, title }: { ok: boolean; label: string; title?: string }) {
  return (
    <span role="status" title={title} className="inline-flex h-8 max-w-64 items-center gap-2 rounded-full border bg-card px-3 text-xs font-medium">
      <span aria-hidden className={cn("size-2 shrink-0 rounded-full", ok ? "bg-emerald-500" : "animate-pulse bg-amber-500")} />
      <span className="truncate">{label}</span>
    </span>
  );
}

function linkLabel(link: StatsLink, t: (typeof STATS_TEXT)["en"]): string {
  return link === "live" ? t.live : link === "connecting" ? t.connecting : t.reconnecting;
}

export function StatsPage() {
  const lang = useLang();
  const t = STATS_TEXT[lang];
  const { reading, history, link, error, unavailable } = useStats();

  let body;
  if (!reading && unavailable) body = <Empty title={t.unavailable} />;
  else if (!reading && error) {
    body = (
      <Empty title={t.readFailed}>
        <span className="[overflow-wrap:anywhere]">{error}</span>
      </Empty>
    );
  } else if (!reading) body = <StatsSkeleton label={t.loading} />;
  else {
    const s = reading.stats;
    const p = s.process;
    const st = s.storage;
    const sqlite = s.backend !== "postgres";
    const free = freeShare(st);
    const records = orderedRecords(s.records);
    const num = (n: number) => formatNumber(lang, n);
    const bytes = (n: number) => formatBytes(n, lang);
    const startedMs = Date.parse(s.started_at);

    body = (
      <div className="space-y-3">
        <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-5">
          <Stat label={t.heap} value={bytes(p.heap_alloc_bytes)} detail={`${t.heapInuse} ${bytes(p.heap_inuse_bytes)}`} />
          <Stat label={t.sys} value={bytes(p.sys_bytes)} detail={`${t.released} ${bytes(p.heap_released_bytes)}`} />
          <Stat label={t.disk} value={bytes(st.total_bytes)} detail={sqlite && st.wal_bytes ? `${t.wal} ${bytes(st.wal_bytes)}` : undefined} />
          <Stat label={t.goroutines} value={num(p.goroutines)} detail={`${t.gomaxprocs} ${p.gomaxprocs}`} />
          <Stat label={t.uptime} value={formatUptime(s.uptime_seconds, lang)} detail={`v${s.version}`} />
        </div>

        <div className="grid gap-3 lg:grid-cols-2">
          <ChartCard title={t.memory}>
            <MemoryChart points={history} lang={lang} heapLabel={t.heap} sysLabel={t.sys} />
            <div className="mt-4">
              <Rows
                rows={[
                  [t.heapInuse, bytes(p.heap_inuse_bytes)],
                  [t.stacks, bytes(p.stack_inuse_bytes)],
                  [t.released, bytes(p.heap_released_bytes)],
                  [t.gcCycles, num(p.gc_cycles)],
                  [t.gcPause, `${formatNumber(lang, Math.round(p.gc_pause_seconds * 1000))} ms`],
                  [t.goVersion, p.go_version.replace(/^go/, "")],
                ]}
              />
            </div>
          </ChartCard>

          <ChartCard title={t.records}>
            <BarList
              label={t.records}
              bars={records.map(([kind, n]) => ({ key: kind, label: t.record[kind] ?? kind, value: n, text: num(n) }))}
            />
          </ChartCard>

          <ChartCard title={t.storage}>
            <Rows
              rows={
                sqlite
                  ? [
                      [t.file, bytes(st.file_bytes ?? 0)],
                      [t.wal, bytes(st.wal_bytes ?? 0)],
                      [t.pageSize, bytes(st.page_size ?? 0)],
                      [t.pages, num(st.page_count ?? 0)],
                      [t.freePages, `${num(st.freelist_pages ?? 0)}${free !== null ? ` · ${new Intl.NumberFormat(lang === "zh" ? "zh-CN" : "en", { style: "percent", maximumFractionDigits: 1 }).format(free)}` : ""}`],
                    ]
                  : [[t.database, bytes(st.total_bytes)]]
              }
            />
          </ChartCard>

          <ChartCard title={t.build}>
            <Rows
              rows={[
                [t.version, s.version],
                [t.backend, s.backend === "postgres" ? "PostgreSQL" : "SQLite"],
                [t.started, Number.isFinite(startedMs) ? formatDateTime(lang, startedMs) : "—"],
                [t.vectorIndex, s.vectors.index],
                [t.dimensions, s.vectors.dimensions > 0 ? num(s.vectors.dimensions) : "—"],
                [t.quantization, s.vectors.quantization || t.none],
                [t.embedder, s.vectors.embedder ? t.yes : t.no],
              ]}
            />
          </ChartCard>
        </div>
      </div>
    );
  }

  return (
    <Page className="max-w-7xl">
      <PageHeader
        title={t.title}
        description={
          reading && (
            <span className="block truncate font-mono text-xs" title={reading.source}>
              {t.source}: {reading.source} · {t.updated(formatTime(lang, reading.at))}
            </span>
          )
        }
        actions={
          !unavailable &&
          (reading && error ? (
            <LinkBadge ok={false} label={t.readFailed} title={error} />
          ) : (
            <LinkBadge ok={link === "live"} label={linkLabel(link, t)} />
          ))
        }
      />
      {body}
    </Page>
  );
}
