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

// emptyRig is a fake companion for `config trash empty`: items carry an age,
// the dry run and the deletion select every item at least the threshold old,
// and the deletion takes them out of the listing. Every request is recorded as
// "POST trash/empty <older_than_seconds> dry_run=<bool>" or "GET config/trash".
type emptyRig struct {
	ts    *cmdTestServer
	items []emptyItem
	// status and body, when set, refuse every request to the route;
	// applyStatus and applyBody the deletion only.
	status      int
	body        string
	applyStatus int
	applyBody   string
	// extra, when set, is an item the deletion answers beyond its selection.
	extra *emptyItem
	// stays keeps deleted batches listed (a read-back mismatch).
	stays bool

	mu       sync.Mutex
	gone     map[string]bool
	requests []string
	bodies   []string
}

type emptyItem struct {
	id      string
	record  bool
	path    string
	problem string
	age     int64
	files   int
	bytes   int64
}

func newEmptyRig(t *testing.T, items ...emptyItem) *emptyRig {
	t.Helper()
	r := &emptyRig{items: items, gone: map[string]bool{}}
	r.ts = startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/v1/config/trash/empty": r.empty,
		"/v1/config/trash":       r.list,
	})
	pointAtCompanion(t, r.ts)
	return r
}

func (r *emptyRig) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

func (r *emptyRig) deletions() []string {
	var out []string
	for _, s := range r.got() {
		if strings.HasPrefix(s, "POST ") && strings.HasSuffix(s, "dry_run=false") {
			out = append(out, s)
		}
	}
	return out
}

func (it emptyItem) key() string {
	if it.record {
		return "record " + it.id
	}
	return "batch " + it.id
}

func (it emptyItem) row() map[string]any {
	if it.record {
		return map[string]any{"trash_id": it.id, "record": ".hactl_backups/trash/" + it.id + ".restored.json", "age_seconds": it.age, "bytes": it.bytes}
	}
	row := map[string]any{"trash_id": it.id, "trash": ".hactl_backups/trash/" + it.id, "age_seconds": it.age, "files": it.files, "bytes": it.bytes}
	if it.problem != "" {
		row["problem"] = it.problem
	} else {
		row["path"], row["moved_at"] = it.path, "2026-10-28T09:00:00+00:00"
	}
	return row
}

func (r *emptyRig) empty(w http.ResponseWriter, req *http.Request) {
	raw := make([]byte, 512)
	n, _ := req.Body.Read(raw)
	var body struct {
		Older  int64 `json:"older_than_seconds"`
		DryRun *bool `json:"dry_run"`
	}
	_ = json.Unmarshal(raw[:n], &body)
	dry := body.DryRun == nil || *body.DryRun
	r.mu.Lock()
	r.requests = append(r.requests, fmt.Sprintf("POST trash/empty %d dry_run=%v", body.Older, dry))
	r.bodies = append(r.bodies, string(raw[:n]))
	r.mu.Unlock()
	switch {
	case r.status != 0:
		companionRefusal(w, r.status, r.body)
		return
	case !dry && r.applyStatus != 0:
		companionRefusal(w, r.applyStatus, r.applyBody)
		return
	}
	batches, records := []map[string]any{}, []map[string]any{}
	kept, files, bytes := 0, 0, int64(0)
	selected := slices.Clone(r.items)
	if !dry && r.extra != nil {
		selected = append(selected, *r.extra)
	}
	r.mu.Lock()
	for _, it := range selected {
		if r.gone[it.key()] {
			continue
		}
		if it.age < body.Older {
			kept++
			continue
		}
		if it.record {
			records = append(records, it.row())
			files++
		} else {
			batches = append(batches, it.row())
			files += it.files + 1
		}
		bytes += it.bytes
		if !dry {
			r.gone[it.key()] = true
		}
	}
	r.mu.Unlock()
	status := "dry_run"
	if !dry {
		status = "emptied"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": status, "older_than_seconds": body.Older, "batches": batches, "records": records,
		"kept": kept, "files": files, "bytes": bytes,
	})
}

func (r *emptyRig) list(w http.ResponseWriter, _ *http.Request) {
	r.mu.Lock()
	r.requests = append(r.requests, "GET config/trash")
	rows := []map[string]any{}
	for _, it := range r.items {
		if it.record || (r.gone[it.key()] && !r.stays) {
			continue
		}
		rows = append(rows, map[string]any{"trash_id": it.id, "trash": ".hactl_backups/trash/" + it.id, "path": it.path})
	}
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"batches": rows})
}

