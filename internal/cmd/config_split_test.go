package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fileRig is a fake companion that holds config files: config split, write and
// restore change them, and a wrong base_sha256 is its 409, as the real one's.
type fileRig struct {
	ts *cmdTestServer

	mu       sync.Mutex
	files    map[string]string
	backups  map[string]string
	requests []string
	oldPut   bool                // answer the PUT dry run without a sha, as before v2026.12.4
	damage   func(*fileRig)      // runs after a confirmed write
	refuse   map[string]rigError // "<route>" → status, message
}

const (
	grownConfig = "default_config:\n\nsensor:   # mine\n  # roof\n  - platform: a\n\nlogger: !include logger.yaml\n"
	splitConfig = "default_config:\n\nsensor: !include sensor.yaml # mine\n\nlogger: !include logger.yaml\n"
	movedSensor = "# roof\n- platform: a\n"
	oldBackup   = "configuration.yaml.bak.20261223T101500Z"
)

func newFileRig(t *testing.T) *fileRig {
	t.Helper()
	r := &fileRig{
		files:   map[string]string{"configuration.yaml": grownConfig},
		backups: map[string]string{oldBackup: "default_config:\n"},
		refuse:  map[string]rigError{},
	}
	r.ts = startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/v1/config/file":            r.serve(r.file),
		"/v1/config/split":           r.serve(r.split),
		"/v1/config/backups":         r.serve(r.listBackups),
		"/v1/config/backups/restore": r.serve(r.restore),
	})
	pointAtCompanion(t, r.ts)
	return r
}

type rigError struct {
	status int
	msg    string
}

func (r *fileRig) serve(h func(*http.Request, map[string]any) (any, *rigError)) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		raw, _ := io.ReadAll(req.Body)
		body := map[string]any{"_raw": string(raw)}
		_ = json.Unmarshal(raw, &body)
		confirmed := body["dry_run"] == false || req.URL.Query().Get("dry_run") == "false"
		r.requests = append(r.requests, fmt.Sprintf("%s %s confirmed=%v", req.Method, strings.TrimPrefix(req.URL.Path, "/v1/config/"), confirmed))
		if f, ok := r.refuse[req.Method+" "+req.URL.Path]; ok {
			companionRefusal(w, f.status, f.msg)
			return
		}
		out, fail := h(req, body)
		if fail != nil {
			companionRefusal(w, fail.status, fail.msg)
			return
		}
		if confirmed && r.damage != nil {
			r.damage(r)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}
}

