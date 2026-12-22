package commands

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// EventSink posts one batch of complete SSE events to Kanvas. ErrStreamGone
// stops the subscription for good.
type EventSink func(ctx context.Context, subscriptionID string, chunk []byte) error

const (
	DefaultSubscriptionSeconds = 10800
	MaxSubscriptionSeconds     = 21600
	MaxSubscriptions           = 32

	eventBatchSize = 64 << 10
	// An event bigger than this is dropped rather than buffered without bound.
	maxEventSize = 16 << 20
)

var (
	eventFlushInterval = 300 * time.Millisecond
	eventRetryDelays   = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	reconnectDelays    = []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second}
	connectTimeout     = 10 * time.Second
)

type subscribePayload struct {
	SubscriptionID string `json:"subscription_id"`
	URL            string `json:"url"`
	Username       string `json:"username"`
	Password       string `json:"password"`
	MaxSeconds     int    `json:"max_seconds"`
}

// Subscriptions holds the agent's live event subscriptions: each one reads a
// local SSE stream and pushes complete events to Kanvas.
type Subscriptions struct {
	Sink EventSink
	Logf func(format string, args ...any)

	mu     sync.Mutex
	active map[string]*subscription
	wg     sync.WaitGroup
	client *http.Client
}

type subscription struct {
	id       string
	url      string
	host     string
	username string
	password string
	deadline time.Time

	cancel context.CancelFunc
	done   chan struct{}
}

func (s *Subscriptions) init() {
	if s.active == nil {
		s.active = map[string]*subscription{}
	}
	if s.client == nil {
		s.client = &http.Client{
			Transport: &http.Transport{
				Proxy:                 nil,
				DialContext:           (&net.Dialer{Timeout: connectTimeout}).DialContext,
				ResponseHeaderTimeout: connectTimeout,
			},
			// A redirect could point off the loopback interface.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if s.Logf == nil {
		s.Logf = func(string, ...any) {}
	}
}

// Subscribe connects once, synchronously, then streams in the background on
// ctx (the agent's, not the command's) until unsubscribed, told to stop by
// Kanvas, past max_seconds, or ctx ends.
func (s *Subscriptions) Subscribe(ctx context.Context, raw json.RawMessage) (any, error) {
	var p subscribePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("invalid events.subscribe payload: %w", err)
	}
	if p.SubscriptionID == "" {
		return nil, errors.New("subscription_id is required")
	}
	host, err := loopbackURL(p.URL)
	if err != nil {
		return nil, err
	}
	seconds := p.MaxSeconds
	if seconds <= 0 {
		seconds = DefaultSubscriptionSeconds
	}
	seconds = min(seconds, MaxSubscriptionSeconds)

	s.mu.Lock()
	s.init()
	if _, ok := s.active[p.SubscriptionID]; ok {
		s.mu.Unlock()
		return map[string]bool{"subscribed": true, "already": true}, nil
	}
	if len(s.active) >= MaxSubscriptions {
		s.mu.Unlock()
		return nil, fmt.Errorf("too many event subscriptions (max %d)", MaxSubscriptions)
	}
	subCtx, cancel := context.WithCancel(ctx)
	sub := &subscription{
		id:       p.SubscriptionID,
		url:      p.URL,
		host:     host,
		username: p.Username,
		password: p.Password,
		deadline: time.Now().Add(time.Duration(seconds) * time.Second),
		cancel:   cancel,
		done:     make(chan struct{}),
	}
	// Reserved before connecting so a duplicate arriving meanwhile is a no-op.
	s.active[sub.id] = sub
	s.mu.Unlock()

	readCtx, readCancel := context.WithDeadline(subCtx, sub.deadline)
	resp, err := s.connect(readCtx, sub)
	if err != nil {
		readCancel()
		cancel()
		s.remove(sub)
		close(sub.done)
		return nil, fmt.Errorf("could not connect to %s: %s", host, reason(err))
	}
	s.Logf("events %s: subscribed to %s for %ds", sub.id, host, seconds)
	s.wg.Go(func() {
		defer close(sub.done)
		defer s.remove(sub)
		defer readCancel()
		defer cancel()
		s.run(subCtx, readCtx, sub, resp)
	})
	return map[string]bool{"subscribed": true}, nil
}

