package cmd

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

// trashRig is a fake companion for `config trash`: the restore answers the
// dry run and the apply from one table, the trash listing lists every batch
// not restored yet (plus rows a test adds as they are), and the tree walk
// answers a path once its batch is restored. Every request is recorded as
// "<method> <route> <arg>".
type trashRig struct {
	ts        *cmdTestServer
	answers   map[string]trashAnswer
	extraRows []map[string]any

	mu       sync.Mutex
	requests []string
	restored map[string]bool
}

type trashAnswer struct {
	path      string
	kind      string
	restored  []string
	recreated []string
	bytes     int64
	loaded    bool
	// status and body, when set, are the companion's refusal of the dry run
	// and the apply alike; applyStatus is the apply's own (the dry run passes).
	status      int
	body        string
	applyStatus int
	applyBody   string
	// treeFiles, when set, is what the walk of the restored path counts;
	// stays keeps the batch listed after the restore (a readback mismatch);
	// applyPath, when set, is the path the apply answers instead of path.
	treeFiles int
	stays     bool
	applyPath string
}

const trashA = "20261129T143005Z"

func newTrashRig(t *testing.T, answers map[string]trashAnswer, extraRows ...map[string]any) *trashRig {
	t.Helper()
	r := &trashRig{restored: map[string]bool{}, answers: answers, extraRows: extraRows}
	r.ts = startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/v1/config/trash/restore": r.restore,
		"/v1/config/trash":         r.list,
		"/v1/config/tree":          r.tree,
	})
	pointAtCompanion(t, r.ts)
	return r
}

func (r *trashRig) record(s string) {
	r.mu.Lock()
	r.requests = append(r.requests, s)
	r.mu.Unlock()
}

func trashRigAnswer(id string, a trashAnswer, status string) map[string]any {
	return map[string]any{
		"status": status, "trash_id": id, "trash": ".hactl_backups/trash/" + id, "path": a.path, "kind": a.kind,
		"files": len(a.restored), "bytes": a.bytes, "restored": a.restored, "recreated": nonNilStrings(a.recreated),
		"loaded": a.loaded,
	}
}

func (r *trashRig) restore(w http.ResponseWriter, req *http.Request) {
	var body struct {
		TrashID string `json:"trash_id"`
		DryRun  *bool  `json:"dry_run"`
	}
	_ = json.NewDecoder(req.Body).Decode(&body)
	dry := body.DryRun == nil || *body.DryRun
	r.record(fmt.Sprintf("%s trash/restore %s dry_run=%v", req.Method, body.TrashID, dry))
	if req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" {
		http.Error(w, "unexpected request", http.StatusMethodNotAllowed)
		return
	}
	a, ok := r.answers[body.TrashID]
	switch {
	case !ok:
		companionRefusal(w, http.StatusNotFound, "no trash batch "+body.TrashID)
		return
	case a.status != 0:
		companionRefusal(w, a.status, a.body)
		return
	case !dry && a.applyStatus != 0:
		companionRefusal(w, a.applyStatus, a.applyBody)
		return
	}
	out := trashRigAnswer(body.TrashID, a, "dry_run")
	if !dry {
		r.mu.Lock()
		r.restored[body.TrashID] = true
		r.mu.Unlock()
		out["status"], out["validated"] = "restored", a.loaded
		if a.applyPath != "" {
			out["path"] = a.applyPath
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (r *trashRig) list(w http.ResponseWriter, _ *http.Request) {
	r.record("GET config/trash")
	rows := []map[string]any{}
	r.mu.Lock()
	for _, id := range slices.Sorted(maps.Keys(r.answers)) {
		a := r.answers[id]
		if a.status != 0 || (r.restored[id] && !a.stays) {
			continue
		}
		row := trashRigAnswer(id, a, "")
		delete(row, "status")
		delete(row, "restored")
		delete(row, "recreated")
		row["moved_at"], row["validated"], row["occupied"] = "2026-11-29T14:30:05+00:00", false, false
		rows = append(rows, row)
	}
	r.mu.Unlock()
	rows = append(rows, r.extraRows...)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"batches": rows})
}

