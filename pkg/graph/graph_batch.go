package graph

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
	"strings"
	"time"
)

// BatchNodeOperation represents a batch operation for nodes
type BatchNodeOperation struct {
	Nodes []*GraphNode
}

// BatchEdgeOperation represents a batch operation for edges
type BatchEdgeOperation struct {
	Edges []*GraphEdge
}

// BatchResult contains the results of a batch operation.
//
// A batch is partial by design: one rejected row does not roll the others back,
// so the batch functions report per-row failures here and reserve their error
// return for failures of the batch itself (transaction, prepare, commit). That
// makes it easy to lose writes without noticing — a caller that only checks err
// sees success for a batch in which every row was rejected. Call Err to fold the
// per-row failures back into a normal error before reporting success upwards.
type BatchResult struct {
	SuccessCount int
	FailedCount  int
	Errors       []error
	// ClosedEdges lists prior edges closed by write-time single-valued
	// supersession during this batch, in closure order.
	ClosedEdges []ClosedEdge
}

// Err returns the per-row failures of a batch joined into a single error, or nil
// when every row the caller supplied was written.
//
// Only rows that actually failed are reported: the delete batches count ids that
// matched nothing as failed without recording an error, because "not there" is
// not a failure to delete. The upsert batches record an error for every failure
// they count.
func (r *BatchResult) Err() error {
	if r == nil || len(r.Errors) == 0 {
		return nil
	}
	return errors.Join(r.Errors...)
}

// UpsertNodesBatch inserts or updates multiple nodes in a single transaction
func (g *GraphStore) UpsertNodesBatch(ctx context.Context, nodes []*GraphNode) (*BatchResult, error) {
	if len(nodes) == 0 {
		return &BatchResult{}, nil
	}

	result := &BatchResult{
		Errors: make([]error, 0),
	}

	// The tables have to exist before the first row is written. Callers reached
	// this through paths that never initialised the schema, and every row then
	// failed with "no such table: graph_nodes" — recorded per row rather than
	// returned, so the batch looked successful. Cheap after the first call.
	if err := g.InitGraphSchema(ctx); err != nil {
		return nil, fmt.Errorf("init graph schema: %w", err)
	}

	// Start transaction
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Two statements per row, not one: the archive closes the version this
	// write replaces, prepared alongside the upsert so a batch pays one index
	// probe per row rather than a round trip. It writes nothing for a node that
	// is new or unchanged, which is nearly all of them on an ingest.
	stmt, archive, err := g.prepareNodeUpsert(ctx, tx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close(); _ = archive.Close() }()

	// Process each node
	for _, node := range nodes {
		if node == nil || node.ID == "" {
			result.Errors = append(result.Errors, fmt.Errorf("invalid node: missing ID"))
			result.FailedCount++
			continue
		}

		// Encode vector; a node may have none (see UpsertNode).
		vectorBytes, err := encodeNodeVector(node.Vector)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("failed to encode vector for %s: %w", node.ID, err))
			result.FailedCount++
			continue
		}

		// Encode properties
		var propertiesJSON []byte
		if node.Properties != nil {
			propertiesJSON, err = json.Marshal(node.Properties)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Errorf("failed to encode properties for %s: %w", node.ID, err))
				result.FailedCount++
				continue
			}
		}

		at, recorded := g.versionStamps(node.ValidFrom)
		if _, err = archive.ExecContext(ctx, archiveNodeVersionArgs(ctx, at, recorded, node.ID,
			node.Content, node.NodeType, string(propertiesJSON))...); err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("failed to archive node version %s: %w", node.ID, err))
			result.FailedCount++
			continue
		}
		if err = g.archiveNodeCorrection(ctx, tx, node.ID, at, recorded,
			node.Content, node.NodeType, string(propertiesJSON)); err != nil {
			result.Errors = append(result.Errors, err)
			result.FailedCount++
			continue
		}

		// Execute insert
		_, err = stmt.ExecContext(ctx,
			node.ID,
			vectorBytes,
			node.Content,
			node.NodeType,
			string(propertiesJSON),
			at,
			recorded,
		)

		if err == nil && g.vecCap.Enabled {
			err = g.pgUpsertVector(ctx, tx, node.ID, node.Vector)
		}
		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("failed to insert node %s: %w", node.ID, err))
			result.FailedCount++
		} else {
			result.SuccessCount++
		}
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return result, nil
}