// Unsubscribe stops a subscription and waits for it to wind down.
func (s *Subscriptions) Unsubscribe(raw json.RawMessage) (any, error) {
	var p struct {
		SubscriptionID string `json:"subscription_id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("invalid events.unsubscribe payload: %w", err)
	}
	s.mu.Lock()
	s.init()
	sub, ok := s.active[p.SubscriptionID]
	s.mu.Unlock()
	if !ok {
		return map[string]bool{"stopped": false}, nil
	}
	sub.cancel()
	<-sub.done
	s.Logf("events %s: unsubscribed", sub.id)
	return map[string]bool{"stopped": true}, nil
}

// Active is the number of live subscriptions.
func (s *Subscriptions) Active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active)
}

// Wait blocks until every subscription has stopped; cancel their ctx first.
func (s *Subscriptions) Wait() {
	s.wg.Wait()
}

func (s *Subscriptions) remove(sub *subscription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[sub.id] == sub {
		delete(s.active, sub.id)
	}
}

func (s *Subscriptions) connect(ctx context.Context, sub *subscription) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sub.url, nil)
	if err != nil {
		return nil, err
	}
	if sub.username != "" || sub.password != "" {
		req.SetBasicAuth(sub.username, sub.password)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

// run reads (and reconnects) on readCtx, which also ends at max_seconds, and
// posts on ctx so the last batch still goes out when the deadline passes.
func (s *Subscriptions) run(ctx, readCtx context.Context, sub *subscription, resp *http.Response) {
	events := make(chan []byte, 256)
	var sent, dropped int
	var gone bool
	senderDone := make(chan struct{})
	go func() {
		defer close(senderDone)
		sent, dropped, gone = s.send(ctx, sub, events)
	}()

	attempt := 0
	for resp != nil {
		forwarded, err := readEvents(readCtx, resp.Body, events)
		resp.Body.Close()
		resp = nil
		if readCtx.Err() != nil {
			break
		}
		if forwarded > 0 {
			attempt = 0
		}
		s.Logf("events %s: stream from %s ended (%s)", sub.id, sub.host, reason(err))
		for resp == nil && readCtx.Err() == nil {
			delay := reconnectDelays[min(attempt, len(reconnectDelays)-1)]
			attempt++
			select {
			case <-readCtx.Done():
				continue
			case <-time.After(delay):
			}
			r, err := s.connect(readCtx, sub)
			if err != nil {
				if readCtx.Err() == nil {
					s.Logf("events %s: reconnect to %s failed (%s)", sub.id, sub.host, reason(err))
				}
				continue
			}
			resp = r
			s.Logf("events %s: reconnected to %s", sub.id, sub.host)
		}
	}
	close(events)
	<-senderDone

	why := "unsubscribed or shutting down"
	switch {
	case gone:
		why = "kanvas no longer wants it"
	case ctx.Err() == nil:
		why = "max_seconds reached"
	}
	s.Logf("events %s: stopped (%s); %d batches sent, %d dropped", sub.id, why, sent, dropped)
}

// send batches events and posts them; it returns when events is closed or
// Kanvas says the subscription is gone (cancelling it).
func (s *Subscriptions) send(ctx context.Context, sub *subscription, events <-chan []byte) (sent, dropped int, gone bool) {
	t := time.NewTicker(eventFlushInterval)
	defer t.Stop()
	var batch []byte
	// flush reports false once Kanvas no longer wants the subscription.
	flush := func() bool {
		if len(batch) == 0 {
			return true
		}
		err := s.post(ctx, sub.id, batch)
		batch = nil
		switch {
		case err == nil:
			sent++
		case errors.Is(err, ErrStreamGone):
			gone = true
			sub.cancel()
			return false
		default:
			dropped++
			if ctx.Err() == nil {
				s.Logf("events %s: batch dropped after retries: %s", sub.id, reason(err))
			}
		}
		return true
	}
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				flush()
				return sent, dropped, gone
			}
			if len(batch) > 0 && len(batch)+len(ev) > eventBatchSize && !flush() {
				return sent, dropped, gone
			}
			batch = append(batch, ev...)
			if len(batch) >= eventBatchSize && !flush() {
				return sent, dropped, gone
			}
		case <-t.C:
			if !flush() {
				return sent, dropped, gone
			}
		}
	}
}

func (s *Subscriptions) post(ctx context.Context, id string, chunk []byte) error {
	var err error
	for attempt := 0; ; attempt++ {
		err = s.Sink(ctx, id, chunk)
		if err == nil || errors.Is(err, ErrStreamGone) || attempt >= len(eventRetryDelays) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(eventRetryDelays[attempt]):
		}
	}
}

// readEvents forwards each complete event (its lines, each ending in "\n",
// and the blank line that ends it) until the stream ends. Comment-only events
// are dropped, and so is a partial event at the end.
func readEvents(ctx context.Context, body io.Reader, out chan<- []byte) (int, error) {
	r := bufio.NewReaderSize(body, 64<<10)
	var ev, line []byte
	hasField, oversize, blank := false, false, true
	forwarded := 0
	for {
		frag, err := r.ReadSlice('\n')
		blank = blank && len(bytes.TrimRight(frag, "\r\n")) == 0
		if !oversize {
			line = append(line, frag...)
			oversize = len(ev)+len(line) > maxEventSize
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return forwarded, err
		}
		if !blank {
			if !oversize {
				trimmed := bytes.TrimRight(line, "\r\n")
				hasField = hasField || trimmed[0] != ':'
				ev = append(ev, trimmed...)
				ev = append(ev, '\n')
			}
			line, blank = line[:0], true
			continue
		}
		line = line[:0]
		if hasField && !oversize {
			select {
			case out <- append(ev, '\n'):
				forwarded++
			case <-ctx.Done():
				return forwarded, ctx.Err()
			}
		}
		ev, hasField, oversize = nil, false, false
	}
}

// loopbackURL accepts only http(s) URLs on 127.0.0.1, ::1 or localhost and
// returns host:port for logging.
func loopbackURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", errors.New("url is not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("url must be http or https")
	}
	if u.User != nil {
		return "", errors.New("url must not carry credentials; use username and password")
	}
	switch strings.ToLower(u.Hostname()) {
	case "127.0.0.1", "::1", "localhost":
		return u.Host, nil
	}
	return "", fmt.Errorf("url host %s is not loopback (127.0.0.1, ::1 or localhost)", u.Hostname())
}

// reason is an error without the request URL net/http puts in front of it.
func reason(err error) string {
	if err == nil {
		return "EOF"
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		err = uerr.Err
	}
	return err.Error()
}
