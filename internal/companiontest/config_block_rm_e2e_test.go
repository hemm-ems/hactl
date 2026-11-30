//go:build companion

package companiontest

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// #201 PR 3 end to end: `hactl config block-rm` and `hactl config trash
// empty` against a real companion and a real Home Assistant sharing one
// /config volume. What a write did is read out of the volume itself (docker
// exec into the HA container), never back through hactl (H-12).

// cr201bFile is config-relative path's text as the volume holds it, and
// whether anything is there.
func cr201bFile(t *testing.T, path string) (string, bool) {
	t.Helper()
	var out struct {
		Text   string `json:"text"`
		Exists bool   `json:"exists"`
	}
	raw := cr201Py(t, `
import json, os, sys
p = os.path.join("/config", sys.stdin.read())
ok = os.path.isfile(p)
print(json.dumps({"exists": ok, "text": open(p, newline="").read() if ok else ""}))
`, path)
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("reading %s from the volume: %v\n%s", path, err, raw)
	}
	return out.Text, out.Exists
}

type br201Result struct {
	OK      bool `json:"ok"`
	DryRun  bool `json:"dry_run"`
	Details struct {
		Path        string   `json:"path"`
		Key         string   `json:"key"`
		Domain      *string  `json:"domain"`
		Loaded      bool     `json:"loaded"`
		Lines       []int    `json:"lines"`
		Comments    int      `json:"comments"`
		Removed     string   `json:"removed"`
		Orphaned    []string `json:"orphaned"`
		TakesEffect string   `json:"takes_effect"`
		Validated   bool     `json:"validated"`
		Backup      string   `json:"backup"`
		ReadBack    string   `json:"read_back"`
	} `json:"details"`
	Warnings []string `json:"warnings"`
}

func br201Run(t *testing.T, args ...string) br201Result {
	t.Helper()
	stdout, stderr, err := runHactlE2EStreams(t, args...)
	if err != nil {
		t.Fatalf("hactl %q: %v\n%s%s", args, err, stdout, stderr)
	}
	var r br201Result
	if err := json.Unmarshal([]byte(stdout), &r); err != nil {
		t.Fatalf("hactl %q: not one JSON document: %v\n%s", args, err, stdout)
	}
	return r
}

const br201Package = `# cr201b package
shell_command:
  cr201b_keep: echo keep
  # retired with the old NAS
  cr201b_old: >-
    echo old
script:
  cr201b_wake:
    sequence:
      - delay: 1
`

// TestE2EConfigBlockRmShellCommandChild (D-320, companion D-11): a
// shell_command child of a package Home Assistant loads is previewed — the
// exact lines with the comment above it, the domain, loaded, and the file
// unchanged on the volume — then removed: check_config ran, the volume's file
// is exactly the seeded text without those lines, the backup beside it holds
// the seeded text, and the read-back agrees. A script in the same package is
// typed config: refused with the companion's 409 naming `hactl script
// delete`, the file untouched.
func TestE2EConfigBlockRmShellCommandChild(t *testing.T) {
	ctx := t.Context()
	raw, err := testClient.ReadConfigFileRaw(ctx, "configuration.yaml")
	if err != nil {
		t.Fatal(err)
	}
	original := raw.Content
	if strings.Contains("\n"+original, "\nhomeassistant:") {
		t.Skip("the rig config already has a homeassistant: block; this fixture adds one")
	}
	const file = "cr201b_pkgs/cr201b.yaml"
	cr201Seed(t, map[string]string{file: br201Package}, "cr201b_pkgs")
	wired := strings.TrimRight(original, "\n") + "\nhomeassistant:\n  packages: !include_dir_named cr201b_pkgs\n"
	if err = putConfigFile(ctx, "configuration.yaml", wired); err != nil {
		t.Fatalf("fixture: wiring the package: %v", err)
	}
	t.Cleanup(func() {
		if rerr := putConfigFile(context.Background(), "configuration.yaml", original); rerr != nil {
			t.Errorf("restoring configuration.yaml: %v", rerr)
		}
	})
	const removed = "  # retired with the old NAS\n  cr201b_old: >-\n    echo old\n"
	want := strings.Replace(br201Package, removed, "", 1)

	dry := br201Run(t, "config", "block-rm", file, "shell_command.cr201b_old", "--json")
	d := dry.Details
	if !dry.DryRun || d.Path != file || d.Key != "shell_command.cr201b_old" || d.Domain == nil || *d.Domain != "shell_command" ||
		!d.Loaded || !slices.Equal(d.Lines, []int{4, 6}) || d.Comments != 1 || d.Removed != removed || len(d.Orphaned) != 0 ||
		d.TakesEffect != "after a restart of Home Assistant or a reload of shell_command" {
		t.Errorf("dry run = %+v", dry)
	}
	if text, _ := cr201bFile(t, file); text != br201Package {
		t.Fatalf("the dry run changed %s:\n%s", file, text)
	}

	r := br201Run(t, "config", "block-rm", file, "shell_command.cr201b_old", "--confirm", "--json")
	d = r.Details
	if !r.OK || r.DryRun || !d.Validated || d.ReadBack != "ok" || len(r.Warnings) != 0 || d.Removed != removed ||
		!strings.HasPrefix(d.Backup, "cr201b_pkgs/.hactl_backups/cr201b.yaml") {
		t.Errorf("result = %+v", r)
	}
	if text, _ := cr201bFile(t, file); text != want {
		t.Errorf("the volume's %s\n got: %q\nwant: %q", file, text, want)
	}
	if text, ok := cr201bFile(t, d.Backup); !ok || text != br201Package {
		t.Errorf("the backup %s (there: %v) does not hold the seeded text: %q", d.Backup, ok, text)
	}
	br201TypedRefused(t, file, want)
}

