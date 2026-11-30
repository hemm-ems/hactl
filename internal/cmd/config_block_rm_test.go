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

// blockRig is a fake companion for `config block-rm`: DELETE /v1/config/block
// answers from a table keyed by the YAML address, and GET /v1/config/file
// serves the files' raw text, which a confirmed removal cuts as the companion
// does. Every request is recorded as "<method> <route> <arg>".
type blockRig struct {
	ts      *cmdTestServer
	answers map[string]blockAnswer

	mu       sync.Mutex
	files    map[string]string
	requests []string
}

type blockAnswer struct {
	path     string
	domain   *string
	loaded   bool
	lines    [2]int
	comments int
	orphaned []string
	// status and body, when set, are the companion's refusal of the dry run
	// and the removal alike; applyStatus is the removal's own.
	status      int
	body        string
	applyStatus int
	applyBody   string
	// after, when set, is the file's text after the removal instead of the cut.
	after *string
	// editFirst, when set, replaces the file before the removal answers (a
	// change between hactl's read and the removal).
	editFirst *string
}

const blockGarden = `# garden
shell_command:
  water: echo water
  # replaced by the backup add-on
  old_backup: >-
    rsync -a /config /backup
sensor: !include sensors.yaml
`

func newBlockRig(t *testing.T, files map[string]string, answers map[string]blockAnswer) *blockRig {
	t.Helper()
	r := &blockRig{files: files, answers: answers}
	r.ts = startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/v1/config/block": r.block,
		"/v1/config/file":  r.file,
	})
	pointAtCompanion(t, r.ts)
	return r
}

func (r *blockRig) record(s string) {
	r.mu.Lock()
	r.requests = append(r.requests, s)
	r.mu.Unlock()
}

func (r *blockRig) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

func (r *blockRig) removals() []string {
	var out []string
	for _, s := range r.got() {
		if strings.HasPrefix(s, "DELETE ") && strings.HasSuffix(s, "dry_run=false") {
			out = append(out, s)
		}
	}
	return out
}

func cutLines(text string, first, last int) (removed, rest string) {
	lines := strings.SplitAfter(text, "\n")
	return strings.Join(lines[first-1:last], ""), strings.Join(lines[:first-1], "") + strings.Join(lines[last:], "")
}

