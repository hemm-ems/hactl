package cmd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/hemm-ems/hactl/internal/mcpserver"
)

// vocabularyLeaves is every command a caller runs for an answer: the leaves
// and the runnable groups (`log`), deprecated spellings included, cobra's own
// help and completion left out.
func vocabularyLeaves(t *testing.T) []*cobra.Command {
	t.Helper()
	var out []*cobra.Command
	for _, path := range LeafCommandPaths() {
		c, _, err := rootCmd.Find(strings.Fields(path)[1:])
		if err != nil {
			t.Fatalf("%q: %v", path, err)
		}
		if c == rootCmd || isCobraBuiltin(c) {
			continue
		}
		out = append(out, c)
	}
	if len(out) < 100 {
		t.Fatalf("found only %d commands — the walk has stopped finding the tree", len(out))
	}
	return out
}

// specFor is the vocabulary row that governs c: its verb's, or the verb's
// exception for c's path.
func specFor(c *cobra.Command) (verbSpec, bool) {
	spec, ok := verbVocabulary[c.Name()]
	if !ok {
		return verbSpec{}, false
	}
	if ex, ok := spec.except[c.CommandPath()]; ok {
		return ex, true
	}
	return spec, true
}

// sharedVerbWords are the words that are a verb of their own AND a synonym of
// another verb: a hint only in a family that has no leaf of that name. Any
// other overlap is a leaf named with a synonym — the thing D-361 forbids.
var sharedVerbWords = map[string]string{
	"add":      "`agent add` (owner); elsewhere a guess for create",
	"apply":    "`auto|script apply`; on dash a guess for save, on policy for activate",
	"cat":      "`auto|script|helper|tpl cat`; on config a guess for file",
	"check":    "`policy check`; on ref a guess for validate, at the root for health",
	"clear":    "`stats|cache clear`; on config trash a guess for empty",
	"delete":   "`… delete`; on stats a guess for clear",
	"grep":     "root and `dash grep`; on ref a guess for scan",
	"health":   "root `health`; on companion a guess for status",
	"log":      "root `log`; on companion a guess for logs",
	"logs":     "`cc|companion logs`; at the root a guess for log",
	"ls":       "`… ls`; on config a guess for entries",
	"rename":   "`ent rename`; on ref and dash a guess for replace",
	"restore":  "`config restore`, `config trash restore`; on auto a guess for rollback",
	"rm":       "`config rm`; elsewhere a guess for delete",
	"run":      "`script run`; on svc a guess for call",
	"status":   "`cache|companion status`; at the root a guess for health",
	"save":     "`dash save`; on config a guess for write",
	"write":    "`config write`; elsewhere a guess for apply and save",
	"validate": "`ref validate`; on policy a guess for lint",
	"create":   "`… create`; on agent a guess for add",
}

// TestCommandVocabulary (D-361) holds every command of the live tree to the
// dictionary: its name is a verb of verbVocabulary, its MCP class and its
// --confirm are the verb's, a write's row in the manual's "What each write
// command checks" table charges one of the verb's policy verbs, --confirm and
// "(dry-run by default)" go together, a family holding a write says so, and
// every placeholder is snake_case.
func TestCommandVocabulary(t *testing.T) {
	assertVocabularyRowsAreDecided(t)
	writeRows := manualWriteTableRows(t)
	leaves := vocabularyLeaves(t)
	for _, c := range leaves {
		assertLeafSpeaksTheVocabulary(t, c, writeRows)
	}
	assertEveryVerbIsSpoken(t, leaves)
	for _, fam := range familyGroups(rootCmd) {
		if holdsWrite(fam) && !namesAWrite(fam.Short) {
			t.Errorf("%s holds a write command, and its Short %q names none (\"manage\" or a write verb, D-382)",
				fam.CommandPath(), fam.Short)
		}
	}
}

