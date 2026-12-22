package commands

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Env is the agent's environment with Homebrew's bin dirs in front of PATH.
// A launchd/systemd service starts with a bare PATH, so without this git,
// node or xcodegen installed by Homebrew would be "not found".
func Env() []string {
	env := os.Environ()
	extra := []string{}
	for _, dir := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			extra = append(extra, dir)
		}
	}
	if len(extra) == 0 || runtime.GOOS == "windows" {
		return env
	}
	sep := string(os.PathListSeparator)
	for i, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			env[i] = "PATH=" + strings.Join(extra, sep) + sep + strings.TrimPrefix(kv, "PATH=")
			return env
		}
	}
	return append(env, "PATH="+strings.Join(extra, sep))
}

// PathFromEnv returns the PATH value of env, for looking up binaries the
// same way a script would.
func PathFromEnv(env []string) string {
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			return strings.TrimPrefix(kv, "PATH=")
		}
	}
	return ""
}

// LookPath finds a binary on the augmented PATH.
func LookPath(name string) (string, bool) {
	for _, dir := range filepath.SplitList(PathFromEnv(Env())) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, true
		}
	}
	return "", false
}

func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return "."
}

// ResolvePath expands ~ and makes relative paths relative to the user's home,
// which is where Kanvas's SSH pipeline expects to land.
func ResolvePath(p string) string {
	home := homeDir()
	switch {
	case p == "~":
		return home
	case strings.HasPrefix(p, "~/"):
		return filepath.Join(home, p[2:])
	case filepath.IsAbs(p):
		return filepath.Clean(p)
	default:
		return filepath.Join(home, p)
	}
}
