package cmd

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/surfaceaudit"
	"github.com/hemm-ems/hactl/internal/testaudit"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// sharedFlagSites is the extractor: every DECLARATION of a flag name more than
// one command offers — inherited from an ancestor, or declared again lower
// down, or both. A site is one declaration, keyed `--<name> (<declaring
// command>)`: the root's persistent `--json` is `--json (hactl)`, and a local
// flag that shadows it is a site of its own (D-370).
//
// The set is narrowed to shared names on purpose, and the narrowing is the
// design rather than a convenience. A flag one command declares and nothing
// else sees is on the command that reads it by construction: there is nowhere
// for it to be inert and nothing for it to disagree with. Every defect this
// surface exists for needed a second command:
//
//   - `--since` inherited by all 112 commands and read by nine, so a mistyped
//     window was an error on `log` and silence on `area ls` (#54).
//   - `--pattern` on five listings, four case-insensitive and one that stopped
//     being so in a *consistency* commit (D-2).
//   - `--raw` naming a FORMAT on `dash show` and CONTENT on `config file`, one
//     of which conflicts with `--json` and one of which composes with it (D-26).
//   - `--color` a documented global no-op that every command inherits, and a
//     real value-taking flag on `label create` that silently shadows it.
//
// So this is a census of hactl's shared flag vocabulary, and its question is
// "does this spelling mean one thing, and does every command that offers it act
// on it?" — which is H-25 in the only place it can be broken.
//
// The site is the declaration, not the name, because the name is what a new
// offerer hides behind. Keyed by name, `log --clear` meaning "wipe the cache"
// and doing nothing passed under the `--clear` row two `set-area` commands had
// earned, and `ent hist --stats` (long-term statistics) shadowed the global
// `--stats` (response size) under a row proven by a test of the global one
// (review 2026-12-06, M4a). Keyed by declaration, a third command offering an
// existing spelling is a new site the day it appears, and its row is written
// for that command. Which test a row cites is the author's claim, read in
// review: the gate checks that the test exists and is not a closure gate, not
// that it drives the declaring command (D-370, corrected by D-374).
//
// Cobra merges an ancestor's persistent flags into a command's set lazily, so
// LocalFlags() is called first purely to force that merge: without it the walk
// answers that no command sees `--json`, which is the shape of extractor
// failure this surface is most exposed to (the sites it would then miss are
// exactly the global flags it exists for).
func sharedFlagSites(root *cobra.Command) []surfaceaudit.Site {
	type declaration struct {
		cmd  *cobra.Command
		flag *pflag.Flag
	}
	sees := map[string]int{}
	reach := map[*pflag.Flag]int{}
	decls := map[string][]declaration{}
	walkCommandTree(root, func(c *cobra.Command) {
		_ = c.LocalFlags() // forces cobra's persistent-flag merge; see above
		c.Flags().VisitAll(func(f *pflag.Flag) {
			// `help` is cobra's, on every command, and hactl neither declares
			// nor honours it.
			if f.Hidden || f.Name == "help" {
				return
			}
			sees[f.Name]++
			reach[f]++
			if declaresFlag(c, f.Name, "") {
				decls[f.Name] = append(decls[f.Name], declaration{cmd: c, flag: f})
			}
		})
	})

	var sites []surfaceaudit.Site
	for name, ds := range decls {
		if sees[name] < 2 {
			continue
		}
		for _, d := range ds {
			path := d.cmd.CommandPath()
			kind := "local"
			if d.cmd.PersistentFlags().Lookup(name) == d.flag {
				kind = "persistent"
			}
			note := fmt.Sprintf("%s on %s; %d command(s) see this declaration", kind, path, reach[d.flag])
			if shadowed := shadowedBy(d.cmd, d.flag); shadowed != "" {
				note += "; shadows the one " + shadowed + " declares"
			}
			sites = append(sites, surfaceaudit.Site{Key: flagSiteKey(name, path), File: "cobra tree", Note: note})
		}
	}
	sort.Slice(sites, func(i, j int) bool { return sites[i].Key < sites[j].Key })
	return sites
}

// shadowedBy names the nearest ancestor whose persistent flag of the same name
// this declaration hides, or "".
func shadowedBy(c *cobra.Command, f *pflag.Flag) string {
	for p := c.Parent(); p != nil; p = p.Parent() {
		if pf := p.PersistentFlags().Lookup(f.Name); pf != nil && pf != f {
			return p.CommandPath()
		}
	}
	return ""
}

// flagSiteKey spells a declaration the way the manifest does.
func flagSiteKey(name, commandPath string) string {
	return "--" + name + " (" + commandPath + ")"
}

func flagContractSurface(root *cobra.Command) surfaceaudit.Surface {
	return surfaceaudit.Surface{
		Name:  "flagcontract",
		Rule:  "a flag more than one command offers means one thing in all of them, and every command that offers it acts on it",
		Sites: sharedFlagSites(root),
	}
}

