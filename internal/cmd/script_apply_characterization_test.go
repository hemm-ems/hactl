package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/writer"
)

// The characterization of `script apply`, pinned before its pipeline moved
// into internal/writer (D-397): what it prints in the preview and under
// --confirm, in text and under --json, what it sends in which order, where
// the backup lands and what it holds, and where a failure part-way leaves the
// instance. The move had to keep every line of this.

// scriptApplyRig serves one script, kino_start, and records every request
// that changes something or is part of the write's sequence.
type scriptApplyRig struct {
	ts       *cmdTestServer
	mu       sync.Mutex
	calls    []string
	failPut  bool // the confirmed PUT answers 500
	failLoad bool // script.reload answers 500
	file     string
}

const (
	scriptApplyStored    = "alias: Old\nsequence: []\n"
	scriptApplyCandidate = "kino_start:\n  alias: New\n  sequence: []\n"
)

func newScriptApplyRig(t *testing.T, validate any) *scriptApplyRig {
	t.Helper()
	r := &scriptApplyRig{}
	ws := map[string]any{
		"config/entity_registry/list": []any{
			map[string]any{"entity_id": "script.kino_start", "platform": "script", "unique_id": "kino_start", "original_name": "Kino"},
		},
		"validate_config": validate,
	}
	record := func(s string) {
		r.mu.Lock()
		r.calls = append(r.calls, s)
		r.mu.Unlock()
	}
	r.ts = startCmdServer(t, ws, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"entity_id":"script.kino_start","state":"off","attributes":{"friendly_name":"Kino","mode":"single"}}]`)
		},
		"/api/states/": func(w http.ResponseWriter, req *http.Request) {
			record("GET " + req.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"entity_id":"script.kino_start","state":"off","attributes":{"friendly_name":"Kino","mode":"single"}}`)
		},
		"/api/services/script/reload": func(w http.ResponseWriter, req *http.Request) {
			record(req.Method + " " + req.URL.Path)
			if r.failLoad {
				http.Error(w, "reload broke", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[]`)
		},
		"/v1/config/script": func(w http.ResponseWriter, req *http.Request) {
			q := req.URL.Query()
			switch req.Method {
			case http.MethodGet:
				record("GET /v1/config/script?id=" + q.Get("id"))
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"id": q.Get("id"), "content": scriptApplyStored})
			case http.MethodPut:
				record("PUT /v1/config/script?id=" + q.Get("id") + "&dry_run=" + q.Get("dry_run"))
				if r.failPut && q.Get("dry_run") == "false" {
					http.Error(w, "disk full", http.StatusUnprocessableEntity)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "diff": "-alias: Old\n+alias: New\n", "reloaded": false})
			default:
				t.Errorf("unexpected companion method %s", req.Method)
			}
		},
	})
	pointAtCompanion(t, r.ts)
	r.file = filepath.Join(r.ts.dir, "kino.yaml")
	if err := os.WriteFile(r.file, []byte(scriptApplyCandidate), 0o600); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *scriptApplyRig) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	r.mu.Lock()
	r.calls = nil
	r.mu.Unlock()
	return runPolicyCLI(t, r.ts.dir, append([]string{"script", "apply", "kino_start", "-f", r.file}, args...)...)
}

func (r *scriptApplyRig) sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func (r *scriptApplyRig) backups(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(r.ts.dir, "backups"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

var (
	scriptApplyValid   = map[string]any{"actions": map[string]any{"valid": true, "error": nil}}
	scriptBackupName   = regexp.MustCompile(`^[0-9T.-]+_script_kino_start\.yaml$`)
	scriptBackupInText = regexp.MustCompile(`backups/[0-9T.-]+_script_kino_start\.yaml`)
)

const scriptApplyDiff = "diff:\n-alias: Old\n+alias: New\n sequence: []\n"

func TestScriptApplyCharacterizationPreview(t *testing.T) {
	r := newScriptApplyRig(t, scriptApplyValid)

	out, err := r.run(t)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	want := scriptApplyDiff + "dry-run: would apply script\n  script:     kino_start\n" +
		"  validation: ok (HA validate_config)\nuse --confirm to apply\n"
	if out != want {
		t.Errorf("preview text =\n%q\nwant\n%q", out, want)
	}
	if got, want := r.sent(), []string{"GET /v1/config/script?id=kino_start", "PUT /v1/config/script?id=kino_start&dry_run=true"}; !slices.Equal(got, want) {
		t.Errorf("preview sent %q, want %q", got, want)
	}
	if b := r.backups(t); len(b) != 0 {
		t.Errorf("the preview wrote backups: %v", b)
	}

	out, err = r.run(t, "--json")
	if err != nil {
		t.Fatalf("preview --json: %v\n%s", err, out)
	}
	m := decodeObject(t, out)
	if got, want := sortedKeys(m), []string{"action", "details", "dry_run", "hint"}; !slices.Equal(got, want) {
		t.Errorf("preview --json keys = %v, want %v\n%s", got, want, out)
	}
	d, _ := m["details"].(map[string]any)
	if got, want := sortedKeys(d), []string{"script", "validation"}; !slices.Equal(got, want) {
		t.Errorf("preview --json details keys = %v, want %v\n%s", got, want, out)
	}
	if m["action"] != "apply script" || m["hint"] != "use --confirm to apply" || m["dry_run"] != true ||
		d["script"] != "kino_start" || d["validation"] != "ok (HA validate_config)" {
		t.Errorf("preview --json = %s", out)
	}
}

func TestScriptApplyCharacterizationConfirm(t *testing.T) {
	r := newScriptApplyRig(t, scriptApplyValid)

	out, err := r.run(t, "--confirm")
	if err != nil {
		t.Fatalf("confirm: %v\n%s", err, out)
	}
	backups := r.backups(t)
	if len(backups) != 1 || !scriptBackupName.MatchString(backups[0]) {
		t.Fatalf("backups = %v, want one <stamp>_script_kino_start.yaml", backups)
	}
	data, err := os.ReadFile(filepath.Join(r.ts.dir, "backups", backups[0]))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != scriptApplyStored {
		t.Errorf("backup holds %q, want the stored text %q", data, scriptApplyStored)
	}
	got := scriptBackupInText.ReplaceAllString(out, "backups/STAMP_script_kino_start.yaml")
	got = strings.ReplaceAll(got, r.ts.dir+string(os.PathSeparator), "DIR/")
	want := scriptApplyDiff + "\nvalidation: ok (HA validate_config)\n" +
		"applied: kino_start\nbackup:  DIR/backups/STAMP_script_kino_start.yaml\nreload:  ok\nstate:   script.kino_start off\n"
	if got != want {
		t.Errorf("confirm text =\n%q\nwant\n%q", got, want)
	}
	if got, want := r.sent(), []string{
		"GET /v1/config/script?id=kino_start",
		"PUT /v1/config/script?id=kino_start&dry_run=false",
		"POST /api/services/script/reload",
		"GET /api/states/script.kino_start",
	}; !slices.Equal(got, want) {
		t.Errorf("confirm sent %q, want %q", got, want)
	}

	out, err = r.run(t, "--confirm", "--json")
	if err != nil {
		t.Fatalf("confirm --json: %v\n%s", err, out)
	}
	m := decodeObject(t, out)
	if got, want := sortedKeys(m), []string{"action", "details", "dry_run", "ok"}; !slices.Equal(got, want) {
		t.Errorf("confirm --json keys = %v, want %v\n%s", got, want, out)
	}
	d, _ := m["details"].(map[string]any)
	if got, want := sortedKeys(d), []string{"backup", "changed_lines", "entity_id", "reloaded", "script", "state", "validation"}; !slices.Equal(got, want) {
		t.Errorf("confirm --json details keys = %v, want %v\n%s", got, want, out)
	}
	if m["action"] != "apply script" || m["ok"] != true || m["dry_run"] != false || d["reloaded"] != true ||
		d["changed_lines"] != float64(2) || d["entity_id"] != "script.kino_start" || d["state"] != "off" ||
		!scriptBackupInText.MatchString(fmt.Sprint(d["backup"])) {
		t.Errorf("confirm --json = %s", out)
	}
}

// The failure characterizations — where a failure part-way leaves things: a
// refused validation writes nothing, a failed write keeps the backup it took
// and reloads nothing, a failed reload is reported, not raised.

// TestScriptApplyCharacterizationValidationUnavailable: validation unavailable refuses --confirm before anything is written.
func TestScriptApplyCharacterizationValidationUnavailable(t *testing.T) {
	r := newScriptApplyRig(t, wsErrorResponse{Code: "unknown_error", Message: "validator down"})
	out, err := r.run(t, "--confirm")
	if err == nil || err.Error() != "script validation unavailable; refusing confirmed apply" {
		t.Fatalf("err = %v, want the refusal\n%s", err, out)
	}
	if got, want := r.sent(), []string{"GET /v1/config/script?id=kino_start"}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want only the read %q", got, want)
	}
	if b := r.backups(t); len(b) != 0 {
		t.Errorf("a refused apply wrote backups: %v", b)
	}
	// The preview names the skip and still rehearses.
	out, err = r.run(t)
	if err != nil || !strings.Contains(out, "  validation: skipped (validate_config unavailable)\n") {
		t.Errorf("preview without the validator: err=%v\n%s", err, out)
	}
	out, err = r.run(t, "--json")
	if err != nil {
		t.Fatalf("preview --json without the validator: %v\n%s", err, out)
	}
	want := []any{"script validation unavailable (error=validate_config failed: validator down)"}
	if got, _ := decodeObject(t, out)["warnings"].([]any); !slices.Equal(got, want) {
		t.Errorf("warnings = %v, want %v", got, want)
	}
}

// TestScriptApplyCharacterizationValidationRejected: validation rejected refuses in the preview too.
func TestScriptApplyCharacterizationValidationRejected(t *testing.T) {
	r := newScriptApplyRig(t, map[string]any{"actions": map[string]any{"valid": false, "error": "bad action"}})
	for _, args := range [][]string{nil, {"--confirm"}} {
		_, err := r.run(t, args...)
		if err == nil || err.Error() != "HA rejected the script sequence: bad action" {
			t.Errorf("%v: err = %v, want the rejection", args, err)
		}
		if got, want := r.sent(), []string{"GET /v1/config/script?id=kino_start"}; !slices.Equal(got, want) {
			t.Errorf("%v: sent %q, want only the read", args, got)
		}
	}
}

// TestScriptApplyCharacterizationFailedWrite: a failed write keeps its backup and reloads nothing.
func TestScriptApplyCharacterizationFailedWrite(t *testing.T) {
	r := newScriptApplyRig(t, scriptApplyValid)
	r.failPut = true
	out, err := r.run(t, "--confirm")
	if err == nil || !strings.HasPrefix(err.Error(), "writing script: ") {
		t.Fatalf("err = %v, want writing script: …\n%s", err, out)
	}
	if got, want := r.sent(), []string{"GET /v1/config/script?id=kino_start", "PUT /v1/config/script?id=kino_start&dry_run=false"}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
	if b := r.backups(t); len(b) != 1 {
		t.Errorf("backups = %v, want the one taken before the write", b)
	}
}

// TestScriptApplyCharacterizationFailedReload: a failed reload is reported in the result.
func TestScriptApplyCharacterizationFailedReload(t *testing.T) {
	r := newScriptApplyRig(t, scriptApplyValid)
	r.failLoad = true
	out, err := r.run(t, "--confirm", "--json")
	if err != nil {
		t.Fatalf("confirm with a failed reload: %v\n%s", err, out)
	}
	m := decodeObject(t, out)
	d, _ := m["details"].(map[string]any)
	if d["reloaded"] != false || m["ok"] != true {
		t.Errorf("reloaded = %v, want false\n%s", d["reloaded"], out)
	}
	want := []any{"script reload failed, config was written but not activated (error=POST /api/services/script/reload: 500 Internal Server Error: reload broke)"}
	if got, _ := m["warnings"].([]any); !slices.Equal(got, want) {
		t.Errorf("warnings = %v, want %v", got, want)
	}
}

// TestScriptApplyCharacterizationNoChanges: no changes.
func TestScriptApplyCharacterizationNoChanges(t *testing.T) {
	r := newScriptApplyRig(t, scriptApplyValid)
	if err := os.WriteFile(r.file, []byte(scriptApplyStored), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := r.run(t, "--confirm")
	if err != nil || out != "no changes detected\n" {
		t.Errorf("no-op confirm: err=%v\n%q", err, out)
	}
	if got, want := r.sent(), []string{"GET /v1/config/script?id=kino_start"}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want only the read", got)
	}
}

// TestScriptApplyCharacterizationValidatorUnreachable covers the other way the
// check does not run: the WebSocket for it cannot be opened at all
// (checkScriptCandidate). The preview carries a skip, --confirm refuses, and
// the warning names the connection, not the validator.
func TestScriptApplyCharacterizationValidatorUnreachable(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))

	// Nothing listens on port 1: the connect fails before any handshake.
	cfg := &config.Config{URL: "http://127.0.0.1:1", Token: "tok"}
	obj := writer.Object{
		Kind:   writer.Script,
		ID:     "kino_start",
		Text:   "alias: New\nsequence: []\n",
		Config: map[string]any{"alias": "New", "sequence": []any{}},
		Stored: scriptApplyStored,
	}
	prevConfirm := flagScriptConfirm
	t.Cleanup(func() { flagScriptConfirm = prevConfirm })

	flagScriptConfirm = false
	checked, err := checkScriptCandidate(context.Background(), cfg, nil, obj)
	if err != nil || checked.Validated() {
		t.Errorf("preview with no validator connection = (validated %v, %v), want a skip", checked.Validated(), err)
	}
	if !strings.Contains(logs.String(), "could not connect WebSocket for script validation") {
		t.Errorf("no warning named the failed connection:\n%s", logs.String())
	}

	flagScriptConfirm = true
	if _, err := checkScriptCandidate(context.Background(), cfg, nil, obj); err == nil ||
		err.Error() != "script validation unavailable; refusing confirmed apply" {
		t.Errorf("confirm with no validator connection: err = %v, want the refusal", err)
	}
}
