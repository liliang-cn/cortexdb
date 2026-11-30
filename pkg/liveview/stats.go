package liveview

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// StatsTools are the tools the stats page may run. brain_stats reads: row
// counts, the store's size on disk and the memory of the process holding it.
var StatsTools = []string{"brain_stats"}

// statsTimeout bounds one reading. brain_stats is a COUNT per table and a few
// pragmas; a store that takes longer than this is the finding.
const statsTimeout = 10 * time.Second

// StatsReading is what /api/stats answers: brain_stats as the source's
// process reports it — the server's, for a shared brain — and when it was
// read.
type StatsReading struct {
	Source string          `json:"source"`
	At     int64           `json:"at"`
	Stats  json.RawMessage `json:"stats"`
}

func (s *Server) readStats(ctx context.Context) (StatsReading, error) {
	if s.src.Call == nil {
		return StatsReading{}, errNotExplorable
	}
	raw, err := s.src.Call(ctx, "brain_stats", json.RawMessage(`{}`))
	if err != nil {
		return StatsReading{}, err
	}
	return StatsReading{Source: s.src.Describe, At: time.Now().UnixMilli(), Stats: raw}, nil
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), statsTimeout)
	defer cancel()
	reading, err := s.readStats(ctx)
	writeExplore(w, reading, err)
}
