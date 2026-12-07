package cmd

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/mcpserver"
)

// mcpResolve resolves a command line as the MCP server does.
func mcpResolve(t *testing.T, line string) mcpserver.Command {
	t.Helper()
	r, err := ResolveMCP(strings.Fields(line))
	if err != nil {
		t.Fatalf("ResolveMCP(%q): %v", line, err)
	}
	return r
}

// TestMCPClassCoversTheTree: every command of the tree has an MCP class
// (D-364) — a runnable command is never a group and never unclassified, and a
// family that only holds commands is a group, which prints its help. A new
// command needs no gate entry: its class follows from what it is.
func TestMCPClassCoversTheTree(t *testing.T) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, child := range c.Commands() {
			walk(child)
		}
		if c == rootCmd {
			return
		}
		got := mcpResolve(t, strings.TrimPrefix(c.CommandPath(), "hactl "))
		if got.Path != c.CommandPath() {
			t.Errorf("%q resolves to %q", c.CommandPath(), got.Path)
		}
		switch leaf := slices.Contains(LeafCommandPaths(), c.CommandPath()); {
		case got.Class == mcpserver.ClassUnknown:
			t.Errorf("%q has no MCP class", c.CommandPath())
		case leaf && got.Class == mcpserver.ClassGroup:
			t.Errorf("runnable command %q is classified as a group", c.CommandPath())
		case !leaf && got.Class != mcpserver.ClassGroup && got.Class != mcpserver.ClassNever:
			t.Errorf("family %q is %v, want a group", c.CommandPath(), got.Class)
		}
	}
	walk(rootCmd)
}

// TestMCPClassIsThePolicyCommandCensus (D-364) holds the MCP gate's write
// class to the permission policy's derived write census (D-80), in both
// directions: a command the policy checks as a write is a write over MCP —
// by itself, or with its write flag set — or is never run there; and no
// command is a write over MCP that the policy does not check as one. A write
// flag on a command outside the census is an error too. There is no exception
// list: what differs between the two would be a hole in one of them.
func TestMCPClassIsThePolicyCommandCensus(t *testing.T) {
	census := map[string]bool{}
	for _, s := range policyCommandCensus(t) {
		census[s.Key] = true
	}
	for path := range census {
		if _, _, err := rootCmd.Find(strings.Fields(path)[1:]); err != nil {
			t.Errorf("census member %q is no command of the tree: %v", path, err)
		}
	}
	for _, path := range LeafCommandPaths() {
		if strings.HasPrefix(path, "hactl completion ") {
			continue
		}
		c, _, err := rootCmd.Find(strings.Fields(path)[1:])
		if err != nil {
			t.Fatalf("%q: %v", path, err)
		}
		base, _ := mcpClass(c, nil)
		var line []string
		for _, f := range writeFlags(c) {
			line = append(line, "--"+f)
		}
		flagged, _ := mcpClass(c, line)
		switch {
		case census[path]:
			if base != mcpserver.ClassWrite && base != mcpserver.ClassNever && base != mcpserver.ClassOwner &&
				flagged != mcpserver.ClassWrite {
				t.Errorf("%q is a write in the policy's census but runs on a read-only MCP server "+
					"(mark it writesWithoutConfirm, or the flag that writes with writeFlag)", path)
			}
		case base == mcpserver.ClassWrite || flagged == mcpserver.ClassWrite:
			t.Errorf("%q is a write over MCP but no write in the policy's census: one of them is wrong", path)
		}
		if len(line) > 0 && !census[path] {
			t.Errorf("%q has write flags %v but is not in the policy's census", path, line)
		}
	}
}

// TestMCPGateRefusesTheFlowWritesReadOnly (D-365, D-360): a read-only server
// refuses `config flow-inspect` and `config show --probe-options-flow`, each a
// request that runs a flow step; it runs a plain `config show`, the cache's
// commands, and a bare family, which prints its help.
func TestMCPGateRefusesTheFlowWritesReadOnly(t *testing.T) {
	for _, tc := range []struct {
		line      string
		class     mcpserver.Class
		writeFlag string
		decision  mcpserver.Decision
	}{
		{"config flow-inspect cf1", mcpserver.ClassWrite, "", mcpserver.BlockedReadOnly},
		{"config flow-inspect cf1 --options", mcpserver.ClassWrite, "", mcpserver.BlockedReadOnly},
		{"config show e1 --probe-options-flow", mcpserver.ClassWrite, "--probe-options-flow", mcpserver.BlockedReadOnly},
		{"config show --probe-options-flow=true e1", mcpserver.ClassWrite, "--probe-options-flow", mcpserver.BlockedReadOnly},
		{"config show e1 --probe-options-flow=false", mcpserver.ClassRead, "", mcpserver.Allowed},
		{"config show e1", mcpserver.ClassRead, "", mcpserver.Allowed},
		{"cache clear", mcpserver.ClassRead, "", mcpserver.Allowed},
		{"cache refresh traces", mcpserver.ClassRead, "", mcpserver.Allowed},
		{"stats", mcpserver.ClassGroup, "", mcpserver.Allowed},
		{"config trash", mcpserver.ClassGroup, "", mcpserver.Allowed},
	} {
		got := mcpResolve(t, tc.line)
		if got.Class != tc.class || got.WriteFlag != tc.writeFlag {
			t.Errorf("%q: class %v, write flag %q; want %v, %q", tc.line, got.Class, got.WriteFlag, tc.class, tc.writeFlag)
		}
		if d, reason := mcpserver.Gate(got, false); d != tc.decision {
			t.Errorf("%q read-only: %v (%s), want %v", tc.line, d, reason, tc.decision)
		}
	}
}