// TestFlagContractSurfaceIsClosed — a flag that spreads to a second command is a
// question somebody has to answer, not a spelling that quietly acquires a second
// meaning or a third command it does nothing on.
func TestFlagContractSurfaceIsClosed(t *testing.T) {
	root := surfaceRepoRoot(t)
	s := flagContractSurface(rootCmd)
	if len(s.Sites) == 0 {
		t.Fatal("no flag is offered by more than one command — the walk has stopped matching")
	}
	m, err := surfaceaudit.LoadManifest(root, s.Name)
	if err != nil {
		t.Fatalf("loading the flagcontract manifest: %v", err)
	}
	tests, err := testaudit.ScanRepo(root)
	if err != nil {
		t.Fatalf("indexing the test corpus: %v", err)
	}
	byName := make(map[string]bool, len(tests))
	for _, tc := range tests {
		byName[tc.Name] = true
	}
	res := surfaceaudit.Check(s, m, func(name string) bool { return byName[name] })
	if res.Failed() {
		t.Error(res.Report())
		return
	}
	t.Log(res.Report())
}

// TestSharedFlagExtractorSeesASecondDeclaration feeds the extractor a tree in
// which one flag is declared twice and one is declared once.
//
// Without it, a refactor that made declaresFlag always answer false would leave
// the gate green forever with nothing behind it — and this surface's site count
// is small enough that the failure would look like an ordinary day.
func TestSharedFlagExtractorSeesASecondDeclaration(t *testing.T) {
	fake := &cobra.Command{Use: "hactl"}
	a := &cobra.Command{Use: "a", Run: func(*cobra.Command, []string) {}}
	b := &cobra.Command{Use: "b", Run: func(*cobra.Command, []string) {}}
	a.Flags().Bool("shared", false, "")
	b.Flags().Bool("shared", false, "")
	a.Flags().Bool("mine", false, "")
	fake.AddCommand(a, b)

	got := flagSiteKeys(fake)
	if !got["--shared (hactl a)"] || !got["--shared (hactl b)"] {
		t.Errorf("extractor missed a declaration of a flag two commands declare; sites %v", got)
	}
	if got["--mine (hactl a)"] {
		t.Error("extractor flagged a flag only one command declares")
	}

	// A flag the root declares persistently IS a site — that is the shape
	// `--since` had — and it is one site rather than one per command.
	fake.PersistentFlags().Bool("global", false, "")
	var globals int
	for k := range flagSiteKeys(fake) {
		if strings.HasPrefix(k, "--global ") {
			globals++
		}
	}
	if globals != 1 {
		t.Errorf("an inherited flag produced %d sites, want exactly 1", globals)
	}
}

// TestSharedFlagExtractorKeysEachDeclaration — D-370, the two shapes the name
// key hid (review 2026-12-06, M4a): a third command offering an existing
// spelling, and a local flag shadowing a root flag. Each is a site of its own,
// so the manifest is silent about it until somebody says what it means there.
func TestSharedFlagExtractorKeysEachDeclaration(t *testing.T) {
	fake := &cobra.Command{Use: "hactl"}
	fake.PersistentFlags().Bool("stats", false, "response size")
	a := &cobra.Command{Use: "a", Run: func(*cobra.Command, []string) {}}
	b := &cobra.Command{Use: "b", Run: func(*cobra.Command, []string) {}}
	hist := &cobra.Command{Use: "hist", Run: func(*cobra.Command, []string) {}}
	a.Flags().Bool("clear", false, "unset the area")
	b.Flags().Bool("clear", false, "unset the area")
	hist.Flags().Bool("stats", false, "long-term statistics")
	fake.AddCommand(a, b, hist)

	before := flagSiteKeys(fake)
	if !before["--stats (hactl)"] || !before["--stats (hactl hist)"] {
		t.Errorf("a local flag shadowing a root flag is not its own site; sites %v", before)
	}
	for _, s := range sharedFlagSites(fake) {
		if s.Key == "--stats (hactl hist)" && !strings.Contains(s.Note, "shadows the one hactl declares") {
			t.Errorf("the shadow's note does not say what it shadows: %q", s.Note)
		}
	}

	logCmd := &cobra.Command{Use: "log", Run: func(*cobra.Command, []string) {}}
	logCmd.Flags().Bool("clear", false, "wipe the log cache")
	fake.AddCommand(logCmd)
	after := flagSiteKeys(fake)
	if !after["--clear (hactl log)"] || before["--clear (hactl log)"] {
		t.Errorf("a third command offering --clear is not a new site; before %v, after %v", before, after)
	}
}

func flagSiteKeys(root *cobra.Command) map[string]bool {
	got := map[string]bool{}
	for _, s := range sharedFlagSites(root) {
		got[s.Key] = true
	}
	return got
}
