//go:build !windows

package desktop

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeCtl struct {
	mu       sync.Mutex
	states   []map[string]string // one per Ready call; the last repeats
	readyAt  int                 // Ready reports true from this call on (0 = never)
	calls    int
	shotErr  error
	shotDone bool
}

func (f *fakeCtl) Ready(context.Context) (bool, map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	st := f.states[min(f.calls, len(f.states))-1]
	return f.readyAt > 0 && f.calls >= f.readyAt, st, nil
}

func (f *fakeCtl) Screenshot(context.Context) error {
	f.shotDone = true
	return f.shotErr
}

type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
	// apps is what listing the processes returns; hang names the ones whose
	// window count never answers.
	apps []string
	hang map[string]bool
}

func (r *fakeRunner) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string{name}, args...))
	r.mu.Unlock()
	if name != "osascript" {
		return nil, nil
	}
	if args[len(args)-1] == listApps {
		return []byte(strings.Join(r.apps, "\n") + "\n"), nil
	}
	app := args[len(args)-1]
	if r.hang[app] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return []byte("1\n"), nil
}

func (r *fakeRunner) opened() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, c := range r.calls {
		if c[0] == "open" {
			out = append(out, c[1])
		}
	}
	return out
}

func newSetup(t *testing.T, ctl Controller, r *fakeRunner) (*Setup, *bytes.Buffer) {
	t.Helper()
	out := &bytes.Buffer{}
	return &Setup{
		Out:            out,
		GOOS:           "darwin",
		AgentPath:      "/Users/me/.kanvas/bin/kanvas-agent",
		ControllerPath: fakeBinary(t),
		Connect:        func() (Controller, error) { return ctl, nil },
		Run:            r.run,
		Interval:       time.Millisecond,
		Timeout:        time.Second,
		ProbeTimeout:   50 * time.Millisecond,
	}, out
}

var (
	missingBoth = map[string]string{"visual_adapter": "unavailable", "input_backend": "unavailable"}
	missingAX   = map[string]string{"visual_adapter": "available", "input_backend": "unavailable"}
	allGood     = map[string]string{"visual_adapter": "available", "input_backend": "available"}
)

func TestSetupIsMacOSOnly(t *testing.T) {
	r := &fakeRunner{}
	s, out := newSetup(t, &fakeCtl{}, r)
	s.GOOS = "linux"

	if err := s.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "macOS-only") || len(r.calls) != 0 {
		t.Errorf("out = %q, calls = %v", out, r.calls)
	}
}

func TestSetupWithoutTheControllerSaysKanvasMustTurnItOn(t *testing.T) {
	r := &fakeRunner{}
	s, _ := newSetup(t, &fakeCtl{}, r)
	s.ControllerPath = filepath.Join(t.TempDir(), "computer_controller")

	err := s.Execute(context.Background())
	if !errors.Is(err, ErrNotInstalled) || !strings.Contains(err.Error(), "kanvas:coding:desktop-worker") {
		t.Fatalf("err = %v", err)
	}
	if len(r.opened()) != 0 {
		t.Errorf("opened Settings anyway: %v", r.opened())
	}
}

func TestSetupOpensBothPanesWaitsAndSaysEachChangeOnce(t *testing.T) {
	r := &fakeRunner{}
	ctl := &fakeCtl{states: []map[string]string{missingBoth, missingBoth, missingAX, missingAX, allGood}, readyAt: 5}
	s, out := newSetup(t, ctl, r)

	if err := s.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.opened(); len(got) != 2 || got[0] != screenRecordingPane || got[1] != accessibilityPane {
		t.Errorf("opened = %v", got)
	}
	text := out.String()
	for _, want := range []string{s.AgentPath, s.ControllerPath, "BOTH", "Desktop control is ready."} {
		if !strings.Contains(text, want) {
			t.Errorf("output lacks %q:\n%s", want, text)
		}
	}
	if n := strings.Count(text, "input_backend: unavailable (Accessibility)"); n != 2 {
		t.Errorf("each change once: input_backend unavailable printed %d times (two distinct states):\n%s", n, text)
	}
	if n := strings.Count(text, "visual_adapter: unavailable (Screen Recording)"); n != 1 {
		t.Errorf("visual_adapter unavailable printed %d times:\n%s", n, text)
	}
	if !ctl.shotDone {
		t.Error("no screenshot taken to prove capture")
	}
}

