package desktop

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The two Privacy panes a person adds the binaries to.
const (
	screenRecordingPane = "x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture"
	accessibilityPane   = "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility"
)

// componentPermission names the macOS permission behind a NOCA component.
var componentPermission = map[string]string{
	"visual_adapter": "Screen Recording",
	"input_backend":  "Accessibility",
}

// ErrNotInstalled means Kanvas has not provisioned the controller here.
var ErrNotInstalled = errors.New("the desktop worker is not installed on this machine")

// ControllerError is the controller's own refusal, from its error envelope.
type ControllerError struct {
	Code    string
	Message string
}

func (e *ControllerError) Error() string {
	return e.Code + ": " + e.Message
}

// blocksCapture is NOCA v0.0.1's failure when one app does not answer its
// accessibility scan: the scan shares the screenshot's deadline.
func (e *ControllerError) blocksCapture() bool {
	return e.Code == "internal_error" || strings.Contains(e.Message, "SchedulerRejected")
}

// Controller is what setup needs from a running controller.
type Controller interface {
	Ready(ctx context.Context) (bool, map[string]string, error)
	Screenshot(ctx context.Context) error
}

// Local reaches the controller the service runs, with the files the
// supervisor wrote: its port, its token and the cert it serves.
type Local struct {
	inst *instance
}

// Connect fails when the controller is not live: the supervisor writes the
// port file only once it is, and removes it when it stops.
func Connect(dir string) (*Local, error) {
	port, err := readInt(filepath.Join(dir, portFile))
	if err != nil {
		return nil, fmt.Errorf("%w: no live controller found in %s", ErrNotRunning, dir)
	}
	token, err := os.ReadFile(filepath.Join(dir, tokenFile))
	if err != nil {
		return nil, err
	}
	pem, err := os.ReadFile(filepath.Join(dir, certFile))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no certificate in %s", filepath.Join(dir, certFile))
	}
	return &Local{inst: &instance{port: port, token: strings.TrimSpace(string(token)), client: newClient(pool)}}, nil
}

func readInt(p string) (int, error) {
	raw, err := os.ReadFile(p)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(raw)))
}

func (l *Local) Ready(ctx context.Context) (bool, map[string]string, error) {
	if err := l.inst.live(ctx); err != nil {
		return false, nil, err
	}
	return l.inst.ready(ctx)
}

// Screenshot takes one capture of the primary display, as Kanvas does
// before it acts, and throws the image away.
func (l *Local) Screenshot(ctx context.Context) error {
	var screen struct {
		Displays []struct {
			DisplayID any  `json:"display_id"`
			Primary   bool `json:"primary"`
		} `json:"displays"`
	}
	if err := l.call(ctx, "/screenshot/screen", &screen); err != nil {
		return err
	}
	display := "1"
	for i, d := range screen.Displays {
		if d.Primary || i == 0 {
			display = fmt.Sprint(d.DisplayID)
		}
		if d.Primary {
			break
		}
	}
	q := url.Values{"display_id": {display}, "media_type": {"image/jpeg"}}
	var shot struct {
		State struct {
			Header struct {
				StateID string `json:"state_id"`
			} `json:"header"`
		} `json:"state"`
	}
	if err := l.call(ctx, "/screenshot/?"+q.Encode(), &shot); err != nil {
		return err
	}
	if shot.State.Header.StateID == "" {
		return errors.New("the screenshot came back without a state")
	}
	return nil
}

func (l *Local) call(ctx context.Context, p string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := l.inst.get(ctx, p)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var env struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&env); err != nil {
		return fmt.Errorf("%s: HTTP %d: %w", p, resp.StatusCode, err)
	}
	if !env.OK || resp.StatusCode >= http.StatusBadRequest {
		return &ControllerError{Code: env.Error.Code, Message: env.Error.Message}
	}
	return json.Unmarshal(env.Data, out)
}

// Runner runs a command and returns its standard output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

func execRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	return cmd.Output()
}

// Setup walks a person through the two macOS permissions the controller
// needs and proves a screenshot works. It never changes a permission itself:
// macOS only lets the person do that.
type Setup struct {
	Out io.Writer
	// GOOS is the system it runs on; only darwin has anything to set up.
	GOOS string
	// AgentPath and ControllerPath are the two binaries to grant.
	AgentPath      string
	ControllerPath string
	// Connect reaches the controller the service is running.
	Connect func() (Controller, error)
	Run     Runner

	Interval time.Duration
	Timeout  time.Duration
	// ProbeTimeout bounds each app's accessibility answer.
	ProbeTimeout time.Duration
}

func (s *Setup) defaults() {
	if s.Run == nil {
		s.Run = execRunner
	}
	if s.Interval <= 0 {
		s.Interval = 3 * time.Second
	}
	if s.Timeout <= 0 {
		s.Timeout = 5 * time.Minute
	}
	if s.ProbeTimeout <= 0 {
		s.ProbeTimeout = 2 * time.Second
	}
}