// br201TypedRefused runs block-rm on the package's script, in the dry run
// and confirmed: the companion's 409 naming `hactl script delete`, passed
// through, and the file still want.
func br201TypedRefused(t *testing.T, file, want string) {
	t.Helper()
	for _, confirm := range []bool{false, true} {
		args := []string{"config", "block-rm", file, "script.cr201b_wake"}
		if confirm {
			args = append(args, "--confirm")
		}
		stdout, stderr, err := runHactlE2EStreams(t, args...)
		if err == nil {
			t.Errorf("%q: exit 0, want the typed-config refusal\n%s", args, stdout)
			continue
		}
		if !strings.Contains(stderr, "config block-rm "+file+": DELETE /v1/config/block") || !strings.Contains(stderr, "409 Conflict: ") ||
			!strings.Contains(stderr, "hactl script delete") || strings.Contains(stderr, `"error"`) || strings.Contains(stderr, "may have happened") {
			t.Errorf("%q: stderr is not the companion's 409 naming hactl script delete:\n%s", args, stderr)
		}
	}
	if text, _ := cr201bFile(t, file); text != want {
		t.Errorf("a refused removal changed %s:\n%s", file, text)
	}
}

type te201Result struct {
	OK      bool `json:"ok"`
	DryRun  bool `json:"dry_run"`
	Details struct {
		OlderThanSeconds int64 `json:"older_than_seconds"`
		Batches          []struct {
			TrashID string  `json:"trash_id"`
			Trash   string  `json:"trash"`
			Path    *string `json:"path"`
		} `json:"batches"`
		InTrash *int `json:"in_trash"`
	} `json:"details"`
	Warnings []string `json:"warnings"`
}

func te201Run(t *testing.T, args ...string) te201Result {
	t.Helper()
	stdout, stderr, err := runHactlE2EStreams(t, args...)
	if err != nil {
		t.Fatalf("hactl %q: %v\n%s%s", args, err, stdout, stderr)
	}
	var r te201Result
	if err := json.Unmarshal([]byte(stdout), &r); err != nil {
		t.Fatalf("hactl %q: not one JSON document: %v\n%s", args, err, stdout)
	}
	return r
}

// TestE2EConfigTrashEmptyAfterConfigRm (D-323, companion D-12): an orphan
// file goes into the trash with config rm; once it is older than --older,
// config trash empty's dry run lists it and leaves it on the volume, and the
// confirmed run deletes its batch directory and manifest for good — read from
// the volume — and the companion's listing no longer has it.
func TestE2EConfigTrashEmptyAfterConfigRm(t *testing.T) {
	cr201Seed(t, map[string]string{"cr201e_orphan.yaml": "old: true\n"}, "cr201e_orphan.yaml")
	id, trash := tr201Remove(t, "cr201e_orphan.yaml")
	if ex := tr201Exists(t, trash, trash+".manifest.json"); !ex[trash] || !ex[trash+".manifest.json"] {
		t.Fatalf("config rm left no batch: %v", ex)
	}
	// Older than --older plus the raise the confirmed run adds (the seconds
	// since its dry run, plus 2), with room to spare.
	time.Sleep(9 * time.Second)

	listed := func(r te201Result) bool {
		return slices.ContainsFunc(r.Details.Batches, func(b struct {
			TrashID string  `json:"trash_id"`
			Trash   string  `json:"trash"`
			Path    *string `json:"path"`
		}) bool {
			return b.TrashID == id && b.Trash == trash && b.Path != nil && *b.Path == "cr201e_orphan.yaml"
		})
	}
	dry := te201Run(t, "config", "trash", "empty", "--older", "3s", "--json")
	if !dry.DryRun || dry.Details.OlderThanSeconds != 3 || !listed(dry) {
		t.Fatalf("the dry run does not list %s: %+v", id, dry)
	}
	if ex := tr201Exists(t, trash, trash+".manifest.json"); !ex[trash] || !ex[trash+".manifest.json"] {
		t.Fatalf("the dry run deleted: %v", ex)
	}
	if _, ok := tr201Ls(t)[id]; !ok {
		t.Fatalf("after the dry run config trash ls lacks %s", id)
	}

	r := te201Run(t, "config", "trash", "empty", "--older", "3s", "--confirm", "--json")
	if !r.OK || r.DryRun || !listed(r) || r.Details.OlderThanSeconds < 3+2 || len(r.Warnings) != 0 || r.Details.InTrash == nil {
		t.Errorf("result = %+v", r)
	}
	if ex := tr201Exists(t, trash, trash+".manifest.json"); ex[trash] || ex[trash+".manifest.json"] {
		t.Errorf("after the deletion: batch dir %v, manifest %v; want both gone", ex[trash], ex[trash+".manifest.json"])
	}
	if _, ok := tr201Ls(t)[id]; ok {
		t.Errorf("config trash ls still lists %s", id)
	}
	if ex := tr201Exists(t, "cr201e_orphan.yaml"); ex["cr201e_orphan.yaml"] {
		t.Error("emptying the trash put the file back")
	}
}
