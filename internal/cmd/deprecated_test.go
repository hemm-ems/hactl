package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/hemm-ems/hactl/internal/mcpserver"
	"github.com/hemm-ems/hactl/internal/policy"
)

// runSplit runs one command line in process and returns stdout and stderr
// apart, the way a caller's shell sees them.
func runSplit(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errw bytes.Buffer
	ctx := mcpserver.WithStderr(context.Background(), &errw)
	err = RunWithOutputContext(ctx, append([]string{"hactl"}, args...), &out)
	return out.String(), errw.String(), err
}

// deprecatedSpellings is every deprecated command and flag of the live tree:
// "hactl config options", "hactl ent hist --stats".
func deprecatedSpellings() map[string]string {
	out := map[string]string{}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if r := c.Annotations[deprecatedAnnotation]; r != "" {
			out[c.CommandPath()] = r
		}
		c.LocalFlags().VisitAll(func(f *pflag.Flag) {
			if r := deprecatedFlagReplacement(f); r != "" {
				out[c.CommandPath()+" --"+f.Name] = r
			}
		})
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd)
	return out
}

// TestDeprecatedSpellingsAreTheListedOnes — the release notes list every
// deprecation (D-379); this is the list they are written from, so a new
// deprecated spelling changes this test and, with it, the notes.
func TestDeprecatedSpellingsAreTheListedOnes(t *testing.T) {
	want := map[string]string{
		"hactl rollback":                "hactl auto rollback",
		"hactl config options":          "hactl config flow-start --options",
		"hactl config entries --domain": "--integration",
		"hactl ent ls --platform":       "--integration",
		"hactl ent hist --stats":        "--long-term",
		"hactl log --errors":            "--level error",
		"hactl log --warnings":          "--level warning",
	}
	got := deprecatedSpellings()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: deprecated in favour of %q, want %q", k, got[k], v)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s is deprecated and not in this list — add it here and to the release notes", k)
		}
	}
	for k := range got {
		path, flag, isFlag := strings.Cut(k, " --")
		c, _, err := rootCmd.Find(strings.Fields(path)[1:])
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if isFlag {
			if f := c.Flags().Lookup(flag); f == nil || !f.Hidden {
				t.Errorf("%s: a deprecated flag is hidden from --help", k)
			}
			continue
		}
		if !c.Hidden || !strings.HasPrefix(c.Short, "Deprecated: use '") {
			t.Errorf("%s: a deprecated command is hidden and its Short names the replacement; hidden %v, Short %q", k, c.Hidden, c.Short)
		}
	}
}

