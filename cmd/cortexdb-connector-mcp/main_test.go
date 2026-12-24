package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	cortexdbroot "github.com/liliang-cn/cortexdb/v2"
)

// The three MCP and command-line binaries are thin mains; these build and run
// them, which is the part no package test reaches.
func buildBinary(t *testing.T, name string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), name+".exe")
	out, err := exec.Command("go", "build", "-o", bin, "github.com/liliang-cn/cortexdb/v2/cmd/"+name).CombinedOutput()
	if err != nil {
		t.Fatalf("build %s: %v\n%s", name, err, out)
	}
	return bin
}

func TestTheBinariesSayTheirVersion(t *testing.T) {
	for _, name := range []string{"cortexdb", "cortexdb-mcp-stdio", "cortexdb-connector-mcp"} {
		out, err := exec.Command(buildBinary(t, name), "--version").CombinedOutput()
		if err != nil || !strings.Contains(string(out), cortexdbroot.Version) {
			t.Errorf("%s --version: %v, %q; want version %s", name, err, out, cortexdbroot.Version)
		}
	}
}

func TestTheMCPBinariesServeTheirTools(t *testing.T) {
	for name, tool := range map[string]string{
		"cortexdb-connector-mcp": "connector_plan",
		"cortexdb-mcp-stdio":     "knowledge_memory_recall",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			dir := t.TempDir()
			cmd := exec.Command(buildBinary(t, name))
			cmd.Dir = dir
			// Its own home and database, and nothing of the machine's settings.
			cmd.Env = []string{"HOME=" + dir, "USERPROFILE=" + dir, "CORTEXDB_PATH=" + filepath.Join(dir, "b.db")}
			session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).
				Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = session.Close() }()
			for got, err := range session.Tools(ctx, nil) {
				if err != nil {
					t.Fatal(err)
				}
				if got.Name == tool {
					return
				}
			}
			t.Errorf("%s does not offer %s", name, tool)
		})
	}
}
