package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bakaphp/kanvas-agent/internal/agent"
	"github.com/bakaphp/kanvas-agent/internal/config"
	"github.com/bakaphp/kanvas-agent/internal/desktop"
)

const (
	appKey       = "app-key-1"
	userToken    = "user-token-secret"
	adminKey     = "admin-key-secret"
	password     = "hunter2 with spaces"
	machineToken = "machine-token-1"
	branch       = "branch-uuid-1"
)

type fakeKanvas struct {
	t           *testing.T
	enrollHdr   http.Header
	enrollBody  map[string]any
	loginVars   map[string]any
	loginErr    string
	enrollError string
}

func (f *fakeKanvas) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Kanvas-App") != appKey {
		f.t.Errorf("%s: X-Kanvas-App = %q", r.URL.Path, r.Header.Get("X-Kanvas-App"))
	}
	if r.Header.Get("Accept") != "application/json" || r.Header.Get("Content-Type") != "application/json" {
		f.t.Errorf("%s: Accept/Content-Type not JSON", r.URL.Path)
	}
	if r.Header.Get("User-Agent") != "kanvas-agent/"+agent.Version {
		f.t.Errorf("%s: User-Agent = %q", r.URL.Path, r.Header.Get("User-Agent"))
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/graphql":
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !strings.Contains(body.Query, "login(data: $data) { token }") {
			f.t.Errorf("unexpected query %q", body.Query)
		}
		f.loginVars = body.Variables
		if f.loginErr != "" {
			_, _ = w.Write([]byte(`{"errors":[{"message":"` + f.loginErr + `"}],"data":{"login":null}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"login":{"token":"` + userToken + `"}}}`))
	case "/v1/runner/enroll":
		if r.Method != http.MethodPost {
			f.t.Errorf("enroll method %s", r.Method)
		}
		f.enrollHdr = r.Header.Clone()
		_ = json.NewDecoder(r.Body).Decode(&f.enrollBody)
		if f.enrollError != "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"` + f.enrollError + `"}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"machine":{"uuid":"m-uuid","name":"build-box","scope":"personal","company":{"id":7,"name":"Acme"}},"token":"` + machineToken + `"}`))
	default:
		http.NotFound(w, r)
	}
}

func checkSavedConfig(t *testing.T, path, kanvasURL string) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("config mode = %o, want 600", st.Mode().Perm())
	}
	dst, _ := os.Stat(filepath.Dir(path))
	if dst.Mode().Perm() != 0o700 {
		t.Errorf("config dir mode = %o, want 700", dst.Mode().Perm())
	}
	raw, _ := os.ReadFile(path)
	for _, secret := range []string{userToken, adminKey, password, "me@example.com"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("config leaks %q", secret)
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := config.Config{Kanvas: kanvasURL, AppKey: appKey, MachineUUID: "m-uuid", MachineToken: machineToken, Name: "build-box", WorkspaceRoot: config.DefaultWorkspace()}
	if *cfg != want {
		t.Errorf("config = %+v, want %+v", *cfg, want)
	}
}

func TestLoginEnrollsWithUserToken(t *testing.T) {
	fake := &fakeKanvas{t: t}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	cfgPath := filepath.Join(t.TempDir(), "kanvas", "config.json")

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"login", "--app", appKey, "--kanvas", srv.URL + "/", "--location", branch, "--name", "build-box", "--config", cfgPath,
	}, strings.NewReader("me@example.com\n"+password+"\n"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}

	data := fake.loginVars["data"].(map[string]any)
	if data["email"] != "me@example.com" || data["password"] != password {
		t.Errorf("login variables = %v", data)
	}
	if got := fake.enrollHdr.Get("Authorization"); got != "Bearer "+userToken {
		t.Errorf("Authorization = %q", got)
	}
	if got := fake.enrollHdr.Get("X-Kanvas-Location"); got != branch {
		t.Errorf("X-Kanvas-Location = %q", got)
	}
	if fake.enrollHdr.Get("X-Kanvas-Key") != "" {
		t.Error("login must not send X-Kanvas-Key")
	}
	for _, k := range []string{"name", "hostname", "os", "arch", "agent_version"} {
		if fake.enrollBody[k] == nil || fake.enrollBody[k] == "" {
			t.Errorf("enroll body missing %s: %v", k, fake.enrollBody)
		}
	}
	if fake.enrollBody["name"] != "build-box" {
		t.Errorf("name = %v", fake.enrollBody["name"])
	}
	if !strings.Contains(stdout.String(), "Enrolled \"build-box\" into Acme (personal machine).\nRun: kanvas-agent install") {
		t.Errorf("stdout = %q", stdout.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), password) || strings.Contains(stdout.String()+stderr.String(), userToken) {
		t.Error("secret printed")
	}
	checkSavedConfig(t, cfgPath, srv.URL)
}

