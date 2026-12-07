package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/hemm-ems/hactl/internal/mcpserver"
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
	}{
		{
			[]string{"ent", "ls", "--platform", "hue", "--json"},
			[]string{"ent", "ls", "--integration", "hue", "--json"},
			"deprecated: '--platform' on 'hactl ent ls' is now '--integration'",
		},
		{
			[]string{"config", "entries", "--domain", "mydomain", "--json"},
			[]string{"config", "entries", "--integration", "mydomain", "--json"},
			"deprecated: '--domain' on 'hactl config entries' is now '--integration'",
		},
		{
			[]string{"log", "--errors", "--json"},
			[]string{"log", "--level", "error", "--json"},
			"deprecated: '--errors' on 'hactl log' is now '--level error'",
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
		if oldOut != curOut {
			t.Errorf("hactl %s and hactl %s answer differently:\n%s\n---\n%s",
				strings.Join(tc.old, " "), strings.Join(tc.cur, " "), oldOut, curOut)
		}
		if strings.Count(oldErr, "deprecated:") != 1 || !strings.Contains(oldErr, tc.notice) {
			t.Errorf("hactl %s: stderr %q, want the one notice %q", strings.Join(tc.old, " "), oldErr, tc.notice)
		}
		if strings.Contains(curErr, "deprecated") || strings.Contains(oldOut, "deprecated") {
			t.Errorf("a notice reached stdout or the new spelling: stdout %q, new stderr %q", oldOut, curErr)
		}
	}

	// A deprecated command: the notice names the whole new command line.
	_, errOut, _ := runSplit(t, "rollback", "nope", "--dir", fixture.dir)
	if !strings.Contains(errOut, "deprecated: 'hactl rollback' is now 'hactl auto rollback'") {
		t.Errorf("hactl rollback: stderr %q, want the notice naming 'hactl auto rollback'", errOut)
	}
}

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
	}
}

// TestDeprecatedSpellingsAreGatedLikeTheirReplacement (D-379): a deprecated
// spelling is never a bypass. Its MCP class, --confirm, --json and --top
// contracts are its replacement's, and the policy refuses both with the same rule (the policy
// half for `config options` is TestRegistryFamilyRefusesItsPlanNamingTheRule's
// `config options` and `config flow-start --options` cases, for `rollback`
// TestRollbackRefusedByItsPlan and the typed no-profile sweep).
func TestDeprecatedSpellingsAreGatedLikeTheirReplacement(t *testing.T) {
	pairs := []struct{ old, cur []string }{
		{[]string{"rollback", "x"}, []string{"auto", "rollback", "x"}},
		{[]string{"config", "options", "e1"}, []string{"config", "flow-start", "e1", "--options"}},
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
	}

	// Without --confirm neither spelling sends the write.
	var mu sync.Mutex
	posts := 0
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/options/flow": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			posts++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"flow_id":"opt1","type":"form","step_id":"init","handler":"mqtt","data_schema":[]}`)
		},
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"entry_id":"e1","domain":"mqtt","title":"MQTT","supports_options":true}]`)
		},
	})
	for _, line := range [][]string{{"config", "options", "e1"}, {"config", "flow-start", "e1", "--options"}} {
		out, _, err := runSplit(t, append(line, "--dir", ts.dir)...)
		if err != nil {
			t.Fatalf("hactl %s: %v\n%s", strings.Join(line, " "), err, out)
		}
		if !strings.Contains(out, "--confirm") {
			t.Errorf("hactl %s without --confirm is no preview:\n%s", strings.Join(line, " "), out)
		}
	}
	if posts != 0 {
		t.Errorf("a preview started %d options flows", posts)
	}
}
