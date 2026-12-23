//go:build companion

package companiontest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// `hactl config split`, `config write` and `config restore` against a real
// companion and a real Home Assistant (D-407). What a write did is read off
// the volume or out of Home Assistant itself, never back through hactl (H-12).

// cs407Grown is what years add to a configuration.yaml: helpers, sensors and
// commands inline, comments everywhere, a secret, a package beside it.
const cs407Grown = `
# ---- cs407: grown over the years ----

input_number:   # the tank
  # litres
  cs407_level:
    name: cs407 level
    min: 0
    max: 100
    initial: 50   # half full



  cs407_reserve:
    min: 0
    max: 100
    initial: 20

# not used any more:
# input_datetime:
#   cs407_old:
input_select:
  cs407_mode:
    options: [eco, "off", full]
    initial: "off"
input_text:
  cs407_note:
    initial: !secret some_password

sensor:
# the highest of the two
  - platform: min_max
    name: cs407 peak
    unique_id: cs407_peak
    type: max
    entity_ids:
      - input_number.cs407_level
      - input_number.cs407_reserve

shell_command:
  cs407_echo: >-
    echo one
    two
homeassistant:
  packages: !include_dir_named cs407_pkgs
`

const cs407Package = `template:
  - sensor:
      - name: cs407 double
        unique_id: cs407_double
        state: "{{ states('input_number.cs407_level') | float(0) * 2 }}"
`

// cs407Restart restarts Home Assistant. The tier's related-graph fixture has
// registry rows Home Assistant's loader dies on (companiontestutil's
// SeedRelatedFixture says why), so they go first; the tests that need them
// seed them again themselves (requireRelatedFixture).
func cs407Restart(t *testing.T) error {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "docker", "exec", cr201Container, "python3", "-c", `
import json
for name, key in (("config_entries", "entries"), ("entity_registry", "entities"), ("device_registry", "devices")):
    path = "/config/.storage/core." + name
    doc = json.load(open(path))
    data = doc["data"]
    kept = [r for r in data[key] if not any(str(r.get(k, "")).removeprefix("sensor.").startswith("hactl_related_")
                                            for k in ("id", "entry_id", "entity_id"))]
    if len(kept) != len(data[key]):
        data[key] = kept
        json.dump(doc, open(path, "w"))
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("dropping the related fixture: %w\n%s", err, out)
	}
	return restartHA()
}

type cs407State struct {
	State      string
	Attributes map[string]any
}

// cs407States is every cs407 entity Home Assistant has, with state and
// attributes, once it holds want of them and none is still starting.
func cs407States(t *testing.T, want int) map[string]cs407State {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		out := map[string]cs407State{}
		settled := true
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, haURL+"/api/states", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+haToken)
		if resp, derr := http.DefaultClient.Do(req); derr == nil {
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var rows []struct {
				EntityID   string         `json:"entity_id"`
				State      string         `json:"state"`
				Attributes map[string]any `json:"attributes"`
			}
			_ = json.Unmarshal(raw, &rows)
			for _, r := range rows {
				if strings.Contains(r.EntityID, "cs407") {
					out[r.EntityID] = cs407State{r.State, r.Attributes}
					settled = settled && r.State != "unknown" && r.State != "unavailable"
				}
			}
		}
		if settled && len(out) == want {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatalf("Home Assistant has not settled on %d cs407 entities: %v", want, out)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// cs407UniqueIDs is unique_id → entity_id of the cs407 rows in Home
// Assistant's entity registry on disk, which it writes when it stops.
func cs407UniqueIDs(t *testing.T) map[string]string {
	t.Helper()
	raw := cr201Py(t, `
import json
rows = json.load(open("/config/.storage/core.entity_registry"))["data"]["entities"]
print(json.dumps({r["unique_id"]: r["entity_id"] for r in rows if "cs407" in str(r["unique_id"])}))
`, "")
	var out map[string]string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	return out
}

func cs407Details(t *testing.T, args ...string) map[string]any {
	t.Helper()
	stdout, stderr, err := runHactlE2EStreams(t, append(args, "--json")...)
	if err != nil {
		t.Fatalf("hactl %q: %v\n%s%s", args, err, stdout, stderr)
	}
	var doc struct {
		Details map[string]any `json:"details"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("hactl %q: %v\n%s", args, err, stdout)
	}
	return doc.Details
}

func cs407Refused(t *testing.T, want string, args ...string) {
	t.Helper()
	stdout, stderr, err := runHactlE2EStreams(t, args...)
	if err == nil || !strings.Contains(stderr, want) {
		t.Errorf("hactl %q: %v, want %q\n%s%s", args, err, want, stdout, stderr)
	}
}

// cs407Confirmed is args with --confirm.
func cs407Confirmed(args []string) []string {
	return slices.Concat(args, []string{"--confirm"})
}

