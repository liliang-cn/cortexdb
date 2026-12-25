package cli

// A copy of the shared brain's memories and knowledge on this machine, for the
// times the brain is away. Off unless CORTEXDB_REMOTE_COPY=1: it puts the brain
// on this machine's disk. A key confined to a part of the brain cannot have
// one, because the brain lets it neither list the memories nor read the
// change feed.
//
// The MCP server makes it, and then keeps it in step by the brain's change
// feed. It is searched by words and by the graph of what the texts mention;
// no text is sent to an embedder for it. An answer from it says so, and from
// when it is.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	rpcv1 "github.com/liliang-cn/cortexdb/v2/pkg/rpc/v1"
)

func copyWanted() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CORTEXDB_REMOTE_COPY"))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

type brainCopy struct {
	path   string
	off    bool // the brain refused to be copied; not asked again by this process
	swapMu sync.RWMutex
}

// copyReads are the tools the copy can answer: the ones about memories and
// knowledge. The graph others wrote, workflows and the rest are not in it.
var copyReads = []string{"knowledge_memory_recall", "knowledge_memory_build_context_pack", "memory_search", "memory_get", "memory_list_all", "knowledge_search", "knowledge_get"}

// copyState says how far the copy has followed the brain.
type copyState struct {
	Cursor int64     `json:"cursor"`
	AsOf   time.Time `json:"as_of"`
	Full   bool      `json:"full"`           // the first copy was finished
	File   string    `json:"file,omitempty"` // active replica filename in dir; defaults to "copy.db"
}

func (c *brainCopy) statePath() string { return strings.TrimSuffix(c.path, ".db") + ".json" }

func (c *brainCopy) activePath(s copyState) string {
	file := strings.TrimSpace(s.File)
	if file == "" || filepath.Base(file) != file || !filepath.IsLocal(file) {
		return c.path
	}
	return filepath.Join(filepath.Dir(c.path), file)
}

func (c *brainCopy) state() copyState {
	var s copyState
	if raw, err := os.ReadFile(c.statePath()); err == nil {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

func (c *brainCopy) setState(s copyState) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return writePrivate(c.statePath(), raw)
}

func openCopyDB(path string) (*cortexdb.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// Made before SQLite would make it, for this user only; its -wal and
	// -shm take the same mode.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	return cortexdb.Open(cortexdb.DefaultConfig(path))
}

func (c *brainCopy) openExisting(s copyState) (*cortexdb.DB, error) {
	path := c.activePath(s)
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	return cortexdb.Open(cortexdb.DefaultConfig(path))
}

// answer runs a read on the copy.
func (c *brainCopy) answer(ctx context.Context, name, args, why string) (*rpcv1.CallToolResponse, bool) {
	if !slices.Contains(copyReads, name) {
		return nil, false
	}
	c.swapMu.RLock()
	defer c.swapMu.RUnlock()
	state := c.state()
	if !state.Full {
		return nil, false
	}
	db, err := c.openExisting(state)
	if errors.Is(err, os.ErrNotExist) {
		// Another process may have atomically swapped copy.json and removed
		// the previous file right after we read state; reload once.
		state = c.state()
		if !state.Full {
			return nil, false
		}
		db, err = c.openExisting(state)
	}
	if err != nil {
		log.Printf("cortexdb: the copy of the brain cannot be opened: %v", err)
		return nil, false
	}
	defer func() { _ = db.Close() }()
	if args == "" {
		args = "{}"
	}
	res, err := db.GraphRAGTools().Call(ctx, name, json.RawMessage(args))
	if err != nil {
		return nil, false
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return nil, false
	}
	var all map[string]json.RawMessage
	if json.Unmarshal(raw, &all) != nil || all == nil {
		return nil, false
	}
	note, err := json.Marshal(map[string]any{
		"as_of": state.AsOf.Format(time.RFC3339),
		"note":  why + ". This is from the copy on this machine, as of " + state.AsOf.Local().Format("2006-01-02 15:04") + ".",
	})
	if err != nil {
		return nil, false
	}
	all["offline_copy"] = note
	if raw, err = json.Marshal(all); err != nil {
		return nil, false
	}
	return &rpcv1.CallToolResponse{ResultJson: string(raw)}, true
}

// apply puts a save that waits for the brain into the copy, so that it can be
// found meanwhile.
func (c *brainCopy) apply(ctx context.Context, name, args string) {
	c.swapMu.RLock()
	defer c.swapMu.RUnlock()
	state := c.state()
	if !state.Full {
		return
	}
	db, err := c.openExisting(state)
	if err != nil {
		return
	}
	defer func() { _ = db.Close() }()
	if _, err := db.GraphRAGTools().Call(ctx, name, json.RawMessage(args)); err != nil {
		log.Printf("cortexdb: %s was not put in the copy: %v", name, err)
	}
}

// refreshOne reconciles a single memory or knowledge record in the local copy
// against the shared brain (updating it to the server's version, or deleting it
// locally if absent on the server).
func (c *brainCopy) refreshOne(ctx context.Context, brain rpcv1.ToolsServiceClient, kind, id string) error {
	if brain == nil || strings.TrimSpace(id) == "" {
		return nil
	}
	c.swapMu.RLock()
	defer c.swapMu.RUnlock()
	state := c.state()
	if !state.Full {
		return nil
	}
	db, err := c.openExisting(state)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = db.Close() }()
	call := makeBrainCall(ctx, brain)
	switch kind {
	case "memory", "memory_save":
		return copyMemories(ctx, call, db, []string{id})
	case "knowledge", "knowledge_save":
		return copyKnowledge(ctx, call, db, []string{id})
	}
	return nil
}

