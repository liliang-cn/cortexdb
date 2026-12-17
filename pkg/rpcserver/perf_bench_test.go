package rpcserver

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	rpcv1 "github.com/liliang-cn/cortexdb/v2/pkg/rpc/v1"
)

func BenchmarkRPCListTools(b *testing.B) {
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(b.TempDir(), "rpc_tools_bench.db")))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	svc := &toolsService{db: db}
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := svc.ListTools(ctx, &rpcv1.ListToolsRequest{})
		if err != nil || len(resp.Tools) == 0 {
			b.Fatalf("ListTools: err=%v len=%d", err, len(resp.GetTools()))
		}
	}
}
