package companion

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
)

func TestShouldRetry_Idempotency(t *testing.T) {
	transportErr := errors.New("boom")
	dialErr := &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}

	cases := []struct {
		name   string
		err    error
		status int
		signed bool
		method string
		want   bool
	}{
		{"GET transport error retries", transportErr, 0, false, http.MethodGet, true},
		{"PUT transport error retries", transportErr, 0, false, http.MethodPut, true},
		{"DELETE transport error retries", transportErr, 0, false, http.MethodDelete, true},
		{"POST generic transport error does NOT retry", transportErr, 0, false, http.MethodPost, false},
		{"POST connection-refused retries (never sent)", dialErr, 0, false, http.MethodPost, true},
		{"GET 5xx retries", nil, 503, false, http.MethodGet, true},
		{"POST 5xx does NOT retry", nil, 503, false, http.MethodPost, false},
		{"POST signed 401 retries", nil, http.StatusUnauthorized, true, http.MethodPost, true},
		{"GET 200 does not retry", nil, 200, false, http.MethodGet, false},
		{"unsigned 401 does not retry", nil, http.StatusUnauthorized, false, http.MethodGet, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldRetry(tc.err, tc.status, tc.signed, tc.method); got != tc.want {
				t.Errorf("shouldRetry(%v, %d, %v, %s) = %v, want %v", tc.err, tc.status, tc.signed, tc.method, got, tc.want)
			}
		})
	}
}

// TestPostNotRetriedOn5xx proves a non-idempotent create is issued exactly once
// even when the server 5xxs — retrying could duplicate the create.
func TestPostNotRetriedOn5xx(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := New(srv.URL, "t")
	if _, err := c.CreateScriptDef(context.Background(), "probe:\n  alias: x\n"); err == nil {
		t.Fatal("expected error from 500")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("POST create issued %d times, want exactly 1 (no retry on 5xx)", got)
	}
}

// TestGetRetriedOn5xx confirms idempotent reads still retry (recovering after a
// transient 5xx).
func TestGetRetriedOn5xx(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"files":[]}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "t")
	if _, err := c.ListConfigFiles(context.Background()); err != nil {
		t.Fatalf("GET should recover after one 5xx: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("GET issued %d times, want 2 (one retry)", got)
	}
}

// TestContentTypePerEndpoint pins the Content-Type each write endpoint sends so
// it matches the OpenAPI spec (json for ref-replace + helpers, text/plain else).
func TestContentTypePerEndpoint(t *testing.T) {
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen[r.Method+" "+r.URL.Path] = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","changes":[]}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "t")
	ctx := context.Background()
	_, _ = c.RefReplace(ctx, "a", "b", true, nil)
	_, _ = c.CreateHelper(ctx, "x:\n  name: y\n", "input_boolean")
	_, _ = c.CreateTemplate(ctx, "x", "sensor")
	_, _ = c.WriteScriptDef(ctx, "x", "x:\n  sequence: []\n", true)

	wantJSON := []string{"POST /v1/ref/replace", "POST /v1/config/helper"}
	for _, key := range wantJSON {
		if seen[key] != mimeJSON {
			t.Errorf("%s Content-Type = %q, want %q", key, seen[key], mimeJSON)
		}
	}
	wantText := []string{"POST /v1/config/template", "PUT /v1/config/script"}
	for _, key := range wantText {
		if seen[key] != mimeText {
			t.Errorf("%s Content-Type = %q, want %q", key, seen[key], mimeText)
		}
	}
}

// TestConfirmedConfigRmIsNeverRetried (D-269): the move a confirmed `config rm`
// sends is idempotent by method but not by effect — a 5xx after the rename
// would, retried, find the path gone and answer 404 over a move that happened.
// It is sent once; the dry run, which changes nothing, still retries.
func TestConfirmedConfigRmIsNeverRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"dry_run","path":"x","kind":"file","files":1,"bytes":1,"moved":["x"],"loaded":false}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "t")

	if _, err := c.RemoveConfigPath(context.Background(), "x", true); err != nil {
		t.Fatalf("the dry run should recover after one 5xx: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("the dry run was sent %d times, want 2 (one retry)", got)
	}

	calls.Store(0)
	if _, err := c.RemoveConfigPath(context.Background(), "x", false); err == nil {
		t.Fatal("the confirmed move answered 503 and was reported as success")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("the confirmed move was sent %d times, want exactly 1 (D-269)", got)
	}
}
