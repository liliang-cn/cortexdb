package observability

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScrapeHooksRunBeforeEachScrapeAndNotOnHead(t *testing.T) {
	r := NewRegistry()
	g := r.NewGauge("cortexdb_store_rows", "Rows.").With()
	calls := 0
	r.BeforeScrape(func(ctx context.Context) {
		if ctx == nil {
			t.Error("hook got no context")
		}
		calls++
		g.Set(float64(calls * 10))
	})
	r.BeforeScrape(nil)

	h := r.Handler()
	get := func(method string) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/metrics", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /metrics = %d", method, rec.Code)
		}
		return rec.Body.String()
	}
	if body := get(http.MethodGet); !strings.Contains(body, "cortexdb_store_rows 10\n") {
		t.Errorf("first scrape:\n%s", body)
	}
	if body := get(http.MethodGet); !strings.Contains(body, "cortexdb_store_rows 20\n") {
		t.Errorf("second scrape:\n%s", body)
	}
	get(http.MethodHead)
	if calls != 2 {
		t.Errorf("hook ran %d times, want 2 (HEAD renders nothing and reads nothing)", calls)
	}
}
