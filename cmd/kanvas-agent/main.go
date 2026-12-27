package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/bakaphp/kanvas-agent/internal/agent"
	"github.com/bakaphp/kanvas-agent/internal/capabilities"
	"github.com/bakaphp/kanvas-agent/internal/config"
	"github.com/bakaphp/kanvas-agent/internal/desktop"
	"github.com/bakaphp/kanvas-agent/internal/kanvas"
	"github.com/bakaphp/kanvas-agent/internal/provision"
	"github.com/bakaphp/kanvas-agent/internal/service"
)

// errReported marks an error already logged, so run exits 1 without
// printing it twice.
var errReported = errors.New("reported")

const usage = `kanvas-agent ` + agent.Version + `

Usage:
  kanvas-agent install --app <app key> [--admin --location <branch uuid>] [--name N] [--workspace DIR] [--kanvas URL] [--config PATH]
                       enroll (if needed), download runtimes, run as a per-user service, check readiness
  kanvas-agent login   --app <app key> [--location <branch uuid>] [--name N] [--workspace DIR] [--kanvas URL] [--config PATH]
  kanvas-agent enroll  --app <app key> --location <branch uuid> [--name N] [--workspace DIR] [--kanvas URL] [--config PATH]
  kanvas-agent run     [--config PATH]
  kanvas-agent status  [--config PATH]
  kanvas-agent uninstall
  kanvas-agent service-status
  kanvas-agent capabilities
  kanvas-agent desktop setup [--timeout 5m] [--config PATH]
                       macOS: grant the desktop worker its permissions and prove a screenshot works
  kanvas-agent coding login --agent <agent id> [--config PATH]
                       sign that agent in to the ChatGPT plan it codes on; the login stays on this machine
  kanvas-agent version
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "login":
		err = enrollCmd(ctx, args[1:], false, stdin, stdout, stderr)
	case "enroll":
		err = enrollCmd(ctx, args[1:], true, stdin, stdout, stderr)
	case "run":
		err = runCmd(ctx, args[1:], stderr)
	case "status":
		err = statusCmd(args[1:], stdout, stderr)
	case "install":
		err = installCmd(ctx, args[1:], stdin, stdout, stderr)
	case "uninstall":
		err = serviceManager(stdout).Uninstall()
	case "service-status":
		err = serviceManager(stdout).Status()
	case "desktop":
		err = desktopCmd(ctx, args[1:], stdout, stderr)
	case "coding":
		err = codingCmd(ctx, args[1:], stdin, stdout, stderr)
	case "capabilities":
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(capabilities.Collect(ctx))
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "kanvas-agent %s\n", agent.Version)
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) && !errors.Is(err, errReported) {
			fmt.Fprintln(stderr, "error:", err)
		}
		return 1
	}
	return 0
}

// enrollOptions are the flags login, enroll and install share.
type enrollOptions struct {
	kanvasURL   *string
	appKey      *string
	location    *string
	machineName *string
	workspace   *string
}

func addEnrollFlags(fs *flag.FlagSet) enrollOptions {
	return enrollOptions{
		kanvasURL:   fs.String("kanvas", kanvas.DefaultURL, "Kanvas API URL (only for self-hosted Kanvas)"),
		appKey:      fs.String("app", "", "Kanvas app key"),
		location:    fs.String("location", "", "company branch uuid"),
		machineName: fs.String("name", "", "machine name (default: hostname)"),
		workspace:   fs.String("workspace", "", "workspace folder for runtimes and work (default ~/.kanvas)"),
	}
}

func enrollCmd(ctx context.Context, args []string, admin bool, stdin io.Reader, stdout, stderr io.Writer) error {
	name := "login"
	if admin {
		name = "enroll"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := addEnrollFlags(fs)
	configPath := fs.String("config", config.DefaultPath(), "config file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := enroll(ctx, opts, admin, *configPath, stdin, stdout, stderr); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "Run: kanvas-agent install")
	return nil
}

// enroll registers the machine (admin key + branch, or email/password) and
// saves its credential.
func enroll(ctx context.Context, opts enrollOptions, admin bool, configPath string, stdin io.Reader, stdout, stderr io.Writer) (*config.Config, error) {
	if *opts.appKey == "" {
		return nil, errors.New("--app is required")
	}
	if admin && *opts.location == "" {
		return nil, errors.New("--location is required")
	}
	workspace, err := config.ExpandWorkspace(*opts.workspace)
	if err != nil {
		return nil, err
	}

	client := kanvas.New(*opts.kanvasURL, *opts.appKey, agent.Version)
	in := newPrompter(stdin, stderr)
	auth := kanvas.EnrollAuth{Location: *opts.location}
	if admin {
		key, err := in.secret("Kanvas admin key: ")
		if err != nil {
			return nil, err
		}
		auth.AdminKey = key
	} else {
		email, err := in.line("Email: ")
		if err != nil {
			return nil, err
		}
		password, err := in.secret("Password: ")
		if err != nil {
			return nil, err
		}
		token, err := client.Login(ctx, email, password)
		if err != nil {
			return nil, fmt.Errorf("login failed: %w", err)
		}
		auth.BearerToken = token
	}

	info := agent.MachineInfo()
	req := kanvas.EnrollRequest{Name: *opts.machineName, MachineInfo: info}
	if req.Name == "" {
		req.Name = info.Hostname
	}
	res, err := client.Enroll(ctx, req, auth)
	if err != nil {
		return nil, fmt.Errorf("enroll failed: %w", err)
	}
	cfg := &config.Config{
		Kanvas:        client.BaseURL,
		AppKey:        *opts.appKey,
		MachineUUID:   res.Machine.UUID,
		MachineToken:  res.Token,
		Name:          res.Machine.Name,
		WorkspaceRoot: workspace,
	}
	if cfg.Name == "" {
		cfg.Name = req.Name
	}
	if err := config.Save(configPath, cfg); err != nil {
		return nil, fmt.Errorf("save config: %w", err)
	}
	fmt.Fprintf(stdout, "Enrolled %q into %s (%s machine).\n", cfg.Name, res.Machine.Company.Name, res.Machine.Scope)
	return cfg, nil
}

func runCmd(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", config.DefaultPath(), "config file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	client := kanvas.New(cfg.Kanvas, cfg.AppKey, agent.Version)
	client.MachineToken = cfg.MachineToken
	logger := log.New(stderr, "", log.LstdFlags)
	logger.Printf("kanvas-agent %s starting as %q", agent.Version, cfg.Name)
	a := &agent.Agent{Client: client, Logger: logger, WorkspaceRoot: cfg.WorkspaceRoot}
	if err := a.Run(ctx); err != nil {
		logger.Print(err)
		return errReported
	}
	logger.Print("stopped")
	return nil
}

func statusCmd(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", config.DefaultPath(), "config file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Kanvas:    %s\nApp key:   %s\nMachine:   %s\nName:      %s\nConfig:    %s\nWorkspace: %s\n", cfg.Kanvas, cfg.AppKey, cfg.MachineUUID, cfg.Name, *configPath, cfg.WorkspaceRoot)
	return nil
}

// Readiness polling; tests shorten these.
var (
	readinessEvery   = 2 * time.Second
	readinessTimeout = 90 * time.Second
)

// collectCapabilities is replaced in tests: the real probes take seconds.
var collectCapabilities = capabilities.Collect

// installService is replaced in tests so they never touch launchd/systemd.
var installService = func(stdout io.Writer, binary, cfgPath string) error {
	return serviceManager(stdout).Install(binary, cfgPath)
}

// installCmd is the one command a person runs: enroll if needed, create the
// workspace, download the runtimes Kanvas lists, install the service, then
// ask Kanvas whether the machine is ready.
func installCmd(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := addEnrollFlags(fs)
	admin := fs.Bool("admin", false, "enroll with an admin key and --location instead of email/password")
	configPath := fs.String("config", config.DefaultPath(), "config file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfgPath, err := filepath.Abs(*configPath)
	if err != nil {
		return err
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		if _, statErr := os.Stat(cfgPath); statErr == nil {
			return err
		}
		if *opts.appKey == "" {
			return fmt.Errorf("no enrolled machine at %s; pass --app (and --admin --location for an admin key) to enroll it, or run kanvas-agent login first", cfgPath)
		}
		if cfg, err = enroll(ctx, opts, *admin, cfgPath, stdin, stdout, stderr); err != nil {
			return err
		}
	} else if *opts.workspace != "" {
		if cfg.WorkspaceRoot, err = config.ExpandWorkspace(*opts.workspace); err != nil {
			return err
		}
	}

	if err := os.MkdirAll(cfg.WorkspaceRoot, 0o755); err != nil {
		return fmt.Errorf("create workspace: %w", err)
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	fmt.Fprintf(stdout, "Workspace: %s\n", cfg.WorkspaceRoot)

	client := kanvas.New(cfg.Kanvas, cfg.AppKey, agent.Version)
	client.MachineToken = cfg.MachineToken
	a := &agent.Agent{
		Client:        client,
		Logger:        log.New(stderr, "", log.LstdFlags),
		WorkspaceRoot: cfg.WorkspaceRoot,
		Capabilities:  collectCapabilities,
	}
	installed, err := a.Setup(ctx, func(s string) { fmt.Fprintln(stdout, s) })
	if err != nil {
		return fmt.Errorf("provision: %w", err)
	}
	if len(installed) > 0 {
		names := make([]string, 0, len(installed))
		for name, version := range installed {
			names = append(names, name+" "+version)
		}
		sort.Strings(names)
		fmt.Fprintf(stdout, "Runtimes: %s\n", strings.Join(names, ", "))
	}

	binary, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(binary); err == nil {
		binary = resolved
	}
	if err := installService(stdout, binary, cfgPath); err != nil {
		return err
	}

	reportReadiness(ctx, client, stdout)
	return nil
}

// reportReadiness waits for the service to connect, then prints Kanvas's
// verdict. It never fails the install: the service is already running.
func reportReadiness(ctx context.Context, client *kanvas.Client, stdout io.Writer) {
	fmt.Fprintln(stdout, "Waiting for the service to connect…")
	deadline := time.Now().Add(readinessTimeout)
	for {
		r, err := client.Readiness(ctx)
		if err == nil {
			if r.Ready {
				fmt.Fprintln(stdout, "Ready for coding.")
				return
			}
			fmt.Fprintln(stdout, "Not ready yet:")
			for _, p := range r.Problems {
				fmt.Fprintf(stdout, "  - %s\n", p)
			}
			return
		}
		if errors.Is(err, kanvas.ErrUnauthorized) || !time.Now().Add(readinessEvery).Before(deadline) {
			if errors.Is(err, kanvas.ErrNotOnline) {
				fmt.Fprintln(stdout, "The service has not connected yet. Check: kanvas-agent service-status")
			} else {
				fmt.Fprintf(stdout, "Could not check readiness: %v\n", err)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(readinessEvery):
		}
	}
}

func serviceManager(stdout io.Writer) *service.Manager {
	home, _ := os.UserHomeDir()
	return &service.Manager{
		GOOS:   runtime.GOOS,
		Home:   home,
		UID:    os.Getuid(),
		Runner: service.ExecRunner{},
		Out:    stdout,
	}
}

// prompter reads answers from a terminal when there is one, and from piped
// stdin (one answer per line) otherwise, so enrollment can be scripted.
type prompter struct {
	reader *bufio.Reader
	out    io.Writer
	fd     int
	tty    bool
}

func newPrompter(in io.Reader, out io.Writer) *prompter {
	p := &prompter{reader: bufio.NewReader(in), out: out}
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		p.fd = int(f.Fd())
		p.tty = true
	}
	return p
}

func (p *prompter) line(prompt string) (string, error) {
	return p.read(prompt, strings.TrimSpace)
}

// Passwords keep their spaces; only the line ending is stripped.
func (p *prompter) read(prompt string, clean func(string) string) (string, error) {
	fmt.Fprint(p.out, prompt)
	s, err := p.reader.ReadString('\n')
	s = clean(s)
	if s == "" {
		if err != nil {
			return "", fmt.Errorf("no answer for %q", strings.TrimSpace(prompt))
		}
		return "", fmt.Errorf("%s cannot be empty", strings.TrimSuffix(strings.TrimSpace(prompt), ":"))
	}
	return s, nil
}

func (p *prompter) secret(prompt string) (string, error) {
	if !p.tty {
		return p.read(prompt, func(s string) string { return strings.TrimRight(s, "\r\n") })
	}
	fmt.Fprint(p.out, prompt)
	b, err := term.ReadPassword(p.fd)
	fmt.Fprintln(p.out)
	if err != nil {
		return "", err
	}
	s := string(b)
	if s == "" {
		return "", fmt.Errorf("%s cannot be empty", strings.TrimSuffix(strings.TrimSpace(prompt), ":"))
	}
	return s, nil
}

// newDesktopSetup is replaced in tests: the real one opens System Settings
// and talks to the controller the service runs.
var newDesktopSetup = func(stdout io.Writer, root string, timeout time.Duration) *desktop.Setup {
	agentPath, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(agentPath); err == nil {
		agentPath = resolved
	}
	controller := ""
	if dir, ok := provision.Path(root, desktop.RuntimeName); ok {
		controller = filepath.Join(dir, desktop.Executable)
	}
	nocaDir := filepath.Join(root, "noca")
	return &desktop.Setup{
		Out:            stdout,
		GOOS:           runtime.GOOS,
		AgentPath:      agentPath,
		ControllerPath: controller,
		Connect: func() (desktop.Controller, error) {
			return desktop.Connect(nocaDir)
		},
		Timeout: timeout,
	}
}

func desktopCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "setup" {
		fmt.Fprint(stderr, "usage: kanvas-agent desktop setup [--timeout 5m] [--config PATH]\n")
		return flag.ErrHelp
	}
	fs := flag.NewFlagSet("desktop setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", config.DefaultPath(), "config file")
	timeout := fs.Duration("timeout", 5*time.Minute, "how long to wait for the permissions")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	return newDesktopSetup(stdout, workspaceRoot(*configPath), *timeout).Execute(ctx)
}
