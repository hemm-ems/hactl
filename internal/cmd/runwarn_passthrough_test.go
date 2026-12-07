package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/manual"
	"github.com/hemm-ems/hactl/internal/mcpserver"
)

// flakyFront is a proxy in front of a rig's Home Assistant whose websocket,
// while armed, refuses every other connection attempt. The client's one retry
// then succeeds and says so at Warn (haapi/websocket.go) — a real Warn, on a
// run that still answers in full.
type flakyFront struct {
	armed    atomic.Bool
	attempts atomic.Int64
	// refuse, when set, replaces the websocket rule: the requests it names
	// fail while armed.
	refuse func(r *http.Request) bool
}

// frontWithFlakyWS points dir's HA_URL at a flakyFront over the rig it named.
func frontWithFlakyWS(t *testing.T, dir string) *flakyFront {
	t.Helper()
	envPath := filepath.Join(dir, ".env")
	env, err := os.ReadFile(envPath) //nolint:gosec // the fixture's .env under t.TempDir(), not user input
	if err != nil {
		t.Fatal(err)
	}
	var target *url.URL
	lines := strings.Split(string(env), "\n")
	for _, l := range lines {
		if v, ok := strings.CutPrefix(l, "HA_URL="); ok {
			if target, err = url.Parse(v); err != nil {
				t.Fatal(err)
			}
		}
	}
	if target == nil {
		t.Fatalf("no HA_URL in %s", envPath)
	}
	f := &flakyFront{}
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.armed.Load() && f.refuses(r) {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	for i, l := range lines {
		if strings.HasPrefix(l, "HA_URL=") {
			lines[i] = "HA_URL=" + srv.URL
		}
	}
	if err := os.WriteFile(envPath, []byte(strings.Join(lines, "\n")), 0o600); err != nil { //nolint:gosec // test fixture dir from t.TempDir(), not user input
		t.Fatal(err)
	}
	return f
}

func (f *flakyFront) refuses(r *http.Request) bool {
	if f.refuse != nil {
		return f.refuse(r)
	}
	return r.URL.Path == "/api/websocket" && f.attempts.Add(1)%2 == 1
}

// runWithStderr runs args with the run's stderr captured, as an MCP call does.
func runWithStderr(t *testing.T, args []string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err = RunWithOutputContext(mcpserver.WithStderr(context.Background(), &errOut), args, &out)
	return out.String(), errOut.String(), err
}

// TestPassthroughDocumentsNeverCarryRunWarnings: a document that is Home
// Assistant's own — the dashboard config `dash show` prints whole, one view of
// it, a trace under --full, a service's response — is the caller's to feed
// back (`dash save --file`), so the run's `warnings` never go into it (D-387,
// revised): the output is byte-identical to a run that did not warn, and the
// warning goes to stderr instead.
func TestPassthroughDocumentsNeverCarryRunWarnings(t *testing.T) {
	const (
		retryWarn    = "websocket connection failed, retrying once"
		registryWarn = "could not check the service registry"
	)

	dash := buildDocumentFixture(t)
	dashFront := frontWithFlakyWS(t, dash.dir)

	traceJSON := `{"run_id":"run-001","domain":"automation","item_id":"climate_schedule","timestamp":{"start":"2026-01-01T10:00:00Z"},"script_execution":"finished","last_step":"action/0","trace":{"action/0":[{"path":"action/0","timestamp":"2026-01-01T10:00:01Z"}]}}`
	trace := startCmdServer(t, map[string]any{"trace/get": json.RawMessage(traceJSON)}, nil)
	traceFront := frontWithFlakyWS(t, trace.dir)

	svc := shownAnswerRig(t)
	svcFront := frontWithFlakyWS(t, svc.dir)
	// No websocket here: the service registry read fails instead, which the
	// call reports at Warn and goes on ("the plan below is unverified").
	svcFront.refuse = func(r *http.Request) bool { return r.Method == http.MethodGet && r.URL.Path == "/api/services" }
	svcArgs := []string{"svc", "call", "light.turn_on", "--data", `{"entity_id":"light.a"}`, "--return", "--json"}

	for _, tc := range []struct {
		name  string
		dir   string
		front *flakyFront
		args  []string
		warn  string
		prep  func(t *testing.T)
	}{
		{name: "dash show --json", dir: dash.dir, front: dashFront, args: []string{"dash", "show", "main", "--json"}},
		{name: "dash show --raw", dir: dash.dir, front: dashFront, args: []string{"dash", "show", "main", "--raw"}},
		{name: "dash show --view --json", dir: dash.dir, front: dashFront, args: []string{"dash", "show", "main", "--view", "overview", "--json"}},
		{name: "dash show --view", dir: dash.dir, front: dashFront, args: []string{"dash", "show", "main", "--view", "overview"}},
		{name: "trace show --full --json", dir: trace.dir, front: traceFront, args: []string{"trace", "show", "automation.climate_schedule/run-001", "--full", "--json"}},
		{
			name: "svc call --return --json --confirm", dir: svc.dir, front: svcFront,
			args: append(append([]string{}, svcArgs...), "--confirm"), warn: registryWarn,
			prep: func(t *testing.T) {
				t.Helper()
				if out, err := runPolicyCLI(t, svc.dir, svcArgs...); err != nil {
					t.Fatalf("preview: %v\n%s", err, out)
				}
				recordWitness(stateCacheDir(svc.dir), manual.SessionKey(), "hactl svc call", []string{"light.turn_on"}, time.Now())
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := append(append([]string{"hactl"}, tc.args...), "--dir", tc.dir, "--tokensmax", "0")

			tc.front.armed.Store(false)
			if tc.prep != nil {
				tc.prep(t)
			}
			want, _, err := runWithStderr(t, full)
			if err != nil {
				t.Fatalf("calm run: %v\n%s", err, want)
			}

			tc.front.armed.Store(true)
			tc.front.attempts.Store(0)
			if tc.prep != nil {
				tc.prep(t)
			}
			got, stderr, err := runWithStderr(t, full)
			tc.front.armed.Store(false)
			if err != nil {
				t.Fatalf("warned run: %v\n%s", err, got)
			}
			warn := tc.warn
			if warn == "" {
				warn = retryWarn
			}
			if !strings.Contains(stderr, warn) {
				t.Fatalf("the rig forced no Warn (stderr %q) — the case proves nothing", stderr)
			}
			if got != want {
				t.Errorf("Home Assistant's document changed because the run warned:\n--- calm\n%s\n--- warned\n%s", want, got)
			}
		})
	}
}
