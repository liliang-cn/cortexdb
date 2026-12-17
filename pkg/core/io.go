package core

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
	"github.com/liliang-cn/cortexdb/v2/pkg/index"
)

// DumpFormat represents the format for data export
type DumpFormat string

const (
	// DumpFormatJSON exports data as JSON
	DumpFormatJSON DumpFormat = "json"
	// DumpFormatJSONL exports data as JSON Lines (one JSON object per line)
	DumpFormatJSONL DumpFormat = "jsonl"
	// DumpFormatCSV exports data as CSV (vectors as base64 encoded strings)
	DumpFormatCSV DumpFormat = "csv"
)

// DumpOptions defines options for data export
type DumpOptions struct {
	Format         DumpFormat      // Export format
	IncludeVectors bool            // Include vector data (can be large)
	IncludeIndex   bool            // Include index data (HNSW, IVF)
	Filter         *MetadataFilter // Optional filter for selective export
	BatchSize      int             // Batch size for export (default: 1000)
}

// DefaultDumpOptions returns default dump options
func DefaultDumpOptions() DumpOptions {
	return DumpOptions{
		Format:         DumpFormatJSON,
		IncludeVectors: true,
		IncludeIndex:   false,
		Filter:         nil,
		BatchSize:      1000,
	}
}

// DumpStats provides statistics about the export operation
type DumpStats struct {
	TotalEmbeddings  int   `json:"total_embeddings"`
	TotalDocuments   int   `json:"total_documents"`
	TotalCollections int   `json:"total_collections"`
	BytesWritten     int64 `json:"bytes_written"`
}

// ExportMetadata contains metadata about the export
type ExportMetadata struct {
	Version    string `json:"version"`
	Dimensions int    `json:"dimensions"`
	Count      int    `json:"count"`
	ExportedAt string `json:"exported_at"`
	Config     Config `json:"config"`
}

// ImportStats provides statistics about the import operation
type ImportStats struct {
	TotalEmbeddings int `json:"total_embeddings"`
	TotalDocuments  int `json:"total_documents"`
	FailedCount     int `json:"failed_count"`
	SkippedCount    int `json:"skipped_count"`
}

// Dump exports all embeddings to a writer in the specified format
func (s *SQLiteStore) Dump(ctx context.Context, w io.Writer, opts DumpOptions) (*DumpStats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return nil, wrapError("dump", ErrStoreClosed)
	}

	switch opts.Format {
	case DumpFormatJSON:
		return s.dumpJSON(ctx, w, opts)
	case DumpFormatJSONL:
		return s.dumpJSONL(ctx, w, opts)
	case DumpFormatCSV:
		return s.dumpCSV(ctx, w, opts)
	default:
		return nil, wrapError("dump", fmt.Errorf("unsupported format: %s", opts.Format))
	}
}

