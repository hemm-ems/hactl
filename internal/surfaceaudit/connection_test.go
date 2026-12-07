package surfaceaudit_test

// Fixture modules for the connection rule of the policy surface (H-29, D-368)
// and the typed transport surface (H-23, D-369). The probes are lane A's of the
// 2026-12-06 review, verbatim but for their package: each was dropped into
// internal/cmd of a copy of the repository and passed every gate.
//
//	A   websocket.DefaultDialer.DialContext + conn.WriteMessage
//	B   var d net.Dialer; d.DialContext + a raw POST
//	B2  net.Dial + a raw POST
//	E   websocket.DefaultDialer.DialContext + a raw WriteJSON of a type the
//	    manifest lists — classified as an existing, proven site while
//	    bypassing reqgate entirely

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/surfaceaudit"
)

// websocketStub stands in for github.com/gorilla/websocket: the rule matches
// the package by its import path, so a stub at that path is what the product
// sees. A local replace needs no network and no go.sum.
var websocketStub = map[string]string{
	"third_party/websocket/go.mod": "module github.com/gorilla/websocket\n\ngo 1.26\n",
	"third_party/websocket/websocket.go": `package websocket

import (
	"context"
	"net"
	"net/http"
	"time"
)

const TextMessage = 1

type Conn struct{ c net.Conn }

func (c *Conn) WriteJSON(v any) error                   { _ = v; return nil }
func (c *Conn) WriteMessage(messageType int, data []byte) error { _, _ = messageType, data; return nil }
func (c *Conn) ReadJSON(v any) error                    { _ = v; return nil }

type Dialer struct {
	Proxy            func(*http.Request) (*url, error)
	NetDialContext   func(ctx context.Context, network, addr string) (net.Conn, error)
	HandshakeTimeout time.Duration
}

type url struct{}

func (d *Dialer) DialContext(ctx context.Context, u string, h http.Header) (*Conn, *http.Response, error) {
	_, _, _ = ctx, u, h
	return &Conn{}, nil, nil
}

var DefaultDialer = &Dialer{HandshakeTimeout: 45 * time.Second}
`,
	"go.mod": "module example.com/fx\n\ngo 1.26\n\nrequire github.com/gorilla/websocket v1.5.3\n\nreplace github.com/gorilla/websocket => ./third_party/websocket\n",
}

// withWebsocket is requestModule with the websocket stub, the cmd package
// importing every extra package listed.
func withWebsocket(extra map[string]string) map[string]string {
	files := requestModule(nil)
	maps.Copy(files, websocketStub)
	maps.Copy(files, extra)
	return files
}

var connectionProbes = map[string]string{
	"A": `package cmd

import (
	"context"

	"github.com/gorilla/websocket"
)

func probeRawWS(ctx context.Context, u string) error {
	c, _, err := websocket.DefaultDialer.DialContext(ctx, u, nil)
	if err != nil {
		return err
	}
	return c.WriteMessage(websocket.TextMessage, []byte(` + "`" + `{"type":"config/entity_registry/remove","entity_id":"x"}` + "`" + `))
}
`,
	"B": `package cmd

import (
	"context"
	"net"
)

func probeRawTCP(ctx context.Context, host string) error {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return err
	}
	_, err = c.Write([]byte("POST /api/services/homeassistant/restart HTTP/1.1\r\nHost: x\r\n\r\n"))
	return err
}
`,
	"B2": `package cmd

import (
	"context"
	"net"
)

func probeRawTCP2(ctx context.Context, host string) error {
	_ = ctx
	c, err := net.Dial("tcp", host)
	if err != nil {
		return err
	}
	_, err = c.Write([]byte("POST /api/services/homeassistant/restart HTTP/1.1\r\nHost: x\r\n\r\n"))
	return err
}
`,
	"E": `package cmd

import (
	"context"

	"github.com/gorilla/websocket"
)

func probeRawWSJSON(ctx context.Context, u string) error {
	c, _, err := websocket.DefaultDialer.DialContext(ctx, u, nil)
	if err != nil {
		return err
	}
	return c.WriteJSON(map[string]any{"type": "config/entity_registry/remove", "entity_id": "x"})
}
`,
}

// TestPolicyConnectionRuleCatchesLaneAProbes — each probe is refused by the
// typed half of the request extractor, naming what it did: a dial outside
// internal/haapi, and (E) a websocket write whose receiver is not haapi's gated
// connection, although the syntactic half keys its literal type as a site the
// manifest lists.
func TestPolicyConnectionRuleCatchesLaneAProbes(t *testing.T) {
	for name, src := range connectionProbes {
		t.Run(name, func(t *testing.T) {
			root := writeModule(t, withWebsocket(map[string]string{"internal/cmd/probe.go": src}))
			_, err := surfaceaudit.PolicyRequestSites(root)
			if err == nil {
				t.Fatal("the probe passed the request extractor")
			}
			if !strings.Contains(err.Error(), "opens a connection outside internal/haapi") {
				t.Errorf("the dial is not named: %v", err)
			}
			if name == "E" && !strings.Contains(err.Error(), "does not go through haapi's gated wsConn") {
				t.Errorf("the raw WriteJSON is not named: %v", err)
			}
		})
	}
}

