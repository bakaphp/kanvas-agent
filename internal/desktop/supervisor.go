// Package desktop runs NVIDIA NOCA's computer controller, the local HTTPS
// service that takes screenshots and clicks and types, and relays Kanvas's
// requests to it. Kanvas decides what to do; the agent only keeps the
// controller running and passes requests through.
//
// The controller is a child of the agent, but macOS still checks its own
// identity for Screen Recording and Accessibility: both binaries need both
// permissions (`kanvas-agent desktop setup` walks a person through it).
package desktop

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// RuntimeName is the provision entry Kanvas lists for the controller.
	RuntimeName = "noca"
	// Executable is the controller inside the provisioned directory.
	Executable  = "computer_controller"
	DefaultPort = 48600

	pidFile = "controller.pid"
	// portFile tells a local client (desktop setup) where the live controller
	// listens: the preferred port can be taken, so it is not always DefaultPort.
	portFile = "controller.port"
	// healthyRun is how long a start must last for the backoff to reset.
	healthyRun   = 2 * time.Minute
	checkTimeout = 2 * time.Second
	livePoll     = 250 * time.Millisecond
)

var defaultBackoff = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second}

// Status is what the agent reports to Kanvas: Components is each NOCA
// component's status from /health/ready, which says which macOS permission
// is missing (visual_adapter is Screen Recording, input_backend
// Accessibility).
type Status struct {
	Installed  bool              `json:"installed"`
	Running    bool              `json:"running"`
	Ready      bool              `json:"ready"`
	Components map[string]string `json:"components"`
}

func (s Status) equal(o Status) bool {
	if s.Installed != o.Installed || s.Running != o.Running || s.Ready != o.Ready || len(s.Components) != len(o.Components) {
		return false
	}
	for k, v := range s.Components {
		if o.Components[k] != v {
			return false
		}
	}
	return true
}

// instance is one live controller: where it listens and how to reach it.
type instance struct {
	port   int
	token  string
	client *http.Client
}

type Supervisor struct {
	// Dir holds the cert, key, token and log; it is made 0700.
	Dir  string
	Logf func(string, ...any)
	// Port is tried first; any free loopback port when it is taken.
	Port int
	// LiveTimeout bounds the wait for /health/live after a start.
	LiveTimeout time.Duration
	// StopGrace is the wait between SIGTERM and SIGKILL.
	StopGrace time.Duration
	// Backoff is the wait before each consecutive restart; the last repeats.
	Backoff []time.Duration

	mu      sync.Mutex
	binary  string
	started bool
	wake    chan struct{}
	cur     *instance
	reason  string
	status  Status
}

func New(dir string, logf func(string, ...any)) *Supervisor {
	return &Supervisor{Dir: dir, Logf: logf, Port: DefaultPort}
}

func (s *Supervisor) defaults() {
	if s.Logf == nil {
		s.Logf = func(string, ...any) {}
	}
	if s.LiveTimeout <= 0 {
		s.LiveTimeout = 60 * time.Second
	}
	if s.StopGrace <= 0 {
		s.StopGrace = 5 * time.Second
	}
	if len(s.Backoff) == 0 {
		s.Backoff = defaultBackoff
	}
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	if s.reason == "" {
		s.reason = "not started"
	}
	if s.status.Components == nil {
		s.status.Components = map[string]string{}
	}
}

// Start supervises binary until ctx ends. Calling it again with the same
// binary does nothing; with another (a newer NOCA was provisioned) the
// running controller is replaced.
func (s *Supervisor) Start(ctx context.Context, wg *sync.WaitGroup, binary string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.defaults()
	if s.started && s.binary == binary {
		return
	}
	s.binary = binary
	if s.started {
		select {
		case s.wake <- struct{}{}:
		default:
		}
		return
	}
	s.started = true
	wg.Go(func() { s.run(ctx) })
}

func (s *Supervisor) currentBinary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.binary
}

func (s *Supervisor) setUp(inst *instance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = inst
	s.reason = ""
}

func (s *Supervisor) setDown(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil {
		s.cur.client.CloseIdleConnections()
	}
	s.cur = nil
	s.reason = reason
}

// current is the live controller, or why there is none.
func (s *Supervisor) current() (*instance, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil {
		if s.reason == "" {
			return nil, "not started"
		}
		return nil, s.reason
	}
	return s.cur, ""
}

