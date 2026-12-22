//go:build !windows

package desktop

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as a fake controller: the supervisor starts a
// script that re-executes it with this variable set.
const fakeEnv = "KANVAS_AGENT_FAKE_CONTROLLER"

func TestMain(m *testing.M) {
	if os.Getenv(fakeEnv) == "serve" {
		fakeController()
		return
	}
	os.Exit(m.Run())
}

// fakeController stands in for NOCA: it records its environment, serves
// TLS with the cert it was given and checks the bearer token.
func fakeController() {
	_ = os.WriteFile("fake-env.txt", []byte(strings.Join(os.Environ(), "\n")), 0o600)
	_ = os.WriteFile("fake-pid.txt", []byte(fmt.Sprint(os.Getpid())), 0o600)
	raw, err := os.ReadFile(os.Getenv("NOCA_SERVICE_AUTH_TOKEN_FILE"))
	if err != nil {
		os.Exit(2)
	}
	token := strings.TrimSpace(string(raw))
	mux := http.NewServeMux()
	mux.HandleFunc("/health/live", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/health/ready", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"ok":true,"data":{"ready":false,"components":[` +
			`{"name":"visual_adapter","status":"unavailable","detail":"screen recording"},` +
			`{"name":"input_backend","status":"unavailable"},{"name":"runtime","status":"ready"}]}}`))
	})
	addr := os.Getenv("COMPUTER_INTERACTION_HOST") + ":" + os.Getenv("COMPUTER_INTERACTION_PORT")
	fmt.Println("fake controller listening on", addr)
	err = http.ListenAndServeTLS(addr, os.Getenv("NOCA_SERVICE_TLS_CERT_FILE"), os.Getenv("NOCA_SERVICE_TLS_KEY_FILE"), mux)
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), Executable)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func fakeBinary(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return script(t, fmt.Sprintf("%s=serve exec %q", fakeEnv, self))
}

