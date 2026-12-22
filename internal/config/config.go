// Package config stores what an enrolled machine needs to reach Kanvas again.
// Only the machine credential lives here: the user's token, the admin key and
// the password used to enroll are never written.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type Config struct {
	Kanvas       string `json:"kanvas"`
	AppKey       string `json:"app_key"`
	MachineUUID  string `json:"machine_uuid"`
	MachineToken string `json:"machine_token"`
	Name         string `json:"name"`
	// WorkspaceRoot is where runtimes, tools and work live; absolute.
	WorkspaceRoot string `json:"workspace_root,omitempty"`
}

func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".kanvas-agent", "config.json")
	}
	return filepath.Join(home, ".kanvas-agent", "config.json")
}

// DefaultWorkspace is ~/.kanvas as an absolute path.
func DefaultWorkspace() string {
	home, err := os.UserHomeDir()
	if err != nil {
		abs, _ := filepath.Abs(".kanvas")
		return abs
	}
	return filepath.Join(home, ".kanvas")
}

// ExpandWorkspace turns a --workspace value ("~/x", relative or absolute)
// into an absolute path; empty means the default.
func ExpandWorkspace(p string) (string, error) {
	switch {
	case p == "":
		return DefaultWorkspace(), nil
	case p == "~" || strings.HasPrefix(p, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[1:])
	}
	return filepath.Abs(p)
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no config at %s; enroll this machine first (kanvas-agent login or enroll)", path)
		}
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if cfg.Kanvas == "" || cfg.AppKey == "" || cfg.MachineToken == "" {
		return nil, fmt.Errorf("%s is incomplete; enroll this machine again", path)
	}
	// Configs written before workspaces existed get the default.
	if cfg.WorkspaceRoot == "" || !filepath.IsAbs(cfg.WorkspaceRoot) {
		cfg.WorkspaceRoot = DefaultWorkspace()
	}
	return &cfg, nil
}

// Save writes atomically so a crash mid-write never leaves a half config
// that would lock the machine out.
func Save(path string, cfg *Config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
