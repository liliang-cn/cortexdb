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
	//lint:ignore SA1012 a nil context is the case under test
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

func TestCallLifecycleNilSafetyAndClientEncoding(t *testing.T) {
	// Nil safety on Call receiver & context helpers.
	var nilCall *Call
	if nilCall.ID() != "" || nilCall.TraceID() != "" || nilCall.SpanID() != "" || nilCall.ParentSpanID() != "" || nilCall.Traceparent() != "" {
		t.Fatalf("expected empty strings from nil Call")
	}
	if nilCall.Key() != "" || nilCall.Recall() != nil || nilCall.Span().TraceID != "" || nilCall.Client().Host != "" {
		t.Fatalf("expected zero values from nil Call")
	}
	nilCall.SetKey("k")
	nilCall.SetClient(ClientInfo{Host: "h"})
	//lint:ignore SA1012 a nil context is the case under test
	if CallFrom(nil) != nil || RequestID(context.Background()) != "" {
		t.Fatalf("expected empty RequestID without call")
	}
	NoteRecall(context.Background(), RecallNote{Tool: "noop"})

	// ValidRequestID edge cases.
	if ValidRequestID("") || ValidRequestID("bad space") || ValidRequestID(strings.Repeat("a", MaxRequestIDBytes+1)) {
		t.Errorf("expected invalid request IDs to be rejected")
	}
	if !ValidRequestID("req-123_abc.def:1") {
		t.Errorf("expected valid request ID")
	}

	// WithCall mints ID on invalid input, reuses existing Call on nested WithCall.
	ctx, c := WithCall(context.Background(), "invalid id!")
	if c.ID() == "" || c.TraceID() == "" || c.SpanID() == "" || c.Traceparent() == "" {
		t.Fatalf("expected populated root call: %+v", c)
	}
	ctx2, c2 := WithCall(ctx, "other-id")
	if c2 != c || RequestID(ctx2) != c.ID() {
		t.Fatalf("expected nested WithCall to preserve existing Call")
	}

	// Child span from parent traceparent.
	childCtx, child := WithCall(WithTraceparent(context.Background(), c.Traceparent(), ""), "req-child-1")
	if child.ID() != "req-child-1" || child.ParentSpanID() != c.SpanID() || child.TraceID() != c.TraceID() {
		t.Fatalf("unexpected child call span linkage: child=%+v parent=%+v", child, c)
	}
	child.SetKey("key-1")
	child.SetClient(ClientInfo{Host: "mac", Project: "cortexdb", Agent: "agy"})
	NoteRecall(childCtx, RecallNote{Tool: "knowledge_memory_recall", Hits: 3})
	if child.Key() != "key-1" || child.Client().Agent != "agy" || child.Recall() == nil || child.Recall().Hits != 3 {
		t.Fatalf("unexpected call annotations")
	}

	// Client value encoding/decoding/cleaning with control chars, CJK, and >128 bytes.
	enc := EncodeClientValue("项目\x00测试\x7f" + strings.Repeat("a", 200))
	dec := DecodeClientValue(enc)
	if len(dec) == 0 || len(dec) > maxClientInfoBytes || strings.ContainsAny(dec, "\x00\x7f") {
		t.Fatalf("unexpected decoded client value: %q (len=%d)", dec, len(dec))
	}
}
