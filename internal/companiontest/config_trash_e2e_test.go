//go:build companion

package companiontest

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
)

// #201 PR 2 end to end: `hactl config trash ls` and `config trash restore`
// against a real companion and a real Home Assistant sharing one /config
// volume. What a restore did is read out of the volume itself (docker exec
// into the HA container), never back through hactl (H-12): every file's
// sha256 at the original path, the batch directory gone, the record there.

type tr201Batch struct {
	TrashID  string  `json:"trash_id"`
	Trash    string  `json:"trash"`
	Path     string  `json:"path"`
	Kind     string  `json:"kind"`
	Files    int     `json:"files"`
	Occupied *bool   `json:"occupied"`
	Problem  *string `json:"problem"`
}

type tr201Result struct {
	OK      bool `json:"ok"`
	DryRun  bool `json:"dry_run"`
	Details struct {
		TrashID   string         `json:"trash_id"`
		Trash     string         `json:"trash"`
		Path      string         `json:"path"`
		Kind      string         `json:"kind"`
		Files     int            `json:"files"`
		Restored  []string       `json:"restored"`
		Recreated []string       `json:"recreated"`
		Loaded    bool           `json:"loaded"`
		Validated bool           `json:"validated"`
		Record    string         `json:"record"`
		InPlace   map[string]int `json:"in_place"`
	} `json:"details"`
	Warnings []string `json:"warnings"`
}

func tr201Run(t *testing.T, args ...string) tr201Result {
	t.Helper()
	stdout, stderr, err := runHactlE2EStreams(t, args...)
	if err != nil {
		t.Fatalf("hactl %q: %v\n%s%s", args, err, stdout, stderr)
	}
	var r tr201Result
	if err := json.Unmarshal([]byte(stdout), &r); err != nil {
		t.Fatalf("hactl %q: not one JSON document: %v\n%s", args, err, stdout)
	}
	return r
}

// tr201Ls is `config trash ls --json`, keyed by trash id.
func tr201Ls(t *testing.T) map[string]tr201Batch {
	t.Helper()
	stdout, stderr, err := runHactlE2EStreams(t, "config", "trash", "ls", "--json")
	if err != nil {
		t.Fatalf("config trash ls: %v\n%s%s", err, stdout, stderr)
	}
	var rows []tr201Batch
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
		t.Fatalf("config trash ls --json is not an array: %v\n%s", err, stdout)
	}
	out := map[string]tr201Batch{}
	for _, r := range rows {
		out[r.TrashID] = r
	}
	return out
}

// tr201Remove moves path into the trash with config rm and returns its
// trash id and batch directory.
func tr201Remove(t *testing.T, path string) (string, string) {
	t.Helper()
	stdout, stderr, err := runHactlE2EStreams(t, "config", "rm", path, "--confirm", "--json")
	if err != nil {
		t.Fatalf("config rm %s: %v\n%s%s", path, err, stdout, stderr)
	}
	var r struct {
		Details struct {
			TrashID string `json:"trash_id"`
			Trash   string `json:"trash"`
		} `json:"details"`
	}
	if err := json.Unmarshal([]byte(stdout), &r); err != nil || r.Details.TrashID == "" {
		t.Fatalf("config rm %s: no trash id (%v)\n%s", path, err, stdout)
	}
	return r.Details.TrashID, r.Details.Trash
}

// tr201Exists reports, per config-relative path, whether anything (a dangling
// symlink included) is there.
func tr201Exists(t *testing.T, paths ...string) map[string]bool {
	t.Helper()
	raw, _ := json.Marshal(paths)
	var out map[string]bool
	_ = json.Unmarshal([]byte(cr201Py(t, `
import json, os, sys
print(json.dumps({p: os.path.lexists(os.path.join("/config", p)) for p in json.load(sys.stdin)}))
`, string(raw))), &out)
	return out
}

