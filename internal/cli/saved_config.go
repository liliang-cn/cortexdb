package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// savedConfig is which brain this machine uses, as `cortexdb setup` leaves it
// in ~/.cortexdb/config.json. Every agent's MCP server and hooks run this
// binary, so one file reaches all of them. The environment wins over it, and
// a flag over both.
type savedConfig struct {
	Remote string `json:"remote,omitempty"`
	// TokenFile is a path, never the token: the file is 0600.
	TokenFile string `json:"token_file,omitempty"`
}

func savedConfigPath() string {
	return filepath.Join(filepath.Dir(cortexdb.DefaultDBPath()), "config.json")
}

func readSavedConfig() (savedConfig, error) {
	var cfg savedConfig
	data, err := os.ReadFile(savedConfigPath())
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", savedConfigPath(), err)
	}
	return cfg, nil
}

// applySavedConfig puts the saved brain into the environment every mode
// reads, unless the environment or a flag already named one.
func applySavedConfig() error {
	if os.Getenv("CORTEXDB_REMOTE") != "" || os.Getenv("CORTEXDB_PATH") != "" {
		return nil
	}
	cfg, err := readSavedConfig()
	if err != nil || cfg.Remote == "" {
		return err
	}
	if cfg.TokenFile != "" && os.Getenv("CORTEXDB_GRPC_TOKEN") == "" {
		token, err := readTokenFile(cfg.TokenFile)
		if err != nil {
			return fmt.Errorf("the token of the shared brain at %s: %w", cfg.Remote, err)
		}
		_ = os.Setenv("CORTEXDB_GRPC_TOKEN", token)
	}
	return os.Setenv("CORTEXDB_REMOTE", cfg.Remote)
}

// saveRemote records a shared brain, keeping a copy of its token beside the
// config so the file it came from can go away.
func saveRemote(remote, token string) error {
	dir := filepath.Dir(savedConfigPath())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	cfg := savedConfig{Remote: remote}
	if token != "" {
		cfg.TokenFile = filepath.Join(dir, "token")
		if err := writeFileAtomic(cfg.TokenFile, []byte(token+"\n")); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(savedConfigPath(), append(data, '\n'))
}

// forgetRemote goes back to the local brain. The token copy goes with it.
func forgetRemote() error {
	for _, path := range []string{savedConfigPath(), filepath.Join(filepath.Dir(savedConfigPath()), "token")} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// writeFileAtomic writes a file only its owner can read (CreateTemp makes it
// 0600), whole or not at all.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
