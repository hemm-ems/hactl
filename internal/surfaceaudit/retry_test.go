package surfaceaudit_test

// Fixture modules for H-1's retry surface (D-367). The surface used to be a
// hand map of two helpers, both marked safe, with every other helper skipped —
// so it was empty by construction and passed the defect H-1 was written for
// (review 2026-12-06, mutation M18c). Every case below is a module the
// derivation reads the way it reads the product: the binary's import closure,
// its SSA, its loops.

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/surfaceaudit"
)

const retryPredicate = `package httpretry

func IsIdempotent(method string) bool { return method != "POST" && method != "PATCH" }

func NeverSent(err error) bool { return err == nil }
`

// retryClient is a REST client whose POST and GET both route through one retry
// helper, gated as haapi's is. GATE is where the predicate is consulted.
const retryClient = `package haapi

import (
	"context"
	"net/http"

	"example.com/fx/internal/httpretry"
)

type Client struct {
	base string
	hc   *http.Client
}

var _ = httpretry.IsIdempotent

func (c *Client) doGet(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	return c.doWithRetry(req)
}

func (c *Client) doPost(ctx context.Context, path string, body any) ([]byte, error) {
	_ = body
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	return c.doWithRetry(req)
}

func (c *Client) doWithRetry(req *http.Request) ([]byte, error) {
	for attempt := range 3 {
		resp, err := c.hc.Do(req)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 500 && attempt < 2 GATE {
			continue
		}
		return nil, nil
	}
	return nil, nil
}

func (c *Client) CallService(ctx context.Context, domain, service string) error {
	_, err := c.doPost(ctx, "/api/services/"+domain+"/"+service, nil)
	return err
}

func (c *Client) States(ctx context.Context) error {
	_, err := c.doGet(ctx, "/api/states")
	return err
}
`

const retryGated = "&& httpretry.IsIdempotent(req.Method)"

// retryCmd is the command layer: a service call, a fan-out over targets and a
// poll of a read — none of them a repeater.
const retryCmd = `package cmd

import (
	"context"

	"example.com/fx/internal/haapi"
)

func Main() {}

func runSvcCall(ctx context.Context, c *haapi.Client) error { return c.CallService(ctx, "notify", "x") }

// A fan-out: one request per target, the element read in the body.
func runLightsOn(ctx context.Context, c *haapi.Client, lights []string) error {
	for _, l := range lights {
		if err := c.CallService(ctx, "light", l); err != nil {
			return err
		}
	}
	return nil
}

// A poll of a read: repeating a GET is what H-1 allows.
func runWait(ctx context.Context, c *haapi.Client) error {
	for {
		if err := c.States(ctx); err == nil {
			return nil
		}
	}
}

// A websocket read in a loop: no write, no site.
func runAreas(ctx context.Context, ws *haapi.WSClient) error {
	for i := 0; i < 2; i++ {
		if err := ws.AreaRegistryList(ctx); err == nil {
			return nil
		}
	}
	return nil
}
`

const gatedRow = "internal/haapi/client.go:(*Client).doWithRetry [gated by httpretry]"

func retryModule(gate string, extra map[string]string) map[string]string {
	files := map[string]string{
		"cmd/hactl/main.go":               moduleMain,
		"internal/haapi/ws.go":            moduleWS,
		"internal/haapi/client.go":        strings.Replace(retryClient, "GATE", gate, 1),
		"internal/httpretry/httpretry.go": retryPredicate,
		"internal/cmd/cmd.go":             retryCmd,
		"dev/surfaces/retry.manifest":     "#ceiling 0\n" + gatedRow + " = proven: TestPostNotRetriedOn5xx\n",
	}
	maps.Copy(files, extra)
	return files
}

// retryFixture derives the retry surface of a fixture module and checks it
// against the fixture's manifest, which proves the gated helper and nothing
// else.
func retryFixture(t *testing.T, files map[string]string) ([]string, surfaceaudit.Result) {
	t.Helper()
	root := writeModule(t, files)
	s, err := surfaceaudit.RetrySurface(root)
	if err != nil {
		t.Fatalf("deriving the retry surface: %v", err)
	}
	keys := make([]string, 0, len(s.Sites))
	for _, site := range s.Sites {
		keys = append(keys, site.Key)
	}
	m, err := surfaceaudit.LoadManifest(root, s.Name)
	if err != nil {
		t.Fatalf("loading the fixture manifest: %v", err)
	}
	return keys, surfaceaudit.Check(s, m, func(string) bool { return true })
}

