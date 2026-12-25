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

	maxVersionedFile = 8 << 20
)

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
	if !filepath.IsLocal(filepath.FromSlash(name)) {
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
		if filepath.IsAbs(name) {
			name = repoRelative(name, root)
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
	versions, _ := meta[fileVersionsKey].(map[string]any)
	commit = metaString(meta, fileCommitKey)
	if len(versions) == 0 || !isCommit(commit) {
		return nil, ""
	}
	root := repoRoot(cwd)
	if root == "" {
		return nil, ""
	}
	for name, was := range versions {
		if now, _ := fileVersion(root, name); now != was {
			files = append(files, name)
		}
	}
	if len(files) == 0 {
		return nil, ""
	}
	if _, err := gitOutput(root, "cat-file", "-e", commit+"^{commit}"); err != nil {
		return nil, ""
	}
	sort.Strings(files)
	return files, commit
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
	files, commit := changedFiles(meta, cwd)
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
	for i := range hits {
		hits[i].Snippet += changedNote(hits[i].Meta, cwd)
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
			var names []string
			switch call.Params.Name {
			case "memory_save":
				var in struct {
					Entities []cortexdb.ToolEntityInput `json:"entities"`
				}
				if json.Unmarshal(call.Params.Arguments, &in) == nil {
					names = fileEntities(in.Entities)
				}
			case "memory_update":
				names = filesOfUpdated(ctx, next, call)
			}
			if len(names) == 0 {
				return next(ctx, method, req)
			}
			cwd := os.Getenv("CLAUDE_PROJECT_DIR")
			if cwd == "" {
				cwd, _ = os.Getwd()
			}
			params, forwarded := *call.Params, *call
			params.Arguments = withMetadata(params.Arguments, versionsOf(names, cwd, time.Time{}))
			forwarded.Params = &params
			return next(ctx, method, &forwarded)
		}
	})
}

// filesOfUpdated is the files of a memory whose text is being corrected: the
// new text is about what they hold now.
func filesOfUpdated(ctx context.Context, next mcp.MethodHandler, call *mcp.CallToolRequest) []string {
	var in struct {
		MemoryID string  `json:"memory_id"`
		Content  *string `json:"content"`
	}
	if json.Unmarshal(call.Params.Arguments, &in) != nil || in.Content == nil || in.MemoryID == "" {
		return nil
	}
	args, err := json.Marshal(map[string]any{"memory_ids": []string{in.MemoryID}})
	if err != nil {
		return nil
	}
	params, get := *call.Params, *call
	params.Name, params.Arguments = "memory_get", args
	get.Params = &params
	res, err := next(ctx, "tools/call", &get)
	if err != nil {
		return nil
	}
	result, _ := res.(*mcp.CallToolResult)
	if result == nil || result.IsError {
		return nil
	}
	var names []string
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
			for name := range versions {
				names = append(names, name)
			}
		}
	}
	return names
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
