package cmd

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// TestEveryDocumentedInvocationIsReal reads every `hactl …` the written docs
// show a caller — fenced code blocks and inline code spans in the manual, the
// README, docs/**, INVARIANTS.md, CONTRIBUTING.md and integrations/** — and
// resolves each against the command tree: the command path must exist (a
// family followed by a word that is none of its subcommands is a ghost), and
// every flag on the line must be one that command takes, its own or a global
// one (D-378, #271).
//
// Before it, only the core's command list and the routing table were checked
// in the manual→tree direction (TestEveryCommandTheManualNamesExists); the
// workflow blocks, the command reference and every other document were read
// by nothing, so a renamed flag left its examples behind, and
// docs/HACTL_INTEGRATION.md taught eleven commands that never existed.
//
// A line that names a non-command on purpose — a negation, a ledger of what
// was rejected — goes in invocationExemptions with its reason; nothing else
// does.
func TestEveryDocumentedInvocationIsReal(t *testing.T) {
	rootCmd.InitDefaultHelpCmd()
	rootCmd.InitDefaultCompletionCmd()

	checked := 0
	used := map[string]bool{}
	for _, file := range documentedFiles(t) {
		raw, err := os.ReadFile(filepath.Join("..", "..", file)) //nolint:gosec // a repo document found by documentedFiles
		if err != nil {
			t.Fatal(err)
		}
		for _, inv := range documentedInvocations(string(raw)) {
			checked++
			issues := checkInvocation(rootCmd, inv.tokens)
			if len(issues) == 0 {
				continue
			}
			text := strings.Join(inv.tokens, " ")
			if key, ok := exemptInvocation(file, text); ok {
				used[key] = true
				continue
			}
			t.Errorf("%s:%d: `hactl %s` — %s", file, inv.line, text, strings.Join(issues, "; "))
		}
	}
	if checked < 400 {
		t.Fatalf("checked only %d invocations — the extractor has stopped matching the docs", checked)
	}
	for key := range invocationExemptions {
		if !used[key] {
			t.Errorf("invocation exemption %q matched nothing: delete it", key)
		}
	}
}

// invocationExemptions maps "<file>|<invocation prefix>" to why that line
// names something that is not a command, on purpose.
var invocationExemptions = map[string]string{
	"docs/manual.md|mcp --profile":        "a negation: the MCP section says there is no `hactl mcp --profile` (D-58)",
	"docs/manual.md|could not check":      "quoted output: the policy refusal's wording",
	"docs/manual.md|bug to report":        "quoted output: the policy refusal's wording",
	"docs/manual.md|adds":                 "quoted output: what `config trash restore` adds to a message",
	"docs/manual.md|agent kitchen-helper": "quoted output: the token name `agent add` gives an agent",
	"docs/llm-tuning.md|binary":           "prose: a build pipeline drawn with arrows",
	"docs/llm-tuning.md|auto ls --noisy":  "a proposal in the tuning notes, marked as one; no such flag exists",
}

func exemptInvocation(file, text string) (string, bool) {
	for key := range invocationExemptions {
		f, prefix, _ := strings.Cut(key, "|")
		if f == file && strings.HasPrefix(text, prefix) {
			return key, true
		}
	}
	return "", false
}

