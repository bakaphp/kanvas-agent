package desktop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

type seen struct {
	method, path, query, auth, contentType, body string
}

// noca starts a TLS server standing in for the controller and makes it the
// supervisor's live instance.
func noca(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*Supervisor, chan seen) {
	t.Helper()
	got := make(chan seen, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(b)}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	p, _ := strconv.Atoi(port)
	s := New(t.TempDir(), nil)
	s.setUp(&instance{port: p, token: "tok-123", client: srv.Client()})
	return s, got
}

func do(t *testing.T, s *Supervisor, payload string) (*Response, error) {
	t.Helper()
	return s.Do(context.Background(), json.RawMessage(payload))
}

func TestRequestRefusesPathsAndMethods(t *testing.T) {
	s, got := noca(t, func(w http.ResponseWriter, r *http.Request) {})
	for _, payload := range []string{
		`{"method":"GET","path":"/config"}`,
		`{"method":"GET","path":"/shutdown"}`,
		`{"method":"GET","path":"screenshot/"}`,
		`{"method":"GET","path":"/screenshot/../config"}`,
		`{"method":"GET","path":"/health/../../admin"}`,
		`{"method":"GET","path":"/actionsx"}`,
		`{"method":"GET","path":"/screenshot/?x=1"}`,
		`{"method":"GET","path":"/screenshot/%2e%2e/config"}`,
		`{"method":"GET","path":"//screenshot/"}`,
		`{"method":"DELETE","path":"/screenshot/"}`,
		`{"method":"PUT","path":"/mouse/click"}`,
		`{"method":"GET","path":"/screenshot/","query":{"a":{"b":1}}}`,
		`not json`,
	} {
		if _, err := do(t, s, payload); err == nil {
			t.Errorf("%s was accepted", payload)
		}
	}
	select {
	case r := <-got:
		t.Errorf("a refused request reached the controller: %+v", r)
	default:
	}
}

func TestRequestForwardsAndReturnsJSON(t *testing.T) {
	s, got := noca(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"data":{"clicked":true}}`))
	})
	res, err := do(t, s, `{"method":"post","path":"/mouse/click","query":{"display_id":"1","n":2,"flag":true,"tag":["a","b"]},"body":{"x":10,"y":20},"timeout_seconds":5}`)
	if err != nil {
		t.Fatal(err)
	}
	r := <-got
	if r.method != "POST" || r.path != "/mouse/click" || r.auth != "Bearer tok-123" || r.contentType != "application/json" {
		t.Errorf("forwarded = %+v", r)
	}
	if r.query != "display_id=1&flag=true&n=2&tag=a&tag=b" {
		t.Errorf("query = %q", r.query)
	}
	if r.body != `{"x":10,"y":20}` {
		t.Errorf("body = %q", r.body)
	}
	if res.Status != 200 || string(res.JSON) != `{"ok":true,"data":{"clicked":true}}` || res.BodyBase64 != nil || res.ContentType != "application/json" {
		t.Errorf("response = %+v", res)
	}
	out, _ := json.Marshal(res)
	if !strings.Contains(string(out), `"body_base64":null`) {
		t.Errorf("marshalled = %s", out)
	}
}

func TestRequestReturnsBinaryAsBase64AndNoBodyOnGet(t *testing.T) {
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}
	s, got := noca(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpeg)
	})
	res, err := do(t, s, `{"method":"GET","path":"/screenshot/","query":{"display_id":"1","format":"jpeg"},"body":null}`)
	if err != nil {
		t.Fatal(err)
	}
	r := <-got
	if r.method != "GET" || r.path != "/screenshot/" || r.body != "" || r.contentType != "" {
		t.Errorf("forwarded = %+v", r)
	}
	if res.JSON != nil || res.BodyBase64 == nil || *res.BodyBase64 != base64.StdEncoding.EncodeToString(jpeg) || res.ContentType != "image/jpeg" {
		t.Errorf("response = %+v", res)
	}
	out, _ := json.Marshal(res)
	if !strings.Contains(string(out), `"json":null`) {
		t.Errorf("marshalled = %s", out)
	}
}

func TestRequestPassesNon2xxThrough(t *testing.T) {
	s, _ := noca(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"permission_denied"}}`))
	})
	res, err := do(t, s, `{"method":"POST","path":"/actions","body":{"type":"click"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != http.StatusForbidden || !strings.Contains(string(res.JSON), "permission_denied") {
		t.Errorf("response = %+v", res)
	}
}

func TestRequestWhenNotRunning(t *testing.T) {
	s := New(t.TempDir(), nil)
	_, err := do(t, s, `{"method":"GET","path":"/health/ready"}`)
	if !errors.Is(err, ErrNotRunning) || err.Error() != "desktop worker is not running: not started" {
		t.Errorf("err = %v", err)
	}
}

func TestRequestTransportFailureIsAnError(t *testing.T) {
	s, _ := noca(t, func(w http.ResponseWriter, r *http.Request) {})
	inst, _ := s.current()
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	inst.port = l.Addr().(*net.TCPAddr).Port
	l.Close()
	if _, err := do(t, s, `{"method":"GET","path":"/health/live"}`); err == nil || !strings.Contains(err.Error(), "request failed") {
		t.Errorf("err = %v", err)
	}
}
