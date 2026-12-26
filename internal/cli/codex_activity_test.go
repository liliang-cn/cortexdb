package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func codexTestEnv(t *testing.T) {
	dir := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CACHE_HOME", "LocalAppData"} {
		t.Setenv(k, dir)
	}
	t.Setenv("CORTEXDB_HOOK_HOST", "codex")
	t.Setenv("CORTEXDB_CODEX_FEEDBACK", "1")
	t.Setenv("CORTEXDB_REMOTE", "")
}

func TestCodexSaveFeedback(t *testing.T) {
	codexTestEnv(t)
	for _, tc := range []struct{ tool, response, want string }{
		{"memory_save", `{"content":[{"type":"text","text":"{\"memory\":{\"id\":\"m1\",\"content\":\"测试 password=hidden123 <private>hidden</private>\"}}"}]}`, "已记住「测试"},
		{"memory_update", `{"structuredContent":{"memory":{"id":"m2","content":"修改"}}}`, "已更新「修改」"},
		{"knowledge_save", `{"knowledge":{"id":"k1","title":"文档"}}`, "已保存知识「文档」"},
		{"memory_save", `{"isError":true,"memory":{"id":"m3"}}`, ""},
		{"memory_save", `{"content":[{"text":"error"}]}`, ""},
		{"memory_save", `{}`, ""},
		{"memory_save", `{"queued":true,"memory":{"id":"pending"}}`, "等待同步"},
		{"other", `{"memory":{"id":"m3"}}`, ""},
	} {
		var out bytes.Buffer
		savedHook(strings.NewReader(fmt.Sprintf(`{"tool_name":"mcp__cortexdb__%s","tool_response":%s}`, tc.tool, tc.response)), &out)
		if (tc.want == "") != (out.Len() == 0) || !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), "hidden") {
			t.Errorf("%s got %s want %q", tc.tool, out.String(), tc.want)
		}
	}
	a, err := readActivity(activityQuery{Kind: "save"})
	data, _ := json.Marshal(a)
	if err != nil || len(a.Events) != 3 || bytes.Contains(data, []byte("测试")) {
		t.Fatalf("%s %v", data, err)
	}
}

func TestCodexRecallBudgetAndEmpty(t *testing.T) {
	codexTestEnv(t)
	file, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	old := os.Stdout
	defer func() { os.Stdout = old }()
	os.Stdout = file
	finishRecall(hookInput{}, []recallHit{{Kind: "memory", KnowledgeID: "m", Snippet: "abc"}, {Kind: "knowledge", KnowledgeID: "k", Snippet: "def"}, {Kind: "knowledge", KnowledgeID: "blank"}, {Kind: "memory", KnowledgeID: "big", Snippet: strings.Repeat("x", hookContextBudget)}}, 4, time.Now())
	finishRecall(hookInput{}, nil, 3, time.Now())
	t.Setenv("CORTEXDB_CODEX_FEEDBACK", "0")
	finishRecall(hookInput{}, nil, 3, time.Now())
	os.Stdout = old
	b, _ := os.ReadFile(file.Name())
	if strings.Count(string(b), "systemMessage") != 2 || !strings.Contains(string(b), "召回 1 条记忆 · 1 条知识") || !strings.Contains(string(b), "召回 0 条记忆 · 0 条知识") {
		t.Fatal(string(b))
	}
}

func TestCodexCaptureAndScope(t *testing.T) {
	codexTestEnv(t)
	t.Setenv("CORTEXDB_REMOTE", "https://brain.example")
	t.Setenv("CORTEXDB_GRPC_TOKEN", "first")
	reportCapture(codexEvent{Kind: "capture", Memories: []string{"a", "b"}}, 3, 1, 0, 1, 0)
	if !strings.Contains(pendingCapture(), "保存 2 条记忆 · 替换 1 条旧记忆") || pendingCapture() != "" {
		t.Fatal("expected a single summary")
	}
	for i := 0; i < 32; i++ {
		recordCodexEvent(codexEvent{Kind: "recall"})
	}
	if len(activityFiles(activityDir(), "recall")) != 30 {
		t.Fatal("retention")
	}
	a, err := readActivity(activityQuery{Kind: "capture"})
	if err != nil || len(a.Events) != 1 || a.Endpoint != "brain.example:443" {
		t.Fatalf("%+v %v", a, err)
	}
	t.Setenv("CORTEXDB_GRPC_TOKEN", "second")
	a, err = readActivity(activityQuery{})
	if err != nil || len(a.Events) != 0 {
		t.Fatal("history crossed keys")
	}
}

func TestCodexActivityThroughCoreMCP(t *testing.T) {
	codexTestEnv(t)
	recordCodexEvent(codexEvent{Kind: "save", Memories: []string{"demo-id"}})
	session, _ := servedAgent(t, "")
	text, failed := agentCall(t, session, callReadToolName, map[string]any{"name": "codex_activity", "arguments": map[string]any{"kind": "save"}})
	if failed || !strings.Contains(text, "demo-id") {
		t.Fatal(text)
	}
}
