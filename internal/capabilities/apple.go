package capabilities

import (
	"context"
	"encoding/json"
	"runtime"
	"strconv"
	"strings"
)

// On a Mac without the Command Line Tools, /usr/bin/git, python3 and friends
// are stubs that pop an install dialog. Probing them on a headless machine
// would hang the probe or leave a dialog on screen, so skip them.
func xcodeStub(ctx context.Context, path string) bool {
	if runtime.GOOS != "darwin" || !strings.HasPrefix(path, "/usr/bin/") {
		return false
	}
	switch path {
	case "/usr/bin/git", "/usr/bin/python3", "/usr/bin/java":
	default:
		return false
	}
	if path == "/usr/bin/java" {
		_, ok := run(ctx, "/usr/libexec/java_home")
		return !ok
	}
	_, ok := run(ctx, "xcode-select", "-p")
	return !ok
}

func memoryBytes(ctx context.Context) int64 {
	switch runtime.GOOS {
	case "darwin":
		v, ok := run(ctx, "sysctl", "-n", "hw.memsize")
		if !ok {
			return 0
		}
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	case "linux":
		return linuxMemTotal()
	}
	return 0
}

func xcode(ctx context.Context) any {
	if runtime.GOOS != "darwin" {
		return nil
	}
	out := map[string]any{"installed": false}
	if p, ok := run(ctx, "xcode-select", "-p"); ok {
		out["active_path"] = p
	}
	v, ok := run(ctx, "xcodebuild", "-version")
	if !ok {
		return out
	}
	out["installed"] = true
	for _, line := range strings.Split(v, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Xcode ") {
			out["version"] = line
		}
		if b, ok := strings.CutPrefix(line, "Build version "); ok {
			out["build"] = b
		}
	}
	return out
}

type simRuntime struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	Identifier string `json:"identifier"`
	Available  bool   `json:"available"`
}

type simDevice struct {
	Name    string `json:"name"`
	UDID    string `json:"udid"`
	State   string `json:"state"`
	Runtime string `json:"runtime"`
}

func simulators(ctx context.Context) any {
	out := map[string]any{}
	if raw, ok := run(ctx, "xcrun", "simctl", "list", "runtimes", "-j"); ok {
		var parsed struct {
			Runtimes []struct {
				Name        string `json:"name"`
				Version     string `json:"version"`
				Identifier  string `json:"identifier"`
				IsAvailable bool   `json:"isAvailable"`
			} `json:"runtimes"`
		}
		if json.Unmarshal([]byte(raw), &parsed) == nil {
			list := []simRuntime{}
			for _, r := range parsed.Runtimes {
				list = append(list, simRuntime{Name: r.Name, Version: r.Version, Identifier: r.Identifier, Available: r.IsAvailable})
			}
			out["runtimes"] = list
		}
	}
	if raw, ok := run(ctx, "xcrun", "simctl", "list", "devices", "-j"); ok {
		var parsed struct {
			Devices map[string][]struct {
				Name        string `json:"name"`
				UDID        string `json:"udid"`
				State       string `json:"state"`
				IsAvailable bool   `json:"isAvailable"`
			} `json:"devices"`
		}
		if json.Unmarshal([]byte(raw), &parsed) == nil {
			list := []simDevice{}
			for rt, devices := range parsed.Devices {
				for _, d := range devices {
					// Devices of a deleted runtime still list; they can't boot.
					if !d.IsAvailable {
						continue
					}
					list = append(list, simDevice{Name: d.Name, UDID: d.UDID, State: d.State, Runtime: rt})
				}
			}
			out["devices"] = list
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
