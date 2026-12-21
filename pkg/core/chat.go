package core

import (
	"container/heap"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
	"github.com/liliang-cn/cortexdb/v2/internal/memorygate"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// Session represents a chat session or conversation thread
type Session struct {
	ID        string                 `json:"id"`
	UserID    string                 `json:"user_id"`
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
	CreatedAt time.Time              `json:"created_at"`
	UpdatedAt time.Time              `json:"updated_at"`
}

// Message represents a single message in a chat session
type Message struct {
	ID        string                 `json:"id"`
	SessionID string                 `json:"session_id"`
	Role      string                 `json:"role"` // 'user', 'assistant', 'system'
	Content   string                 `json:"content"`
	Vector    []float32              `json:"vector,omitempty"` // Embedding for long-term memory
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
	CreatedAt time.Time              `json:"created_at"`
}

// CreateSession creates a new chat session
func (s *SQLiteStore) CreateSession(ctx context.Context, session *Session) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return wrapError("create_session", ErrStoreClosed)
	}

	metadataJSON, _ := json.Marshal(session.Metadata)

	query := `
		INSERT INTO sessions (id, user_id, metadata, created_at, updated_at)
		VALUES (?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
	`
	_, err := s.db.ExecContext(ctx, query, session.ID, session.UserID, metadataJSON)
	return err
}

// GetSession retrieves a session by ID
func (s *SQLiteStore) GetSession(ctx context.Context, id string) (*Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var sess Session
	var metadataJSON []byte

	err := s.db.QueryRowContext(ctx, "SELECT id, user_id, metadata, created_at, updated_at FROM sessions WHERE id = ?", id).
		Scan(&sess.ID, &sess.UserID, &metadataJSON, &sess.CreatedAt, &sess.UpdatedAt)

	if err == sql.ErrNoRows {
		return nil, wrapError("get_session", ErrNotFound)
	}
	if err != nil {
		return nil, err
	}

	if len(metadataJSON) > 0 {
		_ = json.Unmarshal(metadataJSON, &sess.Metadata)
	}
	return &sess, nil
}

// AddMessage adds a message to a session
// If vector is provided, it can be used for semantic search over chat history
func (s *SQLiteStore) AddMessage(ctx context.Context, msg *Message) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return wrapError("add_message", ErrStoreClosed)
	}

	metadataJSON, _ := json.Marshal(msg.Metadata)

	// Encode vector if present
	var vectorBytes []byte
	var err error
	if len(msg.Vector) > 0 {
		vectorBytes, err = encoding.EncodeVector(msg.Vector)
		if err != nil {
			return fmt.Errorf("failed to encode message vector: %w", err)
		}
	}

	query := `
		INSERT INTO messages (id, session_id, role, content, vector, metadata, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`
	_, err = s.db.ExecContext(ctx, query, msg.ID, msg.SessionID, msg.Role, msg.Content, vectorBytes, metadataJSON, time.Now().UTC())

	// If vector is present, we should also index it in the main embeddings table or HNSW
	// However, for simplicity, we treat message vectors separately or rely on user to also call Upsert()
	// if they want it in the global search index.
	// TODO: Consider an option to auto-index messages into a "chat_memory" collection.

	return err
}

