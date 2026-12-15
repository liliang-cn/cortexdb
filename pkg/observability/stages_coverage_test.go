package observability

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestStagesLifecycleAndNilSafety(t *testing.T) {
	// Nil safety on receiver & context.
	var nilStages *Stages
	nilStages.Add("x", time.Millisecond)
	if nilStages.Names() != nil || nilStages.Millis() != nil || nilStages.String() != "" {
		t.Fatalf("nil Stages methods should return zero values")
	}
	if StagesFrom(nil) != nil || StagesFrom(context.Background()) != nil {
		t.Fatalf("expected nil StagesFrom without collector")
	}
	Time(context.Background(), "noop")()

	// Active collector.
	ctx, st := WithStages(context.Background())
	if StagesFrom(ctx) != st {
		t.Fatalf("StagesFrom did not return attached collector")
	}
	if st.String() != "" {
		t.Fatalf("expected empty String before any stage, got %q", st.String())
	}

	stop := Time(ctx, "embed")
	stop()
	st.Add("vector", 20*time.Millisecond)
	st.Add("vector", 30*time.Millisecond)

	names := st.Names()
	if len(names) != 2 || names[0] != "embed" || names[1] != "vector" {
		t.Fatalf("unexpected stage order: %v", names)
	}
	ms := st.Millis()
	if ms["vector"] != 50 {
		t.Fatalf("expected vector=50ms, got %v", ms)
	}
	s := st.String()
	if !strings.Contains(s, "embed=") || !strings.Contains(s, "vector=0.05s×2") {
		t.Fatalf("unexpected stages string: %q", s)
	}
}
