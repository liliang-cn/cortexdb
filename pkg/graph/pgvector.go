package graph

// Vector search that happens in the database.
//
// Without this, a hybrid search on PostgreSQL falls back to GetAllNodes: every
// node in the table is loaded and scored in Go. That is fine for a brain with a
// few thousand nodes and untenable for the deployment this backend exists to
// serve. pgvector moves the top-k into SQL, where an index can serve it.
//
// It is optional on purpose. pgvector is an extension, and the account CortexDB
// connects with may not be allowed to create it. A missing extension therefore
// degrades to the scan that was already there and says so once, rather than
// refusing to start — the graph is still correct, just slower.
//
// Vectors live in their own table rather than as a second column on
// graph_nodes. graph_nodes.vector stays exactly as it is, encoded the same way
// on both backends, so nothing that reads a node changes and this whole file
// can be dropped by dropping one table.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
	"github.com/liliang-cn/cortexdb/v2/internal/pgscan"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// pgvectorMaxIndexedDims is where pgvector stops being able to index float32
// `vector` columns. halfvec extends HNSW to 4000 dimensions (pgvector >= 0.7),
// covering 3072-dimensional models (OpenAI text-embedding-3-large, Gemini);
// 4096-dimensional models (qwen3-embedding) still fall back to exact search.
const (
	pgvectorMaxIndexedDims = 2000
	pgvectorMaxHalfvecDims = 4000
)

// vectorCapability is what this backend can actually do, reported rather than
// assumed.
//
// The same shape as the sandbox backends in harness reporting what they really
// enforce: a caller that must guess whether its search is indexed will guess
// wrong, and the wrongness only shows up as latency under load.
type vectorCapability struct {
	// Enabled is true when pgvector is present and the vector table exists.
	Enabled bool
	// Indexed is true when an ANN index serves the search. False means exact
	// search: correct, and linear in table size.
	Indexed bool
	// Halfvec is true when the ANN index is an HNSW expression index over
	// embedding::halfvec(Dimensions) (used for 2001..4000 dimensions).
	Halfvec bool
	// Dimensions the table was created for; 0 when unconstrained.
	Dimensions int
	// Reason explains a false in either flag, in words meant for a human
	// reading a log line.
	Reason string
}