// dumpJSON streams data as a pretty-printed JSON object without loading all embeddings into RAM.
func (s *SQLiteStore) dumpJSON(ctx context.Context, w io.Writer, opts DumpOptions) (*DumpStats, error) {
	stats := &DumpStats{}

	// Run stats, count, and row streaming on a single read-only transaction so
	// metadata.count and the streamed embeddings slice share one consistent SQLite snapshot.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, wrapError("dump_json", fmt.Errorf("failed to begin read transaction: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	// Use statsLockedWith because Dump already holds s.mu.RLock().
	schemaStats, _ := s.statsLockedWith(ctx, tx)
	stats.TotalDocuments = int(schemaStats.Count)

	exportCount, err := s.countDumpEmbeddings(ctx, tx, opts)
	if err != nil {
		return nil, err
	}

	meta := ExportMetadata{
		Version:    "1.0",
		Dimensions: schemaStats.Dimensions,
		Count:      exportCount,
		ExportedAt: currentTimeStr(),
		Config:     s.config,
	}
	metaBytes, err := json.MarshalIndent(meta, "  ", "  ")
	if err != nil {
		return nil, wrapError("dump_json", fmt.Errorf("failed to encode JSON metadata: %w", err))
	}

	if _, err := io.WriteString(w, "{\n  \"metadata\": "); err != nil {
		return nil, wrapError("dump_json", fmt.Errorf("failed to write JSON header: %w", err))
	}
	if _, err := w.Write(metaBytes); err != nil {
		return nil, wrapError("dump_json", fmt.Errorf("failed to write JSON metadata: %w", err))
	}
	if _, err := io.WriteString(w, ",\n  \"embeddings\": ["); err != nil {
		return nil, wrapError("dump_json", fmt.Errorf("failed to write JSON embeddings header: %w", err))
	}

	first := true
	err = s.streamDumpEmbeddings(ctx, tx, opts, func(emb *Embedding) error {
		itemBytes, err := json.MarshalIndent(emb, "    ", "  ")
		if err != nil {
			return wrapError("dump_json", fmt.Errorf("failed to encode JSON: %w", err))
		}
		if first {
			if _, err := io.WriteString(w, "\n    "); err != nil {
				return wrapError("dump_json", fmt.Errorf("failed to write JSON: %w", err))
			}
			first = false
		} else {
			if _, err := io.WriteString(w, ",\n    "); err != nil {
				return wrapError("dump_json", fmt.Errorf("failed to write JSON: %w", err))
			}
		}
		if _, err := w.Write(itemBytes); err != nil {
			return wrapError("dump_json", fmt.Errorf("failed to write JSON: %w", err))
		}
		stats.TotalEmbeddings++
		return nil
	})
	if err != nil {
		return nil, err
	}

	closing := "]\n}\n"
	if !first {
		closing = "\n  ]\n}\n"
	}
	if _, err := io.WriteString(w, closing); err != nil {
		return nil, wrapError("dump_json", fmt.Errorf("failed to write JSON footer: %w", err))
	}

	return stats, nil
}

// dumpJSONL streams data as JSON Lines (one JSON object per line) without loading all rows into RAM.
func (s *SQLiteStore) dumpJSONL(ctx context.Context, w io.Writer, opts DumpOptions) (*DumpStats, error) {
	stats := &DumpStats{}
	encoder := json.NewEncoder(w)

	err := s.streamDumpEmbeddings(ctx, s.db, opts, func(emb *Embedding) error {
		if err := encoder.Encode(emb); err != nil {
			return wrapError("dump_jsonl", fmt.Errorf("failed to encode: %w", err))
		}
		stats.TotalEmbeddings++
		return nil
	})
	if err != nil {
		return stats, err
	}

	return stats, nil
}

// dumpCSV streams data as CSV without loading all rows into RAM.
func (s *SQLiteStore) dumpCSV(ctx context.Context, w io.Writer, opts DumpOptions) (*DumpStats, error) {
	stats := &DumpStats{}
	writer := csv.NewWriter(w)

	// Write header
	headers := []string{"id", "content", "doc_id", "metadata"}
	if opts.IncludeVectors {
		headers = append(headers, "vector")
	}
	if err := writer.Write(headers); err != nil {
		return nil, err
	}

	// Stream rows directly to CSV writer
	err := s.streamDumpEmbeddings(ctx, s.db, opts, func(emb *Embedding) error {
		row := make([]string, 0, len(headers))
		row = append(row, emb.ID, emb.Content, emb.DocID)
		if emb.Metadata != nil {
			metaJSON, _ := json.Marshal(emb.Metadata)
			row = append(row, string(metaJSON))
		} else {
			row = append(row, "")
		}
		if opts.IncludeVectors {
			vecJSON, _ := json.Marshal(emb.Vector)
			row = append(row, string(vecJSON))
		}
		if err := writer.Write(row); err != nil {
			return err
		}
		stats.TotalEmbeddings++
		return nil
	})
	if err != nil {
		return stats, err
	}

	writer.Flush()
	if err := writer.Error(); err != nil {
		return stats, wrapError("dump_csv", fmt.Errorf("failed to flush CSV: %w", err))
	}

	return stats, nil
}

