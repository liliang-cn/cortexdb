package liveview

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func waitFrame(t *testing.T, ch chan StatsFrame) StatsFrame {
	t.Helper()
	select {
	case f := <-ch:
		return f
	case <-time.After(2 * time.Second):
		t.Fatal("no frame within 2s")
		return StatsFrame{}
	}
}

func TestTheStatsFeedReadsOnlyWhileAPageListens(t *testing.T) {
	var reads atomic.Int64
	feed := newStatsFeed(func(context.Context) (StatsReading, error) {
		n := reads.Add(1)
		return StatsReading{Source: "s", At: n}, nil
	}, 10*time.Millisecond)

	time.Sleep(30 * time.Millisecond)
	if n := reads.Load(); n != 0 {
		t.Fatalf("read %d times with no page open", n)
	}

	a, last := feed.subscribe()
	if last != nil {
		t.Errorf("a first page was handed a frame nobody read: %+v", last)
	}
	first := waitFrame(t, a)
	if first.Reading == nil || first.Reading.Source != "s" {
		t.Fatalf("first frame = %+v", first)
	}
	waitFrame(t, a) // it keeps reading

	// A page that opens late is handed the latest reading at once.
	b, last := feed.subscribe()
	if last == nil || last.Reading == nil {
		t.Fatal("a late page got no frame to start from")
	}
	waitFrame(t, b)
	if feed.listeners() != 2 {
		t.Errorf("listeners = %d", feed.listeners())
	}

	feed.unsubscribe(a)
	waitFrame(t, b) // one page left, still read
	feed.unsubscribe(b)
	time.Sleep(30 * time.Millisecond)
	stopped := reads.Load()
	time.Sleep(60 * time.Millisecond)
	if n := reads.Load(); n != stopped {
		t.Errorf("kept reading after the last page left: %d -> %d", stopped, n)
	}

	// The next page starts fresh: no frame from before everybody left.
	c, last := feed.subscribe()
	defer feed.unsubscribe(c)
	if last != nil {
		t.Errorf("a page opened after everybody left was handed an old frame: %+v", last)
	}
}

func TestASlowPageGetsTheNewestFrameNotAQueue(t *testing.T) {
	var reads atomic.Int64
	feed := newStatsFeed(func(context.Context) (StatsReading, error) {
		return StatsReading{At: reads.Add(1)}, nil
	}, 5*time.Millisecond)
	ch, _ := feed.subscribe()
	defer feed.unsubscribe(ch)
	time.Sleep(60 * time.Millisecond) // many ticks, nobody reading
	got := waitFrame(t, ch)
	if got.Reading.At < 3 {
		t.Errorf("a page that fell behind got reading %d, want one of the latest", got.Reading.At)
	}
	if len(ch) != 0 {
		t.Errorf("%d frames queued behind it", len(ch))
	}
}

// readSSE returns the first frame of the named event on a stream.
func readSSE(t *testing.T, url, event string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d", url, resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type %q", ct)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	current := ""
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			current = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: ") && current == event:
			return strings.TrimPrefix(line, "data: ")
		}
	}
	t.Fatalf("no %s frame on %s", event, url)
	return ""
}

func TestTheStatsStreamSendsReadingsOfTheBrain(t *testing.T) {
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "feed.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.SaveMemory(context.Background(), cortexdb.MemorySaveRequest{MemoryID: "m1", UserID: "u", Scope: "user", Content: "one"}); err != nil {
		t.Fatal(err)
	}
	sv, err := New(context.Background(), SourceFor(db, "feed <test>"), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sv.Close() })
	ts := httptest.NewServer(sv.Handler())
	t.Cleanup(ts.Close)

	var frame struct {
		Reading struct {
			Source string              `json:"source"`
			Stats  cortexdb.BrainStats `json:"stats"`
		} `json:"reading"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(readSSE(t, ts.URL+"/api/stats/stream", "stats")), &frame); err != nil {
		t.Fatal(err)
	}
	if frame.Error != "" || frame.Reading.Source != "feed <test>" || frame.Reading.Stats.Records["memories"] != 1 {
		t.Errorf("frame = %+v", frame)
	}
}

func TestTheStatsStreamSaysWhenTheSourceCannotBeAsked(t *testing.T) {
	src := &Source{Describe: "drawn", Read: func(context.Context) ([]Node, []Edge, error) { return nil, nil, nil }}
	sv, err := New(context.Background(), src, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sv.Close() })
	ts := httptest.NewServer(sv.Handler())
	t.Cleanup(ts.Close)
	var frame StatsFrame
	if err := json.Unmarshal([]byte(readSSE(t, ts.URL+"/api/stats/stream", "stats")), &frame); err != nil {
		t.Fatal(err)
	}
	if !frame.Unavailable || frame.Reading != nil || frame.Error == "" {
		t.Errorf("frame = %+v, want unavailable with a reason", frame)
	}
}
