package cortexdb

// The embedding model that belongs to a brain.
//
// Vectors of two models cannot be compared, and nothing in a vector says which
// model made it: several small models give the same 384 numbers' width. A brain
// is opened by many processes (each agent session's MCP server, the hooks, the
// command line, a gRPC server), and when the model is a matter of each one's
// environment, one of them with another setting writes vectors the rest compare
// with their own and get nonsense from.
//
// So a brain can name its model. SwitchEmbedder makes every vector again with
// the new one and records the name in the same transaction, and a process that
// opens the brain WithEmbedderResolver uses the model named there, whatever
// its environment says. One that had the brain open across a switch is told,
// rather than left to write vectors of the old kind.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
	"github.com/liliang-cn/cortexdb/v2/internal/pgscan"
	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

const (
	settingEmbedder      = "embedder"
	settingChunksChecked = "chunk_vectors_checked"
)

// ErrEmbedderChanged is what an embedder returns once the brain has been
// switched to another model: this process has to open the brain again.
var ErrEmbedderChanged = errors.New("cortexdb: this brain was switched to another embedding model; restart this process to use it")

// EmbedderRecord names the model a brain's vectors were made with.
type EmbedderRecord struct {
	Name string `json:"name"`
	Dim  int    `json:"dim"`
}

// WithEmbedderResolver gives the function that opens the model a brain names
// for itself (see SwitchEmbedder). A brain that names one uses it in place of
// the one WithEmbedder gives, since no other can read its vectors. When it
// cannot be opened the brain works as it does while an embedder is down:
// memories are saved and searched by their words, and EmbedderStatus says why.
func WithEmbedderResolver(open func(name string) (Embedder, error)) Option {
	return func(db *DB) { db.openEmbedder = open }
}

func (db *DB) ensureBrainSettings(ctx context.Context) error {
	_, err := db.exec(ctx, `CREATE TABLE IF NOT EXISTS brain_settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`)
	return err
}

