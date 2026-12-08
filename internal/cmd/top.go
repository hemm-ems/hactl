package cmd

import "github.com/spf13/cobra"

// defaultTop is how many table rows a command shows when the caller names no
// --top.
const defaultTop = 10

// topCommands is every command that caps a table (or a preview's list) by --top — which, since
// D-385, is also every command that DECLARES the flag.
//
// `--top` used to be a root persistent flag: every command offered it, and on
// the eighty-odd that print no table it did nothing. `version --top 5` and
// `ent show light.x --top 1` exited 0 with the answer they would have given
// without it, and every one of those help screens advertised the flag — the
// state `--since` was in before #54, and the reason H-25 says a flag declared
// and ignored is the defect.
//
// The fix is the one `--since` got (since.go): the flag is declared where it is
// read, so cobra refuses it everywhere else with the flag's address
// (flagErrorHelp), and `--help` stops promising an effect that does not exist.
// The list is PROVEN rather than asserted: TestEveryCommandDeclaringTopReadsIt
// drives each one and requires it to have consulted topRows, and
// TestNoCommandReadsTopWithoutDeclaringIt sweeps every other command.
//
// `--full` is not moved with it: its promise is that nothing is cut, and the
// token cap it lifts is applied to every prose answer (D-385 (c)).
func topCommands() []*cobra.Command {
	return []*cobra.Command{
		areaLsCmd, autoLsCmd, ccLogsCmd, ccLsCmd, changesCmd, companionLogsCmd,
		configEntriesCmd, configFilesCmd, configRmCmd, configTrashLsCmd, configTrashRestoreCmd,
		dashGrepCmd, dashLsCmd, dashResourcesCmd, deviceLsCmd, deviceShowCmd,
		energyShowCmd, entAnomaliesCmd, entHistCmd, entLsCmd, entRelatedCmd,
		entWhoCmd, floorLsCmd, grepCmd, helperLsCmd, issuesCmd, labelLsCmd,
		logCmd, refScanCmd, refValidateCmd, scriptLsCmd, statsLsCmd, tplLsCmd, traceLsCmd,
	}
}

func init() {
	for _, c := range topCommands() {
		c.Flags().IntVar(&flagTop, "top", defaultTop,
			"max rows to display in tables (0 = every row); never truncates --json")
	}
}

// topWasRead records that the running command consulted --top. It is reset
// per invocation (RunWithOutputContext), exactly as sinceWasRead is, and exists
// for the same reason: so topCommands can be proven to be the consumption set.
var topWasRead bool

// topRows is the only read of the --top flag. Every consumer goes through it,
// so the instrumentation above cannot be bypassed by a new call site
// (TestTopIsReadThroughOneAccessor).
func topRows() int {
	topWasRead = true
	return flagTop
}
