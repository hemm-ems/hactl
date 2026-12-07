package haapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hemm-ems/hactl/internal/degeneracy"
	"github.com/hemm-ems/hactl/internal/httpretry"
	"github.com/hemm-ems/hactl/internal/policy/reqgate"
	"github.com/hemm-ems/hactl/internal/policy/request"
)

// Client is a REST client for the Home Assistant API.
//
// HA REST API source: https://github.com/home-assistant/core/blob/dev/homeassistant/components/api/__init__.py
// Config API source: https://github.com/home-assistant/core/blob/dev/homeassistant/components/config/__init__.py
// Repairs API source: https://github.com/home-assistant/core/blob/dev/homeassistant/components/repairs/websocket_api.py
// Logbook API source: https://github.com/home-assistant/core/blob/dev/homeassistant/components/logbook/__init__.py
type Client struct {
	httpClient *http.Client
	baseURL    string
	// basePath is baseURL's own path, which the policy gate strips so a
	// request is mapped by its API path (H-29).
	basePath string
	token    string
}

// DefaultTimeout is the per-request timeout applied to new clients.
// The root command overrides it from the global --timeout flag.
var DefaultTimeout = 30 * time.Second

// WSClient returns a websocket client for the same instance and token, for a
// caller that holds only the REST client and needs one registry read — the
// automation resolver's fallback to the registry's original_name (D-297).
func (c *Client) WSClient() *WSClient {
	return NewWSClient(c.baseURL, c.token)
}

// DialTimeout bounds connection establishment separately from DefaultTimeout,
// so an unreachable host fails in seconds instead of consuming the full
// request timeout (slow queries stay covered by DefaultTimeout). It is a
// ceiling, not a floor: dialBound takes the smaller of it and the caller's
// --timeout (H-23).
const DialTimeout = 5 * time.Second

// New creates a new HA API client.
func New(baseURL, token string) *Client {
	trimmed := strings.TrimRight(baseURL, "/")
	var basePath string
	if u, err := url.Parse(trimmed); err == nil {
		basePath = strings.TrimRight(u.EscapedPath(), "/")
	}
	return &Client{
		baseURL:    trimmed,
		basePath:   basePath,
		token:      token,
		httpClient: HTTPClient(trimmed),
	}
}

// GetAPIStatus calls GET /api/ and returns the raw JSON response body.
func (c *Client) GetAPIStatus(ctx context.Context) ([]byte, error) {
	return c.doGet(ctx, "/api/")
}

// ServerTime returns Home Assistant's own clock, from the Date header of
// GET /api/ — one second fine, and the clock the recorder compiles by
// (TestOracleStatsMergeWire).
func (c *Client) ServerTime(ctx context.Context) (time.Time, error) {
	header, err := c.doGetHeader(ctx, "/api/")
	if err != nil {
		return time.Time{}, err
	}
	t, err := http.ParseTime(header.Get("Date"))
	if err != nil {
		return time.Time{}, fmt.Errorf("the Date header of GET /api/: %w", err)
	}
	return t, nil
}

// GetConfig calls GET /api/config and returns the raw JSON body.
func (c *Client) GetConfig(ctx context.Context) ([]byte, error) {
	return c.doGet(ctx, "/api/config")
}

// GetScriptConfig calls GET /api/config/script/config/<key>: the stored
// config of a script of scripts.yaml, its bare body (not keyed by the script).
// A script defined anywhere else answers 404.
func (c *Client) GetScriptConfig(ctx context.Context, key string) ([]byte, error) {
	return c.doGet(ctx, "/api/config/script/config/"+url.PathEscape(key))
}

// GetAutomationConfig calls GET /api/config/automation/config/<config id>:
// the stored config of an automation of automations.yaml. An automation
// defined anywhere else answers 404.
func (c *Client) GetAutomationConfig(ctx context.Context, id string) ([]byte, error) {
	return c.doGet(ctx, "/api/config/automation/config/"+url.PathEscape(id))
}

// GetStates calls GET /api/states and returns the raw JSON body.
func (c *Client) GetStates(ctx context.Context) ([]byte, error) {
	return c.doGet(ctx, "/api/states")
}

