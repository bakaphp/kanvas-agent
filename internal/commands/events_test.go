package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	eventFlushInterval = 50 * time.Millisecond
	eventRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	reconnectDelays = []time.Duration{10 * time.Millisecond, 20 * time.Millisecond}
	os.Exit(m.Run())
}

const testPassword = "s3cret-opencode-pw"

// sseServer serves each connection with the next handler; once they run out
// the last one is reused. Each handler writes through send and returns to
// drop the connection.
type sseServer struct {
	*httptest.Server
	conns    atomic.Int32
	open     atomic.Int32
	handlers []func(send func(string), r *http.Request)
}

func newSSE(t *testing.T, handlers ...func(send func(string), r *http.Request)) *sseServer {
	s := &sseServer{handlers: handlers}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "opencode" || pass != testPassword || r.Header.Get("Accept") != "text/event-stream" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		n := int(s.conns.Add(1))
		s.open.Add(1)
		defer s.open.Add(-1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		send := func(data string) {
			_, _ = w.Write([]byte(data))
			w.(http.Flusher).Flush()
		}
		s.handlers[min(n, len(s.handlers))-1](send, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// hold keeps the connection open until the client goes away.
func hold(_ func(string), r *http.Request) { <-r.Context().Done() }

type sinkRecorder struct {
	mu      sync.Mutex
	batches []string
	posts   int
	// fail, when set, decides each post's error.
	fail func(post int) error
}

func (k *sinkRecorder) sink(_ context.Context, id string, chunk []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.posts++
	if k.fail != nil {
		if err := k.fail(k.posts); err != nil {
			return err
		}
	}
	k.batches = append(k.batches, string(chunk))
	return nil
}

func (k *sinkRecorder) all() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return strings.Join(k.batches, "")
}

func (k *sinkRecorder) snapshot() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.batches...)
}

type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.buf, format+"\n", args...)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func newSubs(t *testing.T, sink *sinkRecorder) (*Subscriptions, *lockedLog, context.Context) {
	t.Helper()
	logs := &lockedLog{}
	subs := &Subscriptions{Sink: sink.sink, Logf: logs.logf}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		subs.Wait()
	})
	return subs, logs, ctx
}

func subscribe(ctx context.Context, subs *Subscriptions, id, url string) (map[string]bool, error) {
	raw, _ := json.Marshal(map[string]any{
		"subscription_id": id,
		"url":             url,
		"username":        "opencode",
		"password":        testPassword,
	})
	data, err := subs.Subscribe(ctx, raw)
	if err != nil {
		return nil, err
	}
	return data.(map[string]bool), nil
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSubscribeRefusesNonLoopback(t *testing.T) {
	subs, _, ctx := newSubs(t, &sinkRecorder{})
	for _, u := range []string{
		"http://10.0.0.5:20000/api/event",
		"http://example.com/api/event",
		"http://127.0.0.2:20000/api/event",
		"ftp://127.0.0.1/api/event",
		"file:///etc/passwd",
		"http://opencode:pw@127.0.0.1:20000/api/event",
		"not a url",
	} {
		if _, err := subscribe(ctx, subs, "s", u); err == nil {
			t.Errorf("%s was accepted", u)
		}
	}
	if subs.Active() != 0 {
		t.Errorf("active = %d", subs.Active())
	}
}

func TestSubscribeFirstConnectFailureIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	subs, _, ctx := newSubs(t, &sinkRecorder{})
	if _, err := subscribe(ctx, subs, "s", srv.URL+"/api/event"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("err = %v", err)
	}
	if subs.Active() != 0 {
		t.Errorf("active = %d", subs.Active())
	}
}

func TestCompleteEventsForwardedPartialHeld(t *testing.T) {
	step := make(chan string)
	srv := newSSE(t, func(send func(string), r *http.Request) {
		for {
			select {
			case s := <-step:
				send(s)
			case <-r.Context().Done():
				return
			}
		}
	})
	sink := &sinkRecorder{}
	subs, _, ctx := newSubs(t, sink)
	got, err := subscribe(ctx, subs, "s1", srv.URL+"/api/event")
	if err != nil || !got["subscribed"] || got["already"] {
		t.Fatalf("subscribe = %v, %v", got, err)
	}

	step <- ": keepalive\n\nevent: message\ndata: {\"a\":1}\r\n\r\ndata: {\"b\""
	eventually(t, "first event", func() bool { return sink.all() != "" })
	time.Sleep(3 * eventFlushInterval)
	if all := sink.all(); all != "event: message\ndata: {\"a\":1}\n\n" {
		t.Fatalf("forwarded %q", all)
	}
	step <- ":2}\nid: 7\n\n"
	want := "event: message\ndata: {\"a\":1}\n\ndata: {\"b\":2}\nid: 7\n\n"
	eventually(t, "completed event", func() bool { return sink.all() == want })
}