// assertVocabularyRowsAreDecided: every verb cites a row decisions.md has, and
// no synonym is another verb's name unless sharedVerbWords records why.
func assertVocabularyRowsAreDecided(t *testing.T) {
	t.Helper()
	decisions := readRepoFile(t, "docs", "decisions.md")
	for verb, spec := range verbVocabulary {
		for _, d := range append([]int{spec.decision}, exceptDecisions(spec)...) {
			if !strings.Contains(decisions, fmt.Sprintf("| D-%d |", d)) {
				t.Errorf("verb %q cites D-%d, which docs/decisions.md has no row for", verb, d)
			}
		}
		for _, s := range spec.synonyms {
			if s == verb {
				t.Errorf("verb %q lists itself as a synonym", verb)
			}
			if _, isVerb := verbVocabulary[s]; isVerb && sharedVerbWords[s] == "" {
				t.Errorf("%q is a verb and a synonym of %q: a leaf named with another verb's synonym "+
					"is what the dictionary forbids (D-361) — rename the leaf, or record the overlap in sharedVerbWords", s, verb)
			}
		}
	}
	for word := range sharedVerbWords {
		if _, ok := verbVocabulary[word]; !ok {
			t.Errorf("sharedVerbWords names %q, which is no verb: delete the line", word)
		}
	}
}

// assertEveryVerbIsSpoken: a row of the dictionary is a verb some live command
// is named with — a row only deprecated spellings use would keep a word the
// tree no longer teaches. The one kind of row that may is marked aliasOnly,
// and it must hold deprecated spellings alone, so it goes red the release the
// alias is removed and the row with it is forgotten.
func assertEveryVerbIsSpoken(t *testing.T, leaves []*cobra.Command) {
	t.Helper()
	live, deprecated := map[string]int{}, map[string]int{}
	for _, c := range leaves {
		if isDeprecatedCommand(c) {
			deprecated[c.Name()]++
		} else {
			live[c.Name()]++
		}
	}
	for verb, spec := range verbVocabulary {
		switch {
		case spec.aliasOnly && (live[verb] > 0 || deprecated[verb] == 0):
			t.Errorf("verb %q is marked aliasOnly and names %d live and %d deprecated commands: "+
				"an alias-only row names deprecated spellings alone — delete the row with its last alias (D-379)",
				verb, live[verb], deprecated[verb])
		case !spec.aliasOnly && live[verb] == 0:
			t.Errorf("verb %q names no live command (%d deprecated): a verb nothing is named with is no word of the tree — "+
				"delete the row, or mark it aliasOnly while a deprecated spelling still uses it (D-379)", verb, deprecated[verb])
		}
		for path := range spec.except {
			if c, _, err := rootCmd.Find(strings.Fields(path)[1:]); err != nil || c.CommandPath() != path || isDeprecatedCommand(c) {
				t.Errorf("verb %q has an exception for %s, which is no live command", verb, path)
			}
		}
	}
}

// assertLeafSpeaksTheVocabulary holds one command to its verb's row.
func assertLeafSpeaksTheVocabulary(t *testing.T, c *cobra.Command, writeRows [][2]string) {
	t.Helper()
	path := c.CommandPath()
	spec, ok := specFor(c)
	if !ok {
		t.Errorf("%s: %q is no verb of the dictionary — a new verb is a new verbVocabulary row and a decision (D-361); "+
			"a synonym of an existing one is the existing name", path, c.Name())
		return
	}
	if class, _ := mcpClass(c, nil); class != spec.class {
		t.Errorf("%s: MCP class %v, but the verb %q is %v (D-%d)", path, class, c.Name(), spec.class, spec.decision)
	}
	hasConfirm := c.Flags().Lookup("confirm") != nil
	if hasConfirm != spec.confirm {
		t.Errorf("%s: --confirm %v, but the verb %q says %v (D-%d)", path, hasConfirm, c.Name(), spec.confirm, spec.decision)
	}
	if spec.class != mcpserver.ClassWrite && len(spec.policy) > 0 {
		t.Errorf("verb %q is no write and lists policy verbs %v", c.Name(), spec.policy)
	}
	if isDeprecatedCommand(c) {
		return // a deprecated spelling's texts name its replacement; the manual never teaches it
	}
	if says := strings.HasSuffix(c.Short, "(dry-run by default)"); says != hasConfirm {
		t.Errorf("%s: --confirm is %v, and its Short %q ending in \"(dry-run by default)\" is %v (D-382)",
			path, hasConfirm, c.Short, says)
	}
	for _, p := range placeholders(c.Use) {
		if strings.Contains(p, "-") {
			t.Errorf("%s: placeholder %s is not snake_case (D-382)", path, p)
		}
	}
	if spec.class == mcpserver.ClassWrite {
		assertWriteRowChargesTheVerb(t, writeRows, c, spec)
	}
}