// GetConfigEntries calls GET /api/config/config_entries/entry and returns the raw JSON body.
func (c *Client) GetConfigEntries(ctx context.Context) ([]byte, error) {
	return c.doGet(ctx, "/api/config/config_entries/entry")
}

// GetErrorLog calls GET /api/error_log and returns the raw text body.
func (c *Client) GetErrorLog(ctx context.Context) ([]byte, error) {
	return c.doGet(ctx, "/api/error_log")
}

// GetState calls GET /api/states/<entity_id> and returns the raw JSON body.
func (c *Client) GetState(ctx context.Context, entityID string) ([]byte, error) {
	return c.doGet(ctx, "/api/states/"+entityID)
}

// RenderTemplate calls POST /api/template with the given template string.
func (c *Client) RenderTemplate(ctx context.Context, template string) (string, error) {
	body := map[string]string{"template": template}
	data, err := c.doPost(ctx, "/api/template", body)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ServiceDomain is one entry of GET /api/services: a domain and the services
// it registers, keyed by service name.
type ServiceDomain struct {
	Services map[string]ServiceDescriptor `json:"services"`
	Domain   string                       `json:"domain"`
}

// ErrServiceNotRegistered is LookupService's answer when Home Assistant
// answered, and the answer was "no such service". It is a sentinel rather than
// a nil descriptor so the caller cannot conflate it with "we could not ask",
// which is the distinction the probe exists to preserve.
var ErrServiceNotRegistered = errors.New("service not registered in Home Assistant")

// ServiceList returns every domain GET /api/services reports, with its
// services. An empty list is an error, not an answer: a live Home Assistant
// always registers services, so an empty list is the absence of an answer
// (H-7) — reporting it as "no such service" would refuse calls that work, and
// reporting it as "no services" would turn every service rule into a lint
// no-match.
func (c *Client) ServiceList(ctx context.Context) ([]ServiceDomain, error) {
	body, err := c.doGet(ctx, "/api/services")
	if err != nil {
		return nil, err
	}
	var domains []ServiceDomain
	if unmarshalErr := json.Unmarshal(body, &domains); unmarshalErr != nil {
		return nil, fmt.Errorf("parsing /api/services: %w", unmarshalErr)
	}
	if degErr := degeneracy.Check("/api/services", &domains); degErr != nil {
		return nil, degErr
	}
	if len(domains) == 0 {
		return nil, errors.New("/api/services returned no domains")
	}
	return domains, nil
}

// LookupService returns what Home Assistant publishes about domain.service, or
// nil when HA has no such service registered.
//
// It exists so a dry run can refuse a call --confirm cannot make. `svc call`
// used to preview any string containing a dot without contacting HA at all, so
// "would call: light.turn_onn" was the artifact a human approved before
// --confirm — and --confirm then failed with HA's 400. The manual routes
// "turn X on" through the preview as the verification step; it verified only
// that the argument had a dot in it.
//
// The descriptor rather than a bool, because the same fetch answers the second
// half of the same question: `svc call automation.trigger --data
// '{"target":{"entity_id":[…]}}'` previewed cleanly and 400'd on --confirm,
// because HA validates service data with PREVENT_EXTRA and `target` is not a
// field of that service. What HA accepts is exactly what HA publishes here —
// hactl does not re-derive the rule, it asks (H-2).
//
// A failure to reach /api/services is reported as a transport error and a
// missing service as ErrServiceNotRegistered, so the caller can distinguish
// "HA says no such service" from "we could not ask".
func (c *Client) LookupService(ctx context.Context, domain, service string) (*ServiceDescriptor, error) {
	domains, err := c.ServiceList(ctx)
	if err != nil {
		return nil, err
	}
	for _, d := range domains {
		if d.Domain != domain {
			continue
		}
		desc, ok := d.Services[service]
		if !ok {
			return nil, fmt.Errorf("%s.%s: %w", domain, service, ErrServiceNotRegistered)
		}
		return &desc, nil
	}
	return nil, fmt.Errorf("%s.%s: %w", domain, service, ErrServiceNotRegistered)
}

// ServiceStateChange is one entry of the array POST /api/services answers with:
// a state Home Assistant attributed to this very call, by context.
//
// LastUpdated is HA's own time for that state, as HA writes it (ISO 8601 with
// an offset). It is the one clock reading a call's answer carries, which is
// what `script run` times its run by when it reads HA's log afterwards
// (D-131): the log is stamped on HA's clock, not on the caller's.
type ServiceStateChange struct {
	EntityID    string `json:"entity_id"`
	State       string `json:"state"`
	LastUpdated string `json:"last_updated"`
}

// CallService calls POST /api/services/<domain>/<service> with optional service
// data and returns the state changes HA attributed to the call.
//
// The body used to be discarded (`_, err := c.doPost(…)`), which is why every
// confirmed `svc call` reported the same unqualified success whether it had
// changed an entity or matched nothing at all. HA collects the state-change
// events carrying this call's own context and answers with them, so the one
// signal that distinguishes the two was already on the wire and in hand.
//
// The return is deliberately not an answer to "did it match anything": HA
// reports zero changes both for a call that matched nothing and for one that
// fired asynchronously (`automation.trigger` on a real automation answers `[]`,
// verified against a live instance 2026-07-31, because the automation's own
// state change carries a child context). The caller must not upgrade it.
func (c *Client) CallService(ctx context.Context, domain, service string, data any) ([]ServiceStateChange, error) {
	if data == nil {
		data = map[string]any{}
	}
	body, err := c.doPost(ctx, "/api/services/"+domain+"/"+service, data)
	if err != nil {
		return nil, err
	}
	var changed []ServiceStateChange
	if unmarshalErr := json.Unmarshal(body, &changed); unmarshalErr != nil {
		// The call succeeded; only the report of what it touched is unreadable.
		// Failing here would turn a completed write into an error, which is the
		// one thing a caller must never be told about a mutation that happened.
		slog.Warn("could not read the state changes Home Assistant reported for the call",
			"service", domain+"."+service, "error", unmarshalErr)
		return nil, nil
	}
	// Best-effort echo, the same posture as `script apply`'s state read: Check
	// poisons an entity_id-less record in place so the marker reaches the
	// reader, and the write itself is not retracted over its own receipt.
	_ = degeneracy.Check("/api/services/"+domain+"/"+service, &changed)
	return changed, nil
}

// CallServiceOnce is CallService sent exactly once: no retry, not even after
// a 5xx (doPostOnce). It is for a call whose second send could act twice or
// mislead, as `device delete`'s zha.remove (D-292).
func (c *Client) CallServiceOnce(ctx context.Context, domain, service string, data any) ([]ServiceStateChange, error) {
	if data == nil {
		data = map[string]any{}
	}
	body, err := c.doPostOnce(ctx, "/api/services/"+domain+"/"+service, data)
	if err != nil {
		return nil, err
	}
	var changed []ServiceStateChange
	if unmarshalErr := json.Unmarshal(body, &changed); unmarshalErr != nil {
		// As CallService: the call succeeded; only its report is unreadable.
		slog.Warn("could not read the state changes Home Assistant reported for the call",
			"service", domain+"."+service, "error", unmarshalErr)
		return nil, nil
	}
	_ = degeneracy.Check("/api/services/"+domain+"/"+service, &changed)
	return changed, nil
}

// CallServiceWithResponse calls POST /api/services/<domain>/<service>?return_response=true
// and returns the raw JSON response body (the service_response array from HA).
func (c *Client) CallServiceWithResponse(ctx context.Context, domain, service string, data any) ([]byte, error) {
	if data == nil {
		data = map[string]any{}
	}
	return c.doPost(ctx, "/api/services/"+domain+"/"+service+"?return_response=true", data)
}

// GetLogbook calls GET /api/logbook/<startTime> and returns the raw JSON body.
func (c *Client) GetLogbook(ctx context.Context, startTime, endTime string) ([]byte, error) {
	return c.GetLogbookFiltered(ctx, startTime, endTime, "")
}

// GetLogbookFiltered calls GET /api/logbook/<startTime>?end_time=...&entity=<id>
// and returns the raw JSON body. An empty entityID disables entity filtering
// (equivalent to GetLogbook). Pass a single entity ID or a comma-separated
// list — entity is mutually exclusive with context_id per
// homeassistant/components/logbook/rest_api.py.
//
// It is GetLogbookOnce: no logbook read is retried (D-232).
func (c *Client) GetLogbookFiltered(ctx context.Context, startTime, endTime, entityID string) ([]byte, error) {
	return c.GetLogbookOnce(ctx, startTime, endTime, entityID)
}

// GetLogbookOnce is the logbook read, sent exactly once, even on a 5xx.
//
// HA builds a logbook answer inside a recorder executor job that a client
// leaving does not cancel (D-232, #195). A 502 or 504 from a proxy in front
// of HA therefore says nothing about whether HA is still working on the
// query, and a retry would start a second copy of the same job next to the
// first.
func (c *Client) GetLogbookOnce(ctx context.Context, startTime, endTime, entityID string) ([]byte, error) {
	path := "/api/logbook/" + url.PathEscape(startTime)
	params := url.Values{}
	if endTime != "" {
		params.Set("end_time", endTime)
	}
	if entityID != "" {
		params.Set("entity", entityID)
	}
	if q := params.Encode(); q != "" {
		path += "?" + q
	}
	return c.doGetOnce(ctx, path)
}

// HTTPStatusError is returned for a non-2xx HA response. It carries the parsed
// status code so callers can branch on the status (e.g. 404 → the integration
// ships no diagnostics platform) via HTTPStatus/errors.As instead of matching on
// the message text, which embeds a capped part of the response body.
type HTTPStatusError struct {
	Method string
	Path   string
	// Body is the trimmed response body, cut at the sender's cap and marked
	// (clipErrorBody); "" when empty. From the companion client it is the
	// refusal's message, already taken out of the companion's error envelope
	// (D-330).
	Body   string
	Status int
}

// Error renders the status line, appending HA's error detail — e.g.
// {"message": "Expected ... for dictionary value @ data['advanced']"} on a 400 —
// when the body is non-empty, instead of swallowing it behind a bare status.
func (e *HTTPStatusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("%s %s: %d %s", e.Method, e.Path, e.Status, http.StatusText(e.Status))
	}
	return fmt.Sprintf("%s %s: %d %s: %s", e.Method, e.Path, e.Status, http.StatusText(e.Status), e.Body)
}

