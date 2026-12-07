package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// TestEveryNumericGlobalFlagStatesItsDomain derives the set that needs a domain
// from the live flag set rather than from globalFlagDomains itself, so a new
// counting or measuring global flag is red until somebody says what it accepts.
//
// Both directions are checked. A row for a flag that no longer exists is the
// same kind of rot a stale manifest entry is: the ledger has stopped describing
// the code.
func TestEveryNumericGlobalFlagStatesItsDomain(t *testing.T) {
	// The pflag types whose values can be out of range at all. A bool's domain
	// is the two values pflag parses and a string's is decided by whatever
	// consumes it (--dir by config.Load), so neither is a site.
	measured := map[string]bool{
		"int": true, "int8": true, "int16": true, "int32": true, "int64": true,
		"uint": true, "uint8": true, "uint16": true, "uint32": true, "uint64": true,
		"float32": true, "float64": true, "duration": true,
	}

	stated := map[string]bool{}
	for _, d := range globalFlagDomains {
		if stated[d.Name] {
			t.Errorf("globalFlagDomains states --%s twice", d.Name)
		}
		stated[d.Name] = true
		if rootCmd.PersistentFlags().Lookup(d.Name) == nil && !declaredInTree(d.Name) {
			t.Errorf("globalFlagDomains states a domain for --%s, which no command declares", d.Name)
		}
	}

	var need int
	rootCmd.PersistentFlags().VisitAll(func(f *pflag.Flag) {
		if !measured[f.Value.Type()] {
			return
		}
		need++
		if !stated[f.Name] {
			t.Errorf("--%s is a %s and states no domain — add a row to globalFlagDomains saying which values it accepts "+
				"(H-25: a flag accepts the values it says it accepts, and never reinterprets one it cannot honour)",
				f.Name, f.Value.Type())
		}
	})
	if need == 0 {
		t.Fatal("no global flag has a measurable type — the walk has stopped matching")
	}

	// --top left the root for its readers (D-385) and kept its row: the
	// domain check is what refuses `--top -1` on every one of them.
	if !stated["top"] || !declaredInTree("top") {
		t.Error("--top lost its domain row or every declaration — the refusal of a negative row count has no subject")
	}
}

// declaredInTree reports whether any command declares the local flag name.
func declaredInTree(name string) bool {
	found := false
	walkCommandTree(rootCmd, func(c *cobra.Command) {
		if declaresFlag(c, name, "") {
			found = true
		}
	})
	return found
}

// TestGlobalFlagDomainsRefuseWhatTheyCannotHonour drives the real entry point,
// because what the rule is about is the value that reached the flag and only
// cobra's parse decides that.
//
// The legal values are asserted beside the illegal ones: without them, "refuse
// a bad bound" is satisfied by refusing every bound. They pass through the
// contract and fail on the unconfigured instance one layer down, which is what
// makes each row an assertion about ORDER rather than about erroring at all.
func TestGlobalFlagDomainsRefuseWhatTheyCannotHonour(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		refuse bool
		names  string // a phrase the refusal must contain
	}{
		{args: []string{"ent", "ls", "--top", "-1"}, refuse: true, names: "--top counts the rows"},
		{args: []string{"ent", "ls", "--top", "-999"}, refuse: true, names: "--top counts the rows"},
		{args: []string{"ent", "ls", "--top", "0"}, refuse: false},
		{args: []string{"ent", "ls", "--top", "10"}, refuse: false},
		{args: []string{"ent", "ls", "--tokensmax", "-5"}, refuse: true, names: "--tokensmax counts the tokens"},
		{args: []string{"ent", "ls", "--tokensmax", "0"}, refuse: false},
		{args: []string{"health", "--timeout", "0s"}, refuse: true, names: "bounds every connection"},
		{args: []string{"health", "--timeout", "-1s"}, refuse: true, names: "bounds every connection"},
		{args: []string{"health", "--timeout", "1ns"}, refuse: false},
		{args: []string{"health", "--timeout", "5s"}, refuse: false},
	} {
		out, err := runCLI(t, tc.args...)
		got := errors.Is(err, errFlagContract)
		if got != tc.refuse {
			t.Errorf("hactl %s: refused=%v, want %v (err %v)", strings.Join(tc.args, " "), got, tc.refuse, err)
			continue
		}
		if !tc.refuse {
			continue
		}
		if !strings.Contains(err.Error(), tc.names) {
			t.Errorf("hactl %s: refusal %q does not say why", strings.Join(tc.args, " "), err)
		}
		if out != "" {
			t.Errorf("hactl %s wrote %.60q to stdout while refusing", strings.Join(tc.args, " "), out)
		}
	}
}

