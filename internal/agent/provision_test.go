package agent

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bakaphp/kanvas-agent/internal/kanvas"
	"github.com/bakaphp/kanvas-agent/internal/provision"
)

// Provisioning runs once in the background after hello, does not hold up
// commands, and a second hello reports what it installed.
func TestRunProvisionsInBackgroundAndReportsInstalled(t *testing.T) {
	var mu sync.Mutex
	var hellos []map[string]any
	commandsBeforeDone := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/runner/hello":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			hellos = append(hellos, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"heartbeat_seconds":30,"pusher":null,"workspace_root":"/ws","provision":[{"name":"node","version":"26.15.1","url":"https://x/n.tar.gz","sha256":null,"checksums_url":"https://x/S","format":"tar.gz","strip_components":1,"member":null,"target":"runtime/node","mode":null}]}`))
		case "/v1/runner/commands":
			select {
			case commandsBeforeDone <- struct{}{}:
			default:
			}
			_, _ = w.Write([]byte(`{"commands":[]}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	release := make(chan struct{})
	var calls atomic.Int32
	client := kanvas.New(srv.URL, "app", Version)
	client.MachineToken = token
	a := &Agent{
		Client:        client,
		Logger:        log.New(io.Discard, "", 0),
		PollInterval:  10 * time.Millisecond,
		WorkspaceRoot: "/ws",
		Capabilities:  func(context.Context) map[string]any { return map[string]any{} },
		Provision: func(ctx context.Context, root string, artifacts []provision.Artifact, progress func(string)) (map[string]string, error) {
			calls.Add(1)
			if root != "/ws" || len(artifacts) != 1 || artifacts[0].ChecksumsURL != "https://x/S" || artifacts[0].StripComponents != 1 {
				t.Errorf("provision(%q, %+v)", root, artifacts)
			}
			<-release
			return map[string]string{"node": "26.15.1"}, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	select {
	case <-commandsBeforeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("commands were not fetched while provisioning")
	}
	// A repeated hello must not start a second provision.
	a.provisionInBackground(ctx, &sync.WaitGroup{}, []provision.Artifact{{Name: "node"}})
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(hellos)
		mu.Unlock()
		if n >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	if calls.Load() != 1 {
		t.Errorf("provision ran %d times", calls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hellos) != 2 {
		t.Fatalf("hellos = %d, want 2", len(hellos))
	}
	if hellos[0]["workspace_root"] != "/ws" {
		t.Errorf("hello workspace_root = %v", hellos[0]["workspace_root"])
	}
	first := hellos[0]["capabilities"].(map[string]any)
	if first["workspace_root"] != "/ws" || len(first["installed"].(map[string]any)) != 0 {
		t.Errorf("first capabilities = %v", first)
	}
	second := hellos[1]["capabilities"].(map[string]any)
	if second["installed"].(map[string]any)["node"] != "26.15.1" {
		t.Errorf("second capabilities = %v", second)
	}
}