// HTTPStatus reports the HTTP status code carried by err when err (or anything
// it wraps) is an *HTTPStatusError. The second return is false otherwise, so a
// transport error is not mistaken for status 0.
func HTTPStatus(err error) (int, bool) {
	var se *HTTPStatusError
	if errors.As(err, &se) {
		return se.Status, true
	}
	return 0, false
}

// ErrorBodyCap is how much of Home Assistant's own error body an error carries
// (D-330). HA answers a refused REST call with a one-line {"message": …}, so
// 500 bytes holds it; the cap only stops a runaway page (a proxy's HTML) from
// flooding the terminal.
const ErrorBodyCap = 500

// NewHTTPStatusError builds an *HTTPStatusError from a non-2xx response,
// trimming the body and capping it at ErrorBodyCap.
//
// Exported because the companion client raises the same kind of failure from
// its own transport and used to report it as a bare fmt.Errorf: identical text,
// no type, so a caller wanting "was that a 404?" had to match on the message —
// the thing HTTPStatus exists to stop.
func NewHTTPStatusError(method, path string, status int, body []byte) error {
	return NewHTTPStatusErrorText(method, path, status, string(body), ErrorBodyCap)
}

// NewHTTPStatusErrorText is NewHTTPStatusError for a body the caller has
// already read — the companion's refusal message, taken out of its envelope —
// under the caller's own cap (D-330). One constructor keeps the trim and the
// cut in one place.
func NewHTTPStatusErrorText(method, path string, status int, text string, limit int) error {
	return &HTTPStatusError{Method: method, Path: path, Status: status, Body: clipErrorBody(strings.TrimSpace(text), limit)}
}

