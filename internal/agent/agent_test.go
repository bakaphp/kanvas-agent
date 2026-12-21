package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bakaphp/kanvas-agent/internal/kanvas"
)

const token = "machine-token"

type postedResult struct {
	ID    string
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data"`
	Error *string         `json:"error"`
}

// fakeKanvas hands out each queued batch once per GET, like the real server.
type fakeKanvas struct {
	t        *testing.T
	mu       sync.Mutex
	batches  [][]kanvas.Command
	results  chan postedResult
	reject   bool
	hellos   int
	runCount map[string]int
	// chunks holds each command's streamed chunks in arrival order.
	chunks map[string][][]byte
	// chunkStatus, when set, is returned for every chunk post.
	chunkStatus int
	// events holds each subscription's posted batches; eventStatus, when
	// set, is returned for every event post.
	events      map[string][]string
	eventStatus int
}

func newFake(t *testing.T, batches ...[]kanvas.Command) *fakeKanvas {
	return &fakeKanvas{
		t:        t,
		batches:  batches,
		results:  make(chan postedResult, 100),
		runCount: map[string]int{},
		chunks:   map[string][][]byte{},
		events:   map[string][]string{},
	}
}

func (f *fakeKanvas) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Kanvas-Machine-Token") != token || r.Header.Get("X-Kanvas-App") != "app" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Unauthenticated."}`))
		return
	}
	f.mu.Lock()
	reject := f.reject
	f.mu.Unlock()
	if reject && r.URL.Path != "/v1/runner/hello" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Machine revoked."}`))
		return
	}
	switch {
	case r.URL.Path == "/v1/runner/hello":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, k := range []string{"agent_version", "hostname", "os", "arch", "capabilities"} {
			if _, ok := body[k]; !ok {
				f.t.Errorf("hello missing %s", k)
			}
		}
		f.mu.Lock()
		f.hellos++
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"machine":{"uuid":"m"},"heartbeat_seconds":30,"pusher":null}`))
	case r.URL.Path == "/v1/runner/heartbeat":
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/v1/runner/commands" && r.Method == http.MethodGet:
		f.mu.Lock()
		batch := []kanvas.Command{}
		if len(f.batches) > 0 {
			batch, f.batches = f.batches[0], f.batches[1:]
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"commands": batch})
	case strings.HasPrefix(r.URL.Path, "/v1/runner/subscriptions/") && strings.HasSuffix(r.URL.Path, "/events"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/runner/subscriptions/"), "/events")
		var body struct {
			ChunkBase64 string `json:"chunk_base64"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		chunk, _ := base64.StdEncoding.DecodeString(body.ChunkBase64)
		f.mu.Lock()
		status := f.eventStatus
		if status == 0 {
			f.events[id] = append(f.events[id], string(chunk))
			status = http.StatusNoContent
		}
		f.mu.Unlock()
		w.WriteHeader(status)
	case strings.HasPrefix(r.URL.Path, "/v1/runner/results/") && strings.HasSuffix(r.URL.Path, "/chunks"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/runner/results/"), "/chunks")
		var body struct {
			ChunkBase64 string `json:"chunk_base64"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		chunk, err := base64.StdEncoding.DecodeString(body.ChunkBase64)
		if err != nil || len(chunk) == 0 {
			f.t.Errorf("bad chunk for %s: %q", id, body.ChunkBase64)
		}
		f.mu.Lock()
		status := f.chunkStatus
		if status == 0 {
			f.chunks[id] = append(f.chunks[id], chunk)
		}
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(r.URL.Path, "/v1/runner/results/"):
		var res postedResult
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &res)
		res.ID = strings.TrimPrefix(r.URL.Path, "/v1/runner/results/")
		f.mu.Lock()
		f.runCount[res.ID]++
		f.mu.Unlock()
		f.results <- res
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func startAgent(t *testing.T, fake *fakeKanvas) (context.CancelFunc, chan error) {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	client := kanvas.New(srv.URL, "app", Version)
	client.MachineToken = token
	a := &Agent{
		Client:       client,
		Logger:       log.New(io.Discard, "", 0),
		PollInterval: 20 * time.Millisecond,
		RetryDelay:   10 * time.Millisecond,
		Capabilities: func(context.Context) map[string]any { return map[string]any{"workers": []string{"shell"}} },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("agent did not stop")
		}
	})
	return cancel, done
}

func waitResult(t *testing.T, fake *fakeKanvas) postedResult {
	t.Helper()
	select {
	case r := <-fake.results:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("no result posted")
	}
	return postedResult{}
}

func cmd(id, typ string, payload any) kanvas.Command {
	raw, _ := json.Marshal(payload)
	return kanvas.Command{ID: id, Type: typ, Payload: raw}
}

func TestShellExec(t *testing.T) {
	fake := newFake(t, []kanvas.Command{
		cmd("c1", "shell.exec", map[string]any{"script": "echo out; echo err 1>&2; echo again; exit 3"}),
	})
	startAgent(t, fake)

	r := waitResult(t, fake)
	if r.ID != "c1" || !r.OK {
		t.Fatalf("result = %+v", r)
	}
	var data struct {
		ExitCode     int    `json:"exit_code"`
		OutputBase64 string `json:"output_base64"`
		Truncated    bool   `json:"truncated"`
		TimedOut     bool   `json:"timed_out"`
		DurationMS   *int64 `json:"duration_ms"`
	}
	if err := json.Unmarshal(r.Data, &data); err != nil {
		t.Fatal(err)
	}
	out, _ := base64.StdEncoding.DecodeString(data.OutputBase64)
	if data.ExitCode != 3 || string(out) != "out\nerr\nagain\n" || data.Truncated || data.TimedOut || data.DurationMS == nil {
		t.Errorf("data = %+v, output %q", data, out)
	}
}

func TestFSWriteThenRead(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	content := base64.StdEncoding.EncodeToString([]byte("hello\x00world"))
	fake := newFake(t,
		[]kanvas.Command{cmd("w", "fs.write", map[string]any{"path": "~/deep/dir/file.bin", "content_base64": content, "mode": 0o600})},
		[]kanvas.Command{
			cmd("r", "fs.read", map[string]any{"path": "deep/dir/file.bin"}),
			cmd("missing", "fs.read", map[string]any{"path": "nope.txt"}),
		},
	)
	startAgent(t, fake)

	got := map[string]postedResult{}
	for range 3 {
		r := waitResult(t, fake)
		got[r.ID] = r
	}
	if !got["w"].OK || string(got["w"].Data) != `{"bytes":11}` {
		t.Errorf("write = %+v %s", got["w"], got["w"].Data)
	}
	st, err := os.Stat(filepath.Join(home, "deep", "dir", "file.bin"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("written file: %v mode %v", err, st)
	}
	var read struct {
		ContentBase64 string `json:"content_base64"`
	}
	_ = json.Unmarshal(got["r"].Data, &read)
	if !got["r"].OK || read.ContentBase64 != content {
		t.Errorf("read = %+v %s", got["r"], got["r"].Data)
	}
	if m := got["missing"]; m.OK || m.Error == nil || *m.Error != "not found: nope.txt" || string(m.Data) != "null" {
		t.Errorf("missing = %+v", m)
	}
}

func TestUnknownTypeAndPing(t *testing.T) {
	fake := newFake(t, []kanvas.Command{cmd("u", "desktop.click", map[string]any{}), cmd("p", "agent.ping", nil)})
	startAgent(t, fake)

	got := map[string]postedResult{}
	for range 2 {
		r := waitResult(t, fake)
		got[r.ID] = r
	}
	if u := got["u"]; u.OK || u.Error == nil || *u.Error != "unknown command type desktop.click" {
		t.Errorf("unknown = %+v", u)
	}
	if p := got["p"]; !p.OK || string(p.Data) != `{"agent_version":"`+Version+`","pong":true}` {
		t.Errorf("ping = %+v %s", p, p.Data)
	}
}

func TestDuplicateCommandRunsOnce(t *testing.T) {
	dup := cmd("same", "agent.ping", nil)
	fake := newFake(t, []kanvas.Command{dup, dup}, []kanvas.Command{dup}, []kanvas.Command{cmd("after", "agent.ping", nil)})
	startAgent(t, fake)

	ids := []string{waitResult(t, fake).ID, waitResult(t, fake).ID}
	if !(ids[0] == "same" && ids[1] == "after" || ids[0] == "after" && ids[1] == "same") {
		t.Fatalf("results = %v", ids)
	}
	time.Sleep(100 * time.Millisecond)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.runCount["same"] != 1 {
		t.Errorf("duplicate ran %d times", fake.runCount["same"])
	}
}

func TestUnauthorizedStopsAgent(t *testing.T) {
	fake := newFake(t)
	fake.reject = true
	_, done := startAgent(t, fake)

	select {
	case err := <-done:
		if !errors.Is(err, kanvas.ErrUnauthorized) {
			t.Fatalf("err = %v", err)
		}
		done <- err
	case <-time.After(5 * time.Second):
		t.Fatal("agent kept running after a 401")
	}
}

func TestUnauthorizedHelloStopsAgent(t *testing.T) {
	srv := httptest.NewServer(newFake(t))
	defer srv.Close()
	client := kanvas.New(srv.URL, "app", Version)
	client.MachineToken = "revoked"
	a := &Agent{Client: client, Logger: log.New(io.Discard, "", 0), Capabilities: func(context.Context) map[string]any { return nil }}
	if err := a.Run(context.Background()); !errors.Is(err, kanvas.ErrUnauthorized) {
		t.Fatalf("err = %v", err)
	}
}
