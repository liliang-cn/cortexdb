package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	cortexdbroot "github.com/liliang-cn/cortexdb/v2"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/observability"
)

func scrape(t *testing.T, reg *observability.Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	return rec.Body.String()
}

func TestMetricsCarryTheBrainStatsOfTheStore(t *testing.T) {
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "m.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "m1", UserID: "u", Scope: "user", Content: "one"}); err != nil {
		t.Fatal(err)
	}

	reg := observability.NewRegistry()
	registerBrainMetrics(reg, db)
	body := scrape(t, reg)
	for _, want := range []string{
		`cortexdb_records{kind="memories"} 1` + "\n",
		`cortexdb_build_info{version="` + cortexdbroot.Version + `",backend="sqlite"} 1` + "\n",
		`cortexdb_storage_bytes{part="file"} `,
		`cortexdb_storage_bytes{part="total"} `,
		"cortexdb_go_heap_alloc_bytes ",
		"cortexdb_go_sys_bytes ",
		"cortexdb_go_goroutines ",
		"cortexdb_start_time_seconds ",
		"# TYPE cortexdb_records gauge",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scrape has no %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `cortexdb_storage_bytes{part="file"} 0`+"\n") {
		t.Error("the file of an open store reports zero bytes")
	}

	// A write shows on the next scrape: the gauges are read, not cached.
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "m2", UserID: "u", Scope: "user", Content: "two"}); err != nil {
		t.Fatal(err)
	}
	if body := scrape(t, reg); !strings.Contains(body, `cortexdb_records{kind="memories"} 2`+"\n") {
		t.Errorf("second scrape did not see the write:\n%s", body)
	}
}

type flakyStats struct{ fail bool }

func (f *flakyStats) BrainStats(context.Context) (*cortexdb.BrainStats, error) {
	if f.fail {
		return nil, errors.New("store busy")
	}
	return &cortexdb.BrainStats{Version: "x", Backend: "sqlite", Records: map[string]int64{"memories": 7}}, nil
}

func TestAFailedReadKeepsTheLastValues(t *testing.T) {
	src := &flakyStats{}
	reg := observability.NewRegistry()
	registerBrainMetrics(reg, src)
	_ = scrape(t, reg)
	src.fail = true
	if body := scrape(t, reg); !strings.Contains(body, `cortexdb_records{kind="memories"} 7`+"\n") {
		t.Errorf("a failed read dropped the gauge:\n%s", body)
	}
}
