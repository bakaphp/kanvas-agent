package pusher

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const channel = "private-runner.machine.m-uuid"

type frame struct {
	Event   string          `json:"event"`
	Channel string          `json:"channel"`
	Data    json.RawMessage `json:"data"`
}

// server runs script against each accepted connection.
func server(t *testing.T, script func(ctx context.Context, c *websocket.Conn)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		script(r.Context(), c)
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func send(t *testing.T, ctx context.Context, c *websocket.Conn, s string) {
	t.Helper()
	if err := c.Write(ctx, websocket.MessageText, []byte(s)); err != nil {
		t.Error(err)
	}
}

func read(t *testing.T, ctx context.Context, c *websocket.Conn) frame {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, raw, err := c.Read(ctx)
	if err != nil {
		t.Errorf("read: %v", err)
		return frame{}
	}
	var f frame
	_ = json.Unmarshal(raw, &f)
	return f
}

// tryRead is for handlers that may outlive the test, where t.Errorf panics.
func tryRead(ctx context.Context, c *websocket.Conn) frame {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var f frame
	if _, raw, err := c.Read(ctx); err == nil {
		_ = json.Unmarshal(raw, &f)
	}
	return f
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestSubscribeEventAndPing(t *testing.T) {
	subscribed := make(chan struct{}, 1)
	event := make(chan struct{}, 1)
	pong := make(chan struct{}, 1)
	authCalls := make(chan [2]string, 1)

	url := server(t, func(ctx context.Context, c *websocket.Conn) {
		// Pusher double-encodes data as a JSON string.
		send(t, ctx, c, `{"event":"pusher:connection_established","data":"{\"socket_id\":\"123.456\",\"activity_timeout\":120}"}`)

		sub := read(t, ctx, c)
		var data struct {
			Channel string `json:"channel"`
			Auth    string `json:"auth"`
		}
		_ = json.Unmarshal(sub.Data, &data)
		if sub.Event != "pusher:subscribe" || data.Channel != channel || data.Auth != "key:sig-for-123.456" {
			t.Errorf("subscribe frame = %+v %s", sub, sub.Data)
		}
		send(t, ctx, c, `{"event":"pusher_internal:subscription_succeeded","channel":"`+channel+`","data":"{}"}`)
		send(t, ctx, c, `{"event":"runner.command","channel":"other-channel","data":"{}"}`)
		send(t, ctx, c, `{"event":"runner.command","channel":"`+channel+`","data":"{\"id\":\"c1\"}"}`)
		send(t, ctx, c, `{"event":"pusher:ping","data":{}}`)
		if f := read(t, ctx, c); f.Event == "pusher:pong" {
			pong <- struct{}{}
		} else {
			t.Errorf("expected pong, got %+v", f)
		}
		<-ctx.Done()
	})

	c := &Client{
		Channel:  channel,
		Event:    "runner.command",
		Endpoint: url,
		Authorize: func(_ context.Context, socketID, ch string) (string, error) {
			authCalls <- [2]string{socketID, ch}
			return "key:sig-for-" + socketID, nil
		},
		OnSubscribed: func() { subscribed <- struct{}{} },
		OnEvent:      func() { event <- struct{}{} },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	select {
	case got := <-authCalls:
		if got != [2]string{"123.456", channel} {
			t.Errorf("auth called with %v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("auth never called")
	}
	waitFor(t, subscribed, "subscription")
	waitFor(t, event, "runner.command event")
	waitFor(t, pong, "pong")
	select {
	case <-event:
		t.Error("an event on another channel triggered a drain")
	default:
	}

	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
}

func TestClientPingsWhenIdleAndReconnectsWithoutPong(t *testing.T) {
	pinged := make(chan struct{}, 2)
	connections := make(chan struct{}, 4)

	url := server(t, func(ctx context.Context, c *websocket.Conn) {
		connections <- struct{}{}
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"event":"pusher:connection_established","data":"{\"socket_id\":\"1.2\",\"activity_timeout\":1}"}`))
		tryRead(ctx, c) // subscribe
		if f := tryRead(ctx, c); f.Event == "pusher:ping" {
			pinged <- struct{}{}
		}
		// Never answer: the client must give up and reconnect.
		<-ctx.Done()
	})

	c := &Client{
		Channel:     channel,
		Event:       "runner.command",
		Endpoint:    url,
		Authorize:   func(context.Context, string, string) (string, error) { return "key:sig", nil },
		PongTimeout: 200 * time.Millisecond,
		MinBackoff:  10 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.Run(ctx) }()

	waitFor(t, connections, "first connection")
	waitFor(t, pinged, "client ping")
	waitFor(t, connections, "reconnect after missing pong")
}

func TestFatalAuthErrorStopsRun(t *testing.T) {
	fatal := errors.New("revoked")
	url := server(t, func(ctx context.Context, c *websocket.Conn) {
		send(t, ctx, c, `{"event":"pusher:connection_established","data":{"socket_id":"1.2","activity_timeout":120}}`)
		<-ctx.Done()
	})
	c := &Client{
		Channel:   channel,
		Endpoint:  url,
		Authorize: func(context.Context, string, string) (string, error) { return "", fatal },
		IsFatal:   func(err error) bool { return err == fatal },
	}
	done := make(chan error, 1)
	go func() { done <- c.Run(context.Background()) }()
	select {
	case err := <-done:
		if err != fatal {
			t.Errorf("Run = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run kept reconnecting after a fatal auth error")
	}
}