type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logs) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func perm(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestSupervisorStartsControllerAndReportsComponents(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "noca")
	l := &logs{}
	s := New(dir, l.logf)
	s.Port = 0
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	s.Start(ctx, &wg, fakeBinary(t))
	defer func() {
		cancel()
		wg.Wait()
	}()

	waitFor(t, "the controller to be live", func() bool { inst, _ := s.current(); return inst != nil })

	if p := perm(t, dir); p != 0o700 {
		t.Errorf("dir perm = %o", p)
	}
	for _, f := range []string{certFile, keyFile, tokenFile} {
		if p := perm(t, filepath.Join(dir, f)); p != 0o600 {
			t.Errorf("%s perm = %o", f, p)
		}
	}
	token, _ := os.ReadFile(filepath.Join(dir, tokenFile))
	if tok := strings.TrimSpace(string(token)); len(tok) != 64 || strings.Count(string(token), "\n") != 1 {
		t.Errorf("token file = %q", token)
	}
	certPEM, _ := os.ReadFile(filepath.Join(dir, certFile))
	block, _ := pem.Decode(certPEM)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if cert.Subject.CommonName != "localhost" || cert.VerifyHostname("127.0.0.1") != nil || cert.VerifyHostname("localhost") != nil {
		t.Errorf("cert names = %v %v %v", cert.Subject, cert.DNSNames, cert.IPAddresses)
	}
	if left := time.Until(cert.NotAfter); left < 360*24*time.Hour {
		t.Errorf("cert valid for %s", left)
	}

	rawEnv, _ := os.ReadFile(filepath.Join(dir, "fake-env.txt"))
	env := strings.Split(string(rawEnv), "\n")
	inst, _ := s.current()
	for _, want := range []string{
		"COMPUTER_INTERACTION_HOST=127.0.0.1",
		fmt.Sprintf("COMPUTER_INTERACTION_PORT=%d", inst.port),
		"NOCA_SERVICE_AUTH_TOKEN_FILE=" + filepath.Join(dir, tokenFile),
		"NOCA_SERVICE_TLS_CERT_FILE=" + filepath.Join(dir, certFile),
		"NOCA_SERVICE_TLS_KEY_FILE=" + filepath.Join(dir, keyFile),
		"HOME=" + os.Getenv("HOME"),
	} {
		if !contains(env, want) {
			t.Errorf("controller env is missing %s", want)
		}
	}
	if log, _ := os.ReadFile(filepath.Join(dir, logFile)); !strings.Contains(string(log), "fake controller listening") {
		t.Errorf("controller.log = %q", log)
	}

	if !s.Refresh(ctx) {
		t.Error("first refresh reported no change")
	}
	st := s.Status()
	if !st.Installed || !st.Running || st.Ready {
		t.Errorf("status = %+v", st)
	}
	if st.Components["visual_adapter"] != "unavailable" || st.Components["input_backend"] != "unavailable" || st.Components["runtime"] != "ready" {
		t.Errorf("components = %v", st.Components)
	}
	if s.Refresh(ctx) {
		t.Error("second refresh reported a change")
	}
	for _, line := range l.all() {
		if strings.Contains(line, strings.TrimSpace(string(token))) {
			t.Errorf("token logged: %s", line)
		}
	}

	pidRaw, _ := os.ReadFile(filepath.Join(dir, "fake-pid.txt"))
	var pid int
	fmt.Sscan(string(pidRaw), &pid)
	cancel()
	wg.Wait()
	if pid <= 0 || syscall.Kill(pid, 0) == nil {
		t.Errorf("controller pid %d still running after stop", pid)
	}
	if inst, _ := s.current(); inst != nil {
		t.Error("still current after stop")
	}
	if s.Refresh(context.Background()); s.Status().Running {
		t.Error("running after stop")
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestSupervisorRestartsWithBackoff(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "noca")
	starts := filepath.Join(t.TempDir(), "starts")
	l := &logs{}
	s := New(dir, l.logf)
	s.Port = 0
	s.Backoff = []time.Duration{10 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	s.Start(ctx, &wg, script(t, fmt.Sprintf("echo x >> %q; exit 3", starts)))

	waitFor(t, "four starts", func() bool {
		raw, _ := os.ReadFile(starts)
		return strings.Count(string(raw), "x") >= 4
	})
	cancel()
	wg.Wait()

	var delays []string
	for _, line := range l.all() {
		if _, after, ok := strings.Cut(line, "restarting in "); ok {
			delays = append(delays, after)
		}
	}
	if len(delays) < 3 || delays[0] != "10ms" || delays[1] != "50ms" || delays[2] != "100ms" {
		t.Errorf("restart delays = %v", delays)
	}
	if len(delays) > 3 && delays[3] != "100ms" {
		t.Errorf("backoff did not hold at its cap: %v", delays)
	}
	_, reason := s.current()
	if reason == "" {
		t.Error("no reason while down")
	}
}

func TestSupervisorWaitsForMissingBinary(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "noca"), nil)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	s.Start(ctx, &wg, filepath.Join(t.TempDir(), Executable))
	waitFor(t, "the missing reason", func() bool {
		_, reason := s.current()
		return strings.Contains(reason, "not installed")
	})
	cancel()
	wg.Wait()
	if _, err := os.Stat(filepath.Join(s.Dir, tokenFile)); err == nil {
		t.Error("prepared files for a binary that is not there")
	}
}

func TestPrepareKeepsValidCertAndRotatesToken(t *testing.T) {
	dir := t.TempDir()
	a, err := prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(a.cert)
	b, err := prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(b.cert)
	if string(before) != string(after) {
		t.Error("a valid cert was replaced")
	}
	if a.value == b.value {
		t.Error("token was not rotated")
	}
	// A cert that is about to expire is replaced.
	if err := os.WriteFile(b.cert, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(c.cert); !strings.Contains(string(raw), "BEGIN CERTIFICATE") {
		t.Errorf("cert not regenerated: %q", raw)
	}
	if p := perm(t, c.cert); p != 0o600 {
		t.Errorf("cert perm = %o", p)
	}
}

func TestCappedLogStartsOver(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.log")
	l, err := openLog(p, 100)
	if err != nil {
		t.Fatal(err)
	}
	for range 30 {
		if n, err := l.Write([]byte("0123456789")); n != 10 || err != nil {
			t.Fatalf("write = %d, %v", n, err)
		}
	}
	l.Close()
	fi, _ := os.Stat(p)
	if fi.Size() > 100 {
		t.Errorf("log is %d bytes, cap 100", fi.Size())
	}
}
