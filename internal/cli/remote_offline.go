package cli

// A shared brain that cannot be reached.
//
// The brain is on another machine, and a laptop is not always on its network.
// What an agent does then:
//
//   - its MCP server still starts, with the tools the brain listed last time;
//   - memory_save and knowledge_save are kept in files on this machine (the
//     outbox) and sent, in order, once the brain answers again. Both name
//     their record, so sending one twice is the same as sending it once;
//   - any other write says that it was not made. A change to a record, or its
//     deletion, is about what the record is now, which cannot be seen;
//   - reads say that the brain is away, or answer from the copy on this
//     machine when the user keeps one (remote_replica.go).
//
// All of it is in brainLink, a client of the brain's tools that everything
// here that talks to a shared brain uses: the MCP server, the hooks, the
// capture and the command line.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	rpcv1 "github.com/liliang-cn/cortexdb/v2/pkg/rpc/v1"
)

// brainLink is the shared brain's tools, with what this machine can do while
// they are out of reach.
type brainLink struct {
	rpcv1.ToolsServiceClient
	addr string
	dir  string // this brain's folder on this machine
	copy *brainCopy

	mu      sync.Mutex
	mutates map[string]bool
	stale   *rpcv1.ListToolsResponse // the kept list that was served in place of the brain's
}

// linkBrain wraps the tools of the brain at addr. The folder goes by the token
// too: two keys of one brain see and write different things.
func linkBrain(client rpcv1.ToolsServiceClient, addr, token string) *brainLink {
	sum := sha256.Sum256([]byte(addr + "\x00" + token))
	home, err := os.UserHomeDir()
	if err != nil {
		home = filepath.Join(os.TempDir(), fmt.Sprintf("cortexdb-%d", os.Getuid()))
	}
	l := &brainLink{ToolsServiceClient: client, addr: addr, dir: filepath.Join(home, ".cortexdb", "remote", hex.EncodeToString(sum[:8]))}
	if copyWanted() {
		l.copy = &brainCopy{path: filepath.Join(l.dir, "copy.db")}
	}
	return l
}

type remoteBrainMeta struct {
	Addr string `json:"addr"`
}

func (l *brainLink) recordMeta() {
	if l.addr == "" {
		return
	}
	path := filepath.Join(l.dir, "brain.json")
	if raw, err := os.ReadFile(path); err == nil {
		var m remoteBrainMeta
		if json.Unmarshal(raw, &m) == nil && m.Addr == l.addr {
			return
		}
	}
	if raw, err := json.Marshal(remoteBrainMeta{Addr: l.addr}); err == nil {
		_ = writePrivate(path, raw)
	}
}

// errOutboxBusy reports that another process holds the outbox lock, so waiting
// saves were not drained by this call.
var errOutboxBusy = errors.New("another process is sending the outbox")

// away reports an error that says the brain did not get the call, or did not
// answer it in time.
func away(err error) bool {
	if err == nil {
		return false
	}
	code := status.Code(err)
	return code == codes.Unavailable || code == codes.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded)
}

// ListTools is the brain's catalogue, or the last one it gave.
func (l *brainLink) ListTools(ctx context.Context, in *rpcv1.ListToolsRequest, opts ...grpc.CallOption) (*rpcv1.ListToolsResponse, error) {
	list, err := l.ToolsServiceClient.ListTools(ctx, in, opts...)
	if err == nil {
		if len(list.GetTools()) > 0 {
			l.learn(list)
			if raw, err := protojson.Marshal(list); err == nil {
				if old, _ := os.ReadFile(l.catalogue()); string(old) != string(raw) {
					_ = writePrivate(l.catalogue(), raw)
				}
				l.recordMeta()
			}
		}
		return list, nil
	}
	if !away(err) {
		return nil, err
	}
	log.Printf("cortexdb: %s: %v", l.awayNote(), status.Convert(err).Message())
	kept := l.lastCatalogue()
	l.learn(kept)
	l.mu.Lock()
	l.stale = kept
	l.mu.Unlock()
	return kept, nil
}

func (l *brainLink) catalogue() string { return filepath.Join(l.dir, "tools.json") }