func (r *trashRig) tree(w http.ResponseWriter, req *http.Request) {
	p := req.URL.Query().Get("path")
	r.record("GET config/tree " + p)
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, a := range r.answers {
		if a.path != p || !r.restored[id] {
			continue
		}
		files := len(a.restored)
		if a.treeFiles != 0 {
			files = a.treeFiles
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"path": p, "kind": a.kind, "files": files, "bytes": a.bytes, "paths": a.restored,
			"truncated": false, "over_cap": false,
		})
		return
	}
	companionRefusal(w, http.StatusNotFound, "Not found: "+p)
}

func (r *trashRig) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

func (r *trashRig) applies() []string {
	var out []string
	for _, s := range r.got() {
		if strings.HasPrefix(s, "POST ") && strings.HasSuffix(s, "dry_run=false") {
			out = append(out, s)
		}
	}
	return out
}

// TestConfigTrashLsTableAndJSON (D-280): one row per batch as the companion
// sent it; a damaged batch shows its problem and only what it has, an
// occupied one says so, and --json is the rows as given — an absent field
// stays absent.
func TestConfigTrashLsTableAndJSON(t *testing.T) {
	problem := map[string]any{
		"trash_id": "20261128T090000Z", "trash": ".hactl_backups/trash/20261128T090000Z",
		"problem": "its manifest cannot be read; restore it by hand",
	}
	occupied := map[string]any{
		"trash_id": "20261127T080000Z", "trash": ".hactl_backups/trash/20261127T080000Z",
		"moved_at": "2026-11-27T08:00:00+00:00", "path": "old.yaml", "kind": "file", "files": 1, "bytes": 12,
		"loaded": true, "validated": true, "occupied": true,
	}
	r := newTrashRig(t, map[string]trashAnswer{
		trashA: {path: "appdaemon", kind: "dir", restored: appdaemonFiles(3), bytes: 4096},
	}, problem, occupied)
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "ls")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("want a header and three rows:\n%s", out)
	}
	for _, h := range []string{"trash_id", "moved_at", "path", "kind", "files", "bytes", "validated", "status"} {
		if !strings.Contains(lines[0], h) {
			t.Errorf("header lacks %q: %q", h, lines[0])
		}
	}
	for i, want := range [][]string{
		{trashA, "2026-11-29T14:30:05+00:00", "appdaemon", "dir", "3", "4096", "no", "ok"},
		{"20261128T090000Z", "-", "problem: its manifest cannot be read; restore it by hand"},
		{"20261127T080000Z", "old.yaml", "file", "1", "12", "yes", "occupied"},
	} {
		for _, cell := range want {
			if !strings.Contains(lines[i+1], cell) {
				t.Errorf("row %d lacks %q: %q", i+1, cell, lines[i+1])
			}
		}
	}

	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "ls", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 3 {
		t.Fatalf("--json is not the three rows (%v):\n%s", err, out)
	}
	if rows[0]["trash_id"] != trashA || rows[0]["files"] != float64(3) || rows[0]["occupied"] != false || rows[0]["validated"] != false {
		t.Errorf("row 0 = %v", rows[0])
	}
	if len(rows[1]) != 3 || rows[1]["problem"] != problem["problem"] {
		t.Errorf("the damaged row gained fields or lost its problem: %v", rows[1])
	}
	if _, ok := rows[0]["problem"]; ok {
		t.Errorf("a sound row carries a problem: %v", rows[0])
	}
	if rows[2]["occupied"] != true || rows[2]["validated"] != true {
		t.Errorf("row 2 = %v", rows[2])
	}
}

// TestConfigTrashLsEmpty: an empty trash says so in a line, and is [] in JSON.
func TestConfigTrashLsEmpty(t *testing.T) {
	r := newTrashRig(t, map[string]trashAnswer{})
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "ls")
	if err != nil || strings.TrimSpace(out) != "the trash is empty" {
		t.Errorf("empty trash: %v\n%q", err, out)
	}
	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "ls", "--json")
	if err != nil || strings.TrimSpace(out) != "[]" {
		t.Errorf("empty trash --json: %v\n%q", err, out)
	}
}