// clipErrorBody cuts text at limit bytes, backed off to the start of a rune so
// a multi-byte character is never halved, and marks the cut with how many
// bytes it dropped: "… (1234 bytes cut)". A reader of a cut error knows that
// something is missing and how much (D-330).
func clipErrorBody(text string, limit int) string {
	if limit <= 0 || len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…" + fmt.Sprintf(" (%d bytes cut)", len(text)-cut)
}

func httpStatusError(method, path string, status int, body []byte) error {
	return NewHTTPStatusError(method, path, status, body)
}

func (c *Client) doGet(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	return c.doWithRetry(ctx, req)
}

// doGetOnce is doGet without the 5xx retry, for a read whose server-side
// work a retry would duplicate rather than repeat (the logbook, D-232).
func (c *Client) doGetOnce(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	return c.doOnce(req)
}

// doGetHeader is doGetOnce for a read whose answer is in the headers.
func (c *Client) doGetHeader(ctx context.Context, path string) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	_, header, err := c.roundTrip(req)
	return header, err
}

func (c *Client) doDelete(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	return c.doWithRetry(ctx, req)
}

func (c *Client) doPost(ctx context.Context, path string, body any) ([]byte, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encoding request body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	return c.doWithRetry(ctx, req)
}

// doPostOnce is like doPost but does not retry on 5xx server errors.
// Use for operations where retrying is harmful (e.g. config flow start that
// hangs when the integration fails to load).
func (c *Client) doPostOnce(ctx context.Context, path string, body any) ([]byte, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encoding request body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	return c.doOnce(req)
}

