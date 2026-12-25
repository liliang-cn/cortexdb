package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/graphflow"
)

const (
	cliLLMScheme     = "cli://"
	cliSubprocessEnv = "CORTEXDB_LLM_SUBPROCESS=1"
	cliLLMTimeout    = 5 * time.Minute
)

// cliLLM implements graphflow.JSONGenerator by invoking a local agent CLI
// (agy, claude, or codex) in non-interactive print mode. It runs each call in
// an empty temporary working directory with CORTEXDB_LLM_SUBPROCESS=1 so that
// workspace rules and CortexDB hooks never fire recursively.
type cliLLM struct {
	kind    string // "agy", "claude", "codex"
	bin     string // executable name or path
	model   string
	effort  string
	timeout time.Duration
}

// newCLILLM parses a cli://<backend> URL (e.g. cli://agy, cli://claude,
// cli://codex). Returns nil if baseURL does not use the cli:// scheme.
func newCLILLM(baseURL, model string) graphflow.JSONGenerator {
	trimmed := strings.TrimSpace(baseURL)
	if len(trimmed) < len(cliLLMScheme) || !strings.EqualFold(trimmed[:len(cliLLMScheme)], cliLLMScheme) {
		return nil
	}
	rest := strings.TrimRight(strings.TrimSpace(trimmed[len(cliLLMScheme):]), "/")
	kind, bin := parseCLILLMTarget(rest)
	if override := firstEnv("CORTEXDB_LLM_CLI_BIN"); override != "" {
		bin = override
	}
	effort := firstEnv("CORTEXDB_LLM_EFFORT")
	if effort == "" && kind == "agy" {
		effort = "low"
	}
	return &cliLLM{
		kind:    kind,
		bin:     bin,
		model:   model,
		effort:  effort,
		timeout: cliLLMTimeout,
	}
}

// parseCLILLMTarget splits the part after cli:// into (driver kind, binary).
// Supports "agy", "claude", "codex", or an explicit path such as
// "agy:/custom/bin/agy" or "/custom/bin/agy".
func parseCLILLMTarget(rest string) (kind, bin string) {
	if rest == "" {
		return "", ""
	}
	if i := strings.IndexByte(rest, ':'); i > 0 {
		return strings.ToLower(strings.TrimSpace(rest[:i])), strings.TrimSpace(rest[i+1:])
	}
	if strings.Contains(rest, "/") {
		return strings.ToLower(filepath.Base(rest)), rest
	}
	lower := strings.ToLower(rest)
	return lower, lower
}