// TestATimeoutThatCannotBoundNeverReachesATransport is the sharp half of the
// domain rule, and the reason documenting `0 = unlimited` was not enough.
//
// `--timeout -1s` used to be installed as haapi.DefaultTimeout and arrive at
// net.Dialer as a deadline already in the past, so hactl reported `dial tcp:
// lookup <host>: i/o timeout` — a network failure invented out of a flag value,
// against a host that was up (#56). The check therefore runs in
// PersistentPreRunE, before the value is installed; this asserts the ordering
// by reading the package variable the transports read.
func TestATimeoutThatCannotBoundNeverReachesATransport(t *testing.T) {
	setFlagForTest(t, &flagTimeout, defaultTimeout)
	before := haapiDefaultTimeout()

	if _, err := runCLI(t, "health", "--timeout", "-1s"); !errors.Is(err, errFlagContract) {
		t.Fatalf("hactl health --timeout -1s: %v, want the flag contract to refuse it", err)
	}
	if after := haapiDefaultTimeout(); after != before {
		t.Errorf("a refused --timeout still reached the transports: DefaultTimeout is %s, was %s", after, before)
	}
	if after := haapiDefaultTimeout(); after <= 0 {
		t.Errorf("DefaultTimeout is %s — a non-positive bound reached the transports", after)
	}
}

// TestSinceIsDeclaredOnlyOnTheCommandsThatReadIt closes the structural half:
// the tree's `--since` declarations and sinceCommands are one set.
//
// It was 112 commands and nine readers. The gate is written over the live tree
// rather than over the list, so a command that grows the flag by hand — or an
// accidental return of the flag to the root's persistent set — fails here.
func TestSinceIsDeclaredOnlyOnTheCommandsThatReadIt(t *testing.T) {
	want := map[string]bool{}
	for _, c := range sinceCommands() {
		want[c.CommandPath()] = true
	}
	if len(want) != len(sinceCommands()) {
		t.Fatal("sinceCommands lists a command twice")
	}

	var declared []string
	walkCommandTree(rootCmd, func(c *cobra.Command) {
		if declaresFlag(c, "since", "") {
			declared = append(declared, c.CommandPath())
		}
	})
	sort.Strings(declared)
	if len(declared) == 0 {
		t.Fatal("no command declares --since — the walk has stopped matching")
	}
	for _, path := range declared {
		if !want[path] {
			t.Errorf("%s declares --since but is not in sinceCommands, so nothing proves it reads the window", path)
		}
		delete(want, path)
	}
	for path := range want {
		t.Errorf("sinceCommands names %s, which does not declare --since", path)
	}

	if rootCmd.PersistentFlags().Lookup("since") != nil {
		t.Error("--since is a root persistent flag again: it would be declared on every command in the tree, " +
			"which is the state #54 reported")
	}
}

// TestEveryCommandDeclaringSinceReadsIt is the behavioural half, and the reason
// sinceWindow exists at all: the declaration list is PROVEN to be the
// consumption list rather than asserted to be.
//
// Each of the nine is driven through the real entry point against the shared
// contract fixture with an explicit `--since`, and has to have consulted the
// window. `log` and `cc logs` read it only when the caller passes it — an unset
// --since deliberately leaves HA's whole buffer alone — which is why the flag is
// explicit here rather than defaulted.
func TestEveryCommandDeclaringSinceReadsIt(t *testing.T) {
	fixture := buildContractFixture(t)
	posArgs := contractPosArgs(fixture)

	for _, c := range sinceCommands() {
		path := strings.Join(cmdArgsOf(c), " ")
		extra, ok := posArgs[path]
		if !ok {
			t.Errorf("%s declares --since and has no fixture in contractPosArgs — nothing can drive it", path)
			continue
		}
		args := append([]string{"hactl", "--dir", fixture.dir}, cmdArgsOf(c)...)
		args = append(args, extra...)
		args = append(args, "--since", "1h")

		out, err := runArgs(t, args)
		if !sinceWasRead {
			t.Errorf("%s declares --since and never read the window (err %v, out %.80q) — "+
				"a flag a command does not act on is not a flag that command may declare", path, err, out)
		}
	}

	// The control. sinceWasRead is package state, so without a command that
	// leaves it false every row above would pass on a stale true — which is
	// the one way an instrumented gate can prove nothing while looking green.
	if _, err := runArgs(t, []string{"hactl", "--dir", fixture.dir, "area", "ls"}); err != nil {
		t.Fatalf("area ls against the fixture: %v", err)
	}
	if sinceWasRead {
		t.Error("area ls consulted the --since window — either the reset is not running, or a command that " +
			"cannot declare the flag is reading it anyway")
	}
}