const day = 86400

func emptyRigItems() []emptyItem {
	return []emptyItem{
		{id: "20261028T090000Z", path: "packages/old_sensor.yaml", age: 33 * day, files: 1, bytes: 1204},
		{id: "20261029T101500Z", path: "appdaemon", age: 31*day + 5, files: 57, bytes: 1234567},
		{id: "20261027T080000Z", record: true, age: 33 * day, bytes: 212},
		{id: "20261126T080000Z", path: "notebooks", age: 4 * day, files: 2, bytes: 30},
		{id: "20261125T080000Z", problem: "its manifest cannot be read; restore it by hand", age: 2 * 3600, files: 1, bytes: 3},
	}
}

// TestConfigTrashEmptyPreview (D-323): the dry run lists every batch and
// record at least --older old with its age and size, the totals and what
// stays, deletes nothing, and --json is the companion's rows.
func TestConfigTrashEmptyPreview(t *testing.T) {
	r := newEmptyRig(t, emptyRigItems()...)
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "30d")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"dry-run: would empty the trash of what is at least 30d old\n",
		"  older:              30d\n",
		"  older_than_seconds: 2592000\n",
		"  batches:            2\n" +
			"    20261028T090000Z  packages/old_sensor.yaml  33d  1 file    1204 bytes\n" +
			"    20261029T101500Z  appdaemon                 31d  57 files  1234567 bytes\n",
		"  records:            1\n    20261027T080000Z  .hactl_backups/trash/20261027T080000Z.restored.json  33d  212 bytes\n",
		"  files:              61\n",
		"  bytes:              1235983\n",
		"  kept:               2 (younger than 30d)\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	if lastLine(out) != "use --confirm to delete them for good" {
		t.Errorf("hint: %q", lastLine(out))
	}

	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "1h", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	m := decodeObject(t, out)
	wantField(t, "json", m, "dry_run", true)
	d, _ := m["details"].(map[string]any)
	requireKeys(t, "details", d, "older", "older_than_seconds", "batches", "records", "files", "bytes", "kept")
	batches, _ := d["batches"].([]any)
	if d["older"] != "1h" || d["older_than_seconds"] != float64(3600) || d["kept"] != float64(0) || len(batches) != 4 {
		t.Errorf("details = %v", d)
	}
	damaged, _ := batches[3].(map[string]any)
	if damaged["problem"] != "its manifest cannot be read; restore it by hand" || damaged["path"] != nil {
		t.Errorf("the damaged row = %v", damaged)
	}
	if got := r.deletions(); len(got) != 0 {
		t.Errorf("a preview deleted: %q", got)
	}

	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "400d")
	if err != nil || strings.TrimSpace(out) != "nothing in the trash is at least 400d old" {
		t.Errorf("nothing old enough: %v\n%q", err, out)
	}
}