// TestTrashRestorePreviewListsEveryPathUnderJSON (#246, D-344): like config
// rm's, the restore preview's --json carries every restored path with no
// `more`, and --full lists every one in the text.
func TestTrashRestorePreviewListsEveryPathUnderJSON(t *testing.T) {
	r := newTrashRig(t, map[string]trashAnswer{
		trashA: {path: "appdaemon", kind: "dir", restored: appdaemonFiles(23), bytes: 4096},
	})
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA, "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	d, _ := decodeObject(t, out)["details"].(map[string]any)
	if got, _ := d["restored"].([]any); len(got) != 23 || got[22] != "appdaemon/apps/app22.py" {
		t.Errorf("--json restored = %d of 23: %v", len(got), got)
	}
	if _, ok := d["more"]; ok {
		t.Errorf("--json says there is more: %v", d["more"])
	}
	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA, "--full")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "  restored:   all 23\n") || !strings.Contains(out, "    appdaemon/apps/app22.py\n") ||
		strings.Contains(out, "  more:") {
		t.Errorf("--full does not list every restored path:\n%s", out)
	}
}

// TestConfigTrashRestorePreview (D-280, D-344): the dry run names what comes
// back — the first --top restored paths and how many more, the recreated directories,
// whether check_config runs — and restores nothing.
func TestConfigTrashRestorePreview(t *testing.T) {
	r := newTrashRig(t, map[string]trashAnswer{
		trashA:             {path: "appdaemon", kind: "dir", restored: appdaemonFiles(23), bytes: 4096},
		"20261129T150210Z": {path: "packages/old/x.yaml", kind: "file", restored: []string{"packages/old/x.yaml"}, recreated: []string{"packages", "packages/old"}, bytes: 12, loaded: true},
	})
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"dry-run: would restore a config path from the trash\n",
		"  trash_id:   " + trashA + "\n",
		"  path:       appdaemon\n",
		"  kind:       dir\n",
		"  files:      23\n",
		"  bytes:      4096\n",
		"  restored:   the first 10 of 23\n    appdaemon/apps/app00.py\n",
		"    appdaemon/apps/app09.py\n  more:       and 13 more — --full or --top 0 lists every path\n",
		"  recreated:  none\n",
		"  loaded:     false\n",
		"  validation: none — the removal was not validated and Home Assistant does not load appdaemon now, so it is restored without check_config\n",
		"  from:       .hactl_backups/trash/" + trashA + "/appdaemon\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "app10.py") {
		t.Errorf("the default preview lists more than --top paths:\n%s", out)
	}
	if lastLine(out) != "use --confirm to restore it" {
		t.Errorf("hint: %q", lastLine(out))
	}
	if got := r.got(); !slices.Equal(got, []string{"POST trash/restore " + trashA + " dry_run=true"}) {
		t.Errorf("requests = %q, want the one dry run", got)
	}

	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", "20261129T150210Z", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	m := decodeObject(t, out)
	wantField(t, "json", m, "dry_run", true)
	d, _ := m["details"].(map[string]any)
	requireKeys(t, "details", d, "trash_id", "path", "kind", "files", "bytes", "restored", "recreated", "loaded", "validation", "from")
	if d["loaded"] != true || fmt.Sprint(d["recreated"]) != "[packages packages/old]" || fmt.Sprint(d["restored"]) != "[packages/old/x.yaml]" {
		t.Errorf("details = %v", d)
	}
	if !strings.HasPrefix(fmt.Sprint(d["validation"]), "check_config before and after the restore") {
		t.Errorf("validation = %v", d["validation"])
	}
	if len(r.applies()) != 0 {
		t.Errorf("a preview restored: %q", r.applies())
	}
}