// TestACommandThatCannotActOnSinceRefusesItAndSaysWhereItLives quantifies the
// other direction over the whole tree: for every command that is NOT one of the
// nine, `--since 1h` ends the command.
//
// The refusal has to come from the flag contract — no instance is configured
// here, so a command that got as far as talking to Home Assistant would fail
// with a different error and be caught. And it has to carry the flag's address:
// "unknown flag" alone would make a caller's next move a guess, which is
// precisely the asymmetry #48 reported one token to the left.
func TestACommandThatCannotActOnSinceRefusesItAndSaysWhereItLives(t *testing.T) {
	assertFlagRefusedOutsideItsReaders(t, sinceCommands(), "--since", "1h")
}

// assertFlagRefusedOutsideItsReaders walks the tree and requires every command
// not in readers to refuse `flag value` through the flag contract, with the
// flag's address and nothing on stdout.
func assertFlagRefusedOutsideItsReaders(t *testing.T, readers []*cobra.Command, flag, value string) {
	t.Helper()
	consumes := map[string]bool{}
	for _, c := range readers {
		consumes[c.CommandPath()] = true
	}

	var checked int
	walkCommandTree(rootCmd, func(c *cobra.Command) {
		if consumes[c.CommandPath()] {
			return
		}
		checked++
		args := append(cmdArgsOf(c), flag, value)
		out, err := runCLI(t, args...)
		if !errors.Is(err, errFlagContract) {
			t.Errorf("hactl %s: err = %v (out %.60q), want the flag contract to refuse %s",
				strings.Join(args, " "), err, out, flag)
			return
		}
		if !strings.Contains(err.Error(), "it is declared by:") {
			t.Errorf("hactl %s: refusal %q does not say where %s lives", strings.Join(args, " "), err, flag)
		}
		if out != "" {
			t.Errorf("hactl %s wrote %.60q to stdout while refusing", strings.Join(args, " "), out)
		}
	})
	if checked < 80 {
		t.Fatalf("only %d commands were checked — the walk has stopped matching", checked)
	}
}

// TestUnknownFlagOffersTheNearestFlagTheCommandTakes is #48: a mistyped flag
// gets the help a mistyped command has always got.
//
// The contrast row is the whole point. `hactl ento ls` has answered with cobra's
// "Did you mean this?" block for as long as the tree has existed, and
// `hactl ent ls --tpo` answered with four words — so a caller correcting itself
// got a strictly weaker signal for the half of the command line it is more
// likely to get wrong.
func TestUnknownFlagOffersTheNearestFlagTheCommandTakes(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"ent", "ls", "--tpo", "5"}, "did you mean --top?"},
		{[]string{"ent", "ls", "--jso"}, "did you mean --json?"},
		{[]string{"ent", "ls", "--patern", "x"}, "did you mean --pattern?"},
		{[]string{"ent", "ls", "--dmain", "light"}, "did you mean --domain?"},
		{[]string{"health", "--timout", "5s"}, "did you mean --timeout?"},
	} {
		out, err := runCLI(t, tc.args...)
		if err == nil {
			t.Errorf("hactl %s was accepted", strings.Join(tc.args, " "))
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("hactl %s: %q does not offer %q", strings.Join(tc.args, " "), err, tc.want)
		}
		// pflag's own words stay the first line: they are what a caller
		// matching on hactl's output already sees, and the help is an addition.
		if !strings.HasPrefix(err.Error(), "unknown flag: --") {
			t.Errorf("hactl %s: %q no longer begins with pflag's own message", strings.Join(tc.args, " "), err)
		}
		if out != "" {
			t.Errorf("hactl %s wrote %.60q to stdout while refusing", strings.Join(tc.args, " "), out)
		}
	}

	// The control: a flag nothing in the tree resembles gets no invented
	// suggestion. Without it, "offer the nearest" is satisfied by offering
	// something for everything.
	_, err := runCLI(t, "ent", "ls", "--zzzzqqqq")
	if err == nil {
		t.Fatal("hactl ent ls --zzzzqqqq was accepted")
	}
	if strings.Contains(err.Error(), "did you mean") {
		t.Errorf("a flag resembling nothing was answered with a suggestion: %q", err)
	}
}