func exceptDecisions(spec verbSpec) []int {
	out := make([]int, 0, len(spec.except))
	for _, ex := range spec.except {
		out = append(out, ex.decision)
	}
	return out
}

// placeholders are the argument names of a Use line: its words in <> or [].
func placeholders(use string) []string {
	var out []string
	for _, f := range strings.Fields(use)[1:] {
		if strings.HasPrefix(f, "<") || strings.HasPrefix(f, "[") {
			out = append(out, f)
		}
	}
	return out
}

// manualWriteTableRows reads the rows of the manual's "What each write
// command checks" table: the command cell and the checks cell.
func manualWriteTableRows(t *testing.T) [][2]string {
	t.Helper()
	text := readRepoFile(t, "docs", "manual.md")
	start := strings.Index(text, "**What each write command checks.**")
	if start < 0 {
		t.Fatal("the manual has no \"What each write command checks\" table")
	}
	var rows [][2]string
	inTable := false
	for line := range strings.SplitSeq(text[start:], "\n") {
		if !strings.HasPrefix(line, "|") {
			if inTable {
				break
			}
			continue
		}
		inTable = true
		cells := strings.Split(line, "|")
		if len(cells) < 3 || strings.HasPrefix(strings.TrimSpace(cells[1]), "---") || strings.TrimSpace(cells[1]) == "command" {
			continue
		}
		rows = append(rows, [2]string{cells[1], strings.Join(cells[2:len(cells)-1], "|")})
	}
	if len(rows) < 25 {
		t.Fatalf("read %d rows of the write table — the reader has stopped matching it", len(rows))
	}
	return rows
}

// policyVerbWord is a charge in the checks cell: a policy verb opening a code
// span, "`edit script:{x}/config`" or "`create` on …" — not the word in the
// command cell ("`script create`") or in the prose around the charges.
var policyVerbWord = regexp.MustCompile("`(create|edit|delete|control)[` ]")

// assertWriteRowChargesTheVerb: the rows that name c in their command cell —
// there is at least one — each charge one of the verb's policy verbs in their
// checks cell.
func assertWriteRowChargesTheVerb(t *testing.T, rows [][2]string, c *cobra.Command, spec verbSpec) {
	t.Helper()
	path := strings.TrimPrefix(c.CommandPath(), "hactl ")
	found := false
	for _, row := range rows {
		if !cellNamesCommand(row[0], path) {
			continue
		}
		found = true
		var charged []string
		for _, m := range policyVerbWord.FindAllStringSubmatch(row[1], -1) {
			charged = append(charged, m[1])
		}
		if !slices.ContainsFunc(spec.policy, func(v string) bool { return slices.Contains(charged, v) }) {
			t.Errorf("%s: its row in the manual's write table charges %v, none of the verb %q's policy verbs %v",
				c.CommandPath(), charged, c.Name(), spec.policy)
		}
	}
	if !found {
		t.Errorf("%s writes and has no row in the manual's \"What each write command checks\" table", c.CommandPath())
	}
}

// cellNamesCommand reports whether a table cell names path in a code span:
// "`path`", "`path <x>`", "`path --flag`".
func cellNamesCommand(cell, path string) bool {
	for i := 0; ; {
		j := strings.Index(cell[i:], "`"+path)
		if j < 0 {
			return false
		}
		end := i + j + 1 + len(path)
		if end < len(cell) && (cell[end] == '`' || cell[end] == ' ') {
			return true
		}
		i = end
	}
}

