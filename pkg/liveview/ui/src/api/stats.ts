// Wire types for the Stats page. The types mirror
// cortexdb.BrainStats and liveview.StatsReading field for field.

export interface BrainProcessStats {
  heap_alloc_bytes: number;
  heap_inuse_bytes: number;
  stack_inuse_bytes: number;
  sys_bytes: number;
  heap_released_bytes: number;
  goroutines: number;
  gc_cycles: number;
  gc_pause_seconds: number;
  gomaxprocs: number;
  go_version: string;
}

export interface BrainStorageStats {
  total_bytes: number;
  file_bytes?: number;
  wal_bytes?: number;
  page_size?: number;
  page_count?: number;
  freelist_pages?: number;
}

export interface BrainVectorStats {
  index: string;
  dimensions: number;
  quantization?: string;
  embedder: boolean;
}

export interface BrainStats {
  version: string;
  backend: "sqlite" | "postgres" | string;
  started_at: string;
  uptime_seconds: number;
  collected_at: string;
  process: BrainProcessStats;
  storage: BrainStorageStats;
  /** Rows per store. A store whose table the brain has not created is absent. */
  records: Record<string, number>;
  vectors: BrainVectorStats;
}

export interface StatsReading {
  source: string;
  at: number;
  stats: BrainStats;
}

/** One frame of /api/stats/stream: a reading, or why there is none this time. */
export interface StatsFrame {
  reading?: StatsReading;
  error?: string;
  unavailable?: boolean;
}