func (db *DB) brainSetting(ctx context.Context, key string) (string, error) {
	var value string
	err := db.queryRow(ctx, `SELECT value FROM brain_settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return value, err
}

const setBrainSetting = `INSERT INTO brain_settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`

// RecordedEmbedder returns the model this brain names for itself, or nil.
func (db *DB) RecordedEmbedder(ctx context.Context) (*EmbedderRecord, error) {
	value, err := db.brainSetting(ctx, settingEmbedder)
	if err != nil || value == "" {
		return nil, err
	}
	rec := &EmbedderRecord{}
	if err := json.Unmarshal([]byte(value), rec); err != nil {
		return nil, fmt.Errorf("the brain's embedder record: %w", err)
	}
	return rec, nil
}

// useRecordedEmbedder settles which embedder this process uses. Open calls it
// after the options, before anything is embedded.
func (db *DB) useRecordedEmbedder(ctx context.Context) {
	if err := db.ensureBrainSettings(ctx); err != nil {
		slog.Warn("cortexdb: settings table not created at open", "err", err)
	}
	if db.openEmbedder == nil {
		return
	}
	rec, err := db.RecordedEmbedder(ctx)
	if err != nil {
		// Read-only and made before the table: it names no model.
		slog.Debug("cortexdb: no embedder record", "err", err)
		return
	}
	if rec != nil {
		e, err := db.openEmbedder(rec.Name)
		if err == nil && e.Dim() != rec.Dim {
			err = fmt.Errorf("%s gives vectors of %d numbers and the brain's have %d", rec.Name, e.Dim(), rec.Dim)
		}
		if err != nil {
			slog.Warn("cortexdb: the brain's embedding model is not available, searching by words", "model", rec.Name, "err", err)
			e = unavailableEmbedder{dim: rec.Dim, err: err}
		}
		db.embedder, db.embedderName = e, rec.Name
	}
}

// guarded watches the brain's record on behalf of the embedder this process
// opened with.
func (db *DB) guarded(e Embedder) Embedder {
	if db.openEmbedder == nil || isMemoryDSN(db.store.Config().Path) {
		return e
	}
	return guardedEmbedder{Embedder: e, db: db}
}

// guardedEmbedder refuses to embed once the brain names another model.
type guardedEmbedder struct {
	Embedder
	db *DB
}

func (g guardedEmbedder) check(ctx context.Context) error {
	rec, err := g.db.RecordedEmbedder(ctx)
	if err != nil {
		return nil // it says nothing about the model
	}
	name := ""
	if rec != nil {
		name = rec.Name
	}
	if name != g.db.embedderName {
		return ErrEmbedderChanged
	}
	return nil
}

func (g guardedEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if err := g.check(ctx); err != nil {
		return nil, err
	}
	return g.Embedder.Embed(ctx, text)
}

func (g guardedEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	if err := g.check(ctx); err != nil {
		return nil, err
	}
	return embedQuery(ctx, g.Embedder, text)
}

func (g guardedEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if err := g.check(ctx); err != nil {
		return nil, err
	}
	return g.Embedder.EmbedBatch(ctx, texts)
}

// unavailableEmbedder stands in for a model this machine cannot open.
type unavailableEmbedder struct {
	dim int
	err error
}

func (u unavailableEmbedder) Dim() int                                         { return u.dim }
func (u unavailableEmbedder) Embed(context.Context, string) ([]float32, error) { return nil, u.err }
func (u unavailableEmbedder) EmbedBatch(context.Context, []string) ([][]float32, error) {
	return nil, u.err
}

// SwitchReport is what a SwitchEmbedder did, or with DryRun would do.
type SwitchReport struct {
	Memories int `json:"memories"`
	Chunks   int `json:"chunks"`
	Nodes    int `json:"nodes"`
	// Texts is how many different texts those hold: what has to be embedded.
	Texts int `json:"texts"`
	// Others are vector rows no knowledge save wrote. The program that made
	// them knows what they are; they are left as they were.
	Others int `json:"others,omitempty"`
}

// SwitchOptions tunes a SwitchEmbedder.
type SwitchOptions struct {
	DryRun bool
	// Progress is called as texts are embedded.
	Progress func(done, total int)
}

// SwitchEmbedder makes the vectors of every memory, knowledge chunk and
// embedded graph node again with e, and records name as the brain's model. An
// empty name records none: the brain then uses the embedder it is opened with.
//
// All vectors are made first and written in one transaction with the record, so
// until it returns the brain is searched as before, and if it fails nothing has
// changed. This DB still holds the old embedder afterwards: close it and open
// the brain again.
func (db *DB) SwitchEmbedder(ctx context.Context, name string, e Embedder, opts SwitchOptions) (*SwitchReport, error) {
	if e == nil || e.Dim() <= 0 {
		return nil, ErrEmbedderNotConfigured
	}
	compiled, err := db.activeCompiledOntology(ctx)
	if err != nil {
		return nil, err
	}
	plan, err := db.vectorPlan(ctx, db.query, compiled)
	if err != nil {
		return nil, err
	}
	report := plan.report
	if opts.DryRun {
		return &report, nil
	}
	if db.Dialect().Kind() == sqldialect.Postgres {
		if err := db.checkPostgresVectorDimensions(ctx, e.Dim()); err != nil {
			return nil, fmt.Errorf("switch embedder: %w", err)
		}
	}

	vectors := make(map[string][]float32, report.Texts)
	const attempts = 20
	for try := 0; ; try++ {
		if err := embedMissing(ctx, e, plan.texts(), vectors, opts.Progress); err != nil {
			return nil, err
		}
		// Something may have been saved meanwhile. The plan is read again
		// under the write lock, and if it asks for a text there is no vector
		// of, the lock is given up while that is made.
		done := false
		var applyGraphCap func()
		err := db.inTx(ctx, func(tx *sql.Tx) error {
			if err := db.recordEmbedderTx(ctx, tx, name, e.Dim()); err != nil {
				return err
			}
			query := func(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
				return db.txQuery(ctx, tx, q, args...)
			}
			if plan, err = db.vectorPlan(ctx, query, compiled); err != nil {
				return err
			}
			for _, text := range plan.texts() {
				if vectors[text] == nil {
					return errPlanGrew
				}
			}
			done = true
			var werr error
			applyGraphCap, werr = db.writeVectorsTx(ctx, tx, plan, vectors, e.Dim())
			return werr
		})
		switch {
		case done && err == nil:
			if applyGraphCap != nil {
				applyGraphCap()
			}
			report = plan.report
			if _, err := db.store.ReconcileCollectionDimensions(ctx, e.Dim()); err != nil {
				return &report, fmt.Errorf("the brain was switched, but its collections still state their old width: %w", err)
			}
			return &report, nil
		case errors.Is(err, errPlanGrew) && try < attempts:
			continue
		default:
			return nil, fmt.Errorf("switch embedder: %w", err)
		}
	}
}

var errPlanGrew = errors.New("the brain is being written to faster than it can be embedded")

// ForgetEmbedder makes the brain name no model. Its vectors stay as they are.
func (db *DB) ForgetEmbedder(ctx context.Context) error {
	_, err := db.exec(ctx, `DELETE FROM brain_settings WHERE key = ?`, settingEmbedder)
	return err
}

// recordEmbedderTx comes first in the switch's transaction: it is a write, so
// what the transaction reads next cannot be changed by another writer.
func (db *DB) recordEmbedderTx(ctx context.Context, tx *sql.Tx, name string, dim int) error {
	if _, err := db.txExec(ctx, tx, `DELETE FROM brain_settings WHERE key IN (?, ?)`, settingEmbedder, settingChunksChecked); err != nil {
		return err
	}
	if db.Dialect().Kind() == sqldialect.Postgres {
		if _, err := db.txExec(ctx, tx, `LOCK TABLE messages, embeddings, graph_nodes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
	}
	if name == "" {
		return nil
	}
	value, err := json.Marshal(EmbedderRecord{Name: name, Dim: dim})
	if err != nil {
		return err
	}
	_, err = db.txExec(ctx, tx, setBrainSetting, settingEmbedder, string(value))
	return err
}

