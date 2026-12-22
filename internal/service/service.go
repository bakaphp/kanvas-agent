// Package service installs the agent as a per-user service: a launchd
// LaunchAgent on macOS, a systemd user unit on Linux.
package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	Label    = "dev.kanvas.agent"
	UnitName = "kanvas-agent"
	// launchd starts agents with a bare PATH; Homebrew's tools must be found.
	launchdPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
)

var ErrUnsupported = errors.New("running as a service is not supported yet on this OS")

// Spec is what the service runs: <Binary> run --config <Config>.
type Spec struct {
	Binary string
	Config string
	Home   string
}

func (s Spec) args() []string {
	return []string{s.Binary, "run", "--config", s.Config}
}

func PlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
}

func UnitPath(home string) string {
	return filepath.Join(home, ".config", "systemd", "user", UnitName+".service")
}

func LogPath(home string) string {
	return filepath.Join(home, "Library", "Logs", "kanvas-agent.log")
}

func Plist(s Spec) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + Label + `</string>
	<key>ProgramArguments</key>
	<array>
`)
	for _, a := range s.args() {
		b.WriteString("\t\t<string>" + xmlEscape(a) + "</string>\n")
	}
	logPath := xmlEscape(LogPath(s.Home))
	b.WriteString(`	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>StandardOutPath</key>
	<string>` + logPath + `</string>
	<key>StandardErrorPath</key>
	<string>` + logPath + `</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>` + launchdPath + `</string>
	</dict>
</dict>
</plist>
`)
	return b.String()
}

func Unit(s Spec) string {
	quoted := make([]string, 0, 4)
	for _, a := range s.args() {
		quoted = append(quoted, systemdQuote(a))
	}
	return `[Unit]
Description=Kanvas agent

[Service]
ExecStart=` + strings.Join(quoted, " ") + `
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
`
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// systemd splits ExecStart on spaces and expands % specifiers, so a path
// under "/Users/Jane Doe" or containing % must be quoted and escaped.
func systemdQuote(s string) string {
	s = strings.ReplaceAll(s, "%", "%%")
	if !strings.ContainsAny(s, " \t\"'\\") {
		return s
	}
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

// Runner runs launchctl/systemctl; tests replace it.
type Runner interface {
	Run(name string, args ...string) (string, error)
}

type ExecRunner struct{}

func (ExecRunner) Run(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return string(out), err
}

type Manager struct {
	GOOS   string
	Home   string
	UID    int
	Runner Runner
	Out    io.Writer
	// Sleep defaults to time.Sleep.
	Sleep func(time.Duration)
}

func (m *Manager) domain() string { return "gui/" + strconv.Itoa(m.UID) }

func (m *Manager) target() string { return m.domain() + "/" + Label }

func (m *Manager) run(name string, args ...string) error {
	out, err := m.Runner.Run(name, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(out))
	}
	return nil
}

func (m *Manager) Install(binary, config string) error {
	s := Spec{Binary: binary, Config: config, Home: m.Home}
	switch m.GOOS {
	case "darwin":
		return m.installLaunchd(s)
	case "linux":
		return m.installSystemd(s)
	default:
		return ErrUnsupported
	}
}

func (m *Manager) installLaunchd(s Spec) error {
	path := PlistPath(m.Home)
	if err := writeFile(path, Plist(s)); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(LogPath(m.Home)), 0o755); err != nil {
		return err
	}
	_, _ = m.Runner.Run("launchctl", "bootout", m.target())
	// bootout returns before launchd has fully unloaded the old job, and a
	// bootstrap in that window fails with "Input/output error".
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			m.sleep(time.Second)
		}
		if err = m.run("launchctl", "bootstrap", m.domain(), path); err == nil {
			break
		}
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(m.Out, "Installed %s and started it.\nLogs: %s\n", path, LogPath(m.Home))
	return nil
}

func (m *Manager) installSystemd(s Spec) error {
	path := UnitPath(m.Home)
	if err := writeFile(path, Unit(s)); err != nil {
		return err
	}
	// restart rather than start so a reinstall picks up a new binary or config.
	for _, args := range [][]string{
		{"--user", "daemon-reload"},
		{"--user", "enable", UnitName},
		{"--user", "restart", UnitName},
	} {
		if err := m.run("systemctl", args...); err != nil {
			return err
		}
	}
	fmt.Fprintf(m.Out, "Installed %s and started it.\nLogs: journalctl --user -u %s\n", path, UnitName)
	fmt.Fprintln(m.Out, "To keep it running after you log out: loginctl enable-linger $USER")
	return nil
}

func (m *Manager) Uninstall() error {
	switch m.GOOS {
	case "darwin":
		_, _ = m.Runner.Run("launchctl", "bootout", m.target())
		return m.remove(PlistPath(m.Home))
	case "linux":
		_, _ = m.Runner.Run("systemctl", "--user", "disable", "--now", UnitName)
		if err := m.remove(UnitPath(m.Home)); err != nil {
			return err
		}
		return m.run("systemctl", "--user", "daemon-reload")
	default:
		return ErrUnsupported
	}
}

func (m *Manager) remove(path string) error {
	err := os.Remove(path)
	switch {
	case err == nil:
		fmt.Fprintf(m.Out, "Stopped the service and removed %s.\n", path)
	case errors.Is(err, os.ErrNotExist):
		fmt.Fprintf(m.Out, "No service installed (%s does not exist).\n", path)
	default:
		return err
	}
	return nil
}

func (m *Manager) Status() error {
	var path string
	switch m.GOOS {
	case "darwin":
		path = PlistPath(m.Home)
	case "linux":
		path = UnitPath(m.Home)
	default:
		return ErrUnsupported
	}
	if _, err := os.Stat(path); err == nil {
		fmt.Fprintf(m.Out, "Service file: %s\n", path)
	} else {
		fmt.Fprintf(m.Out, "Service file: not installed (%s)\n", path)
	}
	if m.GOOS == "darwin" {
		out, err := m.Runner.Run("launchctl", "print", m.target())
		if err != nil {
			fmt.Fprintln(m.Out, "launchd:      not loaded")
			return nil
		}
		for _, line := range launchdSummary(out) {
			fmt.Fprintf(m.Out, "launchd:      %s\n", line)
		}
		return nil
	}
	// is-active exits non-zero when the unit is not running; its output
	// ("inactive", "failed") is still the answer.
	out, _ := m.Runner.Run("systemctl", "--user", "is-active", UnitName)
	fmt.Fprintf(m.Out, "systemd:      %s\n", strings.TrimSpace(out))
	return nil
}

// launchdSummary keeps the job's own state, pid and last exit code from
// `launchctl print`; deeper-indented lines belong to nested sections.
func launchdSummary(out string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "\t\t") {
			continue
		}
		line = strings.TrimSpace(line)
		for _, key := range []string{"state = ", "pid = ", "last exit code = "} {
			if strings.HasPrefix(line, key) {
				lines = append(lines, line)
			}
		}
	}
	return lines
}

func (m *Manager) sleep(d time.Duration) {
	if m.Sleep != nil {
		m.Sleep(d)
		return
	}
	time.Sleep(d)
}

func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}
