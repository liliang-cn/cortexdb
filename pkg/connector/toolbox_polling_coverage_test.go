package connector

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func TestConnectorToolboxDispatchAndPollingWatermarks(t *testing.T) {
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "conn.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	t.Setenv("CORTEXDB_TEST_KEY_acme", "0123456789abcdef0123456789abcdef")
	kp := EnvKeyProvider{Prefix: "CORTEXDB_TEST_KEY_"}
	if _, err := kp.TenantKey(ctx, "missing"); err == nil {
		t.Errorf("expected error for missing env key")
	}
	keyPath := filepath.Join(t.TempDir(), "tenant.key")
	if err := os.WriteFile(keyPath, []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n"), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	fkp := FileKeyProvider{Path: keyPath}
	if k, err := fkp.TenantKey(ctx, "acme"); err != nil || len(k) != 32 {
		t.Fatalf("FileKeyProvider hex key: len=%d err=%v", len(k), err)
	}
	if _, err := (FileKeyProvider{Path: filepath.Join(t.TempDir(), "nope")}).TenantKey(ctx, "acme"); err == nil {
		t.Errorf("expected error for missing key file")
	}
	if _, err := normalizeKey([]byte("too-short")); err == nil {
		t.Errorf("expected error for short key")
	}
	vault, err := OpenSQLiteVault(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("OpenSQLiteVault: %v", err)
	}
	defer func() { _ = vault.Close() }()

	tb := NewToolbox(db, ToolboxOptions{Vault: vault, KeyProvider: kp, Tenant: "acme"})
	defs := tb.Definitions()
	if len(defs) != 4 {
		t.Fatalf("expected 4 tool definitions, got %d", len(defs))
	}

	// Unknown tool & malformed JSON & unknown driver paths.
	if _, err := tb.Call(ctx, "connector_nope", json.RawMessage(`{}`)); err == nil {
		t.Errorf("expected error for unknown tool")
	}
	for _, tool := range []string{"connector_introspect", "connector_plan", "connector_run", "connector_unmask"} {
		if _, err := tb.Call(ctx, tool, json.RawMessage(`{bad`)); err == nil {
			t.Errorf("expected JSON unmarshal error on %s", tool)
		}
	}
	for _, tool := range []string{"connector_introspect", "connector_plan", "connector_run"} {
		if _, err := tb.Call(ctx, tool, json.RawMessage(`{"driver":"oracle","dsn":"x"}`)); err == nil {
			t.Errorf("expected unknown driver error on %s", tool)
		}
	}

	// Unmask without vault/key fails cleanly; with vault/key succeeds.
	noVaultTB := NewToolbox(db, ToolboxOptions{})
	if _, err := noVaultTB.Call(ctx, "connector_unmask", json.RawMessage(`{"tokens":["tok1"]}`)); err == nil {
		t.Errorf("expected unmask error without vault/key")
	}
	tok, err := vault.Put(ctx, "acme", "email", "alice@example.com", kp)
	if err != nil {
		t.Fatalf("vault.Put: %v", err)
	}
	rawIn, _ := json.Marshal(map[string]any{"tokens": []string{tok}})
	got, err := tb.Call(ctx, "connector_unmask", rawIn)
	if err != nil {
		t.Fatalf("connector_unmask: %v", err)
	}
	m, ok := got.(map[string]string)
	if !ok || m[tok] != "alice@example.com" {
		t.Fatalf("unexpected unmask output: %#v", got)
	}

	// Polling change source error & watermark serialization.
	if _, err := NewPollingChangeSource("oracle", "dsn", PollingOptions{}); err == nil {
		t.Errorf("expected unknown driver error on NewPollingChangeSource")
	}
	pcs := &pollingChangeSource{watermarks: map[string]string{"users": "2026-12-01T00:00:00Z"}}
	wm, err := pcs.WatermarkJSON()
	if err != nil || wm == "" {
		t.Fatalf("WatermarkJSON: err=%v wm=%q", err, wm)
	}
	pcs2 := &pollingChangeSource{watermarks: map[string]string{}}
	if err := pcs2.LoadWatermarks(""); err != nil {
		t.Fatalf("LoadWatermarks empty: %v", err)
	}
	if err := pcs2.LoadWatermarks(wm); err != nil || pcs2.watermarks["users"] != "2026-12-01T00:00:00Z" {
		t.Fatalf("LoadWatermarks restore: err=%v map=%+v", err, pcs2.watermarks)
	}
	if err := pcs2.LoadWatermarks("{bad"); err == nil {
		t.Errorf("expected LoadWatermarks invalid JSON error")
	}
}
