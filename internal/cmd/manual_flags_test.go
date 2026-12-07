package cmd

import (
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"github.com/hemm-ems/hactl/docs"
)

// TestEveryFlagIsDocumented is the tree→manual direction for flags (#271):
// every flag a command offers — its own, not the global ones in the manual's
// "Global flags" table — is named as `--flag` (or its shorthand) in a manual section that
// documents that command (one that mentions `hactl <path>` as a whole
// command). Six visible flags appeared nowhere in the manual
// (`area create --floor`, `dash create --admin|--sidebar`, `ent related
// --stale`, `health --check-config`, `mcp --no-manual-inject`), and nothing
// asked.
//
// A flag with a row in the "Global flags" table is documented by that row
// wherever it is declared: `--top` is declared on the 31 commands that print a
// table (D-385) and `--since` on the commands that read a window, and their
// rows say so; that the declarations match the reads is proven by
// TestEveryCommandDeclaringTopReadsIt and its `--since` sibling.
func TestEveryFlagIsDocumented(t *testing.T) {
	rootCmd.InitDefaultHelpCmd()
	rootCmd.InitDefaultCompletionCmd()
	sections := manualSections(stripCommandIndex(docs.Manual))
	tabled := globalFlagsTableRows(t)
	for _, path := range runnableCommandPaths(rootCmd) {
		c, _, err := rootCmd.Find(strings.Fields(path))
		if err != nil {
			t.Fatal(err)
		}
		var own []string
		for _, s := range sections {
			if mentionsCommand(s, path) {
				own = append(own, s)
			}
		}
		text := strings.Join(own, "\n")
		c.LocalFlags().VisitAll(func(f *pflag.Flag) {
			if f.Hidden || f.Name == "help" || rootCmd.PersistentFlags().Lookup(f.Name) != nil || tabled[f.Name] {
				return
			}
			if !mentionsFlag(text, "--"+f.Name) && (f.Shorthand == "" || !mentionsFlag(text, " -"+f.Shorthand)) {
				t.Errorf("`hactl %s --%s` is documented in no manual section that names `hactl %s`", path, f.Name, path)
			}
		})
	}
}

var sectionHeadingRe = regexp.MustCompile(`(?m)^#{2,3} `)

// manualSections splits the manual at its ##/### headings.
func manualSections(text string) []string {
	locs := sectionHeadingRe.FindAllStringIndex(text, -1)
	var out []string
	prev := 0
	for _, loc := range locs {
		out = append(out, text[prev:loc[0]])
		prev = loc[0]
	}
	return append(out, text[prev:])
}

// mentionsFlag reports whether text names a flag (`--name`, or ` -x` for a
// shorthand) as a whole flag: `--file` does not count as `--files`.
func mentionsFlag(text, needle string) bool {
	for i := 0; ; {
		j := strings.Index(text[i:], needle)
		if j < 0 {
			return false
		}
		end := i + j + len(needle)
		if end == len(text) || !isPathRune(rune(text[end])) {
			return true
		}
		i = end
	}
}

var globalFlagRowRe = regexp.MustCompile("(?m)^\\| `--([a-z][a-z-]*)`")

// globalFlagsTableRows is the set of flags with a row in the manual's
// "## Global flags" table.
func globalFlagsTableRows(t *testing.T) map[string]bool {
	t.Helper()
	_, rest, ok := strings.Cut(docs.Manual, "\n## Global flags\n")
	if !ok {
		t.Fatal("the manual has no `## Global flags` section")
	}
	if i := strings.Index(rest, "\n## "); i >= 0 {
		rest = rest[:i]
	}
	rows := map[string]bool{}
	for _, m := range globalFlagRowRe.FindAllStringSubmatch(rest, -1) {
		rows[m[1]] = true
	}
	if !rows["top"] || !rows["json"] {
		t.Fatalf("the Global flags table parsed to %v — the row pattern has stopped matching", rows)
	}
	return rows
}
