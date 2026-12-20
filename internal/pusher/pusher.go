// Package pusher is a minimal Pusher Channels client (protocol 7) used only as
// a doorbell: it tells the agent "there is work", never carries the work.
package pusher

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

type Client struct {
	Key     string
	Cluster string
	Channel string
	Event   string
	Version string

	// Endpoint overrides the wss URL derived from Cluster and Key (tests).
	Endpoint string

	Authorize    func(ctx context.Context, socketID, channel string) (string, error)
	OnSubscribed func()
	OnEvent      func()
	// IsFatal stops Run for good instead of reconnecting, e.g. when the
	// machine token was revoked and auth can never succeed again.
	IsFatal func(error) bool
	Logf    func(format string, args ...any)

	PongTimeout time.Duration
	MinBackoff  time.Duration
	MaxBackoff  time.Duration
}

type message struct {
	Event   string          `json:"event"`
	Channel string          `json:"channel,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (c *Client) url() string {
	if c.Endpoint != "" {
		return c.Endpoint
	}
	q := url.Values{}
	q.Set("protocol", "7")
	q.Set("client", "kanvas-agent")
	q.Set("version", c.Version)
	q.Set("flash", "false")
	return fmt.Sprintf("wss://ws-%s.pusher.com:443/app/%s?%s", c.Cluster, url.PathEscape(c.Key), q.Encode())
}

func (c *Client) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

// Run keeps one connection alive until ctx ends or a fatal error occurs.
func (c *Client) Run(ctx context.Context) error {
	minB, maxB := c.MinBackoff, c.MaxBackoff
	if minB <= 0 {
		minB = time.Second
	}
	if maxB <= 0 {
		maxB = 30 * time.Second
	}
	backoff := minB
	for {
		subscribed, err := c.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil && c.IsFatal != nil && c.IsFatal(err) {
			return err
		}
		if subscribed {
			backoff = minB
		}
		c.logf("pusher disconnected (%v); reconnecting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxB)
	}
}

// session runs one connection. It reports whether the channel subscription
// succeeded so Run can reset its backoff.
func (c *Client) session(ctx context.Context) (subscribed bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	dialCtx, dialCancel := context.WithTimeout(ctx, 30*time.Second)
	conn, _, err := websocket.Dial(dialCtx, c.url(), nil)
	dialCancel()
	if err != nil {
		return false, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	incoming := make(chan message)
	readErr := make(chan error, 1)
	go func() {
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				readErr <- err
				return
			}
			var m message
			if json.Unmarshal(raw, &m) != nil {
				continue
			}
			select {
			case incoming <- m:
			case <-ctx.Done():
				return
			}
		}
	}()

	send := func(m any) error {
		raw, err := json.Marshal(m)
		if err != nil {
			return err
		}
		wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
		defer wcancel()
		return conn.Write(wctx, websocket.MessageText, raw)
	}

	pongTimeout := c.PongTimeout
	if pongTimeout <= 0 {
		pongTimeout = 30 * time.Second
	}
	activity := 120 * time.Second
	idle := time.NewTimer(activity)
	defer idle.Stop()
	var pongDeadline <-chan time.Time

	for {
		select {
		case <-ctx.Done():
			return subscribed, ctx.Err()
		case err := <-readErr:
			return subscribed, err
		case <-pongDeadline:
			return subscribed, fmt.Errorf("no pong within %s", pongTimeout)
		case <-idle.C:
			if err := send(message{Event: "pusher:ping", Data: json.RawMessage(`{}`)}); err != nil {
				return subscribed, err
			}
			pongDeadline = time.After(pongTimeout)
		case m := <-incoming:
			// Anything from the server proves the connection is alive.
			pongDeadline = nil
			idle.Reset(activity)

			switch m.Event {
			case "pusher:connection_established":
				var est struct {
					SocketID        string `json:"socket_id"`
					ActivityTimeout int    `json:"activity_timeout"`
				}
				if err := decodeData(m.Data, &est); err != nil || est.SocketID == "" {
					return subscribed, fmt.Errorf("bad connection_established: %v", err)
				}
				if est.ActivityTimeout > 0 {
					activity = time.Duration(est.ActivityTimeout) * time.Second
					idle.Reset(activity)
				}
				auth, err := c.Authorize(ctx, est.SocketID, c.Channel)
				if err != nil {
					return subscribed, err
				}
				err = send(map[string]any{
					"event": "pusher:subscribe",
					"data":  map[string]string{"channel": c.Channel, "auth": auth},
				})
				if err != nil {
					return subscribed, err
				}
			case "pusher_internal:subscription_succeeded":
				if m.Channel == c.Channel {
					subscribed = true
					if c.OnSubscribed != nil {
						c.OnSubscribed()
					}
				}
			case "pusher:ping":
				if err := send(message{Event: "pusher:pong", Data: json.RawMessage(`{}`)}); err != nil {
					return subscribed, err
				}
			case "pusher:pong":
			case "pusher:error":
				var e struct {
					Message string `json:"message"`
					Code    int    `json:"code"`
				}
				_ = decodeData(m.Data, &e)
				c.logf("pusher error %d: %s", e.Code, e.Message)
			default:
				// Laravel's Echo convention prefixes custom event names with a
				// dot; the wire name may or may not carry it.
				if m.Channel == c.Channel && strings.TrimPrefix(m.Event, ".") == strings.TrimPrefix(c.Event, ".") {
					if c.OnEvent != nil {
						c.OnEvent()
					}
				}
			}
		}
	}
}

// decodeData handles Pusher's habit of sending data as a JSON-encoded string
// (so it has to be decoded twice), while tolerating a plain object.
func decodeData(raw json.RawMessage, v any) error {
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return err
		}
		raw = json.RawMessage(s)
	}
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, v)
}
