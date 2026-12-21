// Package memorygate shares the memory review filter between recall and the
// two message stores. Ordinary chat history does not opt in.
package memorygate

import (
	"context"

	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

const (
	StatusKey = "_review_status"
	Proposed  = "proposed"
	Rejected  = "rejected"
)

type key struct{}

// With marks a scored message lookup as subject to review.
func With(ctx context.Context) context.Context {
	return context.WithValue(ctx, key{}, true)
}

func Enabled(ctx context.Context) bool {
	enabled, _ := ctx.Value(key{}).(bool)
	return enabled
}

// Clause excludes hidden rows before the candidate limit. An unstamped
// memory remains visible. The caller supplies a trusted column name.
func Clause(d sqldialect.Dialect, metadataColumn string) string {
	status := d.JSONTextGuarded(metadataColumn, StatusKey)
	return ` AND (` + status + ` IS NULL OR ` + status + ` NOT IN ('` + Proposed + `', '` + Rejected + `'))`
}