// refused stops copying. What an earlier key, or the same one before it was
// revoked or confined, had read is not left on the disk.
func (c *brainCopy) refused(err error) {
	c.swapMu.Lock()
	c.off = true
	_ = os.Remove(c.statePath())
	c.removeOldCopies("")
	c.swapMu.Unlock()
	log.Printf("cortexdb: no copy of the brain is kept on this machine, its key may not read all of it: %v", err)
}

func makeBrainCall(ctx context.Context, brain rpcv1.ToolsServiceClient) brainCall {
	return func(name string, args, out any) error {
		raw, err := json.Marshal(args)
		if err != nil {
			return err
		}
		callCtx, cancel := context.WithTimeout(ctx, remoteDialTimeout)
		defer cancel()
		resp, err := brain.CallTool(callCtx, &rpcv1.CallToolRequest{Name: name, ArgsJson: string(raw)})
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return json.Unmarshal([]byte(resp.GetResultJson()), out)
	}
}

// renew brings the copy up to the brain: whole the first time or when the
// brain no longer has the changes since, and by its change feed after that.
func (c *brainCopy) renew(ctx context.Context, brain rpcv1.ToolsServiceClient, dir string) error {
	unlock, ok := lockDir(ctx, filepath.Join(dir, "copying"))
	if !ok {
		return nil
	}
	defer unlock()
	call := makeBrainCall(ctx, brain)
	state := c.state()
	if state.Full {
		done, err := c.followFeed(ctx, call, &state)
		if err != nil || done {
			return err
		}
	}
	return c.copyAll(ctx, call)
}

type brainCall func(name string, args, out any) error

// followFeed applies the changes since the last time. It reports false when
// the brain has dropped some of them or the local copy file is missing.
func (c *brainCopy) followFeed(ctx context.Context, call brainCall, state *copyState) (bool, error) {
	if _, err := os.Stat(c.activePath(*state)); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	var db *cortexdb.DB
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()
	for {
		asked := time.Now()
		var page cortexdb.ChangesSinceResponse
		if err := call("changes_since", cortexdb.ChangesSinceRequest{After: state.Cursor, Limit: 1000, Kinds: []string{"memory", "knowledge"}}, &page); err != nil {
			return false, err
		}
		if page.Pruned || page.Head < state.Cursor {
			return false, nil
		}
		changed := map[string][]string{}
		for _, e := range page.Events {
			if !slices.Contains(changed[e.Kind], e.ID) {
				changed[e.Kind] = append(changed[e.Kind], e.ID)
			}
		}
		if len(changed) > 0 {
			if db == nil {
				var err error
				if db, err = c.openExisting(*state); err != nil {
					if errors.Is(err, os.ErrNotExist) {
						return false, nil
					}
					return false, err
				}
			}
			if err := copyMemories(ctx, call, db, changed["memory"]); err != nil {
				return false, err
			}
			if err := copyKnowledge(ctx, call, db, changed["knowledge"]); err != nil {
				return false, err
			}
		}
		state.Cursor = max(state.Cursor, page.NextCursor)
		if !page.More {
			state.AsOf = asked
		}
		if err := c.setState(*state); err != nil || !page.More {
			return true, err
		}
	}
}

