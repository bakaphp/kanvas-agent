package kanvas

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadiness(t *testing.T) {
	status, body := http.StatusOK, `{"ready":false,"problems":["node is not installed"]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/runner/readiness" || r.Header.Get("X-Kanvas-Machine-Token") != "tok" {
			t.Errorf("%s %s token %q", r.Method, r.URL.Path, r.Header.Get("X-Kanvas-Machine-Token"))
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := New(srv.URL, "app", "test")
	c.MachineToken = "tok"

	r, err := c.Readiness(context.Background())
	if err != nil || r.Ready || len(r.Problems) != 1 || r.Problems[0] != "node is not installed" {
		t.Fatalf("readiness = %+v, %v", r, err)
	}

	status, body = http.StatusOK, `{"ready":true,"problems":[]}`
	if r, err := c.Readiness(context.Background()); err != nil || !r.Ready {
		t.Fatalf("readiness = %+v, %v", r, err)
	}

	status, body = http.StatusConflict, `{"message":"Machine is not online."}`
	if _, err := c.Readiness(context.Background()); !errors.Is(err, ErrNotOnline) {
		t.Fatalf("409 err = %v", err)
	}

	status = http.StatusUnauthorized
	if _, err := c.Readiness(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("401 err = %v", err)
	}
}
