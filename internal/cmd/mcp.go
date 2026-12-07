package cmd

import (
	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/mcpserver"
)

var flagMCPAllowWrites bool
var flagMCPNoManualInject bool

var mcpCmd = neverOverMCP(&cobra.Command{
	Use:   "mcp",
	Short: "Run hactl as an MCP server (stdio)",
	Long: `Serve hactl over the Model Context Protocol on stdin/stdout, exposing the
CLI as a single 'hactl' tool for MCP clients (Claude Code, Claude Desktop, ...).

Read-only by default: mutating commands (svc call, auto apply, script apply, create/delete, ...)
are rejected unless started with --allow-writes. The server is pinned to one
instance per process; pass --dir to select it explicitly.

The first tool result of a session carries, after the command's answer, the
manual's core — every command, the routing table, the conventions — so agents
self-teach without an extra round trip; a family's how-to comes from
'rtfm --family <name>'. Disable with --no-manual-inject if your client
provides hactl://manual itself.

Example client registration:

  claude mcp add hactl -- hactl mcp --dir ~/.hactl/default`,
	Args: takesNone(),
	RunE: func(cmd *cobra.Command, args []string) error {
		// Never write to cmd.OutOrStdout() here: Execute() echoes captured
		// command output to stdout afterwards, which would corrupt the
		// JSON-RPC stream the transport owns.
		stopCollectingRunWarnings() // each tool call collects its own (D-387)
		return mcpserver.Run(cmd.Context(), mcpOptions())
	},
})

// mcpOptions is what `hactl mcp` serves with.
func mcpOptions() mcpserver.Options {
	return mcpserver.Options{
		Runner:         RunWithOutputContext,
		Resolve:        ResolveMCP,
		AllowWrites:    flagMCPAllowWrites,
		NoManualInject: flagMCPNoManualInject,
		Dir:            flagDir,
		Version:        version,
		Experimental:   experimentalCommands(rootCmd),
	}
}

func init() {
	mcpCmd.Flags().BoolVar(&flagMCPAllowWrites, "allow-writes", false, "permit mutating commands over MCP")
	mcpCmd.Flags().BoolVar(&flagMCPNoManualInject, "no-manual-inject", false, "do not append the manual's core to the first tool result")
	rootCmd.AddCommand(mcpCmd)
}
