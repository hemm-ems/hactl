package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/hemm-ems/hactl/internal/dashdiff"
	"github.com/hemm-ems/hactl/internal/mcpserver"
)

// Issue #219: `dash save`'s preview names what the save changes, refuses a
// save from a stale read, and its --confirm reads the save back (D-300..D-302).

// dashSaveRig is a fake HA holding one storage dashboard whose config a save
// replaces; tamper, when set, rewrites what a save stores.
type dashSaveRig struct {
	ts     *cmdTestServer
	mu     sync.Mutex
	stored any
	tamper func(any) any
}

func startDashSaveRig(t *testing.T, stored string) *dashSaveRig {
	t.Helper()
	r := &dashSaveRig{}
	if stored != "" {
		r.stored = mustDecodeJSON(t, stored)
	}
	r.ts = startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []any{map[string]any{
			"id": "my_dash", "url_path": "my-dash", "title": "My Dash", "mode": "storage",
			"show_in_sidebar": true, "require_admin": false,
		}},
		"lovelace/config": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.stored == nil {
				return configNotFound
			}
			return r.stored
		}),
		"lovelace/config/save": wsAnswer(func(cmd map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.stored = cmd["config"]
			if r.tamper != nil {
				r.stored = r.tamper(r.stored)
			}
			return nil
		}),
	}, nil)
	withFlagDir(t, r.ts.dir)
	// A direct runDashSave keeps its hint past the cap; only the in-process
	// runner resets that, so a test calling it directly resets it here.
	t.Cleanup(func() { capTrailer = nil })
	return r
}

func (r *dashSaveRig) set(t *testing.T, cfg string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stored = mustDecodeJSON(t, cfg)
}

func (r *dashSaveRig) hash(t *testing.T) string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	b, err := json.Marshal(r.stored)
	if err != nil {
		t.Fatal(err)
	}
	h, err := dashdiff.Hash(b)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func mustDecodeJSON(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("decoding %s: %v", s, err)
	}
	return v
}

func withDashBase(t *testing.T, base string) {
	t.Helper()
	old := flagDashBase
	flagDashBase = base
	t.Cleanup(func() { flagDashBase = old })
}

const dashSaveStored = `{"views":[
	{"title":"Home","path":"home","cards":[{"type":"markdown","content":"hi"}]},
	{"title":"Kitchen","path":"kitchen","cards":[
		{"type":"vertical-stack","cards":[
			{"type":"entities","title":"Lights","entities":["light.a","light.old_lamp","light.b"]}
		]}
	]}]}`

const dashSaveEdited = `{"views":[
	{"title":"Home","path":"home","cards":[{"type":"markdown","content":"hi"}]},
	{"title":"Kitchen","path":"kitchen","cards":[
		{"type":"vertical-stack","cards":[
			{"type":"entities","title":"Lights","entities":["light.a","light.b"]}
		]}
	]}]}`