// TestDeprecationNoticeGoesToStderrNotStdout (D-379): an old spelling runs,
// says so once on stderr naming the new one, and its --json stdout is the
// same document the new spelling prints.
func TestDeprecationNoticeGoesToStderrNotStdout(t *testing.T) {
	fixture := buildContractFixture(t)
	for _, tc := range []struct {
		old, cur []string
		notice   string
		// sameAnswer: the replacement answers byte for byte as the old
		// spelling did. Not for log's level flags: --errors showed ERROR
		// alone, --level error is a minimum (D-381), so the notice says so.
		sameAnswer bool
	}{
		{
			[]string{"ent", "ls", "--platform", "hue", "--json"},
			[]string{"ent", "ls", "--integration", "hue", "--json"},
			"deprecated: '--platform' on 'hactl ent ls'; use '--integration' instead; " + deprecationLifetime, true,
		},
		{
			[]string{"config", "entries", "--domain", "mydomain", "--json"},
			[]string{"config", "entries", "--integration", "mydomain", "--json"},
			"deprecated: '--domain' on 'hactl config entries'; use '--integration' instead; " + deprecationLifetime, true,
		},
		{
			[]string{"log", "--errors", "--json"},
			[]string{"log", "--level", "error", "--json"},
			"deprecated: '--errors' on 'hactl log'; use '--level error' instead (it also shows higher levels); " + deprecationLifetime, false,
		},
		{
			[]string{"log", "--warnings", "--json"},
			[]string{"log", "--level", "warning", "--json"},
			"deprecated: '--warnings' on 'hactl log'; use '--level warning' instead (it also shows higher levels); " + deprecationLifetime, false,
		},
	} {
		oldOut, oldErr, err := runSplit(t, append(tc.old, "--dir", fixture.dir)...)
		if err != nil {
			t.Fatalf("hactl %s: %v", strings.Join(tc.old, " "), err)
		}
		curOut, curErr, err := runSplit(t, append(tc.cur, "--dir", fixture.dir)...)
		if err != nil {
			t.Fatalf("hactl %s: %v", strings.Join(tc.cur, " "), err)
		}
		if !json.Valid([]byte(oldOut)) {
			t.Errorf("hactl %s: stdout is no JSON document:\n%s", strings.Join(tc.old, " "), oldOut)
		}
		if tc.sameAnswer && oldOut != curOut {
			t.Errorf("hactl %s and hactl %s answer differently:\n%s\n---\n%s",
				strings.Join(tc.old, " "), strings.Join(tc.cur, " "), oldOut, curOut)
		}
		// The call's stderr also carries what the run logged at Warn (D-387:
		// over MCP a run's warnings are the call's), so the notice is held to
		// its own line, once.
		var notices []string
		for l := range strings.SplitSeq(oldErr, "\n") {
			if strings.HasPrefix(l, "deprecated:") {
				notices = append(notices, l)
			}
		}
		if strings.Count(oldErr, "deprecated:") != 1 || len(notices) != 1 || notices[0] != tc.notice {
			t.Errorf("hactl %s: stderr\n got: %q\nwant: %q", strings.Join(tc.old, " "), oldErr, tc.notice)
		}
		if strings.Contains(curErr, "deprecated") || strings.Contains(oldOut, "deprecated") {
			t.Errorf("a notice reached stdout or the new spelling: stdout %q, new stderr %q", oldOut, curErr)
		}
	}

	// A deprecated command: the notice names the whole new command line.
	_, errOut, _ := runSplit(t, "rollback", "nope", "--dir", fixture.dir)
	if want := "deprecated: 'hactl rollback'; use 'hactl auto rollback' instead; " + deprecationLifetime; !strings.Contains(errOut, want) {
		t.Errorf("hactl rollback: stderr %q, want %q", errOut, want)
	}
}

// deprecationLifetime ends every notice.
const deprecationLifetime = "the old spelling still works in this release and will be removed in the next"

