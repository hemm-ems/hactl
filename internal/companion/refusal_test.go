package companion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// envelope is a refusal as the companion's error middleware spells it
// (aiohttp's json.dumps: ", " and ": ").
func envelope(status int, message string) string {
	msg, _ := json.Marshal(message)
	return fmt.Sprintf(`{"error": {"code": %d, "message": %s}}`, status, msg)
}

// TestRefusalMessageReadsOnlyTheEnvelope (#223, D-330): the message comes out
// of exactly the companion's envelope, unescaped; any other body — not JSON,
// another shape, an envelope with a field this client does not know — is not
// read as one, so the caller prints it as it came and drops nothing.
func TestRefusalMessageReadsOnlyTheEnvelope(t *testing.T) {
	for _, tc := range []struct {
		body string
		want string
		ok   bool
	}{
		{envelope(409, "configuration.yaml is one of Home Assistant's own files"), "configuration.yaml is one of Home Assistant's own files", true},
		{envelope(400, `removing x adds: Invalid config for 'input_number' at "p.yaml"`), `removing x adds: Invalid config for 'input_number' at "p.yaml"`, true},
		{`{"error":{"code":404,"message":"not found"}}`, "not found", true},
		{`{"error": {"message": "no code"}}`, "no code", true},
		{envelope(404, "404: Not Found"), "404: Not Found", true},
		{envelope(400, "line one\nline two"), "line one\nline two", true},
		{"Not found: x", "", false},
		{"<html><body>502 Bad Gateway</body></html>", "", false},
		{`{"other": 1}`, "", false},
		{`{"error": "a bare string"}`, "", false},
		{`{"error": null}`, "", false},
		{`{"error": {"code": 409}}`, "", false},
		{`{"error": {"code": 409, "message": 7}}`, "", false},
		{`{"error": {"code": "409", "message": "x"}}`, "", false},
		{`{"error": {"code": 409, "message": "x", "path": "a.yaml"}}`, "", false},
		{`{"error": {"code": 409, "message": "x"}, "hint": "y"}`, "", false},
		{`{"error": {"code": 400, "message": "cut sho`, "", false},
		{"", "", false},
	} {
		got, ok := refusalMessage([]byte(tc.body))
		if got != tc.want || ok != tc.ok {
			t.Errorf("refusalMessage(%q) = %q, %v; want %q, %v", tc.body, got, ok, tc.want, tc.ok)
		}
	}
}

// refusingCompanion answers every request with the companion's 409 envelope
// naming the request, and records which routes were asked.
type refusingCompanion struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (r *refusingCompanion) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.seen[req.Method+" "+req.URL.Path] = true
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_, _ = fmt.Fprint(w, envelope(http.StatusConflict, "refused "+req.Method+" "+req.URL.Path+`: "quoted" and \ kept`))
}

// argFor is a value for one parameter of a client method: a context, a string
// every local check accepts, or the type's zero value.
func argFor(t reflect.Type) reflect.Value {
	switch {
	case t == reflect.TypeFor[context.Context]():
		return reflect.ValueOf(context.Background())
	case t.Kind() == reflect.String:
		return reflect.ValueOf("abc").Convert(t)
	}
	return reflect.Zero(t)
}

// TestEveryCompanionRefusalIsItsMessage is the closure test for #223 (D-330):
// every request method on *Client, found by reflection rather than listed, so
// a method added tomorrow is covered the day it appears. Each is answered
// with the companion's 409 envelope, and each error must carry the message —
// unescaped — and no JSON. Every route in Endpoints must have been asked by
// some method, so the table and the client cannot drift apart unseen.
func TestEveryCompanionRefusalIsItsMessage(t *testing.T) {
	srv := &refusingCompanion{seen: map[string]bool{}}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c := New(ts.URL, "tok")

	errType := reflect.TypeFor[error]()
	cv := reflect.ValueOf(c)
	called := 0
	for i := range cv.NumMethod() {
		m := cv.Type().Method(i)
		mt := m.Type // receiver first
		if mt.NumOut() == 0 || mt.Out(mt.NumOut()-1) != errType {
			continue // WithTimeout, WithIngressAuth: no request
		}
		args := []reflect.Value{cv}
		for j := 1; j < mt.NumIn(); j++ {
			args = append(args, argFor(mt.In(j)))
		}
		out := m.Func.Call(args)
		called++
		err, _ := out[len(out)-1].Interface().(error)
		if err == nil {
			t.Errorf("%s: no error from a 409", m.Name)
			continue
		}
		msg := err.Error()
		if !strings.Contains(msg, `: 409 Conflict: refused `) || !strings.Contains(msg, `: "quoted" and \ kept`) {
			t.Errorf("%s: error is not the companion's message: %s", m.Name, msg)
		}
		if strings.Contains(msg, `{"`) || strings.Contains(msg, `"error"`) || strings.Contains(msg, `\"`) {
			t.Errorf("%s: error still carries the envelope: %s", m.Name, msg)
		}
		if status, ok := haapi.HTTPStatus(err); !ok || status != http.StatusConflict {
			t.Errorf("%s: HTTPStatus = %d, %v; want 409", m.Name, status, ok)
		}
	}
	if called < len(Endpoints) {
		t.Errorf("only %d request methods found for %d endpoints", called, len(Endpoints))
	}
	for _, e := range Endpoints {
		if !srv.seen[e.Method+" "+e.Path] {
			t.Errorf("no client method asked %s %s: its refusal is untested", e.Method, e.Path)
		}
	}
}

