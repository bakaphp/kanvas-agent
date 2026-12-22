// Package agent is the run loop: hello, heartbeat, the doorbell, draining
// the command queue and posting results.
package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bakaphp/kanvas-agent/internal/capabilities"
	"github.com/bakaphp/kanvas-agent/internal/commands"
	"github.com/bakaphp/kanvas-agent/internal/desktop"
	"github.com/bakaphp/kanvas-agent/internal/kanvas"
	"github.com/bakaphp/kanvas-agent/internal/provision"
	"github.com/bakaphp/kanvas-agent/internal/pusher"
)

const Version = "0.3.0-beta"

const (
	maxConcurrent  = 8
	rememberedIDs  = 1000
	resultAttempts = 4
)

type Agent struct {
	Client *kanvas.Client
	Logger *log.Logger

	// PollInterval is the drain cadence when Kanvas offers no Pusher doorbell.
	PollInterval time.Duration
	// PusherEndpoint overrides the Pusher wss URL (tests).
	PusherEndpoint string
	// Capabilities defaults to capabilities.Collect.
	Capabilities func(context.Context) map[string]any
	// RetryDelay is the pause between result post attempts.
	RetryDelay time.Duration
	// WorkspaceRoot is where provisioned runtimes are installed; absolute.
	WorkspaceRoot string
	// Provision defaults to provision.Ensure.
	Provision func(ctx context.Context, root string, artifacts []provision.Artifact, progress func(string)) (map[string]string, error)
	// Desktop supervises NOCA's computer controller; Run makes one on macOS
	// when it is nil.
	Desktop *desktop.Supervisor

	mu           sync.Mutex
	installed    map[string]string
	provisioning atomic.Bool

	drainSignal chan struct{}
	sem         chan struct{}
	seen        *idRing
	inflight    sync.WaitGroup
	cancel      context.CancelCauseFunc
	events      *commands.Subscriptions
}

func MachineInfo() kanvas.MachineInfo {
	host, _ := os.Hostname()
	return kanvas.MachineInfo{
		Hostname:     host,
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		AgentVersion: Version,
	}
}

func (a *Agent) defaults() {
	if a.Logger == nil {
		a.Logger = log.New(os.Stderr, "", log.LstdFlags)
	}
	if a.Capabilities == nil {
		a.Capabilities = capabilities.Collect
	}
	if a.Provision == nil {
		a.Provision = provision.Ensure
	}
	a.mu.Lock()
	if a.installed == nil && a.WorkspaceRoot != "" {
		a.installed = provision.Installed(a.WorkspaceRoot)
	}
	a.mu.Unlock()
}

// report is the capabilities map plus the workspace and what provisioning
// has installed and verified there.
func (a *Agent) report(ctx context.Context) map[string]any {
	caps := a.Capabilities(ctx)
	if caps == nil {
		caps = map[string]any{}
	}
	if a.WorkspaceRoot != "" {
		caps["workspace_root"] = a.WorkspaceRoot
	}
	a.mu.Lock()
	installed := make(map[string]string, len(a.installed))
	for k, v := range a.installed {
		installed[k] = v
	}
	a.mu.Unlock()
	caps["installed"] = installed
	if a.Desktop != nil {
		a.Desktop.Refresh(ctx)
		st := a.Desktop.Status()
		caps["desktop"] = st
		worker := capabilities.Worker{Name: "desktop", Available: st.Running}
		if ws, ok := caps["workers"].([]capabilities.Worker); ok {
			caps["workers"] = append(slices.Clone(ws), worker)
		} else if _, ok := caps["workers"]; !ok {
			caps["workers"] = []capabilities.Worker{worker}
		}
	}
	return caps
}

// startDesktop supervises the controller once NOCA is installed; calling it
// again after provisioning picks up a newer version.
func (a *Agent) startDesktop(ctx context.Context, wg *sync.WaitGroup) {
	if a.Desktop == nil || a.WorkspaceRoot == "" {
		return
	}
	dir, ok := provision.Path(a.WorkspaceRoot, desktop.RuntimeName)
	if !ok {
		return
	}
	bin := filepath.Join(dir, desktop.Executable)
	if _, err := os.Stat(bin); err != nil {
		return
	}
	a.Desktop.Start(ctx, wg, bin)
}

