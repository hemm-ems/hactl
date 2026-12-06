package cmd

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// writesWithoutConfirmJustified are the commands that write with no --confirm,
// each with the decision that makes it one; and writeFlagsJustified the flags
// that make a read command's run a write. Adding to either is a decision, not
// a default.
var (
	writesWithoutConfirmJustified = map[string]string{
		"hactl config flow-inspect": "D-74, D-365: asking Home Assistant for a flow runs its current step",
	}
	writeFlagsJustified = map[string]string{
		"hactl config show --probe-options-flow": "D-79, D-365: the probe starts an options flow",
	}
)

// TestWriteCommandsHaveConfirmFlag is the durable guard for issue #67: a
// command the policy's census counts as a write (D-80) defines a --confirm
// flag. That flag is the hinge the safety story hangs on — confirmGuard
// (internal/cmd/inject.go) bails out when cmd.Flags().Lookup("confirm") == nil,
// so a write missing the flag skips BOTH the dry-run gate AND the
// first-of-family refusal and executes immediately, breaking the "every write
// command is dry-run by default" promise the manual injects. The census is
// derived from the code, so a future write added without a confirm flag fails
// here, named. The only exceptions are the commands MCP never runs or leaves
// to the owner, and the justified ones above — which must then take no
// --confirm, or the annotation would lie.
func TestWriteCommandsHaveConfirmFlag(t *testing.T) {
	census := policyCommandCensus(t)
	if len(census) == 0 {
		t.Fatal("the policy's write census is empty")
	}
	for _, site := range census {
		c, _, err := rootCmd.Find(strings.Fields(site.Key)[1:])
		if err != nil {
			t.Errorf("census member %q does not resolve to a cobra command: %v", site.Key, err)
			continue
		}
		// The same lookup confirmGuard uses.
		if c.Flags().Lookup("confirm") != nil || c.Annotations[mcpAnnotation] != "" {
			continue
		}
		if _, ok := writesWithoutConfirmJustified[site.Key]; ok {
			continue
		}
		if flags := writeFlags(c); len(flags) > 0 {
			continue
		}
		t.Errorf("write command %q defines no --confirm flag: it would execute immediately with no dry-run "+
			"preview, and confirmGuard cannot refuse it (issue #67). Register a --confirm flag and gate the run "+
			"behind it — or, if writing without one is decided, mark it writesWithoutConfirm and justify it here.", site.Key)
	}

	gotNoConfirm := map[string]bool{}
	gotFlags := map[string]bool{}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, child := range c.Commands() {
			walk(child)
		}
		if c.Annotations[writesWithoutConfirmAnnotation] == "true" {
			gotNoConfirm[c.CommandPath()] = true
			if c.Flags().Lookup("confirm") != nil {
				t.Errorf("%q is marked as writing without --confirm but defines one", c.CommandPath())
			}
		}
		for _, f := range writeFlags(c) {
			gotFlags[c.CommandPath()+" --"+f] = true
		}
	}
	walk(rootCmd)
	if got, want := slices.Sorted(maps.Keys(gotNoConfirm)), slices.Sorted(maps.Keys(writesWithoutConfirmJustified)); !slices.Equal(got, want) {
		t.Errorf("commands writing without --confirm = %q, want the justified %q", got, want)
	}
	if got, want := slices.Sorted(maps.Keys(gotFlags)), slices.Sorted(maps.Keys(writeFlagsJustified)); !slices.Equal(got, want) {
		t.Errorf("write flags = %q, want the justified %q", got, want)
	}
}