// TestPolicyConnectionRuleKnowsWhereConnectionsBelong — the boundaries, each
// stated rather than fallen into: internal/haapi may dial (it is where the
// bound and the gate are), the gated connection may forward to the raw one, a
// test rig the binary does not import is not product, and a product file no
// release build compiles is checked by spelling.
func TestPolicyConnectionRuleKnowsWhereConnectionsBelong(t *testing.T) {
	// haapi as it is: the gated connection wraps the raw one, and the client
	// dials.
	gated := withWebsocket(map[string]string{"internal/haapi/ws.go": strings.Replace(moduleWS,
		"type wsConn struct{}\n\nfunc (c *wsConn) WriteJSON(v any) error { _ = v; return nil }",
		"type wsConn struct{ raw *websocket.Conn }\n\nfunc (c *wsConn) WriteJSON(v any) error { return c.raw.WriteJSON(v) }", 1),
		"internal/haapi/dial.go": `package haapi

import (
	"context"
	"net"

	"github.com/gorilla/websocket"
)

func (ws *WSClient) dial(ctx context.Context, u string) error {
	d := &websocket.Dialer{NetDialContext: (&net.Dialer{}).DialContext}
	raw, _, err := d.DialContext(ctx, u, nil)
	ws.c = &wsConn{raw: raw}
	return err
}
`})
	gated["internal/haapi/ws.go"] = strings.Replace(gated["internal/haapi/ws.go"], "\t\"encoding/json\"\n", "\t\"encoding/json\"\n\n\t\"github.com/gorilla/websocket\"\n", 1)
	t.Run("internal/haapi dials and the gate forwards to the raw connection", func(t *testing.T) {
		if _, err := surfaceaudit.PolicyRequestSites(writeModule(t, maps.Clone(gated))); err != nil {
			t.Errorf("haapi's own dial and gated connection were refused: %v", err)
		}
	})
	t.Run("a raw write elsewhere in internal/haapi", func(t *testing.T) {
		files := maps.Clone(gated)
		files["internal/haapi/raw.go"] = `package haapi

func (ws *WSClient) Raw() error {
	return ws.c.raw.WriteJSON(map[string]any{"type": "config/area_registry/delete", "area_id": "x"})
}
`
		_, err := surfaceaudit.PolicyRequestSites(writeModule(t, files))
		if err == nil || !strings.Contains(err.Error(), "does not go through haapi's gated wsConn") {
			t.Errorf("a raw websocket write outside the gate's own methods was not refused: %v", err)
		}
	})
	t.Run("a test rig dials freely", func(t *testing.T) {
		rig := strings.Replace(connectionProbes["E"], "package cmd", "//go:build e2e\n\npackage hatest", 1)
		if _, err := surfaceaudit.PolicyRequestSites(writeModule(t, withWebsocket(map[string]string{"internal/hatest/hatest.go": rig}))); err != nil {
			t.Errorf("a test rig the binary does not import reached the product rule: %v", err)
		}
	})
	t.Run("a product file no release build compiles", func(t *testing.T) {
		src := strings.Replace(connectionProbes["B2"], "package cmd", "//go:build hactl_never_built\n\npackage cmd", 1)
		_, err := surfaceaudit.PolicyRequestSites(writeModule(t, withWebsocket(map[string]string{"internal/cmd/never.go": src})))
		if err == nil || !strings.Contains(err.Error(), "net.Dial in a file no release build compiles") {
			t.Errorf("a dial in an uncompiled product file was not refused: %v", err)
		}
	})
}

// TestTransportSurfaceSeesTypedUses — H-23's surface counts every transport
// decision, however it is spelled: the probes' dialers and default dialer, a
// `new`, a struct field, and the default client and transport (lane A probes C
// and F, which the policy rule refuses as requests and this one counts as
// unbounded transports). A rig the binary does not import is not product.
func TestTransportSurfaceSeesTypedUses(t *testing.T) {
	files := withWebsocket(map[string]string{
		"internal/cmd/a.go":  strings.Replace(connectionProbes["A"], "probeRawWS", "probeA", 1),
		"internal/cmd/b.go":  connectionProbes["B"],
		"internal/cmd/b2.go": connectionProbes["B2"],
		"internal/cmd/more.go": `package cmd

import (
	"net/http"
	"time"
)

type poller struct{ hc http.Client }

func newClient() *http.Client { c := new(http.Client); c.Timeout = time.Second; return c }

func defaults() (*http.Client, http.RoundTripper) { return http.DefaultClient, http.DefaultTransport }

var _ = poller{}
`,
		"internal/hatest/hatest.go": "//go:build e2e\n\npackage hatest\n\nimport \"net\"\n\nvar d net.Dialer\n",
	})
	root := writeModule(t, files)
	s, err := surfaceaudit.TransportSurface(root)
	if err != nil {
		t.Fatalf("deriving the transport surface: %v", err)
	}
	keys := make([]string, 0, len(s.Sites))
	for _, site := range s.Sites {
		keys = append(keys, site.Key)
	}
	for _, want := range []string{
		"internal/cmd/a.go:probeA:websocket.DefaultDialer",
		"internal/cmd/b.go:probeRawTCP:net.Dialer",
		"internal/cmd/b2.go:probeRawTCP2:net.Dial",
		"internal/cmd/more.go:(type poller):http.Client",
		"internal/cmd/more.go:newClient:http.Client",
		"internal/cmd/more.go:defaults:http.DefaultClient",
		"internal/cmd/more.go:defaults:http.DefaultTransport",
	} {
		if !slices.Contains(keys, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, k := range keys {
		if strings.HasPrefix(k, "internal/hatest/") {
			t.Errorf("a test rig is on the transport surface: %q", k)
		}
	}
	if t.Failed() {
		t.Logf("sites: %q", keys)
	}
}
