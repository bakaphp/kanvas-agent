package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

type fakeRunner struct {
	calls []string
	fail  map[string]int
	out   map[string]string
}

func (f *fakeRunner) Run(name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	if f.fail[call] > 0 {
		f.fail[call]--
		return f.out[call], errors.New("exit status 5")
	}
	return f.out[call], nil
}

func TestPlist(t *testing.T) {
	p := Plist(Spec{Binary: "/opt/kanvas/kanvas-agent", Config: "/Users/a&b/.kanvas-agent/config.json", Home: "/Users/a&b"})
	for _, want := range []string{
		"<key>Label</key>\n\t<string>dev.kanvas.agent</string>",
		"<string>/opt/kanvas/kanvas-agent</string>\n\t\t<string>run</string>\n\t\t<string>--config</string>\n\t\t<string>/Users/a&amp;b/.kanvas-agent/config.json</string>",
		"<key>RunAtLoad</key>\n\t<true/>",
		"<key>KeepAlive</key>\n\t<true/>",
		// The desktop worker's screen capture (ScreenCaptureKit) refuses a background-spawned process.
		"<key>ProcessType</key>\n\t<string>Interactive</string>",
		"<key>StandardOutPath</key>\n\t<string>/Users/a&amp;b/Library/Logs/kanvas-agent.log</string>",
		"<key>StandardErrorPath</key>\n\t<string>/Users/a&amp;b/Library/Logs/kanvas-agent.log</string>",
		"<key>PATH</key>\n\t\t<string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("plist missing %q:\n%s", want, p)
		}
	}
	d := xml.NewDecoder(strings.NewReader(p))
	for {
		if _, err := d.Token(); err != nil {
			if err != io.EOF {
				t.Errorf("plist is not valid XML: %v", err)
			}
			break
		}
	}
}

func TestUnit(t *testing.T) {
	u := Unit(Spec{Binary: "/usr/local/bin/kanvas-agent", Config: "/home/jane doe/100%/config.json", Home: "/home/jane doe"})
	for _, want := range []string{
		`ExecStart=/usr/local/bin/kanvas-agent run --config "/home/jane doe/100%%/config.json"`,
		"Restart=always\n",
		"RestartSec=5\n",
		"[Install]\nWantedBy=default.target\n",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("unit missing %q:\n%s", want, u)
		}
	}
}

func TestInstallLaunchdRetriesBootstrap(t *testing.T) {
	home := t.TempDir()
	r := &fakeRunner{fail: map[string]int{
		"launchctl bootout gui/501/dev.kanvas.agent":     1,
		"launchctl bootstrap gui/501 " + PlistPath(home): 1,
	}}
	var out bytes.Buffer
	m := &Manager{GOOS: "darwin", Home: home, UID: 501, Runner: r, Out: &out, Sleep: func(time.Duration) {}}
	if err := m.Install("/bin/kanvas-agent", "/cfg.json"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"launchctl bootout gui/501/dev.kanvas.agent",
		"launchctl bootstrap gui/501 " + PlistPath(home),
		"launchctl bootstrap gui/501 " + PlistPath(home),
	}
	if strings.Join(r.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls = %q", r.calls)
	}
	raw, err := os.ReadFile(PlistPath(home))
	if err != nil || string(raw) != Plist(Spec{Binary: "/bin/kanvas-agent", Config: "/cfg.json", Home: home}) {
		t.Errorf("plist not written: %v", err)
	}
	if _, err := os.Stat(home + "/Library/Logs"); err != nil {
		t.Errorf("log dir: %v", err)
	}
}

func TestInstallAndUninstallSystemd(t *testing.T) {
	home := t.TempDir()
	r := &fakeRunner{}
	var out bytes.Buffer
	m := &Manager{GOOS: "linux", Home: home, Runner: r, Out: &out}
	if err := m.Install("/bin/kanvas-agent", "/cfg.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(UnitPath(home)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "loginctl enable-linger") {
		t.Errorf("no linger hint: %s", out.String())
	}
	if err := m.Uninstall(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(UnitPath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unit still there: %v", err)
	}
	want := []string{
		"systemctl --user daemon-reload",
		"systemctl --user enable kanvas-agent",
		"systemctl --user restart kanvas-agent",
		"systemctl --user disable --now kanvas-agent",
		"systemctl --user daemon-reload",
	}
	if strings.Join(r.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls = %q", r.calls)
	}
}

func TestUninstallLaunchd(t *testing.T) {
	home := t.TempDir()
	if err := writeFile(PlistPath(home), "x"); err != nil {
		t.Fatal(err)
	}
	r := &fakeRunner{}
	var out bytes.Buffer
	m := &Manager{GOOS: "darwin", Home: home, UID: 501, Runner: r, Out: &out}
	if err := m.Uninstall(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(PlistPath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("plist still there: %v", err)
	}
	if len(r.calls) != 1 || r.calls[0] != "launchctl bootout gui/501/dev.kanvas.agent" {
		t.Errorf("calls = %q", r.calls)
	}
}

func TestStatusLaunchd(t *testing.T) {
	home := t.TempDir()
	r := &fakeRunner{out: map[string]string{
		"launchctl print gui/501/dev.kanvas.agent": "gui/501/dev.kanvas.agent = {\n\tactive count = 1\n\tstate = running\n\tprogram = /bin/kanvas-agent\n\tpid = 4242\n\tendpoints = {\n\t\tstate = active\n\t}\n\tlast exit code = (never exited)\n}\n",
	}}
	var out bytes.Buffer
	m := &Manager{GOOS: "darwin", Home: home, UID: 501, Runner: r, Out: &out}
	if err := m.Status(); err != nil {
		t.Fatal(err)
	}
	want := "Service file: not installed (" + PlistPath(home) + ")\n" +
		"launchd:      state = running\n" +
		"launchd:      pid = 4242\n" +
		"launchd:      last exit code = (never exited)\n"
	if out.String() != want {
		t.Errorf("status =\n%s", out.String())
	}
}

func TestStatusSystemdInactive(t *testing.T) {
	home := t.TempDir()
	r := &fakeRunner{
		fail: map[string]int{"systemctl --user is-active kanvas-agent": 1},
		out:  map[string]string{"systemctl --user is-active kanvas-agent": "inactive\n"},
	}
	var out bytes.Buffer
	m := &Manager{GOOS: "linux", Home: home, Runner: r, Out: &out}
	if err := m.Status(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out.String(), "systemd:      inactive\n") {
		t.Errorf("status =\n%s", out.String())
	}
}

func TestWindowsUnsupported(t *testing.T) {
	m := &Manager{GOOS: "windows", Home: t.TempDir(), Runner: &fakeRunner{}, Out: &bytes.Buffer{}}
	if err := m.Install("a", "b"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("install err = %v", err)
	}
	if err := m.Uninstall(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("uninstall err = %v", err)
	}
}