func (s *Supervisor) run(ctx context.Context) {
	s.reapOrphan()
	attempt := 0
	for {
		bin := s.currentBinary()
		if !executable(bin) {
			s.setDown("the controller is not installed")
			s.Logf("desktop: controller missing at %s", bin)
			select {
			case <-ctx.Done():
				return
			case <-s.wake:
				continue
			}
		}
		began := time.Now()
		replaced, err := s.runOnce(ctx, bin)
		if ctx.Err() != nil {
			s.setDown("the agent is stopping")
			return
		}
		if replaced {
			attempt = 0
			continue
		}
		if time.Since(began) >= healthyRun {
			attempt = 0
		}
		delay := s.Backoff[min(attempt, len(s.Backoff)-1)]
		attempt++
		s.setDown(fmt.Sprintf("%v; restarting in %s", err, delay))
		s.Logf("desktop: %v; restarting in %s", err, delay)
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
			attempt = 0
		case <-time.After(delay):
		}
	}
}

// runOnce starts the controller and returns when it exits, when ctx ends,
// or with replaced set when Start named a new binary.
func (s *Supervisor) runOnce(ctx context.Context, bin string) (replaced bool, err error) {
	f, err := prepare(s.Dir)
	if err != nil {
		return false, fmt.Errorf("preparing %s: %w", s.Dir, err)
	}
	port, err := pickPort(s.Port)
	if err != nil {
		return false, fmt.Errorf("no free loopback port: %w", err)
	}
	lg, err := openLog(filepath.Join(s.Dir, logFile), maxLog)
	if err != nil {
		return false, err
	}
	defer lg.Close()

	cmd := exec.Command(bin)
	cmd.Dir = s.Dir
	cmd.Env = childEnv(port, f)
	cmd.Stdout, cmd.Stderr = lg, lg
	// A grandchild holding the log pipe must not keep Wait from returning.
	cmd.WaitDelay = 2 * time.Second
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("controller did not start: %w", err)
	}
	pid := cmd.Process.Pid
	_ = writePrivate(filepath.Join(s.Dir, pidFile), []byte(strconv.Itoa(pid)+"\n"))
	defer os.Remove(filepath.Join(s.Dir, pidFile))
	s.Logf("desktop: controller started (pid %d, 127.0.0.1:%d)", pid, port)
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		// The bootloader's own children go with it.
		kill(pid)
		exited <- err
	}()

	inst := &instance{port: port, token: f.value, client: newClient(f.pool)}
	s.mu.Lock()
	s.reason = "the controller is starting"
	s.mu.Unlock()

	deadline := time.NewTimer(s.LiveTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(livePoll)
	defer tick.Stop()
	for inst.live(ctx) != nil {
		select {
		case err := <-exited:
			return false, fmt.Errorf("controller exited before it was live (%s)", exitReason(err))
		case <-ctx.Done():
			s.stop(pid, exited)
			return false, ctx.Err()
		case <-s.wake:
			s.stop(pid, exited)
			s.Logf("desktop: replacing the controller with %s", s.currentBinary())
			return true, nil
		case <-deadline.C:
			s.stop(pid, exited)
			return false, fmt.Errorf("controller was not live after %s", s.LiveTimeout)
		case <-tick.C:
		}
	}
	s.setUp(inst)
	_ = writePrivate(filepath.Join(s.Dir, portFile), []byte(strconv.Itoa(port)+"\n"))
	defer os.Remove(filepath.Join(s.Dir, portFile))
	s.Logf("desktop: controller is live on 127.0.0.1:%d", port)

	select {
	case err := <-exited:
		return false, fmt.Errorf("controller exited (%s)", exitReason(err))
	case <-ctx.Done():
		s.setDown("the agent is stopping")
		s.stop(pid, exited)
		s.Logf("desktop: controller stopped")
		return false, ctx.Err()
	case <-s.wake:
		s.setDown("the controller is being replaced")
		s.stop(pid, exited)
		s.Logf("desktop: replacing the controller with %s", s.currentBinary())
		return true, nil
	}
}

func (s *Supervisor) stop(pid int, exited <-chan error) {
	terminate(pid)
	select {
	case <-exited:
	case <-time.After(s.StopGrace):
		s.Logf("desktop: controller ignored SIGTERM for %s; killing it", s.StopGrace)
		kill(pid)
		<-exited
	}
}