func TestSetupTimesOutNamingWhatIsMissing(t *testing.T) {
	r := &fakeRunner{}
	s, _ := newSetup(t, &fakeCtl{states: []map[string]string{missingAX}}, r)
	s.Timeout = 20 * time.Millisecond

	err := s.Execute(context.Background())
	if err == nil || !strings.Contains(err.Error(), "still missing Accessibility (unavailable)") {
		t.Fatalf("err = %v", err)
	}
}

func TestSetupSaysTheServiceMustRunWhenTheControllerIsUnreachable(t *testing.T) {
	r := &fakeRunner{}
	s, out := newSetup(t, nil, r)
	s.Connect = func() (Controller, error) { return nil, ErrNotRunning }
	s.Timeout = 20 * time.Millisecond

	if err := s.Execute(context.Background()); err == nil {
		t.Fatal("expected a timeout")
	}
	if n := strings.Count(out.String(), "kanvas-agent service-status"); n != 1 {
		t.Errorf("said %d times:\n%s", n, out)
	}
}

func TestAScreenshotInternalErrorNamesTheAppThatHangs(t *testing.T) {
	r := &fakeRunner{
		apps: []string{"Finder", "Kiro CLI Web Content", "Word", "Finder"},
		hang: map[string]bool{"Kiro CLI Web Content": true},
	}
	ctl := &fakeCtl{
		states:  []map[string]string{allGood},
		readyAt: 1,
		shotErr: &ControllerError{Code: "internal_error", Message: "SchedulerRejected: deadline exceeded"},
	}
	s, _ := newSetup(t, ctl, r)

	err := s.Execute(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Kiro CLI Web Content") || strings.Contains(err.Error(), "Word") {
		t.Fatalf("err = %v", err)
	}
}

func TestAnotherScreenshotErrorIsReportedAsIs(t *testing.T) {
	r := &fakeRunner{}
	ctl := &fakeCtl{states: []map[string]string{allGood}, readyAt: 1, shotErr: &ControllerError{Code: "permission_denied", Message: "no"}}
	s, _ := newSetup(t, ctl, r)

	err := s.Execute(context.Background())
	if err == nil || !strings.Contains(err.Error(), "permission_denied") {
		t.Fatalf("err = %v", err)
	}
	for _, c := range r.calls {
		if c[0] == "osascript" {
			t.Fatalf("probed apps for an unrelated error: %v", c)
		}
	}
}

func localFor(t *testing.T, h http.HandlerFunc) *Local {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	return &Local{inst: &instance{port: port, token: "tok", client: srv.Client()}}
}

func TestLocalScreenshotUsesThePrimaryDisplay(t *testing.T) {
	var asked string
	l := localFor(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/screenshot/screen":
			_, _ = w.Write([]byte(`{"ok":true,"data":{"displays":[{"display_id":7},{"display_id":9,"primary":true}]}}`))
		case "/screenshot/":
			asked = r.URL.RawQuery
			_, _ = w.Write([]byte(`{"ok":true,"data":{"state":{"header":{"state_id":"st_1"}}}}`))
		}
	})

	if err := l.Screenshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if asked != "display_id=9&media_type=image%2Fjpeg" {
		t.Errorf("query = %q", asked)
	}
}

func TestLocalScreenshotReturnsTheControllersError(t *testing.T) {
	l := localFor(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"internal_error","message":"SchedulerRejected"}}`))
	})

	var ce *ControllerError
	err := l.Screenshot(context.Background())
	if !errors.As(err, &ce) || !ce.blocksCapture() {
		t.Fatalf("err = %v", err)
	}
}

func TestConnectFindsTheLiveControllerAndForgetsItWhenStopped(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "noca")
	if _, err := Connect(dir); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("before start: %v", err)
	}
	s := New(dir, (&logs{}).logf)
	s.Port = 0
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	s.Start(ctx, &wg, fakeBinary(t))

	waitFor(t, "the port file", func() bool { _, err := os.Stat(filepath.Join(dir, portFile)); return err == nil })
	l, err := Connect(dir)
	if err != nil {
		t.Fatal(err)
	}
	ready, comps, err := l.Ready(context.Background())
	if err != nil || ready || comps["visual_adapter"] != "unavailable" {
		t.Errorf("ready=%t comps=%v err=%v", ready, comps, err)
	}

	cancel()
	wg.Wait()
	if _, err := os.Stat(filepath.Join(dir, portFile)); !os.IsNotExist(err) {
		t.Errorf("port file left after stop: %v", err)
	}
}