// initPgVector prepares in-database vector search, reporting what it managed.
//
// Never returns an error for a missing or forbidden extension: that is a
// deployment fact, not a fault, and the caller has a working fallback.
func (g *GraphStore) initPgVector(ctx context.Context, dim int) vectorCapability {
	if g.dialect == nil || g.dialect.Kind() != sqldialect.Postgres {
		return vectorCapability{Reason: "not a PostgreSQL backend"}
	}

	// A lost CREATE EXTENSION race used to be recorded here as "pgvector
	// unavailable" and believed for the life of this store, so a momentary
	// collision at startup demoted every later search to an exact scan.
	if err := sqldialect.EnsureExtension(ctx, g.db, "vector"); err != nil {
		return vectorCapability{Reason: "pgvector unavailable: " + err.Error()}
	}

	// An unconstrained `vector` column accepts any width but cannot be
	// indexed, so a known dimension is worth having. dim <= 0 means the store
	// is still auto-detecting.
	colType := "vector"
	if dim > 0 {
		colType = fmt.Sprintf("vector(%d)", dim)
	}
	ddl := fmt.Sprintf(`
	CREATE TABLE IF NOT EXISTS graph_node_vectors (
		node_id   TEXT PRIMARY KEY REFERENCES graph_nodes(id) ON DELETE CASCADE,
		embedding %s NOT NULL
	)`, colType)
	if _, err := g.db.ExecContext(ctx, ddl); err != nil {
		return vectorCapability{Reason: "vector table: " + err.Error()}
	}
	// The table may predate this store's settings, created at another width
	// by an earlier open (another embedder, or the 64 of an unset dimension):
	// what it accepts is its column's, not the config's. pgvector keeps a
	// vector column's width as its type modifier, -1 when it has none; a
	// column without one takes any width, and the config's then keeps the
	// table to one.
	var width int
	if err := g.db.QueryRowContext(ctx, `SELECT atttypmod FROM pg_attribute
		WHERE attrelid = 'graph_node_vectors'::regclass AND attname = 'embedding'`).Scan(&width); err == nil && width > 0 {
		dim = width
	}

	cap := vectorCapability{Enabled: true, Dimensions: dim}
	switch {
	case dim <= 0:
		cap.Reason = "no fixed dimension: an index needs one, so search is exact"
		return cap
	case dim <= pgvectorMaxIndexedDims:
		// Cosine, to match the similarity the rest of the graph scores with.
		idx := `CREATE INDEX IF NOT EXISTS idx_graph_node_vectors_cos
		        ON graph_node_vectors USING hnsw (embedding vector_cosine_ops)`
		if _, err := g.db.ExecContext(ctx, idx); err != nil {
			cap.Reason = "index not built, search is exact: " + err.Error()
			return cap
		}
		cap.Indexed = true
		return cap
	case dim <= pgvectorMaxHalfvecDims:
		if !pgscan.SupportsHalfvec(pgscan.ExtensionVersion(ctx, g.db)) {
			cap.Reason = fmt.Sprintf(
				"%d dimensions exceeds pgvector's %d-dimension float vector index limit (pgvector >= 0.7 needed for halfvec), so search is exact",
				dim, pgvectorMaxIndexedDims)
			return cap
		}
		idx := fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_graph_node_vectors_hv
		        ON graph_node_vectors USING hnsw ((embedding::halfvec(%d)) halfvec_cosine_ops)`, dim)
		if _, err := g.db.ExecContext(ctx, idx); err != nil {
			cap.Reason = "halfvec index not built, search is exact: " + err.Error()
			return cap
		}
		cap.Indexed = true
		cap.Halfvec = true
		return cap
	default:
		cap.Reason = fmt.Sprintf(
			"%d dimensions exceeds pgvector's %d-dimension halfvec index limit, so search is exact",
			dim, pgvectorMaxHalfvecDims)
		return cap
	}
}

// mirrorable reports whether a vector can be in graph_node_vectors, whose
// column is dim wide (0: any width). pgvector refuses a vector of another
// width, and one holding NaN or an infinity, and inside a batch the refusal
// would abort the transaction and lose every node written with it.
func mirrorable(vec []float32, dim int) bool {
	if len(vec) == 0 || (dim > 0 && len(vec) != dim) {
		return false
	}
	for _, x := range vec {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return false
		}
	}
	return true
}

// pgUpsertVector mirrors a node's vector into the searchable table, inside tx
// when there is one. A node without a vector the table can hold is removed
// from it: a vector a node no longer has must not keep it findable by
// similarity, and one of another width than the table's (an embedder changed
// since the table was made) is left to the search in Go.
func (g *GraphStore) pgUpsertVector(ctx context.Context, tx *sql.Tx, nodeID string, vec []float32) error {
	return g.pgUpsertVectorWithDim(ctx, tx, nodeID, vec, g.vecCap.Dimensions)
}

func (g *GraphStore) pgUpsertVectorWithDim(ctx context.Context, tx *sql.Tx, nodeID string, vec []float32, dim int) error {
	exec := g.exec
	if tx != nil {
		exec = func(ctx context.Context, q string, args ...any) (sql.Result, error) {
			return g.txExec(ctx, tx, q, args...)
		}
	}
	if !mirrorable(vec, dim) {
		_, err := exec(ctx, `DELETE FROM graph_node_vectors WHERE node_id = ?`, nodeID)
		return err
	}
	_, err := exec(ctx, `
		INSERT INTO graph_node_vectors (node_id, embedding) VALUES (?, ?)
		ON CONFLICT (node_id) DO UPDATE SET embedding = EXCLUDED.embedding`,
		nodeID, pgVectorLiteral(vec))
	return err
}

// pgVectorColumnDimTx reads graph_node_vectors.embedding's actual type modifier
// inside tx: >0 for a fixed vector(N) column, 0 for an unconstrained vector
// column. Falls back to g.vecCap.Dimensions if the catalogue lookup fails.
func (g *GraphStore) pgVectorColumnDimTx(ctx context.Context, tx *sql.Tx) int {
	var width int
	err := tx.QueryRowContext(ctx, `SELECT a.atttypmod FROM pg_attribute a
		WHERE a.attrelid = to_regclass('graph_node_vectors')
		  AND a.attname = 'embedding'
		  AND a.attnum > 0 AND NOT a.attisdropped`).Scan(&width)
	if err == nil {
		if width > 0 {
			return width
		}
		return 0
	}
	return g.vecCap.Dimensions
}

// PrepareVectorDimensionTx migrates graph_node_vectors.embedding to vector(dim)
// inside tx when it currently has a different fixed width. Returns whether the
// column was altered (so the caller should rebuild its index after writing the
// new vectors).
func (g *GraphStore) PrepareVectorDimensionTx(ctx context.Context, tx *sql.Tx, dim int) (bool, error) {
	if g.dialect == nil || g.dialect.Kind() != sqldialect.Postgres || !g.vecCap.Enabled || dim <= 0 {
		return false, nil
	}
	var width int
	err := tx.QueryRowContext(ctx, `SELECT a.atttypmod FROM pg_attribute a
		WHERE a.attrelid = to_regclass('graph_node_vectors')
		  AND a.attname = 'embedding'
		  AND a.attnum > 0 AND NOT a.attisdropped`).Scan(&width)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	if width <= 0 || width == dim {
		return false, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT quote_ident(ns.nspname) || '.' || quote_ident(idx.relname)
		FROM pg_index i
		JOIN pg_class idx ON idx.oid = i.indexrelid
		JOIN pg_namespace ns ON ns.oid = idx.relnamespace
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attname = 'embedding' AND a.attnum > 0
		WHERE i.indrelid = to_regclass('graph_node_vectors')
		  AND NOT i.indisprimary
		  AND (
			a.attnum = ANY(i.indkey)
			OR EXISTS (
				SELECT 1 FROM pg_depend d
				WHERE d.classid = 'pg_class'::regclass
				  AND d.objid = i.indexrelid
				  AND d.refclassid = 'pg_class'::regclass
				  AND d.refobjid = i.indrelid
				  AND d.refobjsubid = a.attnum
			)
		  )`)
	if err != nil {
		return false, err
	}
	var indexes []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return false, err
		}
		indexes = append(indexes, name)
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, idxName := range indexes {
		if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS `+idxName); err != nil {
			return false, fmt.Errorf("drop graph_node_vectors index %s: %w", idxName, err)
		}
	}
	// graph_node_vectors mirrors graph_nodes for ANN search; rows of the old
	// width cannot stay in a vector(dim) column and the new vectors are written
	// right after by SetNodeVectorsTx.
	if _, err := tx.ExecContext(ctx, `DELETE FROM graph_node_vectors WHERE vector_dims(embedding) <> $1`, dim); err != nil {
		return false, fmt.Errorf("clear mismatched graph_node_vectors: %w", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE graph_node_vectors ALTER COLUMN embedding TYPE vector(%d)`, dim)); err != nil {
		return false, fmt.Errorf("alter graph_node_vectors.embedding to vector(%d): %w", dim, err)
	}
	return true, nil
}