// Setup is install's synchronous path: one hello, then provisioning with
// progress, returning what is installed.
func (a *Agent) Setup(ctx context.Context, progress func(string)) (map[string]string, error) {
	a.defaults()
	res, err := a.Client.Hello(ctx, a.helloRequest(ctx))
	if err != nil {
		return nil, err
	}
	a.noteWorkspace(res)
	if len(res.Provision) == 0 {
		return a.installedCopy(), nil
	}
	installed, err := a.Provision(ctx, a.WorkspaceRoot, res.Provision, progress)
	// Kanvas judges readiness on the last report, so it must not be the one
	// sent before the downloads.
	if a.setInstalled(installed) {
		if _, herr := a.Client.Hello(ctx, a.helloRequest(ctx)); herr != nil && err == nil {
			a.Logger.Printf("reporting installed runtimes failed: %v", herr)
		}
	}
	return installed, err
}

func (a *Agent) installedCopy() map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]string, len(a.installed))
	for k, v := range a.installed {
		out[k] = v
	}
	return out
}

// setInstalled merges a provisioning result and reports whether it changed
// what Kanvas was last told.
func (a *Agent) setInstalled(m map[string]string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.installed == nil {
		a.installed = map[string]string{}
	}
	changed := false
	for k, v := range m {
		if a.installed[k] != v {
			a.installed[k] = v
			changed = true
		}
	}
	return changed
}

func (a *Agent) noteWorkspace(res *kanvas.HelloResponse) {
	if res.WorkspaceRoot != "" && res.WorkspaceRoot != a.WorkspaceRoot {
		a.Logger.Printf("kanvas has workspace %s on record; using %s from the config", res.WorkspaceRoot, a.WorkspaceRoot)
	}
}

// provisionInBackground installs what hello listed without holding up
// commands, then says hello again so Kanvas sees what is installed. Only one
// runs at a time, however often hello is repeated.
func (a *Agent) provisionInBackground(ctx context.Context, wg *sync.WaitGroup, artifacts []provision.Artifact) {
	if len(artifacts) == 0 || a.WorkspaceRoot == "" || !a.provisioning.CompareAndSwap(false, true) {
		return
	}
	wg.Go(func() {
		defer a.provisioning.Store(false)
		installed, err := a.Provision(ctx, a.WorkspaceRoot, artifacts, func(s string) { a.Logger.Print("provision: " + s) })
		if err != nil && ctx.Err() == nil {
			a.Logger.Printf("provision failed: %v", err)
		}
		a.startDesktop(ctx, wg)
		if !a.setInstalled(installed) || ctx.Err() != nil {
			return
		}
		if _, err := a.Client.Hello(ctx, a.helloRequest(ctx)); err != nil {
			if !a.fatal(err) && ctx.Err() == nil {
				a.Logger.Printf("reporting installed runtimes failed: %v", err)
			}
		}
	})
}

func (a *Agent) helloRequest(ctx context.Context) kanvas.HelloRequest {
	return kanvas.HelloRequest{MachineInfo: MachineInfo(), WorkspaceRoot: a.WorkspaceRoot, Capabilities: a.report(ctx)}
}

// Run blocks until ctx is cancelled (returns nil) or the machine token is
// rejected (returns kanvas.ErrUnauthorized).
func (a *Agent) Run(parent context.Context) error {
	a.defaults()
	if a.PollInterval <= 0 {
		a.PollInterval = 2 * time.Second
	}
	if a.RetryDelay <= 0 {
		a.RetryDelay = time.Second
	}
	a.drainSignal = make(chan struct{}, 1)
	a.sem = make(chan struct{}, maxConcurrent)
	a.seen = newIDRing(rememberedIDs)
	a.events = &commands.Subscriptions{Sink: a.eventSink, Logf: a.Logger.Printf}
	if a.Desktop == nil && runtime.GOOS == "darwin" && a.WorkspaceRoot != "" {
		a.Desktop = desktop.New(filepath.Join(a.WorkspaceRoot, "noca"), a.Logger.Printf)
	}

	ctx, cancel := context.WithCancelCause(parent)
	a.cancel = cancel
	defer cancel(nil)

	hello, err := a.hello(ctx)
	if err != nil {
		return a.finish(ctx, err)
	}
	a.noteWorkspace(hello)
	interval := time.Duration(hello.HeartbeatSeconds) * time.Second
	if interval <= 0 {
		interval = 30 * time.Second
	}

	var loops sync.WaitGroup
	a.startDesktop(ctx, &loops)
	loops.Go(func() { a.drainLoop(ctx) })
	loops.Go(func() { a.heartbeatLoop(ctx, interval) })
	if hello.Pusher != nil {
		loops.Go(func() { a.doorbell(ctx, hello.Pusher) })
	} else {
		loops.Go(func() { a.pollLoop(ctx) })
	}
	a.provisionInBackground(ctx, &loops, hello.Provision)
	a.trigger()

	<-ctx.Done()
	loops.Wait()
	a.inflight.Wait()
	a.events.Wait()
	return a.finish(ctx, nil)
}

