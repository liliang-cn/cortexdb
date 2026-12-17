package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/authz"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func BenchmarkHTTPListTools(b *testing.B) {
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(b.TempDir(), "tools_bench.db")))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	handler := New(db, Options{})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/v1/tools", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("GET /v1/tools = %d", rec.Code)
		}
	}
}

func BenchmarkHTTPConfinedMemoryWrite(b *testing.B) {
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(b.TempDir(), "confined_bench.db")))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	ks, err := authz.NewKeySet([]authz.Key{
		{ID: "hermes", Secret: "hermes-secret", Clearance: authz.ReadWrite, Scope: authz.Scope{UserID: "hermes"}},
	})
	if err != nil {
		b.Fatal(err)
	}
	handler := New(db, Options{Keys: ks})

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		body := fmt.Sprintf(`{"memory_id":"m-%d","user_id":"hermes","scope":"user","content":"Hermes remembers item %d."}`, i, i)
		req := httptest.NewRequest(http.MethodPost, "/v1/memory", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer hermes-secret")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("POST /v1/memory = %d: %s", rec.Code, rec.Body.String())
		}
	}
}
