package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
)

// jsonInertAnnotation marks a command `--json` cannot reach. Its value is the
// reason, worded to complete "it …", and names where the structured answer
// lives when there is one.
//
// `--json` is a root flag because about a hundred commands honour it. On the
// rest it used to be accepted and ignored: `rtfm --json` printed Markdown at
// exit 0, `auto cat --json` printed YAML, `cache clear --json` printed one line
// of prose — and the manual's list of those commands was the only place the
// gap was written down. H-25 says a flag declared and ignored is the defect and
// documenting the gap is not the fix, so the root refuses it there instead
// (checkJSONReach, D-385 (b)).
const jsonInertAnnotation = "hactl.json-inert"

// jsonInertCommands is every command of this package that prints something
// other than JSON whatever --json says, with why. TestJSONContract reads the
// classification from here: every other non-write leaf is swept and has to
// answer with JSON, and every one listed here has to refuse the flag
// (TestJSONIsRefusedWhereItIsInert).
func jsonInertCommands() []jsonInert {
	const verbatimYAML = "prints the %s's YAML verbatim, for round-tripping — `%s show <id> --json` answers with its fields"
	const diff = "prints a unified diff of the %s against a local file"
	return []jsonInert{
		{autoCatCmd, fmt.Sprintf(verbatimYAML, "automation", "auto")},
		{scriptCatCmd, fmt.Sprintf(verbatimYAML, "script", "script")},
		{helperCatCmd, fmt.Sprintf(verbatimYAML, "helper", "helper")},
		{tplCatCmd, "prints the template entity's YAML verbatim, for round-tripping"},
		{autoDiffCmd, fmt.Sprintf(diff, "automation")},
		{scriptDiffCmd, fmt.Sprintf(diff, "script")},
		{configFileCmd, "prints the config file as a YAML document (merged, or its own bytes with --raw) — `config files --json` lists the files"},
		{configBlockCmd, "prints the config block verbatim (YAML)"},
		{rtfmCmd, "prints the manual (Markdown)"},
		{cacheRefreshCmd, "reports a local action in one line — `cache status --json` answers with the cache's state"},
		{cacheClearCmd, "reports a local action in one line — `cache status --json` answers with the cache's state"},
		{setupCmd, "writes the instance's .env and reports it in prose"},
		{mcpCmd, "is a server: its stdout is the MCP protocol"},
		{policyActivateCmd, "is the owner's terminal dialogue — `policy show --json` answers with the active policy"},
		{agentAddCmd, "is the owner's terminal dialogue — `agent ls --json` lists the agents"},
	}
}

// jsonInert is one command --json cannot reach, and why.
type jsonInert struct {
	cmd    *cobra.Command
	reason string
}

func init() {
	for _, j := range jsonInertCommands() {
		annotate(j.cmd, jsonInertAnnotation, j.reason)
	}
}

// jsonInertReason is why `--json` cannot reach c, or "" when it can.
//
// cobra's own `help` and `completion` commands are added lazily, during
// ExecuteC, so they cannot carry the annotation from init; they are recognised
// the way markGeneratedScript recognises `completion`: by their place in the
// tree.
func jsonInertReason(c *cobra.Command) string {
	if c == nil {
		return ""
	}
	if r := c.Annotations[jsonInertAnnotation]; r != "" {
		return r
	}
	if isFamilyGroup(c) && (c != rootCmd || !flagVersion) {
		// A group's RunE prints its help (family); the root's prints the
		// version under --version, which honours --json.
		return "is a command group and prints help text — name a subcommand (`" + c.CommandPath() + " --help` lists them)"
	}
	for cur := c; cur != nil; cur = cur.Parent() {
		if cur.Parent() != nil && cur.Parent().Parent() == nil {
			switch cur.Name() {
			case "completion":
				return "prints a shell completion script"
			case "help":
				return "prints help text"
			}
		}
	}
	return ""
}

// checkJSONReach refuses `--json` on a command it cannot reach (D-385 (b)),
// before the command runs, as the flag contract's refusal: exit 1, nothing on
// stdout but the machine class under --json itself (D-383). `--json=false`
// asks for nothing and passes.
func checkJSONReach(c *cobra.Command) error {
	if !flagJSON {
		return nil
	}
	reason := jsonInertReason(c)
	if reason == "" {
		return nil
	}
	return &flagContractError{fmt.Sprintf(
		"%s does not take --json: it %s (run it without --json)", c.CommandPath(), reason)}
}

// refuseJSONHelp is checkJSONReach for `--help`: cobra answers the flag itself,
// before any pre-run, so the refusal is made after the run — the help it
// printed is still in the entry point's buffer and is dropped for the
// refusal (#285 review).
func refuseJSONHelp(executed *cobra.Command, out interface{ Reset() }, err error) error {
	if err != nil || !flagJSON || executed == nil {
		return err
	}
	h := executed.Flags().Lookup("help")
	if h == nil || !h.Changed {
		return err
	}
	out.Reset()
	return &flagContractError{executed.CommandPath() + " --help does not take --json: it prints help text (run it without --json)"}
}