func (c *cliLLM) GenerateJSON(ctx context.Context, systemPrompt, userPrompt string) ([]byte, error) {
	if c.kind == "" || c.bin == "" {
		return nil, fmt.Errorf("cli llm: empty backend in CORTEXDB_LLM_BASE_URL (use cli://agy, cli://claude, or cli://codex)")
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}

	workDir, err := os.MkdirTemp("", "cortexdb-cli-llm-*")
	if err != nil {
		return nil, fmt.Errorf("cli llm: temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	switch c.kind {
	case "agy":
		return c.generateAgy(ctx, workDir, systemPrompt, userPrompt)
	case "claude":
		return c.generateClaude(ctx, workDir, systemPrompt, userPrompt)
	case "codex":
		return c.generateCodex(ctx, workDir, systemPrompt, userPrompt)
	default:
		return nil, fmt.Errorf("cli llm: unsupported backend %q (supported: agy, claude, codex)", c.kind)
	}
}

func (c *cliLLM) generateAgy(ctx context.Context, workDir, systemPrompt, userPrompt string) ([]byte, error) {
	prompt := buildCLICombinedPrompt(systemPrompt, userPrompt)
	args := []string{"--output-format", "json", "--disable-slash-commands"}
	if c.effort != "" {
		args = append(args, "--effort", c.effort)
	}
	if c.model != "" {
		args = append(args, "--model", c.model)
	}
	if c.timeout > 0 {
		args = append(args, "--print-timeout", c.timeout.String())
	}
	args = append(args, "--print", prompt)

	stdout, err := c.runCommand(ctx, workDir, "", args...)
	if err != nil {
		return nil, err
	}

	var envelope struct {
		Status   string `json:"status"`
		Response string `json:"response"`
		Error    string `json:"error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &envelope); err == nil && (envelope.Status != "" || envelope.Response != "" || envelope.Error != "") {
		if envelope.Error != "" {
			return nil, fmt.Errorf("agy cli error: %s", envelope.Error)
		}
		if envelope.Status != "" && !strings.EqualFold(envelope.Status, "SUCCESS") {
			return nil, fmt.Errorf("agy cli status %s", envelope.Status)
		}
		return extractJSONPayload(envelope.Response)
	}
	return extractJSONPayload(string(stdout))
}

func (c *cliLLM) generateClaude(ctx context.Context, workDir, systemPrompt, userPrompt string) ([]byte, error) {
	args := []string{"-p", "--output-format", "json", "--no-session-persistence", "--tools", ""}
	if c.model != "" {
		args = append(args, "--model", c.model)
	}
	if c.effort != "" {
		args = append(args, "--effort", c.effort)
	}
	sys := strings.TrimSpace(systemPrompt)
	if sys != "" {
		sys += "\n\nRespond with ONLY a single raw JSON object. Do not call tools or wrap output in markdown fences."
	} else {
		sys = "Respond with ONLY a single raw JSON object. Do not call tools or wrap output in markdown fences."
	}
	args = append(args, "--system-prompt", sys)

	stdout, err := c.runCommand(ctx, workDir, userPrompt, args...)
	if err != nil {
		return nil, err
	}

	var envelope struct {
		IsError bool   `json:"is_error"`
		Result  string `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &envelope); err == nil && (envelope.Result != "" || envelope.IsError) {
		if envelope.IsError {
			return nil, fmt.Errorf("claude cli error: %s", strings.TrimSpace(envelope.Result))
		}
		return extractJSONPayload(envelope.Result)
	}
	return extractJSONPayload(string(stdout))
}

func (c *cliLLM) generateCodex(ctx context.Context, workDir, systemPrompt, userPrompt string) ([]byte, error) {
	outPath := filepath.Join(workDir, "last-message.txt")
	args := []string{"exec", "--ephemeral", "--skip-git-repo-check", "-s", "read-only", "-o", outPath}
	if c.model != "" {
		args = append(args, "-m", c.model)
	}
	args = append(args, "-")

	prompt := buildCLICombinedPrompt(systemPrompt, userPrompt)
	stdout, err := c.runCommand(ctx, workDir, prompt, args...)
	if err != nil {
		return nil, err
	}
	if data, readErr := os.ReadFile(outPath); readErr == nil && len(bytes.TrimSpace(data)) > 0 {
		return extractJSONPayload(string(data))
	}
	return extractJSONPayload(string(stdout))
}

func (c *cliLLM) runCommand(ctx context.Context, workDir, stdin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.bin, args...)
	cmd.Dir = workDir
	cmd.Env = cliSubprocessEnvList(os.Environ())
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if len(detail) > 400 {
			detail = detail[:400] + "..."
		}
		if detail != "" {
			return nil, fmt.Errorf("%s cli failed: %w: %s", c.kind, err, detail)
		}
		return nil, fmt.Errorf("%s cli failed: %w", c.kind, err)
	}
	return stdout.Bytes(), nil
}

func cliSubprocessEnvList(base []string) []string {
	out := make([]string, 0, len(base)+1)
	for _, entry := range base {
		if strings.HasPrefix(entry, "CORTEXDB_LLM_SUBPROCESS=") ||
			strings.HasPrefix(entry, "CLAUDECODE=") ||
			strings.HasPrefix(entry, "CLAUDE_CODE_ENTRYPOINT=") ||
			strings.HasPrefix(entry, "CLAUDE_CODE_SESSION_ID=") {
			continue
		}
		out = append(out, entry)
	}
	return append(out, cliSubprocessEnv)
}

func buildCLICombinedPrompt(systemPrompt, userPrompt string) string {
	var b strings.Builder
	b.WriteString("Do not call any tools, do not read or edit files, and respond with ONLY a single raw valid JSON object (no markdown fences or surrounding prose).\n")
	if s := strings.TrimSpace(systemPrompt); s != "" {
		b.WriteString("\n<system_instructions>\n")
		b.WriteString(s)
		b.WriteString("\n</system_instructions>\n")
	}
	if u := strings.TrimSpace(userPrompt); u != "" {
		b.WriteString("\n<input>\n")
		b.WriteString(u)
		b.WriteString("\n</input>\n")
	}
	return b.String()
}

// extractJSONPayload strips optional markdown code fences and extracts the
// first balanced valid JSON object or array from an LLM CLI reply.
func extractJSONPayload(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("cli llm returned empty response")
	}
	if json.Valid([]byte(s)) {
		return []byte(s), nil
	}

	// Strip ```json ... ``` or ``` ... ``` fences if present.
	if idx := strings.Index(s, "```"); idx >= 0 {
		rest := s[idx+3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[nl+1:]
		}
		if end := strings.Index(rest, "```"); end >= 0 {
			fenced := strings.TrimSpace(rest[:end])
			if fenced != "" && json.Valid([]byte(fenced)) {
				return []byte(fenced), nil
			}
		}
	}

	// Fallback: locate the first balanced JSON object/array in the response.
	for i := 0; i < len(s); i++ {
		if s[i] != '{' && s[i] != '[' {
			continue
		}
		if end := findBalancedJSONEnd(s, i); end > i {
			candidate := s[i:end]
			if json.Valid([]byte(candidate)) {
				return []byte(candidate), nil
			}
		}
	}
	return nil, fmt.Errorf("cli llm response did not contain valid JSON: %.200q", s)
}

func findBalancedJSONEnd(s string, start int) int {
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}