func (a *Agent) finish(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), kanvas.ErrUnauthorized) || errors.Is(err, kanvas.ErrUnauthorized) {
		return kanvas.ErrUnauthorized
	}
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// fatal stops the agent when an error means it can never work again.
func (a *Agent) fatal(err error) bool {
	if errors.Is(err, kanvas.ErrUnauthorized) {
		a.cancel(kanvas.ErrUnauthorized)
		return true
	}
	return false
}

// hello retries until it succeeds: a machine that boots before the network is
// up, or while Kanvas is deploying, must come online by itself.
func (a *Agent) hello(ctx context.Context) (*kanvas.HelloResponse, error) {
	req := a.helloRequest(ctx)
	backoff := time.Second
	for {
		res, err := a.Client.Hello(ctx, req)
		if err == nil {
			a.Logger.Printf("connected to %s (heartbeat %ds, doorbell %s)", a.Client.BaseURL, res.HeartbeatSeconds, doorbellKind(res.Pusher))
			return res, nil
		}
		if errors.Is(err, kanvas.ErrUnauthorized) {
			return nil, err
		}
		a.Logger.Printf("hello failed: %v; retrying in %s", err, backoff)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func doorbellKind(p *kanvas.PusherConfig) string {
	if p == nil {
		return "polling"
	}
	return "pusher"
}

func (a *Agent) trigger() {
	select {
	case a.drainSignal <- struct{}{}:
	default:
	}
}

func (a *Agent) heartbeatLoop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := a.Client.Heartbeat(ctx); err != nil {
				if a.fatal(err) {
					return
				}
				if ctx.Err() == nil {
					a.Logger.Printf("heartbeat failed: %v", err)
				}
			}
			// A missed doorbell must not leave a command waiting forever.
			a.trigger()
			// A permission granted in System Settings shows up here; Kanvas
			// learns it from a fresh hello.
			if a.Desktop != nil && a.Desktop.Refresh(ctx) {
				if _, err := a.Client.Hello(ctx, a.helloRequest(ctx)); err != nil && !a.fatal(err) && ctx.Err() == nil {
					a.Logger.Printf("reporting desktop status failed: %v", err)
				}
			}
		}
	}
}

func (a *Agent) pollLoop(ctx context.Context) {
	t := time.NewTicker(a.PollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.trigger()
		}
	}
}

func (a *Agent) doorbell(ctx context.Context, cfg *kanvas.PusherConfig) {
	c := &pusher.Client{
		Key:      cfg.Key,
		Cluster:  cfg.Cluster,
		Channel:  cfg.Channel,
		Event:    cfg.Event,
		Version:  Version,
		Endpoint: a.PusherEndpoint,
		Authorize: func(ctx context.Context, socketID, channel string) (string, error) {
			return a.Client.BroadcastAuth(ctx, cfg.AuthPath, socketID, channel)
		},
		OnSubscribed: a.trigger,
		OnEvent:      a.trigger,
		IsFatal:      func(err error) bool { return errors.Is(err, kanvas.ErrUnauthorized) },
		Logf:         a.Logger.Printf,
	}
	if err := c.Run(ctx); err != nil {
		a.fatal(err)
	}
}

func (a *Agent) drainLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.drainSignal:
			a.drain(ctx)
		}
	}
}

func (a *Agent) drain(ctx context.Context) {
	cmds, err := a.Client.Commands(ctx)
	if err != nil {
		if !a.fatal(err) && ctx.Err() == nil {
			a.Logger.Printf("fetch commands failed: %v", err)
		}
		return
	}
	for _, cmd := range cmds {
		if cmd.ID == "" || !a.seen.add(cmd.ID) {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case a.sem <- struct{}{}:
		}
		a.inflight.Go(func() {
			defer func() { <-a.sem }()
			a.handle(ctx, cmd)
		})
	}
}

