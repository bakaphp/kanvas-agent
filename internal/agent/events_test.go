package agent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bakaphp/kanvas-agent/internal/kanvas"
)

func TestEventsSubscribePushesUntilKanvasSaysGone(t *testing.T) {
	var open atomic.Int32
	step := make(chan string)
	sse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "opencode" || p != "pw" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		open.Add(1)
		defer open.Add(-1)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for {
			select {
			case s := <-step:
				_, _ = w.Write([]byte(s))
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
		}
	}))
	defer sse.Close()

	fake := newFake(t, []kanvas.Command{cmd("sub", "events.subscribe", map[string]any{
		"subscription_id": "01JSUB",
		"url":             sse.URL + "/api/event",
		"username":        "opencode",
		"password":        "pw",
	})})
	startAgent(t, fake)

	if r := waitResult(t, fake); r.ID != "sub" || !r.OK || string(r.Data) != `{"subscribed":true}` {
		t.Fatalf("result = %+v %s", r, r.Data)
	}
	step <- "data: {\"type\":\"session.idle\"}\n\n"
	waitFor(t, "events posted", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return strings.Join(fake.events["01JSUB"], "") == "data: {\"type\":\"session.idle\"}\n\n"
	})

	fake.mu.Lock()
	fake.eventStatus = http.StatusGone
	fake.mu.Unlock()
	step <- "data: 2\n\n"
	waitFor(t, "stream closed", func() bool { return open.Load() == 0 })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
