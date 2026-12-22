package desktop

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	maxResponse    = 25 << 20
	defaultTimeout = 45
	maxTimeout     = 120
)

// allowedPrefixes are the controller's computer endpoints; anything else it
// serves (configuration, shutdown) stays out of Kanvas's reach.
var allowedPrefixes = []string{"/health/", "/screenshot/", "/accessibility/", "/mouse/", "/keyboard/", "/actions", "/artifacts/"}

// Request is the desktop.request payload.
type Request struct {
	Method         string          `json:"method"`
	Path           string          `json:"path"`
	Query          map[string]any  `json:"query"`
	Body           json.RawMessage `json:"body"`
	TimeoutSeconds int             `json:"timeout_seconds"`
}

// Response is the controller's answer as Kanvas reads it: JSON when the
// body is JSON, otherwise the raw body base64-encoded. A non-2xx is still a
// response; Kanvas reads Status.
type Response struct {
	Status      int             `json:"status"`
	JSON        json.RawMessage `json:"json"`
	BodyBase64  *string         `json:"body_base64"`
	ContentType string          `json:"content_type"`
}

// Do relays one request to the controller. Errors are only for a refused
// request, no live controller, or a transport failure.
func (s *Supervisor) Do(ctx context.Context, payload json.RawMessage) (*Response, error) {
	var r Request
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("invalid desktop.request payload: %w", err)
	}
	method := strings.ToUpper(r.Method)
	if method != http.MethodGet && method != http.MethodPost {
		return nil, fmt.Errorf("method %q is not allowed; use GET or POST", r.Method)
	}
	if err := checkPath(r.Path); err != nil {
		return nil, err
	}
	query, err := encodeQuery(r.Query)
	if err != nil {
		return nil, err
	}
	timeout := r.TimeoutSeconds
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	timeout = min(timeout, maxTimeout)

	inst, reason := s.current()
	if inst == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotRunning, reason)
	}

	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	u := url.URL{Scheme: "https", Host: "127.0.0.1:" + strconv.Itoa(inst.port), Path: r.Path, RawQuery: query}
	var body io.Reader
	hasBody := len(bytes.TrimSpace(r.Body)) > 0 && string(bytes.TrimSpace(r.Body)) != "null"
	if hasBody {
		body = bytes.NewReader(r.Body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+inst.token)
	req.Header.Set("Accept", "application/json")
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := inst.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("desktop controller request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("reading the desktop controller's response: %w", err)
	}
	if len(raw) > maxResponse {
		return nil, errors.New("desktop controller response is larger than 25 MB")
	}
	out := &Response{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type")}
	switch {
	case len(raw) == 0:
	case json.Valid(raw):
		out.JSON = raw
	default:
		enc := base64.StdEncoding.EncodeToString(raw)
		out.BodyBase64 = &enc
	}
	return out, nil
}

func checkPath(p string) error {
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "?#\\%") || strings.Contains(p, "//") {
		return fmt.Errorf("path %q is not allowed", p)
	}
	for _, c := range p {
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("path %q is not allowed", p)
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return fmt.Errorf("path %q is not allowed", p)
		}
	}
	for _, prefix := range allowedPrefixes {
		if strings.HasPrefix(p, prefix) && (strings.HasSuffix(prefix, "/") || len(p) == len(prefix) || p[len(prefix)] == '/') {
			return nil
		}
	}
	return fmt.Errorf("path %q is not allowed; allowed: %s", p, strings.Join(allowedPrefixes, ", "))
}

// encodeQuery accepts strings, numbers and booleans, or a list of them for
// a repeated parameter.
func encodeQuery(q map[string]any) (string, error) {
	vals := url.Values{}
	for k, v := range q {
		list, ok := v.([]any)
		if !ok {
			list = []any{v}
		}
		for _, item := range list {
			s, err := queryValue(item)
			if err != nil {
				return "", fmt.Errorf("query %q: %w", k, err)
			}
			vals.Add(k, s)
		}
	}
	return vals.Encode(), nil
}

func queryValue(v any) (string, error) {
	switch t := v.(type) {
	case string:
		return t, nil
	case json.Number:
		return t.String(), nil
	case bool:
		return strconv.FormatBool(t), nil
	default:
		return "", fmt.Errorf("unsupported value %v", v)
	}
}
