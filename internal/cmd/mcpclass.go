package cmd

import (
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/hemm-ems/hactl/internal/mcpserver"
)

// ---------------------------------------------------------------------------
// What a command is for the MCP gate (D-364), derived from the command tree.
//
// The gate keeps no table: a command is a write when the permission policy
// treats it as one (isWriteCommand — every --confirm command and the ones
// annotated as writing without it), or when the line sets a flag annotated as
// a write. TestMCPClassIsThePolicyCommandCensus holds the result to the
// policy's derived write census (D-80) in both directions, so a command that
// starts writing without being marked fails the build instead of running on a
// read-only server.
// ---------------------------------------------------------------------------

const (
	// writesWithoutConfirmAnnotation marks a command that writes as it runs,
	// with no --confirm to gate it (D-80, D-365).
	writesWithoutConfirmAnnotation = "hactl/writes-without-confirm"
	// writeFlagAnnotation marks a flag that makes a read command's run a
	// write (D-365).
	writeFlagAnnotation = "hactl/write-flag"
	// mcpAnnotation marks a command MCP never runs: "never" (interactive, or
	// the server itself) or "owner" (the owner's, D-149).
	mcpAnnotation = "hactl/mcp"
	mcpNever      = "never"
	mcpOwner      = "owner"
)

// writesWithoutConfirm marks cmd as a write command that has no --confirm.
func writesWithoutConfirm(cmd *cobra.Command) *cobra.Command {
	return annotate(cmd, writesWithoutConfirmAnnotation, "true")
}

// neverOverMCP marks cmd as never run over MCP.
func neverOverMCP(cmd *cobra.Command) *cobra.Command { return annotate(cmd, mcpAnnotation, mcpNever) }

// ownerOnly marks cmd as the owner's (D-149): MCP refuses it with the owner hint.
func ownerOnly(cmd *cobra.Command) *cobra.Command { return annotate(cmd, mcpAnnotation, mcpOwner) }

func annotate(cmd *cobra.Command, key, value string) *cobra.Command {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[key] = value
	return cmd
}

// writeFlag marks cmd's local flag name as one that makes its run a write.
//
// The flag must have no shorthand: flagSetOnLine reads the line for `--name`
// only, so `-p` would run the write on a read-only MCP server (review
// 2026-12-06, W3a P3). Both are programming errors, and refused at init.
func writeFlag(cmd *cobra.Command, name string) {
	if f := cmd.Flags().Lookup(name); f != nil && f.Shorthand != "" {
		panic("writeFlag: --" + name + " has the shorthand -" + f.Shorthand +
			", which the MCP write check does not read; a write flag is spelled in full only")
	}
	if err := cmd.Flags().SetAnnotation(name, writeFlagAnnotation, []string{"true"}); err != nil {
		panic("writeFlag: " + err.Error()) // a programming error: the flag is not defined
	}
}

// writeFlags returns the names of cmd's flags annotated as writes.
func writeFlags(cmd *cobra.Command) []string {
	var out []string
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		if _, ok := f.Annotations[writeFlagAnnotation]; ok {
			out = append(out, f.Name)
		}
	})
	return out
}

// isWriteCommand reports whether cmd is a write command, whose own reads are
// exempt from read enforcement (D-82) and which a read-only MCP server
// refuses (D-364): every --confirm command, previewed or confirmed, and the
// few that write without one. `config show` is not one — it is a read command
// whose probe its plan checks (D-79) — nor are `setup` and `mcp`, which no
// session covers, or the owner's `agent add` and `policy activate`, which run
// without any session (ownerRun, D-163), so there is nothing whose reads to
// exempt (D-172). TestWriteCommandsAreThePolicyWriteSurface holds this to the
// policy manifest.
func isWriteCommand(cmd *cobra.Command) bool {
	return cmd.Flags().Lookup("confirm") != nil || cmd.Annotations[writesWithoutConfirmAnnotation] == "true"
}

// mcpClass derives what the command line args, resolved to c, is for the MCP
// gate (D-364). The second result names the write flag that made a read
// command's line a write.
func mcpClass(c *cobra.Command, args []string) (mcpserver.Class, string) {
	switch {
	case c.Annotations[mcpAnnotation] == mcpOwner:
		return mcpserver.ClassOwner, ""
	case c.Annotations[mcpAnnotation] == mcpNever || isCobraBuiltin(c):
		return mcpserver.ClassNever, ""
	case isFamilyGroup(c) || (c.HasSubCommands() && !c.Runnable()):
		return mcpserver.ClassGroup, ""
	case isWriteCommand(c):
		return mcpserver.ClassWrite, ""
	}
	for _, name := range writeFlags(c) {
		if flagSetOnLine(name, args) {
			return mcpserver.ClassWrite, "--" + name
		}
	}
	return mcpserver.ClassRead, ""
}

// isCobraBuiltin reports whether c is one of the commands cobra adds by itself:
// help and the completion family.
func isCobraBuiltin(c *cobra.Command) bool {
	for p := c; p != nil && p.HasParent(); p = p.Parent() {
		if p.Parent() == c.Root() && (p.Name() == "help" || p.Name() == "completion") {
			return true
		}
	}
	return false
}

// flagSetOnLine reports whether the boolean flag name is set on the line: a
// token `--name`, or `--name=<v>` where v is true or does not parse. A token
// that is really another flag's value counts too — the line is then refused
// as a write it is not, the safe direction (D-364).
func flagSetOnLine(name string, args []string) bool {
	for _, tok := range args {
		if tok == "--"+name {
			return true
		}
		if v, ok := strings.CutPrefix(tok, "--"+name+"="); ok {
			if b, err := strconv.ParseBool(v); err != nil || b {
				return true
			}
		}
	}
	return false
}

// ResolveMCP resolves raw CLI args (without the binary name) to the canonical
// command path, e.g. "hactl ent set-label", and the line's MCP class. Flags
// may appear anywhere in args; cobra's Find skips them using the registered
// flag sets.
func ResolveMCP(args []string) (mcpserver.Command, error) {
	c, _, err := rootCmd.Find(args)
	if err != nil {
		return mcpserver.Command{}, err
	}
	class, flag := mcpClass(c, args)
	return mcpserver.Command{Path: c.CommandPath(), Class: class, WriteFlag: flag}, nil
}
