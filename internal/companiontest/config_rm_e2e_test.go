//go:build companion

package companiontest

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// #201 end to end: `hactl config rm` against a real companion and a real Home
// Assistant sharing one /config volume. Everything the assertions read comes
// out of the volume itself (docker exec into the HA container), never back
// through hactl or the companion (H-12): the seeded files' sha256 before the
// move, the trash's files and manifest after it, and the neighbour no move may
// touch.

const cr201Container = "hactl-companion-test-ha"

// cr201Py runs a Python program inside the HA container, the program's stdin
// being stdin, and returns its stdout.
func cr201Py(t *testing.T, program, stdin string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "docker", "exec", "-i", cr201Container, "python3", "-c", program) //nolint:gosec // G204: fixed container, the test's own program
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		var stderr []byte
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			stderr = ee.Stderr
		}
		t.Fatalf("docker exec python3: %v\n%s", err, stderr)
	}
	return string(out)
}

// cr201Seed writes files (config-relative path → content) into /config and
// removes the paths in drop on cleanup — and every trash batch whose manifest
// (or, once restored, whose <trash_id>.restored.json record) names one of
// them, with that manifest or record.
func cr201Seed(t *testing.T, files map[string]string, drop ...string) {
	t.Helper()
	raw, _ := json.Marshal(files)
	cr201Py(t, `
import json, os, sys
for p, c in json.load(sys.stdin).items():
    full = os.path.join("/config", p)
    os.makedirs(os.path.dirname(full), exist_ok=True)
    open(full, "w").write(c)
`, string(raw))
	t.Cleanup(func() {
		raw, _ := json.Marshal(drop)
		cmd := exec.CommandContext(context.Background(), "docker", "exec", "-i", cr201Container, "python3", "-c", `
import glob, json, os, shutil, sys
drop = json.load(sys.stdin)
def rm(full):
    if os.path.isdir(full) and not os.path.islink(full):
        shutil.rmtree(full)
    elif os.path.lexists(full):
        os.remove(full)
for p in drop:
    rm(os.path.join("/config", p))
for suffix in (".manifest.json", ".restored.json"):
    for m in glob.glob("/config/.hactl_backups/trash/*" + suffix):
        path = json.load(open(m)).get("path", "")
        if any(path == p or path.startswith(p + "/") for p in drop):
            rm(m[: -len(suffix)])
            rm(m)
`)
		cmd.Stdin = strings.NewReader(string(raw))
		_ = cmd.Run()
	})
}

// cr201Hashes is the sha256 of every file under each path in /config (a file
// path hashes itself), keyed config-relative; a path that does not exist is
// absent.
func cr201Hashes(t *testing.T, root string, paths ...string) map[string]string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"root": root, "paths": paths})
	out := cr201Py(t, `
import hashlib, json, os, sys
a = json.load(sys.stdin)
out = {}
def h(full, rel):
    out[rel] = hashlib.sha256(open(full, "rb").read()).hexdigest()
for p in a["paths"]:
    full = os.path.join(a["root"], p)
    if os.path.isfile(full):
        h(full, p)
    for d, _, fs in os.walk(full):
        for f in fs:
            h(os.path.join(d, f), os.path.relpath(os.path.join(d, f), a["root"]))
print(json.dumps(out))
`, string(raw))
	var m map[string]string
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("hashes: %v\n%s", err, out)
	}
	return m
}

// cr201TrashBatches is every trash batch's name — what a refused or
// rolled-back move must leave as it was.
func cr201TrashBatches(t *testing.T) []string {
	t.Helper()
	var names []string
	_ = json.Unmarshal([]byte(cr201Py(t, `
import json, os
d = "/config/.hactl_backups/trash"
print(json.dumps(sorted(os.listdir(d)) if os.path.isdir(d) else []))
`, "")), &names)
	return names
}