// TestRetrySurfaceDerivesTheFixtureExactly — the "before" of every case below:
// the gated helper is the one site, and a fan-out, a poll of a read and a
// websocket read loop are none.
func TestRetrySurfaceDerivesTheFixtureExactly(t *testing.T) {
	keys, res := retryFixture(t, retryModule(retryGated, nil))
	if want := []string{gatedRow}; !slices.Equal(keys, want) {
		t.Errorf("sites %q, want %q", keys, want)
	}
	if res.Failed() {
		t.Errorf("the baseline fixture is red:%s", res.Report())
	}
}

// TestRetrySurfaceGoesRedWhenTheHelperStopsAskingThePredicate — mutation (a):
// the retry helper every POST routes through re-sends on 5xx without asking
// httpretry (M18 one layer down; what flipping `postHelpers["doPost"]` modelled
// in the hand map). The proven row goes stale and the helper is unclassified.
func TestRetrySurfaceGoesRedWhenTheHelperStopsAskingThePredicate(t *testing.T) {
	files := retryModule("", nil)
	files["internal/haapi/client.go"] = strings.Replace(files["internal/haapi/client.go"], "var _ = httpretry.IsIdempotent", "var _ = httpretry.NeverSent", 1)
	keys, res := retryFixture(t, files)
	want := "internal/haapi/client.go:(*Client).doWithRetry [repeats without httpretry]"
	if !slices.Contains(keys, want) {
		t.Errorf("an ungated retry helper is not a site; sites %q", keys)
	}
	if !res.Failed() || len(res.Stale) != 1 || !slices.Contains(unclassifiedKeys(res), want) {
		t.Errorf("the gate did not go red on the ungated helper (stale %v, unclassified %v)", res.Stale, unclassifiedKeys(res))
	}
}

// TestRetrySurfaceGoesRedOnALoopAroundCallService — mutation (b), lane D's
// M18c: a three-attempt loop around CallService, used by `svc call`. The
// predicate the helper below CallService consults gates that helper's own
// loop, never a loop around a caller of the send.
func TestRetrySurfaceGoesRedOnALoopAroundCallService(t *testing.T) {
	files := retryModule(retryGated, map[string]string{
		"internal/haapi/reliably.go": `package haapi

import "context"

// CallServiceReliably calls a service and tries again when HA answers 5xx.
func (c *Client) CallServiceReliably(ctx context.Context, domain, service string) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		err := c.CallService(ctx, domain, service)
		if err == nil {
			return nil
		}
		lastErr = err
	}
	return lastErr
}
`,
	})
	files["internal/cmd/cmd.go"] = strings.Replace(files["internal/cmd/cmd.go"],
		`return c.CallService(ctx, "notify", "x")`, `return c.CallServiceReliably(ctx, "notify", "x")`, 1)
	keys, res := retryFixture(t, files)
	want := "internal/haapi/reliably.go:(*Client).CallServiceReliably [repeats without httpretry]"
	if !res.Failed() || !slices.Equal(unclassifiedKeys(res), []string{want}) {
		t.Errorf("the gate did not go red on exactly the loop around CallService; sites %q:%s", keys, res.Report())
	}
}

// TestRetrySurfaceSeesEveryRepeaterShape — a repeater is found by its shape and
// what it reaches, never by its name: a loop in the command layer around a
// websocket write, a range whose element is never read, and a wrapper that
// does consult the predicate (a site all the same — it repeats, and a row has
// to say what proves it).
func TestRetrySurfaceSeesEveryRepeaterShape(t *testing.T) {
	files := retryModule(retryGated, map[string]string{
		"internal/cmd/more.go": `package cmd

import (
	"context"

	"example.com/fx/internal/haapi"
	"example.com/fx/internal/httpretry"
)

func runAreaDelete(ctx context.Context, ws *haapi.WSClient, id string) error {
	var err error
	for i := 0; i < 2; i++ {
		if err = ws.AreaRegistryDelete(ctx, id); err == nil {
			return nil
		}
	}
	return err
}

func runTimes(ctx context.Context, c *haapi.Client, targets []string) {
	for range targets {
		_ = c.CallService(ctx, "counter", "increment")
	}
}

func runPolite(ctx context.Context, c *haapi.Client) error {
	var err error
	for range 3 {
		err = c.CallService(ctx, "lock", "unlock")
		if err == nil || !httpretry.NeverSent(err) {
			return err
		}
	}
	return err
}
`,
	})
	keys, _ := retryFixture(t, files)
	for _, want := range []string{
		"internal/cmd/more.go:runAreaDelete [repeats without httpretry]",
		"internal/cmd/more.go:runTimes [repeats without httpretry]",
		"internal/cmd/more.go:runPolite [gated by httpretry]",
	} {
		if !slices.Contains(keys, want) {
			t.Errorf("missing %q; sites %q", want, keys)
		}
	}
}
