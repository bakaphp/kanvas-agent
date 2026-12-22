// Package capabilities reports what a machine can do so Kanvas can pick a
// machine by ability. Names and versions only: never file contents, env vars,
// keys or history. Every probe is best effort and bounded; a missing tool is
// simply left out.
package capabilities

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/bakaphp/kanvas-agent/internal/commands"
)

const probeTimeout = 5 * time.Second

type Browser struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Path    string `json:"path"`
}

type NoteTaker struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
}

type Worker struct {
	Name      string `json:"name"`
	Available bool   `json:"available"`
}

// Collect runs every probe concurrently; the slowest one (simctl on a Mac
// with many runtimes) bounds the total.
func Collect(ctx context.Context) map[string]any {
	out := map[string]any{
		"workers": []Worker{{Name: "shell", Available: true}, {Name: "fs", Available: true}, {Name: "events", Available: true}},
	}
	var mu sync.Mutex
	set := func(key string, v any) {
		if v == nil {
			return
		}
		mu.Lock()
		out[key] = v
		mu.Unlock()
	}

	probes := map[string]func(context.Context) any{
		"machine":     machine,
		"xcode":       xcode,
		"android":     android,
		"browsers":    browsers,
		"shells":      shells,
		"dev_tools":   devTools,
		"note_takers": noteTakers,
	}
	var wg sync.WaitGroup
	for key, probe := range probes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { _ = recover() }()
			set(key, probe(ctx))
		}()
	}
	wg.Wait()

	if xc, ok := out["xcode"].(map[string]any); ok && xc["installed"] == true {
		set("simulators", simulators(ctx))
	}
	if sh := os.Getenv("SHELL"); sh != "" {
		out["default_shell"] = sh
	}
	return out
}

// run returns trimmed combined output, or false when the binary is missing,
// fails or exceeds the probe timeout.
func run(ctx context.Context, name string, args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = commands.Env()
	cmd.WaitDelay = time.Second
	b, err := cmd.CombinedOutput()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func machine(ctx context.Context) any {
	m := map[string]any{
		"os":   runtime.GOOS,
		"arch": runtime.GOARCH,
		"cpus": runtime.NumCPU(),
	}
	if h, err := os.Hostname(); err == nil {
		m["hostname"] = h
	}
	if v := osVersion(ctx); v != "" {
		m["os_version"] = v
	}
	if b := memoryBytes(ctx); b > 0 {
		m["memory_bytes"] = b
	}
	if home, err := os.UserHomeDir(); err == nil {
		if b := diskFree(home); b > 0 {
			m["disk_free_bytes"] = b
		}
	}
	return m
}

func osVersion(ctx context.Context) string {
	switch runtime.GOOS {
	case "darwin":
		v, _ := run(ctx, "sw_vers", "-productVersion")
		return v
	case "linux":
		f, err := os.Open("/etc/os-release")
		if err != nil {
			return ""
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if v, ok := strings.CutPrefix(sc.Text(), "PRETTY_NAME="); ok {
				return strings.Trim(v, `"`)
			}
		}
	}
	return ""
}

func shells(ctx context.Context) any {
	f, err := os.Open("/etc/shells")
	if err != nil {
		return nil
	}
	defer f.Close()
	list := []string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || !exists(line) {
			continue
		}
		list = append(list, line)
	}
	if len(list) == 0 {
		return nil
	}
	return list
}

var devToolProbes = map[string][]string{
	"git":      {"git", "--version"},
	"docker":   {"docker", "--version"},
	"node":     {"node", "--version"},
	"npm":      {"npm", "--version"},
	"php":      {"php", "--version"},
	"go":       {"go", "version"},
	"python3":  {"python3", "--version"},
	"java":     {"java", "--version"},
	"opencode": {"opencode", "--version"},
}

func devTools(ctx context.Context) any {
	tools := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for name, argv := range devToolProbes {
		path, ok := commands.LookPath(argv[0])
		if !ok || xcodeStub(ctx, path) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v, ok := run(ctx, path, argv[1:]...); ok && v != "" {
				mu.Lock()
				tools[name] = firstLine(v)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(tools) == 0 {
		return nil
	}
	return tools
}

func noteTakers(ctx context.Context) any {
	if runtime.GOOS != "darwin" {
		return nil
	}
	list := []NoteTaker{}
	for _, name := range []string{"Granola", "Fathom", "Otter"} {
		if exists(filepath.Join("/Applications", name+".app")) {
			list = append(list, NoteTaker{Name: name, Installed: true})
		}
	}
	if len(list) == 0 {
		return nil
	}
	return list
}

func browsers(ctx context.Context) any {
	list := []Browser{}
	switch runtime.GOOS {
	case "darwin":
		for _, name := range []string{"Google Chrome", "Chromium", "Safari", "Firefox", "Microsoft Edge", "Brave Browser"} {
			app := filepath.Join("/Applications", name+".app")
			if !exists(app) {
				continue
			}
			v, _ := run(ctx, "defaults", "read", filepath.Join(app, "Contents", "Info"), "CFBundleShortVersionString")
			list = append(list, Browser{Name: name, Version: v, Path: app})
		}
	case "linux":
		for _, bin := range []string{"google-chrome", "chromium", "chromium-browser", "firefox"} {
			path, ok := commands.LookPath(bin)
			if !ok {
				continue
			}
			v, _ := run(ctx, path, "--version")
			list = append(list, Browser{Name: bin, Version: firstLine(v), Path: path})
		}
	}
	if len(list) == 0 {
		return nil
	}
	return list
}

func android(ctx context.Context) any {
	root := os.Getenv("ANDROID_HOME")
	if root == "" {
		root = os.Getenv("ANDROID_SDK_ROOT")
	}
	if root == "" {
		if home, err := os.UserHomeDir(); err == nil {
			for _, p := range []string{filepath.Join(home, "Library", "Android", "sdk"), filepath.Join(home, "Android", "Sdk")} {
				if exists(p) {
					root = p
					break
				}
			}
		}
	}
	emulator := ""
	if root != "" && exists(filepath.Join(root, "emulator", "emulator")) {
		emulator = filepath.Join(root, "emulator", "emulator")
	} else if p, ok := commands.LookPath("emulator"); ok {
		emulator = p
	}
	if root == "" && emulator == "" {
		return nil
	}
	out := map[string]any{"emulators": []string{}}
	if root != "" {
		out["sdk_root"] = root
	}
	if emulator != "" {
		if v, ok := run(ctx, emulator, "-list-avds"); ok {
			avds := []string{}
			for _, line := range strings.Split(v, "\n") {
				// The emulator prints INFO/WARNING lines ahead of the AVD names.
				line = strings.TrimSpace(line)
				if line != "" && !strings.Contains(line, " ") && !strings.Contains(line, "|") {
					avds = append(avds, line)
				}
			}
			out["emulators"] = avds
		}
	}
	return out
}
