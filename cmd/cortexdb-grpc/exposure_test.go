package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"expvar"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/httpapi"
	"github.com/liliang-cn/cortexdb/v2/pkg/observability"
	"github.com/liliang-cn/cortexdb/v2/pkg/rpcserver"
)

func TestAServerWithoutAuthStaysOnLoopback(t *testing.T) {
	for _, tc := range []struct {
		addr, token, keys string
		allow, ok         bool
	}{
		{addr: "127.0.0.1:1", ok: true},
		{addr: "localhost:1", ok: true},
		{addr: "[::1]:1", ok: true},
		{addr: "0.0.0.0:1"},
		{addr: "[::]:1"},
		{addr: ":1"},
		{addr: "10.0.0.5:1"},
		{addr: "brain.example:1"},
		{addr: "0.0.0.0:1", token: "t", ok: true},
		{addr: "0.0.0.0:1", keys: "keys.json", ok: true},
		{addr: "0.0.0.0:1", allow: true, ok: true},
		{addr: "no-port"},
	} {
		if err := checkExposure(tc.addr, tc.token, tc.keys, tc.allow); (err == nil) != tc.ok {
			t.Errorf("checkExposure(%q, token=%q, keys=%q, allow=%v) = %v, want ok=%v",
				tc.addr, tc.token, tc.keys, tc.allow, err, tc.ok)
		}
	}
}

func TestServerFiguresAskForAnUnconfinedKey(t *testing.T) {
	dir := t.TempDir()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(dir, "b.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	keyFile := filepath.Join(dir, "keys.json")
	if err := os.WriteFile(keyFile, []byte(`{"keys":[
		{"id":"ops","secret":"ops-secret","clearance":"read-only"},
		{"id":"alice","secret":"alice-secret","clearance":"read-write","scope":{"user_id":"alice"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	get := func(opts httpapi.Options, path, secret string) *httptest.ResponseRecorder {
		t.Helper()
		mux, err := httpMux(db, observability.NewRegistry(), opts)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	token, keys := httpapi.Options{Token: "tok"}, httpapi.Options{KeyFile: keyFile}
	for _, path := range []string{"/metrics", "/debug/vars"} {
		for _, tc := range []struct {
			name   string
			opts   httpapi.Options
			secret string
			want   int
		}{
			{"no auth configured", httpapi.Options{}, "", 200},
			{"token, none sent", token, "", 401},
			{"token, wrong", token, "nope", 401},
			{"token, right", token, "tok", 200},
			{"keys, none sent", keys, "", 401},
			{"keys, unconfined", keys, "ops-secret", 200},
			{"keys, confined", keys, "alice-secret", 403},
		} {
			if got := get(tc.opts, path, tc.secret).Code; got != tc.want {
				t.Errorf("%s, %s: %d, want %d", path, tc.name, got, tc.want)
			}
		}
	}
	if got := get(token, "/healthz", "").Code; got != 200 {
		t.Errorf("/healthz without a key: %d, want 200", got)
	}
}

// The arguments can hold -token, so they are left out even for a key that may
// read the page.
func TestRuntimeVariablesLeaveOutTheCommandLine(t *testing.T) {
	if expvar.Get("cmdline") == nil {
		t.Fatal("expvar no longer publishes cmdline; this test checks nothing")
	}
	rec := httptest.NewRecorder()
	expvarHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/vars", nil))
	var vars map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &vars); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if _, ok := vars["cmdline"]; ok {
		t.Error("cmdline is served")
	}
	if _, ok := vars["memstats"]; !ok {
		t.Error("memstats is missing")
	}
}

// writeCert writes a self-signed certificate for a public name, and its key.
func writeCert(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "brain.example"}, DNSNames: []string{"brain.example"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	for name, block := range map[string]*pem.Block{certFile: {Type: "CERTIFICATE", Bytes: der}, keyFile: {Type: "EC PRIVATE KEY", Bytes: keyDER}} {
		if err := os.WriteFile(name, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return certFile, keyFile
}

func TestTheProbeReachesATLSServerByItsOwnCertificate(t *testing.T) {
	certFile, keyFile := writeCert(t)
	tlsConfig, err := loadTLS(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "tls.db")
	db, err := cortexdb.Open(cortexdb.DefaultConfig(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := rpcserver.New(db, rpcserver.Options{Token: "tok", DBPath: dbPath,
		ServerOptions: []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsConfig))}})
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	addr := lis.Addr().String()
	if _, err := probeHealth(context.Background(), addr, "tok", certFile); err != nil {
		t.Errorf("probe with the server's certificate: %v", err)
	}
	other, _ := writeCert(t)
	if _, err := probeHealth(context.Background(), addr, "tok", other); err == nil || !strings.Contains(err.Error(), "not the configured one") {
		t.Errorf("probe expecting another certificate: %v, want a refusal", err)
	}
	if _, err := probeHealth(context.Background(), addr, "tok", ""); err == nil {
		t.Error("a plaintext probe reached a TLS server")
	}
}

func TestTLSNeedsBothFiles(t *testing.T) {
	certFile, keyFile := writeCert(t)
	if _, err := loadTLS(certFile, ""); err == nil {
		t.Error("a certificate without a key was accepted")
	}
	if _, err := loadTLS("", keyFile); err == nil {
		t.Error("a key without a certificate was accepted")
	}
	if cfg, err := loadTLS("", ""); cfg != nil || err != nil {
		t.Errorf("neither: %v, %v; want a plaintext server", cfg, err)
	}
}
