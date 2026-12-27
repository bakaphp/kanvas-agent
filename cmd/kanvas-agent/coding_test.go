package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type opencodeCall struct {
	binary, home, args string
}

// fakeOpencode records the calls; login answers what the sign in returns.
func fakeOpencode(t *testing.T, login error) *[]opencodeCall {
	t.Helper()
	calls := &[]opencodeCall{}
	prev := runOpencode
	runOpencode = func(_ context.Context, binary, home string, _ io.Reader, stdout, _ io.Writer, args ...string) error {
		*calls = append(*calls, opencodeCall{binary, home, strings.Join(args, " ")})
		if args[0] == "models" {
			io.WriteString(stdout, "openai/gpt-6.3-astra\nopencode/free-model\nopenai/gpt-6.2-sol\n")
			return nil
		}
		return login
	}
	t.Cleanup(func() { runOpencode = prev })
	return calls
}

// provisionOpencode leaves a workspace as an install would.
func provisionOpencode(t *testing.T, root string) {
	t.Helper()
	for name, body := range map[string]string{
		"bin/opencode-2.2.5":               "",
		".provision/opencode-2.2.5.sha256": "abc",
		".provision/installed.json":        `{"opencode":{"version":"2.2.5","target":"bin/opencode-2.2.5","sha256":"abc"}}`,
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func codingConfig(t *testing.T, root string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.json")
	body := `{"kanvas":"https://k","app_key":"a","machine_token":"t","workspace_root":"` + root + `"}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCodingLoginSignsInInsideTheAgentsOwnHome(t *testing.T) {
	root := t.TempDir()
	provisionOpencode(t, root)
	calls := fakeOpencode(t, nil)
	var out, errOut bytes.Buffer

	code := run(context.Background(), []string{"coding", "login", "--agent", "493", "--config", codingConfig(t, root)}, nil, &out, &errOut)
	if code != 0 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}

	home := filepath.Join(root, "agents", "493", "worktrees", ".home")
	binary := filepath.Join(root, "bin", "opencode-2.2.5")
	want := []opencodeCall{
		{binary, home, "auth login openai --method chatgpt-headless"},
		{binary, home, "models"},
	}
	if !slices.Equal(*calls, want) {
		t.Errorf("calls = %+v", *calls)
	}
	if info, err := os.Stat(home); err != nil || !info.IsDir() {
		t.Errorf("home was not created: %v", err)
	}
	if s := out.String(); !strings.Contains(s, "  gpt-6.3-astra\n  gpt-6.2-sol\n") || strings.Contains(s, "free-model") {
		t.Errorf("out = %q", s)
	}
}

func TestCodingLoginFailures(t *testing.T) {
	ready := t.TempDir()
	provisionOpencode(t, ready)

	for name, tc := range map[string]struct {
		root  string
		args  []string
		login error
		want  string
		calls int
	}{
		"no agent":        {ready, nil, nil, "--agent is required", 0},
		"not a number":    {ready, []string{"--agent", "../7"}, nil, "invalid value", 0},
		"no opencode":     {t.TempDir(), []string{"--agent", "7"}, nil, "opencode is not installed", 0},
		"sign in refused": {ready, []string{"--agent", "7"}, errors.New("Authorization expired"), "Authorization expired", 1},
	} {
		t.Run(name, func(t *testing.T) {
			calls := fakeOpencode(t, tc.login)
			var out, errOut bytes.Buffer
			args := append([]string{"coding", "login", "--config", codingConfig(t, tc.root)}, tc.args...)

			if code := run(context.Background(), args, nil, &out, &errOut); code != 1 {
				t.Errorf("code = %d", code)
			}
			if !strings.Contains(errOut.String(), tc.want) || strings.Contains(out.String(), "is signed in") {
				t.Errorf("out = %q, err = %q", out.String(), errOut.String())
			}
			if len(*calls) != tc.calls {
				t.Errorf("calls = %+v", *calls)
			}
		})
	}
}

func TestOpencodeEnvKeepsTheLoginInTheAgentsHome(t *testing.T) {
	got := opencodeEnv([]string{
		"HOME=/Users/me", "PATH=/bin", "OPENAI_API_KEY=k", "XDG_DATA_HOME=/x", "OPENCODE_CONFIG=/y", "TERM=xterm",
	}, "/srv/ws/home")
	if want := []string{"HOME=/srv/ws/home", "PATH=/bin", "TERM=xterm"}; !slices.Equal(got, want) {
		t.Errorf("env = %v", got)
	}
}