// RebuildVectorIndexTx creates the ANN index for graph_node_vectors at dim
// inside tx (non-fatal via SAVEPOINT, matching initPgVector) and returns a
// callback that updates the store's in-memory capability once tx commits.
func (g *GraphStore) RebuildVectorIndexTx(ctx context.Context, tx *sql.Tx, dim int) (func(), error) {
	if g.dialect == nil || g.dialect.Kind() != sqldialect.Postgres || !g.vecCap.Enabled {
		return nil, nil
	}
	cap := vectorCapability{Enabled: true, Dimensions: dim}
	execIndex := func(ddl string) error {
		if _, err := tx.ExecContext(ctx, `SAVEPOINT cortexdb_graph_vec_idx`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			_, _ = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT cortexdb_graph_vec_idx`)
			_, _ = tx.ExecContext(ctx, `RELEASE SAVEPOINT cortexdb_graph_vec_idx`)
			return err
		}
		_, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT cortexdb_graph_vec_idx`)
		return err
	}
	switch {
	case dim <= 0:
		cap.Reason = "no fixed dimension: an index needs one, so search is exact"
	case dim <= pgvectorMaxIndexedDims:
		idx := `CREATE INDEX IF NOT EXISTS idx_graph_node_vectors_cos
		        ON graph_node_vectors USING hnsw (embedding vector_cosine_ops)`
		if err := execIndex(idx); err != nil {
			cap.Reason = "index not built, search is exact: " + err.Error()
		} else {
			cap.Indexed = true
		}
	case dim <= pgvectorMaxHalfvecDims:
		if !pgscan.SupportsHalfvec(pgscan.ExtensionVersion(ctx, tx)) {
			cap.Reason = fmt.Sprintf(
				"%d dimensions exceeds pgvector's %d-dimension float vector index limit (pgvector >= 0.7 needed for halfvec), so search is exact",
				dim, pgvectorMaxIndexedDims)
		} else {
			idx := fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_graph_node_vectors_hv
			        ON graph_node_vectors USING hnsw ((embedding::halfvec(%d)) halfvec_cosine_ops)`, dim)
			if err := execIndex(idx); err != nil {
				cap.Reason = "halfvec index not built, search is exact: " + err.Error()
			} else {
				cap.Indexed = true
				cap.Halfvec = true
			}
		}
	default:
		cap.Reason = fmt.Sprintf(
			"%d dimensions exceeds pgvector's %d-dimension halfvec index limit, so search is exact",
			dim, pgvectorMaxHalfvecDims)
	}
	return func() { g.vecCap = cap }, nil
}

// mirrorBackfillPage is how many nodes pgBackfillVectors reads at a time.
var mirrorBackfillPage = 1000

// mirrorStoredVectors runs pgBackfillVectors when the store opens, and logs
// what it did. Batch writes did not keep the mirror before; a store they
// wrote is mirrored here, once. Not fatal, like the rest of the mirror: a node
// it misses is still found by the exact scan while the mirror is empty.
func (g *GraphStore) mirrorStoredVectors(ctx context.Context) {
	mirrored, skipped, err := g.pgBackfillVectors(ctx, g.vecCap.Dimensions)
	if err != nil {
		log.Printf("cortexdb/graph: mirroring stored vectors for search: %v", err)
	}
	if mirrored+skipped > 0 {
		log.Printf("cortexdb/graph: %d stored vectors mirrored for search, %d corrupt or not finite skipped", mirrored, skipped)
	}
}

// pgBackfillVectors mirrors the nodes that have a vector of the table's width
// and no row in graph_node_vectors, which is what batch writes left before
// they kept the mirror. The first open of such a store pays it; later ones
// read only the rows it skipped. Only vectors whose stored bytes have the
// width's length are read; one whose header still disagrees with dim is
// corrupt, and one holding NaN or an infinity pgvector refuses: both are
// skipped and counted, and the pass goes on.
//
// A row a concurrent write puts in first is left as it is: that write has the
// node's current vector, and this pass may have read an older one.
func (g *GraphStore) pgBackfillVectors(ctx context.Context, dim int) (mirrored, skipped int, err error) {
	// An empty vector is encoded as its 4-byte length alone.
	shortest, longest := 5, math.MaxInt32
	if dim > 0 {
		shortest, longest = 4+4*dim, 4+4*dim
	}
	last := ""
	for {
		page, err := g.unmirroredPage(ctx, last, shortest, longest)
		if err != nil {
			return mirrored, skipped, err
		}
		// Written after the page is read, so the scan holds no connection
		// while the writes need one.
		for _, p := range page {
			last = p.id
			vec, derr := encoding.DecodeVector(p.blob)
			if derr != nil || !mirrorable(vec, dim) {
				skipped++
				continue
			}
			res, err := g.exec(ctx, `
				INSERT INTO graph_node_vectors (node_id, embedding) VALUES (?, ?)
				ON CONFLICT (node_id) DO NOTHING`, p.id, pgVectorLiteral(vec))
			if err != nil {
				return mirrored, skipped, err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				mirrored++
			}
		}
		if len(page) < mirrorBackfillPage {
			return mirrored, skipped, nil
		}
	}
}

type storedVector struct {
	id   string
	blob []byte
}

// unmirroredPage reads the next nodes after the id last, in id order, that
// have no mirror row and a stored vector of shortest to longest bytes.
func (g *GraphStore) unmirroredPage(ctx context.Context, last string, shortest, longest int) ([]storedVector, error) {
	rows, err := g.query(ctx, `
		SELECT n.id, n.vector FROM graph_nodes n
		LEFT JOIN graph_node_vectors m ON m.node_id = n.id
		WHERE m.node_id IS NULL AND octet_length(n.vector) BETWEEN ? AND ? AND n.id > ?
		ORDER BY n.id LIMIT ?`, shortest, longest, last, mirrorBackfillPage)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []storedVector
	for rows.Next() {
		var v storedVector
		if err := rows.Scan(&v.id, &v.blob); err != nil {
			return nil, err
		}
		page = append(page, v)
	}
	return page, rows.Err()
}

// pgVectorCandidates asks PostgreSQL for the nearest nodes.
//
// Only the ids and the ordering come from the database; the nodes themselves
// are loaded through the same path every other backend uses, so a result here
// is the same GraphNode a SQLite result would be.
func (g *GraphStore) pgVectorCandidates(ctx context.Context, query *HybridQuery, limit int) ([]*GraphNode, error) {
	if limit <= 0 {
		limit = 50
	}
	ids, err := g.pgNearestIDs(ctx, query.Vector, limit)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	byID, err := g.getNodesByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	// The database's ordering is the answer; the map lookup must not reorder it.
	out := make([]*GraphNode, 0, len(ids))
	for _, id := range ids {
		node, ok := byID[id]
		if !ok {
			continue
		}
		if query.GraphFilter != nil && len(query.GraphFilter.NodeTypes) > 0 &&
			!contains(query.GraphFilter.NodeTypes, node.NodeType) {
			continue
		}
		out = append(out, node)
	}
	return out, nil
}

// pgNearestIDs is the ids of the limit nodes nearest vec. Uses a dedicated
// transaction with pgscan.Setting when limit exceeds pgvector's default
// ef_search (40) or is uncapped, and queries directly otherwise to avoid extra
// round-trips.
func (g *GraphStore) pgNearestIDs(ctx context.Context, vec []float32, limit int) ([]string, error) {
	query := `
		SELECT node_id FROM graph_node_vectors
		ORDER BY embedding <=> ?
		LIMIT ?`
	if g.vecCap.Halfvec && g.vecCap.Dimensions > 0 && limit > 0 && limit <= pgscan.MaxEfSearch {
		query = fmt.Sprintf(`
			SELECT node_id FROM graph_node_vectors
			ORDER BY (embedding::halfvec(%[1]d)) <=> (?::halfvec(%[1]d))
			LIMIT ?`, g.vecCap.Dimensions)
	}
	rebound := g.dialect.Rebind(query)
	lit := pgVectorLiteral(vec)

	if !pgscan.NeedsScanTx(limit, false) {
		rows, err := g.db.QueryContext(ctx, rebound, lit, limit)
		if err != nil {
			return nil, err
		}
		return scanIDs(rows)
	}

	// Fast path: pipeline BEGIN READ ONLY + SET LOCAL + SELECT + ROLLBACK in
	// a single network round-trip on pgx/v5/stdlib.
	conn, err := g.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	usedPipeline := false
	var ids []string
	var pipeErr error
	rawErr := conn.Raw(func(driverConn any) error {
		sc, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return nil
		}
		usedPipeline = true
		pgConn := sc.Conn()
		var batch pgx.Batch
		batch.Queue("BEGIN READ ONLY")
		batch.Queue(pgscan.Setting(limit, false))
		batch.Queue(rebound, lit, limit)
		batch.Queue("ROLLBACK")
		br := pgConn.SendBatch(ctx, &batch)
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			pipeErr = err
			return ensureCleanGraphTx(ctx, pgConn)
		}
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			pipeErr = err
			return ensureCleanGraphTx(ctx, pgConn)
		}
		pgRows, err := br.Query()
		if err != nil {
			_ = br.Close()
			pipeErr = err
			return ensureCleanGraphTx(ctx, pgConn)
		}
		for pgRows.Next() {
			var id string
			if err := pgRows.Scan(&id); err != nil {
				pgRows.Close()
				_ = br.Close()
				pipeErr = err
				return ensureCleanGraphTx(ctx, pgConn)
			}
			ids = append(ids, id)
		}
		if err := pgRows.Err(); err != nil {
			pgRows.Close()
			_ = br.Close()
			pipeErr = err
			return ensureCleanGraphTx(ctx, pgConn)
		}
		pgRows.Close()
		_, rbErr := br.Exec()
		closeErr := br.Close()
		if rbErr != nil || closeErr != nil {
			return ensureCleanGraphTx(ctx, pgConn)
		}
		return nil
	})
	if usedPipeline {
		if pipeErr != nil {
			return nil, pipeErr
		}
		return ids, rawErr
	}
	if rawErr != nil {
		return nil, rawErr
	}

	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // read-only
	if _, err := tx.ExecContext(ctx, pgscan.Setting(limit, false)); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, rebound, lit, limit)
	if err != nil {
		return nil, err
	}
	return scanIDs(rows)
}

func ensureCleanGraphTx(ctx context.Context, pgConn *pgx.Conn) error {
	if pgConn.PgConn().TxStatus() == 'I' {
		return nil
	}
	if _, err := pgConn.Exec(context.WithoutCancel(ctx), "ROLLBACK"); err != nil {
		return driver.ErrBadConn
	}
	return nil
}

func scanIDs(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// pgVectorLiteral renders a vector the way pgvector parses it: [1,2,3].
//
// Sent as a bound parameter, so the text is a value and never SQL. Floats are
// formatted with 'g' and 32-bit precision, which round-trips a float32 exactly
// without spending bytes on digits that do not exist.
func pgVectorLiteral(vec []float32) string {
	var b strings.Builder
	b.Grow(len(vec)*8 + 2)
	b.WriteByte('[')
	for i, v := range vec {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(v), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// SetNodeVectorsTx replaces the vectors of existing nodes and nothing else,
// inside the caller's transaction. A vector is derived from what the node
// says, so making it again is no new version of the node and is not a change
// for the feed.
func (g *GraphStore) SetNodeVectorsTx(ctx context.Context, tx *sql.Tx, vectors map[string][]float32) error {
	if len(vectors) == 0 {
		return nil
	}
	colDim := 0
	if g.vecCap.Enabled {
		colDim = g.pgVectorColumnDimTx(ctx, tx)
	}
	stmt, err := tx.PrepareContext(ctx, g.dialect.Rebind(`UPDATE graph_nodes SET vector = ? WHERE id = ?`))
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for id, vector := range vectors {
		encoded, err := encodeNodeVector(vector)
		if err != nil {
			return fmt.Errorf("encode vector of node %s: %w", id, err)
		}
		if _, err := stmt.ExecContext(ctx, encoded, id); err != nil {
			return fmt.Errorf("set vector of node %s: %w", id, err)
		}
		if g.vecCap.Enabled {
			if err := g.pgUpsertVectorWithDim(ctx, tx, id, vector, colDim); err != nil {
				return fmt.Errorf("set searchable vector of node %s: %w", id, err)
			}
		}
	}
	return nil
}
