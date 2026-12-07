package cmd

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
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

// TestCompanionLogsSendsItsWindowInSeconds: the add-on reads `since` as one
// number and one unit (routes/logs.py `_SINCE_RE`, `^\d+[smhd]$`, case
// folded), so a window the shared grammar accepts — `1h30m`, `1d12h`, `1.5h`
// — went over the wire as typed and came back 400. hactl parses it and sends
// whole seconds; `24H`, which the add-on always took, still works (D-388).
func TestCompanionLogsSendsItsWindowInSeconds(t *testing.T) {
	var got []string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":"ok","version":"2026.12.0"}`)
	})
	mux.HandleFunc("/v1/logs", func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Query().Get("since"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"entries":[]}`)
	})
	cc := httptest.NewServer(mux)
	t.Cleanup(cc.Close)
	dir := t.TempDir()
	writeRefEnv(t, dir, "http://127.0.0.1:1", cc.URL)

	for _, tc := range []struct{ since, want string }{
		{"1h30m", "5400s"},
		{"1d12h", "129600s"},
		{"1.5h", "5400s"},
		{"24H", "86400s"},
		{"500ms", "1s"},
	} {
		got = nil
		var buf bytes.Buffer
		if err := RunWithOutput([]string{"hactl", "companion", "logs", "--json", "--since", tc.since, "--dir", dir}, &buf); err != nil {
			t.Errorf("--since %s: %v\n%s", tc.since, err, buf.String())
			continue
		}
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("--since %s sent since=%q, want %q", tc.since, got, tc.want)
		}
	}
}
