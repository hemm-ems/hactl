package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

// rmRig is a fake companion for `config rm`: the DELETE answers the dry run
// and the move from one table, the tree walk answers what the trash holds,
// and every request is recorded as "<method> <route> <path> dry_run=<raw>".
type rmRig struct {
	ts       *cmdTestServer
	mu       sync.Mutex
	requests []string
}

type rmAnswer struct {
	kind   string
	moved  []string
	bytes  int64
	loaded bool
	// status and body, when set, are the companion's refusal: the DELETE
	// answers them as plain text, for the dry run and the move alike.
	status int
	body   string
	// moveStatus, when set, is the move's own refusal (the dry run passes).
	moveStatus int
	moveBody   string
	// trashFiles, when set, is what the trash walk counts instead of moved;
	// stays keeps the path answering after the move (a readback mismatch).
	trashFiles int
	stays      bool
}

const rmTrash = ".hactl_backups/trash/20261129T120000Z"

func newRmRig(t *testing.T, answers map[string]rmAnswer) *rmRig {
	t.Helper()
	r := &rmRig{}
	record := func(s string) {
		r.mu.Lock()
		r.requests = append(r.requests, s)
		r.mu.Unlock()
	}
	moved := map[string]bool{}
	handlers := map[string]http.HandlerFunc{
		"/v1/config/file": func(w http.ResponseWriter, req *http.Request) {
			q := req.URL.Query()
			p := q.Get("path")
			record(fmt.Sprintf("%s config/file %s dry_run=%s", req.Method, p, q.Get("dry_run")))
			if req.Method != http.MethodDelete {
				http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
				return
			}
			a, ok := answers[p]
			if !ok {
				http.Error(w, "Not found: "+p, http.StatusNotFound)
				return
			}
			if a.status != 0 {
				companionRefusal(w, a.status, a.body)
				return
			}
			dry := q.Get("dry_run") != "false"
			if !dry && a.moveStatus != 0 {
				companionRefusal(w, a.moveStatus, a.moveBody)
				return
			}
			out := map[string]any{
				"status": "dry_run", "path": p, "kind": a.kind, "files": len(a.moved), "bytes": a.bytes,
				"moved": a.moved, "loaded": a.loaded,
			}
			if !dry {
				moved[p] = true
				out["status"], out["validated"], out["trash_id"], out["trash"] = "moved", a.loaded, "20261129T120000Z", rmTrash
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		},
		"/v1/config/tree": func(w http.ResponseWriter, req *http.Request) {
			p := req.URL.Query().Get("path")
			record("GET config/tree " + p)
			orig, inTrash := strings.CutPrefix(p, rmTrash+"/")
			a, ok := answers[orig]
			// In the trash only once moved; where it was only until then —
			// or always, for a rig that keeps it there (stays).
			present := inTrash == moved[orig] || (a.stays && !inTrash)
			if !ok || !present {
				http.Error(w, "Not found: "+p, http.StatusNotFound)
				return
			}
			files := len(a.moved)
			if inTrash && a.trashFiles != 0 {
				files = a.trashFiles
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"path": p, "kind": a.kind, "files": files, "bytes": a.bytes, "paths": a.moved,
				"truncated": false, "over_cap": false,
			})
		},
	}
	r.ts = startCmdServer(t, map[string]any{}, handlers)
	pointAtCompanion(t, r.ts)
	return r
}

// companionRefusal answers as the companion's error middleware does: every
// refusal in its envelope, {"error": {"code", "message"}}.
func companionRefusal(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// Spelled as the companion sends it (aiohttp's json.dumps: ", " and ": "),
	// which companionErrorMessage reads a body cut at the client's cap by.
	msg, _ := json.Marshal(message)
	_, _ = fmt.Fprintf(w, `{"error": {"code": %d, "message": %s}}`, status, msg)
}

func (r *rmRig) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

func (r *rmRig) moves() []string {
	var out []string
	for _, s := range r.got() {
		if strings.HasPrefix(s, "DELETE ") && strings.HasSuffix(s, "dry_run=false") {
			out = append(out, s)
		}
	}
	return out
}

func appdaemonFiles(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("appdaemon/apps/app%02d.py", i)
	}
	return out
}