// lastCatalogue is the list the brain gave last, or for a brain never reached
// the tools this version of CortexDB has.
func (l *brainLink) lastCatalogue() *rpcv1.ListToolsResponse {
	list := &rpcv1.ListToolsResponse{}
	if raw, err := os.ReadFile(l.catalogue()); err == nil && protojson.Unmarshal(raw, list) == nil && len(list.GetTools()) > 0 {
		return list
	}
	list = &rpcv1.ListToolsResponse{}
	for _, d := range (&cortexdb.GraphRAGToolbox{}).Definitions() {
		schema, err := json.Marshal(d.InputSchema)
		if err != nil {
			continue
		}
		mutates := d.Mutates
		list.Tools = append(list.Tools, &rpcv1.ToolDefinition{Name: d.Name, Description: d.Description, InputSchemaJson: string(schema),
			Mutates: &mutates, Idempotent: d.Idempotent, Destructive: d.Destructive})
	}
	return list
}

func (l *brainLink) learn(list *rpcv1.ListToolsResponse) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mutates = make(map[string]bool, len(list.GetTools()))
	for _, d := range list.GetTools() {
		l.mutates[d.GetName()] = d.Mutates == nil || d.GetMutates()
	}
}

func (l *brainLink) readOnly(name string) bool {
	l.mu.Lock()
	known := l.mutates != nil
	l.mu.Unlock()
	if !known {
		l.learn(l.lastCatalogue())
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	mutates, listed := l.mutates[name]
	return listed && !mutates
}

func (l *brainLink) awayNote() string { return "the shared brain at " + l.addr + " cannot be reached" }

// CallTool runs a tool on the brain. A write goes after what is waiting in the
// outbox: a later save must not be overwritten by an earlier one.
func (l *brainLink) CallTool(ctx context.Context, in *rpcv1.CallToolRequest, opts ...grpc.CallOption) (*rpcv1.CallToolResponse, error) {
	name := in.GetName()
	if !l.readOnly(name) && waiting(l.outbox()) > 0 {
		if _, _, err := l.sendWaiting(ctx); err != nil {
			if away(err) {
				return l.withoutBrain(ctx, name, in.GetArgsJson(), err)
			}
			if id := idOf(name, in.GetArgsJson()); id != "" {
				return l.spool(ctx, name, in.GetArgsJson(), id, "older saves are still waiting to be sent to "+l.addr, err)
			}
			return nil, err
		}
	}
	resp, err := l.ToolsServiceClient.CallTool(ctx, in, opts...)
	if away(err) {
		return l.withoutBrain(ctx, name, in.GetArgsJson(), err)
	}
	return resp, err
}

func (l *brainLink) spool(ctx context.Context, name, args, id, why string, cause error) (*rpcv1.CallToolResponse, error) {
	reason := status.Convert(cause).Message()
	if err := l.keep(name, args); err != nil {
		return nil, status.Errorf(codes.Unavailable, "%s (%s), and the save could not be kept on this machine either: %v", why, reason, err)
	}
	if l.copy != nil {
		l.copy.apply(context.WithoutCancel(ctx), name, args)
	}
	return kept(name, id, why), nil
}

// withoutBrain does what can be done of a call while the brain is away.
func (l *brainLink) withoutBrain(ctx context.Context, name, args string, cause error) (*rpcv1.CallToolResponse, error) {
	reason := status.Convert(cause).Message()
	if id := idOf(name, args); id != "" {
		return l.spool(ctx, name, args, id, l.awayNote(), cause)
	}
	if !l.readOnly(name) {
		return nil, status.Errorf(codes.Unavailable, "%s, so this was NOT done (%s). Only memory_save and knowledge_save are kept and sent later", l.awayNote(), reason)
	}
	if l.copy != nil {
		// The caller's deadline may be what ended the call to the brain.
		own, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if resp, ok := l.copy.answer(own, name, args, l.awayNote()); ok {
			return resp, nil
		}
	}
	return nil, status.Errorf(codes.Unavailable, "%s: %s", l.awayNote(), reason)
}

// idOf is the id of the record a save names, or "" for a call that cannot be
// kept: another tool, or a save the brain would refuse for lacking an id or a
// text.
func idOf(name, args string) string {
	var in struct {
		MemoryID    string `json:"memory_id"`
		KnowledgeID string `json:"knowledge_id"`
		Content     string `json:"content"`
	}
	if json.Unmarshal([]byte(args), &in) != nil || strings.TrimSpace(in.Content) == "" {
		return ""
	}
	switch name {
	case "memory_save":
		return strings.TrimSpace(in.MemoryID)
	case "knowledge_save":
		return strings.TrimSpace(in.KnowledgeID)
	}
	return ""
}

func kept(name, id, why string) *rpcv1.CallToolResponse {
	out := map[string]any{"queued": true, "note": why + ". This save is kept on this machine and is sent when the brain answers again; it is not in the shared brain yet."}
	if name == "memory_save" {
		out["memory"] = map[string]any{"id": id}
	} else {
		out["knowledge"] = map[string]any{"id": id}
	}
	raw, _ := json.Marshal(out)
	return &rpcv1.CallToolResponse{ResultJson: string(raw)}
}

// waitingSave is one file of the outbox.
type waitingSave struct {
	Tool    string          `json:"tool"`
	Args    json.RawMessage `json:"args"`
	KeptAt  time.Time       `json:"kept_at"`
	Over    bool            `json:"over,omitempty"`    // send it whatever was written meanwhile
	Refused string          `json:"refused,omitempty"` // why the brain would not have it
}

func readSave(path string) (waitingSave, error) {
	var s waitingSave
	raw, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(raw, &s)
	}
	return s, err
}

