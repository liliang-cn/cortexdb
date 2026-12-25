package cli

// What a file held when a memory about it was saved.
//
// "The retry limit is in store.go, 5 attempts" is true until somebody edits
// store.go, and nothing in the sentence says so. A memory linked to files
// (files.go) is therefore saved with a fingerprint of each one and the commit
// that was checked out. When it comes back beside a file that no longer
// matches, the line says that the file has changed and how to see what did.
// The memory may still be right: only its reader can tell.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

const (
	fileVersionsKey = "file_versions" // metadata: path from the repository root -> fingerprint
	fileCommitKey   = "commit"        // metadata: the commit checked out then

	maxVersionedFile  = 8 << 20
	maxVersionedFiles = 40
)

// isSafeVersionPath checks that name is a local relative path without control
// characters so it cannot escape the repository root or corrupt diff hints.
func isSafeVersionPath(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return filepath.IsLocal(filepath.FromSlash(name))
}

// repoRoot is the nearest directory at or above dir that holds .git, or "".
func repoRoot(dir string) string {
	if dir == "" {
		return ""
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// fileVersion is the fingerprint of the file called name in a repository, or
// "" when there is no such file to read. Line endings do not count: the same
// commit has others on Windows.
func fileVersion(root, name string) (version string, modified time.Time) {
	if !isSafeVersionPath(name) {
		return "", time.Time{}
	}
	path := filepath.Join(root, filepath.FromSlash(name))
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxVersionedFile {
		return "", time.Time{}
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return "", time.Time{}
	}
	sum := sha256.Sum256(bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n")))
	return hex.EncodeToString(sum[:6]), info.ModTime()
}

func gitOutput(root string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...).Output()
	return strings.TrimSpace(string(out)), err
}

func hasCommit(root, commit string) bool {
	if root == "" || !isCommit(commit) {
		return false
	}
	_, err := gitOutput(root, "cat-file", "-e", commit+"^{commit}")
	return err == nil
}

// repoVersionCache memoizes repoRoot, fileVersion, and hasCommit within one
// recall or file-context lookup.
type repoVersionCache struct {
	root    string
	files   map[string]string
	commits map[string]bool
}

func newRepoVersionCache(cwd string) *repoVersionCache {
	return &repoVersionCache{
		root:    repoRoot(cwd),
		files:   map[string]string{},
		commits: map[string]bool{},
	}
}

func (c *repoVersionCache) fileVersion(name string) string {
	if c.root == "" || !isSafeVersionPath(name) {
		return ""
	}
	if v, ok := c.files[name]; ok {
		return v
	}
	v, _ := fileVersion(c.root, name)
	c.files[name] = v
	return v
}

func (c *repoVersionCache) hasCommit(commit string) bool {
	if c.root == "" || !isCommit(commit) {
		return false
	}
	if ok, seen := c.commits[commit]; seen {
		return ok
	}
	ok := hasCommit(c.root, commit)
	c.commits[commit] = ok
	return ok
}

// versionsOf is the metadata that says what the named files hold now, or nil
// when none can be read. A file changed after asOf is left out: what it held
// at that time is not known. A zero asOf means now.
func versionsOf(names []string, cwd string, asOf time.Time) map[string]any {
	root := repoRoot(cwd)
	if root == "" {
		return nil
	}
	versions := map[string]any{}
	for _, name := range names {
		if len(versions) >= maxVersionedFiles {
			break
		}
		if filepath.IsAbs(name) {
			rel, err := filepath.Rel(root, filepath.Clean(name))
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
			name = filepath.ToSlash(rel)
		} else {
			name = filepath.ToSlash(filepath.Clean(filepath.FromSlash(name)))
		}
		if !isSafeVersionPath(name) {
			continue
		}
		if _, exists := versions[name]; exists {
			continue
		}
		v, modified := fileVersion(root, name)
		if v != "" && (asOf.IsZero() || !modified.After(asOf)) {
			versions[name] = v
		}
	}
	if len(versions) == 0 {
		return nil
	}
	meta := map[string]any{fileVersionsKey: versions}
	if commit, err := gitOutput(root, "rev-parse", "HEAD"); err == nil && len(commit) >= 12 {
		meta[fileCommitKey] = commit[:12]
	}
	return meta
}

func fileEntities(entities []cortexdb.ToolEntityInput) []string {
	var names []string
	for _, e := range entities {
		if strings.EqualFold(e.Type, captureFileEntityType) && strings.TrimSpace(e.Name) != "" {
			names = append(names, strings.TrimSpace(e.Name))
		}
	}
	return names
}

// changedFiles lists the files a memory is about that hold something else now
// than when it was saved, and the commit that was checked out then. It lists
// none unless cwd is in the repository that commit belongs to: a README.md
// elsewhere is another file.
func changedFiles(meta map[string]any, cwd string) (files []string, commit string) {
	return newRepoVersionCache(cwd).changedFiles(meta)
}

func (c *repoVersionCache) changedFiles(meta map[string]any) (files []string, commit string) {
	versions, _ := meta[fileVersionsKey].(map[string]any)
	commit = metaString(meta, fileCommitKey)
	if len(versions) == 0 || !isCommit(commit) || c.root == "" {
		return nil, ""
	}
	for name, was := range versions {
		if !isSafeVersionPath(name) {
			continue
		}
		want, ok := was.(string)
		if !ok || want == "" {
			continue
		}
		if c.fileVersion(name) != want {
			files = append(files, name)
		}
	}
	if len(files) == 0 {
		return nil, ""
	}
	if !c.hasCommit(commit) {
		return nil, ""
	}
	sort.Strings(files)
	return files, commit
}

// fileChanged checks only the single named file in meta against the working
// tree, returning the memory's commit when that file has changed.
func (c *repoVersionCache) fileChanged(meta map[string]any, name string) (commit string, changed bool) {
	if c.root == "" || !isSafeVersionPath(name) {
		return "", false
	}
	versions, _ := meta[fileVersionsKey].(map[string]any)
	commit = metaString(meta, fileCommitKey)
	if len(versions) == 0 || !isCommit(commit) {
		return "", false
	}
	want, ok := versions[name].(string)
	if !ok || want == "" {
		return "", false
	}
	if c.fileVersion(name) == want {
		return "", false
	}
	if !c.hasCommit(commit) {
		return "", false
	}
	return commit, true
}

// isCommit keeps what a brain says from being read as a git option.
func isCommit(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

// changedNote is what a recalled memory's line adds when a file it is about
// has changed since, or "".
func changedNote(meta map[string]any, cwd string) string {
	return newRepoVersionCache(cwd).changedNote(meta)
}

func (c *repoVersionCache) changedNote(meta map[string]any) string {
	files, commit := c.changedFiles(meta)
	if len(files) == 0 {
		return ""
	}
	shown := files
	more := ""
	if len(shown) > 2 {
		more = fmt.Sprintf(" and %d more", len(shown)-2)
		shown = shown[:2]
	}
	return fmt.Sprintf(" (CODE CHANGED since this was saved: %s%s. Check it: git diff %s -- %s)", strings.Join(shown, ", "), more, commit, shellWords(shown))
}

func shellWords(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = n
		if strings.Trim(n, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._/-") != "" {
			quoted[i] = "'" + strings.ReplaceAll(n, "'", `'\''`) + "'"
		}
	}
	return strings.Join(quoted, " ")
}

// noteChangedFiles adds changedNote to the hits about to be shown.
func noteChangedFiles(hits []recallHit, cwd string) []recallHit {
	if len(hits) == 0 {
		return hits
	}
	cache := newRepoVersionCache(cwd)
	if cache.root == "" {
		return hits
	}
	for i := range hits {
		hits[i].Snippet += cache.changedNote(hits[i].Meta)
	}
	return hits
}

// stampFileVersions has a server that runs in the user's project add the file
// versions to the memories saved through it. A brain on another machine sees
// no files, so this is done here for it too.
func stampFileVersions(server *mcp.Server) {
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			call, ok := req.(*mcp.CallToolRequest)
			if !ok || method != "tools/call" || call.Params == nil {
				return next(ctx, method, req)
			}
			cwd := os.Getenv("CLAUDE_PROJECT_DIR")
			if cwd == "" {
				cwd, _ = os.Getwd()
			}
			var meta map[string]any
			switch call.Params.Name {
			case "memory_save":
				var in struct {
					Entities []cortexdb.ToolEntityInput `json:"entities"`
				}
				if json.Unmarshal(call.Params.Arguments, &in) == nil {
					if names := fileEntities(in.Entities); len(names) > 0 {
						meta = versionsOf(names, cwd, time.Time{})
					}
				}
			case "memory_update":
				if root := repoRoot(cwd); root != "" {
					if names, sameRepo := filesOfUpdated(ctx, next, call, root); len(names) > 0 {
						meta = versionsOf(names, root, time.Time{})
						if meta == nil && sameRepo {
							meta = map[string]any{fileVersionsKey: map[string]any{}}
						}
					}
				}
			}
			if len(meta) == 0 {
				return next(ctx, method, req)
			}
			params, forwarded := *call.Params, *call
			params.Arguments = withMetadata(params.Arguments, meta)
			forwarded.Params = &params
			return next(ctx, method, &forwarded)
		}
	})
}