// TestConfigRmPreviewShowsTheFirstTwentyAndTheRest (§3): the dry run lists a
// directory's count, bytes and first 20 paths, says how many more, and moves
// nothing; a trailing "/" is dropped before anything is sent (D-266).
func TestConfigRmPreviewShowsTheFirstTwentyAndTheRest(t *testing.T) {
	r := newRmRig(t, map[string]rmAnswer{
		"appdaemon":    {kind: "dir", moved: appdaemonFiles(23), bytes: 4096},
		"packages/old": {kind: "file", moved: []string{"packages/old"}, bytes: 12, loaded: true},
	})
	out, err := runPolicyCLI(t, r.ts.dir, "config", "rm", "appdaemon/")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"dry-run: would move a config path to the trash\n",
		"  path:       appdaemon\n",
		"  kind:       dir\n",
		"  files:      23\n",
		"  bytes:      4096\n",
		"  paths:      the first 20 of 23\n    appdaemon/apps/app00.py\n",
		"    appdaemon/apps/app19.py\n  more:       and 3 more\n",
		"  loaded:     false\n",
		"  validation: none — Home Assistant does not load appdaemon, so it is moved without check_config\n",
		"  to:         .hactl_backups/trash/<trash_id>/appdaemon\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "app20.py") {
		t.Errorf("the preview lists more than 20 paths:\n%s", out)
	}
	if lastLine(out) != "use --confirm to move it to the trash" {
		t.Errorf("hint: %q", lastLine(out))
	}
	if got := r.got(); !slices.Equal(got, []string{"DELETE config/file appdaemon dry_run=true"}) {
		t.Errorf("requests = %q, want the one dry run", got)
	}

	out, err = runPolicyCLI(t, r.ts.dir, "config", "rm", "packages/old", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	m := decodeObject(t, out)
	wantField(t, "json", m, "dry_run", true)
	d, _ := m["details"].(map[string]any)
	if d["kind"] != "file" || d["loaded"] != true || d["files"] != float64(1) || d["path"] != "packages/old" {
		t.Errorf("details = %v", d)
	}
	if _, ok := d["paths"]; ok {
		t.Errorf("a file's preview lists paths: %v", d)
	}
	if !strings.HasPrefix(fmt.Sprint(d["validation"]), "check_config before and after") {
		t.Errorf("validation = %v", d["validation"])
	}
	if len(r.moves()) != 0 {
		t.Errorf("a preview moved: %q", r.moves())
	}
}

