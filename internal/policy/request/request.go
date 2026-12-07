// Package request is the value one outgoing request is decided by: its
// transport family and what it names on the wire. It is a leaf (D-390): the
// transports (internal/haapi, internal/companion) build it, the reqgate seam
// carries it, and the classifier (internal/policy/reqmap) decides it — so the
// lowest network layer links this file, not the classifier and the policy
// model above it.
package request

import "net/url"

// Transport is the family a request belongs to. It decides which rows can name
// it: a companion request is matched by its logical route only, never as an HA
// REST path, even though under Ingress both ride the same HTTP transport
// (D-74).
type Transport string

// The three request families hactl sends.
const (
	// WS is a Home Assistant websocket message.
	WS Transport = "ws"
	// REST is a Home Assistant HTTP API request (haapi.Client).
	REST Transport = "rest"
	// Companion is a companion add-on request (companion.Client), by logical
	// route.
	Companion Transport = "companion"
)

// Request is one outgoing request, as it will be sent.
type Request struct {
	// Transport selects the row family.
	Transport Transport

	// Type is the websocket message type (WS only).
	Type string
	// Params is the websocket message without `type` and `id` (WS only).
	Params map[string]any

	// Method is the HTTP method (REST and Companion), in any case.
	Method string
	// Path is the request path. For REST it is the escaped path as it goes on
	// the wire (url.URL.EscapedPath); for Companion it is the logical route
	// (`/v1/config/automation`), never the transport prefix an Ingress URL
	// carries. A query string after `?` is allowed and is not part of the key.
	Path string
	// Query holds query parameters in addition to any in Path.
	Query url.Values
	// Body is the request body (REST JSON; companion JSON or YAML text).
	Body []byte
}
