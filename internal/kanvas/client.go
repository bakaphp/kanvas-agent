// Package kanvas is the HTTP side of the runner protocol: enrollment, hello,
// heartbeat, command fetch, results and Pusher channel auth.
package kanvas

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
	"strings"
	"time"

	"github.com/bakaphp/kanvas-agent/internal/provision"
)

const DefaultURL = "https://graphapi.kanvas.dev"

// ErrUnauthorized means Kanvas rejected the machine token: the machine was
// revoked or deleted and nothing will work until it is enrolled again.
var ErrUnauthorized = errors.New("machine token rejected; enroll this machine again")

// ErrGone is a 404 on a result or chunk post: Kanvas stopped waiting for that
// command. On an event post (404 or 410) it means the subscription is over.
var ErrGone = errors.New("kanvas is no longer waiting for this result")

// ErrNotOnline is a 409 on readiness: the machine's service has not
// connected yet. Retry.
var ErrNotOnline = errors.New("machine is not online yet")

type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("kanvas returned HTTP %d", e.Status)
	}
	return fmt.Sprintf("kanvas returned HTTP %d: %s", e.Status, e.Message)
}

type Client struct {
	BaseURL      string
	AppKey       string
	UserAgent    string
	MachineToken string
	HTTP         *http.Client
}

func New(baseURL, appKey, version string) *Client {
	if baseURL == "" {
		baseURL = DefaultURL
	}
	return &Client{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		AppKey:    appKey,
		UserAgent: "kanvas-agent/" + version,
		HTTP:      &http.Client{Timeout: 60 * time.Second},
	}
}

type MachineInfo struct {
	Hostname     string `json:"hostname"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	AgentVersion string `json:"agent_version"`
}

type EnrollRequest struct {
	Name string `json:"name"`
	MachineInfo
}

// EnrollAuth carries exactly one of a user's bearer token or an admin key.
// Neither is ever stored.
type EnrollAuth struct {
	BearerToken string
	AdminKey    string
	Location    string
}

type Machine struct {
	UUID    string `json:"uuid"`
	Name    string `json:"name"`
	Scope   string `json:"scope"`
	Company struct {
		ID   json.RawMessage `json:"id"`
		Name string          `json:"name"`
	} `json:"company"`
}

type EnrollResponse struct {
	Machine Machine `json:"machine"`
	Token   string  `json:"token"`
}

type HelloRequest struct {
	MachineInfo
	WorkspaceRoot string `json:"workspace_root,omitempty"`
	Capabilities  any    `json:"capabilities"`
}

type PusherConfig struct {
	Key      string `json:"key"`
	Cluster  string `json:"cluster"`
	Channel  string `json:"channel"`
	Event    string `json:"event"`
	AuthPath string `json:"auth_path"`
}

type HelloResponse struct {
	Machine          json.RawMessage      `json:"machine"`
	HeartbeatSeconds int                  `json:"heartbeat_seconds"`
	Pusher           *PusherConfig        `json:"pusher"`
	WorkspaceRoot    string               `json:"workspace_root"`
	Provision        []provision.Artifact `json:"provision"`
}

type Readiness struct {
	Ready    bool     `json:"ready"`
	Problems []string `json:"problems"`
}

type Command struct {
	ID             string          `json:"id"`
	Type           string          `json:"type"`
	Payload        json.RawMessage `json:"payload"`
	TimeoutSeconds int             `json:"timeout_seconds"`
}

type Result struct {
	OK    bool    `json:"ok"`
	Data  any     `json:"data"`
	Error *string `json:"error"`
}

// Login exchanges email and password for a user token through the GraphQL
// login mutation. GraphQL reports failures as HTTP 200 with errors[].
func (c *Client) Login(ctx context.Context, email, password string) (string, error) {
	body := map[string]any{
		"query": "mutation Login($data: LoginInput!) { login(data: $data) { token } }",
		"variables": map[string]any{
			"data": map[string]string{"email": email, "password": password},
		},
	}
	var out struct {
		Data struct {
			Login *struct {
				Token string `json:"token"`
			} `json:"login"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := c.do(ctx, http.MethodPost, "/graphql", body, nil, &out); err != nil {
		return "", err
	}
	if len(out.Errors) > 0 {
		return "", errors.New(out.Errors[0].Message)
	}
	if out.Data.Login == nil || out.Data.Login.Token == "" {
		return "", errors.New("login returned no token")
	}
	return out.Data.Login.Token, nil
}