// TestE2EConfigTrashRoundTripFileAndDir (D-280, companion C-20): an orphan
// directory and an orphan file go into the trash with config rm, show in
// config trash ls, and come back with config trash restore: every byte at the
// original path, the batch directory gone, the record written, the batch no
// longer listed. A file whose parents are gone gets them recreated. The dry
// run changes nothing.
func TestE2EConfigTrashRoundTripFileAndDir(t *testing.T) {
	files := map[string]string{
		"cr201t_orphan/notes.txt":     "orphan notes\n",
		"cr201t_orphan/sub/data.yaml": "a: 1\n",
		"cr201t_orphan/.hidden":       "dot\n",
		"cr201t_orphan.yaml":          "old: true\n",
		"cr201t_deep/a/b.yaml":        "deep: true\n",
	}
	cr201Seed(t, files, "cr201t_orphan", "cr201t_orphan.yaml", "cr201t_deep")
	before := cr201Hashes(t, "/config", "cr201t_orphan", "cr201t_orphan.yaml", "cr201t_deep")
	if len(before) != len(files) {
		t.Fatalf("fixture: seeded %d files, the volume holds %d: %v", len(files), len(before), before)
	}
	wantDir := []string{"cr201t_orphan/.hidden", "cr201t_orphan/notes.txt", "cr201t_orphan/sub/data.yaml"}
	for _, tc := range []tr201Case{
		{path: "cr201t_orphan", kind: "dir", restored: wantDir},
		{path: "cr201t_orphan.yaml", kind: "file", restored: []string{"cr201t_orphan.yaml"}},
		{path: "cr201t_deep/a/b.yaml", kind: "file", restored: []string{"cr201t_deep/a/b.yaml"}, recreated: []string{"cr201t_deep", "cr201t_deep/a"}, dropAfter: "cr201t_deep"},
	} {
		t.Run(tc.path, func(t *testing.T) { tr201RoundTrip(t, tc, before) })
	}
}

// tr201Case is one path the round trip removes and restores.
type tr201Case struct {
	path, kind string
	restored   []string
	recreated  []string
	dropAfter  string // removed from the volume after config rm, so the restore recreates it
}

// tr201RoundTrip removes tc.path with config rm, finds it in config trash ls,
// previews and confirms its restore, and checks the volume: every byte back,
// the batch directory and manifest gone, the record there, the batch unlisted.
func tr201RoundTrip(t *testing.T, tc tr201Case, before map[string]string) {
	t.Helper()
	id, trash := tr201Remove(t, tc.path)
	if tc.dropAfter != "" {
		cr201Py(t, `import shutil, sys; shutil.rmtree("/config/" + sys.stdin.read())`, tc.dropAfter)
	}
	row, ok := tr201Ls(t)[id]
	if !ok || row.Path != tc.path || row.Kind != tc.kind || row.Files != len(tc.restored) ||
		row.Trash != trash || row.Occupied == nil || *row.Occupied || row.Problem != nil {
		t.Fatalf("config trash ls row for %s = %+v (listed %v)", id, row, ok)
	}

	dry := tr201Run(t, "config", "trash", "restore", id, "--json")
	if !dry.DryRun || dry.Details.Path != tc.path || dry.Details.Kind != tc.kind ||
		!slices.Equal(dry.Details.Restored, tc.restored) || !slices.Equal(dry.Details.Recreated, nonNil(tc.recreated)) || dry.Details.Loaded {
		t.Errorf("dry run = %+v", dry)
	}
	if got := tr201Exists(t, tc.path); got[tc.path] {
		t.Fatalf("the dry run restored %s", tc.path)
	}

	r := tr201Run(t, "config", "trash", "restore", id, "--confirm", "--json")
	tr201CheckResult(t, tc, id, trash, r)
	d := r.Details
	got := cr201Hashes(t, "/config", tc.path)
	for _, p := range tc.restored {
		if got[p] != before[p] {
			t.Errorf("%s: sha256 before %s, restored %s", p, before[p], got[p])
		}
	}
	if len(got) != len(tc.restored) {
		t.Errorf("the original path holds %v; want exactly %v", got, tc.restored)
	}
	if ex := tr201Exists(t, trash, d.Record, trash+".manifest.json"); ex[trash] || !ex[d.Record] || ex[trash+".manifest.json"] {
		t.Errorf("after the restore: batch dir %v, record %v, manifest %v; want gone, there, gone", ex[trash], ex[d.Record], ex[trash+".manifest.json"])
	}
	if _, listed := tr201Ls(t)[id]; listed {
		t.Errorf("config trash ls still lists %s", id)
	}
}

