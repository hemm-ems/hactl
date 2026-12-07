package cmd

import (
	"strings"
	"testing"
)

// TestCompanionLogsForwardsItsFilters — the flagcontract row for
// `--component (hactl companion logs)` and `--level (hactl companion logs)`:
// the command acts on both by sending them to the add-on, which filters
// server side (forwardedFilters in surface_filter_test.go says why there is no
// local filter to probe). The contract companion filters the way the add-on
// does, so a flag that stopped reaching the wire answers the whole buffer here.
//
// Before D-370 the `--component` row cited TestFilterSurfaceIsClosed, a closure
// gate that only checks the flag is recorded in forwardedFilters; nothing ran
// the command with the flag.
func TestCompanionLogsForwardsItsFilters(t *testing.T) {
	fixture := buildContractFixture(t)
	for _, tc := range []struct {
		args       []string
		want, miss string
	}{
		{[]string{"--component", "wireguard"}, "companion.wireguard", "companion.config"},
		{[]string{"--level", "ERROR"}, "companion.api", "companion.wireguard"},
	} {
		out := mustRunListing(t, fixture.dir, append([]string{"companion", "logs", "--json"}, tc.args...))
		if !strings.Contains(out, tc.want) || strings.Contains(out, tc.miss) {
			t.Errorf("`hactl companion logs %s --json` = %s\nwant %q and not %q: the filter did not reach the add-on",
				strings.Join(tc.args, " "), out, tc.want, tc.miss)
		}
	}
}