// doOnce executes a request without retry. Returns immediately on error or non-2xx.
func (c *Client) doOnce(req *http.Request) ([]byte, error) {
	body, _, err := c.roundTrip(req)
	return body, err
}

// roundTrip is doOnce with the response's headers.
func (c *Client) roundTrip(req *http.Request) ([]byte, http.Header, error) {
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")

	bodyBytes, err := drainRequestBody(req)
	if err != nil {
		return nil, nil, err
	}
	req, gated, err := c.gate(req.Context(), req, bodyBytes)
	if err != nil {
		return nil, nil, err
	}
	if bodyBytes != nil {
		req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}

	start := time.Now()
	resp, err := c.httpClient.Do(req) //nolint:gosec // URL is constructed from user-provided baseURL by design
	duration := time.Since(start)

	if err != nil {
		slog.Debug("HTTP request failed", "method", req.Method, "error", err, "duration", duration) //nolint:gosec // structured log
		return nil, nil, fmt.Errorf("%s %s: %w", req.Method, req.URL.Path, err)
	}

	respBody, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	slog.Debug("HTTP request", "method", req.Method, "status", resp.StatusCode, "duration", duration) //nolint:gosec // structured log

	if readErr != nil {
		return nil, nil, fmt.Errorf("reading response body: %w", readErr)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, httpStatusError(req.Method, req.URL.Path, resp.StatusCode, respBody)
	}

	gated.observe(respBody)
	filtered, err := gated.filter(respBody)
	return filtered, resp.Header, err
}

// drainRequestBody reads and closes a request's body so it can be decided and
// replayed. A request without a body yields nil.
func drainRequestBody(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, fmt.Errorf("reading request body: %w", err)
	}
	_ = req.Body.Close()
	return b, nil
}

// gatedRequest is a request the policy gate decided, to be shown its answer.
type gatedRequest struct {
	gate reqgate.Gate
	req  request.Request
	ctx  context.Context
}

// observe hands a successful answer to the gate that decided the request.
func (g gatedRequest) observe(resp []byte) {
	if g.gate != nil {
		g.gate.Observe(g.req, resp)
	}
}

// filter is what the caller may decode of a successful answer (W-2): the
// gate's filtered answer, or its refusal. With no gate the answer as it is.
func (g gatedRequest) filter(resp []byte) ([]byte, error) {
	if g.gate == nil {
		return resp, nil
	}
	return g.gate.Filter(g.ctx, g.req, resp)
}

