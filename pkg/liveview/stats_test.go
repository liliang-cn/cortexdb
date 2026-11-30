package liveview

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// Every tool the stats page may run exists, is a read, and gets past the guard.
func TestTheStatsToolsOnlyRead(t *testing.T) {
	defs := map[string]cortexdb.ToolDefinition{}
	for _, d := range cortexdb.ToolDefinitions() {
		defs[d.Name] = d
	}
	for _, name := range StatsTools {
		d, ok := defs[name]
		if !ok {
			t.Errorf("%s is on StatsTools but no tool has that name", name)
			continue
		}
		if d.Mutates {
			t.Errorf("%s can write, and the view promises to only read", name)
		}
		if !exploreAllowed(name) {
			t.Errorf("%s is on StatsTools and the callers refuse it", name)
		}
	}
}

func TestTheStatsRouteReadsBrainStatsThroughTheSource(t *testing.T) {
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "stats.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.SaveMemory(context.Background(), cortexdb.MemorySaveRequest{MemoryID: "m1", UserID: "u", Scope: "user", Content: "one"}); err != nil {
		t.Fatal(err)
	}
	sv, err := New(context.Background(), SourceFor(db, "stats <test>"), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sv.Close() })
	ts := httptest.NewServer(sv.Handler())
	t.Cleanup(ts.Close)

	resp, body := fetch(t, ts.URL+"/api/stats", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/stats: %d %s", resp.StatusCode, body)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control %q: a reading is of now", cc)
	}
	var got struct {
		Source string              `json:"source"`
		At     int64               `json:"at"`
		Stats  cortexdb.BrainStats `json:"stats"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.Source != "stats <test>" || got.At == 0 {
		t.Errorf("source %q at %d", got.Source, got.At)
	}
	if got.Stats.Records["memories"] != 1 || got.Stats.Storage.FileBytes <= 0 || got.Stats.Process.HeapAllocBytes == 0 {
		t.Errorf("stats = %+v", got.Stats)
	}

	post, _ := http.Post(ts.URL+"/api/stats", "application/json", strings.NewReader("{}"))
	if post.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/stats: %d", post.StatusCode)
	}
	post.Body.Close()
}

func TestTheStatsRouteSaysWhenTheSourceCannotBeAsked(t *testing.T) {
	src := &Source{Describe: "drawn", Read: func(context.Context) ([]Node, []Edge, error) { return nil, nil, nil }}
	sv, err := New(context.Background(), src, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sv.Close() })
	ts := httptest.NewServer(sv.Handler())
	t.Cleanup(ts.Close)
	if resp, body := fetch(t, ts.URL+"/api/stats", nil); resp.StatusCode != http.StatusNotImplemented {
		t.Errorf("a source with no Call: %d %s, want 501", resp.StatusCode, body)
	}

	// A shared brain older than brain_stats, or a key confined away from it.
	src.Call = func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return nil, errors.New("unknown tool: brain_stats")
	}
	if resp, body := fetch(t, ts.URL+"/api/stats", nil); resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "brain_stats") {
		t.Errorf("a refusing source: %d %s, want 502 naming the tool", resp.StatusCode, body)
	}
}

func TestLeavingOutStatsTakesItsPageAndItsRoute(t *testing.T) {
	ts := serveApp(t, theApp, "", WithoutPages(PageStats))
	if resp, _ := fetch(t, ts.URL+"/stats", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /stats: %d, want 404", resp.StatusCode)
	}
	for _, path := range []string{"/api/stats", "/api/stats/stream"} {
		if resp, body := fetch(t, ts.URL+path, nil); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "leaves out") {
			t.Errorf("GET %s: %d %s, want the left-out 404", path, resp.StatusCode, body)
		}
	}
}
