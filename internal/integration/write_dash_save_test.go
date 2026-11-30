//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/cmd"
	"github.com/hemm-ems/hactl/internal/dashdiff"
	"github.com/hemm-ems/hactl/internal/mcpserver"
)

// ============================================================================
// `dash save`'s preview diff, stale-write guard and read-back against a real
// Home Assistant (issue #219, D-300..D-302). The stored config is set and read
// over the raw websocket, so hactl is never its own witness (H-12).
// ============================================================================

const dashSaveDiffStored = `{"views":[
	{"title":"Home","path":"home","cards":[{"type":"markdown","content":"hi"}]},
	{"title":"Kitchen","path":"kitchen","cards":[
		{"type":"vertical-stack","cards":[
			{"type":"entities","title":"Lights","entities":["light.a",{"entity":"light.old_lamp","name":"Old"},"light.b"]}
		]}
	]}]}`

const dashSaveDiffEdited = `{"views":[
	{"title":"Home","path":"home","cards":[{"type":"markdown","content":"hi"}]},
	{"title":"Kitchen","path":"kitchen","cards":[
		{"type":"vertical-stack","cards":[
			{"type":"entities","title":"Lights","entities":["light.a","light.b"]}
		]}
	]}]}`

// newSaveDashboard creates a storage dashboard holding stored, deleted again
// when the test ends.
func newSaveDashboard(t *testing.T, ws *rawWS, urlPath, stored string) {
	t.Helper()
	created := ws.mustSucceed(t, map[string]any{
		"type": "lovelace/dashboards/create", "url_path": urlPath,
		"title": "H219 " + urlPath, "require_admin": false, "show_in_sidebar": false,
	})
	var entry struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(created.Result, &entry); err != nil {
		t.Fatalf("parsing created dashboard: %v", err)
	}
	t.Cleanup(func() {
		inst := getWriteHA(t)
		cws := dialRawWS(t, inst.URL(), inst.Token())
		cws.send(t, map[string]any{"type": "lovelace/dashboards/delete", "dashboard_id": entry.ID})
	})
	saveRawDashboard(t, ws, urlPath, stored)
}

func saveRawDashboard(t *testing.T, ws *rawWS, urlPath, cfg string) {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(cfg), &v); err != nil {
		t.Fatal(err)
	}
	ws.mustSucceed(t, map[string]any{"type": "lovelace/config/save", "url_path": urlPath, "config": v})
}

// rawDashboardHash is the base of what HA holds now, computed from HA's own
// answer rather than from anything hactl printed.
func rawDashboardHash(t *testing.T, ws *rawWS, urlPath string) (string, any) {
	t.Helper()
	env := ws.mustSucceed(t, map[string]any{"type": "lovelace/config", "url_path": urlPath})
	h, err := dashdiff.Hash(env.Result)
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal(env.Result, &v); err != nil {
		t.Fatal(err)
	}
	return h, v
}

// runHactlStderr runs hactl in-process and returns stdout and stderr apart.
func runHactlStderr(t *testing.T, dir string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	t.Setenv("HACTL_DIR", dir)
	var out, errOut bytes.Buffer
	ctx := mcpserver.WithStderr(context.Background(), &errOut)
	err = cmd.RunWithOutputContext(ctx, append([]string{"hactl"}, args...), &out)
	return out.String(), errOut.String(), err
}

var baseLine = regexp.MustCompile(`(?m)^# base: (sha256:[0-9a-f]{64})$`)

