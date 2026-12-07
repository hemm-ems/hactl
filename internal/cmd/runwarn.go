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

// maxRunWarnings bounds what one run carries. A run that warns once per
// trace it could not fetch (cache.go) would otherwise put hundreds of lines
// into one answer; past the bound the answer says how many more there were.
const maxRunWarnings = 20

// warnEntry is one distinct warning of a run: its first occurrence as the
// document shows it, how many later records said the same message (a loop
// that varies only an id — `could not fetch trace detail` per run), and
// whether the first occurrence reached a stderr.
type warnEntry struct {
	text    string
	repeats int
	shown   bool
}

func (e warnEntry) line() string {
	if e.repeats == 0 {
		return e.text
	}
	return fmt.Sprintf("%s — and %d more like it", e.text, e.repeats)
}

// runWarnFrame is one run's collection, and where its log lines go when the
// run was handed its own stderr (an MCP call).
type runWarnFrame struct {
	entries        []warnEntry
	byMessage      map[string]int
	dropped        int
	droppedUnshown int
	stderr         io.Writer
	// off: the frame collects nothing. `hactl mcp`'s own run lasts as long
	// as the server; each tool call collects into its own frame, and what
	// the server logs between calls belongs to no answer.
	off bool
}

func (f *runWarnFrame) add(message, text string, shown bool) {
	if i, ok := f.byMessage[message]; ok {
		f.entries[i].repeats++
		return
	}
	if len(f.entries) >= maxRunWarnings {
		f.dropped++
		if !shown {
			f.droppedUnshown++
		}
		return
	}
	if f.byMessage == nil {
		f.byMessage = map[string]int{}
	}
	f.byMessage[message] = len(f.entries)
	f.entries = append(f.entries, warnEntry{text: text, shown: shown})
}

// runWarnings is what one run warned, as its entry point hands it on.
type runWarnings struct {
	entries        []warnEntry
	dropped        int
	droppedUnshown int
	stderr         io.Writer
}

// lines is every warning as a document carries it.
func (w runWarnings) lines() []string {
	out := make([]string, 0, len(w.entries)+1)
	for _, e := range w.entries {
		out = append(out, e.line())
	}
	if w.dropped > 0 {
		out = append(out, fmt.Sprintf("… %d more warnings", w.dropped))
	}
	return out
}

// unshown is the warnings no stderr received: the log level was above Warn.
func (w runWarnings) unshown() []string {
	var out []string
	for _, e := range w.entries {
		if !e.shown {
			out = append(out, e.line())
		}
	}
	if w.droppedUnshown > 0 {
		out = append(out, fmt.Sprintf("… %d more warnings", w.droppedUnshown))
	}
	return out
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
	shown := h.inner.Enabled(ctx, r.Level)
	runWarn.mu.Lock()
	var frame *runWarnFrame
	if n := len(runWarn.frames); n > 0 && !runWarn.frames[n-1].off {
		frame = runWarn.frames[n-1]
	}
	if frame != nil && r.Level >= slog.LevelWarn {
		frame.add(r.Message, h.render(r), shown)
	}
	runWarn.mu.Unlock()

	if !shown {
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
func beginRunWarnings(stderr io.Writer) (end func() runWarnings) {
	ensureRunWarnHandler()
	if stderr == os.Stderr {
		stderr = nil
	}
	frame := &runWarnFrame{stderr: stderr}
	runWarn.mu.Lock()
	runWarn.frames = append(runWarn.frames, frame)
	runWarn.mu.Unlock()
	return func() runWarnings {
		runWarn.mu.Lock()
		defer runWarn.mu.Unlock()
		if i := slices.Index(runWarn.frames, frame); i >= 0 {
			runWarn.frames = slices.Delete(runWarn.frames, i, i+1)
		}
		return runWarnings{
			entries: frame.entries, dropped: frame.dropped, droppedUnshown: frame.droppedUnshown,
			stderr: frame.stderr,
		}
	}
}

// stopCollectingRunWarnings turns the current run's collection off: `hactl
// mcp` calls it, so the server's own run — as long as the server lives — does
// not gather what it logs between tool calls. Each call collects its own.
func stopCollectingRunWarnings() {
	runWarn.mu.Lock()
	defer runWarn.mu.Unlock()
	if n := len(runWarn.frames); n > 0 {
		runWarn.frames[n-1].off = true
	}
}

// attachRunWarnings puts a run's warnings into its --json document in buf,
// when the document is one object of hactl's own: as `warnings`, after any
// the document already carries (a confirmed write's own, D-15).
//
// Two kinds of answer do not get them:
//   - an array keeps its shape — H-10 (1), and a key never changes type
//     (D-386);
//   - a passthrough document (markPassthroughDocument) is Home Assistant's
//     own — the dashboard config `dash show` prints whole, a trace under
//     --full, a service's response — which a caller feeds back (`dash save
//     --file`); a `warnings` key in it would be written into the dashboard.
//
// For those the warnings stay on stderr, where the handler wrote them; any a
// log level above Warn kept off stderr are written there now, so a --json
// caller loses none. Text output is not touched: its warnings are log lines,
// under the log level as before.
func attachRunWarnings(buf *bytes.Buffer, w runWarnings) {
	if !flagJSON || (len(w.entries) == 0 && w.dropped == 0) {
		return
	}
	if !passthroughOutput {
		if merged, ok := mergeWarnings(buf.Bytes(), w.lines()); ok {
			buf.Reset()
			buf.Write(merged)
			return
		}
	}
	out := w.stderr
	if out == nil {
		out = os.Stderr
	}
	for _, l := range w.unshown() {
		_, _ = fmt.Fprintf(out, "warning: %s\n", l)
	}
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
