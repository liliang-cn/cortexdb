package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCodexStatusline(t *testing.T) {
	codexTestEnv(t)
	session, _ := servedAgent(t, "")
	tool := agentTools(t, session)["codex_activity"]
	if tool == nil {
		t.Fatal("statusline missing from tools/list")
	}
	data, _ := json.Marshal(tool.Meta)
	if !strings.Contains(string(data), codexFooterURI) || !strings.Contains(string(data), "statusline") {
		t.Fatal(string(data))
	}
	recordCodexEvent(codexEvent{Thread: "thread-a", Kind: "recall", Message: "🧠 CortexDB · 召回 5 条记忆 · 2 条知识 · 38ms"})
	for _, id := range []string{"thread-a", "thread-b"} {
		snapshot := map[string]any{"thread": map[string]any{"id": id, "model": map[string]string{"display_name": "GPT", "reasoning_level": "high"}, "usage": map[string]any{"context": map[string]int{"used_percentage": 23}}}, "account": map[string]any{"rate_limits": []any{map[string]any{"limit_id": "codex", "primary_limit": map[string]int{"window_minutes": 300, "used_percent": 35}}}}}
		r, err := session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: codexFooterURI, Meta: mcp.Meta{codexStateKey: snapshot}})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Contents) != 1 || r.Contents[0].MIMEType != "application/json" {
			t.Fatal(r)
		}
		body := r.Contents[0].Text
		for _, s := range []string{"CortexDB", "GPT high", "23%", "5h 剩余 65%"} {
			if !strings.Contains(body, s) {
				t.Fatal(body)
			}
		}
		if strings.Contains(body, "38ms") != (id == "thread-a") {
			t.Fatal(body)
		}
	}
}

func TestCodexEndpointLabel(t *testing.T) {
	t.Setenv("CORTEXDB_STATUS_ENDPOINT", "192.0.2.1:47821")
	for addr, want := range map[string]string{"": "本地", "127.0.0.1:47821": "192.0.2.1:47821", "192.0.2.2:1234": "192.0.2.2:1234", "https://brain.example": "brain.example:443", "bad@host:123": "共享"} {
		t.Setenv("CORTEXDB_REMOTE", addr)
		if got := codexEndpointLabel(); got != want {
			t.Errorf("%s: got %s want %s", addr, got, want)
		}
	}
}