// GetSessionHistory retrieves recent messages from a session
func (s *SQLiteStore) GetSessionHistory(ctx context.Context, sessionID string, limit int) ([]*Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT id, session_id, role, content, vector, metadata, created_at
		FROM messages 
		WHERE session_id = ? 
		ORDER BY created_at DESC 
		LIMIT ?
	`

	rows, err := s.db.QueryContext(ctx, query, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []*Message
	for rows.Next() {
		var msg Message
		var vectorBytes, metadataJSON []byte

		if err := rows.Scan(&msg.ID, &msg.SessionID, &msg.Role, &msg.Content, &vectorBytes, &metadataJSON, &msg.CreatedAt); err != nil {
			continue
		}

		if len(vectorBytes) > 0 {
			msg.Vector, _ = encoding.DecodeVector(vectorBytes)
		}
		if len(metadataJSON) > 0 {
			_ = json.Unmarshal(metadataJSON, &msg.Metadata)
		}

		messages = append(messages, &msg)
	}

	// Reverse to return chronological order (oldest first)
	for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
		messages[i], messages[j] = messages[j], messages[i]
	}

	return messages, nil
}

// SearchChatHistory performs semantic search over messages
// This requires messages to have vectors stored
// ScoredMessage pairs a message with its cosine similarity to the query.
type ScoredMessage struct {
	Message *Message
	Score   float64
}

// SearchChatHistoryScored is SearchChatHistory with the similarity kept.
//
// The score was always computed and then thrown away, which forced callers to
// rank by list position and left them nothing to threshold on — and a vector
// search without a floor returns its nearest neighbours to every query,
// including queries the store holds nothing about.
func (s *SQLiteStore) SearchChatHistoryScored(ctx context.Context, queryVec []float32, sessionID string, limit int) ([]ScoredMessage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// A linear scan over the session's vectors, which come from the cache
	// (chat_vector_cache.go) when nothing has changed them; only the rows that
	// make the cut are read in full. Reading content, metadata and timestamp of
	// every row — and parsing each one's metadata JSON — to keep a handful used
	// to cost most of a recall on a two-core node.
	ids, vectors, err := s.sessionMessageVectors(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		id     string
		vector []float32
		score  float64
	}
	candidates := make([]candidate, len(ids))
	for i, id := range ids {
		candidates[i] = candidate{id: id, vector: vectors[i], score: float64(float32(s.similarityFn(queryVec, vectors[i])))}
	}

	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].score > candidates[j].score })
	limit = min(max(limit, 0), len(candidates))
	var gate string
	if memorygate.Enabled(ctx) {
		gate = memorygate.Clause(sqldialect.For(sqldialect.SQLite), "metadata")
	}
	result := make([]ScoredMessage, 0, limit)
	// Review status can change without invalidating the vector cache. Check
	// it when loading the ranked rows, continuing only if the gate left gaps.
	batchSize := limit
	for len(candidates) > 0 && len(result) < limit {
		batch := candidates[:min(batchSize, len(candidates))]
		candidates = candidates[len(batch):]
		args := make([]any, len(batch))
		for i, c := range batch {
			args[i] = c.id
		}
		byID, err := s.loadScoredMessages(ctx, args, gate)
		if err != nil {
			return nil, err
		}
		for _, c := range batch {
			msg := byID[c.id]
			if msg == nil {
				continue
			}
			msg.Vector = append([]float32(nil), c.vector...) // the cache's copy stays the cache's
			result = append(result, ScoredMessage{Message: msg, Score: c.score})
			if len(result) == limit {
				break
			}
		}
		if gate == "" {
			break
		}
		// Avoid one query per tiny pool on long runs of hidden rows.
		batchSize = min(512, 2*batchSize)
	}
	return result, nil
}

func (s *SQLiteStore) loadScoredMessages(ctx context.Context, args []any, gate string) (map[string]*Message, error) {
	placeholders := strings.Repeat(",?", len(args))[1:]
	full, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, role, content, metadata, created_at
		FROM messages
		WHERE id IN (`+placeholders+`)`+gate, args...)
	if err != nil {
		return nil, err
	}
	defer full.Close()
	byID := make(map[string]*Message, len(args))
	for full.Next() {
		var msg Message
		var metadataJSON []byte
		if err := full.Scan(&msg.ID, &msg.SessionID, &msg.Role, &msg.Content, &metadataJSON, &msg.CreatedAt); err != nil {
			return nil, err
		}
		if len(metadataJSON) > 0 {
			_ = json.Unmarshal(metadataJSON, &msg.Metadata)
		}
		byID[msg.ID] = &msg
	}
	return byID, full.Err()
}

// SearchChatHistory returns the messages alone, for callers that never needed
// the scores.
func (s *SQLiteStore) SearchChatHistory(ctx context.Context, queryVec []float32, sessionID string, limit int) ([]*Message, error) {
	scored, err := s.SearchChatHistoryScored(ctx, queryVec, sessionID, limit)
	if err != nil {
		return nil, err
	}
	result := make([]*Message, 0, len(scored))
	for _, sm := range scored {
		result = append(result, sm.Message)
	}
	return result, nil
}

