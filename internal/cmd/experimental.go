package cmd

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"
)

// ---------------------------------------------------------------------------
// Experimental commands (D-355).
//
// A command that works but has seen few houses says so on every surface a
// caller could meet it: its --help, a line on stderr of every run, a key in
// its JSON, the MCP tool description and the manual. One call marks it, and
// the rest derives from the annotation — TestExperimentalCommandsSayItEverywhere
// walks the command tree, so no surface can be forgotten for the next one.
// ---------------------------------------------------------------------------

const (
	experimentalAnnotation = "hactl/experimental"
	experimentalPrefix     = "[experimental] "
	// experimentalMeans is what the mark asks of the caller.
	experimentalMeans = "output and behaviour may change between releases; always dry-run first and read it, " +
		"and keep the backup path it prints"
)

// experimentalRun is set while an annotated command runs, for the JSON forms.
// rootPreRun sets it for every invocation, so a value never outlives its run.
var experimentalRun bool

// experimental marks cmd.
func experimental(cmd *cobra.Command) *cobra.Command {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[experimentalAnnotation] = "true"
	cmd.Short = experimentalPrefix + cmd.Short
	if cmd.Long != "" {
		cmd.Long = experimentalPrefix + cmd.Long + "\n\nExperimental: " + experimentalMeans + "."
	}
	return cmd
}

func isExperimental(cmd *cobra.Command) bool {
	return cmd.Annotations[experimentalAnnotation] == "true"
}

// noteExperimental records whether this run's command is experimental and says
// so on errw.
func noteExperimental(cmd *cobra.Command, errw io.Writer) {
	experimentalRun = isExperimental(cmd)
	if experimentalRun {
		_, _ = fmt.Fprintf(errw, "experimental: %s — %s\n", cmd.CommandPath(), experimentalMeans)
	}
}

// experimentalCommands lists the paths of the annotated commands.
func experimentalCommands(root *cobra.Command) []string {
	var out []string
	for _, c := range root.Commands() {
		if isExperimental(c) {
			out = append(out, c.CommandPath())
		}
		out = append(out, experimentalCommands(c)...)
	}
	return out
}
