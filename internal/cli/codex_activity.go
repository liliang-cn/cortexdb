package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/liliang-cn/cortexdb/v2/pkg/rpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func codexHost() bool {
	if host := os.Getenv("CORTEXDB_HOOK_HOST"); host != "" {
		return host == "codex"
	}
	return os.Getenv("PLUGIN_ROOT") != ""
}

func codexFeedback() bool {
	return codexHost() && os.Getenv("CORTEXDB_CODEX_FEEDBACK") != "0"
}

// Keep IDs only. The current key must still be able to read a record to see
// its contents, and deleting it leaves no second copy of the text here.
type codexEvent struct {
	Thread    string    `json:"thread,omitempty"`
	At        time.Time `json:"at"`
	Kind      string    `json:"kind"`
	Message   string    `json:"message"`
	Memories  []string  `json:"memory_ids,omitempty"`
	Knowledge []string  `json:"knowledge_ids,omitempty"`
}

func activityDir() string {
	root, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	key := "local:" + localDBPath()
	if addr := strings.TrimSpace(os.Getenv("CORTEXDB_REMOTE")); addr != "" {
		key = "remote:" + addr + "\x00" + os.Getenv("CORTEXDB_GRPC_TOKEN")
	}
	return filepath.Join(root, "cortexdb", "codex-activity", fmt.Sprintf("%x", sha256.Sum256([]byte(key))))
}

// Atomic files let concurrent hooks publish independently. Keep the last 30
// events of each kind so frequent recalls don't evict every save.
func recordCodexEvent(a codexEvent) {
	if !codexFeedback() {
		return
	}
	dir := activityDir()
	if dir == "" || os.MkdirAll(dir, 0700) != nil {
		return
	}
	a.At = time.Now().UTC()
	f, err := os.CreateTemp(dir, ".event-")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(a)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return
	}
	name := fmt.Sprintf("%019d-%s-%s.json", a.At.UnixNano(), a.Kind, filepath.Base(f.Name()))
	if os.Rename(f.Name(), filepath.Join(dir, name)) != nil {
		return
	}
	files := activityFiles(dir, a.Kind)
	for len(files) > 30 {
		_ = os.Remove(files[0])
		files = files[1:]
	}
}

func activityFiles(dir, kind string) []string {
	entries, _ := os.ReadDir(dir)
	var files []string
	for _, e := range entries {
		if strings.Contains(e.Name(), "-"+kind+"-") && strings.HasSuffix(e.Name(), ".json") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	return files
}

func reportCapture(a codexEvent, facts, prefs, other, retired, queued int) {
	a.Message = fmt.Sprintf("📝 CortexDB · 提取 %d 条事实 · %d 条偏好", facts, prefs)
	if other > 0 {
		a.Message += fmt.Sprintf(" · 其他 %d 条", other)
	}
	a.Message += fmt.Sprintf(" · 保存 %d 条记忆 · 替换 %d 条旧记忆", len(a.Memories), retired)
	if queued > 0 {
		a.Message += fmt.Sprintf(" · %d 条待同步", queued)
	}
	recordCodexEvent(a)
}

// SessionEnd runs detached. Claim each completed report once at SessionStart.
func pendingCapture() string {
	if !codexFeedback() {
		return ""
	}
	dir := activityDir()
	if dir == "" {
		return ""
	}
	files := activityFiles(dir, "capture")
	var lines []string
	for _, file := range files {
		if strings.HasSuffix(file, ".shown.json") {
			continue
		}
		raw, err := os.ReadFile(file)
		var a codexEvent
		if err == nil && json.Unmarshal(raw, &a) == nil && os.Rename(file, strings.TrimSuffix(file, ".json")+".shown.json") == nil {
			lines = append(lines, a.Message)
		}
	}
	return strings.Join(lines, "\n")
}

type saveResult struct {
	Queued    bool                         `json:"queued"`
	Memory    struct{ ID, Content string } `json:"memory"`
	Knowledge struct{ ID, Title string }   `json:"knowledge"`
}

func savedHook(r io.Reader, w io.Writer) {
	if !codexFeedback() {
		return
	}
	var in struct {
		Thread string `json:"session_id"`
		Tool   string `json:"tool_name"`
		Result struct {
			saveResult
			IsError    bool                    `json:"isError"`
			Structured *saveResult             `json:"structuredContent"`
			Content    []struct{ Text string } `json:"content"`
		} `json:"tool_response"`
	}
	if json.NewDecoder(r).Decode(&in) != nil || in.Result.IsError {
		return
	}
	result := in.Result.saveResult
	if in.Result.Structured != nil {
		result = *in.Result.Structured
	} else if len(in.Result.Content) > 0 {
		if json.Unmarshal([]byte(in.Result.Content[0].Text), &result) != nil {
			return
		}
	}
	a := codexEvent{Kind: "save", Thread: in.Thread}
	id, preview, verb := result.Memory.ID, result.Memory.Content, "已记住"
	switch in.Tool {
	case "mcp__cortexdb__memory_save", "mcp__cortexdb__memory_update":
		if strings.HasSuffix(in.Tool, "_update") {
			verb = "已更新"
		}
		a.Memories = []string{id}
	case "mcp__cortexdb__knowledge_save":
		id, preview, verb = result.Knowledge.ID, result.Knowledge.Title, "已保存知识"
		a.Knowledge = []string{id}
	default:
		return
	}
	if id == "" {
		return
	}
	if result.Queued {
		_ = json.NewEncoder(w).Encode(map[string]string{"systemMessage": "💾 CortexDB · 已在本机排队，等待同步到共享大脑"})
		return
	}
	a.Message = "💾 CortexDB · " + verb
	recordCodexEvent(a)
	preview = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, scrubForCapture(preview))
	if preview = strings.Join(strings.Fields(preview), " "); preview != "" {
		a.Message += "「" + clip(preview, 60) + "」"
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"systemMessage": a.Message})
}