// TestConfigRmConfirmReportsTheTrashAndTheRestore (§3, D-265, H-12): the move
// is sent once, read back through the companion's tree walk of the trash and
// of the old path, and the result names where it went and how to put it back.
func TestConfigRmConfirmReportsTheTrashAndTheRestore(t *testing.T) {
	r := newRmRig(t, map[string]rmAnswer{"notebooks": {kind: "dir", moved: []string{"notebooks/a.ipynb", "notebooks/b.ipynb"}, bytes: 300}})
	out, err := runPolicyCLI(t, r.ts.dir, "config", "rm", "notebooks", "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	loc := rmTrash + "/notebooks"
	for _, want := range []string{
		"moved notebooks (dir, 2 files, 300 bytes) to " + loc,
		"validated: no — Home Assistant does not load it",
		"in the trash: 2 files, 300 bytes",
		"restore: hactl config trash restore 20261129T120000Z",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "warning") {
		t.Errorf("a clean move warned:\n%s", out)
	}
	want := []string{
		"DELETE config/file notebooks dry_run=true",
		"DELETE config/file notebooks dry_run=false",
		"GET config/tree " + loc,
		"GET config/tree notebooks",
	}
	if got := r.got(); !slices.Equal(got, want) {
		t.Errorf("requests = %q\nwant       %q", got, want)
	}

	r = newRmRig(t, map[string]rmAnswer{"notebooks": {kind: "dir", moved: []string{"notebooks/a.ipynb"}, bytes: 3}})
	out, err = runPolicyCLI(t, r.ts.dir, "config", "rm", "notebooks", "--confirm", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	m := decodeObject(t, out)
	wantField(t, "json", m, "ok", true)
	d, _ := m["details"].(map[string]any)
	requireKeys(t, "details", d, "path", "kind", "files", "bytes", "moved", "loaded", "validated", "trash_id", "trash", "location", "manifest", "in_trash", "restore")
	if d["location"] != loc || d["manifest"] != rmTrash+".manifest.json" || d["trash_id"] != "20261129T120000Z" {
		t.Errorf("details = %v", d)
	}
}

// TestConfigRmReadbackMismatchWarns (H-12): a trash holding other counts than
// the move answered is said, not passed over, and so is a path still there.
func TestConfigRmReadbackMismatchWarns(t *testing.T) {
	r := newRmRig(t, map[string]rmAnswer{"notebooks": {kind: "dir", moved: []string{"notebooks/a", "notebooks/b"}, bytes: 3, trashFiles: 1, stays: true}})
	out, err := runPolicyCLI(t, r.ts.dir, "config", "rm", "notebooks", "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"the trash holds 1 files, 3 bytes at " + rmTrash + "/notebooks; the move answered 2 files, 3 bytes",
		"notebooks still answers in the config directory after the move",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}
}

// TestConfigRmPassesTheCompanionsRefusalThrough (D-266): hactl keeps no copy
// of the refuse list — the companion's text reaches the caller verbatim, with
// a non-zero exit, from the dry run (nothing else is sent) and from the move
// (a rollback's 400 is said as the companion said it). The envelope the
// companion wraps it in is not.
func TestConfigRmPassesTheCompanionsRefusalThrough(t *testing.T) {
	const include = "sensors.yaml is loaded through a plain !include from configuration.yaml; remove the !include first"
	const rollback = "Config validation failed: removing packages/x.yaml adds: Invalid config for 'input_number': required key 'max' not provided. Moved back; nothing is in the trash."
	const unavailable = "Config validation could not run: Home Assistant is not running. Nothing was moved."
	r := newRmRig(t, map[string]rmAnswer{
		"sensors.yaml":       {status: http.StatusConflict, body: include},
		"configuration.yaml": {status: http.StatusConflict, body: "configuration.yaml is Home Assistant's own file and is never removed"},
		"../etc":             {status: http.StatusBadRequest, body: "'../etc' is not a path inside the config directory (and never the directory itself)"},
		"packages/x.yaml":    {kind: "file", moved: []string{"packages/x.yaml"}, loaded: true, moveStatus: http.StatusBadRequest, moveBody: rollback},
		"packages/y.yaml":    {kind: "file", moved: []string{"packages/y.yaml"}, loaded: true, moveStatus: http.StatusServiceUnavailable, moveBody: unavailable},
	})
	for _, tc := range []struct {
		path, want string
		confirm    bool
	}{
		{"sensors.yaml", "409 Conflict: " + include, false},
		{"sensors.yaml", "409 Conflict: " + include, true},
		{"configuration.yaml", "Home Assistant's own file", true},
		{"../etc", "400 Bad Request: '../etc' is not a path inside the config directory", false},
		{"nowhere.yaml", "404 Not Found: Not found: nowhere.yaml", false},
		{"packages/x.yaml", "400 Bad Request: " + rollback, true},
		{"packages/y.yaml", "503 Service Unavailable: " + unavailable, true},
	} {
		args := []string{"config", "rm", tc.path}
		if tc.confirm {
			args = append(args, "--confirm")
		}
		out, err := runPolicyCLI(t, r.ts.dir, args...)
		if err == nil || cliExitCode(err) == 0 {
			t.Errorf("%q: exit 0, want a refusal\n%s", args, out)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "config rm "+tc.path+": ") || strings.Contains(err.Error(), `"error"`) {
			t.Errorf("%q: error %q, want it to carry %q", args, err, tc.want)
		}
	}
	for _, s := range r.moves() {
		if !strings.Contains(s, "packages/") {
			t.Errorf("a refused dry run was followed by a move: %q", r.moves())
		}
	}
	if len(r.moves()) != 2 {
		t.Errorf("moves = %q, want exactly the two whose dry run passed", r.moves())
	}
}

// TestConfirmedConfigRmFailureSaysWhereToLook (D-269): a move that failed on a
// 5xx other than the companion's own validation refusal may have happened, so
// it is sent once and the error says to look in the trash before running it
// again. A 4xx is a refusal and says nothing of the kind.
func TestConfirmedConfigRmFailureSaysWhereToLook(t *testing.T) {
	r := newRmRig(t, map[string]rmAnswer{
		"old.yaml": {kind: "file", moved: []string{"old.yaml"}, moveStatus: http.StatusInternalServerError, moveBody: "Writing the trash manifest failed: disk full"},
		"new.yaml": {kind: "file", moved: []string{"new.yaml"}, moveStatus: http.StatusConflict, moveBody: "new.yaml changed since the dry run"},
	})
	_, err := runPolicyCLI(t, r.ts.dir, "config", "rm", "old.yaml", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "500 Internal Server Error: Writing the trash manifest failed: disk full") ||
		!strings.Contains(err.Error(), "look in .hactl_backups/trash/ before running it again") {
		t.Errorf("a 500 on the move: %v", err)
	}
	if n := len(r.moves()); n != 1 {
		t.Errorf("the move was sent %d times, want once: %q", n, r.got())
	}
	_, err = runPolicyCLI(t, r.ts.dir, "config", "rm", "new.yaml", "--confirm")
	if err == nil || strings.Contains(err.Error(), "may have happened") {
		t.Errorf("a 409 on the move: %v", err)
	}
}

// TestConfigRmRefusedByItsPlan (D-267, D-268): the plan is delete file:<p>
// for the path and for every path the dry run says moves, so a deny on one
// file inside a directory refuses the directory; hactl's own folder is
// refused by the built-in deny whatever the profile says — even when a
// companion would move it. A refused plan never reaches the move.
func TestConfigRmRefusedByItsPlan(t *testing.T) {
	r := newRmRig(t, map[string]rmAnswer{
		"appdaemon":        {kind: "dir", moved: []string{"appdaemon/apps/a.py", "appdaemon/secrets.yaml"}, bytes: 9},
		"old.yaml":         {kind: "file", moved: []string{"old.yaml"}, bytes: 1},
		"hactl/notes.yaml": {kind: "file", moved: []string{"hactl/notes.yaml"}, bytes: 1},
	})
	writePolicyFile(t, r.ts.dir, agentPolicy("    deny:\n      \"file:appdaemon/secrets.yaml\": [delete]\n      \"file:old.yaml\": [delete]\n"))

	out, err := runPolicyCLI(t, r.ts.dir, "config", "rm", "appdaemon")
	assertRefused(t, "dir preview", out, err, `delete file:appdaemon/secrets.yaml — deny "file:appdaemon/secrets.yaml" [delete] (line 6)`)
	if !strings.Contains(out, "checked: 3 resources, 1 denied") {
		t.Errorf("the plan is not the dir + its two files:\n%s", out)
	}
	out, err = runPolicyCLI(t, r.ts.dir, "config", "rm", "appdaemon", "--confirm")
	assertRefused(t, "dir --confirm", out, err, `delete file:appdaemon/secrets.yaml — deny "file:appdaemon/secrets.yaml" [delete] (line 6)`)

	out, err = runPolicyCLI(t, r.ts.dir, "config", "rm", "old.yaml", "--confirm")
	assertRefused(t, "file --confirm", out, err, `delete file:old.yaml — deny "file:old.yaml" [delete] (line 7)`)

	writePolicyFile(t, r.ts.dir, agentPolicy("    allow:\n      \"file:hactl/**\": [delete]\n"))
	out, err = runPolicyCLI(t, r.ts.dir, "config", "rm", "hactl/notes.yaml", "--confirm")
	assertRefused(t, "hactl/ under an allow", out, err,
		`delete file:hactl/notes.yaml — built-in: deny "file:hactl/**" [control edit create delete] (hactl's own folder)`)

	if m := r.moves(); len(m) != 0 {
		t.Errorf("a refused plan reached the move: %q", m)
	}

	// The same rig under a profile that allows it moves (the refusals above
	// are the policy's, not the rig's).
	writePolicyFile(t, r.ts.dir, policyAllowEverything)
	if out, err := runPolicyCLI(t, r.ts.dir, "config", "rm", "appdaemon", "--confirm"); err != nil {
		t.Fatalf("allowed: %v\n%s", err, out)
	}
	if n := len(r.moves()); n != 1 {
		t.Errorf("moves = %d, want 1", n)
	}
}

// TestConfigRmRefusesAnEmptyPath: "/" and "" name no path; nothing is sent.
func TestConfigRmRefusesAnEmptyPath(t *testing.T) {
	r := newRmRig(t, map[string]rmAnswer{})
	for _, arg := range []string{"/", "//"} { // a blank one is takes()'s refusal
		_, err := runPolicyCLI(t, r.ts.dir, "config", "rm", arg)
		if err == nil || !strings.Contains(err.Error(), "names no path inside the config directory") {
			t.Errorf("%q: %v", arg, err)
		}
	}
	if got := r.got(); len(got) != 0 {
		t.Errorf("an empty path was sent: %q", got)
	}
}

func init() {
	confirmedCoverageCases = append(confirmedCoverageCases, confirmedCoverageCase{
		name: "config rm",
		start: func(t *testing.T) (string, []string) {
			t.Helper()
			r := newRmRig(t, map[string]rmAnswer{"appdaemon": {kind: "dir", moved: []string{"appdaemon/a.py", "appdaemon/b/c.py"}, bytes: 2}})
			return r.ts.dir, []string{"config", "rm", "appdaemon/", "--confirm"}
		},
	})
}

// TestCompanionErrorMessageUnwrapsTheEnvelope (D-266): the companion answers
// every refusal as {"error": {"code", "message"}}; the caller reads the
// message, unescaped, and a body cut at the client's cap keeps its "…".
func TestCompanionErrorMessageUnwrapsTheEnvelope(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"error": {"code": 409, "message": "configuration.yaml is one of Home Assistant's own files"}}`, "configuration.yaml is one of Home Assistant's own files"},
		{`{"error": {"code": 400, "message": "removing x adds: Invalid config for 'input_number' at \"p.yaml\""}}`, `removing x adds: Invalid config for 'input_number' at "p.yaml"`},
		{`{"error": {"code": 400, "message": "Config validation failed: removing x adds: a long li…`, "Config validation failed: removing x adds: a long li…"},
		{"Not found: x", "Not found: x"},
		{`{"other": 1}`, `{"other": 1}`},
	} {
		if got := companionErrorMessage(tc.body); got != tc.want {
			t.Errorf("companionErrorMessage(%q) = %q, want %q", tc.body, got, tc.want)
		}
	}
}