func TestLoginShowsGraphQLError(t *testing.T) {
	fake := &fakeKanvas{t: t, loginErr: "Invalid email or password."}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	cfgPath := filepath.Join(t.TempDir(), "config.json")

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"login", "--app", appKey, "--kanvas", srv.URL, "--config", cfgPath},
		strings.NewReader("me@example.com\nwrong\n"), &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "Invalid email or password.") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if fake.enrollHdr != nil {
		t.Error("enroll must not be called after a failed login")
	}
	if _, err := os.Stat(cfgPath); err == nil {
		t.Error("config written after a failed login")
	}
}

func TestEnrollWithAdminKey(t *testing.T) {
	fake := &fakeKanvas{t: t}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	cfgPath := filepath.Join(t.TempDir(), "nested", "config.json")

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"enroll", "--app", appKey, "--kanvas", srv.URL, "--location", branch, "--config", cfgPath,
	}, strings.NewReader(adminKey+"\n"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if got := fake.enrollHdr.Get("X-Kanvas-Key"); got != adminKey {
		t.Errorf("X-Kanvas-Key = %q", got)
	}
	if got := fake.enrollHdr.Get("X-Kanvas-Location"); got != branch {
		t.Errorf("X-Kanvas-Location = %q", got)
	}
	if fake.enrollHdr.Get("Authorization") != "" {
		t.Error("admin enroll must not send Authorization")
	}
	if fake.loginVars != nil {
		t.Error("admin enroll must not call /graphql")
	}
	host, _ := os.Hostname()
	if fake.enrollBody["name"] != host {
		t.Errorf("default name = %v, want hostname %q", fake.enrollBody["name"], host)
	}
	checkSavedConfig(t, cfgPath, srv.URL)
}

func TestEnrollRequiresLocation(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"enroll", "--app", appKey, "--config", filepath.Join(t.TempDir(), "c.json")},
		strings.NewReader(adminKey+"\n"), &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "--location is required") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}

func TestEnrollSurfacesKanvasMessage(t *testing.T) {
	fake := &fakeKanvas{t: t, enrollError: "Branch not found."}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"enroll", "--app", appKey, "--kanvas", srv.URL, "--location", branch, "--config", filepath.Join(t.TempDir(), "c.json"),
	}, strings.NewReader(adminKey+"\n"), &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "Branch not found.") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}

func TestStatusNeverPrintsToken(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(cfgPath, &config.Config{Kanvas: "https://k", AppKey: appKey, MachineUUID: "m-uuid", MachineToken: machineToken, Name: "box"}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"status", "--config", cfgPath}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), machineToken) || !strings.Contains(stdout.String(), "m-uuid") {
		t.Errorf("status = %q", stdout.String())
	}
}

func TestInstallRefusesWithoutEnrolledConfig(t *testing.T) {
	var stdout, stderr bytes.Buffer
	missing := filepath.Join(t.TempDir(), "config.json")
	if code := run(context.Background(), []string{"install", "--config", missing}, nil, &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(stderr.String(), "pass --app") {
		t.Errorf("stderr = %q", stderr.String())
	}
}

// installKanvas adds hello and readiness to fakeKanvas.
type installKanvas struct {
	fakeKanvas
	mu         sync.Mutex
	helloBody  map[string]any
	notOnline  int
	readyCalls int
}

func (f *installKanvas) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/runner/hello":
		if r.Header.Get("X-Kanvas-Machine-Token") != machineToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		_ = json.NewDecoder(r.Body).Decode(&f.helloBody)
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"machine":{"uuid":"m-uuid"},"heartbeat_seconds":30,"pusher":null,"workspace_root":"/x","provision":[]}`))
	case "/v1/runner/readiness":
		if r.Method != http.MethodGet || r.Header.Get("X-Kanvas-Machine-Token") != machineToken {
			f.t.Errorf("readiness %s token %q", r.Method, r.Header.Get("X-Kanvas-Machine-Token"))
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.readyCalls++
		if f.readyCalls <= f.notOnline {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"Machine is not online."}`))
			return
		}
		_, _ = w.Write([]byte(`{"ready":false,"problems":["opencode is not installed","no model key"]}`))
	default:
		f.fakeKanvas.ServeHTTP(w, r)
	}
}