func (s *Setup) Execute(ctx context.Context) error {
	s.defaults()
	if s.GOOS != "darwin" {
		fmt.Fprintln(s.Out, "Desktop setup is macOS-only; there is nothing to set up on "+s.GOOS+".")
		return nil
	}
	if !executable(s.ControllerPath) {
		return fmt.Errorf("%w: Kanvas has not turned the desktop worker on for this machine. "+
			"An admin runs `php artisan kanvas:coding:desktop-worker --machine=<id>`, then the agent "+
			"downloads it within a minute; run this again after that", ErrNotInstalled)
	}

	fmt.Fprintf(s.Out, "Desktop control needs two macOS permissions, for two programs:\n\n  %s\n  %s\n\n",
		s.AgentPath, s.ControllerPath)
	fmt.Fprintln(s.Out, "Opening Screen Recording and Accessibility in System Settings. In BOTH panes, add BOTH")
	fmt.Fprintln(s.Out, "programs with + (macOS checks each one on its own) and switch them on. If a program was")
	fmt.Fprintln(s.Out, "rebuilt since you last added it, remove it with - and add it again: an unsigned build")
	fmt.Fprintln(s.Out, "loses its permission every time.")
	fmt.Fprintln(s.Out)
	for _, pane := range []string{screenRecordingPane, accessibilityPane} {
		if _, err := s.Run(ctx, "open", pane); err != nil {
			fmt.Fprintf(s.Out, "Could not open %s (%v); open System Settings > Privacy & Security yourself.\n", pane, err)
		}
	}

	ctl, err := s.waitReady(ctx)
	if err != nil {
		return err
	}

	fmt.Fprintln(s.Out, "Permissions are in place. Taking one screenshot to prove capture works...")
	err = ctl.Screenshot(ctx)
	if err == nil {
		fmt.Fprintln(s.Out, "Desktop control is ready.")
		return nil
	}
	var ce *ControllerError
	if !errors.As(err, &ce) || !ce.blocksCapture() {
		return fmt.Errorf("the screenshot failed: %w", err)
	}
	fmt.Fprintln(s.Out, "The screenshot failed with the controller's internal error. Checking which app does not")
	fmt.Fprintln(s.Out, "answer accessibility questions (one such app makes every screenshot fail)...")
	stuck := s.unresponsiveApps(ctx)
	if len(stuck) == 0 {
		return fmt.Errorf("the screenshot failed (%w) and every app answered; see %s", err, "the controller log in ~/.kanvas/noca")
	}
	return fmt.Errorf("these apps do not answer accessibility requests and block screenshots: %s. "+
		"Quit them and run `kanvas-agent desktop setup` again", strings.Join(stuck, ", "))
}

// waitReady polls until the controller reports ready, saying each change in
// its components once.
func (s *Setup) waitReady(ctx context.Context) (Controller, error) {
	deadline := time.Now().Add(s.Timeout)
	var last map[string]string
	saidUnreachable := false
	for {
		ctl, err := s.Connect()
		var ready bool
		var comps map[string]string
		if err == nil {
			ready, comps, err = ctl.Ready(ctx)
		}
		if err != nil {
			if !saidUnreachable {
				fmt.Fprintf(s.Out, "The controller is not reachable yet (%v). The kanvas-agent service must be "+
					"running: check with `kanvas-agent service-status`. Still waiting...\n", err)
				saidUnreachable = true
			}
		} else {
			saidUnreachable = false
			if !mapsEqual(comps, last) {
				s.printComponents(comps)
				last = comps
			}
			if ready {
				return ctl, nil
			}
		}
		if !time.Now().Add(s.Interval).Before(deadline) {
			return nil, fmt.Errorf("desktop control is still not ready after %s: %s", s.Timeout, s.missing(last))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.Interval):
		}
	}
}

func (s *Setup) printComponents(comps map[string]string) {
	keys := slices.Sorted(mapKeys(comps))
	for _, k := range keys {
		line := "  " + k + ": " + comps[k]
		if p, ok := componentPermission[k]; ok {
			line += " (" + p + ")"
		}
		fmt.Fprintln(s.Out, line)
	}
}

func (s *Setup) missing(comps map[string]string) string {
	if len(comps) == 0 {
		return "the controller never answered"
	}
	var out []string
	for _, k := range slices.Sorted(mapKeys(comps)) {
		if comps[k] == "available" || comps[k] == "ok" || comps[k] == "ready" {
			continue
		}
		name := k
		if p, ok := componentPermission[k]; ok {
			name = p
		}
		out = append(out, name+" ("+comps[k]+")")
	}
	if len(out) == 0 {
		return "the controller does not say what is missing"
	}
	return "still missing " + strings.Join(out, ", ")
}

func mapKeys(m map[string]string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// listApps asks System Events for every process it knows, helpers included:
// the app that blocked capture in practice was a web-content helper.
const listApps = `Application("System Events").processes.name().join("\n")`

// countWindows takes the process name as an argument, so no name is ever
// spliced into the script.
const countWindows = `function run(argv) { return Application("System Events").processes.byName(argv[0]).windows.length }`

// unresponsiveApps names the processes that do not answer an accessibility
// question in ProbeTimeout. Each is asked on its own, a few at a time.
func (s *Setup) unresponsiveApps(ctx context.Context) []string {
	out, err := s.Run(ctx, "osascript", "-l", "JavaScript", "-e", listApps)
	if err != nil {
		fmt.Fprintf(s.Out, "Could not list the running apps: %v\n", err)
		return nil
	}
	var names []string
	for _, n := range strings.Split(string(out), "\n") {
		if n = strings.TrimSpace(n); n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}

	var (
		mu    sync.Mutex
		stuck []string
		wg    sync.WaitGroup
		slots = make(chan struct{}, 8)
	)
	for _, name := range names {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			pctx, cancel := context.WithTimeout(ctx, s.ProbeTimeout)
			defer cancel()
			if _, err := s.Run(pctx, "osascript", "-l", "JavaScript", "-e", countWindows, name); err != nil && pctx.Err() != nil {
				mu.Lock()
				stuck = append(stuck, name)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	slices.Sort(stuck)
	return stuck
}