// DeleteNodesBatch deletes multiple nodes in a single transaction
func (g *GraphStore) DeleteNodesBatch(ctx context.Context, nodeIDs []string) (*BatchResult, error) {
	if len(nodeIDs) == 0 {
		return &BatchResult{}, nil
	}

	result := &BatchResult{
		Errors: make([]error, 0),
	}

	if err := g.InitGraphSchema(ctx); err != nil {
		return nil, fmt.Errorf("init graph schema: %w", err)
	}

	// Start transaction
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := g.archiveNodes(ctx, tx, nodeIDs, g.clock.now()); err != nil {
		return nil, err
	}

	var rowsAffected int64
	for _, chunk := range idChunks(nodeIDs) {
		holes, args := placeholderList(chunk)
		query := "DELETE FROM graph_nodes WHERE id IN (" + holes + ")"
		res, err := g.txExec(ctx, tx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("failed to delete nodes: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("failed to get rows affected: %w", err)
		}
		rowsAffected += n
	}

	result.SuccessCount = int(rowsAffected)
	result.FailedCount = len(nodeIDs) - result.SuccessCount

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return result, nil
}

// UpsertEdgesBatch inserts or updates multiple edges in a single transaction
func (g *GraphStore) UpsertEdgesBatch(ctx context.Context, edges []*GraphEdge) (*BatchResult, error) {
	if len(edges) == 0 {
		return &BatchResult{}, nil
	}

	result := &BatchResult{
		Errors: make([]error, 0),
	}

	if err := g.InitGraphSchema(ctx); err != nil {
		return nil, fmt.Errorf("init graph schema: %w", err)
	}

	// Start transaction
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Prepare statement for batch insert
	stmt, archive, err := g.prepareEdgeUpsert(ctx, tx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close(); _ = archive.Close() }()

	// Process each edge
	for _, edge := range edges {
		if edge == nil || edge.ID == "" {
			result.Errors = append(result.Errors, fmt.Errorf("invalid edge: missing ID"))
			result.FailedCount++
			continue
		}

		if edge.FromNodeID == "" || edge.ToNodeID == "" {
			result.Errors = append(result.Errors, fmt.Errorf("invalid edge %s: missing node IDs", edge.ID))
			result.FailedCount++
			continue
		}

		// Set default weight
		if edge.Weight == 0 {
			edge.Weight = 1.0
		}

		// Encode properties
		var propertiesJSON []byte
		if edge.Properties != nil {
			propertiesJSON, err = json.Marshal(edge.Properties)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Errorf("failed to encode properties for edge %s: %w", edge.ID, err))
				result.FailedCount++
				continue
			}
		}

		// Encode vector if present
		var vectorBytes []byte
		if len(edge.Vector) > 0 {
			vectorBytes, err = encoding.EncodeVector(edge.Vector)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Errorf("failed to encode vector for edge %s: %w", edge.ID, err))
				result.FailedCount++
				continue
			}
		}

		at, recorded := g.versionStamps(edge.ValidFrom)
		if rule, ok := supersessionFrom(ctx); ok {
			closed, err := g.supersedePriorEdges(ctx, tx, rule, edge, at, recorded)
			if err != nil {
				return nil, err
			}
			result.ClosedEdges = append(result.ClosedEdges, closed...)
		}
		if _, err = archive.ExecContext(ctx, archiveEdgeVersionArgs(ctx, at, recorded, edge.ID, edge.FromNodeID, edge.ToNodeID,
			edge.EdgeType, edge.Weight, string(propertiesJSON))...); err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("failed to archive edge version %s: %w", edge.ID, err))
			result.FailedCount++
			continue
		}
		if err = g.archiveEdgeCorrection(ctx, tx, edge.ID, at, recorded, edge.FromNodeID, edge.ToNodeID,
			edge.EdgeType, edge.Weight, string(propertiesJSON)); err != nil {
			result.Errors = append(result.Errors, err)
			result.FailedCount++
			continue
		}

		// Execute insert
		_, err = stmt.ExecContext(ctx,
			edge.ID,
			edge.FromNodeID,
			edge.ToNodeID,
			edge.EdgeType,
			edge.Weight,
			string(propertiesJSON),
			vectorBytes,
			at,
			recorded,
		)

		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("failed to insert edge %s: %w", edge.ID, err))
			result.FailedCount++
		} else {
			result.SuccessCount++
		}
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return result, nil
}