// KeywordSearchMessages performs BM25 full-text search over all messages belonging to a user.
// It uses the SQLite FTS5 virtual table (messages_fts) for efficient keyword matching.
// excludeSessionID may be empty to search across all sessions.
func (s *SQLiteStore) KeywordSearchMessages(ctx context.Context, query, userID, excludeSessionID string, limit int) ([]*Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if query == "" || userID == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}

	// The query is words to find, not an FTS5 expression — see MatchExpression.
	// Without this, searching your own history for anything hyphenated is a
	// syntax error rather than a search.
	match := MatchExpression(query)
	if match == "" {
		return nil, nil
	}

	// FTS5 bm25() returns negative values; ORDER BY rank ASC gives best matches first.
	index := CJKAwareIndex("messages_fts", query)
	q := `
		SELECT m.id, m.session_id, m.role, m.content, m.vector, m.metadata, m.created_at
		FROM ` + index + `
		JOIN messages m ON m.rowid = ` + index + `.rowid
		JOIN sessions s ON s.id = m.session_id
		WHERE ` + index + ` MATCH ?
		  AND s.user_id = ?
		  AND (? = '' OR m.session_id != ?)
		ORDER BY bm25(` + index + `)
		LIMIT ?
	`
	rows, err := s.db.QueryContext(ctx, q, match, userID, excludeSessionID, excludeSessionID, limit)
	if err != nil {
		return nil, fmt.Errorf("keyword search messages: %w", err)
	}
	defer rows.Close()

	return scanMessages(rows)
}

type msgCandidate struct {
	id     string
	vector []float32
	score  float32
}

type msgCandidateMinHeap []msgCandidate

