package authz

import (
	"errors"
	"testing"
)

func TestAuthorizeOperationAndRows(t *testing.T) {
	ro := Key{ID: "ro-1", Clearance: ReadOnly}
	rw := Key{ID: "rw-1", Clearance: ReadWrite}

	// Unclassified operation is denied for both read-only and read-write keys.
	if err := rw.AuthorizeOperation("GET /unknown", Method{}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for unclassified op, got %v", err)
	}
	// Write denied for ReadOnly, allowed for ReadWrite; Read allowed for both.
	if err := ro.AuthorizeOperation("POST /v1/memory", Method{Access: Write}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for RO write, got %v", err)
	}
	if err := ro.AuthorizeOperation("GET /v1/memory", Method{Access: Read}); err != nil {
		t.Fatalf("expected nil for RO read, got %v", err)
	}
	if err := rw.AuthorizeOperation("POST /v1/memory", Method{Access: Write}); err != nil {
		t.Fatalf("expected nil for RW write, got %v", err)
	}

	// Unconfined key passes AuthorizeOperationRows immediately.
	if err := rw.AuthorizeOperationRows("GET /v1/memory", Method{Access: Read}, nil); err != nil {
		t.Fatalf("unconfined key should pass: %v", err)
	}

	confined := Key{
		ID:        "scoped-1",
		Clearance: ReadWrite,
		Scope:     Scope{UserID: "alice"},
	}
	// Unclassified & rowless & nil lookup branches.
	if err := confined.AuthorizeOperationRows("GET /x", Method{}, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for unclassified scoped op, got %v", err)
	}
	if err := confined.AuthorizeOperationRows("GET /health", Method{Access: Read, Rowless: true}, nil); err != nil {
		t.Fatalf("rowless op should pass: %v", err)
	}
	if err := confined.AuthorizeOperationRows("GET /v1/memory", Method{Access: Read}, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for nil lookup, got %v", err)
	}

	// Field not declared, unset, disallowed top, disallowed nested, and valid.
	if err := confined.AuthorizeOperationRows("GET /v1/memory", Method{Access: Read}, func(string) (string, []string, bool) {
		return "", nil, false
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for undeclared field, got %v", err)
	}
	if err := confined.AuthorizeOperationRows("GET /v1/memory", Method{Access: Read}, func(string) (string, []string, bool) {
		return "", nil, true
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for unset field, got %v", err)
	}
	if err := confined.AuthorizeOperationRows("GET /v1/memory", Method{Access: Read}, func(string) (string, []string, bool) {
		return "bob", nil, true
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for disallowed top value, got %v", err)
	}
	if err := confined.AuthorizeOperationRows("GET /v1/memory", Method{Access: Read}, func(string) (string, []string, bool) {
		return "alice", []string{"alice", "bob"}, true
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for disallowed nested value, got %v", err)
	}
	if err := confined.AuthorizeOperationRows("GET /v1/memory", Method{Access: Read}, func(string) (string, []string, bool) {
		return "alice", []string{"alice"}, true
	}); err != nil {
		t.Fatalf("expected nil for matching scope, got %v", err)
	}
}