// filesOfUpdated is the files of a memory whose text is being corrected: the
// new text is about what they hold now. If the memory records a commit that
// does not belong to root, stamping is skipped so another repo's hashes are
// never overwritten.
func filesOfUpdated(ctx context.Context, next mcp.MethodHandler, call *mcp.CallToolRequest, root string) (names []string, sameRepo bool) {
	var in struct {
		MemoryID string  `json:"memory_id"`
		Content  *string `json:"content"`
	}
	if json.Unmarshal(call.Params.Arguments, &in) != nil || in.Content == nil || in.MemoryID == "" {
		return nil, false
	}
	args, err := json.Marshal(map[string]any{"memory_ids": []string{in.MemoryID}})
	if err != nil {
		return nil, false
	}
	params, get := *call.Params, *call
	params.Name, params.Arguments = "memory_get", args
	get.Params = &params
	res, err := next(ctx, "tools/call", &get)
	if err != nil {
		return nil, false
	}
	result, _ := res.(*mcp.CallToolResult)
	if result == nil || result.IsError {
		return nil, false
	}
	for _, c := range result.Content {
		text, ok := c.(*mcp.TextContent)
		if !ok {
			continue
		}
		var got cortexdb.MemoryGetResponse
		if json.Unmarshal([]byte(text.Text), &got) != nil {
			continue
		}
		for _, m := range got.Memories {
			versions, _ := m.Metadata[fileVersionsKey].(map[string]any)
			if len(versions) == 0 {
				continue
			}
			if commit := metaString(m.Metadata, fileCommitKey); commit != "" {
				if !hasCommit(root, commit) {
					continue
				}
				sameRepo = true
			}
			for name := range versions {
				names = append(names, name)
			}
		}
	}
	return names, sameRepo
}

// withMetadata adds meta to the metadata in a call's arguments. What the
// caller wrote stays.
func withMetadata(args json.RawMessage, meta map[string]any) json.RawMessage {
	if len(meta) == 0 {
		return args
	}
	var all map[string]json.RawMessage
	if json.Unmarshal(args, &all) != nil || all == nil {
		return args
	}
	own := map[string]json.RawMessage{}
	if raw, ok := all["metadata"]; ok && json.Unmarshal(raw, &own) != nil {
		return args
	}
	if own == nil {
		own = map[string]json.RawMessage{}
	}
	for k, v := range meta {
		if _, taken := own[k]; taken {
			continue
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return args
		}
		own[k] = raw
	}
	var err error
	if all["metadata"], err = json.Marshal(own); err != nil {
		return args
	}
	out, err := json.Marshal(all)
	if err != nil {
		return args
	}
	return out
}
