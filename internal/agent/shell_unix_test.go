//go:build !windows

package agent

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bakaphp/kanvas-agent/internal/kanvas"
)

func TestShellExecTimeoutKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	fake := newFake(t, []kanvas.Command{{
		ID:             "slow",
		Type:           "shell.exec",
		Payload:        json.RawMessage(`{"script":"sleep 30 & echo $! > ` + pidFile + `; wait"}`),
		TimeoutSeconds: 1,
	}})
	startAgent(t, fake)

	start := time.Now()
	r := waitResult(t, fake)
	if time.Since(start) > 8*time.Second {
		t.Errorf("timeout took %s", time.Since(start))
	}
	var data struct {
		TimedOut bool `json:"timed_out"`
	}
	_ = json.Unmarshal(r.Data, &data)
	if !r.OK || !data.TimedOut {
		t.Fatalf("result = %+v data %s", r, r.Data)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	time.Sleep(100 * time.Millisecond)
	if err := syscall.Kill(pid, 0); err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Error("background child survived the timeout")
	}
}

type shellData struct {
	ExitCode     int    `json:"exit_code"`
	OutputBase64 string `json:"output_base64"`
	Truncated    bool   `json:"truncated"`
	TimedOut     bool   `json:"timed_out"`
}

func TestShellExecStreamsOutputInOrder(t *testing.T) {
	fake := newFake(t, []kanvas.Command{
		cmd("s", "shell.exec", map[string]any{"script": "echo one; echo two 1>&2; sleep 0.3; echo three", "stream": true}),
	})
	startAgent(t, fake)

	r := waitResult(t, fake)
	var data shellData
	if err := json.Unmarshal(r.Data, &data); err != nil {
		t.Fatal(err)
	}
	if !r.OK || data.ExitCode != 0 || data.OutputBase64 != "" || data.Truncated || data.TimedOut {
		t.Fatalf("result = %+v data %s", r, r.Data)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	chunks := fake.chunks["s"]
	if len(chunks) < 2 {
		t.Errorf("got %d chunks, want at least 2", len(chunks))
	}
	var all []byte
	for _, c := range chunks {
		all = append(all, c...)
	}
	if string(all) != "one\ntwo\nthree\n" {
		t.Errorf("streamed %q", all)
	}
}

func TestShellExecStreamGoneKillsCommand(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	fake := newFake(t, []kanvas.Command{
		cmd("g", "shell.exec", map[string]any{
			"script": "echo started; sleep 30 & echo $! > " + pidFile + "; wait",
			"stream": true,
		}),
	})
	fake.chunkStatus = http.StatusNotFound
	startAgent(t, fake)

	start := time.Now()
	r := waitResult(t, fake)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("command still ran %s after the 404", elapsed)
	}
	var data shellData
	_ = json.Unmarshal(r.Data, &data)
	if data.TimedOut || data.OutputBase64 != "" {
		t.Errorf("data = %s", r.Data)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	time.Sleep(100 * time.Millisecond)
	if err := syscall.Kill(pid, 0); err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Error("background child survived the 404")
	}
}