// TestMCPResolveSkipsFlags ensures flags interleaved before the subcommand do
// not break resolution (models often put --dir first).
// TestWriteFlagRefusesAShorthand — mcpClass finds a write flag on the line by
// its long spelling only, so a shorthand would let `-p` past a read-only MCP
// server. writeFlag refuses to mark such a flag (review 2026-12-06, W3a P3).
func TestWriteFlagRefusesAShorthand(t *testing.T) {
	c := &cobra.Command{Use: "show"}
	c.Flags().BoolP("probe", "p", false, "")
	c.Flags().Bool("probe-long", false, "")
	writeFlag(c, "probe-long") // spelled in full only: accepted
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "shorthand -p") {
			t.Errorf("writeFlag accepted a flag with a shorthand (recovered %v)", r)
		}
	}()
	writeFlag(c, "probe")
}

func TestMCPResolveSkipsFlags(t *testing.T) {
	got := mcpResolve(t, "--dir /tmp/x ent ls --domain light")
	if got.Path != "hactl ent ls" || got.Class != mcpserver.ClassRead {
		t.Errorf("resolved %+v, want hactl ent ls, read", got)
	}
}

// ctxProbeKey labels the context each invocation was handed, so the probe can
// report *which* one reached it.
type ctxProbeKey struct{}

// TestRunWithOutputContextNoLeak guards against cobra's context caching:
// cobra only assigns the root context to a subcommand when the subcommand's
// ctx is nil, so without an explicit reset the second invocation of a command
// runs with the first invocation's (long cancelled) context. Over MCP that
// cancelled every HA request of a repeated tool call.
//
// The labelled contexts are what make the second run's nil error mean
// something: nil is also what a probe that never ran at all would produce.
func TestRunWithOutputContextNoLeak(t *testing.T) {
	var seen []string
	probe := &cobra.Command{
		Use: "ctxprobe",
		RunE: func(c *cobra.Command, _ []string) error {
			label, _ := c.Context().Value(ctxProbeKey{}).(string)
			seen = append(seen, label)
			return c.Context().Err()
		},
	}
	rootCmd.AddCommand(probe)
	defer rootCmd.RemoveCommand(probe)

	first, cancel := context.WithCancel(context.WithValue(context.Background(), ctxProbeKey{}, "first"))
	var buf bytes.Buffer
	if err := RunWithOutputContext(first, []string{"hactl", "ctxprobe"}, &buf); err != nil {
		t.Fatalf("first run: %v", err)
	}
	cancel()

	second := context.WithValue(context.Background(), ctxProbeKey{}, "second")
	if err := RunWithOutputContext(second, []string{"hactl", "ctxprobe"}, &buf); err != nil {
		t.Errorf("cancelled context leaked into the next invocation: %v", err)
	}

	// Without the reset, cobra hands the second run the first run's context:
	// the labels come back as ["first", "first"] and this is the assertion that
	// names the cause, rather than a context.Canceled the caller has to guess at.
	if want := []string{"first", "second"}; !slices.Equal(seen, want) {
		t.Errorf("contexts reaching the command = %v, want %v", seen, want)
	}
}

// TestMCPRunnerIntegration drives RunWithOutput exactly as the MCP tool
// handler does, without needing a Home Assistant instance.
func TestMCPRunnerIntegration(t *testing.T) {
	t.Run("version", func(t *testing.T) {
		var buf bytes.Buffer
		if err := RunWithOutput([]string{"hactl", "version"}, &buf); err != nil {
			t.Fatalf("version: %v", err)
		}
		if !strings.Contains(buf.String(), "hactl") {
			t.Errorf("version output = %q", buf.String())
		}
	})

	t.Run("rtfm", func(t *testing.T) {
		var buf bytes.Buffer
		if err := RunWithOutput([]string{"hactl", "rtfm"}, &buf); err != nil {
			t.Fatalf("rtfm: %v", err)
		}
		if buf.Len() < 1000 {
			t.Errorf("rtfm output suspiciously short: %d bytes", buf.Len())
		}
	})

	t.Run("missing config surfaces error", func(t *testing.T) {
		var buf bytes.Buffer
		err := RunWithOutput([]string{"hactl", "--dir", t.TempDir(), "ent", "ls"}, &buf)
		if err == nil {
			t.Fatal("expected error for missing config")
		}
	})
}