// embedMissing makes the vectors of the texts that have none yet.
func embedMissing(ctx context.Context, e Embedder, texts []string, have map[string][]float32, progress func(done, total int)) error {
	missing := slices.DeleteFunc(slices.Clone(texts), func(t string) bool { return have[t] != nil })
	// Texts of like length together: a batch is as slow as its longest.
	slices.SortFunc(missing, func(a, b string) int { return len(b) - len(a) })
	const batch = 32
	for start := 0; start < len(missing); start += batch {
		part := missing[start:min(start+batch, len(missing))]
		vs, err := e.EmbedBatch(ctx, part)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrEmbeddingFailed, err)
		}
		if len(vs) != len(part) {
			return fmt.Errorf("%w: %d vectors for %d texts", ErrEmbeddingFailed, len(vs), len(part))
		}
		for i, v := range vs {
			if len(v) != e.Dim() {
				return fmt.Errorf("%w: a vector of %d numbers, want %d", ErrEmbeddingFailed, len(v), e.Dim())
			}
			have[part[i]] = v
		}
		if progress != nil {
			progress(start+len(part), len(missing))
		}
	}
	return nil
}

// textOf is a row and the text its vector is made from.
type textOf struct{ id, text string }

// vectorPlan is every row whose vector the brain's embedder makes.
type vectorPlan struct {
	report                  SwitchReport
	memories, chunks, nodes []textOf
	documents               map[string][]string // document node id -> its chunks' texts
	clear                   []string            // chunk nodes that still carry a vector
}

func (p *vectorPlan) texts() []string {
	seen := map[string]bool{}
	var out []string
	for _, rows := range [][]textOf{p.memories, p.chunks, p.nodes} {
		for _, r := range rows {
			if !seen[r.text] {
				seen[r.text] = true
				out = append(out, r.text)
			}
		}
	}
	return out
}