func (r *fileRig) sha(path string) string {
	text, ok := r.files[path]
	if !ok {
		return "none"
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func (r *fileRig) stale(path string, base any) *rigError {
	if s, _ := base.(string); s != "" && s != r.sha(path) {
		return &rigError{http.StatusConflict, path + " changed since the preview; nothing was written. Preview it again."}
	}
	return nil
}

func rigDiff(old, text string) string {
	if old == text {
		return ""
	}
	return "--- a\n+++ b\n-" + strings.ReplaceAll(old, "\n", "|") + "\n+" + strings.ReplaceAll(text, "\n", "|") + "\n"
}

func (r *fileRig) file(req *http.Request, body map[string]any) (any, *rigError) {
	q := req.URL.Query()
	path := q.Get("path")
	if req.Method == http.MethodGet {
		text, ok := r.files[path]
		if !ok {
			return nil, &rigError{http.StatusNotFound, "File not found: " + path}
		}
		return map[string]any{"path": path, "content": text}, nil
	}
	if fail := r.stale(path, q.Get("base_sha256")); fail != nil {
		return nil, fail
	}
	text, _ := body["_raw"].(string)
	if q.Get("dry_run") != "false" {
		out := map[string]any{"status": "dry_run", "diff": rigDiff(r.files[path], text)}
		if !r.oldPut {
			out["base_sha256"] = r.sha(path)
		}
		return out, nil
	}
	out := map[string]any{"status": "applied", "validated": true}
	if _, there := r.files[path]; there {
		out["backup"] = "new.bak"
	}
	r.files[path] = text
	return out, nil
}

func (r *fileRig) split(req *http.Request, body map[string]any) (any, *rigError) {
	if req.Method == http.MethodGet {
		return map[string]any{
			"path": "configuration.yaml", "lines": 7, "duplicates": []string{"light"},
			"blocks": []map[string]any{
				{"key": "default_config", "line": 1, "lines": 1, "target": nil, "recommended": false, "reason": "nothing below it"},
				{"key": "sensor", "line": 3, "lines": 3, "target": "sensor.yaml", "recommended": true, "reason": nil},
			},
		}, nil
	}
	if fail := r.stale("configuration.yaml", body["base_sha256"]); fail != nil {
		return nil, fail
	}
	to, _ := body["to"].(string)
	out := map[string]any{
		"status": "dry_run", "path": "configuration.yaml", "key": body["key"], "target": to,
		"include": "sensor: !include " + to + " # mine", "lines": []int{3, 5}, "moved": movedSensor,
		"lines_before": 7, "lines_after": 5, "loaded": true, "base_sha256": r.sha("configuration.yaml"),
	}
	if body["dry_run"] == false {
		r.files[to] = movedSensor
		r.files["configuration.yaml"] = strings.Replace(splitConfig, "sensor.yaml", to, 1)
		out["status"], out["validated"], out["backup"] = "split", true, "new.bak"
	}
	return out, nil
}

func (r *fileRig) listBackups(*http.Request, map[string]any) (any, *rigError) {
	rows := make([]map[string]any, 0, len(r.backups))
	for name, text := range r.backups {
		rows = append(rows, map[string]any{"name": name, "bytes": len(text)})
	}
	return map[string]any{"path": "configuration.yaml", "backups": rows}, nil
}

func (r *fileRig) restore(_ *http.Request, body map[string]any) (any, *rigError) {
	path, name := fmt.Sprint(body["path"]), fmt.Sprint(body["backup"])
	text, ok := r.backups[name]
	if !ok {
		return nil, &rigError{http.StatusNotFound, path + " has no backup " + name}
	}
	if fail := r.stale(path, body["base_sha256"]); fail != nil {
		return nil, fail
	}
	if body["dry_run"] != false {
		return map[string]any{
			"status": "dry_run", "path": path, "backup": name, "diff": rigDiff(r.files[path], text), "base_sha256": r.sha(path),
		}, nil
	}
	r.files[path] = text
	return map[string]any{"status": "restored", "path": path, "backup": name, "replaced": "new.bak", "validated": true}, nil
}

func (r *fileRig) edit(path, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files[path] = text
}

func (r *fileRig) text(path string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.files[path]
}

// writes are the confirmed requests the rig received.
func (r *fileRig) writes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, s := range r.requests {
		if strings.HasSuffix(s, "confirmed=true") {
			n++
		}
	}
	return n
}

func (r *fileRig) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return runPolicyCLI(t, r.ts.dir, append([]string{"config"}, args...)...)
}