func TestDashSavePreviewNamesRemovedRowsAndConfirmReadsBack(t *testing.T) {
	inst := getWriteHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	const urlPath = "hactl-h219-diff"
	newSaveDashboard(t, ws, urlPath, dashSaveDiffStored)

	// --- dash show --raw: the document on stdout, the base on stderr ---
	stdout, stderr, err := runHactlStderr(t, inst.Dir(), "dash", "show", urlPath, "--raw")
	if err != nil {
		t.Fatalf("dash show --raw: %v", err)
	}
	if !json.Valid([]byte(stdout)) {
		t.Fatalf("stdout is not pure JSON:\n%s", stdout)
	}
	m := baseLine.FindStringSubmatch(stderr)
	if m == nil {
		t.Fatalf("stderr carries no base line:\n%s", stderr)
	}
	want, _ := rawDashboardHash(t, ws, urlPath)
	if m[1] != want {
		t.Fatalf("dash show printed base %s, HA's config hashes to %s", m[1], want)
	}

	// --- the preview names the removed row, and writes nothing ---
	file := writeJSONFile(t, dashSaveDiffEdited)
	preview := runHactlDir(t, inst.Dir(), "dash", "save", urlPath, "--file", file, "--base", m[1])
	for _, w := range []string{
		"base:         " + want,
		"stale_check:  ok",
		"summary:      views: 1 changed; cards: 1 changed; entities rows: 1 removed",
		"entities rows 3 → 2",
		`views[1] "Kitchen" › cards[0] (vertical-stack) › cards[0] "Lights" (entities)` + "\n" +
			"    - entities: light.old_lamp",
	} {
		if !strings.Contains(preview, w) {
			t.Errorf("preview lacks %q:\n%s", w, preview)
		}
	}
	if h, _ := rawDashboardHash(t, ws, urlPath); h != want {
		t.Fatal("the preview changed the stored config")
	}

	// --- --confirm saves, reads back, and reports the new base ---
	result := runHactlDir(t, inst.Dir(), "dash", "save", urlPath, "--file", file, "--base", m[1], "--confirm")
	after, stored := rawDashboardHash(t, ws, urlPath)
	var wantDoc any
	if err := json.Unmarshal([]byte(dashSaveDiffEdited), &wantDoc); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, wantDoc) {
		t.Fatalf("HA holds %s, want the edited config", mustJSON(t, stored))
	}
	for _, w := range []string{"readback:    ok", "base:        " + after, "stale_check: ok"} {
		if !strings.Contains(result, w) {
			t.Errorf("result lacks %q:\n%s", w, result)
		}
	}
	if strings.Contains(result, "warning:") {
		t.Errorf("a clean save with --base warned:\n%s", result)
	}
}

func TestDashSaveStaleBaseRefusedAfterAConcurrentSave(t *testing.T) {
	inst := getWriteHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	const urlPath = "hactl-h219-stale"
	newSaveDashboard(t, ws, urlPath, dashSaveDiffStored)
	base, _ := rawDashboardHash(t, ws, urlPath)
	file := writeJSONFile(t, dashSaveDiffEdited)

	// The preview passes while the base is current…
	runHactlDir(t, inst.Dir(), "dash", "save", urlPath, "--file", file, "--base", base)

	// …then someone else saves (the household in the UI, another agent).
	const concurrent = `{"views":[{"title":"Edited in the UI","path":"home","cards":[]}]}`
	saveRawDashboard(t, ws, urlPath, concurrent)
	theirs, theirDoc := rawDashboardHash(t, ws, urlPath)

	for _, extra := range [][]string{{"--confirm"}, nil} {
		args := append([]string{"dash", "save", urlPath, "--file", file, "--base", base}, extra...)
		out, err := runHactlDirErr(t, inst.Dir(), args...)
		if err == nil {
			t.Fatalf("%v: a stale save was not refused:\n%s", args, out)
		}
		msg := err.Error()
		if !strings.Contains(msg, "changed since the read --base names") || !strings.Contains(msg, base) ||
			!strings.Contains(msg, theirs) {
			t.Errorf("%v: the refusal does not name both hashes: %v", args, err)
		}
	}
	if h, doc := rawDashboardHash(t, ws, urlPath); h != theirs || !reflect.DeepEqual(doc, theirDoc) {
		t.Fatalf("the concurrent edit was overwritten: HA holds %s", mustJSON(t, doc))
	}
}