func (s *SQLiteStore) buildDumpWhereClause(opts DumpOptions) (string, []interface{}) {
	if opts.Filter == nil || opts.Filter.IsEmpty() {
		return "", nil
	}
	whereClause, params := opts.Filter.ToSQL()
	if whereClause == "" {
		return "", nil
	}
	// Prefix metadata with 'e.' to avoid ambiguity with collections table
	whereClause = strings.ReplaceAll(whereClause, "json_extract(metadata", "json_extract(e.metadata")
	return " WHERE " + whereClause, params
}

func (s *SQLiteStore) countDumpEmbeddings(ctx context.Context, q queryRower, opts DumpOptions) (int, error) {
	where, args := s.buildDumpWhereClause(opts)
	var count int
	if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM embeddings e"+where, args...).Scan(&count); err != nil {
		return 0, wrapError("count_dump_embeddings", fmt.Errorf("failed to count: %w", err))
	}
	return count, nil
}

// streamDumpEmbeddings streams embeddings row-by-row from SQLite in cursor order,
// avoiding loading the entire embeddings table into memory.
func (s *SQLiteStore) streamDumpEmbeddings(ctx context.Context, q queryer, opts DumpOptions, fn func(*Embedding) error) error {
	where, args := s.buildDumpWhereClause(opts)
	var query string
	if opts.IncludeVectors {
		query = `
			SELECT e.id, e.collection_id, c.name, e.vector, e.content, e.doc_id, e.metadata
			FROM embeddings e
			LEFT JOIN collections c ON e.collection_id = c.id` + where
	} else {
		query = `
			SELECT e.id, e.collection_id, c.name, e.content, e.doc_id, e.metadata
			FROM embeddings e
			LEFT JOIN collections c ON e.collection_id = c.id` + where
	}

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return wrapError("get_all_embeddings", fmt.Errorf("failed to query: %w", err))
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var emb *Embedding
		if opts.IncludeVectors {
			scoredEmb, err := s.scanEmbedding(rows)
			if err != nil {
				continue
			}
			emb = &Embedding{
				ID:         scoredEmb.ID,
				Collection: scoredEmb.Collection,
				Vector:     scoredEmb.Vector,
				Content:    scoredEmb.Content,
				DocID:      scoredEmb.DocID,
				Metadata:   scoredEmb.Metadata,
			}
		} else {
			var id, content, metadataJSON string
			var docID, collectionName sql.NullString
			var collectionID int
			if err := rows.Scan(&id, &collectionID, &collectionName, &content, &docID, &metadataJSON); err != nil {
				continue
			}
			metadata, err := encoding.DecodeMetadata(metadataJSON)
			if err != nil {
				metadata = nil
			}
			emb = &Embedding{
				ID:         id,
				Collection: collectionName.String,
				Content:    content,
				DocID:      docID.String,
				Metadata:   metadata,
			}
		}

		if err := fn(emb); err != nil {
			return err
		}
	}

	return rows.Err()
}

// Load imports embeddings from a reader
func (s *SQLiteStore) Load(ctx context.Context, r io.Reader, opts LoadOptions) (*ImportStats, error) {
	if s.closed {
		return nil, wrapError("load", ErrStoreClosed)
	}

	switch opts.Format {
	case DumpFormatJSON:
		return s.loadJSON(ctx, r, opts)
	case DumpFormatJSONL:
		return s.loadJSONL(ctx, r, opts)
	default:
		return nil, wrapError("load", fmt.Errorf("unsupported format: %s", opts.Format))
	}
}

// LoadOptions defines options for data import
type LoadOptions struct {
	Format       DumpFormat // Import format
	SkipExisting bool       // Skip existing embeddings (by ID)
	Replace      bool       // Replace existing embeddings
	BatchSize    int        // Batch size for import (default: 100)
	Upsert       bool       // Use upsert instead of insert
}

// DefaultLoadOptions returns default load options
func DefaultLoadOptions() LoadOptions {
	return LoadOptions{
		Format:       DumpFormatJSON,
		SkipExisting: true,
		Replace:      false,
		BatchSize:    100,
		Upsert:       true,
	}
}