func TestBatchFlushesByTimeAndSizeAlone(t *testing.T) {
	big := "data: " + strings.Repeat("x", eventBatchSize) + "\n\n"
	srv := newSSE(t, func(send func(string), r *http.Request) {
		send("data: small\n\n" + big)
		<-r.Context().Done()
	})
	sink := &sinkRecorder{}
	subs, _, ctx := newSubs(t, sink)
	if _, err := subscribe(ctx, subs, "s", srv.URL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "both events", func() bool { return len(sink.all()) == len("data: small\n\n")+len(big) })
	batches := sink.snapshot()
	if len(batches) != 2 || batches[0] != "data: small\n\n" || batches[1] != big {
		t.Fatalf("batches = %d (%d bytes first)", len(batches), len(batches[0]))
	}
}

func TestBatchFlushesByTime(t *testing.T) {
	srv := newSSE(t, func(send func(string), r *http.Request) {
		send("data: 1\n\ndata: 2\n\n")
		<-r.Context().Done()
	})
	sink := &sinkRecorder{}
	subs, _, ctx := newSubs(t, sink)
	start := time.Now()
	if _, err := subscribe(ctx, subs, "s", srv.URL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "timed flush", func() bool { return sink.all() == "data: 1\n\ndata: 2\n\n" })
	if len(sink.snapshot()) != 1 {
		t.Errorf("batches = %q", sink.snapshot())
	}
	if time.Since(start) < eventFlushInterval/2 {
		t.Errorf("flushed before the interval")
	}
}

func TestGoneStopsSubscription(t *testing.T) {
	srv := newSSE(t, func(send func(string), r *http.Request) {
		send("data: 1\n\n")
		<-r.Context().Done()
	})
	sink := &sinkRecorder{fail: func(int) error { return ErrStreamGone }}
	subs, logs, ctx := newSubs(t, sink)
	if _, err := subscribe(ctx, subs, "s", srv.URL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "subscription stop", func() bool { return subs.Active() == 0 && srv.open.Load() == 0 })
	sink.mu.Lock()
	posts := sink.posts
	sink.mu.Unlock()
	if posts != 1 || srv.conns.Load() != 1 {
		t.Errorf("posts %d conns %d", posts, srv.conns.Load())
	}
	if !strings.Contains(logs.String(), "kanvas no longer wants it") {
		t.Errorf("logs = %s", logs)
	}
}

func TestFailedPostRetriesThenDrops(t *testing.T) {
	step := make(chan string)
	srv := newSSE(t, func(send func(string), r *http.Request) {
		for {
			select {
			case s := <-step:
				send(s)
			case <-r.Context().Done():
				return
			}
		}
	})
	sink := &sinkRecorder{fail: func(n int) error {
		if n <= 4 {
			return errors.New("HTTP 502")
		}
		return nil
	}}
	subs, logs, ctx := newSubs(t, sink)
	if _, err := subscribe(ctx, subs, "s", srv.URL); err != nil {
		t.Fatal(err)
	}
	step <- "data: lost\n\n"
	eventually(t, "drop", func() bool { return strings.Contains(logs.String(), "batch dropped") })
	step <- "data: kept\n\n"
	eventually(t, "next batch", func() bool { return sink.all() == "data: kept\n\n" })
	if strings.Contains(logs.String(), "lost") {
		t.Errorf("payload logged: %s", logs)
	}
}