func (l *brainLink) outbox() string  { return filepath.Join(l.dir, "outbox") }
func (l *brainLink) refused() string { return filepath.Join(l.dir, "refused") }

func (l *brainLink) keep(name, args string) error {
	if name == "memory_save" {
		// The brain stamps when it gets the save; the memory is from now.
		args = string(withMetadata(json.RawMessage(args), map[string]any{"date": time.Now().Format("2006-01-02")}))
	}
	raw, err := json.Marshal(waitingSave{Tool: name, Args: json.RawMessage(args), KeptAt: time.Now().UTC()})
	if err != nil {
		return err
	}
	var salt [4]byte
	_, _ = rand.Read(salt[:])
	l.recordMeta()
	return writePrivate(filepath.Join(l.outbox(), fmt.Sprintf("%020d-%s.json", time.Now().UnixNano(), hex.EncodeToString(salt[:]))), raw)
}

// writePrivate writes a file whole or not at all, for this user only.
func writePrivate(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, err = f.Write(body)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// saves lists a folder of kept saves, oldest first.
func saves(dir string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	sort.Strings(files)
	return files
}

func waiting(dir string) int { return len(saves(dir)) }

// sendWaiting sends the outbox to the brain, oldest first. It stops at the
// first save that could not be delivered; one the brain refuses is moved
// aside with the reason, so that it does not hold up the rest.
func (l *brainLink) sendWaiting(ctx context.Context) (sent, refused int, err error) {
	unlock, ok := lockDir(ctx, l.outbox())
	if !ok {
		if ctx.Err() != nil {
			return 0, 0, ctx.Err()
		}
		return 0, 0, errOutboxBusy
	}
	defer unlock()
	files := saves(l.outbox())
	if len(files) == 0 {
		return 0, 0, nil
	}
	oldest := time.Now()
	for _, path := range files {
		if s, err := readSave(path); err == nil && s.KeptAt.Before(oldest) {
			oldest = s.KeptAt
		}
	}
	changed, err := l.changedSince(ctx, oldest)
	if err != nil {
		return 0, 0, err
	}
	for i, path := range files {
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return sent, refused, err
		}
		var save waitingSave
		parsed := true
		if err := json.Unmarshal(raw, &save); err != nil {
			parsed = false
			save = waitingSave{Refused: "the file cannot be read: " + err.Error()}
		} else if strings.TrimSpace(save.Tool) == "" {
			save.Refused = "the outbox entry has no tool name"
		} else {
			err = l.send(ctx, save, changed)
			if err != nil && !refuses(err) {
				return sent, refused, err
			}
			if err != nil {
				save.Refused = status.Convert(err).Message()
			}
		}
		if save.Refused == "" {
			sent++
			// A later save of the same record goes over this one, also when
			// this run is cut off and the next one finds it changed.
			for _, later := range files[i+1:] {
				if s, err := readSave(later); err == nil && !s.Over && s.Tool == save.Tool && idOf(s.Tool, string(s.Args)) == idOf(save.Tool, string(save.Args)) {
					s.Over = true
					if raw, err := json.Marshal(s); err == nil {
						_ = writePrivate(later, raw)
					}
				}
			}
		} else {
			refused++
			log.Printf("cortexdb: a save kept while the brain was away was not taken: %s (see `cortexdb outbox list`)", save.Refused)
			if parsed {
				if raw, err = json.Marshal(save); err != nil {
					return sent, refused, err
				}
			}
			if err := writePrivate(filepath.Join(l.refused(), filepath.Base(path)), raw); err != nil {
				return sent, refused, err
			}
		}
		if err := os.Remove(path); err != nil {
			return sent, refused, err
		}
		if save.Refused != "" && l.copy != nil && !l.copy.off {
			if id := idOf(save.Tool, string(save.Args)); id != "" {
				if rerr := l.copy.refreshOne(ctx, l.ToolsServiceClient, save.Tool, id); rerr != nil {
					log.Printf("cortexdb: could not refresh %s %s in the copy: %v", save.Tool, id, rerr)
				}
			}
		}
	}
	return sent, refused, nil
}