// cr201Manifest reads a batch's manifest out of the volume: its path and each
// entry's path and sha256.
func cr201Manifest(t *testing.T, manifest string) (string, map[string]string) {
	t.Helper()
	var m struct {
		Path    string `json:"path"`
		Entries []struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
		} `json:"entries"`
	}
	raw := cr201Py(t, `import sys; print(open("/config/" + sys.stdin.read()).read())`, manifest)
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("manifest %s: %v\n%s", manifest, err, raw)
	}
	out := map[string]string{}
	for _, e := range m.Entries {
		out[e.Path] = e.SHA256
	}
	return m.Path, out
}

type cr201Result struct {
	OK      bool `json:"ok"`
	DryRun  bool `json:"dry_run"`
	Details struct {
		Path      string         `json:"path"`
		Kind      string         `json:"kind"`
		Files     int            `json:"files"`
		Moved     []string       `json:"moved"`
		Paths     []string       `json:"paths"`
		Loaded    bool           `json:"loaded"`
		Validated bool           `json:"validated"`
		Trash     string         `json:"trash"`
		Location  string         `json:"location"`
		Manifest  string         `json:"manifest"`
		InTrash   map[string]int `json:"in_trash"`
	} `json:"details"`
	Warnings []string `json:"warnings"`
}

func cr201Run(t *testing.T, args ...string) cr201Result {
	t.Helper()
	stdout, stderr, err := runHactlE2EStreams(t, args...)
	if err != nil {
		t.Fatalf("hactl %q: %v\n%s%s", args, err, stdout, stderr)
	}
	var r cr201Result
	if err := json.Unmarshal([]byte(stdout), &r); err != nil {
		t.Fatalf("hactl %q: not one JSON document: %v\n%s", args, err, stdout)
	}
	return r
}

// TestE2EConfigRmOrphanFileAndDirReachTheTrash (§3, D-265): a directory and a
// file Home Assistant does not load move into the trash on --confirm, and
// only then: the dry run changes nothing, the move takes every file (dot-names
// included) with the bytes it had, the manifest names each file's sha256 as
// the volume holds it, and the neighbour beside it is untouched.
func TestE2EConfigRmOrphanFileAndDirReachTheTrash(t *testing.T) {
	files := map[string]string{
		"cr201_orphan/notes.txt":     "orphan notes\n",
		"cr201_orphan/sub/data.yaml": "a: 1\n",
		"cr201_orphan/.hidden":       "dot\n",
		"cr201_orphan.yaml":          "old: true\n",
		"cr201_keep.yaml":            "keep: true\n",
	}
	cr201Seed(t, files, "cr201_orphan", "cr201_orphan.yaml", "cr201_keep.yaml")
	before := cr201Hashes(t, "/config", "cr201_orphan", "cr201_orphan.yaml", "cr201_keep.yaml")
	if len(before) != len(files) {
		t.Fatalf("fixture: seeded %d files, the volume holds %d: %v", len(files), len(before), before)
	}
	batches := cr201TrashBatches(t)

	dry := cr201Run(t, "config", "rm", "cr201_orphan/", "--json")
	wantDir := []string{"cr201_orphan/.hidden", "cr201_orphan/notes.txt", "cr201_orphan/sub/data.yaml"}
	if !dry.DryRun || dry.Details.Path != "cr201_orphan" || dry.Details.Kind != "dir" || dry.Details.Files != 3 ||
		!slices.Equal(dry.Details.Paths, wantDir) || dry.Details.Loaded {
		t.Errorf("dry run = %+v", dry)
	}
	if got := cr201Hashes(t, "/config", "cr201_orphan", "cr201_orphan.yaml", "cr201_keep.yaml"); !maps.Equal(got, before) {
		t.Fatalf("the dry run changed the volume:\nbefore %v\nafter  %v", before, got)
	}
	if got := cr201TrashBatches(t); !slices.Equal(got, batches) {
		t.Fatalf("the dry run wrote the trash: %v → %v", batches, got)
	}

	for _, tc := range []struct {
		path  string
		kind  string
		moved []string
	}{
		{"cr201_orphan", "dir", wantDir},
		{"cr201_orphan.yaml", "file", []string{"cr201_orphan.yaml"}},
	} {
		cr201AssertMoved(t, tc.path, tc.kind, tc.moved, before)
	}
	if got := cr201Hashes(t, "/config", "cr201_keep.yaml"); got["cr201_keep.yaml"] != before["cr201_keep.yaml"] {
		t.Errorf("the neighbour changed: %v", got)
	}
}