// documentedFiles is every file whose `hactl …` lines a caller may copy:
// repo-relative paths. docs/decisions.md is left out on purpose — it is the
// ledger of what was decided, and a row names the commands and flags it
// rejected or retired; so are dev/** (maintainers' notes, archives) and the
// tuning harness.
func documentedFiles(t *testing.T) []string {
	t.Helper()
	files := []string{"README.md", "INVARIANTS.md", "CONTRIBUTING.md"}
	for _, dir := range []string{"docs", "integrations"} {
		err := filepath.WalkDir(filepath.Join("..", "..", dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(filepath.Join("..", ".."), p)
			rel = filepath.ToSlash(rel)
			switch {
			case rel == "docs/decisions.md":
				return nil
			case strings.HasSuffix(rel, ".md"), strings.HasSuffix(rel, ".py"), strings.HasSuffix(rel, ".sh"),
				!strings.Contains(filepath.Base(rel), "."):
				files = append(files, rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(files)
	return files
}

type invocation struct {
	line   int
	tokens []string // the words after `hactl`
}

var (
	codeInvocationRe = regexp.MustCompile("(?:^|[\\s;|&$(`\"'])hactl((?:[ \\t]+[^\\s;|&#)`\"']+)*)")
	spanInvocationRe = regexp.MustCompile(`(?:^|[\s;|&(])hactl((?:[ \t]+[^\s;|&)]+)*)`)
	inlineSpanRe     = regexp.MustCompile("`([^`]*)`")
)

// documentedInvocations extracts the invocations of one document: in a fenced
// block every `hactl …` up to a shell separator or comment, elsewhere every
// `hactl …` inside an inline code span.
func documentedInvocations(text string) []invocation {
	var out []invocation
	inCode := false
	for i, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inCode = !inCode
			continue
		}
		var segs []string
		if inCode {
			for _, m := range codeInvocationRe.FindAllStringSubmatch(line, -1) {
				segs = append(segs, m[1])
			}
		} else {
			for _, span := range inlineSpanRe.FindAllStringSubmatch(line, -1) {
				for _, m := range spanInvocationRe.FindAllStringSubmatch(span[1], -1) {
					segs = append(segs, m[1])
				}
			}
		}
		for _, seg := range segs {
			// `claude mcp add hactl -- hactl mcp …`: a second `hactl` on the
			// line starts an invocation of its own.
			var toks []string
			for _, w := range append(strings.Fields(seg), "hactl") {
				if w != "hactl" {
					toks = append(toks, w)
					continue
				}
				if len(toks) > 0 {
					out = append(out, invocation{line: i + 1, tokens: toks})
				}
				toks = nil
			}
		}
	}
	return out
}

// globalValueFlags are the root's persistent flags that take a value as the
// next word.
var globalValueFlags = map[string]bool{"--dir": true, "--timeout": true, "--top": true, "--tokensmax": true}

// checkInvocation resolves the words after `hactl` against the tree and
// returns what does not exist: a ghost command, a ghost subcommand of a
// family, a deprecated command (the manual must not teach one), or a flag the
// command does not take. An empty result means the line is real.
func checkInvocation(root *cobra.Command, toks []string) []string {
	for len(toks) > 0 && strings.HasPrefix(toks[0], "-") {
		t0 := toks[0]
		toks = toks[1:]
		if globalValueFlags[t0] && len(toks) > 0 {
			toks = toks[1:]
		}
	}
	if len(toks) == 0 || !isCommandWord(toks[0]) {
		return nil // bare `hactl`, `hactl --dir x`, or prose like "hactl's"
	}
	c := root
	used := 0
	for _, w := range toks {
		if !isCommandWord(w) {
			break
		}
		next := childNamed(c, w)
		if next == nil {
			break
		}
		c, used = next, used+1
	}
	rest := toks[used:]
	var issues []string
	switch {
	case c == root:
		return []string{fmt.Sprintf("`%s` is not a command", toks[0])}
	case isFamilyGroup(c) && len(rest) > 0 && isCommandWord(rest[0]):
		issues = append(issues, fmt.Sprintf("`%s` is not a subcommand of `%s`", rest[0], c.CommandPath()))
	}
	if c.Deprecated != "" || strings.HasPrefix(c.Short, "Deprecated:") {
		issues = append(issues, fmt.Sprintf("`%s` is deprecated: %s", c.CommandPath(), c.Short))
	}
	for _, tok := range rest {
		if tok == "--" {
			break
		}
		for alt := range strings.SplitSeq(strings.Trim(tok, "[]()"), "|") {
			if issue := checkFlagToken(c, alt); issue != "" {
				issues = append(issues, issue)
			}
		}
	}
	return issues
}

var flagTokenRe = regexp.MustCompile(`^(--?)([A-Za-z][A-Za-z0-9-]*)`)

func checkFlagToken(c *cobra.Command, tok string) string {
	m := flagTokenRe.FindStringSubmatch(tok)
	if m == nil {
		return ""
	}
	dash, name := m[1], m[2]
	switch {
	case dash == "--":
		if lookupFlag(c, name) == nil {
			return fmt.Sprintf("`%s` takes no flag --%s", c.CommandPath(), name)
		}
	case len(name) == 1:
		if c.Flags().ShorthandLookup(name) == nil && c.InheritedFlags().ShorthandLookup(name) == nil {
			return fmt.Sprintf("`%s` takes no flag -%s", c.CommandPath(), name)
		}
	}
	return ""
}

func lookupFlag(c *cobra.Command, name string) *pflag.Flag {
	if f := c.Flags().Lookup(name); f != nil {
		return f
	}
	return c.InheritedFlags().Lookup(name)
}

func childNamed(c *cobra.Command, name string) *cobra.Command {
	for _, sub := range c.Commands() {
		if sub.Name() == name || sub.HasAlias(name) {
			return sub
		}
	}
	return nil
}

// TestDocCheckersMatchWholeWords pins the matching the three manual gates
// rely on, so a checker that went lax would fail here rather than pass every
// document: a command or flag is matched as a whole word (`config block` is
// not `config block-rm`), and checkInvocation reports each kind of miss.
func TestDocCheckersMatchWholeWords(t *testing.T) {
	rootCmd.InitDefaultHelpCmd()
	rootCmd.InitDefaultCompletionCmd()
	for text, want := range map[string]bool{
		"run `hactl config block-rm a.yaml x`":            false,
		"run `hactl config files`":                        false,
		"run `hactl config block a.yaml x`":               true,
		"hactl config block":                              true,
		"`hactl config block-rm` or `hactl config block`": true,
	} {
		if got := mentionsCommand(text, "config block"); got != want {
			t.Errorf("mentionsCommand(%q, config block) = %v, want %v", text, got, want)
		}
	}
	if mentionsFlag("ent ls --domains", "--domain") || !mentionsFlag("ent ls --domain light", "--domain") {
		t.Error("mentionsFlag does not match whole flags")
	}

	for line, want := range map[string]string{
		"ent ls --domain light":         "",
		"--dir x ent ls --top 3":        "",
		"auto apply x -f a.yaml":        "",
		"ent ls --no-such-flag":         "takes no flag --no-such-flag",
		"ent ls -q":                     "takes no flag -q",
		"tpl ls":                        "`ls` is not a subcommand",
		"doctor --shapes":               "`doctor` is not a command",
		"rollback":                      "deprecated",
		"auto apply x [--confirm]":      "",
		"auto apply x [--confirmed]":    "takes no flag --confirmed",
		"log show log:ab":               "",
		"config trash restore 1 --as x": "takes no flag --as",
	} {
		issues := strings.Join(checkInvocation(rootCmd, strings.Fields(line)), "; ")
		if (want == "") != (issues == "") || !strings.Contains(issues, want) {
			t.Errorf("checkInvocation(%q) = %q, want %q", line, issues, want)
		}
	}
}