// TestCobraDeprecationWouldReachStdout is why D-379 does not use cobra's
// Deprecated or pflag's MarkDeprecated: both print through the command's
// output stream, which hactl captures as the answer — a --json document with
// a notice in front of it.
func TestCobraDeprecationWouldReachStdout(t *testing.T) {
	var out bytes.Buffer
	root := &cobra.Command{Use: "x"}
	var v bool
	leaf := &cobra.Command{Use: "old", Deprecated: "use new", RunE: func(*cobra.Command, []string) error { return nil }}
	leaf.Flags().BoolVar(&v, "gone", false, "")
	if err := leaf.Flags().MarkDeprecated("gone", "use --new"); err != nil {
		t.Fatal(err)
	}
	root.AddCommand(leaf)
	root.SetOut(&out)
	root.SetArgs([]string{"old", "--gone"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "deprecated") {
		t.Fatalf("cobra no longer prints its deprecation to the output stream (%q): D-379's reason is gone; "+
			"its mechanism may stay, but the comment in deprecated.go must change", out.String())
	}
}

// TestDeprecatedFlagWithItsReplacementIsRefused (D-379): both spellings on one
// line are refused, naming the one to keep — never one silently winning.
func TestDeprecatedFlagWithItsReplacementIsRefused(t *testing.T) {
	fixture := buildContractFixture(t)
	for _, tc := range []struct {
		line []string
		want string
	}{
		{[]string{"ent", "ls", "--platform", "hue", "--integration", "zha"}, "--platform is the deprecated spelling of --integration: pass --integration only"},
		{[]string{"config", "entries", "--domain", "a", "--integration", "a"}, "--domain is the deprecated spelling of --integration: pass --integration only"},
		{[]string{"ent", "hist", "sensor.temp", "--stats", "--long-term"}, "--stats is the deprecated spelling of --long-term: pass --long-term only"},
		{[]string{"log", "--errors", "--level", "error"}, "--errors is the deprecated spelling of --level error: pass --level only"},
	} {
		out, _, err := runSplit(t, append(tc.line, "--dir", fixture.dir)...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("hactl %s: err %v, want %q", strings.Join(tc.line, " "), err, tc.want)
		}
		if out != "" {
			t.Errorf("hactl %s: a refusal printed an answer:\n%s", strings.Join(tc.line, " "), out)
		}
		// The command line is wrong, as with `log --level bogus`: usage, not
		// failed, so a --json caller fixes the line instead of retrying.
		out, _, err = runSplit(t, append(tc.line, "--dir", fixture.dir, "--json")...)
		var obj errorObject
		if jerr := json.Unmarshal([]byte(out), &obj); jerr != nil || obj.OK || obj.Error != classUsage || cliExitCode(err) != 1 {
			t.Errorf("hactl %s --json: exit %d, stdout %q (%v), want exit 1 and error %q",
				strings.Join(tc.line, " "), cliExitCode(err), out, jerr, classUsage)
		}
	}
}

// TestDeprecatedSpellingsAreGatedLikeTheirReplacement (D-379): a deprecated
// spelling is never a bypass, because it is the same code. Its MCP class,
// --confirm, --json and --top contracts are its replacement's; a deprecated
// command runs its replacement's RunE, or — where the replacement is a mode of
// a command with a RunE of its own (`config flow-start --options`) — answers
// byte for byte as it does, the policy refuses both with the same plan, and
// both send Home Assistant the same requests; a deprecated flag is the same
// variable as the flag that replaces it. (The policy half for `config options`
// is also TestRegistryFamilyRefusesItsPlanNamingTheRule's `config options` and
// `config flow-start --options` cases, for `rollback` TestRollbackRefusedByItsPlan
// and the typed no-profile sweep.)
func TestDeprecatedSpellingsAreGatedLikeTheirReplacement(t *testing.T) {
	pairs := []struct {
		old, cur []string
		sameRunE bool // false: the replacement is a mode; the run is compared instead
	}{
		{[]string{"rollback", "x"}, []string{"auto", "rollback", "x"}, true},
		{[]string{"config", "options", "e1"}, []string{"config", "flow-start", "e1", "--options"}, false},
	}
	for _, p := range pairs {
		oc, oargs, err := rootCmd.Find(p.old)
		if err != nil {
			t.Fatal(err)
		}
		cc, cargs, err := rootCmd.Find(p.cur)
		if err != nil {
			t.Fatal(err)
		}
		ocl, _ := mcpClass(oc, oargs)
		ccl, _ := mcpClass(cc, cargs)
		if ocl != ccl || ocl != mcpserver.ClassWrite {
			t.Errorf("%s is MCP class %v, its replacement %s %v — want both write", oc.CommandPath(), ocl, cc.CommandPath(), ccl)
		}
		if (oc.Flags().Lookup("confirm") == nil) != (cc.Flags().Lookup("confirm") == nil) {
			t.Errorf("%s and %s disagree on --confirm", oc.CommandPath(), cc.CommandPath())
		}
		// The --json and --top contracts (D-385) are the replacement's too.
		if jsonInertReason(oc) != jsonInertReason(cc) {
			t.Errorf("%s and %s disagree on --json: %q vs %q", oc.CommandPath(), cc.CommandPath(), jsonInertReason(oc), jsonInertReason(cc))
		}
		if (oc.Flags().Lookup("top") == nil) != (cc.Flags().Lookup("top") == nil) {
			t.Errorf("%s and %s disagree on declaring --top", oc.CommandPath(), cc.CommandPath())
		}
		if !isWriteCommand(oc) || !isWriteCommand(cc) {
			t.Errorf("%s / %s: both are write commands for the policy (D-82)", oc.CommandPath(), cc.CommandPath())
		}
		if p.sameRunE && reflect.ValueOf(oc.RunE).Pointer() != reflect.ValueOf(cc.RunE).Pointer() {
			t.Errorf("%s and %s run different RunE functions: one function, two spellings", oc.CommandPath(), cc.CommandPath())
		}
	}
	assertDeprecatedFlagsAreTheirReplacement(t)
	assertConfigOptionsRunsAsFlowStartOptions(t)
	assertEntHistStatsAnswersAsLongTerm(t)
}

// assertDeprecatedFlagsAreTheirReplacement: a flag renamed to a flag is bound
// to the same variable, so nothing downstream can tell them apart. A flag
// replaced by a flag and a value (`log --errors` → `--level error`) filters as
// it always did, and its notice says how the replacement differs.
func assertDeprecatedFlagsAreTheirReplacement(t *testing.T) {
	t.Helper()
	for spelling, replacement := range deprecatedSpellings() {
		path, name, isFlag := strings.Cut(spelling, " --")
		if !isFlag {
			continue
		}
		c, _, err := rootCmd.Find(strings.Fields(path)[1:])
		if err != nil {
			t.Fatal(err)
		}
		old, cur := c.Flags().Lookup(name), c.Flags().Lookup(replacementFlagName(replacement))
		if cur == nil {
			t.Errorf("%s: its replacement %s is no flag of %s", spelling, replacement, path)
			continue
		}
		if !strings.Contains(replacement, " ") {
			if reflect.ValueOf(old.Value).Pointer() != reflect.ValueOf(cur.Value).Pointer() || old.Value.Type() != cur.Value.Type() {
				t.Errorf("%s and --%s are bound to different variables: a rename binds the old spelling to the new one's", spelling, cur.Name)
			}
			continue
		}
		if deprecatedFlagNote(old) == "" {
			t.Errorf("%s is replaced by %q, which is not the same variable: its notice must say how the replacement differs", spelling, replacement)
		}
	}
}

// assertConfigOptionsRunsAsFlowStartOptions: `config options e1` and
// `config flow-start e1 --options` preview byte for byte alike, a policy
// refuses both with the same report, and confirmed they send Home Assistant
// the same requests, bodies included, and print the same answer.
func assertConfigOptionsRunsAsFlowStartOptions(t *testing.T) {
	t.Helper()
	var mu sync.Mutex
	var sent []string
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/options/flow": func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			sent = append(sent, r.Method+" "+r.URL.Path+" "+string(body))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"flow_id":"opt1","type":"form","step_id":"init","handler":"e1","data_schema":[]}`)
		},
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"entry_id":"e1","domain":"mqtt","title":"MQTT","supports_options":true}]`)
		},
	})
	oldLine, curLine := []string{"config", "options", "e1"}, []string{"config", "flow-start", "e1", "--options"}
	run := func(line []string, extra ...string) (string, []string) {
		mu.Lock()
		sent = nil
		mu.Unlock()
		out, _, _ := runSplit(t, append(append(slices.Clone(line), extra...), "--dir", ts.dir)...)
		mu.Lock()
		defer mu.Unlock()
		return out, slices.Clone(sent)
	}
	same := func(what string, extra ...string) {
		oldOut, oldSent := run(oldLine, extra...)
		curOut, curSent := run(curLine, extra...)
		if oldOut != curOut || !slices.Equal(oldSent, curSent) {
			t.Errorf("%s: config options and flow-start --options differ:\n%s\nsent %q\n---\n%s\nsent %q",
				what, oldOut, oldSent, curOut, curSent)
		}
		if strings.HasPrefix(what, "preview") && len(oldSent) != 0 {
			t.Errorf("%s started %d options flows", what, len(oldSent))
		}
		if what == "confirmed" && len(oldSent) != 1 {
			t.Errorf("confirmed: sent %q, want one options flow start", oldSent)
		}
	}
	same("preview")
	writePolicyFile(t, ts.dir, denyPolicy(`"config_entry:e1/options": [edit]`))
	same("preview under a deny")
	same("confirmed under a deny", "--confirm")
	if err := os.Remove(filepath.Join(ts.dir, policy.FileName)); err != nil {
		t.Fatal(err)
	}
	same("confirmed", "--confirm")
}

// assertEntHistStatsAnswersAsLongTerm: `ent hist --stats` reads the long-term
// statistics `--long-term` reads, and prints them alike.
func assertEntHistStatsAnswersAsLongTerm(t *testing.T) {
	t.Helper()
	start := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC).UnixMilli()
	ts := startCmdServer(t, map[string]any{
		"recorder/get_statistics_metadata": meanMetadata("sensor.temp"),
		"recorder/statistics_during_period": map[string]any{"sensor.temp": []any{
			map[string]any{"start": start, "end": start + 24*statsHour, "mean": 21.5, "min": 19.0, "max": 24.25, "last_reset": nil},
		}},
	}, nil)
	for _, format := range [][]string{nil, {"--json"}} {
		line := append([]string{"ent", "hist", "sensor.temp", "--since", "30d", "--dir", ts.dir}, format...)
		oldOut, _, oerr := runSplit(t, append(slices.Clone(line), "--stats")...)
		curOut, _, cerr := runSplit(t, append(slices.Clone(line), "--long-term")...)
		if oerr != nil || cerr != nil || oldOut != curOut || !strings.Contains(curOut, "21.5") {
			t.Errorf("ent hist --stats %v (%v) and --long-term (%v) answer differently:\n%s\n---\n%s", format, oerr, cerr, oldOut, curOut)
		}
	}
}