// gate decides one logical REST request before it is first sent — once,
// before the retry loop, never per attempt (D-74) — and marks its context so
// the shared transport's hook lets its retries through and maps a redirect
// hop again. With no gate installed the request is returned untouched (D-58).
func (c *Client) gate(ctx context.Context, req *http.Request, body []byte) (*http.Request, gatedRequest, error) {
	g := reqgate.Current()
	if g == nil {
		return req, gatedRequest{}, nil
	}
	wire := wirePath(req.URL)
	r := request.Request{Transport: request.REST, Method: req.Method, Path: stripBase(wire, c.basePath), Body: body}
	if err := g.Check(ctx, r); err != nil {
		return nil, gatedRequest{}, err
	}
	marked := reqgate.WithChecked(ctx, reqgate.Checked{Request: r, WirePath: wire, Prefix: c.basePath})
	return req.WithContext(marked), gatedRequest{gate: g, req: r, ctx: ctx}, nil
}

// wirePath is a URL's escaped path and raw query, as it goes on the wire.
func wirePath(u *url.URL) string {
	p := u.EscapedPath()
	if u.RawQuery != "" {
		p += "?" + u.RawQuery
	}
	return p
}

// stripBase removes a client's own base path from a wire path. A path outside
// it is returned whole, and maps as whatever it is.
func stripBase(wire, base string) string {
	if base == "" {
		return wire
	}
	if rest, ok := strings.CutPrefix(wire, base); ok && strings.HasPrefix(rest, "/") {
		return rest
	}
	return wire
}

func (c *Client) doWithRetry(ctx context.Context, req *http.Request) ([]byte, error) {
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")

	bodyBytes, err := drainRequestBody(req)
	if err != nil {
		return nil, err
	}
	req, gated, err := c.gate(ctx, req, bodyBytes)
	if err != nil {
		return nil, err
	}

	maxAttempts := 3
	backoff := func(attempt int) time.Duration {
		return 500 * time.Millisecond << attempt // 500ms, 1s
	}

	// The retries share the caller's --timeout with the first attempt (#155).
	budget := httpretry.NewBudget(c.httpClient.Timeout)
	var lastErr error

	for attempt := range maxAttempts {
		if bodyBytes != nil {
			req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}
		attemptReq, cancel := req, context.CancelFunc(func() {})
		if attempt > 0 {
			attemptReq, cancel = budget.Bind(req)
		}

		start := time.Now()
		resp, err := c.httpClient.Do(attemptReq) //nolint:gosec // URL is constructed from user-provided baseURL by design
		duration := time.Since(start)

		if err != nil {
			cancel()
			// Transport errors (refused, DNS failure, timeout) are not
			// retried: an unreachable HA doesn't heal in 500ms, and
			// retrying compounds the stall. Only 5xx responses retry.
			slog.Debug("HTTP request failed", "method", req.Method, "error", err, "duration", duration) //nolint:gosec // structured log
			if lastErr != nil && budget.Cut(ctx, err) {
				return nil, budget.Stopped(lastErr)
			}
			return nil, fmt.Errorf("%s %s: %w", req.Method, req.URL.Path, err)
		}

		respBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		cancel()

		slog.Debug("HTTP request", "method", req.Method, "status", resp.StatusCode, "duration", duration) //nolint:gosec // structured log

		// A 5xx means Home Assistant received the request and may already have
		// acted on it, so only an idempotent method may be re-sent (H-1). This
		// check used to be absent: every POST retried, so `svc call --confirm`
		// against an HA that delivered a notification and *then* raised sent it
		// three times, and `config flow-step --confirm` could create three
		// config entries. The companion client had the rule and this one did
		// not, which is why the predicate now lives in one shared package.
		if resp.StatusCode >= 500 && attempt < maxAttempts-1 && httpretry.IsIdempotent(req.Method) {
			lastErr = httpStatusError(req.Method, req.URL.Path, resp.StatusCode, respBody)
			if !budget.Fits(backoff(attempt)) {
				return nil, budget.Stopped(lastErr)
			}
			slog.Debug("retrying request due to server error", "method", req.Method, "status", resp.StatusCode, "attempt", attempt+1) //nolint:gosec // structured log
			time.Sleep(backoff(attempt))
			continue
		}

		if readErr != nil {
			return nil, fmt.Errorf("reading response body: %w", readErr)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, httpStatusError(req.Method, req.URL.Path, resp.StatusCode, respBody)
		}

		gated.observe(respBody)
		return gated.filter(respBody)
	}

	// unreachable
	return nil, fmt.Errorf("%s %s: max retries exceeded", req.Method, req.URL.Path)
}