func (c *Client) Enroll(ctx context.Context, req EnrollRequest, auth EnrollAuth) (*EnrollResponse, error) {
	h := http.Header{}
	if auth.BearerToken != "" {
		h.Set("Authorization", "Bearer "+auth.BearerToken)
	}
	if auth.AdminKey != "" {
		h.Set("X-Kanvas-Key", auth.AdminKey)
	}
	if auth.Location != "" {
		h.Set("X-Kanvas-Location", auth.Location)
	}
	var out EnrollResponse
	if err := c.do(ctx, http.MethodPost, "/v1/runner/enroll", req, h, &out); err != nil {
		return nil, err
	}
	if out.Token == "" {
		return nil, errors.New("enroll returned no machine token")
	}
	return &out, nil
}

func (c *Client) Hello(ctx context.Context, req HelloRequest) (*HelloResponse, error) {
	var out HelloResponse
	if err := c.machine(ctx, http.MethodPost, "/v1/runner/hello", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Heartbeat(ctx context.Context) error {
	return c.machine(ctx, http.MethodPost, "/v1/runner/heartbeat", struct{}{}, nil)
}

// Readiness asks whether the machine can take coding work. A 409 means the
// service has not connected yet and comes back as ErrNotOnline.
func (c *Client) Readiness(ctx context.Context) (*Readiness, error) {
	var out Readiness
	err := c.machine(ctx, http.MethodGet, "/v1/runner/readiness", nil, &out)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict {
		return nil, ErrNotOnline
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Commands(ctx context.Context) ([]Command, error) {
	var out struct {
		Commands []Command `json:"commands"`
	}
	if err := c.machine(ctx, http.MethodGet, "/v1/runner/commands", nil, &out); err != nil {
		return nil, err
	}
	return out.Commands, nil
}

func (c *Client) PostResult(ctx context.Context, id string, res Result) error {
	return goneOn404(c.machine(ctx, http.MethodPost, "/v1/runner/results/"+url.PathEscape(id), res, nil))
}

// PostChunk sends a piece of a streamed command's output.
func (c *Client) PostChunk(ctx context.Context, id string, chunk []byte) error {
	body := map[string]string{"chunk_base64": base64.StdEncoding.EncodeToString(chunk)}
	return goneOn404(c.machine(ctx, http.MethodPost, "/v1/runner/results/"+url.PathEscape(id)+"/chunks", body, nil))
}

// PostEvents sends a batch of complete SSE events from a local subscription.
// A 404 or 410 means Kanvas no longer wants that subscription.
func (c *Client) PostEvents(ctx context.Context, subscriptionID string, chunk []byte) error {
	body := map[string]string{"chunk_base64": base64.StdEncoding.EncodeToString(chunk)}
	err := c.machine(ctx, http.MethodPost, "/v1/runner/subscriptions/"+url.PathEscape(subscriptionID)+"/events", body, nil)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusGone {
		return ErrGone
	}
	return goneOn404(err)
}

func goneOn404(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return ErrGone
	}
	return err
}

const defaultAuthPath = "/v1/runner/broadcasting/auth"

// BroadcastAuth signs a private-channel subscription. authPath comes from
// hello; only a path on this Kanvas is honoured so the machine token is never
// sent to another host.
func (c *Client) BroadcastAuth(ctx context.Context, authPath, socketID, channel string) (string, error) {
	if !strings.HasPrefix(authPath, "/") || strings.HasPrefix(authPath, "//") {
		authPath = defaultAuthPath
	}
	var out struct {
		Auth string `json:"auth"`
	}
	body := map[string]string{"socket_id": socketID, "channel_name": channel}
	if err := c.machine(ctx, http.MethodPost, authPath, body, &out); err != nil {
		return "", err
	}
	if out.Auth == "" {
		return "", errors.New("broadcasting auth returned no signature")
	}
	return out.Auth, nil
}

func (c *Client) machine(ctx context.Context, method, path string, body, out any) error {
	h := http.Header{}
	h.Set("X-Kanvas-Machine-Token", c.MachineToken)
	err := c.do(ctx, method, path, body, h, out)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	return err
}

func (c *Client) do(ctx context.Context, method, path string, body any, headers http.Header, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return err
	}
	for k, vs := range headers {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("X-Kanvas-App", c.AppKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		apiErr := &APIError{Status: resp.StatusCode}
		var msg struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &msg) == nil {
			apiErr.Message = msg.Message
		}
		return apiErr
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode %s %s: %w", method, path, err)
	}
	return nil
}
