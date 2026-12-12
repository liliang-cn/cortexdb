package graph

import "context"

// SyncDeletedNodeIDs removes committed graph-node deletions from the optional HNSW index.
func (g *GraphStore) SyncDeletedNodeIDs(ctx context.Context, nodeIDs []string) {
	g.syncHNSWDeletes(ctx, nodeIDs)
}