// refuses reports a permanent client error about this save alone. Transient
// server, network, or authentication errors return false so the outbox stops
// and retries later.
func refuses(err error) bool {
	if err == nil {
		return false
	}
	switch status.Code(err) {
	case codes.InvalidArgument, codes.FailedPrecondition, codes.PermissionDenied, codes.NotFound, codes.OutOfRange, codes.AlreadyExists:
		return true
	}
	return false
}

func (l *brainLink) send(ctx context.Context, save waitingSave, changed map[string]time.Time) error {
	id := idOf(save.Tool, string(save.Args))
	if at := changed[save.Tool+" "+id]; at.After(save.KeptAt) && !save.Over {
		same, err := l.holds(ctx, save, id)
		if err != nil {
			return err
		}
		if !same {
			return status.Errorf(codes.FailedPrecondition, "%s was changed or deleted on the brain at %s, after this save was made", id, at.Format(time.RFC3339))
		}
	}
	_, err := l.ToolsServiceClient.CallTool(ctx, &rpcv1.CallToolRequest{Name: save.Tool, ArgsJson: string(save.Args)})
	return err
}

// holds reports whether the brain's record already has this save's text: the
// save arrived and only the answer to it was lost. Transient errors are
// returned so callers retry instead of refusing on a false conflict.
func (l *brainLink) holds(ctx context.Context, save waitingSave, id string) (bool, error) {
	get, args := "memory_get", map[string]string{"memory_id": id}
	if save.Tool == "knowledge_save" {
		get, args = "knowledge_get", map[string]string{"knowledge_id": id}
	}
	raw, _ := json.Marshal(args)
	resp, err := l.ToolsServiceClient.CallTool(ctx, &rpcv1.CallToolRequest{Name: get, ArgsJson: string(raw)})
	if err != nil {
		switch status.Code(err) {
		case codes.NotFound, codes.PermissionDenied:
			return false, nil
		}
		return false, err
	}
	var there struct {
		Memory    cortexdb.MemoryRecord    `json:"memory"`
		Knowledge cortexdb.KnowledgeRecord `json:"knowledge"`
	}
	var mine struct {
		Content string `json:"content"`
	}
	if json.Unmarshal([]byte(resp.GetResultJson()), &there) != nil || json.Unmarshal(save.Args, &mine) != nil {
		return false, nil
	}
	return strings.TrimSpace(there.Memory.Content+there.Knowledge.Content) == strings.TrimSpace(mine.Content), nil
}

// changedSince is when each memory and document last changed on the brain,
// for the changes after since. A brain that does not say (an older one, or a
// key that may not read its change feed) gives none, and the saves are sent
// as they are.
func (l *brainLink) changedSince(ctx context.Context, since time.Time) (map[string]time.Time, error) {
	changed := map[string]time.Time{}
	tools := map[string]string{"memory": "memory_save", "knowledge": "knowledge_save"}
	before := int64(-1)
	for {
		raw, err := json.Marshal(cortexdb.ChangesSinceRequest{Before: before, Limit: 1000, Kinds: []string{"memory", "knowledge"}})
		if err != nil {
			return nil, err
		}
		resp, err := l.ToolsServiceClient.CallTool(ctx, &rpcv1.CallToolRequest{Name: "changes_since", ArgsJson: string(raw)})
		if err != nil {
			switch status.Code(err) {
			case codes.NotFound, codes.Unimplemented, codes.PermissionDenied:
				return nil, nil
			}
			return nil, err
		}
		var page cortexdb.ChangesSinceResponse
		if err := json.Unmarshal([]byte(resp.GetResultJson()), &page); err != nil {
			return nil, nil
		}
		for _, e := range page.Events {
			if e.At.Before(since) {
				return changed, nil
			}
			if key := tools[e.Kind] + " " + e.ID; changed[key].Before(e.At) {
				changed[key] = e.At
			}
		}
		if len(page.Events) == 0 || !page.More {
			return changed, nil
		}
		before = page.NextCursor
	}
}