// copyAll builds a new copy at a fresh unique filename beside the old one,
// closes it cleanly, atomically swaps copy.json to point at it, and then
// best-effort removes previous copy*.db* files.
func (c *brainCopy) copyAll(ctx context.Context, call brainCall) error {
	// Where the feed stands before the first page: what changes meanwhile is
	// read again from there.
	var head cortexdb.ChangesSinceResponse
	if err := call("changes_since", cortexdb.ChangesSinceRequest{After: -1, Limit: 1}, &head); err != nil {
		return err
	}
	started := time.Now()
	prefix := strings.TrimSuffix(filepath.Base(c.path), ".db")
	nextFile := fmt.Sprintf("%s-%d.db", prefix, time.Now().UnixNano())
	if nextFile == c.state().File {
		var salt [4]byte
		_, _ = rand.Read(salt[:])
		nextFile = fmt.Sprintf("%s-%d-%s.db", prefix, time.Now().UnixNano(), hex.EncodeToString(salt[:]))
	}
	nextPath := filepath.Join(filepath.Dir(c.path), nextFile)
	db, err := openCopyDB(nextPath)
	if err != nil {
		return err
	}
	swapped := false
	defer func() {
		if !swapped {
			removeDB(nextPath)
		}
	}()
	err = func() error {
		cursor := ""
		for {
			var page cortexdb.MemoryListAllResponse
			if err := call("memory_list_all", cortexdb.MemoryListAllRequest{Limit: 500, Cursor: cursor}, &page); err != nil {
				return err
			}
			for _, m := range page.Memories {
				if err := saveCopy(ctx, db, m); err != nil {
					return err
				}
			}
			if page.NextCursor == "" || page.NextCursor == cursor {
				break
			}
			cursor = page.NextCursor
		}
		// The documents are the graph's document nodes.
		rows, err := cypherQuery(ctx, func(_ context.Context, name string, args any) ([]byte, error) {
			var raw json.RawMessage
			err := call(name, args, &raw)
			return raw, err
		}, "MATCH (d:document) RETURN id(d)", nil, 100000)
		if err != nil {
			return err
		}
		var ids []string
		for _, row := range rows {
			if len(row) > 0 {
				if id, _ := row[0].(string); strings.HasPrefix(id, "doc:") {
					ids = append(ids, strings.TrimPrefix(id, "doc:"))
				}
			}
		}
		return copyKnowledge(ctx, call, db, ids)
	}()
	if cerr := db.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	c.swapMu.Lock()
	err = c.setState(copyState{Cursor: head.NextCursor, AsOf: started, Full: true, File: nextFile})
	if err == nil {
		swapped = true
		c.removeOldCopies(nextFile)
	}
	c.swapMu.Unlock()
	return err
}

func (c *brainCopy) removeOldCopies(keepBase string) {
	dir := filepath.Dir(c.path)
	prefix := strings.TrimSuffix(filepath.Base(c.path), ".db")
	stateBase := filepath.Base(c.statePath())
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || name == stateBase || !strings.Contains(name, ".db") {
			continue
		}
		if keepBase != "" && (name == keepBase || name == keepBase+"-wal" || name == keepBase+"-shm") {
			continue
		}
		_ = os.Remove(filepath.Join(dir, name))
	}
}

func removeDB(path string) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(path + suffix)
	}
}

