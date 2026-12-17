package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Document represents a high-level document containing multiple embeddings (chunks)
type Document struct {
	ID        string                 `json:"id"`
	Title     string                 `json:"title"`
	SourceURL string                 `json:"source_url,omitempty"`
	Content   string                 `json:"content,omitempty"` // Full document content
	Version   int                    `json:"version"`
	Author    string                 `json:"author,omitempty"`
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
	ACL       []string               `json:"acl,omitempty"` // Allowed user IDs or groups
	CreatedAt time.Time              `json:"created_at"`
	UpdatedAt time.Time              `json:"updated_at"`
}

// CreateDocument creates a new document record
func (s *SQLiteStore) CreateDocument(ctx context.Context, doc *Document) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return wrapError("create_document", ErrStoreClosed)
	}

	metadataJSON, err := json.Marshal(doc.Metadata)
	if err != nil {
		return wrapError("create_document", fmt.Errorf("failed to marshal metadata: %w", err))
	}

	aclJSON, err := json.Marshal(doc.ACL)
	if err != nil {
		return wrapError("create_document", fmt.Errorf("failed to marshal ACL: %w", err))
	}

	query := `
		INSERT INTO documents (id, title, source_url, content, version, author, metadata, acl, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
	`

	_, err = s.db.ExecContext(ctx, query, doc.ID, doc.Title, doc.SourceURL, doc.Content, doc.Version, doc.Author, metadataJSON, aclJSON)
	if err != nil {
		return wrapError("create_document", fmt.Errorf("failed to insert document: %w", err))
	}

	return nil
}

// GetDocument retrieves a document by ID
func (s *SQLiteStore) GetDocument(ctx context.Context, id string) (*Document, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return nil, wrapError("get_document", ErrStoreClosed)
	}

	var doc Document
	var metadataJSON, aclJSON []byte

	query := `
		SELECT id, title, source_url, content, version, author, metadata, acl, created_at, updated_at
		FROM documents WHERE id = ?
	`

	err := s.db.QueryRowContext(ctx, query, id).Scan(
		&doc.ID, &doc.Title, &doc.SourceURL, &doc.Content, &doc.Version, &doc.Author,
		&metadataJSON, &aclJSON, &doc.CreatedAt, &doc.UpdatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, wrapError("get_document", ErrNotFound)
	}
	if err != nil {
		return nil, wrapError("get_document", err)
	}

	if len(metadataJSON) > 0 {
		_ = json.Unmarshal(metadataJSON, &doc.Metadata)
	}
	if len(aclJSON) > 0 {
		_ = json.Unmarshal(aclJSON, &doc.ACL)
	}

	return &doc, nil
}

// DeleteDocument deletes a document and all its associated embeddings (chunks)
func (s *SQLiteStore) DeleteDocument(ctx context.Context, id string) error {
	s.mu.RLock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.mu.RUnlock()
		}
	}
	defer unlock()

	if s.closed {
		return wrapError("delete_document", ErrStoreClosed)
	}

	// Wrap embedding deletion (with RETURNING id when in-memory indexes exist)
	// and document deletion in a single SQLite transaction so a concurrent
	// Upsert cannot insert a chunk between reading IDs and deleting the document.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return wrapError("delete_document", fmt.Errorf("failed to begin transaction: %w", err))
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var ids []string
	if s.hasMemoryIndex() {
		ids, err = deleteReturningIDs(ctx, tx, "DELETE FROM embeddings WHERE doc_id = ? RETURNING id", id)
		if err != nil {
			return wrapError("delete_document", fmt.Errorf("failed to delete document embeddings: %w", err))
		}
	}

	// Delete document (FK CASCADE handles any remaining embeddings when no memory index is active).
	_, err = tx.ExecContext(ctx, "DELETE FROM documents WHERE id = ?", id)
	if err != nil {
		return wrapError("delete_document", fmt.Errorf("failed to delete document: %w", err))
	}

	var syncInOrder func(func())
	if len(ids) > 0 {
		syncInOrder = s.ReserveIndexSync()
		defer syncInOrder(nil)
	}

	if err := tx.Commit(); err != nil {
		return wrapError("delete_document", fmt.Errorf("failed to commit transaction: %w", err))
	}
	committed = true

	// Remove deleted IDs from in-memory indexes in exact SQLite commit order.
	if syncInOrder != nil {
		unlock()
		syncInOrder(func() {
			s.mu.RLock()
			defer s.mu.RUnlock()
			if s.closed {
				return
			}
			s.forgetIndexedIDs(ids)
		})
	}

	return nil
}

// UpdateDocument updates an existing document's metadata and other fields
func (s *SQLiteStore) UpdateDocument(ctx context.Context, doc *Document) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return wrapError("update_document", ErrStoreClosed)
	}

	metadataJSON, err := json.Marshal(doc.Metadata)
	if err != nil {
		return wrapError("update_document", fmt.Errorf("failed to marshal metadata: %w", err))
	}

	aclJSON, err := json.Marshal(doc.ACL)
	if err != nil {
		return wrapError("update_document", fmt.Errorf("failed to marshal ACL: %w", err))
	}

	query := `
		UPDATE documents
		SET title = ?, source_url = ?, content = ?, version = ?, author = ?, metadata = ?, acl = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`

	result, err := s.db.ExecContext(ctx, query, doc.Title, doc.SourceURL, doc.Content, doc.Version, doc.Author, metadataJSON, aclJSON, doc.ID)
	if err != nil {
		return wrapError("update_document", fmt.Errorf("failed to update document: %w", err))
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return wrapError("update_document", err)
	}
	if rowsAffected == 0 {
		return wrapError("update_document", ErrNotFound)
	}

	return nil
}

// ListDocumentsWithFilter lists documents matching specific criteria
// TODO: Add more filter options as needed
func (s *SQLiteStore) ListDocumentsWithFilter(ctx context.Context, author string, limit int) ([]*Document, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT id, title, source_url, content, version, author, metadata, acl, created_at, updated_at
		FROM documents WHERE 1=1
	`
	args := []interface{}{}

	if author != "" {
		query += " AND author = ?"
		args = append(args, author)
	}

	query += " ORDER BY created_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, wrapError("list_documents", err)
	}
	defer rows.Close()

	var docs []*Document
	for rows.Next() {
		var doc Document
		var metadataJSON, aclJSON []byte
		if err := rows.Scan(&doc.ID, &doc.Title, &doc.SourceURL, &doc.Content, &doc.Version, &doc.Author, &metadataJSON, &aclJSON, &doc.CreatedAt, &doc.UpdatedAt); err != nil {
			continue
		}
		if len(metadataJSON) > 0 {
			_ = json.Unmarshal(metadataJSON, &doc.Metadata)
		}
		if len(aclJSON) > 0 {
			_ = json.Unmarshal(aclJSON, &doc.ACL)
		}
		docs = append(docs, &doc)
	}

	return docs, nil
}
