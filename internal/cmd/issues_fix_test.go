package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hemm-ems/hactl/internal/policy/enforce"
	"github.com/hemm-ems/hactl/internal/resolve"
)

// fakeRepairs answers the repairs registry, its texts and its fix flows as
// Home Assistant does (wire forms from TestOracleRepairFlow). Every issue is
// of domain "ks" unless it says otherwise; a flow's id is its issue_id.
type fakeRepairs struct {
	mu       sync.Mutex
	issues   []map[string]any
	requests []string // "<method> <path> <body>" to the fix endpoint
	// crash makes a step answer 502 instead of running.
	crash bool
}

func newFakeRepairs() *fakeRepairs {
	issue := func(domain, id string, fixable bool) map[string]any {
		return map[string]any{
			"domain": domain, "issue_id": id, "translation_key": id, "severity": "warning",
			"is_fixable": fixable, "ignored": false, "translation_placeholders": map[string]any{"thing": "Widget"},
		}
	}
	return &fakeRepairs{issues: []map[string]any{
		issue("ks", "bad_psu", true), issue("ks", "cold_tea", true), issue("ks", "unfixable", false),
		issue("ks", "ghost", true), issue("ks", "form", true), issue("ks", "stuck", true),
		issue("ks", "external", true), issue("ks", "silent", true), issue("ks", "handover", true),
		issue("ks", "twice", true), issue("other", "twice", true),
	}}
}

func (f *fakeRepairs) find(id string) map[string]any {
	for _, i := range f.issues {
		if i["issue_id"] == id {
			return i
		}
	}
	return nil
}

func (f *fakeRepairs) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *fakeRepairs) ws() map[string]any {
	return map[string]any{
		"repairs/list_issues": wsAnswer(func(map[string]any) any {
			f.mu.Lock()
			defer f.mu.Unlock()
			return map[string]any{"issues": slices.Clone(f.issues)}
		}),
		"repairs/ignore_issue": wsAnswer(func(cmd map[string]any) any {
			f.mu.Lock()
			defer f.mu.Unlock()
			id, _ := cmd["issue_id"].(string)
			f.find(id)["ignored"] = cmd["ignore"]
			return nil
		}),
		"frontend/get_translations": map[string]any{"resources": map[string]string{
			"component.ks.issues.bad_psu.title":                                   "The {thing} is broken",
			"component.ks.issues.bad_psu.fix_flow.step.confirm.description":       "Confirm the {thing} was replaced",
			"component.ks.issues.cold_tea.fix_flow.abort.not_tea_time":            "Cannot reheat the tea at this time",
			"component.ks.issues.unfixable.title":                                 "Not fixable",
			"component.ks.issues.unfixable.description":                           "Do it by hand.",
			"component.ks.issues.ghost.fix_flow.step.init.description":            "Remove or ignore {thing}?",
			"component.ks.issues.ghost.fix_flow.step.init.menu_options.confirm":   "Remove it",
			"component.ks.issues.ghost.fix_flow.step.init.menu_options.ignore":    "Ignore",
			"component.ks.issues.ghost.fix_flow.abort.issue_ignored":              "{thing} ignored.",
			"component.ks.issues.form.fix_flow.step.confirm.description":          "Which port?",
			"component.ks.issues.bad_psu_other.fix_flow.step.confirm.description": "a longer key is another issue's",
			"component.other.issues.bad_psu.fix_flow.step.confirm.description":    "another integration's",
			"component.ks.issues.external.fix_flow.step.external.description":     "Log in",
			"component.ks.issues.handover.fix_flow.step.confirm.description":      "Reconfigure",
			"component.ks.issues.stuck.fix_flow.step.confirm.description":         "Again",
		}},
	}
}

func (f *fakeRepairs) http() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"/api/repairs/issues/fix":  f.serve,
		"/api/repairs/issues/fix/": f.serve,
	}
}