func (h msgCandidateMinHeap) Len() int           { return len(h) }
func (h msgCandidateMinHeap) Less(i, j int) bool { return h[i].score < h[j].score }
func (h msgCandidateMinHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *msgCandidateMinHeap) Push(x any)        { *h = append(*h, x.(msgCandidate)) }
func (h *msgCandidateMinHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// SearchMessagesByUser performs semantic (vector similarity) search across all sessions for a user,
// optionally excluding a specific session (e.g., current session already covered by short-term memory).
func (s *SQLiteStore) SearchMessagesByUser(ctx context.Context, userID string, queryVec []float32, excludeSessionID string, limit int) ([]*Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if userID == "" || len(queryVec) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}

	// 1. Fetch the user's matching session IDs.
	sessRows, err := s.db.QueryContext(ctx,
		`SELECT id FROM sessions WHERE user_id = ? AND (? = '' OR id != ?)`,
		userID, excludeSessionID, excludeSessionID)
	if err != nil {
		return nil, fmt.Errorf("search messages by user: %w", err)
	}
	var sessionIDs []string
	for sessRows.Next() {
		var sid string
		if err := sessRows.Scan(&sid); err != nil {
			_ = sessRows.Close()
			return nil, fmt.Errorf("search messages by user: %w", err)
		}
		sessionIDs = append(sessionIDs, sid)
	}
	if err := sessRows.Err(); err != nil {
		_ = sessRows.Close()
		return nil, fmt.Errorf("search messages by user: %w", err)
	}
	_ = sessRows.Close()

	if len(sessionIDs) == 0 {
		return []*Message{}, nil
	}

	// 2. Score vectors using a bounded limit-sized min-heap (O(N log K) time, O(K) memory).
	// For users with <= 64 sessions, reuse the per-session decoded vector cache
	// (fast steady-state recall on large sessions). For users with many tiny
	// sessions (> 64), avoid N per-session version queries and scan (id, vector)
	// in a single SQL query with a reusable decode buffer.
	const maxCachedUserSessions = 64
	best := make(msgCandidateMinHeap, 0, min(limit, topKHeapStart))
	if len(sessionIDs) <= maxCachedUserSessions {
		for _, sid := range sessionIDs {
			ids, vectors, err := s.sessionMessageVectors(ctx, sid)
			if err != nil {
				return nil, fmt.Errorf("search messages by user: %w", err)
			}
			for i, id := range ids {
				score := float32(s.similarityFn(queryVec, vectors[i]))
				if len(best) < limit {
					heap.Push(&best, msgCandidate{id: id, vector: vectors[i], score: score})
				} else if score > best[0].score {
					best[0] = msgCandidate{id: id, vector: vectors[i], score: score}
					heap.Fix(&best, 0)
				}
			}
		}
	} else {
		rows, err := s.db.QueryContext(ctx, `
			SELECT m.id, m.vector
			FROM messages m
			JOIN sessions s ON s.id = m.session_id
			WHERE s.user_id = ?
			  AND (? = '' OR m.session_id != ?)
			  AND m.vector IS NOT NULL
		`, userID, excludeSessionID, excludeSessionID)
		if err != nil {
			return nil, fmt.Errorf("search messages by user: %w", err)
		}
		scratch := make([]float32, 0, len(queryVec))
		var id string
		var vectorBytes []byte
		for rows.Next() {
			if err := rows.Scan(&id, &vectorBytes); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("search messages by user: %w", err)
			}
			vec, err := encoding.DecodeVectorInto(scratch, vectorBytes)
			if err != nil || len(vec) == 0 {
				continue
			}
			scratch = vec
			score := float32(s.similarityFn(queryVec, vec))
			if len(best) < limit {
				vecCopy := append([]float32(nil), vec...)
				heap.Push(&best, msgCandidate{id: id, vector: vecCopy, score: score})
			} else if score > best[0].score {
				vecCopy := append([]float32(nil), vec...)
				best[0] = msgCandidate{id: id, vector: vecCopy, score: score}
				heap.Fix(&best, 0)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("search messages by user: %w", err)
		}
		_ = rows.Close()
	}

	if len(best) == 0 {
		return []*Message{}, nil
	}

	// Pop in ascending score order into reverse slots -> descending score order.
	winners := make([]msgCandidate, len(best))
	for i := len(winners) - 1; i >= 0; i-- {
		winners[i] = heap.Pop(&best).(msgCandidate)
	}

	// 3. Batch-fetch full message rows only for the final top-K winners.
	byID := make(map[string]*Message, len(winners))
	const chunkSize = 500
	for start := 0; start < len(winners); start += chunkSize {
		end := start + chunkSize
		if end > len(winners) {
			end = len(winners)
		}
		chunk := winners[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, w := range chunk {
			placeholders[i] = "?"
			args[i] = w.id
		}
		full, err := s.db.QueryContext(ctx,
			`SELECT id, session_id, role, content, metadata, created_at FROM messages WHERE id IN (`+strings.Join(placeholders, ",")+`)`,
			args...)
		if err != nil {
			return nil, fmt.Errorf("search messages by user: %w", err)
		}
		for full.Next() {
			var msg Message
			var metaJSON []byte
			if err := full.Scan(&msg.ID, &msg.SessionID, &msg.Role, &msg.Content, &metaJSON, &msg.CreatedAt); err != nil {
				_ = full.Close()
				return nil, fmt.Errorf("search messages by user: %w", err)
			}
			if len(metaJSON) > 0 {
				_ = json.Unmarshal(metaJSON, &msg.Metadata)
			}
			byID[msg.ID] = &msg
		}
		if err := full.Err(); err != nil {
			_ = full.Close()
			return nil, fmt.Errorf("search messages by user: %w", err)
		}
		_ = full.Close()
	}

	out := make([]*Message, 0, len(winners))
	for _, w := range winners {
		msg, ok := byID[w.id]
		if !ok {
			continue // deleted between passes
		}
		msg.Vector = append([]float32(nil), w.vector...) // preserve cache isolation
		out = append(out, msg)
	}
	return out, nil
}

// scanMessages is a helper that reads Message rows from an *sql.Rows result set.
func scanMessages(rows *sql.Rows) ([]*Message, error) {
	var msgs []*Message
	for rows.Next() {
		var msg Message
		var vBytes, metaJSON []byte
		if err := rows.Scan(&msg.ID, &msg.SessionID, &msg.Role, &msg.Content, &vBytes, &metaJSON, &msg.CreatedAt); err != nil {
			continue
		}
		if len(vBytes) > 0 {
			msg.Vector, _ = encoding.DecodeVector(vBytes)
		}
		if len(metaJSON) > 0 {
			_ = json.Unmarshal(metaJSON, &msg.Metadata)
		}
		msgs = append(msgs, &msg)
	}
	return msgs, rows.Err()
}
