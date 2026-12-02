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
	_, _ = c.RefReplace(ctx, "a", "b", true, nil, nil)
	_, _ = c.RestoreTrash(ctx, "20261129T143005Z", true)
	_, _ = c.EmptyTrash(ctx, 60, true)
	_, _ = c.CreateHelper(ctx, "x:\n  name: y\n", "input_boolean")
	_, _ = c.CreateTemplate(ctx, "x", "sensor")
	_, _ = c.WriteScriptDef(ctx, "x", "x:\n  sequence: []\n", true)

	wantJSON := []string{"POST /v1/ref/replace", "POST /v1/config/helper", "POST /v1/config/trash/restore", "POST /v1/config/trash/empty"}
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

// TestConfirmedWritesAreNeverRetried (D-269, D-283, D-320, D-323): the confirmed send of a
// write that is not repeatable goes out exactly once, whatever comes back — a
// 5xx or a connection dropped before the answer. `config rm`'s move would,
// retried, find the path gone and answer 404 over a move that happened; a
// `config trash restore` that happened answers a retry 409. Only the signed-401
// re-sign survives the send-once mark. The rm dry run, a DELETE that changes
// nothing, still retries a 5xx.
func TestConfirmedWritesAreNeverRetried(t *testing.T) {
	sends := []struct {
		name string
		send func(*Client) error
	}{
		{"config rm --confirm", func(c *Client) error {
			_, err := c.RemoveConfigPath(context.Background(), "x", false)
			return err
		}},
		{"config trash restore --confirm", func(c *Client) error {
			_, err := c.RestoreTrash(context.Background(), "20261129T143005Z", false)
			return err
		}},
		// D-320: a removal retried after it happened would be refused as a key
		// no longer in the file, over a cut that was written.
		{"config block-rm --confirm", func(c *Client) error {
			_, err := c.RemoveConfigBlock(context.Background(), "packages/a.yaml", "shell_command.x", false)
			return err
		}},
		// D-323: deletions for good; a retry would report less than went.
		{"config trash empty --confirm", func(c *Client) error {
			_, err := c.EmptyTrash(context.Background(), 60, false)
			return err
		}},
	}
	failures := []struct {
		name string
		fail func(http.ResponseWriter)
	}{
		{"503", func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }},
		{"500", func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }},
		{"connection dropped", func(w http.ResponseWriter) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				panic("the test server's writer cannot be hijacked")
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}},
	}
	for _, s := range sends {
		for _, f := range failures {
			t.Run(s.name+"/"+f.name, func(t *testing.T) {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					f.fail(w)
				}))
				defer srv.Close()
				if err := s.send(New(srv.URL, "t")); err == nil {
					t.Fatalf("a %s was reported as success", f.name)
				}
				if got := calls.Load(); got != 1 {
					t.Errorf("sent %d times, want exactly 1", got)
				}
			})
		}
	}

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
	if _, err := New(srv.URL, "t").RemoveConfigPath(context.Background(), "x", true); err != nil {
		t.Fatalf("the rm dry run should recover after one 5xx: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("the rm dry run was sent %d times, want 2 (one retry)", got)
	}
}
