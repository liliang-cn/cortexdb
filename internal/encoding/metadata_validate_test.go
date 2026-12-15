package encoding

import (
	"math"
	"testing"
)

func TestEncodeDecodeMetadataAndValidateVector(t *testing.T) {
	if s, err := EncodeMetadata(nil); err != nil || s != "" {
		t.Fatalf("EncodeMetadata(nil): s=%q err=%v", s, err)
	}
	encoded, err := EncodeMetadata(map[string]string{"env": "prod", "team": "core"})
	if err != nil || encoded == "" {
		t.Fatalf("EncodeMetadata: s=%q err=%v", encoded, err)
	}
	decoded, err := DecodeMetadata(encoded)
	if err != nil || decoded["env"] != "prod" || decoded["team"] != "core" {
		t.Fatalf("DecodeMetadata: got=%v err=%v", decoded, err)
	}
	if m, err := DecodeMetadata(""); err != nil || m != nil {
		t.Fatalf("DecodeMetadata empty: got=%v err=%v", m, err)
	}
	if _, err := DecodeMetadata("{bad json"); err == nil {
		t.Errorf("expected error for malformed metadata JSON")
	}

	// ValidateEmbedding & ValidateVector
	if err := ValidateEmbedding([]float32{1, 2, 3}, 3); err != nil {
		t.Fatalf("ValidateEmbedding valid: %v", err)
	}
	if err := ValidateEmbedding([]float32{1, 2, 3}, 0); err != nil {
		t.Fatalf("ValidateEmbedding auto-dim: %v", err)
	}
	if err := ValidateEmbedding([]float32{1, 2}, 3); err == nil {
		t.Errorf("expected dimension mismatch error")
	}
	if err := ValidateVector(nil); err == nil {
		t.Errorf("expected error for nil vector")
	}
	if err := ValidateVector([]float32{}); err == nil {
		t.Errorf("expected error for empty vector")
	}
	if err := ValidateVector([]float32{1, float32(math.NaN())}); err == nil {
		t.Errorf("expected error for NaN vector")
	}
	if err := ValidateVector([]float32{1, float32(math.Inf(1))}); err == nil {
		t.Errorf("expected error for +Inf vector")
	}
	if err := ValidateVector([]float32{1, float32(math.Inf(-1))}); err == nil {
		t.Errorf("expected error for -Inf vector")
	}
}