// TestUnknownFlagNameReadsPflagsOwnErrors guards the one place this file
// depends on somebody else's wording.
//
// pflag reports an unknown flag as a plain error, so the message is the only
// carrier. Both forms are produced BY pflag here rather than written out as
// literals, so a wording change upstream fails this test instead of silently
// turning every suggestion off — the shape a closure gate is most exposed to.
func TestUnknownFlagNameReadsPflagsOwnErrors(t *testing.T) {
	set := pflag.NewFlagSet("probe", pflag.ContinueOnError)
	set.SetOutput(&strings.Builder{})
	set.String("known", "", "")

	long := set.Parse([]string{"--nosuchflag"})
	if long == nil {
		t.Fatal("pflag accepted --nosuchflag")
	}
	if name, short := unknownFlagName(long); name != "nosuchflag" || short != "" {
		t.Errorf("unknownFlagName(%q) = (%q, %q), want (%q, \"\")", long, name, short, "nosuchflag")
	}

	short := set.Parse([]string{"-q"})
	if short == nil {
		t.Fatal("pflag accepted -q")
	}
	if name, sh := unknownFlagName(short); name != "" || sh != "q" {
		t.Errorf("unknownFlagName(%q) = (%q, %q), want (\"\", %q)", short, name, sh, "q")
	}

	if name, sh := unknownFlagName(errors.New("some other failure")); name != "" || sh != "" {
		t.Errorf("unknownFlagName read a flag out of an unrelated error: (%q, %q)", name, sh)
	}
}