// lockAge is when a lock is taken to be left by a process that died. A holder
// renews it far more often.
const lockAge = time.Minute

func removeLockIfToken(path, token string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if string(raw) != token {
		return nil
	}
	return os.Remove(path)
}

func breakStaleLock(path string, age time.Duration) bool {
	info, err := os.Stat(path)
	if err != nil || time.Since(info.ModTime()) <= age {
		return false
	}
	staleTok, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	info2, err := os.Stat(path)
	if err != nil || !os.SameFile(info, info2) || time.Since(info2.ModTime()) <= age {
		return false
	}
	curTok, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(curTok, staleTok) {
		return false
	}
	return os.Remove(path) == nil
}

// lockDir makes this process the only one to send or copy in dir. It waits a
// little for another to finish.
func lockDir(ctx context.Context, dir string) (unlock func(), ok bool) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false
	}
	var salt [16]byte
	_, _ = rand.Read(salt[:])
	token := fmt.Sprintf("%d-%s", os.Getpid(), hex.EncodeToString(salt[:]))
	path := filepath.Join(dir, "lock")
	for try := 0; ; try++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, werr := f.WriteString(token)
			cerr := f.Close()
			if werr != nil || cerr != nil {
				_ = removeLockIfToken(path, token)
				return nil, false
			}
			break
		}
		if try >= 20 || ctx.Err() != nil {
			return nil, false
		}
		if breakStaleLock(path, lockAge) {
			continue
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(100 * time.Millisecond):
		}
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(lockAge / 4)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case now := <-tick.C:
				if raw, err := os.ReadFile(path); err == nil && string(raw) == token {
					_ = os.Chtimes(path, now, now)
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			<-stopped
			_ = removeLockIfToken(path, token)
		})
	}, true
}

// linkInterval is how often a running MCP server looks whether the brain is
// back, or what is new on it.
const linkInterval = 30 * time.Second