func TestReconnectResumesForwarding(t *testing.T) {
	srv := newSSE(t,
		func(send func(string), r *http.Request) { send("data: one\n\ndata: half") },
		func(send func(string), r *http.Request) {
			send("data: two\n\n")
			<-r.Context().Done()
		},
	)
	sink := &sinkRecorder{}
	subs, logs, ctx := newSubs(t, sink)
	if _, err := subscribe(ctx, subs, "s", srv.URL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "events across reconnect", func() bool { return sink.all() == "data: one\n\ndata: two\n\n" })
	if srv.conns.Load() != 2 || !strings.Contains(logs.String(), "reconnected") {
		t.Errorf("conns %d logs %s", srv.conns.Load(), logs)
	}
}

func TestUnsubscribeStops(t *testing.T) {
	srv := newSSE(t, hold)
	subs, _, ctx := newSubs(t, &sinkRecorder{})
	if _, err := subscribe(ctx, subs, "s", srv.URL); err != nil {
		t.Fatal(err)
	}
	data, err := subs.Unsubscribe(json.RawMessage(`{"subscription_id":"s"}`))
	if err != nil || !data.(map[string]bool)["stopped"] {
		t.Fatalf("unsubscribe = %v, %v", data, err)
	}
	if subs.Active() != 0 {
		t.Errorf("active = %d", subs.Active())
	}
	eventually(t, "connection closed", func() bool { return srv.open.Load() == 0 })
	data, err = subs.Unsubscribe(json.RawMessage(`{"subscription_id":"s"}`))
	if err != nil || data.(map[string]bool)["stopped"] {
		t.Errorf("second unsubscribe = %v, %v", data, err)
	}
}

func TestDuplicateSubscribeIsNoop(t *testing.T) {
	srv := newSSE(t, hold)
	subs, _, ctx := newSubs(t, &sinkRecorder{})
	if _, err := subscribe(ctx, subs, "s", srv.URL); err != nil {
		t.Fatal(err)
	}
	got, err := subscribe(ctx, subs, "s", srv.URL)
	if err != nil || !got["subscribed"] || !got["already"] {
		t.Fatalf("duplicate = %v, %v", got, err)
	}
	if srv.conns.Load() != 1 || subs.Active() != 1 {
		t.Errorf("conns %d active %d", srv.conns.Load(), subs.Active())
	}
}

func TestAtMost32Subscriptions(t *testing.T) {
	srv := newSSE(t, hold)
	subs, _, ctx := newSubs(t, &sinkRecorder{})
	for i := range MaxSubscriptions {
		if _, err := subscribe(ctx, subs, fmt.Sprintf("s%d", i), srv.URL); err != nil {
			t.Fatalf("subscription %d: %v", i, err)
		}
	}
	if _, err := subscribe(ctx, subs, "one-too-many", srv.URL); err == nil {
		t.Fatal("33rd subscription accepted")
	}
	if subs.Active() != MaxSubscriptions {
		t.Errorf("active = %d", subs.Active())
	}
}

func TestShutdownStopsAll(t *testing.T) {
	srv := newSSE(t, hold)
	sink := &sinkRecorder{}
	logs := &lockedLog{}
	subs := &Subscriptions{Sink: sink.sink, Logf: logs.logf}
	ctx, cancel := context.WithCancel(context.Background())
	for i := range 3 {
		if _, err := subscribe(ctx, subs, fmt.Sprintf("s%d", i), srv.URL); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	subs.Wait()
	if subs.Active() != 0 {
		t.Errorf("active = %d", subs.Active())
	}
	eventually(t, "connections closed", func() bool { return srv.open.Load() == 0 })
}

func TestPasswordAndEventsNeverLogged(t *testing.T) {
	srv := newSSE(t,
		func(send func(string), r *http.Request) { send("data: secret-event-body\n\n") },
		hold,
	)
	sink := &sinkRecorder{fail: func(n int) error {
		if n == 1 {
			return ErrStreamGone
		}
		return nil
	}}
	subs, logs, ctx := newSubs(t, sink)
	if _, err := subscribe(ctx, subs, "s", srv.URL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "stop", func() bool { return subs.Active() == 0 })

	// A refused first connect puts its reason in the command's error.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	_, err := subscribe(ctx, subs, "s2", bad.URL)
	if err == nil || strings.Contains(err.Error(), testPassword) {
		t.Errorf("err = %v", err)
	}
	out := logs.String()
	if out == "" || strings.Contains(out, testPassword) || strings.Contains(out, "secret-event-body") {
		t.Errorf("logs = %s", out)
	}
}