// TestConfigTrashRestoreConfirmReadsBack (D-280, H-12): the restore is sent
// once and read back — the path through the tree walk, the batch through the
// listing — and the result names the record.
func TestConfigTrashRestoreConfirmReadsBack(t *testing.T) {
	r := newTrashRig(t, map[string]trashAnswer{
		trashA: {path: "notebooks", kind: "dir", restored: []string{"notebooks/a.ipynb", "notebooks/b.ipynb"}, recreated: []string{}, bytes: 300},
	})
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA, "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"restored notebooks (dir, 2 files, 300 bytes) from .hactl_backups/trash/" + trashA,
		"validated: no — check_config did not run",
		"in place: 2 files, 300 bytes",
		"record: .hactl_backups/trash/" + trashA + ".restored.json",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "warning") || strings.Contains(out, "recreated:") {
		t.Errorf("a clean restore warned or invented a recreated line:\n%s", out)
	}
	want := []string{
		"POST trash/restore " + trashA + " dry_run=true",
		"POST trash/restore " + trashA + " dry_run=false",
		"GET config/tree notebooks",
		"GET config/trash",
	}
	if got := r.got(); !slices.Equal(got, want) {
		t.Errorf("requests = %q\nwant       %q", got, want)
	}

	r = newTrashRig(t, map[string]trashAnswer{
		trashA: {path: "packages/old.yaml", kind: "file", restored: []string{"packages/old.yaml"}, recreated: []string{"packages"}, bytes: 3, loaded: true},
	})
	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA, "--confirm", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	m := decodeObject(t, out)
	wantField(t, "json", m, "ok", true)
	d, _ := m["details"].(map[string]any)
	requireKeys(t, "details", d, "trash_id", "trash", "path", "kind", "files", "bytes", "restored", "recreated", "loaded", "validated", "record", "in_place")
	if d["validated"] != true || d["record"] != ".hactl_backups/trash/"+trashA+".restored.json" || fmt.Sprint(d["recreated"]) != "[packages]" {
		t.Errorf("details = %v", d)
	}
}

// TestConfigTrashRestoreReadbackMismatchWarns (H-12): a path holding other
// counts than the restore answered, a batch still listed, and an apply that
// put back another path than its dry run are each said, never passed over.
func TestConfigTrashRestoreReadbackMismatchWarns(t *testing.T) {
	r := newTrashRig(t, map[string]trashAnswer{
		trashA: {path: "notebooks", kind: "dir", restored: []string{"notebooks/a", "notebooks/b"}, bytes: 3, treeFiles: 1, stays: true},
	})
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA, "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"notebooks holds a dir of 1 files, 3 bytes; the restore answered a dir of 2 files, 3 bytes",
		"the trash still lists " + trashA + " after the restore",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}

	r = newTrashRig(t, map[string]trashAnswer{
		trashA: {path: "notebooks", kind: "dir", restored: []string{"notebooks/a"}, bytes: 3, applyPath: "elsewhere"},
	})
	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA, "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"the restore put back elsewhere (1 paths); its dry run, which the policy checked, named notebooks (1 paths)",
		"reading elsewhere back failed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}
}

