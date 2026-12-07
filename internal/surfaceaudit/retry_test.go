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
	"strconv"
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

// TestRetrySurfaceFollowsASendHandedToARetryHelper — review 2026-12-06 P2-a.
// A retry helper that takes the send as a function value calls a parameter,
// which has no static callee, so its loop reached nothing and the surface
// stayed empty while `svc call` fired three times. A loop that calls a
// function-typed parameter reaches whatever the call sites pass for it — a
// closure, a method value, or the parameter of a wrapper that forwards it
// (D-372).
func TestRetrySurfaceFollowsASendHandedToARetryHelper(t *testing.T) {
	files := retryModule(retryGated, map[string]string{
		"internal/cmd/wrap.go": `package cmd

import (
	"context"

	"example.com/fx/internal/haapi"
)

func withRetry(n int, f func() error) error {
	var err error
	for i := 0; i < n; i++ {
		if err = f(); err == nil {
			return nil
		}
	}
	return err
}

// twice forwards the send it is given to withRetry, one hop further away.
func twice(f func() error) error { return withRetry(2, f) }

func attempt(n int, f func(context.Context) error, ctx context.Context) error {
	for range n {
		if f(ctx) == nil {
			return nil
		}
	}
	return nil
}

func runUnlock(ctx context.Context, c *haapi.Client) error {
	return withRetry(3, func() error { return c.CallService(ctx, "lock", "unlock") })
}

func runOpen(ctx context.Context, c *haapi.Client) error {
	return twice(func() error { return c.CallService(ctx, "cover", "open") })
}

func runPing(ctx context.Context, c *haapi.Client) error {
	return attempt(3, c.Ping, ctx)
}
`,
		"internal/haapi/ping.go": `package haapi

import "context"

// Ping is a service call, spelled as a method value at its call site.
func (c *Client) Ping(ctx context.Context) error { return c.CallService(ctx, "system", "ping") }
`,
	})
	keys, res := retryFixture(t, files)
	want := []string{
		"internal/cmd/wrap.go:attempt [repeats without httpretry]",
		"internal/cmd/wrap.go:withRetry [repeats without httpretry]",
	}
	if got := unclassifiedKeys(res); !slices.Equal(got, want) {
		t.Errorf("a retry helper handed the send as a function value: unclassified %q, want %q; sites %q",
			got, want, keys)
	}
}

// TestRetrySurfaceReadsWhereTheRangeElementGoes — review 2026-12-06 P2-b. A
// backoff ranged over its delays reads the element — in time.Sleep — and was
// classified a fan-out, one request per element. A range is a fan-out only
// when its element (or a value computed from it) reaches the send; an element
// read only by the pause between attempts makes the loop a repeater (D-372).
func TestRetrySurfaceReadsWhereTheRangeElementGoes(t *testing.T) {
	files := retryModule(retryGated, map[string]string{
		"internal/cmd/backoff.go": `package cmd

import (
	"context"
	"time"

	"example.com/fx/internal/haapi"
)

func runBackoff(ctx context.Context, c *haapi.Client) error {
	var err error
	for _, d := range []time.Duration{time.Second, 2 * time.Second} {
		time.Sleep(d)
		if err = c.CallService(ctx, "lock", "unlock"); err == nil {
			return nil
		}
	}
	return err
}

// A fan-out whose element reaches the send through a value computed from it.
func runEach(ctx context.Context, c *haapi.Client, ids []string) error {
	for _, id := range ids {
		svc := "turn_on_" + id
		if err := c.CallService(ctx, "light", svc); err != nil {
			return err
		}
	}
	return nil
}

// A fan-out whose send sits in a closure the loop calls.
func runEachLater(ctx context.Context, c *haapi.Client, ids []string) error {
	for _, id := range ids {
		send := func() error { return c.CallService(ctx, "light", id) }
		if err := send(); err != nil {
			return err
		}
	}
	return nil
}
`,
	})
	keys, res := retryFixture(t, files)
	want := []string{"internal/cmd/backoff.go:runBackoff [repeats without httpretry]"}
	if got := unclassifiedKeys(res); !slices.Equal(got, want) {
		t.Errorf("a ranged backoff: unclassified %q, want %q; sites %q", got, want, keys)
	}
}

// TestRetryRowsBindToOneLoopAndRefuseProof — review 2026-12-06 P2-c and its
// P3. An exempt row for a function's one chunk loop absorbed any retry added
// beside it, because the key was file:fn and a verdict (D-371: the key counts
// the loops); and a `[repeats without httpretry]` row could claim proven,
// though nothing can prove an unguarded repeat of a non-idempotent send safe
// (D-370: the gate reports it misbound).
func TestRetryRowsBindToOneLoopAndRefuseProof(t *testing.T) {
	const chunks = `package cmd

import (
	"context"

	"example.com/fx/internal/haapi"
)

func runChunks(ctx context.Context, c *haapi.Client, n int) {
	for range n {
		_ = c.CallService(ctx, "recorder", "purge")
	}
	SECOND
}
`
	const key = "internal/cmd/chunks.go:runChunks [repeats without httpretry]"
	manifest := func(row string) string {
		return "#ceiling 0\n" + gatedRow + " = proven: TestPostNotRetriedOn5xx\n" + key + row + "\n"
	}
	exempt := " = exempt: each pass purges a different chunk of the recorder"

	files := retryModule(retryGated, map[string]string{
		"internal/cmd/chunks.go":      strings.Replace(chunks, "SECOND", "", 1),
		"dev/surfaces/retry.manifest": manifest(exempt),
	})
	if _, res := retryFixture(t, files); res.Failed() {
		t.Fatalf("the baseline (one loop, exempt) is red:%s", res.Report())
	}

	files["internal/cmd/chunks.go"] = strings.Replace(chunks, "SECOND",
		`for range 3 {
		if c.CallService(ctx, "lock", "unlock") == nil {
			break
		}
	}`, 1)
	_, res := retryFixture(t, files)
	if !slices.Equal(unclassifiedKeys(res), []string{key + " ×2"}) {
		t.Errorf("a second loop beside an exempt one was absorbed by its row:%s", res.Report())
	}
	// The ×2 site names both loops, so whoever re-justifies the row reads the
	// one that was added, not only the one the old reason was written for
	// (review 2026-12-06 of #281, P3).
	var loopLines []string
	for i, l := range strings.Split(files["internal/cmd/chunks.go"], "\n") {
		if strings.Contains(l, "for range") {
			loopLines = append(loopLines, strconv.Itoa(i+1))
		}
	}
	if len(res.Unclassified) == 1 {
		if want := "loops at lines " + strings.Join(loopLines, ", "); !strings.Contains(res.Unclassified[0].Note, want) {
			t.Errorf("the ×2 site does not name every loop (%s): %q", want, res.Unclassified[0].Note)
		}
		if got, want := strconv.Itoa(res.Unclassified[0].Line), loopLines[0]; got != want {
			t.Errorf("the site points at line %s, want the first loop's line %s", got, want)
		}
	}
	if len(res.Recounted) != 1 || !strings.Contains(res.Report(), "count changed 1→2") {
		t.Errorf("the second loop was not reported as a changed count of the exempt row:%s", res.Report())
	}

	files["internal/cmd/chunks.go"] = strings.Replace(chunks, "SECOND", "", 1)
	files["dev/surfaces/retry.manifest"] = manifest(" = proven: TestPostNotRetriedOn5xx")
	if _, res := retryFixture(t, files); len(res.Misbound) != 1 {
		t.Errorf("a proven row on an unguarded repeat was accepted:%s", res.Report())
	}
}
