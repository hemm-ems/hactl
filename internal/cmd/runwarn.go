package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
)

// What a run warns about reaches a --json caller (D-387).
//
// A read had no `warnings` key, so what the slog.Warn sites of this package
// say about a degraded read — `auto ls` counting traces because the logbook
// did not answer, a `--label` filter emptied because the registry did not —
// went to stderr in log format and never into the document; over MCP it went
// to the server process's stderr, which no client shows the model. Adding a
// key at 53 sites is an enumeration somebody forgets to extend, so the route
// is structural: the default slog handler is wrapped once, every run pushes a
// frame that collects what is logged at Warn or above while it runs, and the
// entry point that flushes stdout puts the frame's messages into the
// document — the one place every --json answer passes.

// runWarnFrame is one run's collection, and where its log lines go when the
// run was handed its own stderr (an MCP call).
type runWarnFrame struct {
	msgs   []string
	stderr io.Writer
}

var runWarn struct {
	mu     sync.Mutex
	frames []*runWarnFrame
}

// runWarnHandler wraps the process's slog handler: it records every record at
// Warn or above into the innermost run's frame — whatever HACTL_LOG_LEVEL
// says, because what a document carries must not depend on a log level — and
// passes the record on as before.
type runWarnHandler struct {
	inner  slog.Handler
	attrs  []slog.Attr
	groups []string
}

func (h *runWarnHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelWarn || h.inner.Enabled(ctx, l)
}

func (h *runWarnHandler) Handle(ctx context.Context, r slog.Record) error {
	runWarn.mu.Lock()
	var frame *runWarnFrame
	if n := len(runWarn.frames); n > 0 {
		frame = runWarn.frames[n-1]
	}
	if frame != nil && r.Level >= slog.LevelWarn {
		frame.msgs = append(frame.msgs, h.render(r))
	}
	runWarn.mu.Unlock()

	if !h.inner.Enabled(ctx, r.Level) {
		return nil
	}
	if frame != nil && frame.stderr != nil && r.Level >= slog.LevelWarn {
		// The run's own stderr: an MCP call's warnings belong to the call,
		// not to the server. Below Warn stays with the process.
		var out slog.Handler = slog.NewTextHandler(frame.stderr, &slog.HandlerOptions{Level: slog.LevelDebug})
		if len(h.attrs) > 0 {
			out = out.WithAttrs(h.attrs)
		}
		for _, g := range h.groups {
			out = out.WithGroup(g)
		}
		return out.Handle(ctx, r)
	}
	return h.inner.Handle(ctx, r)
}

func (h *runWarnHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &runWarnHandler{inner: h.inner.WithAttrs(attrs), attrs: append(slices.Clone(h.attrs), attrs...), groups: h.groups}
}

func (h *runWarnHandler) WithGroup(name string) slog.Handler {
	return &runWarnHandler{inner: h.inner.WithGroup(name), attrs: h.attrs, groups: append(slices.Clone(h.groups), name)}
}

// render is a warning as a document carries it: the message, then its
// attributes as `key=value` in parentheses.
func (h *runWarnHandler) render(r slog.Record) string {
	var kv []string
	add := func(a slog.Attr) bool {
		if a.Key != "" {
			kv = append(kv, a.Key+"="+a.Value.Resolve().String())
		}
		return true
	}
	for _, a := range h.attrs {
		add(a)
	}
	r.Attrs(add)
	if len(kv) == 0 {
		return r.Message
	}
	return r.Message + " (" + strings.Join(kv, ", ") + ")"
}

// ensureRunWarnHandler wraps the process's default slog handler, once. When
// the default is slog's own (no handler was ever installed — the unit tier),
// it is replaced by a text handler on stderr rather than wrapped: slog's
// default handler writes through the log package, which SetDefault points at
// the new handler, and wrapping it would loop.
func ensureRunWarnHandler() {
	cur := slog.Default().Handler()
	if _, ok := cur.(*runWarnHandler); ok {
		return
	}
	if fmt.Sprintf("%T", cur) == "*slog.defaultHandler" {
		cur = slog.NewTextHandler(os.Stderr, nil)
	}
	slog.SetDefault(slog.New(&runWarnHandler{inner: cur}))
}

// beginRunWarnings starts collecting for one run. stderr is the run's own
// stderr, or nil for the process's. The returned function ends the run and
// returns what it warned.
func beginRunWarnings(stderr io.Writer) (end func() []string) {
	ensureRunWarnHandler()
	if stderr == os.Stderr {
		stderr = nil
	}
	frame := &runWarnFrame{stderr: stderr}
	runWarn.mu.Lock()
	runWarn.frames = append(runWarn.frames, frame)
	runWarn.mu.Unlock()
	return func() []string {
		runWarn.mu.Lock()
		defer runWarn.mu.Unlock()
		if i := slices.Index(runWarn.frames, frame); i >= 0 {
			runWarn.frames = slices.Delete(runWarn.frames, i, i+1)
		}
		return frame.msgs
	}
}

// attachRunWarnings puts warnings into the --json document in buf, when the
// document is one object: as `warnings`, after any the document already
// carries (a confirmed write's own, D-15). An array keeps its shape — H-10
// (1), and a key never changes type (D-386) — so its warnings stay on stderr,
// where the handler already wrote them. Anything that is not one JSON value is
// left alone.
func attachRunWarnings(buf *bytes.Buffer, warnings []string) {
	if !flagJSON || len(warnings) == 0 {
		return
	}
	merged, ok := mergeWarnings(buf.Bytes(), warnings)
	if !ok {
		return
	}
	buf.Reset()
	buf.Write(merged)
}

// mergeWarnings returns doc with warnings added to its top-level `warnings`
// array, keeping every other key, in order, byte for byte. ok is false when
// doc is not exactly one JSON object.
func mergeWarnings(doc []byte, warnings []string) ([]byte, bool) {
	trimmed := bytes.TrimSpace(doc)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if _, err := dec.Token(); err != nil { // {
		return nil, false
	}
	type member struct {
		key string
		raw json.RawMessage
	}
	var members []member
	at := -1
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, _ := tok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, false
		}
		if key == "warnings" {
			at = len(members)
		}
		members = append(members, member{key, raw})
	}
	var all []string
	if at >= 0 {
		if err := json.Unmarshal(members[at].raw, &all); err != nil {
			return nil, false // a `warnings` that is not a list of strings is not ours to extend
		}
	}
	for _, w := range warnings {
		if !slices.Contains(all, w) {
			all = append(all, w)
		}
	}
	raw, err := json.Marshal(all)
	if err != nil {
		return nil, false
	}
	if at >= 0 {
		members[at].raw = raw
	} else {
		members = append(members, member{"warnings", raw})
	}

	var compact bytes.Buffer
	compact.WriteByte('{')
	for i, m := range members {
		if i > 0 {
			compact.WriteByte(',')
		}
		k, _ := json.Marshal(m.key)
		compact.Write(k)
		compact.WriteByte(':')
		if err := json.Compact(&compact, m.raw); err != nil {
			return nil, false
		}
	}
	compact.WriteByte('}')
	var out bytes.Buffer
	if err := json.Indent(&out, compact.Bytes(), "", "  "); err != nil {
		return nil, false
	}
	out.WriteByte('\n')
	return out.Bytes(), true
}
