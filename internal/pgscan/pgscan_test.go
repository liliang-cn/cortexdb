package pgscan

import (
	"fmt"
	"testing"
)

// The setting is chosen without a database, so CI checks the rule even where
// no PostgreSQL is running; pkg/core and pkg/graph check what it does there.
func ef(n int) string {
	return fmt.Sprintf("SELECT set_config('hnsw.ef_search', GREATEST(COALESCE(NULLIF(current_setting('hnsw.ef_search', true), ''), '40')::int, %d)::text, true)", n)
}

func efIter(n int) string {
	return fmt.Sprintf("SELECT set_config('hnsw.ef_search', GREATEST(COALESCE(NULLIF(current_setting('hnsw.ef_search', true), ''), '40')::int, %d)::text, true), set_config('hnsw.iterative_scan', 'strict_order', true)", n)
}

func TestSetting(t *testing.T) {
	for _, tc := range []struct {
		limit    int
		filtered bool
		want     string
	}{
		{1, false, ef(40)},
		{40, false, ef(40)},
		{41, false, ef(41)},
		{1000, false, ef(1000)},
		{1001, false, "SET LOCAL enable_indexscan = off"},
		{0, false, "SET LOCAL enable_indexscan = off"},
		{10, true, "SET LOCAL enable_indexscan = off"},
		{0, true, "SET LOCAL enable_indexscan = off"},
	} {
		if got := Setting(tc.limit, tc.filtered); got != tc.want {
			t.Errorf("Setting(%d, %v) = %q, want %q", tc.limit, tc.filtered, got, tc.want)
		}
	}
}

func TestSettingForIterativeScan(t *testing.T) {
	for _, tc := range []struct {
		limit    int
		filtered bool
		iter     bool
		want     string
	}{
		{10, true, true, efIter(40)},
		{100, true, true, efIter(100)},
		{1000, true, true, efIter(1000)},
		{1001, true, true, "SET LOCAL enable_indexscan = off"},
		{0, true, true, "SET LOCAL enable_indexscan = off"},
		{10, false, true, ef(40)},
		{10, true, false, "SET LOCAL enable_indexscan = off"},
	} {
		if got := SettingFor(tc.limit, tc.filtered, tc.iter); got != tc.want {
			t.Errorf("SettingFor(%d, %v, %v) = %q, want %q", tc.limit, tc.filtered, tc.iter, got, tc.want)
		}
	}
}

func TestVersionCapabilities(t *testing.T) {
	for _, tc := range []struct {
		v        string
		wantIter bool
		wantHV   bool
	}{
		{"", false, false},
		{"0.6.2", false, false},
		{"0.7.0", false, true},
		{"0.7.4", false, true},
		{"0.8.0", true, true},
		{"0.8.6", true, true},
		{"1.0.0", true, true},
		{"0.8.0-rc1", true, true},
		{"invalid", false, false},
	} {
		if got := SupportsIterativeScan(tc.v); got != tc.wantIter {
			t.Errorf("SupportsIterativeScan(%q) = %v, want %v", tc.v, got, tc.wantIter)
		}
		if got := SupportsHalfvec(tc.v); got != tc.wantHV {
			t.Errorf("SupportsHalfvec(%q) = %v, want %v", tc.v, got, tc.wantHV)
		}
	}
}

func TestNeedsScanTx(t *testing.T) {
	if NeedsScanTx(10, false) {
		t.Error("unfiltered top-10 should not need a scan tx")
	}
	if NeedsScanTx(40, false) {
		t.Error("unfiltered top-40 should not need a scan tx")
	}
	if !NeedsScanTx(41, false) {
		t.Error("unfiltered top-41 needs a scan tx")
	}
	if !NeedsScanTx(0, false) {
		t.Error("uncapped search needs a scan tx")
	}
	if !NeedsScanTx(10, true) {
		t.Error("filtered search needs a scan tx")
	}
}