func (r *blockRig) block(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	key := q.Get("key")
	dry := q.Get("dry_run") != "false"
	r.record(fmt.Sprintf("%s config/block %s %s dry_run=%v", req.Method, q.Get("path"), key, dry))
	if req.Method != http.MethodDelete {
		http.Error(w, "unexpected request", http.StatusMethodNotAllowed)
		return
	}
	a, ok := r.answers[key]
	switch {
	case !ok:
		companionRefusal(w, http.StatusNotFound, key+" is not in "+q.Get("path"))
		return
	case a.status != 0:
		companionRefusal(w, a.status, a.body)
		return
	case !dry && a.applyStatus != 0:
		companionRefusal(w, a.applyStatus, a.applyBody)
		return
	}
	r.mu.Lock()
	if !dry && a.editFirst != nil {
		r.files[a.path] = *a.editFirst
	}
	removed, rest := cutLines(r.files[a.path], a.lines[0], a.lines[1])
	if !dry {
		r.files[a.path] = rest
		if a.after != nil {
			r.files[a.path] = *a.after
		}
	}
	r.mu.Unlock()
	takes := "never by itself: Home Assistant does not load this file"
	if a.loaded {
		takes = "after a restart of Home Assistant or a reload of " + *a.domain
	}
	out := map[string]any{
		"status": "dry_run", "path": a.path, "key": key, "domain": a.domain, "loaded": a.loaded,
		"removed": removed, "lines": a.lines, "comments": a.comments, "orphaned": nonNilStrings(a.orphaned),
		"takes_effect": takes,
	}
	if !dry {
		out["status"], out["validated"], out["backup"] = "removed", a.loaded, "garden.yaml.bak.20261130T101500Z"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (r *blockRig) file(w http.ResponseWriter, req *http.Request) {
	p := req.URL.Query().Get("path")
	r.record("GET config/file " + p + " resolve=" + req.URL.Query().Get("resolve"))
	r.mu.Lock()
	text, ok := r.files[p]
	r.mu.Unlock()
	if !ok {
		companionRefusal(w, http.StatusNotFound, "File not found: "+p)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"path": p, "content": text})
}

func gardenRig(t *testing.T, extra map[string]blockAnswer) *blockRig {
	t.Helper()
	answers := map[string]blockAnswer{
		"shell_command.old_backup": {path: "packages/garden.yaml", domain: new("shell_command"), loaded: true, lines: [2]int{4, 6}, comments: 1},
		"sensor":                   {path: "packages/garden.yaml", domain: new("sensor"), loaded: true, lines: [2]int{7, 7}, orphaned: []string{"packages/sensors.yaml"}},
	}
	maps.Copy(answers, extra)
	return newBlockRig(t, map[string]string{"packages/garden.yaml": blockGarden}, answers)
}

// TestConfigBlockRmPreview (D-320): the dry run shows exactly what goes — the
// lines, each after a `-`, the comment count, the domain, what Home Assistant
// stops loading — writes nothing, and says so; --json carries the same as
// machine values.
func TestConfigBlockRmPreview(t *testing.T) {
	r := gardenRig(t, map[string]blockAnswer{
		"notes": {path: "notes/plain.yaml", lines: [2]int{1, 1}},
	})
	r.files["notes/plain.yaml"] = "notes: a\nother: b\n"
	out, err := runPolicyCLI(t, r.ts.dir, "config", "block-rm", "packages/garden.yaml", "shell_command.old_backup")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"dry-run: would remove a YAML node from a config file\n",
		"  path:         packages/garden.yaml\n",
		"  key:          shell_command.old_backup\n",
		"  domain:       shell_command\n",
		"  loaded:       true\n",
		"  lines:        4–6\n",
		"  comments:     1\n",
		"  removed:      3 lines\n    -  # replaced by the backup add-on\n    -  old_backup: >-\n    -    rsync -a /config /backup\n",
		"  orphaned:     none\n",
		"  validation:   check_config before and after the write — a new error or warning line restores the backup\n",
		"  takes_effect: after a restart of Home Assistant or a reload of shell_command\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	if lastLine(out) != "nothing was written; use --confirm to remove it" {
		t.Errorf("hint: %q", lastLine(out))
	}

	out, err = runPolicyCLI(t, r.ts.dir, "config", "block-rm", "packages/garden.yaml", "sensor")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"  lines:        7\n", "  removed:      1 line\n    -sensor: !include sensors.yaml\n", "  orphaned:     packages/sensors.yaml\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}

	out, err = runPolicyCLI(t, r.ts.dir, "config", "block-rm", "notes/plain.yaml", "notes", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	m := decodeObject(t, out)
	wantField(t, "json", m, "dry_run", true)
	d, _ := m["details"].(map[string]any)
	requireKeys(t, "details", d, "path", "key", "domain", "loaded", "lines", "comments", "removed", "orphaned", "validation", "takes_effect")
	if d["domain"] != nil || d["loaded"] != false || fmt.Sprint(d["lines"]) != "[1 1]" || d["removed"] != "notes: a\n" ||
		fmt.Sprint(d["orphaned"]) != "[]" || d["takes_effect"] != "never by itself: Home Assistant does not load this file" {
		t.Errorf("details = %v", d)
	}
	if !strings.HasPrefix(fmt.Sprint(d["validation"]), "none — Home Assistant does not load notes/plain.yaml") {
		t.Errorf("validation = %v", d["validation"])
	}
	if got := r.removals(); len(got) != 0 {
		t.Errorf("a preview removed: %q", got)
	}
	if r.files["packages/garden.yaml"] != blockGarden {
		t.Errorf("a preview changed the file")
	}
}

// TestConfigBlockRmConfirmReadsBack (D-320, H-12): the confirmed run reads
// the file raw, sends the removal once with no dry run first, and reads the
// file back: it must be the text before without the removed lines. An
// orphaned file names config rm.
func TestConfigBlockRmConfirmReadsBack(t *testing.T) {
	r := gardenRig(t, nil)
	out, err := runPolicyCLI(t, r.ts.dir, "config", "block-rm", "packages/garden.yaml", "shell_command.old_backup", "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := "removed shell_command.old_backup from packages/garden.yaml (lines 4–6, 1 comment)\n" +
		"validated: yes — check_config found no new error or warning line\n" +
		"backup: packages/.hactl_backups/garden.yaml.bak.20261130T101500Z\n" +
		"takes effect: after a restart of Home Assistant or a reload of shell_command\n" +
		"read back: packages/garden.yaml holds its text before, without the removed lines\n"
	if out != want {
		t.Errorf("result\n got: %q\nwant: %q", out, want)
	}
	wantReqs := []string{
		"GET config/file packages/garden.yaml resolve=false",
		"DELETE config/block packages/garden.yaml shell_command.old_backup dry_run=false",
		"GET config/file packages/garden.yaml resolve=false",
	}
	if got := r.got(); !slices.Equal(got, wantReqs) {
		t.Errorf("requests = %q\nwant       %q", got, wantReqs)
	}

	r = gardenRig(t, nil)
	out, err = runPolicyCLI(t, r.ts.dir, "config", "block-rm", "packages/garden.yaml", "sensor", "--confirm", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	m := decodeObject(t, out)
	wantField(t, "json", m, "ok", true)
	d, _ := m["details"].(map[string]any)
	requireKeys(t, "details", d, "path", "key", "domain", "loaded", "lines", "comments", "removed", "orphaned", "validation",
		"takes_effect", "validated", "backup", "read_back")
	if d["read_back"] != "ok" || d["validated"] != true || fmt.Sprint(d["orphaned"]) != "[packages/sensors.yaml]" {
		t.Errorf("details = %v", d)
	}

	r = gardenRig(t, nil)
	out, err = runPolicyCLI(t, r.ts.dir, "config", "block-rm", "packages/garden.yaml", "sensor", "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "orphaned: packages/sensors.yaml — Home Assistant no longer loads it; remove it with: hactl config rm packages/sensors.yaml\n") ||
		!strings.Contains(out, "(lines 7)") {
		t.Errorf("result lacks the orphan line or the single line:\n%s", out)
	}
}

// TestConfigBlockRmReadBackDisagreementWarns (H-12): a file that does not
// read back as the text before without the removed lines, and a file that
// changed between hactl's read and the removal, are each a warning and exit 1.
func TestConfigBlockRmReadBackDisagreementWarns(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    blockAnswer
		want string
		read string
	}{
		{"differs", blockAnswer{after: new("mangled: true\n")},
			"warning: packages/garden.yaml does not hold its text before without the removed lines", "differs"},
		{"changed before", blockAnswer{editFirst: new("# someone else\n" + blockGarden)},
			"warning: packages/garden.yaml changed between hactl's read and the removal: lines 4–6 of the text read before are not the removed text", "changed_before"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := tc.a
			a.path, a.domain, a.loaded, a.lines, a.comments = "packages/garden.yaml", new("shell_command"), true, [2]int{4, 6}, 1
			// editFirst lands after hactl's read and before the cut, so the
			// removed lines 4–6 are not hactl's lines 4–6.
			r := gardenRig(t, map[string]blockAnswer{"shell_command.old_backup": a})
			out, err := runPolicyCLI(t, r.ts.dir, "config", "block-rm", "packages/garden.yaml", "shell_command.old_backup", "--confirm", "--json")
			if err == nil || cliExitCode(err) == 0 {
				t.Fatalf("exit 0, want 1:\n%s", out)
			}
			if !strings.Contains(err.Error(), "read-back is "+tc.read) {
				t.Errorf("error %q", err)
			}
			m := decodeObject(t, out)
			d, _ := m["details"].(map[string]any)
			if d["read_back"] != tc.read {
				t.Errorf("read_back = %v, want %s", d["read_back"], tc.read)
			}
			if !strings.Contains(fmt.Sprint(m["warnings"]), strings.TrimPrefix(tc.want, "warning: ")) {
				t.Errorf("warnings = %v, want %q", m["warnings"], tc.want)
			}
		})
	}
}

// TestConfigBlockRmPassesTheCompanionsRefusalThrough (D-320): the companion's
// refusals reach the caller verbatim with a non-zero exit, the envelope
// unwrapped, from the dry run and the confirmed run; a confirmed 5xx says the
// file may be written and where its backups are, and is sent once.
func TestConfigBlockRmPassesTheCompanionsRefusalThrough(t *testing.T) {
	const typed = "script.wake in scripts.yaml is, holds or lies inside script config Home Assistant loads (wake). Typed config has its own delete, which removes one script as one body: hactl script delete wake"
	const reformat = "reformatted would be needed: its parent is written in flow style ({...} or [...])"
	const hactl = "hactl/notes.yaml is in hactl/, hactl's own state, which is never edited (E-8)"
	const rollback = "Config validation failed: removing shell_command.water from packages/garden.yaml adds: Invalid config. Backup restored."
	const broken = "packages/garden.yaml could not be written (ENOSPC: No space left on device); the backup was restored"
	r := gardenRig(t, map[string]blockAnswer{
		"wake":                {status: http.StatusConflict, body: typed},
		"flow.a":              {status: http.StatusConflict, body: reformat},
		"a":                   {status: http.StatusConflict, body: hactl},
		"shell_command.water": {path: "packages/garden.yaml", domain: new("shell_command"), loaded: true, lines: [2]int{3, 3}, applyStatus: http.StatusBadRequest, applyBody: rollback},
		"sensor":              {path: "packages/garden.yaml", domain: new("sensor"), loaded: true, lines: [2]int{7, 7}, applyStatus: http.StatusInternalServerError, applyBody: broken},
	})
	r.files["scripts.yaml"] = "wake:\n  sequence: []\n"
	for _, tc := range []struct {
		file, key, want, notWant string
		confirm                  bool
	}{
		{"scripts.yaml", "wake", "409 Conflict: " + typed, "may have happened", false},
		{"scripts.yaml", "wake", "409 Conflict: " + typed, "may have happened", true},
		{"packages/garden.yaml", "flow.a", "409 Conflict: " + reformat, "", true},
		{"packages/garden.yaml", "nope", "404 Not Found: nope is not in packages/garden.yaml", "needs hactl-companion", false},
		{"packages/garden.yaml", "shell_command.water", "400 Bad Request: " + rollback, "may have happened", true},
		{"packages/garden.yaml", "sensor", "500 Internal Server Error: " + broken +
			" — the removal may have happened: check packages/garden.yaml and its backups in packages/.hactl_backups/ before running it again", "", true},
	} {
		args := []string{"config", "block-rm", tc.file, tc.key}
		if tc.confirm {
			args = append(args, "--confirm")
		}
		out, err := runPolicyCLI(t, r.ts.dir, args...)
		if err == nil || cliExitCode(err) == 0 {
			t.Errorf("%q: exit 0, want a refusal\n%s", args, out)
			continue
		}
		msg := err.Error()
		if !strings.Contains(msg, tc.want) || !strings.HasPrefix(msg, "config block-rm "+tc.file+": ") || strings.Contains(msg, `"error"`) ||
			(tc.notWant != "" && strings.Contains(msg, tc.notWant)) {
			t.Errorf("%q: error %q, want it to carry %q", args, msg, tc.want)
		}
	}
	// Without a profile nothing is checked locally (D-58): the companion's
	// own E-8 refusal is what the caller reads.
	out, err := runPolicyCLI(t, r.ts.dir, "config", "block-rm", "hactl/notes.yaml", "a", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "409 Conflict: "+hactl) {
		t.Errorf("hactl/ without a profile: %v\n%s", err, out)
	}
	if got := r.removals(); len(got) != 5 {
		t.Errorf("removals = %q, want one per confirmed run, never retried", got)
	}
}

// TestConfigBlockRmOldCompanion (D-322): a companion without the route
// answers aiohttp's own 405; that, and only that, names the update.
func TestConfigBlockRmOldCompanion(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/v1/config/block": func(w http.ResponseWriter, _ *http.Request) {
			companionRefusal(w, http.StatusMethodNotAllowed, "405: Method Not Allowed")
		},
		"/v1/config/file": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"path":"configuration.yaml","content":"a: 1\n"}`))
		},
	})
	pointAtCompanion(t, ts)
	for _, extra := range [][]string{nil, {"--confirm"}} {
		args := append([]string{"config", "block-rm", "configuration.yaml", "a"}, extra...)
		out, err := runPolicyCLI(t, ts.dir, args...)
		const want = "this companion does not serve DELETE /v1/config/block: it needs hactl-companion v2026.11.5 or later; update the add-on"
		if err == nil || err.Error() != want {
			t.Errorf("%q: error %v, want %q\n%s", args, err, want, out)
		}
	}
}

// TestConfigBlockRmRefusedByItsPlan (D-321, D-268): the plan is edit + read
// file:<file>, checked before anything is sent: a file in hactl/ is refused
// by the built-in deny even under an explicit allow, a deny on a block of the
// file holds the edit, and neither reaches the companion.
func TestConfigBlockRmRefusedByItsPlan(t *testing.T) {
	r := gardenRig(t, nil)
	writePolicyFile(t, r.ts.dir, agentPolicy("    allow:\n      \"file:hactl/**\": [edit]\n"))
	for _, extra := range [][]string{nil, {"--confirm"}} {
		args := append([]string{"config", "block-rm", "hactl/notes.yaml", "a"}, extra...)
		out, err := runPolicyCLI(t, r.ts.dir, args...)
		assertRefused(t, fmt.Sprint(args), out, err,
			`edit file:hactl/notes.yaml — built-in: deny "file:hactl/**" [control edit create delete] (hactl's own folder)`)
	}

	writePolicyFile(t, r.ts.dir, agentPolicy("    deny:\n      \"file:packages/garden.yaml/block/*\": [edit]\n"))
	out, err := runPolicyCLI(t, r.ts.dir, "config", "block-rm", "packages/garden.yaml", "shell_command.old_backup", "--confirm")
	if cliExitCode(err) != 1 || !strings.Contains(out+fmt.Sprint(err), `deny "file:packages/garden.yaml/block/*" [edit]`) {
		t.Errorf("a deny on a block of the file did not hold the edit: %v\n%s", err, out)
	}
	if got := r.got(); len(got) != 0 {
		t.Errorf("a refused plan reached the companion: %q", got)
	}

	writePolicyFile(t, r.ts.dir, policyAllowEverything)
	if out, err := runPolicyCLI(t, r.ts.dir, "config", "block-rm", "packages/garden.yaml", "shell_command.old_backup", "--confirm"); err != nil {
		t.Fatalf("allowed: %v\n%s", err, out)
	}
	if n := len(r.removals()); n != 1 {
		t.Errorf("removals = %d, want 1", n)
	}
}