// TestConfigTrashEmptyConfirmReadsBack (D-323, H-12): the confirmed run sends
// the dry run, then the deletion once with the threshold raised past the
// seconds since, and reads the trash back. Nothing old enough sends nothing.
func TestConfigTrashEmptyConfirmReadsBack(t *testing.T) {
	r := newEmptyRig(t, emptyRigItems()...)
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "30d", "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := "deleted 2 batches and 1 record from the trash (61 files, 1235983 bytes)\n" +
		"  20261028T090000Z  packages/old_sensor.yaml\n" +
		"  20261029T101500Z  appdaemon\n" +
		"  20261027T080000Z  .hactl_backups/trash/20261027T080000Z.restored.json\n" +
		"kept: 2\n" +
		"in the trash: 2 batches\n"
	if out != want {
		t.Errorf("result\n got: %q\nwant: %q", out, want)
	}
	got := r.got()
	if len(got) != 3 || got[0] != "POST trash/empty 2592000 dry_run=true" || got[2] != "GET config/trash" ||
		!strings.HasSuffix(got[1], "dry_run=false") {
		t.Fatalf("requests = %q", got)
	}
	var sent int64
	if _, serr := fmt.Sscanf(got[1], "POST trash/empty %d", &sent); serr != nil || sent < 2592000+trashEmptyRaise || sent > 2592000+trashEmptyRaise+2 {
		t.Errorf("the deletion's threshold %d is not the dry run's raised by the seconds since plus %d", sent, trashEmptyRaise)
	}
	if !strings.Contains(r.bodies[1], `"dry_run":false`) || !strings.Contains(r.bodies[0], `"dry_run":true`) {
		t.Errorf("bodies = %q", r.bodies)
	}

	r = newEmptyRig(t, emptyRigItems()...)
	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "0", "--confirm", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	m := decodeObject(t, out)
	wantField(t, "json", m, "ok", true)
	d, _ := m["details"].(map[string]any)
	requireKeys(t, "details", d, "older_than_seconds", "batches", "records", "files", "bytes", "kept", "in_trash")
	// --older 0 is everything; the raise of a few seconds keeps nothing here,
	// since every item is hours old.
	if d["in_trash"] != float64(0) || d["kept"] != float64(0) {
		t.Errorf("details = %v", d)
	}

	// A batch moved a second ago is listed by --older 0 and kept by the
	// raised threshold: said, not passed over, and not a warning.
	r = newEmptyRig(t, append(emptyRigItems(), emptyItem{id: "20261130T101500Z", path: "fresh.yaml", age: 1, files: 1, bytes: 5})...)
	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "0", "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "deleted 4 batches and 1 record") || !strings.Contains(out, "kept: 1\n") ||
		!strings.Contains(out, "not deleted: 1 item the dry run listed, younger than the ") || strings.Contains(out, "warning") {
		t.Errorf("a batch younger than the raise:\n%s", out)
	}

	r = newEmptyRig(t, emptyRigItems()...)
	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "400d", "--confirm")
	if err != nil || strings.TrimSpace(out) != "nothing in the trash is at least 400d old" {
		t.Errorf("nothing old enough: %v\n%q", err, out)
	}
	if got := r.deletions(); len(got) != 0 {
		t.Errorf("nothing old enough still sent a deletion: %q", got)
	}
}

// TestConfigTrashEmptyOutsideThePlanWarns (D-323's backstop, H-12): a batch
// the deletion names that its dry run did not, and a deleted batch still
// listed, are each a warning and exit 1.
func TestConfigTrashEmptyOutsideThePlanWarns(t *testing.T) {
	r := newEmptyRig(t, emptyRigItems()...)
	r.extra = &emptyItem{id: "20261130T000000Z", path: "late.yaml", age: 40 * day, files: 1, bytes: 1}
	r.stays = true
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "30d", "--confirm")
	if err == nil || cliExitCode(err) == 0 {
		t.Fatalf("exit 0, want 1:\n%s", out)
	}
	for _, want := range []string{
		"warning: the deletion took batch 20261130T000000Z, which its dry run, the plan the policy checked, did not list",
		"warning: the trash still lists 20261028T090000Z, 20261029T101500Z after the deletion",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}
}

// TestConfigTrashEmptyRefusesABadOlder (D-323): --older is required, and a
// negative or unreadable value is refused before anything is sent; 0 and
// whole seconds rounded up are what goes on the wire.
func TestConfigTrashEmptyRefusesABadOlder(t *testing.T) {
	r := newEmptyRig(t, emptyRigItems()...)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "--older is required"},
		{[]string{"--older", "-1h"}, `--older "-1h" is negative`},
		{[]string{"--older", "soon"}, `--older "soon": invalid duration: soon`},
		{[]string{"--older", "30days"}, `invalid duration`},
		{[]string{"--older", ""}, `invalid duration`},
	} {
		args := append([]string{"config", "trash", "empty"}, tc.args...)
		for _, confirm := range []bool{false, true} {
			a := slices.Clone(args)
			if confirm {
				a = append(a, "--confirm")
			}
			out, err := runPolicyCLI(t, r.ts.dir, a...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%q: %v, want %q\n%s", a, err, tc.want, out)
			}
		}
	}
	if got := r.got(); len(got) != 0 {
		t.Errorf("a bad --older reached the companion: %q", got)
	}
	for in, want := range map[string]int64{"0": 0, "90s": 90, "1.5s": 2, "90m": 5400, "30d": 2592000} {
		got, err := parseTrashOlder(in)
		if err != nil || got != want {
			t.Errorf("parseTrashOlder(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
}

// TestConfigTrashEmptyPassesTheCompanionsRefusalThrough (D-323): the
// companion's refusal reaches the caller verbatim; a confirmed 500 keeps its
// text (where it stopped) and says to check the trash, and is sent once.
func TestConfigTrashEmptyPassesTheCompanionsRefusalThrough(t *testing.T) {
	const mount = "x is another filesystem mounted inside the trash; nothing is removed"
	r := newEmptyRig(t, emptyRigItems()...)
	r.status, r.body = http.StatusConflict, mount
	_, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "0", "--confirm")
	if err == nil || err.Error() != "config trash empty: POST /v1/config/trash/empty: 409 Conflict: "+mount {
		t.Errorf("a refusal: %v", err)
	}

	const stopped = "Emptying the trash stopped at 20261029T101500Z (EACCES: Permission denied); emptied before it: 20261028T090000Z. 20261029T101500Z may be partly removed; the trash lists what is left"
	r = newEmptyRig(t, emptyRigItems()...)
	r.applyStatus, r.applyBody = http.StatusInternalServerError, stopped
	_, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "30d", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "500 Internal Server Error: "+stopped+
		" — part of it may have happened: check hactl config trash ls before running it again") {
		t.Errorf("a 500 on the deletion: %v", err)
	}
	if n := len(r.deletions()); n != 1 {
		t.Errorf("the deletion was sent %d times, want once: %q", n, r.got())
	}
}