func TestDashSavePreviewNamesWhatTheSaveRemoves(t *testing.T) {
	rig := startDashSaveRig(t, dashSaveStored)
	withDashBoolFlag(t, &flagDashConfirm, false)
	withDashSaveInput(t, dashSaveEdited)

	var buf bytes.Buffer
	if err := runDashSave(context.Background(), &buf, "my-dash"); err != nil {
		t.Fatalf("preview: %v\n%s", err, buf.String())
	}
	out := buf.String()
	for _, want := range []string{
		"base:         " + rig.hash(t),
		"stale_check:  none (no --base given)",
		"summary:      views: 1 changed; cards: 1 changed; entities rows: 1 removed",
		"totals:       views 2 → 2, cards 3 → 3, entities rows 3 → 2",
		"diff:\n" +
			`  views[1] "Kitchen" › cards[0] (vertical-stack) › cards[0] "Lights" (entities)` + "\n" +
			"    - entities: light.old_lamp\n",
		"use --confirm to apply",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	if n := rig.ts.commandCount("lovelace/config/save"); n != 0 {
		t.Errorf("a preview sent %d save(s)", n)
	}
}

func TestDashSavePreviewJSONCarriesEveryChange(t *testing.T) {
	startDashSaveRig(t, dashSaveStored)
	withDashBoolFlag(t, &flagDashConfirm, false)
	withDashSaveInput(t, dashSaveEdited)
	old := flagJSON
	flagJSON = true
	t.Cleanup(func() { flagJSON = old })

	var buf bytes.Buffer
	if err := runDashSave(context.Background(), &buf, "my-dash"); err != nil {
		t.Fatalf("preview: %v", err)
	}
	var doc struct {
		Details struct {
			Diff    []dashdiff.Change `json:"diff"`
			Summary dashdiff.Summary  `json:"summary"`
			Totals  struct {
				Before dashdiff.Totals `json:"before"`
				After  dashdiff.Totals `json:"after"`
			} `json:"totals"`
			Base string `json:"base"`
		} `json:"details"`
		DryRun bool `json:"dry_run"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, buf.String())
	}
	if !doc.DryRun || len(doc.Details.Diff) != 1 {
		t.Fatalf("doc %+v", doc)
	}
	c := doc.Details.Diff[0]
	if c.Op != dashdiff.Removed || c.Kind != dashdiff.KindRow || c.Item != "entities: light.old_lamp" ||
		!strings.HasPrefix(c.Where, `views[1] "Kitchen"`) {
		t.Errorf("change %+v", c)
	}
	if doc.Details.Summary.Rows.Removed != 1 || doc.Details.Totals.After.Rows != 2 || !strings.HasPrefix(doc.Details.Base, "sha256:") {
		t.Errorf("details %+v", doc.Details)
	}
}

// The diff text rides under the token cap like any answer; --full lifts it,
// and a capped preview still ends by saying how to apply it.
func TestDashSavePreviewDiffIsCappedAndFullLiftsIt(t *testing.T) {
	views, edited := make([]string, 0, 60), make([]string, 0, 60)
	for i := range 60 {
		views = append(views, `{"title":"View `+string(rune('A'+i%26))+`","path":"v`+itoa(i)+`","cards":[{"type":"markdown","content":"x"}]}`)
		edited = append(edited, `{"title":"View `+string(rune('A'+i%26))+`","path":"v`+itoa(i)+`","cards":[]}`)
	}
	startDashSaveRig(t, `{"views":[`+strings.Join(views, ",")+`]}`)
	withDashSaveInput(t, `{"views":[`+strings.Join(edited, ",")+`]}`)

	dir, file := flagDir, flagDashFile
	// The runner resets these after a run, not before; a test before this one
	// that called a command directly may have left them set.
	flagFull, flagTokensMax, structuredOutput, helpRendered, capTrailer = false, 500, false, false, nil
	run := func(extra ...string) (string, error) {
		var b bytes.Buffer
		err := RunWithOutputContext(context.Background(), append([]string{"hactl", "--dir", dir, "dash", "save", "my-dash", "--file", file}, extra...), &b)
		return b.String(), err
	}
	capped, err := run()
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, capped)
	}
	if !strings.Contains(capped, "output capped") || !strings.Contains(capped, "--full") ||
		!strings.HasSuffix(strings.TrimSpace(capped), "use --confirm to apply") {
		t.Errorf("capped preview:\n%s", capped)
	}
	if !strings.Contains(capped, "summary:      views: 60 changed; cards: 60 removed") {
		t.Errorf("the summary above the diff must count everything:\n%s", capped)
	}
	full, err := run("--full")
	if err != nil {
		t.Fatalf("preview --full: %v", err)
	}
	if strings.Contains(full, "output capped") || strings.Count(full, "- cards[0] (markdown)") != 60 {
		t.Errorf("--full did not show the whole diff:\n%s", full)
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func TestDashSaveBaseMatchingPassesAndStaleIsRefused(t *testing.T) {
	for _, confirm := range []bool{false, true} {
		rig := startDashSaveRig(t, dashSaveStored)
		readBase := rig.hash(t)
		withDashBoolFlag(t, &flagDashConfirm, confirm)
		withDashSaveInput(t, dashSaveEdited)
		withDashBase(t, readBase)

		// Someone saves in between the read and this save.
		rig.set(t, `{"views":[{"title":"Changed in the UI","path":"home"}]}`)
		var buf bytes.Buffer
		err := runDashSave(context.Background(), &buf, "my-dash")
		if err == nil || !strings.Contains(err.Error(), "the stored config changed since the read --base names") ||
			!strings.Contains(err.Error(), readBase) || !strings.Contains(err.Error(), rig.hash(t)) {
			t.Fatalf("confirm=%v: want a stale refusal naming both hashes, got %v\n%s", confirm, err, buf.String())
		}
		if n := rig.ts.commandCount("lovelace/config/save"); n != 0 {
			t.Errorf("confirm=%v: a stale save sent %d save(s)", confirm, n)
		}

		// With the current base the same save goes ahead.
		withDashBase(t, strings.TrimPrefix(rig.hash(t), "sha256:")) // bare hex works too
		buf.Reset()
		if err := runDashSave(context.Background(), &buf, "my-dash"); err != nil {
			t.Fatalf("confirm=%v: matching base refused: %v", confirm, err)
		}
		if !strings.Contains(buf.String(), "ok (the stored config still hashes to --base)") {
			t.Errorf("confirm=%v: output lacks the stale check:\n%s", confirm, buf.String())
		}
		if strings.Contains(buf.String(), "no stale check ran") {
			t.Errorf("confirm=%v: a save with --base warned that none ran:\n%s", confirm, buf.String())
		}
	}
}

func TestDashSaveBaseRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		stored, base, want string
	}{
		"malformed":         {dashSaveStored, "sha256:abc", "is not a base hash"},
		"nothing stored":    {"", "sha256:" + strings.Repeat("0", 64), "holds no config for it"},
		"wrong algorithm":   {dashSaveStored, "md5:" + strings.Repeat("0", 64), "is not a base hash"},
		"a different base":  {dashSaveStored, "sha256:" + strings.Repeat("0", 64), "changed since the read"},
	} {
		t.Run(name, func(t *testing.T) {
			rig := startDashSaveRig(t, tc.stored)
			withDashBoolFlag(t, &flagDashConfirm, false)
			withDashSaveInput(t, dashSaveEdited)
			withDashBase(t, tc.base)
			var buf bytes.Buffer
			err := runDashSave(context.Background(), &buf, "my-dash")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v\n%s", tc.want, err, buf.String())
			}
			if n := rig.ts.commandCount("lovelace/config/save"); n != 0 {
				t.Errorf("sent %d save(s)", n)
			}
		})
	}
}

// A JSON value that is not an object is not a dashboard config: refused in
// the preview, before anything is read or planned.
func TestDashSaveRefusesANonObject(t *testing.T) {
	for _, body := range []string{`[]`, `"views"`, `42`, `null`, `[{"views":[]}]`} {
		rig := startDashSaveRig(t, dashSaveStored)
		withDashBoolFlag(t, &flagDashConfirm, false)
		withDashSaveInput(t, body)
		var buf bytes.Buffer
		err := runDashSave(context.Background(), &buf, "my-dash")
		if err == nil || !strings.Contains(err.Error(), "not a dashboard config") {
			t.Fatalf("%s: want a refusal, got %v\n%s", body, err, buf.String())
		}
		if n := rig.ts.commandCount("lovelace/dashboards/list"); n != 0 {
			t.Errorf("%s: the refusal came after reading the instance", body)
		}
	}
}

func TestDashSaveConfirmReadsTheSaveBack(t *testing.T) {
	rig := startDashSaveRig(t, dashSaveStored)
	withDashBoolFlag(t, &flagDashConfirm, true)
	withDashSaveInput(t, dashSaveEdited)

	var buf bytes.Buffer
	if err := runDashSave(context.Background(), &buf, "my-dash"); err != nil {
		t.Fatalf("save: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"saved dashboard config for my-dash",
		"summary:     views: 1 changed; cards: 1 changed; entities rows: 1 removed",
		"readback:    ok",
		"base:        " + rig.hash(t),
		"warning: no stale check ran",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}

	// HA (or anything) storing something other than what was sent is a
	// warning, never a silent pass.
	rig.tamper = func(v any) any {
		m, _ := v.(map[string]any)
		m["title"] = "changed on the way in"
		return m
	}
	withDashSaveInput(t, dashSaveStored)
	buf.Reset()
	if err := runDashSave(context.Background(), &buf, "my-dash"); err != nil {
		t.Fatalf("save: %v", err)
	}
	if !strings.Contains(buf.String(), "warning: Home Assistant holds a config different from the one sent") ||
		strings.Contains(buf.String(), "readback:    ok") {
		t.Errorf("a mismatched read-back was not reported:\n%s", buf.String())
	}
}

func TestDashShowPrintsTheBaseOnStderr(t *testing.T) {
	rig := startDashSaveRig(t, dashSaveStored)
	withDashBoolFlag(t, &flagDashRaw, true)
	t.Cleanup(func() { structuredOutput = false }) // --raw marks it; only the runner resets it
	var out, errOut bytes.Buffer
	ctx := mcpserver.WithStderr(context.Background(), &errOut)
	if err := runDashShow(ctx, &out, "my-dash"); err != nil {
		t.Fatalf("show: %v", err)
	}
	if got, want := errOut.String(), "# base: "+rig.hash(t)+"\n"; got != want {
		t.Errorf("stderr %q, want %q", got, want)
	}
	if !json.Valid(out.Bytes()) {
		t.Errorf("stdout is not pure JSON under --raw:\n%s", out.String())
	}
	if strings.Contains(out.String(), "base") {
		t.Errorf("the base leaked onto stdout:\n%s", out.String())
	}
}