// TestWithoutLines: the read-back's expectation is the text with its lines
// first..last cut, and only when those lines are the removed text.
func TestWithoutLines(t *testing.T) {
	text := "a\nb\nc\nd"
	for _, tc := range []struct {
		span    []int
		removed string
		want    string
		ok      bool
	}{
		{[]int{2, 3}, "b\nc\n", "a\nd", true},
		{[]int{4, 4}, "d", "a\nb\nc\n", true},
		{[]int{1, 1}, "x\n", "", false},
		{[]int{3, 5}, "c\nd", "", false},
		{[]int{0, 1}, "a\n", "", false},
		{[]int{2}, "b\n", "", false},
	} {
		got, ok := withoutLines(text, tc.span, tc.removed)
		if got != tc.want || ok != tc.ok {
			t.Errorf("withoutLines(%v, %q) = %q, %v; want %q, %v", tc.span, tc.removed, got, ok, tc.want, tc.ok)
		}
	}
}

func init() {
	confirmedCoverageCases = append(confirmedCoverageCases, confirmedCoverageCase{
		name: "config block-rm",
		start: func(t *testing.T) (string, []string) {
			t.Helper()
			r := gardenRig(t, nil)
			return r.ts.dir, []string{"config", "block-rm", "packages/garden.yaml", "shell_command.old_backup", "--confirm"}
		},
	})
}