// cs407ListsAndRefuses: the listing says what could go and why not, names a
// key a file holds twice, and neither it nor a refused split writes.
func cs407ListsAndRefuses(t *testing.T, grown string) {
	t.Helper()
	stdout, stderr, err := runHactlE2EStreams(t, "config", "split", "configuration.yaml")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	for _, want := range []string{"input_number", "input_select.yaml already exists", "auth_providers"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the listing does not say %q:\n%s", want, stdout)
		}
	}
	if stdout, _, _ = runHactlE2EStreams(t, "config", "split", "cs407_twice.yaml"); !strings.Contains(stdout, "light: is there more than once") {
		t.Errorf("no warning about the duplicated key:\n%s", stdout)
	}
	cs407Refused(t, "more than once", "config", "split", "cs407_twice.yaml", "light", "--to", "cs407/light.yaml", "--confirm")
	cs407Refused(t, "input_select.yaml already exists", "config", "split", "configuration.yaml", "input_select", "--confirm")
	if text, _ := cr201bFile(t, "configuration.yaml"); text != grown {
		t.Fatal("a listing or a refused split changed configuration.yaml")
	}
}

// cs407SplitAll previews and confirms every split and returns the files the
// config then consists of.
func cs407SplitAll(t *testing.T) []string {
	t.Helper()
	blocks := []struct{ key, to string }{
		{"input_number", "cs407/input_number.yaml"},
		{"input_select", "cs407/input_select.yaml"},
		{"input_text", "cs407/input_text.yaml"},
		{"sensor", ""},
		{"shell_command", ""},
	}
	files := make([]string, 0, len(blocks)+1)
	files = append(files, "configuration.yaml")
	for _, b := range blocks {
		args, target := []string{"config", "split", "configuration.yaml", b.key}, b.key+".yaml"
		if b.to != "" {
			args, target = append(args, "--to", b.to), b.to
		}
		was, _ := cr201bFile(t, "configuration.yaml")
		plan := cs407Details(t, args...)
		if text, _ := cr201bFile(t, "configuration.yaml"); text != was {
			t.Fatalf("the preview of %s changed configuration.yaml", b.key)
		}
		if _, there := cr201bFile(t, target); there {
			t.Fatalf("the preview of %s wrote %s", b.key, target)
		}
		got := cs407Details(t, cs407Confirmed(args)...)
		if got["validated"] != true || got["read_back"] != "ok" || got["target"] != target {
			t.Errorf("split %s = %v", b.key, got)
		}
		if text, _ := cr201bFile(t, target); text != plan["content"] {
			t.Errorf("%s does not hold what the preview showed:\n%s", target, text)
		}
		backup, _ := got["backup"].(string)
		if text, _ := cr201bFile(t, backup); text != was {
			t.Errorf("the backup %s is not the file before the split of %s", backup, b.key)
		}
		files = append(files, target)
	}
	return files
}

// cs407KeepsComments: every comment of the grown file is in one of files.
func cs407KeepsComments(t *testing.T, grown string, files []string) {
	t.Helper()
	var all strings.Builder
	for _, f := range files {
		text, _ := cr201bFile(t, f)
		all.WriteString(text)
	}
	for line := range strings.Lines(grown) {
		if i := strings.Index(line, "#"); i >= 0 && !strings.Contains(all.String(), strings.TrimSpace(line[i:])) {
			t.Errorf("the comment %q is in none of the files", strings.TrimSpace(line[i:]))
		}
	}
}