func familyGroups(root *cobra.Command) []*cobra.Command {
	var out []*cobra.Command
	for _, c := range root.Commands() {
		if isFamilyGroup(c) {
			out = append(out, c)
		}
		out = append(out, familyGroups(c)...)
	}
	return out
}

func holdsWrite(c *cobra.Command) bool {
	for _, sub := range c.Commands() {
		if isDeprecatedCommand(sub) {
			continue
		}
		if class, _ := mcpClass(sub, nil); class == mcpserver.ClassWrite || class == mcpserver.ClassOwner {
			return true
		}
		if holdsWrite(sub) {
			return true
		}
	}
	return false
}

func namesAWrite(short string) bool {
	for _, w := range strings.FieldsFunc(strings.ToLower(short), func(r rune) bool {
		return (r < 'a' || r > 'z') && r != '-'
	}) {
		if w == "manage" {
			return true
		}
		if spec, ok := verbVocabulary[w]; ok && (spec.class == mcpserver.ClassWrite || spec.class == mcpserver.ClassOwner) {
			return true
		}
	}
	return false
}

// runInProcess runs one hactl command line in this process.
func runInProcess(t *testing.T, args ...string) error {
	t.Helper()
	var buf bytes.Buffer
	return RunWithOutput(append([]string{"hactl"}, args...), &buf)
}