// tr201CheckResult checks what the confirmed restore answered.
func tr201CheckResult(t *testing.T, tc tr201Case, id, trash string, r tr201Result) {
	t.Helper()
	d := r.Details
	if !r.OK || r.DryRun || d.TrashID != id || d.Path != tc.path || d.Kind != tc.kind ||
		!slices.Equal(d.Restored, tc.restored) || !slices.Equal(d.Recreated, nonNil(tc.recreated)) ||
		d.Loaded || d.Validated || len(r.Warnings) != 0 || d.InPlace["files"] != len(tc.restored) ||
		d.Record != trash+".restored.json" {
		t.Errorf("result = %+v", r)
	}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// TestE2EConfigTrashRestoreRefusalsChangeNothing (C-20): a restore never
// overwrites — something at the original path again is refused (409) and
// both it and the batch stay as they are — and a restore is not repeatable:
// the second one is a 409 naming the record. Each refusal is the companion's
// own words with a non-zero exit, under --confirm as in the preview.
func TestE2EConfigTrashRestoreRefusalsChangeNothing(t *testing.T) {
	cr201Seed(t, map[string]string{"cr201t_occ.yaml": "first: true\n", "cr201t_twice.yaml": "twice: true\n"},
		"cr201t_occ.yaml", "cr201t_twice.yaml")
	occID, occTrash := tr201Remove(t, "cr201t_occ.yaml")
	inBatch := cr201Hashes(t, "/config/"+occTrash, "cr201t_occ.yaml")
	cr201Py(t, `open("/config/cr201t_occ.yaml", "w").write("second: true\n")`, "")
	occupant := cr201Hashes(t, "/config", "cr201t_occ.yaml")
	if row := tr201Ls(t)[occID]; row.Occupied == nil || !*row.Occupied {
		t.Errorf("config trash ls does not say %s is occupied: %+v", occID, row)
	}

	twiceID, _ := tr201Remove(t, "cr201t_twice.yaml")
	if r := tr201Run(t, "config", "trash", "restore", twiceID, "--confirm", "--json"); !r.OK {
		t.Fatalf("the first restore failed: %+v", r)
	}
	restored := cr201Hashes(t, "/config", "cr201t_twice.yaml")

	for _, tc := range []struct{ id, want string }{
		{occID, "cr201t_occ.yaml exists again"},
		{twiceID, twiceID + " was restored already"},
	} {
		for _, confirm := range []bool{false, true} {
			args := []string{"config", "trash", "restore", tc.id}
			if confirm {
				args = append(args, "--confirm")
			}
			stdout, stderr, err := runHactlE2EStreams(t, args...)
			if err == nil {
				t.Errorf("%q: exit 0\n%s", args, stdout)
				continue
			}
			if !strings.Contains(stderr, "config trash restore "+tc.id+": POST /v1/config/trash/restore: 409 Conflict: ") ||
				!strings.Contains(stderr, tc.want) || strings.Contains(stderr, `"error"`) || strings.Contains(stderr, "may have happened") {
				t.Errorf("%q: stderr does not carry the companion's 409 naming %q:\n%s", args, tc.want, stderr)
			}
		}
	}
	if got := cr201Hashes(t, "/config", "cr201t_occ.yaml"); !maps.Equal(got, occupant) {
		t.Errorf("a refused restore touched the occupant: %v → %v", occupant, got)
	}
	if got := cr201Hashes(t, "/config/"+occTrash, "cr201t_occ.yaml"); !maps.Equal(got, inBatch) {
		t.Errorf("a refused restore touched the batch: %v → %v", inBatch, got)
	}
	if _, listed := tr201Ls(t)[occID]; !listed {
		t.Errorf("a refused restore closed %s", occID)
	}
	if got := cr201Hashes(t, "/config", "cr201t_twice.yaml"); !maps.Equal(got, restored) {
		t.Errorf("the second restore touched the restored file: %v → %v", restored, got)
	}
}

// TestE2EConfigTrashRestoreBreakingIncludeDirMemberStaysInTheTrash (companion
// D-8): a member removed while nothing loaded it is checked with check_config
// on its restore once Home Assistant would load it — here an input_number
// part whose initial value is outside the range the remaining parts set. The
// restore adds an error, so the companion takes it back into the trash and
// says so (400), and hactl adds that the batch is back. The path is absent,
// the batch still listed, its bytes as they were.
func TestE2EConfigTrashRestoreBreakingIncludeDirMemberStaysInTheTrash(t *testing.T) {
	ctx := t.Context()
	raw, err := testClient.ReadConfigFileRaw(ctx, "configuration.yaml")
	if err != nil {
		t.Fatal(err)
	}
	original := raw.Content
	if strings.Contains("\n"+original, "\nhomeassistant:") {
		t.Skip("the rig config already has a homeassistant: block; this fixture adds one")
	}
	cr201Seed(t, map[string]string{
		"cr201t_num/min.yaml":     "0\n",
		"cr201t_num/max.yaml":     "10\n",
		"cr201t_num/name.yaml":    "CR201T\n",
		"cr201t_num/initial.yaml": "50\n",
	}, "cr201t_pkgs", "cr201t_num")

	// Removed while nothing loads it: no check_config, not validated.
	id, trash := tr201Remove(t, "cr201t_num/initial.yaml")
	inBatch := cr201Hashes(t, "/config/"+trash, "cr201t_num/initial.yaml")
	if len(inBatch) != 1 {
		t.Fatalf("the member is not in the trash: %v", inBatch)
	}

	// Now Home Assistant would load it: a package wires the directory.
	cr201Seed(t, map[string]string{
		"cr201t_pkgs/cr201t.yaml": "input_number:\n  cr201t_num: !include_dir_named ../cr201t_num\n",
	}, "cr201t_pkgs")
	wired := strings.TrimRight(original, "\n") + "\nhomeassistant:\n  packages: !include_dir_named cr201t_pkgs\n"
	if err = putConfigFile(ctx, "configuration.yaml", wired); err != nil {
		t.Fatalf("fixture: wiring the package: %v", err)
	}
	t.Cleanup(func() {
		if rerr := putConfigFile(context.Background(), "configuration.yaml", original); rerr != nil {
			t.Errorf("restoring configuration.yaml: %v", rerr)
		}
	})

	dry := tr201Run(t, "config", "trash", "restore", id, "--json")
	if !dry.Details.Loaded {
		t.Fatalf("the companion does not see cr201t_num/initial.yaml as loaded now: %+v", dry)
	}
	stdout, stderr, err := runHactlE2EStreams(t, "config", "trash", "restore", id, "--confirm")
	if err == nil {
		t.Fatalf("restoring an out-of-range initial value was not refused:\n%s", stdout)
	}
	for _, want := range []string{
		"config trash restore " + id + ": POST /v1/config/trash/restore: 400 Bad Request: Config validation failed: restoring cr201t_num/initial.yaml adds:",
		"Moved back into the trash",
		"the batch is back in the trash (config trash ls lists it)",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, "may have happened") || strings.Contains(stderr, `"error"`) {
		t.Errorf("a 400 is a refusal in the companion's words — not an unknown outcome, not its envelope:\n%s", stderr)
	}
	if ex := tr201Exists(t, "cr201t_num/initial.yaml"); ex["cr201t_num/initial.yaml"] {
		t.Error("the breaking member is at its original path after the take-back")
	}
	if got := cr201Hashes(t, "/config/"+trash, "cr201t_num/initial.yaml"); !maps.Equal(got, inBatch) {
		t.Errorf("the batch changed: %v → %v", inBatch, got)
	}
	if row, listed := tr201Ls(t)[id]; !listed || row.Problem != nil {
		t.Errorf("after the take-back config trash ls shows %s as %+v (listed %v)", id, row, listed)
	}
}