// TestConfigTrashRestorePassesTheCompanionsRefusalThrough (D-280): the
// companion's refusals reach the caller verbatim with a non-zero exit, the
// envelope unwrapped — from the dry run (nothing else is sent) and from the
// apply. A 400 after the apply is the validation, and says the batch is back
// in the trash.
func TestConfigTrashRestorePassesTheCompanionsRefusalThrough(t *testing.T) {
	const occupied = "old.yaml exists again; a restore never overwrites; nothing restored"
	const again = trashA + " was restored already (.hactl_backups/trash/" + trashA + ".restored.json)"
	const rollback = "Config validation failed: restoring packages/x.yaml adds: Invalid config for 'input_number': required key 'max' not provided. Moved back into the trash; nothing was restored (20261129T150210Z is unchanged)."
	const unavailable = "Config validation could not run: Home Assistant is not running. Nothing was restored."
	// The companion's 503 after the restore (D-311): the check ran before it
	// and not after, and the restore was taken back.
	const undoneUnavailable = "Config validation could not run: check_config timed out. Moved back into the trash; nothing was restored (20261129T170000Z is unchanged)."
	r := newTrashRig(t, map[string]trashAnswer{
		"20261129T100000Z": {status: http.StatusConflict, body: occupied},
		trashA:             {status: http.StatusConflict, body: again},
		"20261129T150210Z": {path: "packages/x.yaml", kind: "file", restored: []string{"packages/x.yaml"}, loaded: true, applyStatus: http.StatusBadRequest, applyBody: rollback},
		"20261129T160000Z": {path: "packages/y.yaml", kind: "file", restored: []string{"packages/y.yaml"}, loaded: true, applyStatus: http.StatusServiceUnavailable, applyBody: unavailable},
		"20261129T170000Z": {path: "packages/z.yaml", kind: "file", restored: []string{"packages/z.yaml"}, loaded: true, applyStatus: http.StatusServiceUnavailable, applyBody: undoneUnavailable},
		"bogus":            {status: http.StatusBadRequest, body: "'trash_id' must be a trash id as GET /v1/config/trash lists it, e.g. 20261129T143012Z"},
	})
	for _, tc := range []struct {
		id, want, notWant string
		confirm           bool
	}{
		{"20261129T100000Z", "409 Conflict: " + occupied, "may have happened", false},
		{"20261129T100000Z", "409 Conflict: " + occupied, "may have happened", true},
		{trashA, "409 Conflict: " + again, "back in the trash", true},
		{"bogus", "400 Bad Request: 'trash_id' must be a trash id", "back in the trash", true},
		{"20261129T999999Z", "404 Not Found: no trash batch 20261129T999999Z", "may have happened", false},
		{"20261129T150210Z", "400 Bad Request: " + rollback + " — the batch is back in the trash (config trash ls lists it)", "may have happened", true},
		{"20261129T160000Z", "503 Service Unavailable: " + unavailable + " — nothing changed: the batch is still in the trash (config trash ls lists it) and nothing was restored", "may have happened", true},
		{"20261129T170000Z", "503 Service Unavailable: " + undoneUnavailable + " — nothing changed: the batch is still in the trash", "may have happened", true},
	} {
		args := []string{"config", "trash", "restore", tc.id}
		if tc.confirm {
			args = append(args, "--confirm")
		}
		out, err := runPolicyCLI(t, r.ts.dir, args...)
		if err == nil || cliExitCode(err) == 0 {
			t.Errorf("%q: exit 0, want a refusal\n%s", args, out)
			continue
		}
		msg := err.Error()
		if !strings.Contains(msg, tc.want) || !strings.HasPrefix(msg, "config trash restore "+tc.id+": ") || strings.Contains(msg, `"error"`) ||
			(tc.notWant != "" && strings.Contains(msg, tc.notWant)) {
			t.Errorf("%q: error %q, want it to carry %q", args, msg, tc.want)
		}
	}
	if got := r.applies(); len(got) != 3 {
		t.Errorf("applies = %q, want exactly the three whose dry run passed", got)
	}
}

// TestConfirmedTrashRestoreFailureSaysWhereToLook (D-283): a restore that
// failed on a 5xx may have happened, so it is sent once and the error says
// to check the trash and the path before running it again.
func TestConfirmedTrashRestoreFailureSaysWhereToLook(t *testing.T) {
	r := newTrashRig(t, map[string]trashAnswer{
		trashA: {path: "old.yaml", kind: "file", restored: []string{"old.yaml"}, applyStatus: http.StatusInternalServerError,
			applyBody: "old.yaml was restored, but its batch " + trashA + " could not be closed (disk full); the trash still lists it"},
	})
	_, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA, "--confirm")
	if err == nil || !strings.Contains(err.Error(), "500 Internal Server Error: old.yaml was restored, but its batch") ||
		!strings.Contains(err.Error(), "check hactl config trash ls and old.yaml before running it again") {
		t.Errorf("a 500 on the restore: %v", err)
	}
	if n := len(r.applies()); n != 1 {
		t.Errorf("the restore was sent %d times, want once: %q", n, r.got())
	}
}