// TestEditDistance pins the measure the suggestions are built on, including the
// two shapes the reported typos take: a transposition (`tpo`) and a truncation
// (`jso`).
func TestEditDistance(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"top", "top", 0},
		{"tpo", "top", 2},
		{"jso", "json", 1},
		{"", "json", 4},
		{"json", "", 4},
		{"pattern", "patern", 1},
		{"füll", "full", 1}, // runes, not bytes
	} {
		if got := editDistance(tc.a, tc.b); got != tc.want {
			t.Errorf("editDistance(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

// TestVersionFlagAndVersionCommandAgreeInBothModes is #13: two spellings of one
// question, one answer.
//
// `hactl --version --json` printed the plain banner in either flag order while
// `hactl version --json` printed JSON, because cobra answers its built-in
// version flag from a template string that cannot read a flag. The plain form
// is asserted too — the Homebrew formula's `test do` runs it (homebrew-tap/
// hactl.rb, mirrored from .goreleaser.yaml).
func TestVersionFlagAndVersionCommandAgreeInBothModes(t *testing.T) {
	for _, mode := range [][]string{nil, {"--json"}} {
		flagForm := runOut(t, append([]string{"hactl", "--version"}, mode...))
		// Order must not decide it either: the reported symptom was identical
		// for `--version --json` and `--json --version`.
		reversed := runOut(t, append(append([]string{"hactl"}, mode...), "--version"))
		cmdForm := runOut(t, append([]string{"hactl", "version"}, mode...))

		switch {
		case flagForm == "":
			t.Errorf("hactl --version %v printed nothing", mode)
		case flagForm != cmdForm:
			t.Errorf("hactl --version %v printed %.80q, hactl version %v printed %.80q — "+
				"two spellings of one question must answer the same", mode, flagForm, mode, cmdForm)
		case flagForm != reversed:
			t.Errorf("flag order changed the answer: %.80q vs %.80q", flagForm, reversed)
		}
	}

	if !strings.HasPrefix(runOut(t, []string{"hactl", "--version"}), "hactl ") {
		t.Error("hactl --version no longer starts with \"hactl \" — the Homebrew formula's test runs this form")
	}
	if !strings.HasPrefix(strings.TrimSpace(runOut(t, []string{"hactl", "--version", "--json"})), "{") {
		t.Error("hactl --version --json is not a JSON document")
	}
}

// runArgs drives the real entry point with a complete argv, including the
// binary name — runCLI's counterpart for the cases that need a global flag
// AHEAD of the subcommand (`hactl --json --version`), which the caller cannot
// express by appending.
func runArgs(t *testing.T, args []string) (string, error) {
	t.Helper()
	buf := new(bytes.Buffer)
	err := RunWithOutput(args, buf)
	return buf.String(), err
}

// runOut runs args through the real entry point and returns stdout, failing on
// an error: every caller here asserts on an ANSWER.
func runOut(t *testing.T, args []string) string {
	t.Helper()
	out, err := runArgs(t, args)
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return out
}

// haapiDefaultTimeout is the bound the three transports read.
func haapiDefaultTimeout() time.Duration { return haapi.DefaultTimeout }

// jsonReachClaim is the sentence in docs/manual.md that enumerates the commands
// that refuse `--json`.
const jsonReachClaim = "**Commands that refuse `--json`:**"

// TestJSONIsRefusedWhereItIsInert is D-385 (b), over the live tree.
//
// These commands used to ACCEPT --json and ignore it: `rtfm --json` printed
// Markdown at exit 0, `config file --raw --json` printed YAML, `cache clear
// --json` one line of prose — and a manual sentence was the only place the gap
// was written down. That sentence was hand-written and wrong both ways at once
// (#12), and even when right it documented a defect H-25 says to remove.
//
// Every command carrying the annotation (and cobra's own help/completion) is
// run with --json and must be refused before it runs: the flag contract's
// error, exit 1, and on stdout only the machine class a --json caller asked
// for (D-383) — `usage`, with the reason. The manual's sentence is held to the
// same set, and every leaf the token-cap rule calls verbatim is in it.
func TestJSONIsRefusedWhereItIsInert(t *testing.T) {
	rootCmd.InitDefaultHelpCmd()
	rootCmd.InitDefaultCompletionCmd()
	named := commandsTheManualExcludesFromJSON(t)
	fixture := buildContractFixture(t)
	posArgs := contractPosArgs(fixture)
	drive := inertCommandArgs(t)

	want := map[string]bool{"help": true, "completion": true}
	for _, j := range jsonInertCommands() {
		want[strings.Join(cmdArgsOf(j.cmd), " ")] = true
	}
	for _, leaf := range leafCommands(rootCmd) {
		path := strings.Join(cmdArgsOf(leaf), " ")
		if verbatimByDesign[leaf.Name()] && jsonInertReason(leaf) == "" {
			t.Errorf("`%s` prints a document verbatim and does not refuse --json — annotate it in jsonInertCommands", path)
		}
	}

	for path := range want {
		if !named[path] {
			t.Errorf("`%s` refuses --json and the manual does not say so", path)
		}
		if _, swept := posArgs[path]; swept {
			t.Errorf("`%s` refuses --json, and TestJSONContract's fixture still drives it as a JSON command", path)
		}
		extra, ok := drive[path]
		if !ok {
			t.Errorf("`%s` refuses --json and this gate cannot drive it — add its arguments to inertCommandArgs", path)
			continue
		}
		assertJSONRefused(t, fixture.dir, append(strings.Fields(path), extra...))
	}
	for path := range named {
		if !want[path] {
			t.Errorf("the manual says `%s` refuses --json, and it does not carry the annotation", path)
		}
	}

	// The case the outputformat manifest used to exempt on the grounds that it
	// "composes with --json" (D-26), which it never did.
	assertJSONRefused(t, fixture.dir, []string{"config", "file", "configuration.yaml", "--raw"})

	// The control: `--json=false` asks for nothing, and the command answers.
	out, err := runArgs(t, []string{"hactl", "--dir", fixture.dir, "rtfm", "--json=false"})
	if err != nil || !strings.Contains(out, "#") {
		t.Errorf("rtfm --json=false: err %v, out %.60q — a flag set to false must not be refused", err, out)
	}
}

// assertJSONRefused runs args with --json and requires the refusal.
func assertJSONRefused(t *testing.T, dir string, args []string) {
	t.Helper()
	full := append([]string{"hactl", "--dir", dir}, args...)
	full = append(full, "--json")
	out, err := runArgs(t, full)
	line := strings.Join(args, " ") + " --json"
	if !errors.Is(err, errFlagContract) || cliExitCode(err) != 1 {
		t.Errorf("`%s`: err = %v (exit %d), want the flag contract's refusal at exit 1", line, err, cliExitCode(err))
		return
	}
	if !strings.Contains(err.Error(), "does not take --json: it ") {
		t.Errorf("`%s`: refusal %q does not say why", line, err)
	}
	var obj errorObject
	if jerr := json.Unmarshal([]byte(out), &obj); jerr != nil || obj.OK || obj.Error != classUsage {
		t.Errorf("`%s`: stdout %q is not the usage class a --json caller is owed (D-383)", line, out)
	}
}

// inertCommandArgs is what each refusing command needs to get past its own
// argument check, which cobra runs before the root's pre-run refuses the flag.
func inertCommandArgs(t *testing.T) map[string][]string {
	t.Helper()
	candidate := filepath.Join(t.TempDir(), "candidate.yaml")
	if err := os.WriteFile(candidate, []byte("alias: A document\nsequence: []\n"), 0o600); err != nil {
		t.Fatalf("writing the diff candidate: %v", err)
	}
	return map[string][]string{
		"auto cat":        {"morning"},
		"auto diff":       {"morning", "-f", candidate},
		"script cat":      {"wakeup"},
		"script diff":     {"wakeup", "-f", candidate},
		"helper cat":      {"guest_mode"},
		"tpl cat":         {"tpl1"},
		"config file":     {"configuration.yaml"},
		"config block":    {"template.yaml", "tpl1"},
		"rtfm":            nil,
		"cache refresh":   nil,
		"cache clear":     nil,
		"setup":           nil,
		"mcp":             nil,
		"policy activate": {"draft"},
		"agent add":       {"someone"},
		"help":            nil,
		"completion":      {"bash"},
	}
}

// commandsTheManualExcludesFromJSON reads the claim's backticked spans:
// "auto|script|helper|tpl cat" names four commands, "rtfm" names one.
func commandsTheManualExcludesFromJSON(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(surfaceRepoRoot(t), "docs", "manual.md"))
	if err != nil {
		t.Fatalf("reading the manual: %v", err)
	}
	idx := strings.Index(string(raw), jsonReachClaim)
	if idx < 0 {
		t.Fatalf("docs/manual.md no longer contains %q — the claim this gate enforces has moved or gone", jsonReachClaim)
	}
	claim := string(raw)[idx+len(jsonReachClaim):]
	// The enumeration ends at its parenthesis (or a dash, as it once did).
	for _, stop := range []string{" (", "\u2014"} {
		if end := strings.Index(claim, stop); end > 0 {
			claim = claim[:end]
		}
	}

	named := map[string]bool{}
	for span := range strings.SplitSeq(claim, "`") {
		fields := strings.Fields(strings.TrimSpace(strings.Trim(span, ",.: ")))
		switch len(fields) {
		case 1:
			for leaf := range strings.SplitSeq(fields[0], "|") {
				named[leaf] = true
			}
		case 2:
			for family := range strings.SplitSeq(fields[0], "|") {
				for leaf := range strings.SplitSeq(fields[1], "|") {
					named[family+" "+leaf] = true
				}
			}
		}
	}
	if len(named) == 0 {
		t.Fatal("no command was read out of the manual's claim — the parse has stopped matching")
	}
	return named
}

// TestSinceIsReadThroughOneAccessor holds sinceWindow's doc comment to the
// source.
//
// TestEveryCommandDeclaringSinceReadsIt means something only while sinceWindow
// really is the one read: a command that reached for `flagSince` directly would
// consume the window without recording it, and the proof that the declaration
// set is the consumption set would quietly become a proof about nothing. The
// two files allowed are the one that owns the accessor and the one that resets
// the value between in-process invocations.
func TestSinceIsReadThroughOneAccessor(t *testing.T) {
	assertVariableReadOnlyIn(t, "flagSince", "sinceWindow()", "since.go")
}

// assertVariableReadOnlyIn fails for every non-test file of internal/cmd that
// names variable, except root.go (which declares it and resets it between
// in-process invocations) and owners (the accessor's file, and any check that
// reads the raw value before a command runs).
func assertVariableReadOnlyIn(t *testing.T, variable, accessor string, owners ...string) {
	t.Helper()
	dir := filepath.Join(surfaceRepoRoot(t), "internal", "cmd")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading internal/cmd: %v", err)
	}
	allowed := map[string]bool{"root.go": true}
	for _, o := range owners {
		allowed[o] = true
	}

	var scanned int
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || allowed[name] {
			continue
		}
		scanned++
		src, readErr := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // dir is the repository's own internal/cmd and name comes from ReadDir over it
		if readErr != nil {
			t.Fatalf("reading %s: %v", name, readErr)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if strings.Contains(line, variable) {
				t.Errorf("%s:%d reads %s directly: %s\n"+
					"every consumer goes through %s, which is what makes the "+
					"declared-equals-read proof an observation rather than an assumption",
					name, i+1, variable, strings.TrimSpace(line), accessor)
			}
		}
	}
	if scanned < 30 {
		t.Fatalf("only %d files were scanned — the walk has stopped matching", scanned)
	}
}

