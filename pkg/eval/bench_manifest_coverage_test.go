package eval

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestBenchManifestVerifyAndLoadErrors(t *testing.T) {
	m, err := BenchManifest()
	if err != nil || len(m) == 0 {
		t.Fatalf("BenchManifest: len=%d err=%v", len(m), err)
	}
	names := BenchNames()
	if len(names) != len(m) {
		t.Fatalf("BenchNames: got %d want %d", len(names), len(m))
	}

	dir := t.TempDir()
	// Missing file error.
	if err := VerifyBenchFile(dir, BenchFile{Path: "missing.json", URL: "https://example.com"}); err == nil {
		t.Errorf("expected error for missing bench file")
	}

	// Valid file, wrong size, wrong sha256.
	content := []byte(`{"ok":true}`)
	sum := sha256.Sum256(content)
	goodHash := hex.EncodeToString(sum[:])
	fPath := filepath.Join(dir, "sub", "data.json")
	if err := os.MkdirAll(filepath.Dir(fPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(fPath, content, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := VerifyBenchFile(dir, BenchFile{Path: "sub/data.json", Size: int64(len(content)), SHA256: goodHash}); err != nil {
		t.Fatalf("VerifyBenchFile valid: %v", err)
	}
	if err := VerifyBenchFile(dir, BenchFile{Path: "sub/data.json", Size: 999, SHA256: goodHash}); err == nil {
		t.Errorf("expected size mismatch error")
	}
	if err := VerifyBenchFile(dir, BenchFile{Path: "sub/data.json", Size: int64(len(content)), SHA256: "deadbeef"}); err == nil {
		t.Errorf("expected sha256 mismatch error")
	}

	// LoadBench unknown benchmark & missing files for known benchmark.
	if _, err := LoadBench(dir, "unknown-bench"); err == nil {
		t.Errorf("expected error for unknown benchmark")
	}
	if _, err := LoadBench(dir, names[0]); err == nil {
		t.Errorf("expected verification error for missing benchmark files")
	}
}