func (db *DB) vectorPlan(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), compiled *compiledOntology) (*vectorPlan, error) {
	p := &vectorPlan{documents: map[string][]string{}}
	each := func(q string, scan func(rows *sql.Rows) error) error {
		rows, err := query(ctx, q)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}

	err := each(`SELECT id, content FROM messages WHERE session_id LIKE 'memory:%'`, func(rows *sql.Rows) error {
		var r textOf
		if err := rows.Scan(&r.id, &r.text); err != nil {
			return err
		}
		if strings.TrimSpace(r.text) != "" {
			p.memories = append(p.memories, r)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list memories: %w", err)
	}

	chunkText := map[string]string{}
	err = each(`SELECT id, content, COALESCE(doc_id, '') FROM embeddings`, func(rows *sql.Rows) error {
		var r textOf
		var doc string
		if err := rows.Scan(&r.id, &r.text, &doc); err != nil {
			return err
		}
		if !strings.HasPrefix(r.id, "chunk:") || strings.TrimSpace(r.text) == "" {
			p.report.Others++
			return nil
		}
		p.chunks = append(p.chunks, r)
		chunkText[r.id] = r.text
		if doc == "" {
			doc, _, _ = parseChunkID(r.id)
		}
		if doc != "" {
			id := graphDocumentNodeID(doc)
			p.documents[id] = append(p.documents[id], r.text)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list chunks: %w", err)
	}

	present := map[string][]string{}
	err = each(`SELECT id, vector, COALESCE(content, ''), COALESCE(node_type, ''), COALESCE(properties, '') FROM graph_nodes`, func(rows *sql.Rows) error {
		var id, content, nodeType, properties string
		var raw []byte
		if err := rows.Scan(&id, &raw, &content, &nodeType, &properties); err != nil {
			return err
		}
		if texts := p.documents[id]; texts != nil {
			present[id] = texts
			return nil
		}
		if chunkText[id] != "" {
			// A chunk's vector is its embedding row's. One left on the node by
			// an earlier release is of the old model, so it goes, readable or
			// not. An empty one is its four bytes of length.
			if len(raw) > 4 {
				p.clear = append(p.clear, id)
			}
			return nil
		}
		vector, err := encoding.DecodeVector(raw)
		if err != nil {
			vector = nil // unreadable is as good as none
		}
		if text := nodeText(compiled, vector, content, nodeType, properties); text != "" {
			p.nodes = append(p.nodes, textOf{id, text})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list graph nodes: %w", err)
	}
	p.documents = present
	p.report.Memories, p.report.Chunks, p.report.Nodes = len(p.memories), len(p.chunks), len(p.nodes)+len(p.documents)
	p.report.Texts = len(p.texts())
	return p, nil
}

// nodeText is the text a graph node's vector is made from, or "" for a node
// whose vector no embedder makes: a memory's, an RDF term's and most declared
// entities' count words, and stay that way.
func nodeText(compiled *compiledOntology, vector []float32, content, nodeType, properties string) string {
	var props map[string]any
	if properties != "" && json.Unmarshal([]byte(properties), &props) != nil {
		props = nil
	}
	switch nodeType {
	case SkillNodeType:
		return skillEmbedText(propString(props, "name"), propString(props, "description"), propStringSlice(props, "tags"))
	case ExperienceNodeType:
		return experienceEmbedText(propString(props, "task_type"), propString(props, "action_taken"), propString(props, "context_summary"), propString(props, "lesson"))
	case DecisionNodeType, ConflictReviewNodeType:
		return strings.TrimSpace(content)
	}
	metadata := make(map[string]string, len(props))
	for k, v := range props {
		if s, ok := v.(string); ok {
			metadata[k] = s
		}
	}
	if text := vectorizedText(compiled, ToolEntityInput{Name: content, Type: nodeType, Metadata: metadata}); text != "" {
		return text
	}
	if len(vector) == 0 || countsWords(vector) {
		return ""
	}
	return strings.TrimSpace(content)
}

// countsWords reports whether a vector is one of those made without a model
// (lexicalVectorForText and its like in pkg/graph): whole numbers, none
// negative. A model's vector is never that.
func countsWords(v []float32) bool {
	for _, x := range v {
		if x < 0 || float64(x) != math.Trunc(float64(x)) {
			return false
		}
	}
	return true
}

func (db *DB) writeVectorsTx(ctx context.Context, tx *sql.Tx, p *vectorPlan, vectors map[string][]float32, dim int) (func(), error) {
	isPG := db.Dialect().Kind() == sqldialect.Postgres
	var migratedEmbeddings, migratedMessages bool
	if isPG {
		var err error
		if migratedMessages, err = db.preparePostgresVectorColumnTx(ctx, tx, "messages", "vector", dim); err != nil {
			return nil, err
		}
		if migratedEmbeddings, err = db.preparePostgresVectorColumnTx(ctx, tx, "embeddings", "vector", dim); err != nil {
			return nil, err
		}
	}

	for _, table := range []struct {
		name string
		rows []textOf
	}{{"messages", p.memories}, {"embeddings", p.chunks}} {
		stmt, err := tx.PrepareContext(ctx, db.Dialect().Rebind(`UPDATE `+table.name+` SET vector = ? WHERE id = ?`))
		if err != nil {
			return nil, err
		}
		for _, r := range table.rows {
			encoded, err := encodeMemoryVector(db.Dialect(), vectors[r.text])
			if err == nil {
				_, err = stmt.ExecContext(ctx, memoryVectorArg(db.Dialect(), encoded), r.id)
			}
			if err != nil {
				_ = stmt.Close()
				return nil, fmt.Errorf("%s %s: %w", table.name, r.id, err)
			}
		}
		if err := stmt.Close(); err != nil {
			return nil, err
		}
	}

	var applyStoreCap func()
	if isPG {
		if migratedMessages {
			if _, err := db.finalizePostgresVectorColumnTx(ctx, tx, "messages", "vector", dim); err != nil {
				return nil, err
			}
		}
		if migratedEmbeddings {
			var err error
			if applyStoreCap, err = db.finalizePostgresVectorColumnTx(ctx, tx, "embeddings", "vector", dim); err != nil {
				return nil, err
			}
		}
	}

	nodes := make(map[string][]float32, len(p.nodes)+len(p.documents)+len(p.clear))
	for _, r := range p.nodes {
		nodes[r.id] = vectors[r.text]
	}
	for id, texts := range p.documents {
		chunks := make([][]float32, len(texts))
		for i, text := range texts {
			chunks[i] = vectors[text]
		}
		nodes[id] = averageVectors(chunks, dim)
	}
	for _, id := range p.clear {
		nodes[id] = nil
	}
	var applyGraphCap func()
	var migratedGraph bool
	if isPG {
		var err error
		migratedGraph, err = db.graph.PrepareVectorDimensionTx(ctx, tx, dim)
		if err != nil {
			return nil, err
		}
		if err := db.graph.SetNodeVectorsTx(ctx, tx, nodes); err != nil {
			return nil, err
		}
		if migratedGraph {
			applyGraphCap, err = db.graph.RebuildVectorIndexTx(ctx, tx, dim)
			if err != nil {
				return nil, err
			}
		}
	} else {
		if err := db.graph.SetNodeVectorsTx(ctx, tx, nodes); err != nil {
			return nil, err
		}
		// Drop any persisted SQLite index snapshots so a same-dimension model
		// switch cannot leave stale snapshots on disk.
		if _, err := db.txExec(ctx, tx, `DELETE FROM index_snapshots`); err != nil {
			return nil, err
		}
	}
	// The collection knowledge goes to by default takes the new width even when
	// it is empty, or the next save without a model would keep the old one.
	_, err := db.txExec(ctx, tx, `UPDATE collections SET dimensions = ? WHERE name = ? OR id IN (SELECT collection_id FROM embeddings WHERE id LIKE 'chunk:%')`,
		dim, defaultGraphRAGCollection)
	migratedPG := isPG && (migratedMessages || migratedEmbeddings || migratedGraph)
	if applyStoreCap == nil && applyGraphCap == nil && !migratedPG {
		return nil, err
	}
	postCommit := func() {
		if applyStoreCap != nil {
			applyStoreCap()
		}
		if applyGraphCap != nil {
			applyGraphCap()
		}
		if migratedPG {
			db.resetPostgresPlanCache()
		}
	}
	return postCommit, err
}

// resetPostgresPlanCache closes idle connections in the pool after an
// ALTER TABLE ... ALTER COLUMN ... TYPE vector(N) migration so pgx drops
// server-side cached prepared statements whose result types changed
// (otherwise subsequent queries fail with SQLSTATE 0A000).
func (db *DB) resetPostgresPlanCache() {
	sqlDB := db.SQL()
	if sqlDB == nil {
		return
	}
	maxIdle := 10
	if maxOpen := sqlDB.Stats().MaxOpenConnections; maxOpen > 0 && maxOpen < maxIdle {
		maxIdle = maxOpen
	}
	sqlDB.SetMaxIdleConns(0)
	sqlDB.SetMaxIdleConns(maxIdle)
}

// checkPostgresVectorDimensions checks whether any fixed-width pgvector column
// must be migrated for targetDim and fails fast before embedding if the current
// PostgreSQL role lacks privileges to alter it.
func (db *DB) checkPostgresVectorDimensions(ctx context.Context, targetDim int) error {
	for _, col := range []struct{ table, column string }{
		{"embeddings", "vector"},
		{"messages", "vector"},
		{"graph_node_vectors", "embedding"},
	} {
		typmod, canAlter, exists, err := pgColumnVectorInfo(ctx, db.SQL(), col.table, col.column)
		if err != nil {
			return fmt.Errorf("inspect %s.%s: %w", col.table, col.column, err)
		}
		if !exists || typmod <= 0 || typmod == targetDim {
			continue
		}
		if !canAlter {
			return fmt.Errorf("%s.%s has fixed type vector(%d) and cannot be migrated to vector(%d) by the current PostgreSQL user",
				col.table, col.column, typmod, targetDim)
		}
	}
	return nil
}

func pgColumnVectorInfo(ctx context.Context, q pgscan.QueryRower, table, column string) (typmod int, canAlter, exists bool, err error) {
	err = q.QueryRowContext(ctx, `
		SELECT a.atttypmod,
		       (c.relowner = (SELECT oid FROM pg_roles WHERE rolname = current_user)
		        OR EXISTS (SELECT 1 FROM pg_roles WHERE rolname = current_user AND rolsuper)
		        OR pg_has_role(current_user, c.relowner, 'MEMBER'))
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid
		WHERE a.attrelid = to_regclass($1)
		  AND a.attname = $2
		  AND a.attnum > 0
		  AND NOT a.attisdropped`, table, column).Scan(&typmod, &canAlter)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, err
	}
	return typmod, canAlter, true, nil
}

// preparePostgresVectorColumnTx drops vector indexes on table.column and
// relaxes a mismatched fixed vector(N) column to unconstrained vector inside tx
// so rows can be updated to targetDim before tightening back to vector(targetDim).
func (db *DB) preparePostgresVectorColumnTx(ctx context.Context, tx *sql.Tx, table, column string, targetDim int) (bool, error) {
	typmod, _, exists, err := pgColumnVectorInfo(ctx, tx, table, column)
	if err != nil {
		return false, fmt.Errorf("inspect %s.%s: %w", table, column, err)
	}
	if !exists || typmod <= 0 || typmod == targetDim {
		return false, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT quote_ident(ns.nspname) || '.' || quote_ident(idx.relname)
		FROM pg_index i
		JOIN pg_class idx ON idx.oid = i.indexrelid
		JOIN pg_namespace ns ON ns.oid = idx.relnamespace
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attname = $2 AND a.attnum > 0
		WHERE i.indrelid = to_regclass($1)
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
		  )`, table, column)
	if err != nil {
		return false, fmt.Errorf("list %s.%s indexes: %w", table, column, err)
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
			return false, fmt.Errorf("drop index %s: %w", idxName, err)
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN %s TYPE vector`, table, column)); err != nil {
		return false, fmt.Errorf("relax %s.%s to vector: %w", table, column, err)
	}
	return true, nil
}

// finalizePostgresVectorColumnTx tightens table.column to vector(targetDim) and
// recreates its ANN index when every non-null row in table now has targetDim.
// If non-migrated rows of another width remain (e.g. "others"), the column
// stays unconstrained vector so those rows are preserved. For "embeddings", it
// also returns a post-commit callback that updates PostgresStore's in-memory
// vector dimension and index capability flags.
func (db *DB) finalizePostgresVectorColumnTx(ctx context.Context, tx *sql.Tx, table, column string, targetDim int) (func(), error) {
	storeCapCallback := func(dim int, indexed, binary, halfvec bool, why string) func() {
		if table != "embeddings" {
			return nil
		}
		pgStore, ok := db.store.(*core.PostgresStore)
		if !ok {
			return nil
		}
		return func() {
			pgStore.SetVectorDimension(dim, indexed, binary, halfvec, why)
		}
	}
	var hasOther bool
	if err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE %s IS NOT NULL AND vector_dims(%s) <> $1)`, table, column, column),
		targetDim).Scan(&hasOther); err != nil {
		return nil, fmt.Errorf("check %s.%s dimensions: %w", table, column, err)
	}
	if hasOther {
		return storeCapCallback(0, false, false, false, "mixed vector dimensions: search is exact"), nil
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN %s TYPE vector(%d)`, table, column, targetDim)); err != nil {
		return nil, fmt.Errorf("alter %s.%s to vector(%d): %w", table, column, targetDim, err)
	}
	cfg := db.store.Config()
	if cfg.IndexType == core.IndexTypeFlat || targetDim <= 0 {
		why := "IndexTypeFlat configured: search is exact"
		if targetDim <= 0 {
			why = "no fixed dimension yet: an ANN index needs one, so search is exact"
		}
		return storeCapCallback(targetDim, false, false, false, why), nil
	}
	withClause := ""
	var withParts []string
	if cfg.HNSW.M > 0 {
		withParts = append(withParts, fmt.Sprintf("m = %d", cfg.HNSW.M))
	}
	if cfg.HNSW.EfConstruction > 0 {
		withParts = append(withParts, fmt.Sprintf("ef_construction = %d", cfg.HNSW.EfConstruction))
	}
	if len(withParts) > 0 {
		withClause = " WITH (" + strings.Join(withParts, ", ") + ")"
	}
	whereClause := ""
	if table == "messages" {
		whereClause = " WHERE vector IS NOT NULL"
	}
	var (
		ddl       string
		wantBin   bool
		wantHalf  bool
		fallbackY string
	)
	switch {
	case cfg.IndexType == core.IndexTypeBinary:
		if targetDim <= 64000 && pgscan.SupportsHalfvec(pgscan.ExtensionVersion(ctx, tx)) {
			ddl = fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_%s_vec_bq ON %s USING hnsw ((binary_quantize(%s)::bit(%d)) bit_hamming_ops)%s%s`,
				table, table, column, targetDim, withClause, whereClause)
			wantBin = true
		} else {
			fallbackY = fmt.Sprintf("binary index unavailable for %d dimensions, so search is exact", targetDim)
		}
	case targetDim <= 2000:
		ddl = fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_%s_vec ON %s USING hnsw (%s vector_cosine_ops)%s%s`,
			table, table, column, withClause, whereClause)
	case targetDim <= 4000:
		if pgscan.SupportsHalfvec(pgscan.ExtensionVersion(ctx, tx)) {
			ddl = fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_%s_vec_hv ON %s USING hnsw ((%s::halfvec(%d)) halfvec_cosine_ops)%s%s`,
				table, table, column, targetDim, withClause, whereClause)
			wantHalf = true
		} else {
			fallbackY = fmt.Sprintf("%d dimensions requires pgvector >= 0.7 for halfvec, so search is exact", targetDim)
		}
	default:
		fallbackY = fmt.Sprintf("%d dimensions is past pgvector's 4000-dimension halfvec index limit, so search is exact", targetDim)
	}
	if ddl == "" {
		return storeCapCallback(targetDim, false, false, false, fallbackY), nil
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT cortexdb_vec_idx`); err != nil {
		return nil, err
	}
	indexed := true
	why := ""
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		_, _ = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT cortexdb_vec_idx`)
		indexed = false
		wantBin = false
		wantHalf = false
		why = "index not built, search is exact: " + err.Error()
	}
	_, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT cortexdb_vec_idx`)
	if err != nil {
		return nil, err
	}
	return storeCapCallback(targetDim, indexed, wantBin, wantHalf, why), nil
}