func readRepoFile(t *testing.T, parts ...string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(append([]string{surfaceRepoRoot(t)}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestVerbSynonymsAreHints (D-361): every synonym is installed as SuggestFor
// on the leaves spelled with its verb, in every family with no leaf of that
// name, and an unknown subcommand that is a synonym is answered with the
// verb it stands for alone — `auto rm` is delete, not the edit-distance
// neighbour ls.
func TestVerbSynonymsAreHints(t *testing.T) {
	installVerbSynonyms()
	for _, c := range vocabularyLeaves(t) {
		spec, ok := verbVocabulary[c.Name()]
		if !ok || isFamilyGroup(c) {
			continue
		}
		for _, s := range spec.synonyms {
			if childNamedExactly(c.Parent(), s) != nil {
				if slices.Contains(c.SuggestFor, s) {
					t.Errorf("%s suggests itself for %q, which its family has as a command", c.CommandPath(), s)
				}
				continue
			}
			if !slices.Contains(c.SuggestFor, s) {
				t.Errorf("%s: synonym %q is not installed as SuggestFor", c.CommandPath(), s)
			}
		}
	}

	for _, tc := range []struct {
		line []string
		want []string
	}{
		{[]string{"auto", "rm", "x"}, []string{"delete"}},
		{[]string{"auto", "remove", "x"}, []string{"delete"}},
		{[]string{"auto", "list"}, []string{"ls"}},
		{[]string{"auto", "undo"}, []string{"rollback"}},
		{[]string{"stats", "delete", "x"}, []string{"clear"}},
		{[]string{"config", "remove", "x"}, []string{"delete", "rm"}},
		{[]string{"config", "trash", "clear"}, []string{"empty"}},
		{[]string{"ref", "check"}, []string{"validate"}},
		{[]string{"svc", "run", "light.turn_on"}, []string{"call"}},
		{[]string{"dash", "apply"}, []string{"save"}},
		{[]string{"tpl", "render", "{{ 1 }}"}, []string{"eval"}},
		{[]string{"status"}, []string{"health"}},
	} {
		err := runInProcess(t, tc.line...)
		if err == nil || !strings.Contains(err.Error(), "unknown command") {
			t.Errorf("hactl %s: %v, want an unknown-command refusal", strings.Join(tc.line, " "), err)
			continue
		}
		got := suggestedCommands(err.Error())
		if !slices.Equal(got, tc.want) {
			t.Errorf("hactl %s suggests %v, want %v:\n%s", strings.Join(tc.line, " "), got, tc.want, err)
		}
	}
}

// suggestedCommands reads cobra's "Did you mean this?" block.
func suggestedCommands(msg string) []string {
	_, rest, ok := strings.Cut(msg, "Did you mean this?\n")
	if !ok {
		return nil
	}
	var out []string
	for line := range strings.SplitSeq(rest, "\n") {
		if !strings.HasPrefix(line, "\t") {
			break
		}
		out = append(out, strings.TrimSpace(line))
	}
	sort.Strings(out)
	return out
}

// TestFlagSynonymsAreNeverDeclared (D-361): no command declares a guessed
// flag name beside the canonical flag it is a guess for (a hidden deprecated
// spelling aside) — `device ls --name` is a filter of its own beside
// --pattern, D-381 — every canonical flag is one some command shows, and no
// guess stands for two canonicals, so the hint can never contradict the
// command it answers or depend on map order (flagSynonymHint's maprange proof).
func TestFlagSynonymsAreNeverDeclared(t *testing.T) {
	shown := map[string]bool{}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		c.Flags().VisitAll(func(f *pflag.Flag) {
			if f.Hidden {
				return
			}
			shown[f.Name] = true
			for _, g := range flagSynonyms[f.Name] {
				if gf := c.Flags().Lookup(g); gf != nil && !gf.Hidden {
					t.Errorf("%s declares --%s beside --%s, and flagSynonyms calls it a guess for --%s",
						c.CommandPath(), g, f.Name, f.Name)
				}
			}
		})
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd)
	owner := map[string]string{}
	for canonical, guesses := range flagSynonyms {
		if !shown[canonical] {
			t.Errorf("flagSynonyms: --%s is no flag of any command", canonical)
		}
		for _, g := range guesses {
			if prev, dup := owner[g]; dup {
				t.Errorf("flagSynonyms: --%s is a guess for both --%s and --%s", g, prev, canonical)
			}
			owner[g] = canonical
		}
	}
	for _, g := range guessedPreviewFlags {
		if _, dup := owner[g]; dup {
			t.Errorf("--%s is in flagSynonyms and guessedPreviewFlags; the preview hint answers it", g)
		}
	}
}

// TestFlagSynonymHintNamesTheCommandsOwnFlag (D-361, review F, F-2): a
// guessed flag is answered with the command's own flag before cross-command
// matches and edit distance.
func TestFlagSynonymHintNamesTheCommandsOwnFlag(t *testing.T) {
	for _, tc := range []struct {
		line []string
		want string
		not  string
	}{
		{[]string{"ent", "ls", "--type", "sensor"}, "--domain", "--top"},
		{[]string{"auto", "ls", "--filter", "x"}, "--pattern", "device ls"},
		{[]string{"companion", "logs", "--errors"}, "--level", "hactl log"},
		{[]string{"config", "entries", "--platform", "hue"}, "--integration", ""},
		{[]string{"ent", "ls", "--limit", "3"}, "--top", ""},
		{[]string{"svc", "call", "light.turn_on", "--yes"}, "--confirm", ""},
		{[]string{"ent", "hist", "sensor.x", "--statistics"}, "--long-term", ""},
	} {
		err := runInProcess(t, tc.line...)
		if err == nil {
			t.Errorf("hactl %s ran; want an unknown-flag refusal", strings.Join(tc.line, " "))
			continue
		}
		msg := err.Error()
		if !strings.Contains(msg, "this command spells it "+tc.want) || (tc.not != "" && strings.Contains(msg, tc.not)) {
			t.Errorf("hactl %s:\n%s\nwant the hint %q and not %q", strings.Join(tc.line, " "), msg, tc.want, tc.not)
		}
	}
	// floor create --level is a storey number: a log-level guess is not
	// answered with it.
	if hint := flagSynonymHint(floorCreateCmd, "severity"); hint != "" {
		t.Errorf("floor create --severity hinted %q; its --level is no log level", hint)
	}
}