// loadJSON imports data from JSON format
func (s *SQLiteStore) loadJSON(ctx context.Context, r io.Reader, opts LoadOptions) (*ImportStats, error) {
	stats := &ImportStats{}

	var export struct {
		Metadata   ExportMetadata `json:"metadata"`
		Embeddings []*Embedding   `json:"embeddings"`
	}

	decoder := json.NewDecoder(r)
	if err := decoder.Decode(&export); err != nil {
		return nil, wrapError("load_json", fmt.Errorf("failed to decode JSON: %w", err))
	}

	// Batch upsert
	for _, emb := range export.Embeddings {
		skipped, err := s.processImportEmbedding(ctx, emb, opts)
		if err != nil {
			stats.FailedCount++
			continue
		}
		if skipped {
			stats.SkippedCount++
		} else {
			stats.TotalEmbeddings++
		}
	}

	return stats, nil
}

// loadJSONL imports data from JSON Lines format
func (s *SQLiteStore) loadJSONL(ctx context.Context, r io.Reader, opts LoadOptions) (*ImportStats, error) {
	stats := &ImportStats{}

	decoder := json.NewDecoder(r)
	for {
		var emb Embedding
		if err := decoder.Decode(&emb); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			stats.FailedCount++
			continue
		}

		skipped, err := s.processImportEmbedding(ctx, &emb, opts)
		if err != nil {
			stats.FailedCount++
			continue
		}
		if skipped {
			stats.SkippedCount++
		} else {
			stats.TotalEmbeddings++
		}
	}

	return stats, nil
}

// processImportEmbedding processes a single embedding during import
func (s *SQLiteStore) processImportEmbedding(ctx context.Context, emb *Embedding, opts LoadOptions) (skipped bool, err error) {
	// Check if exists
	if opts.SkipExisting {
		existing, _ := s.GetByID(ctx, emb.ID)
		if existing != nil {
			return true, nil
		}
	}

	// Use upsert or insert
	if opts.Upsert {
		return false, s.Upsert(ctx, emb)
	}

	return false, s.Upsert(ctx, emb)
}

// DumpToFile exports data to a file
func (s *SQLiteStore) DumpToFile(ctx context.Context, filepath string, opts DumpOptions) (*DumpStats, error) {
	file, err := os.Create(filepath)
	if err != nil {
		return nil, wrapError("dump_to_file", fmt.Errorf("failed to create file: %w", err))
	}
	defer func() { _ = file.Close() }()

	stats, err := s.Dump(ctx, file, opts)
	if err != nil {
		// Remove partial file on error
		_ = os.Remove(filepath)
		return nil, err
	}

	return stats, nil
}

// LoadFromFile imports data from a file
func (s *SQLiteStore) LoadFromFile(ctx context.Context, filepath string, opts LoadOptions) (*ImportStats, error) {
	file, err := os.Open(filepath)
	if err != nil {
		return nil, wrapError("load_from_file", fmt.Errorf("failed to open file: %w", err))
	}
	defer func() { _ = file.Close() }()

	return s.Load(ctx, file, opts)
}

// ExportIndex exports the index data (HNSW/IVF) to a file
func (s *SQLiteStore) ExportIndex(ctx context.Context, filepath string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return wrapError("export_index", ErrStoreClosed)
	}

	file, err := os.Create(filepath)
	if err != nil {
		return wrapError("export_index", fmt.Errorf("failed to create file: %w", err))
	}
	defer func() { _ = file.Close() }()

	// Export HNSW index if available
	if s.hnswIndex != nil {
		if err := s.hnswIndex.Save(file); err != nil {
			return wrapError("export_index", fmt.Errorf("failed to save HNSW: %w", err))
		}
		return nil
	}

	// Export IVF index if available
	if s.ivfIndex != nil {
		if err := s.ivfIndex.Save(file); err != nil {
			return wrapError("export_index", fmt.Errorf("failed to save IVF: %w", err))
		}
		return nil
	}

	return wrapError("export_index", fmt.Errorf("no index to export"))
}

