package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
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
	// summary, when set, is the companion's D-15 summary, sent as given.
	summary map[string]any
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
			if a.summary != nil {
				out["summary"] = a.summary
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
	// Spelled as the companion sends it (aiohttp's json.dumps: ", " and ": ").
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

// TestConfigRmPreviewShowsTheFirstTopAndTheRest (§3, D-344): the dry run lists
// a directory's count, bytes and first --top paths (default 10), says how many
// more and how to see them, and moves nothing; a trailing "/" is dropped
// before anything is sent (D-266).
func TestConfigRmPreviewShowsTheFirstTopAndTheRest(t *testing.T) {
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
		"  paths:      the first 10 of 23\n    appdaemon/apps/app00.py\n",
		"    appdaemon/apps/app09.py\n  more:       and 13 more — --full or --top 0 lists every path\n",
		"  loaded:     false\n",
		"  validation: none — Home Assistant does not load appdaemon, so it is moved without check_config\n",
		"  to:         .hactl_backups/trash/<trash_id>/appdaemon\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "app10.py") {
		t.Errorf("the default preview lists more than --top paths:\n%s", out)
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

// nestedPaths is a 30-file nested tree as the companion lists it, sorted.
func nestedPaths() []string {
	out := make([]string, 0, 30)
	for i := range 20 {
		out = append(out, fmt.Sprintf("notebooks/example/m%02d.py", i))
	}
	for i := range 7 {
		out = append(out, fmt.Sprintf("notebooks/mine/deep/w%d.ipynb", i))
	}
	out = append(out, "notebooks/.hidden", "notebooks/a.txt", "notebooks/b.txt")
	slices.Sort(out)
	return out
}

// nestedSummary is companion D-15's summary of nestedPaths, as it sends it.
func nestedSummary() map[string]any {
	return map[string]any{
		"top_level": map[string]any{"path": "notebooks", "files": 3, "bytes": 5, "newest": "2026-11-29T14:02:05+00:00"},
		"subdirs": []any{
			map[string]any{"path": "notebooks/empty", "files": 0, "bytes": 0, "newest": nil},
			map[string]any{"path": "notebooks/example", "files": 20, "bytes": 1190000, "newest": "2024-03-01T10:00:00+00:00"},
			map[string]any{"path": "notebooks/mine", "files": 7, "bytes": 402113, "newest": "2026-11-29T13:55:00+00:00"},
		},
	}
}

// TestConfigRmPreviewListsEveryPathUnderJSON (#246, D-344): --json carries
// every path the move takes, never a sample, and no `more`. The companion
// sent all of them all along; hactl cut them to 20.
func TestConfigRmPreviewListsEveryPathUnderJSON(t *testing.T) {
	r := newRmRig(t, map[string]rmAnswer{"notebooks": {kind: "dir", moved: nestedPaths(), bytes: 1592118}})
	for _, extra := range [][]string{{"--json"}, {"--json", "--top", "3"}} {
		out, err := runPolicyCLI(t, r.ts.dir, append([]string{"config", "rm", "notebooks"}, extra...)...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", extra, err, out)
		}
		d, _ := decodeObject(t, out)["details"].(map[string]any)
		got, _ := d["paths"].([]any)
		var paths []string
		for _, p := range got {
			paths = append(paths, fmt.Sprint(p))
		}
		if !slices.Equal(paths, nestedPaths()) {
			t.Errorf("%v: paths = %d of 30: %q", extra, len(paths), paths)
		}
		if _, ok := d["more"]; ok {
			t.Errorf("%v: --json says there is more: %v", extra, d["more"])
		}
	}
}

// TestConfigRmPreviewCapsTextByTopAndFullLiftsIt (#246, D-344, D-17): the
// text lists the first --top paths; --top 0 and --full list every one.
func TestConfigRmPreviewCapsTextByTopAndFullLiftsIt(t *testing.T) {
	r := newRmRig(t, map[string]rmAnswer{"notebooks": {kind: "dir", moved: nestedPaths(), bytes: 1592118}})
	all := nestedPaths()
	for _, tc := range []struct {
		flags []string
		shown int
		head  string
	}{
		{nil, 10, "  paths:      the first 10 of 30\n"},
		{[]string{"--top", "25"}, 25, "  paths:      the first 25 of 30\n"},
		{[]string{"--top", "0"}, 30, "  paths:      all 30\n"},
		{[]string{"--full"}, 30, "  paths:      all 30\n"},
	} {
		out, err := runPolicyCLI(t, r.ts.dir, append([]string{"config", "rm", "notebooks"}, tc.flags...)...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", tc.flags, err, out)
		}
		if !strings.Contains(out, tc.head) {
			t.Errorf("%v: lacks %q:\n%s", tc.flags, tc.head, out)
		}
		for i, p := range all {
			if listed := strings.Contains(out, "\n    "+p+"\n"); listed != (i < tc.shown) {
				t.Errorf("%v: %s listed = %v, want %v", tc.flags, p, listed, i < tc.shown)
			}
		}
		more := fmt.Sprintf("  more:       and %d more — --full or --top 0 lists every path\n", 30-tc.shown)
		if got := strings.Contains(out, "  more:"); got != (tc.shown < 30) || (got && !strings.Contains(out, more)) {
			t.Errorf("%v: want more line %q (only when capped):\n%s", tc.flags, more, out)
		}
	}
}

// TestConfigRmPreviewSummarizesEachSubfolder (#246, companion D-15, D-344):
// above the paths, one row per first-level subfolder with its files, bytes
// and newest mtime in the reader's zone, the path's own files as a
// "(directly)" row; capped by --top like a table. --json carries the
// companion's rows, newest in full ISO 8601 with the reader's offset or null.
func TestConfigRmPreviewSummarizesEachSubfolder(t *testing.T) {
	pinLocalZone(t, time.FixedZone("CET", 3600))
	r := newRmRig(t, map[string]rmAnswer{
		"notebooks": {kind: "dir", moved: nestedPaths(), bytes: 1592118, summary: nestedSummary()},
	})
	out, err := runPolicyCLI(t, r.ts.dir, "config", "rm", "notebooks")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := "  summary:    3 subfolders, and 3 files directly in notebooks\n" +
		"    path                  files  bytes    newest\n" +
		"    notebooks (directly)  3      5        2026-11-29 15:02\n" +
		"    notebooks/empty       0      0        -\n" +
		"    notebooks/example     20     1190000  2024-03-01 11:00\n" +
		"    notebooks/mine        7      402113   2026-11-29 14:55\n" +
		"  paths:      the first 10 of 30\n"
	if !strings.Contains(out, want) {
		t.Errorf("summary: want\n%s\ngot\n%s", want, out)
	}

	out, err = runPolicyCLI(t, r.ts.dir, "config", "rm", "notebooks", "--top", "2")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "    notebooks/empty       0      0      -\n    \u2026+2 more (--full or --top 0 lists every row)\n") ||
		strings.Contains(out, "notebooks/mine ") {
		t.Errorf("--top 2 does not cap the summary rows:\n%s", out)
	}

	out, err = runPolicyCLI(t, r.ts.dir, "config", "rm", "notebooks", "--json", "--top", "1")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	d, _ := decodeObject(t, out)["details"].(map[string]any)
	got, _ := json.Marshal(d["summary"])
	wantJSON := `{"subdirs":[` +
		`{"bytes":0,"files":0,"newest":null,"path":"notebooks/empty"},` +
		`{"bytes":1190000,"files":20,"newest":"2024-03-01T11:00:00+01:00","path":"notebooks/example"},` +
		`{"bytes":402113,"files":7,"newest":"2026-11-29T14:55:00+01:00","path":"notebooks/mine"}],` +
		`"top_level":{"bytes":5,"files":3,"newest":"2026-11-29T15:02:05+01:00","path":"notebooks"}}`
	if string(got) != wantJSON {
		t.Errorf("--json summary =\n%s\nwant\n%s", got, wantJSON)
	}

	// A file's preview has neither rows nor paths; nothing sits directly in a
	// directory that only holds subfolders, so it has no (directly) row.
	only := nestedSummary()
	only["top_level"] = map[string]any{"path": "notebooks", "files": 0, "bytes": 0, "newest": nil}
	r = newRmRig(t, map[string]rmAnswer{
		"notebooks": {kind: "dir", moved: nestedPaths()[3:], bytes: 1592113, summary: only},
		"old.yaml": {kind: "file", moved: []string{"old.yaml"}, bytes: 5, summary: map[string]any{
			"top_level": map[string]any{"path": "old.yaml", "files": 1, "bytes": 5, "newest": "2024-03-01T10:00:00+00:00"},
			"subdirs":   []any{},
		}},
	})
	out, err = runPolicyCLI(t, r.ts.dir, "config", "rm", "notebooks")
	if err != nil || !strings.Contains(out, "  summary:    3 subfolders, nothing directly in notebooks\n") ||
		strings.Contains(out, "(directly)") {
		t.Errorf("subfolders only: %v\n%s", err, out)
	}
	out, err = runPolicyCLI(t, r.ts.dir, "config", "rm", "old.yaml", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if d, _ := decodeObject(t, out)["details"].(map[string]any); d["summary"] != nil || d["paths"] != nil {
		t.Errorf("a file's preview carries a summary or paths: %v", d)
	}
}

// TestConfigRmFullPreviewWitnessesTheConfirm (#246, D-344): the output flags
// that lift the caps are global, so they are not part of the confirm witness —
// a --full, --top 0 or --json preview authorizes the plain --confirm.
func TestConfigRmFullPreviewWitnessesTheConfirm(t *testing.T) {
	resetSubcommandFlags()
	t.Cleanup(resetSubcommandFlags)
	if err := configRmCmd.ParseFlags([]string{"--full", "--top", "0", "--json"}); err != nil {
		t.Fatal(err)
	}
	if got := witnessArgs(configRmCmd, []string{"notebooks"}); !slices.Equal(got, []string{"notebooks"}) {
		t.Errorf("witness words of a --full --top 0 --json preview = %q, want just the path", got)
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