// reapOrphan stops a controller an earlier agent process left running when
// it was killed without a chance to stop it. The pid only counts while it
// still names the controller, so a reused pid is left alone.
func (s *Supervisor) reapOrphan() {
	raw, err := os.ReadFile(filepath.Join(s.Dir, pidFile))
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return
	}
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil || filepath.Base(strings.TrimSpace(string(out))) != Executable {
		return
	}
	s.Logf("desktop: stopping a controller left by an earlier run (pid %d)", pid)
	kill(pid)
}

func exitReason(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

func executable(p string) bool {
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

// childEnv passes only what the controller needs: a PyInstaller binary
// unpacks under TMPDIR, and the agent's own environment is no business of
// a screen controller.
func childEnv(port int, f *files) []string {
	env := []string{}
	for _, k := range []string{"HOME", "PATH", "TMPDIR", "USER", "LOGNAME", "LANG", "LC_ALL"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return append(env,
		"COMPUTER_INTERACTION_HOST=127.0.0.1",
		"COMPUTER_INTERACTION_PORT="+strconv.Itoa(port),
		"NOCA_SERVICE_AUTH_TOKEN_FILE="+f.token,
		"NOCA_SERVICE_TLS_CERT_FILE="+f.cert,
		"NOCA_SERVICE_TLS_KEY_FILE="+f.key,
	)
}

// newClient trusts only the cert the controller was started with and never
// goes through a proxy or follows a redirect.
func newClient(pool *x509.CertPool) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			TLSClientConfig:     &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConns:        4,
			IdleConnTimeout:     90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (inst *instance) url(p string) string {
	return "https://127.0.0.1:" + strconv.Itoa(inst.port) + p
}

func (inst *instance) get(ctx context.Context, p string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, inst.url(p), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+inst.token)
	return inst.client.Do(req)
}

func (inst *instance) live(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	resp, err := inst.get(ctx, "/health/live")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/health/live: HTTP %d", resp.StatusCode)
	}
	return nil
}

type readyBody struct {
	Data struct {
		Ready      bool `json:"ready"`
		Components []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"components"`
	} `json:"data"`
}

// ready reads /health/ready, which answers 503 with the same body while a
// component is unavailable.
func (inst *instance) ready(ctx context.Context) (bool, map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	resp, err := inst.get(ctx, "/health/ready")
	if err != nil {
		return false, nil, err
	}
	defer resp.Body.Close()
	var body readyBody
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return false, nil, fmt.Errorf("/health/ready: HTTP %d: %w", resp.StatusCode, err)
	}
	comps := map[string]string{}
	for _, c := range body.Data.Components {
		if c.Name != "" {
			comps[c.Name] = c.Status
		}
	}
	return body.Data.Ready && resp.StatusCode == http.StatusOK, comps, nil
}

// Refresh checks the controller's health now and reports whether the status
// changed since the last check, so the caller can tell Kanvas.
func (s *Supervisor) Refresh(ctx context.Context) bool {
	s.mu.Lock()
	s.defaults()
	inst := s.cur
	bin := s.binary
	s.mu.Unlock()

	st := Status{Installed: executable(bin), Components: map[string]string{}}
	if inst != nil && inst.live(ctx) == nil {
		st.Running = true
		ready, comps, err := inst.ready(ctx)
		if err == nil {
			st.Ready = ready
			st.Components = comps
		}
	}

	s.mu.Lock()
	prev := s.status
	s.status = st
	s.mu.Unlock()
	if st.equal(prev) {
		return false
	}
	if st.Running != prev.Running {
		s.Logf("desktop: controller health: running=%t", st.Running)
	}
	if st.Ready != prev.Ready || !mapsEqual(st.Components, prev.Components) {
		s.Logf("desktop: controller ready=%t (%s)", st.Ready, describe(st.Components))
	}
	return true
}

// Status is the result of the last Refresh.
func (s *Supervisor) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.defaults()
	out := s.status
	out.Components = make(map[string]string, len(s.status.Components))
	for k, v := range s.status.Components {
		out.Components[k] = v
	}
	return out
}

func mapsEqual(a, b map[string]string) bool {
	return Status{Components: a}.equal(Status{Components: b})
}

func describe(m map[string]string) string {
	if len(m) == 0 {
		return "no components reported"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + m[k]
	}
	return strings.Join(parts, " ")
}

// ErrNotRunning wraps every refusal made because there is no live controller.
var ErrNotRunning = errors.New("desktop worker is not running")
