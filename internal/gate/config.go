package gate

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/BurntSushi/toml"
)

// RepoConfigFile is the per-repo override file.
const RepoConfigFile = ".baton.toml"

// RepoConfig is the part of .baton.toml the gate reads. Other tables are ignored.
type RepoConfig struct {
	Check CheckConfig `toml:"check"`
}

// CheckConfig replaces the non-security checks: each entry is an argv.
type CheckConfig struct {
	Fast [][]string `toml:"fast"`
	Full [][]string `toml:"full"`
}

// ParseRepoConfig reads a .baton.toml given as text.
func ParseRepoConfig(text string) (RepoConfig, error) {
	var cfg RepoConfig
	if _, err := toml.Decode(text, &cfg); err != nil {
		return RepoConfig{}, fmt.Errorf("gate: %s: %w", RepoConfigFile, err)
	}
	return cfg, nil
}

// LoadRepoConfig reads root/.baton.toml. A missing file is a zero config.
func LoadRepoConfig(root string) (RepoConfig, error) {
	var cfg RepoConfig
	_, err := toml.DecodeFile(filepath.Join(root, RepoConfigFile), &cfg)
	if errors.Is(err, fs.ErrNotExist) {
		return RepoConfig{}, nil
	}
	if err != nil {
		return RepoConfig{}, fmt.Errorf("gate: %s: %w", RepoConfigFile, err)
	}
	return cfg, nil
}