func (r *fileRig) details(t *testing.T, args ...string) map[string]any {
	t.Helper()
	out, err := r.run(t, append(args, "--json")...)
	if err != nil {
		t.Fatalf("%q: %v\n%s", args, err, out)
	}
	var doc struct {
		Details map[string]any `json:"details"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("%q: %v\n%s", args, err, out)
	}
	return doc.Details
}

// localYAML is a local file holding "a: 1".
func localYAML(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "new.yaml")
	if err := os.WriteFile(p, []byte("a: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func wantLines(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("no %q in:\n%s", w, out)
		}
	}
}

func TestConfigSplitListsTheBlocks(t *testing.T) {
	r := newFileRig(t)
	out, err := r.run(t, "split", "configuration.yaml")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantLines(t, out, "configuration.yaml: 7 lines, 2 blocks", "warning: light: is there more than once", "nothing below it", "sensor.yaml")
	out, err = r.run(t, "split", "configuration.yaml", "--json")
	var doc struct {
		Blocks     []map[string]any `json:"blocks"`
		Duplicates []string         `json:"duplicates"`
	}
	if err != nil || json.Unmarshal([]byte(out), &doc) != nil || len(doc.Blocks) != 2 || !slices.Equal(doc.Duplicates, []string{"light"}) {
		t.Errorf("--json: %v\n%s", err, out)
	}
}

func TestConfigSplitPreviewAndConfirm(t *testing.T) {
	r := newFileRig(t)
	out, err := r.run(t, "split", "configuration.yaml", "sensor")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantLines(t, out, "target:       sensor.yaml", "3–5", "+# roof\n", "+- platform: a\n", "nothing was written")
	if r.writes() != 0 || r.text("configuration.yaml") != grownConfig {
		t.Fatal("the dry run wrote")
	}
	d := r.details(t, "split", "configuration.yaml", "sensor", "--to", "yaml/s.yaml")
	if d["target"] != "yaml/s.yaml" || d["content"] != movedSensor {
		t.Errorf("--to preview = %v", d)
	}
	d = r.details(t, "split", "configuration.yaml", "sensor", "--confirm")
	if d["target"] != "sensor.yaml" || d["read_back"] != "ok" || d["validated"] != true || d["backup"] != ".hactl_backups/new.bak" {
		t.Errorf("result = %v", d)
	}
	if r.writes() != 1 || r.text("configuration.yaml") != splitConfig || r.text("sensor.yaml") != movedSensor {
		t.Errorf("%d writes, files %q", r.writes(), r.files)
	}
}

func TestConfigSplitRefusals(t *testing.T) {
	r := newFileRig(t)
	for _, tc := range []struct {
		want string
		args []string
	}{
		{"nope is not a top-level key of configuration.yaml", []string{"split", "configuration.yaml", "nope"}},
		{"default_config in configuration.yaml stays where it is: nothing below it", []string{"split", "configuration.yaml", "default_config"}},
		{"name the block to move", []string{"split", "configuration.yaml", "--confirm"}},
		{"name the block to move", []string{"split", "configuration.yaml", "--to", "x.yaml"}},
	} {
		if out, err := r.run(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q\n%s", tc.args, err, tc.want, out)
		}
	}
	r.refuse["POST /v1/config/split"] = rigError{http.StatusConflict, "there.yaml already exists (Home Assistant does not load it)"}
	for _, extra := range [][]string{nil, {"--confirm"}} {
		_, err := r.run(t, append([]string{"split", "configuration.yaml", "sensor", "--to", "there.yaml"}, extra...)...)
		if err == nil || !strings.Contains(err.Error(), "there.yaml already exists (Home Assistant does not load it)") {
			t.Errorf("%v: the companion's reason is not passed through: %v", extra, err)
		}
	}
	if r.writes() != 0 {
		t.Errorf("%d confirmed requests after a refused dry run", r.writes())
	}
}

func TestConfigWritePreviewAndConfirm(t *testing.T) {
	r := newFileRig(t)
	file := localYAML(t)
	args := []string{"write", "configuration.yaml", "-f", file}
	confirm := []string{"write", "configuration.yaml", "-f", file, "--confirm"}
	out, err := r.run(t, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantLines(t, out, "+a: 1|", "nothing was written")
	if r.writes() != 0 {
		t.Fatal("the dry run wrote")
	}
	d := r.details(t, confirm...)
	if d["new_file"] != false || d["read_back"] != "ok" || d["backup"] != ".hactl_backups/new.bak" || r.text("configuration.yaml") != "a: 1\n" || r.writes() != 1 {
		t.Errorf("%d writes, result = %v", r.writes(), d)
	}
	if out, err = r.run(t, args...); err != nil || !strings.Contains(out, "no change: the file holds this text already") {
		t.Errorf("the same text again: %v\n%s", err, out)
	}
	d = r.details(t, "write", "packages/new.yaml", "--file", file, "--confirm")
	if _, has := d["backup"]; has || d["new_file"] != true || r.text("packages/new.yaml") != "a: 1\n" {
		t.Errorf("a new file: %v", d)
	}
}

// TestConfirmedConfigWriteUsesItsPreviewsSha (D-407): the file changes between
// the preview and --confirm, and every one of the three commands leaves the
// change alone. A new preview clears the way.
func TestConfirmedConfigWriteUsesItsPreviewsSha(t *testing.T) {
	r := newFileRig(t)
	const edited = grownConfig + "edited: 1\n"
	for _, args := range [][]string{
		{"split", "configuration.yaml", "sensor"},
		{"write", "configuration.yaml", "-f", localYAML(t)},
		{"restore", "configuration.yaml", "--backup", oldBackup},
	} {
		r.edit("configuration.yaml", grownConfig)
		if out, err := r.run(t, args...); err != nil {
			t.Fatalf("%q: %v\n%s", args, err, out)
		}
		r.edit("configuration.yaml", edited)
		_, err := r.run(t, append(args, "--confirm")...)
		if err == nil || !strings.Contains(err.Error(), "changed since the preview; nothing was written") || strings.Contains(err.Error(), "may have happened") {
			t.Errorf("%q: %v, want the 409", args, err)
		}
		if got := r.text("configuration.yaml"); got != edited {
			t.Errorf("%q overwrote the edit: %q", args, got)
		}
		if out, err := r.run(t, args...); err != nil {
			t.Fatalf("%q: %v\n%s", args, err, out)
		}
		if out, err := r.run(t, append(args, "--confirm")...); err != nil {
			t.Errorf("%q after a new preview: %v\n%s", args, err, out)
		}
	}
}

func TestConfigWriteRefusals(t *testing.T) {
	r := newFileRig(t)
	file := localYAML(t)
	if _, err := r.run(t, "write", "configuration.yaml"); err == nil || !strings.Contains(err.Error(), "-f <local.yaml> is required") {
		t.Errorf("no -f: %v", err)
	}
	if _, err := r.run(t, "write", "configuration.yaml", "-f", file+".gone"); err == nil {
		t.Error("a local file that does not exist was accepted")
	}
	r.oldPut = true
	if _, err := r.run(t, "write", "configuration.yaml", "-f", file, "--confirm"); err == nil || !strings.Contains(err.Error(), "needs hactl-companion v2026.12.4 or later") {
		t.Errorf("a companion that answers no sha: %v", err)
	}
	r.oldPut = false
	r.refuse["PUT /v1/config/file"] = rigError{http.StatusBadRequest, "Invalid YAML: line 1"}
	if _, err := r.run(t, "write", "configuration.yaml", "-f", file); err == nil || !strings.Contains(err.Error(), "Invalid YAML: line 1") {
		t.Errorf("the companion's reason is not passed through: %v", err)
	}
	r.refuse = map[string]rigError{"GET /v1/config/split": {http.StatusNotFound, "404: Not Found"}, "GET /v1/config/backups": {http.StatusNotFound, "404: Not Found"}}
	for _, args := range [][]string{{"split", "configuration.yaml"}, {"split", "configuration.yaml", "sensor"}, {"restore", "configuration.yaml"}} {
		if _, err := r.run(t, args...); err == nil || !strings.Contains(err.Error(), "needs hactl-companion v2026.12.4 or later") {
			t.Errorf("%q against an old companion: %v", args, err)
		}
	}
	if r.writes() != 0 {
		t.Errorf("%d writes", r.writes())
	}
}

func TestConfigRestorePreviewAndConfirm(t *testing.T) {
	r := newFileRig(t)
	out, err := r.run(t, "restore", "configuration.yaml")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantLines(t, out, oldBackup)
	args := []string{"restore", "configuration.yaml", "--backup", oldBackup}
	confirm := []string{"restore", "configuration.yaml", "--backup", oldBackup, "--confirm"}
	if d := r.details(t, args...); d["from_backup"] != oldBackup || d["diff_text"] == "" || r.writes() != 0 {
		t.Errorf("%d writes, plan = %v", r.writes(), d)
	}
	d := r.details(t, confirm...)
	if d["from_backup"] != oldBackup || d["backup"] != ".hactl_backups/new.bak" || d["read_back"] != "ok" || r.text("configuration.yaml") != "default_config:\n" {
		t.Errorf("result = %v", d)
	}
}

func TestConfigRestoreRefusals(t *testing.T) {
	r := newFileRig(t)
	if _, err := r.run(t, "restore", "configuration.yaml", "--confirm"); err == nil || !strings.Contains(err.Error(), "name the backup with --backup") {
		t.Errorf("--confirm without a backup: %v", err)
	}
	if _, err := r.run(t, "restore", "configuration.yaml", "--backup", "nope"); err == nil || !strings.Contains(err.Error(), "configuration.yaml has no backup nope") {
		t.Errorf("an unknown backup: %v", err)
	}
}

// TestConfigFileWriteReadBackDisagreementWarns: a file that does not hold what
// the write answered is a warning and exit 1, for each of the three.
func TestConfigFileWriteReadBackDisagreementWarns(t *testing.T) {
	r := newFileRig(t)
	r.damage = func(r *fileRig) { r.files["configuration.yaml"] = "lost: 1\n" }
	for _, args := range [][]string{
		{"split", "configuration.yaml", "sensor"},
		{"write", "configuration.yaml", "-f", localYAML(t)},
		{"restore", "configuration.yaml", "--backup", oldBackup},
	} {
		out, err := r.run(t, append(args, "--confirm")...)
		if err == nil || !strings.Contains(err.Error(), "the read-back is differs") || !strings.Contains(out, "warning: ") {
			t.Errorf("%q: %v\n%s", args, err, out)
		}
	}
}

// TestConfigFileWritesRefusedByTheirPlan (D-408): a deny on one automation
// refuses a whole-file write and leaves split usable; hactl/ is refused under
// every profile; a denied new file refuses the split. Nothing is written.
func TestConfigFileWritesRefusedByTheirPlan(t *testing.T) {
	r := newFileRig(t)
	file := localYAML(t)
	write := []string{"config", "write", "configuration.yaml", "-f", file}
	restore := []string{"config", "restore", "configuration.yaml", "--backup", oldBackup}
	split := []string{"config", "split", "configuration.yaml", "sensor"}
	for _, tc := range []struct {
		rules, want string
		args        []string
	}{
		{"    deny:\n      \"automation:door\": [edit]\n", `deny "automation:door" [edit]`, write},
		{"    deny:\n      \"automation:door\": [edit]\n", `deny "automation:door" [edit]`, restore},
		{"    deny:\n      \"file:sensor.yaml\": [create]\n", `deny "file:sensor.yaml" [create]`, split},
		{"    allow:\n      \"file:hactl/**\": [edit, create]\n", `built-in: deny "file:hactl/**"`, []string{"config", "write", "hactl/n.yaml", "-f", file}},
		{"    allow:\n      \"file:hactl/**\": [edit, create]\n", `built-in: deny "file:hactl/**"`, append(slices.Clone(split), "--to", "hactl/n.yaml")},
		{"    deny:\n      \"file:packages/**\": [create]\n", `deny "file:packages/**" [create]`, []string{"config", "write", "packages/new.yaml", "-f", file}},
	} {
		writePolicyFile(t, r.ts.dir, agentPolicy(tc.rules))
		for _, extra := range [][]string{nil, {"--confirm"}} {
			out, err := runPolicyCLI(t, r.ts.dir, append(slices.Clone(tc.args), extra...)...)
			if cliExitCode(err) != 1 || !strings.Contains(out+fmt.Sprint(err), tc.want) {
				t.Errorf("%q %v: %v, want %q\n%s", tc.args, extra, err, tc.want, out)
			}
		}
	}
	if r.writes() != 0 {
		t.Fatalf("%d writes under a denying policy", r.writes())
	}
	writePolicyFile(t, r.ts.dir, agentPolicy("    deny:\n      \"automation:door\": [edit]\n"))
	if out, err := runPolicyCLI(t, r.ts.dir, append(split, "--confirm")...); err != nil {
		t.Errorf("split under a deny on editing one automation: %v\n%s", err, out)
	}
}

func init() {
	for name, args := range map[string][]string{
		"config split":   {"config", "split", "configuration.yaml", "sensor", "--confirm"},
		"config restore": {"config", "restore", "configuration.yaml", "--backup", oldBackup, "--confirm"},
	} {
		confirmedCoverageCases = append(confirmedCoverageCases, confirmedCoverageCase{
			name:  name,
			start: func(t *testing.T) (string, []string) { t.Helper(); return newFileRig(t).ts.dir, args },
		})
	}
	confirmedCoverageCases = append(confirmedCoverageCases, confirmedCoverageCase{
		name: "config write",
		start: func(t *testing.T) (string, []string) {
			t.Helper()
			return newFileRig(t).ts.dir, []string{"config", "write", "packages/new.yaml", "-f", localYAML(t), "--confirm"}
		},
	})
}