// DeleteEdgesBatch deletes multiple edges in a single transaction
func (g *GraphStore) DeleteEdgesBatch(ctx context.Context, edgeIDs []string) (*BatchResult, error) {
	if len(edgeIDs) == 0 {
		return &BatchResult{}, nil
	}

	result := &BatchResult{
		Errors: make([]error, 0),
	}

	if err := g.InitGraphSchema(ctx); err != nil {
		return nil, fmt.Errorf("init graph schema: %w", err)
	}

	// Start transaction
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := g.archiveEdges(ctx, tx, edgeIDs, g.clock.now(), "id"); err != nil {
		return nil, err
	}

	var rowsAffected int64
	for _, chunk := range idChunks(edgeIDs) {
		holes, args := placeholderList(chunk)
		query := "DELETE FROM graph_edges WHERE id IN (" + holes + ")"
		res, err := g.txExec(ctx, tx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("failed to delete edges: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("failed to get rows affected: %w", err)
		}
		rowsAffected += n
	}

	result.SuccessCount = int(rowsAffected)
	result.FailedCount = len(edgeIDs) - result.SuccessCount

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return result, nil
}

// maxNodeIDsPerQuery bounds how many ids go into one IN (...) list.
//
// One placeholder is bound per id and SQLite refuses more than 32766 of them,
// so an unchunked read failed on exactly the ingests large enough to care —
// with "too many SQL variables", from a read the caller never asked for. 999
// is the conservative bound pkg/cortexdb already uses for the same reason.
const maxNodeIDsPerQuery = 999

// GetNodesBatch retrieves multiple nodes by their IDs.
//
// The result contains only the ids that exist, in no guaranteed order, which
// is what it always did — chunking does not change that contract.
func (g *GraphStore) GetNodesBatch(ctx context.Context, nodeIDs []string) ([]*GraphNode, error) {
	if len(nodeIDs) == 0 {
		return []*GraphNode{}, nil
	}
	if len(nodeIDs) > maxNodeIDsPerQuery {
		out := make([]*GraphNode, 0, len(nodeIDs))
		for start := 0; start < len(nodeIDs); start += maxNodeIDsPerQuery {
			end := min(start+maxNodeIDsPerQuery, len(nodeIDs))
			batch, err := g.GetNodesBatch(ctx, nodeIDs[start:end])
			if err != nil {
				return nil, err
			}
			out = append(out, batch...)
		}
		return out, nil
	}

	// Build query with placeholders
	placeholders := make([]string, len(nodeIDs))
	args := make([]interface{}, len(nodeIDs))
	for i, id := range nodeIDs {
		placeholders[i] = "?"
		args[i] = id
	}

	src, srcArgs := g.nodeSource(ctx)
	query := fmt.Sprintf(`
		SELECT id, vector, content, node_type, properties, created_at, updated_at`+temporalSelect+`
		FROM `+src+` AS n
		WHERE id IN (%s)
	`, strings.Join(placeholders, ","))

	rows, err := g.query(ctx, query, append(srcArgs, args...)...)
	if err != nil {
		return nil, fmt.Errorf("failed to query nodes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	nodes := make([]*GraphNode, 0, len(nodeIDs))
	for rows.Next() {
		var node GraphNode
		var vectorBytes []byte
		var propertiesJSON sql.NullString
		var tt temporalScan

		err := rows.Scan(
			&node.ID,
			&vectorBytes,
			&node.Content,
			&node.NodeType,
			&propertiesJSON,
			&node.CreatedAt,
			&node.UpdatedAt,
			&tt.validFrom, &tt.validTo, &tt.recordedAt, &tt.retractedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan node: %w", err)
		}
		tt.applyNode(&node)

		// Decode vector
		node.Vector, err = encoding.DecodeVector(vectorBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to decode vector: %w", err)
		}

		// Decode properties
		if propertiesJSON.Valid && propertiesJSON.String != "" {
			err = json.Unmarshal([]byte(propertiesJSON.String), &node.Properties)
			if err != nil {
				return nil, fmt.Errorf("failed to decode properties: %w", err)
			}
		}

		nodes = append(nodes, &node)
	}

	return nodes, rows.Err()
}

// GetEdgesBatch retrieves multiple edges by their IDs
func (g *GraphStore) GetEdgesBatch(ctx context.Context, edgeIDs []string) ([]*GraphEdge, error) {
	if len(edgeIDs) == 0 {
		return []*GraphEdge{}, nil
	}

	seen := make(map[string]struct{}, len(edgeIDs))
	uniqueIDs := make([]string, 0, len(edgeIDs))
	for _, id := range edgeIDs {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}

	src, srcArgs := g.edgeSource(ctx)
	chunks := idChunks(uniqueIDs)
	edges := make([]*GraphEdge, 0, len(uniqueIDs))

	for _, chunk := range chunks {
		holes, args := placeholderList(chunk)
		query := `
		SELECT id, from_node_id, to_node_id, edge_type, weight, properties, vector, created_at` + temporalSelect + `
		FROM ` + src + ` AS e
		WHERE id IN (` + holes + `)
		ORDER BY id
	`
		qargs := make([]any, 0, len(srcArgs)+len(args))
		qargs = append(qargs, srcArgs...)
		qargs = append(qargs, args...)

		rows, err := g.query(ctx, query, qargs...)
		if err != nil {
			return nil, fmt.Errorf("failed to query edges: %w", err)
		}

		for rows.Next() {
			var edge GraphEdge
			var propertiesJSON sql.NullString
			var vectorBytes []byte
			var tt temporalScan

			err := rows.Scan(
				&edge.ID,
				&edge.FromNodeID,
				&edge.ToNodeID,
				&edge.EdgeType,
				&edge.Weight,
				&propertiesJSON,
				&vectorBytes,
				&edge.CreatedAt,
				&tt.validFrom, &tt.validTo, &tt.recordedAt, &tt.retractedAt,
			)
			if err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("failed to scan edge: %w", err)
			}
			tt.applyEdge(&edge)

			// Decode properties
			if propertiesJSON.Valid && propertiesJSON.String != "" {
				err = json.Unmarshal([]byte(propertiesJSON.String), &edge.Properties)
				if err != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("failed to decode properties: %w", err)
				}
			}

			// Decode vector if present
			if len(vectorBytes) > 0 {
				edge.Vector, err = encoding.DecodeVector(vectorBytes)
				if err != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("failed to decode vector: %w", err)
				}
			}

			edges = append(edges, &edge)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	if len(chunks) > 1 {
		sortEdgesByID(edges)
	}
	return edges, nil
}

// BatchGraphOperation allows multiple graph operations in a single transaction
type BatchGraphOperation struct {
	NodeUpserts []*GraphNode
	NodeDeletes []string
	EdgeUpserts []*GraphEdge
	EdgeDeletes []string
}

// ExecuteBatch executes multiple graph operations in a single transaction
func (g *GraphStore) ExecuteBatch(ctx context.Context, ops *BatchGraphOperation) (*BatchResult, error) {
	if ops == nil {
		return &BatchResult{}, nil
	}

	result := &BatchResult{
		Errors: make([]error, 0),
	}

	if err := g.InitGraphSchema(ctx); err != nil {
		return nil, fmt.Errorf("init graph schema: %w", err)
	}

	// Start transaction
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Process node upserts
	if len(ops.NodeUpserts) > 0 {
		nodeResult, err := g.upsertNodesBatchTx(ctx, tx, ops.NodeUpserts)
		if err != nil {
			return nil, fmt.Errorf("failed to upsert nodes: %w", err)
		}
		result.SuccessCount += nodeResult.SuccessCount
		result.FailedCount += nodeResult.FailedCount
		result.Errors = append(result.Errors, nodeResult.Errors...)
	}

	// Process node deletes
	if len(ops.NodeDeletes) > 0 {
		deleteResult, err := g.deleteNodesBatchTx(ctx, tx, ops.NodeDeletes)
		if err != nil {
			return nil, fmt.Errorf("failed to delete nodes: %w", err)
		}
		result.SuccessCount += deleteResult.SuccessCount
		result.FailedCount += deleteResult.FailedCount
	}

	// Process edge upserts
	if len(ops.EdgeUpserts) > 0 {
		edgeResult, err := g.upsertEdgesBatchTx(ctx, tx, ops.EdgeUpserts)
		if err != nil {
			return nil, fmt.Errorf("failed to upsert edges: %w", err)
		}
		result.SuccessCount += edgeResult.SuccessCount
		result.FailedCount += edgeResult.FailedCount
		result.Errors = append(result.Errors, edgeResult.Errors...)
	}

	// Process edge deletes
	if len(ops.EdgeDeletes) > 0 {
		deleteResult, err := g.deleteEdgesBatchTx(ctx, tx, ops.EdgeDeletes)
		if err != nil {
			return nil, fmt.Errorf("failed to delete edges: %w", err)
		}
		result.SuccessCount += deleteResult.SuccessCount
		result.FailedCount += deleteResult.FailedCount
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return result, nil
}

// Helper functions for transaction-based operations

func (g *GraphStore) upsertNodesBatchTx(ctx context.Context, tx *sql.Tx, nodes []*GraphNode) (*BatchResult, error) {
	result := &BatchResult{Errors: make([]error, 0)}

	stmt, archive, err := g.prepareNodeUpsert(ctx, tx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close(); _ = archive.Close() }()

	for _, node := range nodes {
		if node == nil || node.ID == "" {
			// Recorded, not just counted: Err folds the per-row failures into an
			// error for callers, and a silently counted one would be invisible there.
			result.Errors = append(result.Errors, fmt.Errorf("invalid node: missing ID"))
			result.FailedCount++
			continue
		}

		vectorBytes, _ := encodeNodeVector(node.Vector)
		var propertiesJSON []byte
		if node.Properties != nil {
			propertiesJSON, _ = json.Marshal(node.Properties)
		}

		at, recorded := g.versionStamps(node.ValidFrom)
		if _, err = archive.ExecContext(ctx, archiveNodeVersionArgs(ctx, at, recorded, node.ID,
			node.Content, node.NodeType, string(propertiesJSON))...); err != nil {
			result.FailedCount++
			result.Errors = append(result.Errors, err)
			continue
		}
		if err = g.archiveNodeCorrection(ctx, tx, node.ID, at, recorded,
			node.Content, node.NodeType, string(propertiesJSON)); err != nil {
			result.FailedCount++
			result.Errors = append(result.Errors, err)
			continue
		}
		_, err = stmt.ExecContext(ctx, node.ID, vectorBytes, node.Content, node.NodeType,
			string(propertiesJSON), at, recorded)
		// The vector mirror goes in the same transaction: a node and the row
		// that makes it findable are written together or not at all.
		if err == nil && g.vecCap.Enabled {
			err = g.pgUpsertVector(ctx, tx, node.ID, node.Vector)
		}
		if err != nil {
			result.FailedCount++
			result.Errors = append(result.Errors, err)
		} else {
			result.SuccessCount++
		}
	}

	return result, nil
}

func (g *GraphStore) deleteNodesBatchTx(ctx context.Context, tx *sql.Tx, nodeIDs []string) (*BatchResult, error) {
	return g.deleteNodesBatchAtTx(ctx, tx, nodeIDs, g.clock.now())
}

// deleteNodesBatchAtTx is deleteNodesBatchTx at an instant the caller
// reserved, for a write that closes several things at once.
func (g *GraphStore) deleteNodesBatchAtTx(ctx context.Context, tx *sql.Tx, nodeIDs []string, at time.Time) (*BatchResult, error) {
	result := &BatchResult{}

	if len(nodeIDs) == 0 {
		return result, nil
	}

	placeholders := make([]string, len(nodeIDs))
	args := make([]interface{}, len(nodeIDs))
	for i, id := range nodeIDs {
		placeholders[i] = "?"
		args[i] = id
	}

	// Retraction, not a hard delete: the rows and every edge touching them are
	// recorded first, in this transaction, so a crash between the two cannot
	// leave a fact that vanished without a trace.
	if err := g.archiveNodes(ctx, tx, nodeIDs, at); err != nil {
		return nil, err
	}

	query := fmt.Sprintf("DELETE FROM graph_nodes WHERE id IN (%s)", strings.Join(placeholders, ","))
	res, err := g.txExec(ctx, tx, query, args...)
	if err != nil {
		return nil, err
	}

	rowsAffected, _ := res.RowsAffected()
	result.SuccessCount = int(rowsAffected)
	result.FailedCount = len(nodeIDs) - result.SuccessCount

	return result, nil
}

func (g *GraphStore) upsertEdgesBatchTx(ctx context.Context, tx *sql.Tx, edges []*GraphEdge) (*BatchResult, error) {
	result := &BatchResult{Errors: make([]error, 0)}

	stmt, archive, err := g.prepareEdgeUpsert(ctx, tx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close(); _ = archive.Close() }()

	for _, edge := range edges {
		if edge == nil || edge.ID == "" || edge.FromNodeID == "" || edge.ToNodeID == "" {
			result.Errors = append(result.Errors, fmt.Errorf("invalid edge: missing ID or node IDs"))
			result.FailedCount++
			continue
		}

		if edge.Weight == 0 {
			edge.Weight = 1.0
		}

		var propertiesJSON []byte
		if edge.Properties != nil {
			propertiesJSON, _ = json.Marshal(edge.Properties)
		}

		var vectorBytes []byte
		if len(edge.Vector) > 0 {
			vectorBytes, _ = encoding.EncodeVector(edge.Vector)
		}

		at, recorded := g.versionStamps(edge.ValidFrom)
		if rule, ok := supersessionFrom(ctx); ok {
			closed, err := g.supersedePriorEdges(ctx, tx, rule, edge, at, recorded)
			if err != nil {
				return nil, err
			}
			result.ClosedEdges = append(result.ClosedEdges, closed...)
		}
		if _, err = archive.ExecContext(ctx, archiveEdgeVersionArgs(ctx, at, recorded, edge.ID, edge.FromNodeID, edge.ToNodeID,
			edge.EdgeType, edge.Weight, string(propertiesJSON))...); err != nil {
			result.FailedCount++
			result.Errors = append(result.Errors, err)
			continue
		}
		if err = g.archiveEdgeCorrection(ctx, tx, edge.ID, at, recorded, edge.FromNodeID, edge.ToNodeID,
			edge.EdgeType, edge.Weight, string(propertiesJSON)); err != nil {
			result.FailedCount++
			result.Errors = append(result.Errors, err)
			continue
		}
		_, err = stmt.ExecContext(ctx, edge.ID, edge.FromNodeID, edge.ToNodeID, edge.EdgeType,
			edge.Weight, string(propertiesJSON), vectorBytes, at, recorded)
		if err != nil {
			result.FailedCount++
			result.Errors = append(result.Errors, err)
		} else {
			result.SuccessCount++
		}
	}

	return result, nil
}

func (g *GraphStore) deleteEdgesBatchTx(ctx context.Context, tx *sql.Tx, edgeIDs []string) (*BatchResult, error) {
	result := &BatchResult{}

	if len(edgeIDs) == 0 {
		return result, nil
	}

	placeholders := make([]string, len(edgeIDs))
	args := make([]interface{}, len(edgeIDs))
	for i, id := range edgeIDs {
		placeholders[i] = "?"
		args[i] = id
	}

	if err := g.archiveEdges(ctx, tx, edgeIDs, g.clock.now(), "id"); err != nil {
		return nil, err
	}

	query := fmt.Sprintf("DELETE FROM graph_edges WHERE id IN (%s)", strings.Join(placeholders, ","))
	res, err := g.txExec(ctx, tx, query, args...)
	if err != nil {
		return nil, err
	}

	rowsAffected, _ := res.RowsAffected()
	result.SuccessCount = int(rowsAffected)
	result.FailedCount = len(edgeIDs) - result.SuccessCount

	return result, nil
}
