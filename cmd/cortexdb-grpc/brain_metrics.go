package main

import (
	"context"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/observability"
)

// brainStatsTimeout bounds the read a scrape makes: one COUNT per table and a
// few pragmas, which a healthy store answers in milliseconds.
const brainStatsTimeout = 5 * time.Second

// brainStatsSource is what registerBrainMetrics reads; *cortexdb.DB is one.
type brainStatsSource interface {
	BrainStats(ctx context.Context) (*cortexdb.BrainStats, error)
}

// registerBrainMetrics exports brain_stats as gauges, read at each scrape:
// the server process's memory, the store's size on disk and its rows per
// store. A scrape whose read fails keeps the previous values rather than
// dropping to zero, which a dashboard would draw as the brain emptying.
func registerBrainMetrics(reg *observability.Registry, src brainStatsSource) {
	heapAlloc := reg.NewGauge("cortexdb_go_heap_alloc_bytes", "Live heap of the server process in bytes.").With()
	heapInuse := reg.NewGauge("cortexdb_go_heap_inuse_bytes", "Heap spans in use by the server process in bytes.").With()
	stackInuse := reg.NewGauge("cortexdb_go_stack_inuse_bytes", "Goroutine stacks of the server process in bytes.").With()
	sys := reg.NewGauge("cortexdb_go_sys_bytes", "Memory the Go runtime has taken from the operating system in bytes.").With()
	released := reg.NewGauge("cortexdb_go_heap_released_bytes", "Heap returned to the operating system in bytes.").With()
	goroutines := reg.NewGauge("cortexdb_go_goroutines", "Goroutines in the server process.").With()
	gcCycles := reg.NewGauge("cortexdb_go_gc_cycles", "Completed GC cycles since the process started.").With()
	started := reg.NewGauge("cortexdb_start_time_seconds", "Start time of the server process, in unix seconds.").With()
	storage := reg.NewGauge("cortexdb_storage_bytes", "Space the store takes: part is file, wal or total (PostgreSQL reports total only).", "part")
	freelist := reg.NewGauge("cortexdb_storage_freelist_pages", "Unused pages inside the SQLite file, reclaimable by VACUUM.").With()
	records := reg.NewGauge("cortexdb_records", "Rows per store.", "kind")
	build := reg.NewGauge("cortexdb_build_info", "Always 1; the labels name the version and the storage backend.", "version", "backend")

	reg.BeforeScrape(func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, brainStatsTimeout)
		defer cancel()
		s, err := src.BrainStats(ctx)
		if err != nil || s == nil {
			return
		}
		p := s.Process
		heapAlloc.Set(float64(p.HeapAllocBytes))
		heapInuse.Set(float64(p.HeapInuseBytes))
		stackInuse.Set(float64(p.StackInuseBytes))
		sys.Set(float64(p.SysBytes))
		released.Set(float64(p.HeapReleasedBytes))
		goroutines.Set(float64(p.Goroutines))
		gcCycles.Set(float64(p.GCCycles))
		started.Set(float64(s.StartedAt.UnixMilli()) / 1000)
		if s.Backend != "postgres" {
			storage.With("file").Set(float64(s.Storage.FileBytes))
			storage.With("wal").Set(float64(s.Storage.WALBytes))
			freelist.Set(float64(s.Storage.FreelistPages))
		}
		storage.With("total").Set(float64(s.Storage.TotalBytes))
		for kind, n := range s.Records {
			records.With(kind).Set(float64(n))
		}
		build.With(s.Version, s.Backend).Set(1)
	})
}
