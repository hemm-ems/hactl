package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/mcpserver"
)

// degradedHA is a Home Assistant that answers /api/config and /api/states and
// nothing else: no websocket, no error log — so `health` cannot count errors
// and `ent ls` renders without the registry, and each says so through slog.
func degradedHA(t *testing.T) string {
	t.Helper()
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/api/config":
			_, _ = fmt.Fprint(w, `{"version":"2026.12.0","state":"RUNNING","location_name":"Home","time_zone":"UTC","components":["recorder"]}`)
		case "/api/states":
			_, _ = fmt.Fprint(w, `[{"entity_id":"light.kitchen","state":"on","attributes":{"friendly_name":"Kitchen"},"last_changed":"2026-12-01T00:00:00Z","last_updated":"2026-12-01T00:00:00Z"}]`)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(ha.Close)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("HA_URL="+ha.URL+"\nHA_TOKEN=tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestReadJSONObjectCarriesTheRunsWarnings: a read whose document is an object
// carries what the run logged at Warn as `warnings` (D-387). `health` that
// cannot read the error log used to say so on stderr only.
func TestReadJSONObjectCarriesTheRunsWarnings(t *testing.T) {
	dir := degradedHA(t)
	out, _ := runArgs(t, []string{"hactl", "--dir", dir, "health", "--json"})
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("health --json is not one object: %v\n%s", err, out)
	}
	ws, ok := doc["warnings"].([]any)
	if !ok {
		t.Fatalf("health --json carries no warnings array though the run warned:\n%s", out)
	}
	found := false
	for _, w := range ws {
		s, _ := w.(string)
		if strings.HasPrefix(s, "could not fetch error log (error=") {
			found = true
		}
	}
	if !found {
		t.Errorf("warnings %v lack the error-log warning, as `<message> (key=value)`", ws)
	}

	// Text output is unchanged: the warning stays a log line, not a key.
	text, _ := runArgs(t, []string{"hactl", "--dir", dir, "health"})
	if strings.Contains(text, "warnings") {
		t.Errorf("text output grew a warnings section:\n%s", text)
	}
}

// TestReadJSONArrayKeepsItsShapeWhenWarned: an array document is not wrapped to
// make room for `warnings` — that would change the type of the whole answer
// (H-10 (1), D-386); its warnings stay on stderr.
func TestReadJSONArrayKeepsItsShapeWhenWarned(t *testing.T) {
	dir := degradedHA(t)
	out, err := runArgs(t, []string{"hactl", "--dir", dir, "ent", "ls", "--json"})
	if err != nil {
		t.Fatalf("ent ls without a registry should still list: %v", err)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("ent ls --json is no longer an array: %v\n%s", err, out)
	}
	if len(rows) != 1 {
		t.Errorf("rows = %d, want 1", len(rows))
	}
}

// TestWarningsAreCollectedWhateverTheLogLevel: what a document carries does
// not depend on HACTL_LOG_LEVEL — a process logging at Error still collects
// Warn into the run, and still writes nothing below its level to stderr.
func TestWarningsAreCollectedWhateverTheLogLevel(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var stderr bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&stderr, &slog.HandlerOptions{Level: slog.LevelError})))

	end := beginRunWarnings(nil)
	slog.Warn("registry not read", "error", "boom")
	slog.Info("not a warning")
	slog.With("family", "ent").Error("hard failure")
	got := end()

	want := []string{"registry not read (error=boom)", "hard failure (family=ent)"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("collected %q, want %q", got, want)
	}
	if strings.Contains(stderr.String(), "registry not read") {
		t.Errorf("a Warn reached stderr though the process logs at Error:\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "hard failure") {
		t.Errorf("an Error did not reach stderr:\n%s", stderr.String())
	}

	// Outside a run nothing is collected, and a later run starts empty.
	slog.Warn("between runs")
	end = beginRunWarnings(nil)
	if got := end(); len(got) != 0 {
		t.Errorf("a fresh run starts with %q", got)
	}
}

// TestWriteResultWarningsAndRunWarningsMerge: a write that has its own
// `warnings` (D-15) gets the run's appended after them, once each, with every
// other key and its order kept.
func TestWriteResultWarningsAndRunWarningsMerge(t *testing.T) {
	doc := []byte(`{
  "details": {"id": "x"},
  "action": "deleted",
  "warnings": ["written but HA did not confirm reload", "dup"],
  "ok": true,
  "dry_run": false
}
`)
	out, ok := mergeWarnings(doc, []string{"dup", "registry not read (error=boom)"})
	if !ok {
		t.Fatal("an object document was not merged")
	}
	var got struct {
		Warnings []string `json:"warnings"`
		OK       bool     `json:"ok"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("merged document does not parse: %v\n%s", err, out)
	}
	want := []string{"written but HA did not confirm reload", "dup", "registry not read (error=boom)"}
	if strings.Join(got.Warnings, "|") != strings.Join(want, "|") || !got.OK {
		t.Errorf("merged = %s", out)
	}
	keys := []string{`"details"`, `"action"`, `"warnings"`, `"ok"`, `"dry_run"`}
	last := -1
	for _, k := range keys {
		i := bytes.Index(out, []byte(k))
		if i <= last {
			t.Errorf("key order changed:\n%s", out)
			break
		}
		last = i
	}

	// Without a `warnings` key it is appended last; arrays and non-JSON are
	// left alone; a `warnings` that is not a string list is not touched.
	out, ok = mergeWarnings([]byte(`{"a": 1}`), []string{"w"})
	if !ok || !bytes.HasSuffix(bytes.TrimSpace(out), []byte("\"warnings\": [\n    \"w\"\n  ]\n}")) {
		t.Errorf("appended = %s (ok %v)", out, ok)
	}
	for _, in := range []string{`[{"a": 1}]`, `not json`, `{"warnings": {"n": 1}}`, ``} {
		if _, ok := mergeWarnings([]byte(in), []string{"w"}); ok {
			t.Errorf("mergeWarnings(%q) merged", in)
		}
	}
}

// TestMCPCallCarriesTheRunsWarnings: over MCP a run's warnings are the call's
// — in its document under --json and on the stderr the call returns — not
// lines on the server process's stderr that no client shows the model.
func TestMCPCallCarriesTheRunsWarnings(t *testing.T) {
	dir := degradedHA(t)
	var out, errOut bytes.Buffer
	_ = RunWithOutputContext(mcpserver.WithStderr(context.Background(), &errOut),
		[]string{"hactl", "--dir", dir, "health", "--json"}, &out)
	if !strings.Contains(out.String(), `"warnings"`) || !strings.Contains(out.String(), "could not fetch error log") {
		t.Errorf("the MCP call's document lacks the run's warnings:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), "could not fetch error log") {
		t.Errorf("the MCP call's stderr lacks the run's warning:\n%s", errOut.String())
	}
}