// TestConfigTrashEmptyOldCompanion (D-322): a companion without the route
// answers aiohttp's own 404; that, and only that, names the update.
func TestConfigTrashEmptyOldCompanion(t *testing.T) {
	r := newEmptyRig(t)
	r.status, r.body = http.StatusNotFound, "404: Not Found"
	_, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "30d")
	const want = "this companion does not serve POST /v1/config/trash/empty: it needs hactl-companion v2026.11.5 or later; update the add-on"
	if err == nil || err.Error() != want {
		t.Errorf("error %v, want %q", err, want)
	}
	r.body = "no such thing"
	if _, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "30d"); err == nil || strings.Contains(err.Error(), "v2026.11.5") {
		t.Errorf("a route's own 404 named the update: %v", err)
	}
}

// TestConfigTrashEmptyRefusedByItsPlan (D-324, D-268): the plan is delete on
// every batch, its manifest and original path, and every record the dry run
// lists, so a deny on one of them refuses the run before the deletion; a
// profile that keeps the trash refuses it too.
func TestConfigTrashEmptyRefusedByItsPlan(t *testing.T) {
	r := newEmptyRig(t, emptyRigItems()...)
	writePolicyFile(t, r.ts.dir, agentPolicy("    deny:\n      \"file:appdaemon\": [delete]\n"))
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "30d")
	assertRefused(t, "preview", out, err, `delete file:appdaemon — deny "file:appdaemon" [delete] (line 6)`)
	if !strings.Contains(out, "checked: 8 resources, 1 denied") {
		t.Errorf("the plan is not 2 × (batch, manifest, path) + 1 record + the read:\n%s", out)
	}
	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "30d", "--confirm")
	assertRefused(t, "--confirm", out, err, `delete file:appdaemon — deny "file:appdaemon" [delete] (line 6)`)

	writePolicyFile(t, r.ts.dir, agentPolicy("    deny:\n      \"file:.hactl_backups/**\": [delete]\n"))
	out, err = runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "0", "--confirm")
	if cliExitCode(err) != 1 || !strings.Contains(out, `deny "file:.hactl_backups/**" [delete]`) {
		t.Errorf("a profile that keeps the trash: %v\n%s", err, out)
	}
	if got := r.deletions(); len(got) != 0 {
		t.Errorf("a refused plan reached the deletion: %q", got)
	}

	writePolicyFile(t, r.ts.dir, policyAllowEverything)
	if out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "empty", "--older", "30d", "--confirm"); err != nil {
		t.Fatalf("allowed: %v\n%s", err, out)
	}
	if n := len(r.deletions()); n != 1 {
		t.Errorf("deletions = %d, want 1", n)
	}
}

// TestTrashAge: an age in its largest whole unit.
func TestTrashAge(t *testing.T) {
	for in, want := range map[int64]string{0: "0s", 59: "59s", 60: "1m", 3599: "59m", 3600: "1h", 86399: "23h", 86400: "1d", 33 * day: "33d"} {
		if got := trashAge(in); got != want {
			t.Errorf("trashAge(%d) = %q, want %q", in, got, want)
		}
	}
}

func init() {
	confirmedCoverageCases = append(confirmedCoverageCases, confirmedCoverageCase{
		name: "config trash empty",
		start: func(t *testing.T) (string, []string) {
			t.Helper()
			r := newEmptyRig(t, emptyRigItems()...)
			return r.ts.dir, []string{"config", "trash", "empty", "--older", "30d", "--confirm"}
		},
	})
}