type activityQuery struct {
	Kind  string `json:"kind,omitempty" jsonschema:"recall, save, capture or omit for all"`
	Limit int    `json:"limit,omitempty"`
}
type activityResult struct {
	Mode     string       `json:"mode"`
	Endpoint string       `json:"endpoint,omitempty"`
	Events   []codexEvent `json:"events"`
}

func readActivity(q activityQuery) (activityResult, error) {
	out := activityResult{Mode: "local", Events: []codexEvent{}}
	if addr := strings.TrimSpace(os.Getenv("CORTEXDB_REMOTE")); addr != "" {
		out.Mode = "remote"
		if target, _, err := rpc.Endpoint(addr); err == nil && !strings.ContainsAny(target, "@?#/") {
			out.Endpoint = target
		}
	}
	if q.Kind != "" && q.Kind != "recall" && q.Kind != "save" && q.Kind != "capture" {
		return out, fmt.Errorf("unknown activity kind %q", q.Kind)
	}
	if q.Limit <= 0 {
		q.Limit = 10
	}
	dir := activityDir()
	if dir == "" {
		return out, nil
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	for i := len(entries) - 1; i >= 0 && len(out.Events) < min(q.Limit, 30); i-- {
		name := entries[i].Name()
		if !strings.HasSuffix(name, ".json") || (q.Kind != "" && !strings.Contains(name, "-"+q.Kind+"-")) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		var a codexEvent
		if err == nil && json.Unmarshal(raw, &a) == nil && (q.Kind == "" || a.Kind == q.Kind) {
			out.Events = append(out.Events, a)
		}
	}
	return out, nil
}

func addCodexActivityTool(server *mcp.Server) {
	if !codexHost() {
		return
	}
	addCodexFooter(server)
	mcp.AddTool(server, &mcp.Tool{
		Title:       "CortexDB",
		Meta:        mcp.Meta{"openai/ui": map[string]any{"entrypoints": []any{map[string]string{"type": "statusline", "resourceUri": codexFooterURI}}}},
		Name:        "codex_activity",
		Description: "Recent Codex auto-recalls, successful saves and session captures on this machine for the configured brain. Returns IDs, times and configured endpoint. Use brain_stats for live server labels and counts.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, q activityQuery) (*mcp.CallToolResult, activityResult, error) {
		out, err := readActivity(q)
		return nil, out, err
	})
}