func copyMemories(ctx context.Context, call brainCall, db *cortexdb.DB, ids []string) error {
	for part := range slices.Chunk(ids, 100) {
		var got cortexdb.MemoryGetResponse
		if err := call("memory_get", cortexdb.MemoryGetRequest{MemoryIDs: part}, &got); err != nil {
			return err
		}
		have := map[string]bool{}
		for _, m := range got.Memories {
			have[m.ID] = true
			if err := saveCopy(ctx, db, m); err != nil {
				return err
			}
		}
		for _, id := range part {
			if !have[id] { // deleted, or no longer this key's to read
				if _, err := db.DeleteMemory(ctx, cortexdb.MemoryDeleteRequest{MemoryID: id}); err != nil && !errors.Is(err, core.ErrNotFound) {
					return fmt.Errorf("delete copied memory %s: %w", id, err)
				}
			}
		}
	}
	return nil
}

func copyKnowledge(ctx context.Context, call brainCall, db *cortexdb.DB, ids []string) error {
	for part := range slices.Chunk(ids, 20) {
		var got cortexdb.KnowledgeGetResponse
		if err := call("knowledge_get", cortexdb.KnowledgeGetRequest{KnowledgeIDs: part}, &got); err != nil {
			return err
		}
		have := map[string]bool{}
		for _, k := range got.Knowledges {
			have[k.ID] = true
			if strings.TrimSpace(k.Content) == "" {
				continue
			}
			req := cortexdb.KnowledgeSaveRequest{KnowledgeID: k.ID, Title: k.Title, Content: k.Content, SourceURL: k.SourceURL,
				Author: k.Author, Collection: k.Collection, Metadata: plainMeta(k.Metadata), ReviewStatus: k.Metadata["_review_status"], ReviewedBy: k.Metadata["_reviewed_by"]}
			if until := k.Metadata["_expires_at"]; until != "" {
				req.ExpiresAt = &until
			}
			if _, err := db.SaveKnowledge(ctx, req); err != nil {
				return fmt.Errorf("copy knowledge %s: %w", k.ID, err)
			}
		}
		for _, id := range part {
			if !have[id] {
				if _, err := db.DeleteKnowledge(ctx, cortexdb.KnowledgeDeleteRequest{KnowledgeID: id}); err != nil && !errors.Is(err, core.ErrNotFound) {
					return fmt.Errorf("delete copied knowledge %s: %w", id, err)
				}
			}
		}
	}
	return nil
}

// plainMeta leaves out the keys the brain keeps for itself, which a save may
// not set.
func plainMeta[V any](meta map[string]V) map[string]V {
	out := make(map[string]V, len(meta))
	for k, v := range meta {
		if !strings.HasPrefix(k, "_") {
			out[k] = v
		}
	}
	return out
}

func saveCopy(ctx context.Context, db *cortexdb.DB, m cortexdb.MemoryRecord) error {
	req := cortexdb.MemorySaveRequest{MemoryID: m.ID, Scope: m.Scope, Namespace: m.Namespace, Role: m.Role, Content: m.Content,
		Metadata: plainMeta(m.Metadata), Importance: m.Importance, TTLSeconds: m.TTLSeconds, Grade: m.Grade, GradeWhy: m.GradeWhy, ReviewStatus: m.ReviewStatus, ReviewedBy: m.ReviewedBy}
	// The record's session is the bucket it is stored in,
	// memory:SCOPE:OWNER:NAMESPACE, and a save wants the owner.
	owner := strings.TrimPrefix(m.SessionID, "memory:"+m.Scope+":")
	owner = strings.TrimSuffix(owner, ":"+m.Namespace)
	switch m.Scope {
	case cortexdb.MemoryScopeUser:
		req.UserID = owner
	case cortexdb.MemoryScopeSession:
		req.SessionID = owner
	}
	if _, ok := req.Metadata["date"]; !ok && !m.CreatedAt.IsZero() {
		req.Metadata["date"] = m.CreatedAt.UTC().Format("2006-01-02")
	}
	if m.ExpiresAt != nil {
		left := int(time.Until(*m.ExpiresAt).Seconds())
		if left <= 0 {
			return nil
		}
		req.TTLSeconds = left
	}
	if _, err := db.SaveMemory(ctx, req); err != nil {
		return fmt.Errorf("copy memory %s: %w", m.ID, err)
	}
	return nil
}