func init() {
	collectCapabilities = func(context.Context) map[string]any { return map[string]any{"machine": map[string]any{}} }
}

func TestInstallEnrollsProvisionsAndReportsReadiness(t *testing.T) {
	fake := &installKanvas{fakeKanvas: fakeKanvas{t: t}, notOnline: 2}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	workspace := filepath.Join(dir, "ws")

	var installedWith []string
	oldInstall, oldEvery := installService, readinessEvery
	installService = func(_ io.Writer, binary, cfg string) error {
		installedWith = []string{binary, cfg}
		return nil
	}
	readinessEvery = 10 * time.Millisecond
	defer func() { installService, readinessEvery = oldInstall, oldEvery }()

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"install", "--admin", "--app", appKey, "--kanvas", srv.URL, "--location", branch, "--name", "build-box",
		"--config", cfgPath, "--workspace", workspace,
	}, strings.NewReader(adminKey+"\n"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if got := fake.enrollHdr.Get("X-Kanvas-Key"); got != adminKey {
		t.Errorf("X-Kanvas-Key = %q", got)
	}
	if fi, err := os.Stat(workspace); err != nil || !fi.IsDir() {
		t.Fatalf("workspace not created: %v", err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil || cfg.WorkspaceRoot != workspace {
		t.Fatalf("config = %+v, %v", cfg, err)
	}
	if fake.helloBody["workspace_root"] != workspace {
		t.Errorf("hello workspace_root = %v", fake.helloBody["workspace_root"])
	}
	caps, _ := fake.helloBody["capabilities"].(map[string]any)
	if caps["workspace_root"] != workspace || caps["installed"] == nil {
		t.Errorf("hello capabilities missing workspace_root/installed: %v", caps)
	}
	if len(installedWith) != 2 || installedWith[1] != cfgPath {
		t.Errorf("service installed with %v", installedWith)
	}
	if fake.readyCalls != 3 {
		t.Errorf("readiness called %d times, want 3", fake.readyCalls)
	}
	for _, want := range []string{"Enrolled \"build-box\"", "Workspace: " + workspace, "Not ready yet:\n  - opencode is not installed\n  - no model key\n"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("stdout missing %q:\n%s", want, stdout.String())
		}
	}
}

func TestInstallStillSucceedsWhenServiceNeverConnects(t *testing.T) {
	fake := &installKanvas{fakeKanvas: fakeKanvas{t: t}, notOnline: 1 << 30}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := config.Save(cfgPath, &config.Config{Kanvas: srv.URL, AppKey: appKey, MachineUUID: "m", MachineToken: machineToken, Name: "box"}); err != nil {
		t.Fatal(err)
	}
	oldInstall, oldEvery, oldTimeout := installService, readinessEvery, readinessTimeout
	installService = func(io.Writer, string, string) error { return nil }
	readinessEvery, readinessTimeout = 5*time.Millisecond, 30*time.Millisecond
	defer func() { installService, readinessEvery, readinessTimeout = oldInstall, oldEvery, oldTimeout }()

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"install", "--config", cfgPath, "--workspace", filepath.Join(dir, "ws")}, nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "has not connected yet") {
		t.Errorf("stdout = %q", stdout.String())
	}
}

func TestDesktopSetupRunsWithTheConfiguredWorkspace(t *testing.T) {
	var gotRoot string
	prev := newDesktopSetup
	newDesktopSetup = func(stdout io.Writer, root string, timeout time.Duration) *desktop.Setup {
		gotRoot = root
		return &desktop.Setup{Out: stdout, GOOS: "linux"}
	}
	defer func() { newDesktopSetup = prev }()
	cfgPath := filepath.Join(t.TempDir(), "agent.json")
	if err := os.WriteFile(cfgPath, []byte(`{"kanvas":"https://k","app_key":"a","machine_token":"t","workspace_root":"/srv/ws"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer

	if code := run(context.Background(), []string{"desktop", "setup", "--config", cfgPath}, nil, &out, &errOut); code != 0 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
	if gotRoot != "/srv/ws" || !strings.Contains(out.String(), "macOS-only") {
		t.Errorf("root = %q, out = %q", gotRoot, out.String())
	}
	if code := run(context.Background(), []string{"desktop"}, nil, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "desktop setup") {
		t.Errorf("bare desktop: code %d, %q", code, errOut.String())
	}
}