// ImportIndex imports index data from a file
func (s *SQLiteStore) ImportIndex(ctx context.Context, filepath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return wrapError("import_index", ErrStoreClosed)
	}

	file, err := os.Open(filepath)
	if err != nil {
		return wrapError("import_index", fmt.Errorf("failed to open file: %w", err))
	}
	defer func() { _ = file.Close() }()

	// Try to load as HNSW first
	if s.config.HNSW.Enabled {
		if s.hnswIndex == nil {
			// Initialize index if not exists
			// HNSW needs distance function, use cosine similarity as default
			s.hnswIndex = index.NewHNSW(s.config.HNSW.M, s.config.HNSW.EfConstruction, func(a, b []float32) float32 {
				// Convert cosine similarity to distance (1 - similarity)
				return float32(1.0 - CosineSimilarity(a, b))
			})
		}

		if err := s.hnswIndex.Load(file); err != nil {
			// Try IVF format
			file.Seek(0, 0)
			if s.ivfIndex == nil {
				s.ivfIndex = index.NewIVFIndex(s.config.VectorDim, s.config.IVF.NCentroids)
			}
			if err := s.ivfIndex.Load(file); err != nil {
				return wrapError("import_index", fmt.Errorf("failed to load index: %w", err))
			}
		}
		return nil
	}

	return wrapError("import_index", fmt.Errorf("no index enabled in config"))
}

// Backup writes a consistent copy of the whole database to filepath, without
// stopping writers: VACUUM INTO runs inside a read transaction, so the copy
// includes everything committed to the WAL at the moment it starts and nothing
// committed after. That is the reason it is preferred over copying the file —
// a .db taken on its own while the server runs is missing whatever is still in
// the -wal, and looks fine until it is restored.
//
// SQLite refuses an existing destination, so this never overwrites a backup.
//
// The destination is a bound parameter rather than interpolated into the SQL.
// VACUUM INTO takes an expression, so the driver accepts one, and it must: the
// gRPC AdminService lets a remote caller choose this path, the driver executes
// multiple statements from one string, and a quote in the filename would
// otherwise let that caller append SQL of their own to a statement running
// against the brain.
func (s *SQLiteStore) Backup(ctx context.Context, filepath string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return wrapError("backup", ErrStoreClosed)
	}

	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", filepath); err != nil {
		return wrapError("backup", fmt.Errorf("failed to create backup: %w", err))
	}

	return nil
}

// scanEmbeddingWithACL scans a row with ACL field
func (s *SQLiteStore) scanEmbeddingWithACL(rows *sql.Rows) (*Embedding, error) {
	var emb Embedding
	var vectorBytes []byte
	var metadataJSON, aclJSON []byte

	err := rows.Scan(&emb.ID, &vectorBytes, &emb.Content, &emb.DocID, &metadataJSON, &aclJSON)
	if err != nil {
		return nil, err
	}

	// Decode vector
	if len(vectorBytes) > 0 {
		emb.Vector, err = encoding.DecodeVector(vectorBytes)
		if err != nil {
			return nil, err
		}
	}

	// Decode metadata
	if len(metadataJSON) > 0 {
		if err := json.Unmarshal(metadataJSON, &emb.Metadata); err != nil {
			emb.Metadata = make(map[string]string)
		}
	}

	// Decode ACL
	if len(aclJSON) > 0 {
		if err := json.Unmarshal(aclJSON, &emb.ACL); err != nil {
			emb.ACL = nil
		}
	}

	return &emb, nil
}

// currentTimeStr returns current time as ISO string
func currentTimeStr() string {
	return time.Now().Format(time.RFC3339)
}

// Helper to convert import stats to string
func (s *ImportStats) String() string {
	return fmt.Sprintf("ImportStats{Total: %d, Failed: %d, Skipped: %d}",
		s.TotalEmbeddings, s.FailedCount, s.SkippedCount)
}