// TestE2EConfigRmRefusalsChangeNothing (D-266, D-268): a plain !include target,
// Home Assistant's own configuration.yaml and hactl's own folder are refused
// with the companion's own words, a non-zero exit, and nothing moved — under
// --confirm as in the preview.
func TestE2EConfigRmRefusalsChangeNothing(t *testing.T) {
	cr201Seed(t, map[string]string{"hactl/cr201.yaml": "mine: true\n"}, "hactl/cr201.yaml")
	paths := []string{"input_boolean.yaml", "configuration.yaml", "hactl/cr201.yaml"}
	before := cr201Hashes(t, "/config", paths...)
	if len(before) != len(paths) {
		t.Fatalf("fixture: the volume holds %v", before)
	}
	batches := cr201TrashBatches(t)
	for _, tc := range []struct{ path, want string }{
		// The rig wires `input_boolean: !include input_boolean.yaml`.
		{"input_boolean.yaml", "plain !include in configuration.yaml"},
		{"configuration.yaml", "configuration.yaml is one of Home Assistant's own files"},
		{"hactl/cr201.yaml", "hactl/cr201.yaml is in hactl/, which is never removed"},
	} {
		for _, confirm := range []bool{false, true} {
			args := []string{"config", "rm", tc.path}
			if confirm {
				args = append(args, "--confirm")
			}
			stdout, stderr, err := runHactlE2EStreams(t, args...)
			if err == nil {
				t.Errorf("%q: exit 0\n%s", args, stdout)
				continue
			}
			if !strings.Contains(stderr, "config rm "+tc.path+": DELETE /v1/config/file: 409 Conflict: ") || !strings.Contains(stderr, tc.want) || strings.Contains(stderr, `"error"`) {
				t.Errorf("%q: stderr does not carry the companion's 409 naming %q:\n%s", args, tc.want, stderr)
			}
		}
	}
	if got := cr201Hashes(t, "/config", paths...); !maps.Equal(got, before) {
		t.Errorf("a refusal changed the volume:\nbefore %v\nafter  %v", before, got)
	}
	if got := cr201TrashBatches(t); !slices.Equal(got, batches) {
		t.Errorf("a refusal wrote the trash: %v → %v", batches, got)
	}
}

