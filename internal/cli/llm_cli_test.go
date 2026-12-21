package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFakeCLIBin(t *testing.T, name, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+script+"\n"), 0o755); err != nil {
		t.Fatalf("write fake cli %s: %v", name, err)
	}
	return path
}

func TestNewOrganizeLLMCLIBackends(t *testing.T) {
	t.Setenv("CORTEXDB_LLM_URL", "")
	t.Setenv("CORTEXDB_LLM_MODEL", "gemini-4-carbon-low")
	t.Setenv("CORTEXDB_LLM_EFFORT", "")
	t.Setenv("CORTEXDB_LLM_CLI_BIN", "")

	t.Setenv("CORTEXDB_LLM_BASE_URL", "cli://agy")
	gen := newOrganizeLLM()
	cliGen, ok := gen.(*cliLLM)
	if !ok {
		t.Fatalf("expected *cliLLM for cli://agy, got %T", gen)
	}
	if cliGen.kind != "agy" || cliGen.bin != "agy" || cliGen.model != "gemini-4-carbon-low" || cliGen.effort != "low" {
		t.Fatalf("unexpected agy cliLLM: %+v", cliGen)
	}

	t.Setenv("CORTEXDB_LLM_BASE_URL", "CLI://claude:/opt/bin/claude")
	t.Setenv("CORTEXDB_LLM_EFFORT", "medium")
	cliGen = newOrganizeLLM().(*cliLLM)
	if cliGen.kind != "claude" || cliGen.bin != "/opt/bin/claude" || cliGen.effort != "medium" {
		t.Fatalf("unexpected claude cliLLM: %+v", cliGen)
	}

	t.Setenv("CORTEXDB_LLM_BASE_URL", "cli:///usr/local/bin/codex")
	t.Setenv("CORTEXDB_LLM_CLI_BIN", "/override/codex")
	cliGen = newOrganizeLLM().(*cliLLM)
	if cliGen.kind != "codex" || cliGen.bin != "/override/codex" {
		t.Fatalf("unexpected codex cliLLM: %+v", cliGen)
	}
}

func TestCLILLMAgyGenerateJSONAndGuards(t *testing.T) {
	argsLog := filepath.Join(t.TempDir(), "args.txt")
	fake := writeFakeCLIBin(t, "agy", `
if [ "${CORTEXDB_LLM_SUBPROCESS:-}" != "1" ]; then
  echo "missing CORTEXDB_LLM_SUBPROCESS=1" >&2
  exit 2
fi
# Ensure working directory is an empty temporary directory.
if [ -n "$(ls -A .)" ]; then
  echo "cwd not empty" >&2
  exit 3
fi
printf '%s\n' "$@" > "`+argsLog+`"
cat <<'EOF'
{"conversation_id":"c1","status":"SUCCESS","response":"`+"```"+`json\n{\"facts\":[{\"fact\":\"uses tailscale\"}]}\n`+"```"+`"}
EOF
`)

	t.Setenv("CORTEXDB_LLM_BASE_URL", "cli://agy")
	t.Setenv("CORTEXDB_LLM_CLI_BIN", fake)
	t.Setenv("CORTEXDB_LLM_MODEL", "gemini-4-carbon-low")
	t.Setenv("CORTEXDB_LLM_EFFORT", "low")
	t.Setenv("CORTEXDB_LLM_URL", "")

	llm := newOrganizeLLM()
	raw, err := llm.GenerateJSON(context.Background(), "Extract facts.", "We switched to Tailscale.")
	if err != nil {
		t.Fatalf("GenerateJSON(agy): %v", err)
	}
	var parsed struct {
		Facts []struct {
			Fact string `json:"fact"`
		} `json:"facts"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal %q: %v", string(raw), err)
	}
	if len(parsed.Facts) != 1 || parsed.Facts[0].Fact != "uses tailscale" {
		t.Fatalf("unexpected facts: %+v", parsed)
	}

	logged, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	argsStr := string(logged)
	for _, want := range []string{"--output-format", "json", "--disable-slash-commands", "--effort", "low", "--model", "gemini-4-carbon-low", "--print", "Extract facts.", "We switched to Tailscale."} {
		if !strings.Contains(argsStr, want) {
			t.Errorf("expected arg %q in agy invocation:\n%s", want, argsStr)
		}
	}
}

func TestCLILLMClaudeAndCodexBackends(t *testing.T) {
	t.Run("claude", func(t *testing.T) {
		fake := writeFakeCLIBin(t, "claude", `
[ "${CORTEXDB_LLM_SUBPROCESS:-}" = "1" ] || exit 2
stdin_data="$(cat)"
case "$stdin_data" in
  *"user payload"*) ;;
  *) echo "missing stdin payload" >&2; exit 4 ;;
