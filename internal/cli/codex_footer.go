package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/liliang-cn/cortexdb/v2/pkg/rpc"
	"net/netip"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const codexFooterURI = "ui://cortexdb/footer"
const codexStateKey = "com.openai/codex-statusline-state"

// Only consume the display fields we need. Never send the TUI snapshot to
// the shared brain or make a network request on the one-second refresh.
type footerState struct {
	Thread struct {
		ID    string `json:"id"`
		Model struct {
			Name      string `json:"display_name"`
			Reasoning string `json:"reasoning_level"`
		} `json:"model"`
		Usage struct {
			Context struct {
				Used *float64 `json:"used_percentage"`
			} `json:"context"`
		} `json:"usage"`
	} `json:"thread"`
	Account struct {
		Limits []struct {
			ID        string       `json:"limit_id"`
			Primary   *footerLimit `json:"primary_limit"`
			Secondary *footerLimit `json:"secondary_limit"`
		} `json:"rate_limits"`
	} `json:"account"`
}
type footerLimit struct {
	Minutes int     `json:"window_minutes"`
	Used    float64 `json:"used_percent"`
}

func renderCodexFooter(snapshot any) string {
	var state footerState
	raw, _ := json.Marshal(snapshot)
	_ = json.Unmarshal(raw, &state)
	var items []any
	add := func(color, label string) {
		items = append(items, map[string]any{"type": "text", "props": map[string]string{"color": color}, "children": []string{label}})
	}
	t := state.Thread
	if t.Model.Name != "" {
		add("status-model", strings.TrimSpace(t.Model.Name+" "+t.Model.Reasoning))
	}
	if used := t.Usage.Context.Used; used != nil {
		add("status-usage", fmt.Sprintf("上下文 %.0f%%", *used))
	}
	for _, l := range state.Account.Limits {
		if l.ID != "codex" && len(state.Account.Limits) > 1 {
			continue
		}
		for _, w := range []*footerLimit{l.Primary, l.Secondary} {
			if w == nil {
				continue
			}
			label := map[int]string{300: "5h", 10080: "周"}[w.Minutes]
			if label != "" {
				add("status-limit", fmt.Sprintf("%s 剩余 %.0f%%", label, max(0, 100-w.Used)))
			}
		}
		break
	}
	add("cyan", "🧠 CortexDB · "+codexEndpointLabel())
	if codexFeedback() && t.ID != "" {
		for _, kind := range []string{"recall", "save", "capture"} {
			history, _ := readActivity(activityQuery{Kind: kind, Limit: 30})
			for _, event := range history.Events {
				if event.Thread != t.ID {
					continue
				}
				switch kind {
				case "recall":
					add("cyan", strings.TrimPrefix(event.Message, "🧠 CortexDB · "))
				case "save":
					add("green", strings.Replace(event.Message, "CortexDB · ", "", 1))
				case "capture":
					add("status-metadata", strings.Replace(event.Message, "CortexDB · ", "", 1))
				}
				break
			}
		}
	}
	tree, _ := json.Marshal(map[string]any{"type": "row", "props": map[string]any{"gap": 2, "wrap": "wrap", "rowGap": 0}, "children": items})
	return string(tree)
}

func addCodexFooter(server *mcp.Server) {
	server.AddResource(&mcp.Resource{URI: codexFooterURI, Name: "CortexDB statusline", MIMEType: "application/json"}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: codexFooterURI, MIMEType: "application/json", Text: renderCodexFooter(req.Params.Meta[codexStateKey])}}}, nil
	})
}

// A loopback tunnel can advertise its upstream address for display only.
func codexEndpointLabel() string {
	addr := strings.TrimSpace(os.Getenv("CORTEXDB_REMOTE"))
	if addr == "" {
		return "本地"
	}
	target, _, err := rpc.Endpoint(addr)
	if err != nil || strings.ContainsAny(target, "@?#/\r\n") {
		return "共享"
	}
	if local, err := netip.ParseAddrPort(target); err == nil && local.Addr().IsLoopback() {
		if upstream, err := netip.ParseAddrPort(os.Getenv("CORTEXDB_STATUS_ENDPOINT")); err == nil {
			return upstream.String()
		}
	}
	return target
}