// TestE2EConfigRmBreakingIncludeDirMemberIsMovedBack (§3 "Validated", companion
// D-7): a package's !include_dir_named part holding a key input_number
// requires is checked with check_config before and after the move; its
// removal adds an error, so the companion moves it back and says so, and hactl
// passes that through with a non-zero exit. The file is where it was, with its
// bytes, and the trash holds nothing new. A member whose removal breaks
// nothing moves, validated.
func TestE2EConfigRmBreakingIncludeDirMemberIsMovedBack(t *testing.T) {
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
		"cr201_pkgs/cr201.yaml": "input_number:\n  cr201_num: !include_dir_named ../cr201_num\n",
		"cr201_num/min.yaml":    "0\n",
		"cr201_num/max.yaml":    "10\n",
		"cr201_num/name.yaml":   "CR201\n",
	}, "cr201_pkgs", "cr201_num")
	wired := strings.TrimRight(original, "\n") + "\nhomeassistant:\n  packages: !include_dir_named cr201_pkgs\n"
	if err = putConfigFile(ctx, "configuration.yaml", wired); err != nil {
		t.Fatalf("fixture: wiring the package: %v", err)
	}
	t.Cleanup(func() {
		if rerr := putConfigFile(context.Background(), "configuration.yaml", original); rerr != nil {
			t.Errorf("restoring configuration.yaml: %v", rerr)
		}
	})
	before := cr201Hashes(t, "/config", "cr201_num")
	batches := cr201TrashBatches(t)

	dry := cr201Run(t, "config", "rm", "cr201_num/max.yaml", "--json")
	if !dry.Details.Loaded {
		t.Fatalf("the companion does not see cr201_num/max.yaml as loaded: %+v", dry)
	}

	stdout, stderr, err := runHactlE2EStreams(t, "config", "rm", "cr201_num/max.yaml", "--confirm")
	if err == nil {
		t.Fatalf("removing a required key was not refused:\n%s", stdout)
	}
	for _, want := range []string{
		"config rm cr201_num/max.yaml: DELETE /v1/config/file: 400 Bad Request: Config validation failed",
		"required key 'max' not provided",
		"Moved back",
		// D-311 (kept by D-330): hactl's own statement, which a message cut at 8 KiB keeps.
		" — moved back: cr201_num/max.yaml is where it was and nothing is in the trash",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, "may have happened") || strings.Contains(stderr, `"error"`) {
		t.Errorf("a 400 is a refusal, said in the companion's words — not an unknown outcome, not its envelope:\n%s", stderr)
	}
	if got := cr201Hashes(t, "/config", "cr201_num"); !maps.Equal(got, before) {
		t.Errorf("the rollback did not restore the member:\nbefore %v\nafter  %v", before, got)
	}
	if got := cr201TrashBatches(t); !slices.Equal(got, batches) {
		t.Errorf("a rolled-back move left a trash batch: %v → %v", batches, got)
	}

	r := cr201Run(t, "config", "rm", "cr201_num/name.yaml", "--confirm", "--json")
	if !r.OK || !r.Details.Loaded || !r.Details.Validated || len(r.Warnings) != 0 {
		t.Errorf("a harmless member: %+v", r)
	}
	if got := cr201Hashes(t, "/config/"+r.Details.Trash, "cr201_num/name.yaml"); got["cr201_num/name.yaml"] != before["cr201_num/name.yaml"] {
		t.Errorf("the harmless member is not in the trash with its bytes: %v", got)
	}
}

// cr201AssertMoved confirms one path into the trash and checks the volume:
// gone from where it was, in the trash and the manifest with the sha256 it had.
func cr201AssertMoved(t *testing.T, path, kind string, moved []string, before map[string]string) {
	t.Helper()
	r := cr201Run(t, "config", "rm", path, "--confirm", "--json")
	d := r.Details
	if !r.OK || r.DryRun || d.Path != path || d.Kind != kind || !slices.Equal(d.Moved, moved) ||
		d.Loaded || d.Validated || len(r.Warnings) != 0 {
		t.Errorf("%s: result = %+v", path, r)
	}
	if d.Location != d.Trash+"/"+path || d.Manifest != d.Trash+".manifest.json" ||
		!strings.HasPrefix(d.Trash, ".hactl_backups/trash/") || d.InTrash["files"] != len(moved) {
		t.Errorf("%s: where it went = %+v", path, d)
	}
	if gone := cr201Hashes(t, "/config", path); len(gone) != 0 {
		t.Errorf("%s: still in the config directory: %v", path, gone)
	}
	inTrash := cr201Hashes(t, "/config/"+d.Trash, path)
	mPath, manifest := cr201Manifest(t, d.Manifest)
	if mPath != path {
		t.Errorf("%s: the manifest names %q", path, mPath)
	}
	for _, p := range moved {
		if inTrash[p] != before[p] || manifest[p] != before[p] {
			t.Errorf("%s: %s sha256 before %s, in the trash %s, in the manifest %s", path, p, before[p], inTrash[p], manifest[p])
		}
	}
	if len(inTrash) != len(moved) || len(manifest) != len(moved) {
		t.Errorf("%s: the trash holds %v, the manifest %v; want exactly %v", path, inTrash, manifest, moved)
	}
}