// TestGuessedPreviewFlagSaysThePreviewIsTheDefault is D-345 (d). Agents guess
// `--dry-run`, `--preview`, `--plan` on a write, and hactl's preview IS the
// write without `--confirm` — so four words of pflag left the caller to guess
// again. The refusal now says what the caller was reaching for, on one line
// that keeps pflag's own words first, and stays the flag contract's (exit 1).
func TestGuessedPreviewFlagSaysThePreviewIsTheDefault(t *testing.T) {
	for _, name := range guessedPreviewFlags {
		flag := "--" + name
		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{"helper", "delete", flag, "x"},
				"unknown flag: " + flag + " — this command previews by default (run it without " + flag + "); add --confirm to apply"},
			{[]string{"ent", "ls", flag},
				"unknown flag: " + flag + " — this command does not write, so there is nothing to preview (run it without " + flag + ")"},
		} {
			out, err := runCLI(t, tc.args...)
			if !errors.Is(err, errFlagContract) {
				t.Errorf("hactl %s: err = %v, want the flag contract to refuse it", strings.Join(tc.args, " "), err)
				continue
			}
			if err.Error() != tc.want {
				t.Errorf("hactl %s:\n got %q\nwant %q", strings.Join(tc.args, " "), err, tc.want)
			}
			if out != "" {
				t.Errorf("hactl %s wrote %.60q to stdout while refusing", strings.Join(tc.args, " "), out)
			}
		}
	}

	// A group prints its help and writes nothing either way; it is answered as
	// before, and so is any other unknown flag on a write.
	if _, err := runCLI(t, "helper", "delete", "--bogus", "x"); err == nil || err.Error() != "unknown flag: --bogus" {
		t.Errorf("an unknown flag that is no preview guess must be answered as before, got %v", err)
	}
}

