package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bakaphp/kanvas-agent/internal/capabilities"
	"github.com/bakaphp/kanvas-agent/internal/desktop"
)

func TestDesktopInCapabilitiesAndRequestWhenNotRunning(t *testing.T) {
	a := &Agent{
		Desktop: desktop.New(t.TempDir(), nil),
		Capabilities: func(context.Context) map[string]any {
			return map[string]any{"workers": []capabilities.Worker{{Name: "shell", Available: true}}}
		},
	}
	a.defaults()
	raw, _ := json.Marshal(a.report(context.Background()))
	var caps struct {
		Workers []capabilities.Worker `json:"workers"`
		Desktop map[string]any        `json:"desktop"`
	}
	if err := json.Unmarshal(raw, &caps); err != nil {
		t.Fatal(err)
	}
	if len(caps.Workers) != 2 || caps.Workers[1] != (capabilities.Worker{Name: "desktop", Available: false}) {
		t.Errorf("workers = %+v", caps.Workers)
	}
	for _, k := range []string{"installed", "running", "ready", "components"} {
		if _, ok := caps.Desktop[k]; !ok {
			t.Errorf("desktop is missing %s: %s", k, raw)
		}
	}
	if caps.Desktop["running"] != false {
		t.Errorf("desktop = %v", caps.Desktop)
	}

	res := a.execute(context.Background(), cmd("d1", "desktop.request", map[string]any{"method": "GET", "path": "/screenshot/"}))
	if res.OK || res.Error == nil || !strings.HasPrefix(*res.Error, "desktop worker is not running: ") {
		t.Errorf("result = %+v", res)
	}
}

func TestDesktopRequestWithoutSupervisor(t *testing.T) {
	a := &Agent{Capabilities: func(context.Context) map[string]any { return map[string]any{} }}
	a.defaults()
	if _, ok := a.report(context.Background())["desktop"]; ok {
		t.Error("desktop reported without a supervisor")
	}
	res := a.execute(context.Background(), cmd("d2", "desktop.request", map[string]any{"method": "GET", "path": "/health/live"}))
	if res.OK || !strings.HasPrefix(*res.Error, "desktop worker is not running: ") {
		t.Errorf("result = %+v", res)
	}
}