// TestConfigTrashRestoreRefusedByItsPlan (D-282, D-268): the plan is create
// file:<p> for the path, every restored path and every recreated directory,
// so a deny on one file inside the batch refuses it; a restore into hactl/ is
// refused by the built-in deny even under an explicit allow. A refused plan
// never reaches the apply.
func TestConfigTrashRestoreRefusedByItsPlan(t *testing.T) {
	r := newTrashRig(t, map[string]trashAnswer{
		trashA:             {path: "appdaemon", kind: "dir", restored: []string{"appdaemon/apps/a.py", "appdaemon/secrets.yaml"}, bytes: 9},
		"20261129T150210Z": {path: "packages/old/x.yaml", kind: "file", restored: []string{"packages/old/x.yaml"}, recreated: []string{"packages/old"}, bytes: 1},
		"20261129T160000Z": {path: "hactl/notes.yaml", kind: "file", restored: []string{"hactl/notes.yaml"}, bytes: 1},
	})
	writePolicyFile(t, r.ts.dir, agentPolicy("    deny:\n      \"file:appdaemon/secrets.yaml\": [create]\n      \"file:packages/old\": [create]\n"))

	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA)
	assertRefused(t, "dir preview", out, err, `create file:appdaemon/secrets.yaml — deny "file:appdaemon/secrets.yaml" [create] (line 6)`)
	if !strings.Contains(out, "checked: 3 resources, 1 denied") {
		t.Errorf("the plan is not the dir + its two files:\n%s", out)
	}
	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA, "--confirm")
	assertRefused(t, "dir --confirm", out, err, `create file:appdaemon/secrets.yaml — deny "file:appdaemon/secrets.yaml" [create] (line 6)`)

	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", "20261129T150210Z", "--confirm")
	assertRefused(t, "recreated dir --confirm", out, err, `create file:packages/old — deny "file:packages/old" [create] (line 7)`)

	writePolicyFile(t, r.ts.dir, agentPolicy("    allow:\n      \"file:hactl/**\": [create]\n"))
	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", "20261129T160000Z", "--confirm")
	assertRefused(t, "hactl/ under an allow", out, err,
		`create file:hactl/notes.yaml — built-in: deny "file:hactl/**" [control edit create delete] (hactl's own folder)`)

	if a := r.applies(); len(a) != 0 {
		t.Errorf("a refused plan reached the apply: %q", a)
	}

	writePolicyFile(t, r.ts.dir, policyAllowEverything)
	if out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA, "--confirm"); err != nil {
		t.Fatalf("allowed: %v\n%s", err, out)
	}
	if n := len(r.applies()); n != 1 {
		t.Errorf("applies = %d, want 1", n)
	}
}

// TestConfigTrashLsRefusedByAReadDeny (D-281): the listing is read file:*
// kind-wide, so a read deny on any file refuses it before it is sent.
func TestConfigTrashLsRefusedByAReadDeny(t *testing.T) {
	r := newTrashRig(t, map[string]trashAnswer{trashA: {path: "x.yaml", kind: "file", restored: []string{"x.yaml"}}})
	writePolicyFile(t, r.ts.dir, agentPolicy("    allow:\n      \"*\": [read]\n    deny:\n      \"file:secrets.yaml\": [read]\n"))
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "ls")
	if err == nil || !strings.Contains(out+err.Error(), `deny "file:secrets.yaml" [read]`) {
		t.Errorf("a read deny on a file did not refuse the listing: %v\n%s", err, out)
	}
	if got := r.got(); len(got) != 0 {
		t.Errorf("a refused listing was sent: %q", got)
	}
}

func init() {
	confirmedCoverageCases = append(confirmedCoverageCases, confirmedCoverageCase{
		name: "config trash restore",
		start: func(t *testing.T) (string, []string) {
			t.Helper()
			r := newTrashRig(t, map[string]trashAnswer{trashA: {path: "appdaemon", kind: "dir", restored: []string{"appdaemon/a.py", "appdaemon/b/c.py"}, bytes: 2}})
			return r.ts.dir, []string{"config", "trash", "restore", trashA, "--confirm"}
		},
	})
}

// TestConfigTrashRestoreTakesTheTopItsPreviewNames — the preview's `more:`
// line, its --help and the manual all say `--top 0` lists every path, so the
// command must take the flag (#285 review: it read topRows and declared no
// --top, so the advice it printed was refused as an unknown flag).
func TestConfigTrashRestoreTakesTheTopItsPreviewNames(t *testing.T) {
	r := newTrashRig(t, map[string]trashAnswer{
		trashA: {path: "appdaemon", kind: "dir", restored: appdaemonFiles(23), bytes: 4096},
	})
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA, "--top", "0")
	if err != nil {
		t.Fatalf("config trash restore --top 0: %v\n%s", err, out)
	}
	if !strings.Contains(out, "appdaemon/apps/app22.py") || strings.Contains(out, "more:") {
		t.Errorf("--top 0 did not list every path:\n%s", out)
	}
}
