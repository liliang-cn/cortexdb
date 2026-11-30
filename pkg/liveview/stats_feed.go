package liveview

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// The stats page is fed, not polled: one SSE connection per open page, and one
// reader per view however many pages are open. The reader runs only while a
// page is listening. It reads brain_stats every statsEvery and sends each
// reading to every page; a page that opens late gets the latest reading at
// once instead of waiting for the next tick.

// statsEvery is how often the feed reads brain_stats while a page listens.
const statsEvery = 2 * time.Second

// StatsFrame is one message of /api/stats/stream: a reading, or why there is
// none this time. Unavailable means the source cannot be asked at all, which
// will not change while the view runs.
type StatsFrame struct {
	Reading     *StatsReading `json:"reading,omitempty"`
	Error       string        `json:"error,omitempty"`
	Unavailable bool          `json:"unavailable,omitempty"`
}

type statsFeed struct {
	read  func(ctx context.Context) (StatsReading, error)
	every time.Duration

	mu   sync.Mutex
	subs map[chan StatsFrame]struct{}
	last *StatsFrame
	stop context.CancelFunc
}

func newStatsFeed(read func(ctx context.Context) (StatsReading, error), every time.Duration) *statsFeed {
	return &statsFeed{read: read, every: every, subs: map[chan StatsFrame]struct{}{}}
}

// subscribe adds a listener and returns it with the latest frame, if one has
// been read. The first listener starts the reader.
func (f *statsFeed) subscribe() (chan StatsFrame, *StatsFrame) {
	ch := make(chan StatsFrame, 1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subs[ch] = struct{}{}
	if f.stop == nil {
		ctx, cancel := context.WithCancel(context.Background())
		f.stop = cancel
		go f.run(ctx)
	}
	return ch, f.last
}

// unsubscribe removes a listener. The last one to leave stops the reader, and
// the frame it read is dropped with it: a page that opens much later should
// not be shown a reading from back then as if it were now.
func (f *statsFeed) unsubscribe(ch chan StatsFrame) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.subs, ch)
	if len(f.subs) == 0 && f.stop != nil {
		f.stop()
		f.stop = nil
		f.last = nil
	}
}

func (f *statsFeed) listeners() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.subs)
}

func (f *statsFeed) run(ctx context.Context) {
	ticker := time.NewTicker(f.every)
	defer ticker.Stop()
	for {
		f.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (f *statsFeed) tick(ctx context.Context) {
	readCtx, cancel := context.WithTimeout(ctx, statsTimeout)
	reading, err := f.read(readCtx)
	cancel()
	if ctx.Err() != nil {
		return
	}
	frame := StatsFrame{}
	if err != nil {
		frame.Error = err.Error()
		frame.Unavailable = errors.Is(err, errNotExplorable)
	} else {
		frame.Reading = &reading
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	f.last = &frame
	for ch := range f.subs {
		// A page that has not taken the previous frame gets this one in its
		// place: a reading is of now, and a queue of old ones is no use.
		select {
		case <-ch:
		default:
		}
		ch <- frame
	}
}

// handleStatsStream is the stats page's SSE channel: `stats` frames, each a
// StatsFrame, and `ping` while nothing changes.
func (s *Server) handleStatsStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, last := s.stats.subscribe()
	defer s.stats.unsubscribe(ch)
	if last != nil && !writeSSE(w, flusher, "stats", last) {
		return
	}
	// Headers go out now even with no frame yet, so the page knows the
	// stream is open while the first reading is on its way.
	flusher.Flush()

	beat := time.NewTicker(20 * time.Second)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-beat.C:
			if !writeSSE(w, flusher, "ping", map[string]int64{"at": time.Now().UnixMilli()}) {
				return
			}
		case frame := <-ch:
			if !writeSSE(w, flusher, "stats", frame) {
				return
			}
		}
	}
}
