// Package chunkset carries the finite population of knowledge passages a
// retrieval request may score. One bound JSON array works across both stores
// without a parameter per id, connection-local tables or persistent writes.
package chunkset

import (
	"context"
	"encoding/json"

	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

type key struct{}

func With(ctx context.Context, ids []string) context.Context {
	if ids == nil {
		ids = []string{}
	}
	data, _ := json.Marshal(ids) // strings are always JSON encodable
	return context.WithValue(ctx, key{}, string(data))
}

func JSON(ctx context.Context) string {
	ids, _ := ctx.Value(key{}).(string)
	return ids
}

// Predicate uses a trusted column name and a single positional parameter.
func Predicate(kind sqldialect.Kind, column string) string {
	if kind == sqldialect.Postgres {
		return column + " IN (SELECT jsonb_array_elements_text(CAST(? AS jsonb)))"
	}
	return column + " IN (SELECT value FROM json_each(?))"
}