// TestE2EConfigSplitTakesAGrownConfigApart is the main use case: a grown
// configuration.yaml is taken apart block by block, Home Assistant restarts,
// and has the same entities with the same unique_ids, states and attributes.
// Every comment is still in one of the files.
func TestE2EConfigSplitTakesAGrownConfigApart(t *testing.T) {
	ctx := t.Context()
	raw, err := testClient.ReadConfigFileRaw(ctx, "configuration.yaml")
	if err != nil {
		t.Fatal(err)
	}
	original := raw.Content
	if strings.Contains("\n"+original, "\nhomeassistant:") {
		t.Fatal("the rig config already has a homeassistant: block; this fixture adds one")
	}
	const leftover = "# left over from an earlier attempt\n"
	const twice = "light:\n  - platform: demo\nswitch: []\nlight:\n  - platform: group\n"
	cr201Seed(t, map[string]string{
		"cs407_pkgs/cs407.yaml": cs407Package, "input_select.yaml": leftover, "cs407_twice.yaml": twice,
	}, "cs407_pkgs", "cs407", "cs407_twice.yaml", "input_select.yaml", "sensor.yaml", "shell_command.yaml")
	t.Cleanup(func() {
		if rerr := putConfigFile(context.Background(), "configuration.yaml", original); rerr != nil {
			t.Errorf("restoring configuration.yaml: %v", rerr)
		}
		if rerr := cs407Restart(t); rerr != nil {
			t.Errorf("restarting on the rig's own config: %v", rerr)
			return
		}
		if missing, rerr := waitForReloadServices(context.Background(), reloadServicesWait); rerr != nil || len(missing) > 0 {
			t.Errorf("reload services after the last restart: missing %v, %v", missing, rerr)
		}
	})
	grown := strings.TrimRight(original, "\n") + "\n" + cs407Grown
	if err = putConfigFile(ctx, "configuration.yaml", grown); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	if err = cs407Restart(t); err != nil {
		t.Fatal(err)
	}
	const entities = 6
	before := cs407States(t, entities)
	if before["input_text.cs407_note"].State == "" || before["sensor.cs407_double"].State != "100.0" || before["input_select.cs407_mode"].State != "off" {
		t.Fatalf("the fixture did not load as meant: %v", before)
	}

	cs407ListsAndRefuses(t, grown)
	files := cs407SplitAll(t)
	const wantNumber = `# litres
cs407_level:
  name: cs407 level
  min: 0
  max: 100
  initial: 50   # half full



cs407_reserve:
  min: 0
  max: 100
  initial: 20
`
	if text, _ := cr201bFile(t, "cs407/input_number.yaml"); text != wantNumber {
		t.Errorf("cs407/input_number.yaml:\n%q\nwant\n%q", text, wantNumber)
	}
	if text, _ := cr201bFile(t, "input_select.yaml"); text != leftover {
		t.Errorf("the leftover file changed: %q", text)
	}
	cs407KeepsComments(t, grown, files)

	if err = cs407Restart(t); err != nil {
		t.Fatal(err)
	}
	after := cs407States(t, entities)
	if !reflect.DeepEqual(after, before) {
		t.Errorf("Home Assistant loads something else after the splits\nbefore: %v\n after: %v", before, after)
	}
	if ids := cs407UniqueIDs(t); ids["cs407_peak"] != "sensor.cs407_peak" || ids["cs407_double"] != "sensor.cs407_double" {
		t.Errorf("the entity registry has %v", ids)
	}
}

// TestE2EConfigWriteAndRestore: a new file, a changed one, a change between
// the preview and --confirm that survives, a config Home Assistant rejects
// that leaves the file as it was, and the way back from a backup.
func TestE2EConfigWriteAndRestore(t *testing.T) {
	cr201Seed(t, map[string]string{}, "cs407_w")
	const file = "cs407_w/notes.yaml"
	local := func(text string) string {
		p := filepath.Join(t.TempDir(), "local.yaml")
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	onDisk := func(want string) {
		t.Helper()
		if text, _ := cr201bFile(t, file); text != want {
			t.Errorf("%s holds %q, want %q", file, text, want)
		}
	}
	const one, two = "# one\na: 1\n", "# two\na: 2   # kept\n"
	first := []string{"config", "write", file, "-f", local(one)}
	if d := cs407Details(t, first...); d["new_file"] != true {
		t.Errorf("plan = %v", d)
	}
	if _, there := cr201bFile(t, file); there {
		t.Fatal("the preview wrote the file")
	}
	if d := cs407Details(t, cs407Confirmed(first)...); d["read_back"] != "ok" || d["new_file"] != true {
		t.Errorf("result = %v", d)
	}
	onDisk(one)

	second := []string{"config", "write", file, "-f", local(two)}
	cs407Details(t, second...)
	const edited = "# somebody else\na: 3\n"
	cr201Seed(t, map[string]string{file: edited})
	cs407Refused(t, "changed since the preview", cs407Confirmed(second)...)
	onDisk(edited)
	cs407Details(t, second...)
	backup, _ := cs407Details(t, cs407Confirmed(second)...)["backup"].(string)
	onDisk(two)

	name := filepath.Base(backup)
	stdout, stderr, err := runHactlE2EStreams(t, "config", "restore", file)
	if err != nil || !strings.Contains(stdout, name) {
		t.Fatalf("the listing does not name %s: %v\n%s%s", name, err, stdout, stderr)
	}
	restore := []string{"config", "restore", file, "--backup", name}
	cs407Details(t, restore...)
	onDisk(two)
	if d := cs407Details(t, cs407Confirmed(restore)...); d["read_back"] != "ok" {
		t.Errorf("result = %v", d)
	}
	onDisk(edited)

	was, _ := cr201bFile(t, "configuration.yaml")
	broken := local(strings.TrimRight(was, "\n") + "\ninput_number:\n  cs407_broken:\n    min: high\n")
	cs407Refused(t, "Config validation failed", "config", "write", "configuration.yaml", "-f", broken, "--confirm")
	if text, _ := cr201bFile(t, "configuration.yaml"); text != was {
		t.Error("a config Home Assistant rejects stayed on disk")
	}
}
