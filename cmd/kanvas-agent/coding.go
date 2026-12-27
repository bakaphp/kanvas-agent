package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bakaphp/kanvas-agent/internal/config"
	"github.com/bakaphp/kanvas-agent/internal/provision"
)

const codingUsage = "usage: kanvas-agent coding login --agent <agent id> [--config PATH]\n"

// runOpencode is replaced in tests: the real one waits for a person to
// approve the login in a browser.
var runOpencode = func(ctx context.Context, binary, home string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	// --standalone, or opencode would leave a background server of its own
	// running in the agent's home.
	cmd := exec.CommandContext(ctx, binary, append(args, "--standalone")...)
	cmd.Dir = home
	cmd.Env = opencodeEnv(os.Environ(), home)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	// Ctrl-C lets opencode cancel the pending login instead of being killed.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	return cmd.Run()
}

// opencodeEnv points opencode at the agent's home. It drops what would send
// the login to another folder, and an API key that would count as a second,
// paid connection.
func opencodeEnv(environ []string, home string) []string {
	env := []string{"HOME=" + home}
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if name == "HOME" || name == "OPENAI_API_KEY" || strings.HasPrefix(name, "XDG_") || strings.HasPrefix(name, "OPENCODE_") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// codingCmd signs one agent in to the ChatGPT plan it codes on. The login
// stays in that agent's own folder on this machine and never goes to Kanvas.
func codingCmd(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "login" {
		fmt.Fprint(stderr, codingUsage)
		return flag.ErrHelp
	}
	fs := flag.NewFlagSet("coding login", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", config.DefaultPath(), "config file")
	agentID := fs.Uint64("agent", 0, "id of the Kanvas agent that codes on this login")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *agentID == 0 {
		return errors.New("--agent is required: the id of the Kanvas agent, from its page in Kanvas")
	}

	root := workspaceRoot(*configPath)
	binary, ok := provision.Path(root, "opencode")
	if !ok {
		return fmt.Errorf("opencode is not installed in %s; run kanvas-agent install first", root)
	}
	home := filepath.Join(root, "agents", strconv.FormatUint(*agentID, 10), "worktrees", ".home")
	if _, err := os.Stat(home); errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stdout, "Agent %d has not worked on this machine yet. Check the number if that is a surprise.\n", *agentID)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}

	fmt.Fprintln(stdout, "Open the link, sign in to ChatGPT and type the code. The login stays on this machine.")
	if err := runOpencode(ctx, binary, home, stdin, stdout, stderr, "auth", "login", "openai", "--method", "chatgpt-headless"); err != nil {
		return fmt.Errorf("sign in: %w", err)
	}

	var models strings.Builder
	if err := runOpencode(ctx, binary, home, nil, &models, io.Discard, "models"); err != nil {
		fmt.Fprintf(stdout, "Signed in, but the models could not be listed: %v\n", err)
		return nil
	}
	fmt.Fprintf(stdout, "Agent %d is signed in. Models for CODING_MODEL in Kanvas:\n", *agentID)
	for _, line := range strings.Fields(models.String()) {
		if model, ok := strings.CutPrefix(line, "openai/"); ok {
			fmt.Fprintln(stdout, "  "+model)
		}
	}
	return nil
}

// workspaceRoot is the enrolled machine's workspace, or the default one.
func workspaceRoot(configPath string) string {
	if cfg, err := config.Load(configPath); err == nil {
		return cfg.WorkspaceRoot
	}
	return config.DefaultWorkspace()
}