// refusalOnce answers one request with status and body as given.
func refusalOnce(t *testing.T, status int, body string) *Client {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(ts.Close)
	return New(ts.URL, "tok")
}

func statusBody(t *testing.T, err error) string {
	t.Helper()
	var se *haapi.HTTPStatusError
	if !errors.As(err, &se) {
		t.Fatalf("not an *haapi.HTTPStatusError: %v", err)
	}
	return se.Body
}

// TestRefusalThatIsNotTheEnvelopePassesThrough (#223): a body the companion's
// middleware did not write — a proxy's page, plain text — reaches the caller
// as it came, trimmed.
func TestRefusalThatIsNotTheEnvelopePassesThrough(t *testing.T) {
	for _, body := range []string{
		"<html><body><h1>502 Bad Gateway</h1></body></html>",
		"upstream connect error",
		`{"error": {"code": 409, "message": "x", "path": "a.yaml"}}`,
	} {
		c := refusalOnce(t, http.StatusConflict, "  "+body+"\n")
		_, err := c.ListConfigFiles(context.Background())
		if got := statusBody(t, err); got != body {
			t.Errorf("body %q reached the caller as %q", body, got)
		}
	}
}

// rollbackMessage is the companion's 400 for a removal whose check_config
// added n lines, as _validate_change words it.
func rollbackMessage(n int) string {
	lines := make([]string, n)
	for i := range lines {
		lines[i] = fmt.Sprintf("Invalid config for 'template' at packages/p%02d.yaml, line N: required key 'state' not provided. Please check the docs at https://www.home-assistant.io/integrations/template", i)
	}
	return "Config validation failed: removing packages adds: " + strings.Join(lines, "; ") + ". Moved back; nothing is in the trash."
}

// TestLongRollbackMessageReachesTheCallerWhole (#224, D-330): a validation
// refusal listing 40 added lines — over 6 KiB, twelve times the old 500-byte
// cut — reaches the caller whole, ending with the companion's own note.
func TestLongRollbackMessageReachesTheCallerWhole(t *testing.T) {
	msg := rollbackMessage(40)
	if len(msg) <= 6000 || len(msg) > RefusalCap {
		t.Fatalf("fixture is %d bytes, want between 6000 and %d", len(msg), RefusalCap)
	}
	c := refusalOnce(t, http.StatusBadRequest, envelope(http.StatusBadRequest, msg))
	_, err := c.RemoveConfigPath(context.Background(), "packages", false)
	if got := statusBody(t, err); got != msg {
		t.Errorf("the message was changed on the way (%d bytes in, %d out); its end: %q", len(msg), len(got), got[max(0, len(got)-80):])
	}
	if !strings.HasSuffix(err.Error(), "Moved back; nothing is in the trash.") {
		t.Errorf("the error does not end with the companion's note: …%s", err.Error()[max(0, len(err.Error())-80):])
	}
}

// TestRefusalCapIsOnTheMessageNotTheJSON (D-330): the envelope comes off before
// the cap, so a message of exactly RefusalCap bytes whose JSON spelling is
// longer (every quote and backslash escaped) is not cut.
func TestRefusalCapIsOnTheMessageNotTheJSON(t *testing.T) {
	msg := strings.Repeat(`"q" \ `, RefusalCap/6) + strings.Repeat("x", RefusalCap%6)
	if len(msg) != RefusalCap || len(envelope(400, msg)) <= RefusalCap+RefusalCap/4 {
		t.Fatalf("fixture: message %d bytes, envelope %d", len(msg), len(envelope(400, msg)))
	}
	c := refusalOnce(t, http.StatusBadRequest, envelope(http.StatusBadRequest, msg))
	_, err := c.ListConfigFiles(context.Background())
	if got := statusBody(t, err); got != msg {
		t.Errorf("a message of exactly the cap was changed: %d bytes out", len(got))
	}
}

// TestRunawayRefusalIsCutAndSaysHowMuch (D-330): a message over RefusalCap is
// cut there — at the start of a rune, never inside one — and marked with how
// many bytes were dropped, so a runaway list cannot flood the terminal and the
// reader knows something is missing.
func TestRunawayRefusalIsCutAndSaysHowMuch(t *testing.T) {
	// A three-byte rune straddles the cap: bytes RefusalCap-1 .. RefusalCap+1.
	msg := strings.Repeat("a", RefusalCap-1) + "€" + strings.Repeat("b", 20000)
	c := refusalOnce(t, http.StatusBadRequest, envelope(http.StatusBadRequest, msg))
	_, err := c.ListConfigFiles(context.Background())
	got := statusBody(t, err)
	kept := RefusalCap - 1
	want := msg[:kept] + fmt.Sprintf("… (%d bytes cut)", len(msg)-kept)
	if got != want {
		t.Errorf("cut message ends %q, want it to end %q", got[max(0, len(got)-40):], want[len(want)-40:])
	}
	for _, body := range []string{"x" + strings.Repeat("<p>runaway</p>", 2000)} {
		c := refusalOnce(t, http.StatusConflict, body)
		_, err := c.ListConfigFiles(context.Background())
		if got := statusBody(t, err); len(got) > RefusalCap+40 || !strings.HasSuffix(got, fmt.Sprintf("… (%d bytes cut)", len(body)-RefusalCap)) {
			t.Errorf("a runaway non-envelope body was not bounded: %d bytes, ends %q", len(got), got[max(0, len(got)-40):])
		}
	}
}
