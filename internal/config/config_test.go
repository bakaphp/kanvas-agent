package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSaveThenLoadRoundTripsAndKeepsTheFilePrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent", "config.json")
	in := &Config{
		Kanvas:        "https://kanvas.example",
		AppKey:        "app-key",
		MachineUUID:   "uuid-1",
		MachineToken:  "token-1",
		Name:          "mac-1",
		WorkspaceRoot: filepath.Join(t.TempDir(), "ws"),
	}

	if err := Save(path, in); err != nil {
		t.Fatal(err)
	}
	out, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if *out != *in {
		t.Fatalf("round trip changed the config: %+v != %+v", *out, *in)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("config is %v, want 0600: it holds the machine token", info.Mode().Perm())
		}
	}
}

func TestLoadSaysWhatToDoWhenThereIsNoConfigOrItIsIncomplete(t *testing.T) {
	dir := t.TempDir()

	if _, err := Load(filepath.Join(dir, "missing.json")); err == nil || !strings.Contains(err.Error(), "enroll this machine first") {
		t.Fatalf("missing config: got %v", err)
	}

	partial := filepath.Join(dir, "partial.json")
	if err := os.WriteFile(partial, []byte(`{"kanvas":"https://kanvas.example"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(partial); err == nil || !strings.Contains(err.Error(), "enroll this machine again") {
		t.Fatalf("incomplete config: got %v", err)
	}
}

func TestAConfigWithoutAWorkspaceGetsTheDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := Save(path, &Config{Kanvas: "k", AppKey: "a", MachineToken: "t"}); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkspaceRoot != DefaultWorkspace() {
		t.Fatalf("workspace %q, want the default %q", cfg.WorkspaceRoot, DefaultWorkspace())
	}
}

func TestExpandWorkspaceResolvesHomeAndRelativePaths(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}

	cases := map[string]string{
		"":         DefaultWorkspace(),
		"~":        home,
		"~/agents": filepath.Join(home, "agents"),
	}
	for in, want := range cases {
		got, err := ExpandWorkspace(in)
		if err != nil || got != want {
			t.Errorf("ExpandWorkspace(%q) = %q, %v; want %q", in, got, err, want)
		}
	}

	got, err := ExpandWorkspace("relative/dir")
	if err != nil || !filepath.IsAbs(got) {
		t.Errorf("a relative workspace must come back absolute, got %q, %v", got, err)
	}
}