// follow keeps a running MCP server in step with the brain until ctx ends: it
// sends what is waiting, renews the copy, and once the brain answers takes
// over its list of tools.
func (l *brainLink) follow(ctx context.Context, server *mcp.Server) {
	tick := time.NewTicker(linkInterval)
	defer tick.Stop()
	for {
		l.catchUp(ctx, server)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (l *brainLink) catchUp(ctx context.Context, server *mcp.Server) {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if waiting(l.outbox()) > 0 {
		sent, _, err := l.sendWaiting(callCtx)
		if sent > 0 {
			log.Printf("cortexdb: sent %d saves kept while the brain was away", sent)
		}
		if err != nil {
			return
		}
	}
	l.mu.Lock()
	stale := l.stale
	l.mu.Unlock()
	if stale != nil {
		// The list came from this machine: ask for the brain's own.
		askCtx, stop := context.WithTimeout(ctx, remoteDialTimeout)
		now, err := l.ToolsServiceClient.ListTools(askCtx, &rpcv1.ListToolsRequest{})
		stop()
		if err != nil || len(now.GetTools()) == 0 {
			return
		}
		l.relist(server, stale, now)
		l.mu.Lock()
		l.stale = nil
		l.mu.Unlock()
	}
	if l.copy != nil && !l.copy.off {
		err := l.copy.renew(callCtx, l.ToolsServiceClient, l.dir)
		switch code := status.Code(err); {
		case code == codes.PermissionDenied || code == codes.Unauthenticated:
			l.copy.refused(err)
		case err != nil && !away(err) && ctx.Err() == nil:
			log.Printf("cortexdb: the copy of the brain was not renewed: %v", err)
		}
	}
}

func (l *brainLink) relist(server *mcp.Server, was, now *rpcv1.ListToolsResponse) {
	l.learn(now)
	if raw, err := protojson.Marshal(now); err == nil {
		_ = writePrivate(l.catalogue(), raw)
	}
	before, still := map[string]string{}, map[string]bool{}
	for _, d := range was.GetTools() {
		before[d.GetName()] = d.String()
	}
	for _, d := range now.GetTools() {
		still[d.GetName()] = true
		if before[d.GetName()] != d.String() {
			addRemoteTool(server, l, d)
		}
	}
	var gone []string
	for name := range before {
		if !still[name] {
			gone = append(gone, name)
		}
	}
	server.RemoveTools(gone...)
	// Handled on this machine whatever the brain lists.
	addLocalTools(server, l, l.addr)
}

// otherTokenOutboxes finds sibling remote dirs recorded for the same brain addr
// that still have waiting or refused saves (for instance after token rotation).
func otherTokenOutboxes(currentDir, addr string) (count int, dirs []string) {
	parent := filepath.Dir(currentDir)
	curBase := filepath.Base(currentDir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return 0, nil
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == curBase {
			continue
		}
		dir := filepath.Join(parent, e.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "brain.json"))
		if err != nil {
			continue
		}
		var m remoteBrainMeta
		if json.Unmarshal(raw, &m) != nil || m.Addr != addr {
			continue
		}
		n := waiting(filepath.Join(dir, "outbox")) + waiting(filepath.Join(dir, "refused"))
		if n > 0 {
			count += n
			dirs = append(dirs, dir)
		}
	}
	return count, dirs
}

// runOutboxList and runOutboxSend are `cortexdb outbox`.
func runOutboxList(inv *invocation, _ []string) int {
	addr, token, ok := remoteConfigured()
	if !ok {
		fmt.Fprintln(inv.stdout, "This machine uses a local brain; nothing waits to be sent.")
		return exitOK
	}
	l := linkBrain(nil, addr, token)
	type row struct {
		Tool    string    `json:"tool"`
		ID      string    `json:"id"`
		KeptAt  time.Time `json:"kept_at"`
		Refused string    `json:"refused,omitempty"`
		File    string    `json:"file"`
	}
	rows := []row{}
	for _, dir := range []string{l.outbox(), l.refused()} {
		for _, path := range saves(dir) {
			s, err := readSave(path)
			if err != nil {
				rows = append(rows, row{Refused: "the file cannot be read", File: path})
				continue
			}
			rows = append(rows, row{s.Tool, idOf(s.Tool, string(s.Args)), s.KeptAt, s.Refused, path})
		}
	}
	otherCount, otherDirs := otherTokenOutboxes(l.dir, addr)
	if inv.json() {
		payload := map[string]any{"brain": addr, "saves": rows}
		if otherCount > 0 {
			payload["other_token_saves"] = otherCount
			payload["other_token_dirs"] = otherDirs
		}
		return inv.printJSON(payload)
	}
	if len(rows) == 0 && otherCount == 0 {
		fmt.Fprintf(inv.stdout, "Nothing waits to be sent to %s.\n", addr)
		return exitOK
	}
	for _, r := range rows {
		state := "waiting"
		if r.Refused != "" {
			state = "refused: " + r.Refused
		}
		fmt.Fprintf(inv.stdout, "%s  %s %s  %s\n  %s\n", r.KeptAt.Local().Format("2006-01-02 15:04"), r.Tool, r.ID, state, r.File)
	}
	if otherCount > 0 {
		fmt.Fprintf(inv.stdout, "Note: %d save(s) for %s exist under a different token in %s.\n", otherCount, addr, strings.Join(otherDirs, ", "))
	}
	return exitOK
}

func (l *brainLink) requeueRefused(ctx context.Context, inv *invocation) error {
	unlock, ok := lockDir(ctx, l.outbox())
	if !ok {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errOutboxBusy
	}
	defer unlock()
	for _, path := range saves(l.refused()) {
		s, err := readSave(path)
		if err != nil {
			inv.note("%s cannot be read and stays where it is", path)
			continue
		}
		if strings.TrimSpace(s.Tool) == "" {
			inv.note("%s has no tool name and stays where it is", path)
			continue
		}
		s.Refused, s.Over = "", true
		raw, err := json.Marshal(s)
		if err == nil {
			err = writePrivate(filepath.Join(l.outbox(), filepath.Base(path)), raw)
		}
		if err == nil {
			err = os.Remove(path)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func runOutboxSend(inv *invocation, args []string) int {
	addr, token, ok := remoteConfigured()
	if !ok {
		return inv.fail(errors.New("CORTEXDB_REMOTE names no shared brain"))
	}
	conn, err := dialCortexDB(addr, token)
	if err != nil {
		return inv.fail(err)
	}
	defer func() { _ = conn.Close() }()
	l := linkBrain(rpcv1.NewToolsServiceClient(conn), addr, token)
	ctx, stop := interruptible()
	defer stop()
	if slices.Contains(args, "--refused") {
		if err := l.requeueRefused(ctx, inv); err != nil {
			return inv.fail(err)
		}
	}
	sent, refused, err := l.sendWaiting(ctx)
	fmt.Fprintf(inv.stdout, "Sent %d, refused %d, still waiting %d.\n", sent, refused, waiting(l.outbox()))
	if err != nil {
		return inv.fail(err)
	}
	return exitOK
}