esac
cat <<'EOF'
{"is_error":false,"result":"Here is the JSON:\n{\"ok\":true,\"items\":[1,2]}"}
EOF
`)
		t.Setenv("CORTEXDB_LLM_BASE_URL", "cli://claude")
		t.Setenv("CORTEXDB_LLM_CLI_BIN", fake)
		t.Setenv("CORTEXDB_LLM_MODEL", "haiku")
		t.Setenv("CORTEXDB_LLM_EFFORT", "low")
		t.Setenv("CORTEXDB_LLM_URL", "")

		raw, err := newOrganizeLLM().GenerateJSON(context.Background(), "sys", "user payload")
		if err != nil {
			t.Fatalf("GenerateJSON(claude): %v", err)
		}
		if string(raw) != `{"ok":true,"items":[1,2]}` {
			t.Fatalf("unexpected claude output: %q", string(raw))
		}
	})

	t.Run("codex", func(t *testing.T) {
		fake := writeFakeCLIBin(t, "codex", `
[ "${CORTEXDB_LLM_SUBPROCESS:-}" = "1" ] || exit 2
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; shift 2; continue; fi
  shift
done
cat >/dev/null
cat <<'EOF' > "$out"
{"summary":"done"}
EOF
`)
		t.Setenv("CORTEXDB_LLM_BASE_URL", "cli://codex")
		t.Setenv("CORTEXDB_LLM_CLI_BIN", fake)
		t.Setenv("CORTEXDB_LLM_MODEL", "gpt-5.4-mini")
		t.Setenv("CORTEXDB_LLM_URL", "")

		raw, err := newOrganizeLLM().GenerateJSON(context.Background(), "sys", "user payload")
		if err != nil {
			t.Fatalf("GenerateJSON(codex): %v", err)
		}
		if string(raw) != `{"summary":"done"}` {
			t.Fatalf("unexpected codex output: %q", string(raw))
		}
	})
}

func TestCLILLMErrorsAndExtractJSON(t *testing.T) {
	t.Run("empty_and_unsupported", func(t *testing.T) {
		c := &cliLLM{}
		if _, err := c.GenerateJSON(context.Background(), "", "hi"); err == nil {
			t.Fatal("expected error for empty cliLLM")
		}
		c2 := &cliLLM{kind: "unknown", bin: "unknown"}
		if _, err := c2.GenerateJSON(context.Background(), "", "hi"); err == nil {
			t.Fatal("expected error for unsupported backend")
		}
	})

	t.Run("agy_error_status", func(t *testing.T) {
		fake := writeFakeCLIBin(t, "agy", `printf '{"status":"ERROR","error":"quota exceeded"}\n'`)
		c := &cliLLM{kind: "agy", bin: fake}
		if _, err := c.GenerateJSON(context.Background(), "", "hi"); err == nil || !strings.Contains(err.Error(), "quota exceeded") {
			t.Fatalf("expected quota exceeded error, got %v", err)
		}
	})

	t.Run("claude_is_error", func(t *testing.T) {
		fake := writeFakeCLIBin(t, "claude", `cat >/dev/null; printf '{"is_error":true,"result":"rate limited"}\n'`)
		c := &cliLLM{kind: "claude", bin: fake}
		if _, err := c.GenerateJSON(context.Background(), "", "hi"); err == nil || !strings.Contains(err.Error(), "rate limited") {
			t.Fatalf("expected rate limited error, got %v", err)
		}
	})

	t.Run("nonzero_exit", func(t *testing.T) {
		fake := writeFakeCLIBin(t, "agy", `echo "boom stderr" >&2; exit 1`)
		c := &cliLLM{kind: "agy", bin: fake}
		if _, err := c.GenerateJSON(context.Background(), "", "hi"); err == nil || !strings.Contains(err.Error(), "boom stderr") {
			t.Fatalf("expected stderr error, got %v", err)
		}
	})

	t.Run("extract_json_edge_cases", func(t *testing.T) {
		if _, err := extractJSONPayload("   "); err == nil {
			t.Fatal("expected empty error")
		}
		if _, err := extractJSONPayload("not json at all"); err == nil {
			t.Fatal("expected invalid json error")
		}
		got, err := extractJSONPayload(`prefix {"a":"brace } inside \"quote\"","b":[1,2]} suffix`)
		if err != nil {
			t.Fatalf("extractJSONPayload: %v", err)
		}
		if string(got) != `{"a":"brace } inside \"quote\"","b":[1,2]}` {
			t.Fatalf("unexpected extracted json: %q", string(got))
		}
	})
}
