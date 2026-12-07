package cmd

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// TestDurationGrammar pins the one grammar (D-388): Go's duration syntax with
// whole days in front of it, a sign only at the very front.
func TestDurationGrammar(t *testing.T) {
	ok := map[string]time.Duration{
		"0":      0,
		"90s":    90 * time.Second,
		"15m":    15 * time.Minute,
		"1h30m":  90 * time.Minute,
		"24h":    24 * time.Hour,
		"1d":     24 * time.Hour,
		"7d":     7 * 24 * time.Hour,
		"30d":    30 * 24 * time.Hour,
		"1d12h":  36 * time.Hour,
		"2d30m":  48*time.Hour + 30*time.Minute,
		"0d":     0,
		"-1h":    -time.Hour,
		"-7d":    -7 * 24 * time.Hour,
		"-1d12h": -36 * time.Hour,
		"500ms":  500 * time.Millisecond,
	}
	for in, want := range ok {
		got, err := parseDuration(in)
		if err != nil {
			t.Errorf("parseDuration(%q) refused: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("parseDuration(%q) = %v, want %v", in, got, want)
		}
	}
	for _, in := range []string{"", "-", "d", "1.5d", "1dd", "1d-2h", "1d+2h", "--1h", "+-1h", "garbage", "7 d", "1w", "1y", "200000d"} {
		if d, err := parseDuration(in); err == nil {
			t.Errorf("parseDuration(%q) = %v, want a refusal", in, d)
		} else if errorClass(err) != classUsage {
			t.Errorf("parseDuration(%q) refused with class %q, want %q (a flag value is the command line)", in, errorClass(err), classUsage)
		}
	}
}

// oneDurationGrammar is what every duration flag's value implements.
type oneDurationGrammar interface {
	pflag.Value
	usesTheOneDurationGrammar()
}

// durationExample matches a duration written in a flag's help text ("e.g. 5m,
// 1h", "at most 30d"): a flag that shows one takes one.
var durationExample = regexp.MustCompile(`\b[0-9]+(ns|us|µs|ms|s|m|h|d)\b`)

// TestEveryDurationFlagUsesTheOneParser holds D-388 over the live tree and the
// source: every flag typed `duration` parses with parseDuration, every flag
// whose help shows a duration is typed `duration`, and no second duration
// parser — time.ParseDuration or a pflag duration declaration — remains in
// this package outside duration.go.
func TestEveryDurationFlagUsesTheOneParser(t *testing.T) {
	var found []string
	check := func(c *cobra.Command, f *pflag.Flag) {
		where := "--" + f.Name + " on " + c.CommandPath()
		_, ours := f.Value.(oneDurationGrammar)
		if f.Value.Type() == "duration" {
			found = append(found, where)
			if !ours {
				t.Errorf("%s is typed duration but its value is %T, which does not parse with parseDuration (D-388): declare it with durationVar/durationStringVar", where, f.Value)
			}
		}
		// A bool takes no value, so a duration in its help names another flag.
		if durationExample.MatchString(f.Usage) && f.Value.Type() != "duration" && f.Value.Type() != "bool" {
			t.Errorf("%s shows a duration in its help (%q) but is typed %s: declare it with durationStringVar so it takes the one grammar (D-388)", where, f.Usage, f.Value.Type())
		}
	}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		c.LocalFlags().VisitAll(func(f *pflag.Flag) { check(c, f) })
		for _, ch := range c.Commands() {
			walk(ch)
		}
	}
	walk(rootCmd) // the root's local flags are its persistent ones
	sort.Strings(found)
	if len(found) < 10 {
		t.Fatalf("found %d duration flag(s) in the tree — the walk has stopped matching: %v", len(found), found)
	}
	t.Logf("duration flags (%d): %s", len(found), strings.Join(found, ", "))
	assertOneDurationParserInSource(t)
}

// assertOneDurationParserInSource is the source half: a parser written beside
// the one is a second grammar.
func assertOneDurationParserInSource(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	pflagDurationDecls := map[string]bool{"Duration": true, "DurationP": true, "DurationVar": true, "DurationVarP": true, "DurationSlice": true, "DurationSliceP": true, "DurationSliceVar": true, "DurationSliceVarP": true}
	scanned := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Clean(name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		scanned++
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, _ := sel.X.(*ast.Ident)
			switch {
			case pkg != nil && pkg.Name == "time" && sel.Sel.Name == "ParseDuration" && name != "duration.go":
				t.Errorf("%s: time.ParseDuration outside duration.go is a second duration grammar (D-388): use parseDuration", fset.Position(call.Pos()))
			case (pkg == nil || pkg.Name != "time") && pflagDurationDecls[sel.Sel.Name]:
				t.Errorf("%s: a pflag %s declaration parses with pflag's grammar, which refuses `1d` (D-388): use durationVar", fset.Position(call.Pos()), sel.Sel.Name)
			}
			return true
		})
	}
	if scanned < 60 {
		t.Fatalf("scanned %d files; the source walk has stopped finding the package", scanned)
	}
}

// TestDurationFlagsAcceptDaysOnTheCommandLine drives the two flags that used to
// refuse `1d` — pflag durations — through cobra's parse: the grammar is checked
// when the flag is parsed (D-388), so a refusal would end the run before the
// command did anything.
func TestDurationFlagsAcceptDaysOnTheCommandLine(t *testing.T) {
	for _, flag := range []string{"--timeout", "--wait"} {
		fs := pflag.NewFlagSet("t", pflag.ContinueOnError)
		var d time.Duration
		durationVar(fs, &d, strings.TrimPrefix(flag, "--"), time.Minute, "")
		if err := fs.Parse([]string{flag, "1d"}); err != nil {
			t.Errorf("%s 1d refused: %v", flag, err)
		} else if d != 24*time.Hour {
			t.Errorf("%s 1d parsed as %v", flag, d)
		}
	}
	var buf strings.Builder
	err := RunWithOutput([]string{"hactl", "version", "--timeout", "1d"}, &buf)
	if err != nil {
		t.Errorf("hactl version --timeout 1d refused: %v", err)
	}
	err = RunWithOutput([]string{"hactl", "version", "--timeout", "1x"}, &buf)
	if err == nil || errorClass(err) != classUsage {
		t.Errorf("hactl version --timeout 1x: err = %v (class %q), want a usage refusal", err, errorClass(err))
	}
}