func (a *Agent) handle(ctx context.Context, cmd kanvas.Command) {
	start := time.Now()
	res := a.execute(ctx, cmd)
	// Payloads and output are never logged: scripts carry git tokens and
	// passwords.
	a.Logger.Printf("command %s %s ok=%t in %s", cmd.ID, cmd.Type, res.OK, time.Since(start).Round(time.Millisecond))
	a.postResult(ctx, cmd.ID, res)
}

func (a *Agent) execute(ctx context.Context, cmd kanvas.Command) (res kanvas.Result) {
	defer func() {
		if r := recover(); r != nil {
			res = failure(fmt.Errorf("agent panic: %v", r))
		}
	}()
	var data any
	var err error
	switch cmd.Type {
	case "shell.exec":
		data, err = commands.Shell(ctx, cmd.Payload, cmd.TimeoutSeconds, a.chunkSink(cmd.ID))
	case "fs.read":
		data, err = commands.FSRead(cmd.Payload)
	case "fs.write":
		data, err = commands.FSWrite(cmd.Payload)
	case "events.subscribe":
		data, err = a.events.Subscribe(ctx, cmd.Payload)
	case "events.unsubscribe":
		data, err = a.events.Unsubscribe(cmd.Payload)
	case "desktop.request":
		data, err = a.desktopRequest(ctx, cmd.Payload)
	case "agent.ping":
		data = map[string]any{"pong": true, "agent_version": Version}
	case "agent.capabilities":
		data = a.report(ctx)
	default:
		err = fmt.Errorf("unknown command type %s", cmd.Type)
	}
	if err != nil {
		return failure(err)
	}
	return kanvas.Result{OK: true, Data: data}
}

func (a *Agent) desktopRequest(ctx context.Context, payload []byte) (any, error) {
	if a.Desktop == nil {
		reason := "only macOS is supported"
		if runtime.GOOS == "darwin" {
			reason = "the agent has no workspace"
		}
		return nil, fmt.Errorf("%w: %s", desktop.ErrNotRunning, reason)
	}
	return a.Desktop.Do(ctx, payload)
}

func (a *Agent) chunkSink(id string) commands.ChunkSink {
	return func(ctx context.Context, chunk []byte) error {
		err := a.Client.PostChunk(ctx, id, chunk)
		if errors.Is(err, kanvas.ErrGone) {
			return commands.ErrStreamGone
		}
		a.fatal(err)
		return err
	}
}

// eventSink treats a revoked machine like a 404: the subscription stops, and
// fatal stops the agent.
func (a *Agent) eventSink(ctx context.Context, id string, chunk []byte) error {
	err := a.Client.PostEvents(ctx, id, chunk)
	if errors.Is(err, kanvas.ErrGone) || a.fatal(err) {
		return commands.ErrStreamGone
	}
	return err
}

func failure(err error) kanvas.Result {
	msg := err.Error()
	return kanvas.Result{OK: false, Error: &msg}
}

func (a *Agent) postResult(ctx context.Context, id string, res kanvas.Result) {
	var err error
	for attempt := 1; attempt <= resultAttempts; attempt++ {
		err = a.Client.PostResult(ctx, id, res)
		switch {
		case err == nil:
			return
		case errors.Is(err, kanvas.ErrGone):
			a.Logger.Printf("command %s: kanvas stopped waiting; result dropped", id)
			return
		case a.fatal(err):
			return
		}
		if attempt < resultAttempts {
			select {
			case <-ctx.Done():
				return
			case <-time.After(a.RetryDelay):
			}
		}
	}
	a.Logger.Printf("command %s: posting result failed: %v", id, err)
}

// idRing remembers the last N command ids so a command handed out twice
// (a retry on the server, a doorbell racing a poll) never runs twice.
type idRing struct {
	mu    sync.Mutex
	ids   []string
	next  int
	index map[string]struct{}
}

func newIDRing(n int) *idRing {
	return &idRing{ids: make([]string, n), index: make(map[string]struct{}, n)}
}

func (r *idRing) add(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.index[id]; ok {
		return false
	}
	if old := r.ids[r.next]; old != "" {
		delete(r.index, old)
	}
	r.ids[r.next] = id
	r.index[id] = struct{}{}
	r.next = (r.next + 1) % len(r.ids)
	return true
}