// healChunkVectors embeds the knowledge chunks a process without the brain's
// model has saved since it was last looked: a session that was open across the
// switch, or a program that does not resolve the model. Theirs count words and
// have the same width, so nothing else would notice. Returns how many it did.
func (db *DB) healChunkVectors(ctx context.Context) (int, error) {
	if db.embedderName == "" {
		return 0, nil
	}
	now, since := `SELECT CURRENT_TIMESTAMP`, `created_at >= datetime(?, '-1 minute')`
	if db.Dialect().Kind() == sqldialect.Postgres {
		now, since = `SELECT CAST(CAST(CURRENT_TIMESTAMP AS TIMESTAMP) AS TEXT)`, `created_at >= CAST(? AS TIMESTAMP) - INTERVAL '1 minute'`
	}
	var started string
	if err := db.queryRow(ctx, now).Scan(&started); err != nil {
		return 0, err
	}
	checked, err := db.brainSetting(ctx, settingChunksChecked)
	if err != nil {
		return 0, err
	}
	q, args := `SELECT id FROM embeddings WHERE id LIKE 'chunk:%'`, []any(nil)
	if checked != "" {
		q, args = q+` AND `+since, []any{checked}
	}
	rows, err := db.query(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	healed := 0
	healedByDoc := map[string][][]float32{}
	for part := range slices.Chunk(ids, 32) {
		var stale []*core.Embedding
		var texts []string
		for _, id := range part {
			if err := ctx.Err(); err != nil {
				return healed, err
			}
			row, err := db.store.GetByID(ctx, id)
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			if err != nil {
				return healed, err
			}
			if countsWords(row.Vector) && strings.TrimSpace(row.Content) != "" {
				stale, texts = append(stale, row), append(texts, row.Content)
			}
		}
		if len(stale) == 0 {
			continue
		}
		vectors, err := db.embedder.EmbedBatch(ctx, texts)
		if err != nil {
			return healed, err
		}
		if len(vectors) != len(stale) {
			return healed, fmt.Errorf("%w: %d vectors for %d texts", ErrEmbeddingFailed, len(vectors), len(stale))
		}
		chunkNodes := make(map[string][]float32, len(stale))
		for i := range stale {
			stale[i].Vector = vectors[i]
			chunkNodes[stale[i].ID] = nil // the embedding row holds it
			docID := stale[i].DocID
			if docID == "" {
				docID, _, _ = parseChunkID(stale[i].ID)
			}
			if docID != "" {
				healedByDoc[docID] = append(healedByDoc[docID], vectors[i])
			}
		}
		if err := db.store.UpsertBatch(ctx, stale); err != nil {
			return healed, err
		}
		if err := db.syncPresentGraphNodeVectors(ctx, chunkNodes); err != nil {
			return healed, err
		}
		healed += len(stale)
	}
	if len(healedByDoc) > 0 {
		docNodes := make(map[string][]float32, len(healedByDoc))
		dim := db.embedder.Dim()
		for docID, fallback := range healedByDoc {
			docChunks, err := db.store.GetByDocID(ctx, docID)
			if err != nil {
				return healed, err
			}
			vecs := make([][]float32, 0, len(docChunks))
			for _, c := range docChunks {
				if len(c.Vector) == dim && !countsWords(c.Vector) {
					vecs = append(vecs, c.Vector)
				}
			}
			if len(vecs) == 0 {
				vecs = fallback
			}
			if len(vecs) > 0 {
				docNodes[graphDocumentNodeID(docID)] = averageVectors(vecs, dim)
			}
		}
		if err := db.syncPresentGraphNodeVectors(ctx, docNodes); err != nil {
			return healed, err
		}
	}
	_, err = db.exec(ctx, setBrainSetting, settingChunksChecked, started)
	return healed, err
}

// syncPresentGraphNodeVectors updates vectors only for candidate IDs that
// already exist in graph_nodes, so missing nodes are skipped instead of
// violating the graph_node_vectors foreign key on PostgreSQL.
func (db *DB) syncPresentGraphNodeVectors(ctx context.Context, candidates map[string][]float32) error {
	if len(candidates) == 0 {
		return nil
	}
	ids := make([]string, 0, len(candidates))
	for id := range candidates {
		ids = append(ids, id)
	}
	present := make(map[string][]float32, len(candidates))
	for batch := range slices.Chunk(ids, 256) {
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		q := `SELECT id FROM graph_nodes WHERE id IN (?` + strings.Repeat(",?", len(batch)-1) + `)`
		rows, err := db.query(ctx, q, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			present[id] = candidates[id]
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	if len(present) == 0 {
		return nil
	}
	return db.inTx(ctx, func(tx *sql.Tx) error {
		return db.graph.SetNodeVectorsTx(ctx, tx, present)
	})
}