// TestGuessedPreviewFlagsAreNotDeclared holds D-345 (d)'s other half: these
// names are answered, never accepted. A command that declared one would make
// the hint above a lie for that command, and `--dry-run --confirm` a question.
func TestGuessedPreviewFlagsAreNotDeclared(t *testing.T) {
	for _, name := range guessedPreviewFlags {
		if rootCmd.PersistentFlags().Lookup(name) != nil {
			t.Errorf("--%s is a global flag; D-345 says the preview is the default, not a flag", name)
		}
		walkCommandTree(rootCmd, func(c *cobra.Command) {
			if declaresFlag(c, name, "") {
				t.Errorf("%s declares --%s; D-345 says the preview is the default, not a flag", c.CommandPath(), name)
			}
		})
	}
}

// TestJSONIsRefusedWhereOnlyHelpWouldAnswer — a command group (`hactl ent`,
// the root itself) and `--help` print help text, never JSON; under --json they
// exited 0 with prose on stdout (#285 review). They refuse it like every other
// command --json cannot reach (D-385 (b)), and the `--json=false` control
// still prints the help.
func TestJSONIsRefusedWhereOnlyHelpWouldAnswer(t *testing.T) {
	fixture := buildContractFixture(t)
	var groups int
	for _, c := range append([]*cobra.Command{rootCmd}, rootCmd.Commands()...) {
		if !isFamilyGroup(c) || c.Hidden {
			continue
		}
		groups++
		assertJSONRefused(t, fixture.dir, cmdArgsOf(c))
	}
	if groups < 10 {
		t.Fatalf("only %d command groups found — the walk has stopped matching", groups)
	}
	assertJSONRefused(t, fixture.dir, []string{"ent", "ls", "--help"})
	if out, err := runArgs(t, []string{"hactl", "--dir", fixture.dir, "ent", "--json=false"}); err != nil || !strings.Contains(out, "Usage:") {
		t.Errorf("`ent --json=false`: err %v, want the help:\n%s", err, out)
	}
}
