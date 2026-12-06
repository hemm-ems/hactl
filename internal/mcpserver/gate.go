// Package mcpserver runs hactl as an MCP (Model Context Protocol) stdio
// server, exposing the CLI as a single generic tool. It deliberately does not
// import internal/cmd; the command runner and resolver are injected via
// Options to avoid an import cycle.
package mcpserver

import "fmt"

// Decision classifies a command path for MCP exposure.
type Decision int

const (
	// Allowed means the command may run in the current mode.
	Allowed Decision = iota
	// BlockedReadOnly means the command mutates state and the server was
	// started without --allow-writes.
	BlockedReadOnly
	// BlockedAlways means the command never makes sense over MCP
	// (interactive, or the MCP server itself).
	BlockedAlways
	// BlockedUnknown means the command is not classified; fail closed.
	BlockedUnknown
)

// Class is what a resolved command line is for the MCP gate. It is derived by
// the resolver from the command tree, with the predicate the permission policy
// uses for its write census (D-364) — this package keeps no table of its own.
// TestMCPClassIsThePolicyCommandCensus (internal/cmd) holds the derivation to
// the policy's census in both directions.
type Class int

const (
	// ClassUnknown is the zero value: a resolver that classified nothing.
	// It fails closed.
	ClassUnknown Class = iota
	// ClassRead observes without changing anything a caller would miss: Home
	// Assistant's state, or the local cache, which is derived and rebuildable
	// (D-360).
	ClassRead
	// ClassWrite changes Home Assistant, the companion add-on or the instance:
	// every --confirm command, the commands that write without one (config
	// flow-inspect), and a line setting a write flag (config show
	// --probe-options-flow, D-365). Blocked unless --allow-writes.
	ClassWrite
	// ClassGroup is a family: run bare, it prints its help.
	ClassGroup
	// ClassNever is never exposed over MCP: interactive (setup), the server
	// itself (mcp), or cobra's own help and completion.
	ClassNever
	// ClassOwner is the owner's command, run only at a terminal of their own
	// (D-149): policy activate, agent add.
	ClassOwner
)

// Command is a command line as the resolver understood it.
type Command struct {
	// Path is the canonical command path, e.g. "hactl ent set-label".
	Path string
	// Class is the line's MCP class.
	Class Class
	// WriteFlag names the flag that made the line a write ("--probe-options-flow"),
	// or "" when the command is one by itself.
	WriteFlag string
}

// ownerHint is the refusal hint every denial ends with (enforce.OwnerTail).
const ownerHint = "ask the owner; a change goes through a draft and `hactl policy activate`"

// Gate decides whether a resolved command line may run.
func Gate(c Command, allowWrites bool) (Decision, string) {
	switch c.Class {
	case ClassOwner:
		return BlockedAlways, fmt.Sprintf("command %q is not available over MCP: only the owner runs it, "+
			"in a terminal of their own — %s", c.Path, ownerHint)
	case ClassNever:
		return BlockedAlways, fmt.Sprintf("command %q is not available over MCP", c.Path)
	case ClassRead, ClassGroup:
		return Allowed, ""
	case ClassWrite:
		if allowWrites {
			return Allowed, ""
		}
		if c.WriteFlag != "" {
			return BlockedReadOnly, fmt.Sprintf(
				"command %q with %s is blocked: %s makes it a write and the server is running read-only; "+
					"drop %s, or restart with 'hactl mcp --allow-writes' to permit mutating commands",
				c.Path, c.WriteFlag, c.WriteFlag, c.WriteFlag)
		}
		return BlockedReadOnly, fmt.Sprintf(
			"command %q is blocked: server is running read-only; restart with 'hactl mcp --allow-writes' to permit mutating commands", c.Path)
	default:
		return BlockedUnknown, fmt.Sprintf("command %q is not classified for MCP use; run it via the hactl CLI instead", c.Path)
	}
}
