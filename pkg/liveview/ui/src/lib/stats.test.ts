import { describe, expect, it } from "vitest";
import type { StatsReading } from "@/api/stats";
import { formatBytes, formatUptime, freeShare, orderedRecords, pushReading } from "./stats";

const reading = (at: number, heap: number, started = "2026-11-30T00:00:00Z", source = "s"): StatsReading => ({
  source,
  at,
  stats: {
    version: "2.178.0",
    backend: "sqlite",
    started_at: started,
    uptime_seconds: 10,
    collected_at: "",
    process: { heap_alloc_bytes: heap, heap_inuse_bytes: 0, stack_inuse_bytes: 0, sys_bytes: heap * 2, heap_released_bytes: 0, goroutines: 1, gc_cycles: 0, gc_pause_seconds: 0, gomaxprocs: 1, go_version: "go1.25" },
    storage: { total_bytes: 0 },
    records: {},
    vectors: { index: "HNSW", dimensions: 0, embedder: false },
  },
});

describe("stats", () => {
  it("writes bytes in binary units", () => {
    expect(formatBytes(0, "en")).toBe("0 B");
    expect(formatBytes(512, "en")).toBe("512 B");
    expect(formatBytes(1536, "en")).toBe("1.5 KiB");
    expect(formatBytes(52_428_800, "en")).toBe("50 MiB");
    expect(formatBytes(3 * 1024 ** 3, "en")).toBe("3 GiB");
  });

  it("writes an uptime as its two largest units", () => {
    expect(formatUptime(0, "en")).toBe("0s");
    expect(formatUptime(45, "en")).toBe("45s");
    expect(formatUptime(450, "en")).toBe("7m 30s");
    expect(formatUptime(3 * 86_400 + 4 * 3_600 + 59, "en")).toBe("3d 4h");
    expect(formatUptime(3_600, "zh")).toBe("1 小时");
  });

  it("lists the stores in a fixed order, and new ones after by name", () => {
    expect(orderedRecords({ edges: 2, zeta: 1, memories: 5, alpha: 0 }).map(([k]) => k)).toEqual(["memories", "edges", "alpha", "zeta"]);
  });

  it("measures the free pages of a file and nothing for a database without pages", () => {
    expect(freeShare({ total_bytes: 1, page_count: 200, freelist_pages: 50 })).toBe(0.25);
    expect(freeShare({ total_bytes: 1 })).toBeNull();
  });

  it("keeps a bounded history and starts it again when the process restarts", () => {
    let h = pushReading([], null, reading(1, 10));
    h = pushReading(h, reading(1, 10), reading(2, 20));
    expect(h.map((p) => p.heap)).toEqual([10, 20]);
    // A reading no newer than the last is not a point.
    expect(pushReading(h, reading(2, 20), reading(2, 30))).toBe(h);
    // Bounded.
    expect(pushReading(h, reading(2, 20), reading(3, 30), 2).map((p) => p.at)).toEqual([2, 3]);
    // A restart, or another source, starts over.
    expect(pushReading(h, reading(2, 20), reading(3, 5, "2026-11-30T01:00:00Z")).map((p) => p.heap)).toEqual([5]);
    expect(pushReading(h, reading(2, 20), reading(3, 5, undefined, "other")).map((p) => p.heap)).toEqual([5]);
  });
});