func (f *fakeRepairs) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	f.requests = append(f.requests, r.Method+" "+strings.TrimPrefix(r.URL.Path, "/api/repairs/issues/fix")+" "+string(raw))
	if r.Method == http.MethodDelete {
		_, _ = io.WriteString(w, `{"message":"Flow aborted"}`)
		return
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	id, step := strings.CutPrefix(r.URL.Path, "/api/repairs/issues/fix/")
	if !step {
		id, _ = body["issue_id"].(string)
	} else if f.crash {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	answer := func(typ, rest string) {
		_, _ = fmt.Fprintf(w, `{"type":%q,"flow_id":%q,"handler":"ks"%s}`, typ, id, rest) //nolint:gosec // a test server echoing the id this test sent
	}
	form := func(schema string) {
		answer("form", `,"step_id":"confirm","data_schema":`+schema+`,"errors":null,"description_placeholders":null`)
	}
	fixed := func(rest string) {
		f.issues = slices.DeleteFunc(f.issues, func(i map[string]any) bool { return i["issue_id"] == id })
		answer("create_entry", rest)
	}
	switch {
	case id == "cold_tea":
		answer("abort", `,"reason":"not_tea_time","description_placeholders":null`)
	case id == "external":
		answer("external", `,"step_id":"external"`)
	case id == "ghost" && !step:
		answer("menu", `,"step_id":"init","menu_options":["confirm","ignore"],"description_placeholders":{"thing":"Gadget"}`)
	case id == "ghost" && body["next_step_id"] == "ignore":
		f.find(id)["ignored"] = true
		answer("abort", `,"reason":"issue_ignored","description_placeholders":{"thing":"Gadget"}`)
	case id == "form" && !step:
		form(`[{"name":"port","type":"integer","required":true}]`)
	case id == "form" && body["port"] == nil:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"errors":{"port":"required key not provided"}}`)
	case id == "stuck", !step:
		form(`[]`)
	case id == "handover":
		fixed(`,"next_flow":["options_flow","abc"]`)
	default:
		fixed("")
	}
}

func startRepairs(t *testing.T) (*fakeRepairs, *cmdTestServer) {
	t.Helper()
	f := newFakeRepairs()
	return f, startCmdServer(t, f.ws(), f.http())
}

func runIssuesCLI(t *testing.T, ts *cmdTestServer, args ...string) (string, error) {
	t.Helper()
	return runPolicyCLI(t, ts.dir, append([]string{"issues"}, args...)...)
}

func wantAll(t *testing.T, what, got string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Errorf("%s: missing %q in:\n%s", what, s, got)
		}
	}
}

// The preview shows Home Assistant's own words and starts nothing.
func TestIssuesFixPreviewStartsNoFlow(t *testing.T) {
	f, ts := startRepairs(t)
	out, err := runIssuesCLI(t, ts, "fix", "bad_psu")
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "preview", out, "dry-run: would fix repair issue", "The Widget is broken", "Confirm the Widget was replaced")
	if strings.Contains(out, "another") {
		t.Errorf("the preview shows another issue's text:\n%s", out)
	}
	out, err = runIssuesCLI(t, ts, "fix", "ghost", "--option", "confirm")
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "option preview", out, "Remove or ignore Widget?", "option confirm: Remove it")
	out, err = runIssuesCLI(t, ts, "fix", "silent")
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "preview without texts", out, "the integration does not say what its fix does")
	if sent := f.sent(); len(sent) != 0 {
		t.Errorf("a preview sent %v", sent)
	}
}

func TestIssuesFixConfirmWalksTheFlow(t *testing.T) {
	f, ts := startRepairs(t)
	out, err := runIssuesCLI(t, ts, "fix", "ks/bad_psu", "--confirm")
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "result", out, "fixed ks/bad_psu")
	want := []string{`POST  {"handler":"ks","issue_id":"bad_psu"}`, `POST /bad_psu {}`}
	if sent := f.sent(); !slices.Equal(sent, want) {
		t.Errorf("sent %q, want %q", sent, want)
	}
}

func TestIssuesFixTakesOnlyTheNamedOption(t *testing.T) {
	f, ts := startRepairs(t)
	out, err := runIssuesCLI(t, ts, "fix", "ghost", "--option", "ignore", "--confirm", "--json")
	if err != nil {
		t.Fatal(err)
	}
	d, _ := decodeObject(t, out)["details"].(map[string]any)
	if d["outcome"] != "ignored" || d["reason"] != "Gadget ignored." {
		t.Errorf("details = %v", d)
	}
	if sent := f.sent(); len(sent) != 2 || sent[1] != `POST /ghost {"next_step_id":"ignore"}` {
		t.Errorf("sent %q", sent)
	}
}

// Every refusal known before the start is the same with and without --confirm,
// and neither starts the fix (H-2).
func TestIssuesWritesRefuseAlikeInBothModes(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		is   error
		want []string
	}{
		{"unknown", []string{"fix", "bad_ps"}, resolve.ErrNotFound, []string{"did you mean", "bad_psu", "hactl issues --all"}},
		{"ambiguous", []string{"fix", "twice"}, resolve.ErrAmbiguous, []string{"ks/twice", "other/twice"}},
		{"not fixable", []string{"fix", "unfixable"}, nil, []string{"offers no fix", "Do it by hand.", "hactl issues ignore ks/unfixable"}},
		{"menu without option", []string{"fix", "ghost"}, nil, []string{"asks for a choice", "Remove or ignore Widget?", "--option confirm  (Remove it)", "--option ignore"}},
		{"unknown option", []string{"fix", "ghost", "--option", "bogus"}, nil, []string{`no option "bogus"`, "--option confirm"}},
		{"option on a plain form", []string{"fix", "bad_psu", "--option", "ignore"}, nil, []string{`no option "ignore"`}},
		{"data is no object", []string{"fix", "form", "--data", "[1]"}, nil, []string{"invalid --data JSON"}},
		{"ignore unknown", []string{"ignore", "nope"}, resolve.ErrNotFound, []string{"hactl issues --all"}},
		{"ignore ambiguous", []string{"ignore", "twice"}, resolve.ErrAmbiguous, []string{"other/twice"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, ts := startRepairs(t)
			var msgs []string
			for _, args := range [][]string{tc.args, append(slices.Clone(tc.args), "--confirm")} {
				out, err := runIssuesCLI(t, ts, args...)
				if err == nil {
					t.Fatalf("%v succeeded:\n%s", args, out)
				}
				if tc.is != nil && !errors.Is(err, tc.is) {
					t.Errorf("%v: %v is not %v", args, err, tc.is)
				}
				wantAll(t, "refusal", err.Error(), tc.want...)
				msgs = append(msgs, err.Error())
			}
			if msgs[0] != msgs[1] {
				t.Errorf("preview and --confirm refuse differently:\n%s\n%s", msgs[0], msgs[1])
			}
			if sent := f.sent(); len(sent) != 0 || ts.cmdCounts["repairs/ignore_issue"] != 0 {
				t.Errorf("a refused command wrote: %v", sent)
			}
		})
	}
}

func TestIssuesFixAbortedByHomeAssistantFails(t *testing.T) {
	_, ts := startRepairs(t)
	_, err := runIssuesCLI(t, ts, "fix", "cold_tea", "--confirm")
	if err == nil {
		t.Fatal("an aborted fix reported success")
	}
	wantAll(t, "abort", err.Error(), "still open", "Cannot reheat the tea at this time")
}

func TestIssuesFixSubmitsData(t *testing.T) {
	f, ts := startRepairs(t)
	_, err := runIssuesCLI(t, ts, "fix", "form", "--confirm")
	if err == nil {
		t.Fatal("a form with fields was submitted without --data")
	}
	wantAll(t, "missing data", err.Error(), "--data", "port", "Which port?")
	_, err = runIssuesCLI(t, ts, "fix", "form", "--data", `{}`, "--confirm")
	if err == nil {
		t.Fatal("Home Assistant's refusal of the values was lost")
	}
	wantAll(t, "refused data", err.Error(), "required key not provided")
	if n := len(slices.DeleteFunc(f.sent(), func(s string) bool { return !strings.HasPrefix(s, "DELETE /form") })); n != 2 {
		t.Errorf("%d of 2 unfinished fixes were cancelled: %q", n, f.sent())
	}
	out, err := runIssuesCLI(t, ts, "fix", "form", "--data", `{"port":5}`, "--confirm")
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "result", out, "fixed ks/form")
	if sent := f.sent(); sent[len(sent)-1] != `POST /form {"port":5}` {
		t.Errorf("submitted %q", sent[len(sent)-1])
	}
	out, err = runIssuesCLI(t, ts, "fix", "bad_psu", "--data", `{"port":5}`, "--confirm")
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "unused data", out, "warning: the fix never asked for --data")
}

func TestIssuesFixNeverSubmitsAStepTwice(t *testing.T) {
	f, ts := startRepairs(t)
	if _, err := runIssuesCLI(t, ts, "fix", "stuck", "--confirm"); err == nil {
		t.Fatal("a form that came back unchanged reported success")
	}
	want := []string{`POST  {"handler":"ks","issue_id":"stuck"}`, `POST /stuck {}`, `DELETE /stuck `}
	if sent := f.sent(); !slices.Equal(sent, want) {
		t.Errorf("sent %q, want %q", sent, want)
	}
}

func TestIssuesFixCancelsAStepItCannotDo(t *testing.T) {
	f, ts := startRepairs(t)
	_, err := runIssuesCLI(t, ts, "fix", "external", "--confirm")
	if err == nil {
		t.Fatal("an external step reported success")
	}
	wantAll(t, "external", err.Error(), "Settings > Repairs")
	if sent := f.sent(); !slices.Contains(sent, "DELETE /external ") {
		t.Errorf("the fix was left running: %q", sent)
	}
}

// A step without an answer may have run — a fix can restart Home Assistant —
// so it is neither a failure nor sent again.
func TestIssuesFixSaysTheOutcomeIsUnknown(t *testing.T) {
	f, ts := startRepairs(t)
	f.crash = true
	_, err := runIssuesCLI(t, ts, "fix", "bad_psu", "--confirm")
	if err == nil {
		t.Fatal("a 502 reported success")
	}
	wantAll(t, "no answer", err.Error(), "unknown", "hactl issues")
	n := 0
	for _, s := range f.sent() {
		if strings.HasPrefix(s, "POST /bad_psu") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the step was sent %d times", n)
	}
}

func TestIssuesFixNamesTheFlowItHandsOverTo(t *testing.T) {
	_, ts := startRepairs(t)
	out, err := runIssuesCLI(t, ts, "fix", "handover", "--confirm")
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "hand-over", out, "hactl config flow-inspect abc --options")
}

func TestIssuesIgnoreClear(t *testing.T) {
	f, ts := startRepairs(t)
	step := func(want string, wantIgnored bool, args ...string) {
		t.Helper()
		out, err := runIssuesCLI(t, ts, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		wantAll(t, strings.Join(args, " "), out, want)
		if got := f.find("unfixable")["ignored"]; got != wantIgnored {
			t.Errorf("%v: ignored = %v, want %v", args, got, wantIgnored)
		}
	}
	step("dry-run: would ignore repair issue", false, "ignore", "unfixable")
	step("nothing to do", false, "ignore", "unfixable", "--clear")
	step("ignored ks/unfixable", true, "ignore", "unfixable", "--confirm")
	step("nothing to do", true, "ignore", "unfixable", "--confirm")
	step("dry-run: would show repair issue again", true, "ignore", "unfixable", "--clear")
	step("shown again: ks/unfixable", false, "ignore", "unfixable", "--clear", "--confirm")
}

func TestIssuesWritesRefusedByTheirPlan(t *testing.T) {
	f, ts := startRepairs(t)
	writePolicyFile(t, ts.dir, denyPolicy(`"system:repairs": [edit]`))
	for _, args := range [][]string{{"fix", "bad_psu"}, {"ignore", "bad_psu"}, {"ignore", "bad_psu", "--clear"}} {
		for _, a := range [][]string{args, append(slices.Clone(args), "--confirm")} {
			out, err := runIssuesCLI(t, ts, a...)
			if policyErrorClass(err) != enforce.ClassDenied {
				t.Fatalf("%v: %v, want policy_denied\n%s", a, err, out)
			}
			wantAll(t, "report", out, "edit system:repairs", "nothing was written")
		}
	}
	if len(f.sent()) != 0 || ts.cmdCounts["repairs/ignore_issue"] != 0 {
		t.Errorf("a refused plan wrote: %v", f.sent())
	}
	writePolicyFile(t, ts.dir, denyPolicy(`"config_entry:*": [delete]`))
	if out, err := runIssuesCLI(t, ts, "fix", "bad_psu", "--confirm"); err != nil {
		t.Errorf("a deny on another address refused the fix: %v\n%s", err, out)
	}
}
