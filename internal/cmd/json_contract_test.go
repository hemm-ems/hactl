package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/pkg/ids"
)

// ---------------------------------------------------------------------------
// H-10 — "--json is a machine contract: it parses, it is complete, and it is
// never silently truncated" (see INVARIANTS.md).
//
// This file walks the LIVE cobra command tree (rootCmd.Commands(),
// recursively) rather than a hand-kept list, so a newly added command is
// covered automatically — "N commands silently ignore --json" becomes a
// build failure here, not something a human has to notice against a real HA.
// ---------------------------------------------------------------------------

// leafCommands returns every *runnable* command in the tree — anything with
// a Run/RunE, including a command that is both runnable itself AND has
// subcommands (e.g. bare `hactl log` vs `hactl log show`; cobra allows both).
// Pure grouping commands (no Run/RunE, only there to hold subcommands) are
// walked into but never themselves returned.
func leafCommands(root *cobra.Command) []*cobra.Command {
	var out []*cobra.Command
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		// A family group is runnable only so that cobra reaches its argument
		// validator (H-22, args.go): its RunE prints the group's help, which
		// has no --json contract to keep. Asking the annotation keeps this
		// sweep over the commands that answer with data.
		if c.Runnable() && !isFamilyGroup(c) {
			out = append(out, c)
		}
		for _, ch := range c.Commands() {
			walk(ch)
		}
	}
	for _, c := range root.Commands() {
		walk(c)
	}
	return out
}

// cmdArgsOf returns a command's path with the root's own name stripped, e.g.
// "hactl ent ls" -> []string{"ent", "ls"}.
func cmdArgsOf(c *cobra.Command) []string {
	full := strings.Fields(c.CommandPath())
	if len(full) > 0 {
		full = full[1:]
	}
	return full
}

// isMutating reports whether a command writes to HA. Every write-family
// command in hactl is dry-run-by-default and gated behind --confirm (H-2 in
// INVARIANTS.md), so a registered --confirm flag is the generic,
// self-maintaining signal: a new write command is excluded automatically as
// long as it follows H-2, with no per-command list to keep in sync.
func isMutating(c *cobra.Command) bool {
	return c.Flags().Lookup("confirm") != nil
}

// verbatimByDesign holds leaf command names (the LAST path segment) whose
// entire point is to emit content verbatim for piping/round-tripping, not a
// structured data query:
//   - `cat`/`diff` exist for YAML round-tripping — see the "pipe-friendly,
//     round-trippable" comment on script.go's runScriptCat, and the identical
//     pattern on auto/helper/tpl cat and auto/script diff.
//   - `file`/`block` print a raw config file or block verbatim (config file,
//     config block).
//
// `eval` was on this list and did not belong: `tpl eval --json` has answered
// with a JSON envelope since H-10 forced it (HA renders a template to a STRING,
// and for non-scalars that string is Python's repr, so the text is returned
// verbatim INSIDE a document rather than as one). The manual's own enumeration
// of the commands --json does not reach copied the error and omitted `rtfm`,
// which really does ignore it — a hand-written list wrong in both directions at
// once (#12). It is derived now: TestManualNamesTheCommandsJSONDoesNotReach.
//
// Forcing --json on these would fight their actual, documented contract, so
// they refuse --json (jsonInertCommands) rather than being swept — not because
// they currently fail. The name list survives for the token-cap rule
// (TestVerbatimLeavesAreDispositionedForTheTokenCap), and
// TestJSONIsRefusedWhereItIsInert holds every leaf it names to the annotation.
var verbatimByDesign = map[string]bool{
	"cat":   true,
	"diff":  true,
	"file":  true,
	"block": true,
}

// There is deliberately no "needs a companion" category. The eight commands
// that need one to run at all (helper ls/show and config files call
// connectCompanion; ref scan/validate call connectRefSources; companion
// status/logs and companion wireguard status are companion commands by
// definition) used to sit in a `companionRequired` map that this test PRINTED
// and never asserted on, justified by "startCmdServer mocks only the core HA
// HTTP+WS surface". That justification was already false when it was written —
// this package stands up a companion-shaped httptest server in cat_test.go,
// helper_test.go, ref_test.go, script_test.go, auto_create_validation_test.go
// and more — and the cost of the excuse was `helper show` shipping a --json
// flag it never read. buildContractFixture now stands up
// startContractCompanion (json_contract_companion_test.go) alongside the fake
// HA, so those eight are asserted like every other read command.
type contractCategory int

const (
	catEnforced contractCategory = iota
	catMutating
	// catInert is a command `--json` cannot reach, which the root refuses the
	// flag on (D-385 (b)). Read from the command itself (jsonInertReason) —
	// the annotation and the refusal are one fact, so this sweep, the refusal
	// test and the manual's sentence cannot drift apart. It replaced three
	// hand-kept exclusion lists (meta, verbatim, action-only) whose members
	// accepted --json and ignored it.
	catInert
)

func classifyCommand(leaf *cobra.Command, _ string) contractCategory {
	switch {
	case jsonInertReason(leaf) != "":
		return catInert
	case isMutating(leaf):
		return catMutating
	default:
		return catEnforced
	}
}

// contractFixture is the shared HA+dir fixture every enforced command in
// TestJSONContract runs against, plus the one piece of state a caller cannot
// know ahead of time (the stable `log:` id `log show` needs as input).
type contractFixture struct {
	dir       string
	logShowID string
	companion *contractCompanion
}

// contractConfigEntries is how many entries the fixture's config-entries
// endpoint serves.
//
// It is 40 rather than 1 so the shared fixture can express a listing LONGER
// than the default caps — `--top 10` cuts it, and the whole thing is well past
// the 500-token prose cap. A one-row listing cannot tell a working `--full`
// from a broken one, and that is exactly how finding #21 stayed invisible to
// this tier while the real instance answered `config entries --full` with
// seven rows where the default gave ten.
const contractConfigEntries = 40

// configEntriesJSON is the fixture's /api/config/config_entries/entry payload:
// entry1 first (every positional in contractPosArgs names it), then filler
// with titles long enough that the listing has real width.
func configEntriesJSON() string {
	rows := []string{
		`{"entry_id":"entry1","domain":"mydomain","title":"My Domain","state":"loaded","source":"user","supports_options":true,"supports_reconfigure":false}`,
	}
	for i := 1; i < contractConfigEntries; i++ {
		rows = append(rows, fmt.Sprintf(
			`{"entry_id":"entry%02d","domain":"filler_domain_%02d","title":"Filler Integration Number %02d (a title with enough width to matter)",`+
				`"state":"loaded","source":"user","supports_options":false,"supports_reconfigure":false}`, i+1, i, i))
	}
	return "[" + strings.Join(rows, ",") + "]"
}

// buildContractFixture stands up ONE shared fake HA (startCmdServer) with
// enough data — states, registries, dashboards, logbook, history, config
// entries, a flow, an issue, and a trace — PLUS one companion-shaped stub
// (startContractCompanion), wired into the same temp dir's .env via
// COMPANION_URL, to exercise every enforced command in one pass. Commands are
// read-only here (mutating ones are excluded before we ever get this far), so
// sharing one server/dir across all of them is safe.
func buildContractFixture(t *testing.T) *contractFixture {
	t.Helper()

	states := []map[string]any{
		{
			"entity_id": "light.kitchen", "state": "on",
			"last_changed": "2026-01-01T09:00:00+00:00", "last_updated": "2026-01-01T09:00:00+00:00",
			"attributes": map[string]any{"friendly_name": "Kitchen Light"},
		},
		{
			"entity_id": "sensor.temp", "state": "21.5",
			"last_changed": "2026-01-01T10:00:00+00:00", "last_updated": "2026-01-01T10:00:00+00:00",
			"attributes": map[string]any{"friendly_name": "Temp Sensor"},
		},
		{
			"entity_id": "binary_sensor.door", "state": "off",
			"last_changed": "2026-01-01T08:00:00+00:00", "last_updated": "2026-01-01T08:00:00+00:00",
			"attributes": map[string]any{},
		},
		{
			// A state wider than the column `ent ls` renders it in. Without one,
			// clause (6) passes over every listing in this sweep for the reason
			// the whole 2026-07-30 report was about: the condition it tests for
			// cannot occur. 76 of the reference instance's 4486 entities hold a
			// timestamp state exactly like this one, and `ent ls --json`
			// answered "2026-07-31T03:13:..." for every one of them.
			"entity_id": "sensor.next_scheduled_backup", "state": "2026-08-01T03:33:44+00:00",
			"last_changed": "2026-01-01T04:00:00+00:00", "last_updated": "2026-01-01T04:00:00+00:00",
			"attributes": map[string]any{"friendly_name": "Next Scheduled Backup", "device_class": "timestamp"},
		},
		{
			"entity_id": "automation.morning", "state": "on",
			"last_changed": "2026-01-01T08:00:00+00:00", "last_updated": "2026-01-01T08:00:00+00:00",
			"attributes": map[string]any{
				"friendly_name": "Morning Routine", "mode": "single", "current": 0,
				"id": "1700000000000", "last_triggered": "2026-01-01T08:00:00+00:00",
			},
		},
		{
			"entity_id": "script.wakeup", "state": "on",
			"last_changed": "2026-01-01T07:00:00+00:00", "last_updated": "2026-01-01T07:00:00+00:00",
			"attributes": map[string]any{
				"friendly_name": "Wake Up", "mode": "single", "current": 0,
				"last_triggered": "2026-01-01T07:00:00+00:00",
			},
		},
		{
			"entity_id": "group.livingroom", "state": "on",
			"last_changed": "2026-01-01T06:00:00+00:00", "last_updated": "2026-01-01T06:00:00+00:00",
			"attributes": map[string]any{"entity_id": []string{"light.kitchen"}, "friendly_name": "Living Room"},
		},
		{
			"entity_id": "update.mydomain", "state": "off",
			"last_changed": "2026-01-01T05:00:00+00:00", "last_updated": "2026-01-01T05:00:00+00:00",
			"attributes": map[string]any{"title": "My Domain", "installed_version": "1.2.3"},
		},
	}

	const historyJSON = `[[
		{"entity_id":"sensor.temp","state":"21.5","last_changed":"2026-01-01T10:00:00+00:00","attributes":{}},
		{"entity_id":"sensor.temp","state":"22.1","last_changed":"2026-01-01T11:00:00+00:00","attributes":{}},
		{"entity_id":"sensor.temp","state":"45.0","last_changed":"2026-01-01T12:00:00+00:00","attributes":{}}
	]]`

	const logbookJSON = `[
		{"entity_id":"light.kitchen","name":"Kitchen Light","state":"on","when":"2026-01-01T10:00:00+00:00","context_user_id":"user1"},
		{"entity_id":"light.kitchen","name":"Kitchen Light","state":"off","when":"2026-01-01T09:00:00+00:00","context_event_type":"automation_triggered","context_name":"Morning Routine"}
	]`

	httpHandlers := map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(states)
		},
		"/api/states/": func(w http.ResponseWriter, r *http.Request) {
			id := strings.TrimPrefix(r.URL.Path, "/api/states/")
			for _, s := range states {
				if s["entity_id"] == id {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(s)
					return
				}
			}
			http.Error(w, "not found", http.StatusNotFound)
		},
		"/api/history/period/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, historyJSON)
		},
		// `tpl eval` joined this sweep when `eval` left verbatimByDesign, where
		// it never belonged: it answers --json with a JSON envelope and has
		// since H-10. Home Assistant renders a template to plain text, not JSON,
		// so the handler answers as HA does.
		"/api/template": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprint(w, "2")
		},
		"/api/logbook/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, logbookJSON)
		},
		// Two records, and the long one is load-bearing: with a four-character
		// "boom" the log family's clause (6) passes without ever reaching the
		// width it exists to police, which is the green-by-construction shape
		// this whole sweep is built against. The dotted logger name is the other
		// half — the displayed segment has to be able to differ from the
		// matched one (finding #16).
		"/api/error_log": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprint(w, "2026-01-01 05:00:00.000 ERROR (MainThread) [mydomain.sensor] boom\n"+
				"2026-01-01 05:01:00.000 ERROR (MainThread) [homeassistant.components.mydomain.config] "+
				"could not reach the configured endpoint after three attempts; the collector stays "+
				"degraded until the next successful poll\n")
		},
		"/api/config": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"version":"2026.7.0","location_name":"Home","state":"RUNNING","time_zone":"UTC","components":["recorder"],"safe_mode":false}`)
		},
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, configEntriesJSON())
		},
		"/api/diagnostics/config_entry/entry1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"data":{"options":{"foo":"bar"}}}`)
		},
		"/api/config/config_entries/flow/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"flow_id":"flow123","type":"form","step_id":"init","handler":"mydomain","data_schema":[]}`)
		},
	}

	wsResponses := map[string]any{
		"config/area_registry/list":   []map[string]any{{"area_id": "kitchen_id", "name": "Kitchen"}},
		"config/floor_registry/list":  []map[string]any{{"floor_id": "ground", "name": "Ground", "level": 0}},
		"config/label_registry/list":  []map[string]any{{"label_id": "energy", "name": "Energy"}},
		"config/device_registry/list": []map[string]any{{"id": "dev1", "name": "My Device", "manufacturer": "Acme", "model": "X1", "area_id": "kitchen_id"}},
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "light.kitchen", "device_id": "dev1", "area_id": "kitchen_id", "labels": []string{"energy"}},
			{"entity_id": "sensor.temp", "device_id": "dev1", "area_id": "kitchen_id"},
			{"entity_id": "automation.morning", "area_id": "kitchen_id"},
			{"entity_id": "script.wakeup"},
		},
		// HA's trace/list returns a FLAT array of trace summaries; haapi's
		// WSClient.TraceList groups them into the "domain.item_id" map
		// client-side, so the fixture must mimic the real wire shape (a flat
		// array), not the already-grouped result type.
		"trace/list": []map[string]any{
			{
				"run_id": "run1", "domain": "automation", "item_id": "1700000000000",
				"last_step": "action/0", "state": "stopped", "script_execution": "finished",
				"trigger": "time", "error": "",
				"timestamp": map[string]any{"start": "2026-01-01T08:00:00+00:00", "finish": "2026-01-01T08:00:01+00:00"},
			},
			{
				"run_id": "run2", "domain": "script", "item_id": "wakeup",
				"last_step": "action/0", "state": "stopped", "script_execution": "finished",
				"trigger": "", "error": "",
				"timestamp": map[string]any{"start": "2026-01-01T07:00:00+00:00", "finish": "2026-01-01T07:00:01+00:00"},
			},
		},
		"trace/get": map[string]any{
			"run_id": "run2", "domain": "script", "item_id": "wakeup", "last_step": "action/0",
			"state": "stopped", "script_execution": "finished",
			"timestamp": map[string]any{"start": "2026-01-01T07:00:00+00:00", "finish": "2026-01-01T07:00:01+00:00"},
			"trace":     map[string]any{"action/0": []map[string]any{{"path": "action/0", "timestamp": "2026-01-01T07:00:00+00:00"}}},
		},
		"repairs/list_issues": map[string]any{
			"issues": []map[string]any{
				{"domain": "mydomain", "issue_id": "issue1", "severity": "warning", "translation_key": "tk", "is_fixable": false, "ignored": false, "breaks_in_ha_version": ""},
			},
		},
		"lovelace/dashboards/list": []map[string]any{{"id": "dash1", "url_path": "main", "title": "Main", "mode": "storage"}},
		"lovelace/config": map[string]any{
			"views": []map[string]any{
				{"title": "Main", "path": "main", "type": "masonry", "cards": []map[string]any{
					{"type": "entities", "entities": []string{"light.kitchen"}},
				}},
			},
		},
		"lovelace/resources": []map[string]any{{"id": "1", "type": "module", "url": "/local/custom.js"}},
		"energy/get_prefs":   energyPrefsFixture,
		// stats ls: one statistic of a deleted sensor (no_state) and one of
		// the live light — the shapes TestOracleValidateStatisticsShape pins.
		"recorder/list_statistic_ids": []map[string]any{
			{"statistic_id": "sensor.old_meter", "source": "recorder", "name": nil, "display_unit_of_measurement": "kWh", "has_mean": false, "has_sum": true},
			{"statistic_id": "sensor.grid_in", "source": "recorder", "name": nil, "display_unit_of_measurement": "kWh", "has_mean": false, "has_sum": true},
		},
		// ent show asks for the entity's long-term statistics metadata; with
		// none in the fixture it printed only `statistics_error`, so the
		// glossary gate never saw the `statistics` object real houses print
		// (#295). One mean statistic for the light the sweep shows.
		"recorder/get_statistics_metadata": meanMetadata("light.kitchen"),
		"recorder/validate_statistics": map[string]any{
			"sensor.old_meter": []map[string]any{{"type": "no_state", "data": map[string]any{"statistic_id": "sensor.old_meter"}}},
		},
		// cc ls/show discover components from loaded integration manifests
		// (WS manifest/list); a matching update.* entity only ENRICHES an
		// already-confirmed domain's version, it never adds one on its own.
		"manifest/list": []map[string]any{
			{"domain": "mydomain", "name": "My Domain", "version": "1.2.3", "is_built_in": false},
		},
	}

	ts := startCmdServer(t, wsResponses, httpHandlers)

	// The companion side-car. COMPANION_URL is appended to the .env
	// startCmdServer already wrote, which is the first branch of
	// companion.Discover — so discovery needs no Supervisor WS proxy in the
	// fake HA (the same shortcut cat_test.go, ref_test.go and helper_test.go
	// take).
	cs := startContractCompanion(t)
	envPath := filepath.Join(ts.dir, ".env")
	env, err := os.ReadFile(envPath) //nolint:gosec // path from t.TempDir(), not user input
	if err != nil {
		t.Fatalf("reading fixture .env: %v", err)
	}
	env = fmt.Appendf(env, "COMPANION_URL=%s\nCOMPANION_TOKEN=test-token\n", cs.srv.URL)
	if err := os.WriteFile(envPath, env, 0o600); err != nil { //nolint:gosec // fixture dir from t.TempDir(), not user input
		t.Fatalf("wiring COMPANION_URL into fixture .env: %v", err)
	}

	// `log show <id>` resolves a previously-registered `log:` short id from
	// the local ids registry — it never re-fetches logs — so seed one here
	// the way `hactl log` itself would have.
	reg := ids.NewRegistry(filepath.Join(ts.dir, "cache", "ids.json"))
	logShowID := reg.GetOrCreate("log", "2026-01-01 05:00:00.000|mydomain.sensor|boom")
	if err := reg.Save(); err != nil {
		t.Fatalf("seeding ids registry: %v", err)
	}

	return &contractFixture{dir: ts.dir, logShowID: logShowID, companion: cs}
}

// contractPosArgs maps a full command path (minus "hactl ") to the
// positional arguments it needs against buildContractFixture's data. Every
// command classified catEnforced by classifyCommand MUST have an entry here
// (asserted by TestJSONContract) so a command with nowhere to route falls
// out as a loud test failure, not a silent gap.
func contractPosArgs(f *contractFixture) map[string][]string {
	return map[string][]string{
		"version":             nil,
		"area ls":             nil,
		"auto ls":             nil,
		"auto show":           {"morning"},
		"cache status":        nil,
		"changes":             nil,
		"cc ls":               nil,
		"cc show":             {"mydomain"},
		"cc logs":             {"mydomain"},
		"device ls":           nil,
		"device show":         {"dev1"},
		"ent ls":              nil,
		"ent show":            {"light.kitchen"},
		"ent hist":            {"light.kitchen"},
		"ent anomalies":       {"light.kitchen"},
		"ent related":         {"light.kitchen"},
		"ent who":             {"light.kitchen"},
		"energy show":         nil,
		"stats ls":            nil,
		"floor ls":            nil,
		"health":              nil,
		"config entries":      nil,
		"config show":         {"entry1"},
		"config flow-inspect": {"flow123"},
		"issues":              nil,
		"label ls":            nil,
		"log":                 nil,
		"script ls":           nil,
		"script show":         {"wakeup"},
		"trace show":          {"script.wakeup/run2"},
		"trace ls":            {"morning"},
		"dash ls":             nil,
		"dash show":           nil,
		"dash resources":      nil,
		"dash grep":           {"light.kitchen"},
		"log show":            {f.logShowID},
		"tpl eval":            {"{{ 1 + 1 }}"},
		"policy show":         nil,
		"policy check":        {"entity:light.kitchen", "read"},
		"policy lint":         nil,
		"policy review":       nil,
		// Under the fixture's own directory, so the sweep never reads the
		// caller's real ~/.hactl/agents.
		"agent ls": {"--root", f.dir},

		// The eight the deleted companionRequired list used to skip. They are
		// ordinary rows here — the only thing that made them special was the
		// fixture's missing companion, which startContractCompanion supplies.
		"helper ls":                  nil,
		"helper show":                {"guest_mode"},
		"tpl ls":                     nil,
		"config files":               nil,
		"config trash ls":            nil,
		"ref scan":                   {"light.kitchen"},
		"grep":                       {"kitchen"},
		"ref validate":               nil,
		"companion status":           nil,
		"companion logs":             nil,
		"companion wireguard status": nil,
	}
}

// TestJSONContract walks the live cobra command tree and asserts the --json
// contract (H-10) on every read command it can exercise. New commands are
// covered automatically the moment they're added to the tree — the whole
// point is that "N commands silently ignore --json" becomes a test failure
// here, not something a human has to notice.
func TestJSONContract(t *testing.T) {
	// Force cobra's lazily-added builtin commands into the tree so they are
	// seen (and classified inert, see jsonInertReason) regardless of what ran
	// before this test in the same process.
	rootCmd.InitDefaultHelpCmd()
	rootCmd.InitDefaultCompletionCmd()

	fixture := buildContractFixture(t)
	posArgs := contractPosArgs(fixture)

	leaves := leafCommands(rootCmd)
	sort.Slice(leaves, func(i, j int) bool { return leaves[i].CommandPath() < leaves[j].CommandPath() })

	var tested, refused []string

	for _, leaf := range leaves {
		args := cmdArgsOf(leaf)
		path := strings.Join(args, " ")

		switch classifyCommand(leaf, path) {
		case catMutating:
			// Out of scope by definition (a write command); not logged
			// individually to keep signal high.
			continue
		case catInert:
			// Refuses the flag; TestJSONIsRefusedWhereItIsInert drives each.
			refused = append(refused, path)
			continue
		}

		extra, ok := posArgs[path]
		if !ok {
			t.Errorf("H-10 sweep: leaf command %q has no fixture registered in contractPosArgs — "+
				"either add one, or — if --json cannot reach it — annotate it in jsonInertCommands "+
				"so the root refuses the flag (D-385)", path)
			continue
		}

		tested = append(tested, path)
		withTop := declaresFlag(leaf, "top", "")
		t.Run(strings.ReplaceAll(path, " ", "_"), func(t *testing.T) {
			assertJSONContract(t, fixture.dir, args, extra, withTop)
		})
	}

	// Not a log line: an unstubbed companion route means a swept command ran
	// degraded, which is the shape of the gap the deleted skip list was.
	fixture.companion.assertRoutesComplete(t)

	sort.Strings(refused)
	t.Logf("H-10 sweep: asserted the --json contract on %d read command(s): %s",
		len(tested), strings.Join(tested, ", "))
	t.Logf("H-10 sweep: %d command(s) refuse --json (D-385): %s",
		len(refused), strings.Join(refused, ", "))
}

// assertJSONContract runs cmdArgs+extra with --json and --top 1 against the
// shared fixture at dir, and checks all three H-10 properties: (1) strict
// JSON, (3) no leading human header line, and (2) a second run with --top 1000
// contains the same number of array elements, at every depth. A command that
// does not declare --top (D-385) is run twice without it: clause (2) has no
// subject there, and passing the flag would be refused.
func assertJSONContract(t *testing.T, dir string, cmdArgs, extra []string, withTop bool) {
	t.Helper()

	run := func(top int) string {
		t.Helper()
		args := make([]string, 0, 1+len(cmdArgs)+len(extra)+5)
		args = append(args, "hactl")
		args = append(args, cmdArgs...)
		args = append(args, extra...)
		args = append(args, "--dir", dir, "--json")
		if withTop {
			args = append(args, "--top", strconv.Itoa(top))
		}
		var buf bytes.Buffer
		if err := RunWithOutput(args, &buf); err != nil {
			t.Fatalf("command failed: %v\nargs: %v\noutput: %s", err, args[1:], buf.String())
		}
		return buf.String()
	}

	small := run(1)

	// (1) stdout parses strictly as JSON.
	var parsedSmall any
	if err := json.Unmarshal([]byte(small), &parsedSmall); err != nil {
		t.Fatalf("--json output does not parse as JSON: %v\noutput:\n%s", err, small)
	}

	// (3) no human header line before the JSON — the first non-whitespace
	// byte must open a JSON value.
	trimmed := strings.TrimLeft(small, " \t\r\n")
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		t.Fatalf("--json output does not start with JSON (a human header line precedes it):\n%s", small)
	}

	// (4) no rendered wall clock anywhere in the document.
	assertNoRenderedClock(t, parsedSmall, "", small)
	// (8) every key is in the manual's glossary, with the type it was
	// printed with (D-386).
	assertKeysInGlossary(t, cmdArgs, parsedSmall)

	// (5) no rendered absence placeholder anywhere in the document.
	assertNoRenderedPlaceholder(t, parsedSmall, "", small)

	// (6) no display truncation anywhere in the document.
	assertNoDisplayTruncation(t, parsedSmall, "", small)

	// (2) --top must not remove a single element from JSON output (defeats
	// defect A generically).
	//
	// Elements are counted at EVERY depth, not just the top level. The
	// top-level-array-only version of this check was vacuous for an
	// object-shaped answer that WRAPS a list, and `companion logs` was exactly
	// that: its payload is {"entries": [...]} and its --top reached the
	// companion as a source-side `limit`, so `--json --top 1` returned one
	// record of the buffer as a perfectly-parseable complete answer. Counting
	// is also why this can run against every command rather than only the
	// array-shaped ones: a count is structural, so unlike a byte- or
	// deep-equality comparison it does not trip over object-shaped commands
	// that legitimately report live, --top-unrelated state (`cache status`
	// reports on-disk db sizes, which grow simply from being opened).
	//
	// That immunity covers varying SCALARS only, not a varying array LENGTH:
	// the two runs are two separate processes, so a command whose payload is a
	// time-bucketed window straddling a boundary, or whose first run causes a
	// side effect the second one reads, would legitimately return a different
	// number of elements and fail here through no fault of --top. No command on
	// this sweep does that today; one that did would need an exemption stated
	// here, not a weaker count.
	large := run(1000)
	var parsedLarge any
	if err := json.Unmarshal([]byte(large), &parsedLarge); err != nil {
		t.Fatalf("--json output (--top 1000) does not parse as JSON: %v\noutput:\n%s", err, large)
	}
	_, smallIsArr := parsedSmall.([]any)
	_, largeIsArr := parsedLarge.([]any)
	if smallIsArr != largeIsArr {
		t.Fatalf("--json output shape changed between --top values: --top 1 array=%v, --top 1000 array=%v\n--top 1:\n%s\n--top 1000:\n%s",
			smallIsArr, largeIsArr, small, large)
	}
	if got, want := countJSONElements(parsedSmall), countJSONElements(parsedLarge); got != want {
		t.Fatalf("--top changed the number of JSON elements (defect A): --top 1 -> %d element(s), --top 1000 -> %d element(s)\n--top 1:\n%s\n--top 1000:\n%s",
			got, want, small, large)
	}
}

// countJSONElements returns the total number of array elements in a decoded
// JSON value, at every depth — the quantity H-10's clause (2) says --top may
// never change.
func countJSONElements(v any) int {
	switch t := v.(type) {
	case []any:
		n := len(t)
		for _, e := range t {
			n += countJSONElements(e)
		}
		return n
	case map[string]any:
		n := 0
		for _, e := range t {
			n += countJSONElements(e)
		}
		return n
	default:
		return 0
	}
}

// TestRootHelp_NeverTokenTruncated is the direct regression test for defect C:
// cobra's help writer used to go through the same --tokensmax cap as normal
// output, so `hactl --help` (2000+ bytes; --tokensmax defaults to 500 tokens
// ~= 2000 bytes) was cut off mid-word. It goes through the real
// Execute()-shaped path (cmd.RunWithOutput -> RunWithOutputContext ->
// applyTokenPolicy), unlike cmd_test.go's TestRootCommandHelp, which calls
// rootCmd.Execute() directly and so never went through applyTokenPolicy at
// all — which is exactly why that test never caught this.
func TestRootHelp_NeverTokenTruncated(t *testing.T) {
	var buf bytes.Buffer
	if err := RunWithOutput([]string{"hactl", "--help"}, &buf); err != nil {
		t.Fatalf("--help failed: %v", err)
	}
	out := buf.String()

	if strings.Contains(out, "output capped at") {
		t.Fatalf("--help output was token-capped (defect C):\n%s", out)
	}
	if !strings.Contains(out, issuesURL) {
		t.Errorf("--help output looks truncated: missing trailing content (%q)\noutput:\n%s", issuesURL, out)
	}
	// Sanity: the default --tokensmax=500 (~2000 bytes) would have triggered
	// truncation had help not been exempted, so this test cannot pass
	// vacuously against a short help screen.
	if len(out) < 2000 {
		t.Fatalf("help output unexpectedly short (%d bytes) — cannot prove the --tokensmax exemption "+
			"actually did anything; did the root command's command list shrink, or is --tokensmax no "+
			"longer 500 by default?", len(out))
	}
}

// TestVersionJSON_Shape checks `hactl version --json` beyond the generic
// contract: it must carry the same information the text form does.
func TestVersionJSON_Shape(t *testing.T) {
	// A release build carries the HA versions it was tested against; a
	// test build does not, so without this the glossary gate below never
	// saw `tested_ha` (#295).
	old := testedHA
	testedHA = "2026.12.1, 2026.11.3"
	t.Cleanup(func() { testedHA = old })

	var buf bytes.Buffer
	if err := RunWithOutput([]string{"hactl", "version", "--json"}, &buf); err != nil {
		t.Fatalf("version --json failed: %v", err)
	}
	var got versionInfo
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("version --json did not parse: %v\n%s", err, buf.String())
	}
	if got.Version == "" {
		t.Errorf("version --json: empty version, got %+v", got)
	}
	if got.Project != projectURL || got.Issues != issuesURL {
		t.Errorf("version --json: project/issues URLs missing or wrong: %+v", got)
	}
	if got.TestedHA != testedHA {
		t.Errorf("version --json: tested_ha = %q, want %q", got.TestedHA, testedHA)
	}
	var doc any
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("version --json did not parse: %v", err)
	}
	assertKeysInGlossary(t, []string{"version"}, doc)
}

// TestScriptShowJSON_Shape checks `hactl script show --json` beyond the
// generic contract: per the task brief, it must carry the script id, state,
// mode, and the trace list keyed by `trc:` ids.
func TestScriptShowJSON_Shape(t *testing.T) {
	fixture := buildContractFixture(t)

	var buf bytes.Buffer
	args := []string{"hactl", "script", "show", "wakeup", "--dir", fixture.dir, "--json"}
	if err := RunWithOutput(args, &buf); err != nil {
		t.Fatalf("script show --json failed: %v\n%s", err, buf.String())
	}

	var got scriptShowResult
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("script show --json did not parse: %v\n%s", err, buf.String())
	}
	if got.ID != "wakeup" {
		t.Errorf("id = %q, want %q", got.ID, "wakeup")
	}
	if got.ConfigKey != "wakeup" {
		t.Errorf("config_key = %q, want %q (D-341: present also when it equals the object id)", got.ConfigKey, "wakeup")
	}
	if got.State == "" {
		t.Error("state missing")
	}
	if got.Mode == "" {
		t.Error("mode missing")
	}
	if len(got.Traces) == 0 {
		t.Fatalf("traces missing: %+v", got)
	}
	if !strings.HasPrefix(got.Traces[0].ID, "trc:") {
		t.Errorf("trace id should be a trc: short id, got %q", got.Traces[0].ID)
	}
}

// ---------------------------------------------------------------------------
// H-10, clause (4): a rendered wall clock never reaches a machine.
//
// `ent ls`, `ent hist`, `log` and `log show` built a format.Table whose cells
// were internal/clock's HUMAN rendering and then rendered that same table as
// JSON, so `ent ls --json` reported `"last_changed": "06:31"` for an entity
// whose wire value was `2026-07-30T04:31:28.653662+00:00` — no date, no year,
// no offset — and `"07-28 11:52"` for anything older than today, which a
// machine cannot even date. `ent show --json` emitted the full instant for the
// SAME field, so two commands disagreed about one field's shape.
//
// The gate is written against the SHAPE of the value rather than a list of
// timestamp-ish field names, and that is the whole point: a name list is the
// enumeration this repository keeps being bitten by, and it would have missed
// `first_seen`/`last_seen` (the deduped log view) exactly as the original fix
// missed them. Every shape below is one internal/clock can produce and nothing
// else in hactl's JSON legitimately does.
// ---------------------------------------------------------------------------

// renderedClockShapes are the human renderings clock.Short, clock.ShortSeconds
// and the log pipeline's naive local stamp produce. A JSON string matching any
// of them is a table cell that escaped into the machine contract.
var renderedClockShapes = []struct {
	name string
	re   *regexp.Regexp
}{
	{"clock.Short, same day (HH:MM)", regexp.MustCompile(`^\d{2}:\d{2}$`)},
	{"clock.ShortSeconds, same day (HH:MM:SS)", regexp.MustCompile(`^\d{2}:\d{2}:\d{2}$`)},
	{"clock.Short, other day (MM-DD HH:MM)", regexp.MustCompile(`^\d{2}-\d{2} \d{2}:\d{2}$`)},
	{"clock.ShortSeconds, other day (MM-DD HH:MM:SS)", regexp.MustCompile(`^\d{2}-\d{2} \d{2}:\d{2}:\d{2}$`)},
	{"a naive local stamp with no zone (YYYY-MM-DD HH:MM:SS)", regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(\.\d+)?$`)},
}

// assertNoRenderedClock walks a decoded --json document and fails on any string
// value shaped like a rendered clock, naming the path so the offending column
// is obvious.
func assertNoRenderedClock(t *testing.T, v any, path, raw string) {
	t.Helper()
	switch node := v.(type) {
	case map[string]any:
		for k, e := range node {
			assertNoRenderedClock(t, e, path+"."+k, raw)
		}
	case []any:
		for i, e := range node {
			assertNoRenderedClock(t, e, fmt.Sprintf("%s[%d]", path, i), raw)
		}
	case string:
		for _, shape := range renderedClockShapes {
			if shape.re.MatchString(node) {
				t.Errorf("--json carries a rendered wall clock at %s: %q looks like %s.\n"+
					"JSON timestamps must be the full instant with its UTC offset (clock.ISO); the short form "+
					"belongs to the text table only. If this column is a table cell, give it a machine value "+
					"with format.Table.SetMachine.\noutput:\n%s",
					strings.TrimPrefix(path, "."), node, shape.name, raw)
				return
			}
		}
	}
}

// ---------------------------------------------------------------------------
// H-10, clause (5): a rendered absence never reaches a machine.
//
// `config entries --json` reported `disabled_by: "-"` on all 212 entries that
// were NOT disabled, because the JSON rendering re-uses the table row and the
// row cell came from dashIfEmpty. Its sibling `config show --json` reported
// `""` for the same field of the same entry, so one command said "every entry
// is disabled" to `if entry["disabled_by"]` and the other said the truth
// (finding #22).
//
// The same mechanism one column over is yesNo: `"options": "yes"` where a
// machine wants `true`, and "no" is a non-empty string too — a boolean that
// reads as true in both of its states.
//
// The check is on the SHAPE of the value, like clause (4) and for the same
// reason: a list of column names is the enumeration that forgets whichever
// column is added next. Exemptions are per-field and each has to say why.
// ---------------------------------------------------------------------------

// renderedPlaceholders are the strings hactl's table renderers put in a cell
// that stands for a value the wire did not carry, or for a value a machine
// should receive typed.
//
// The list read `-`, `yes`, `no` until WP5, and that is how `dash ls --json`
// shipped `"admin": "false"` past a gate written to catch exactly this
// (finding #59): the vocabulary was the two renderers the PREVIOUS fix had
// touched, so `strconv.FormatBool`'s own output was outside a check whose
// stated principle is "the shape of the value, never a list of columns". A
// value gate can only ever hold a list of values, which is why the structural
// half — `dev/surfaces/boolcell.manifest`, every bool that becomes a cell —
// exists beside it. That half also covers the one this can never see:
// `boolCell` renders false as `""`, and an empty string is legitimately empty
// everywhere.
var renderedPlaceholders = map[string]string{
	"-":     "dashIfEmpty's stand-in for an empty string — a machine reads it as a value",
	"yes":   "yesNo's rendering of true — a machine wants the bool",
	"no":    "yesNo's rendering of false — non-empty, so it reads as true",
	"true":  "strconv.FormatBool's rendering of true — a machine wants the bool",
	"false": "strconv.FormatBool's rendering of false — non-empty, so it reads as true",
}

// passedThroughJSONField names the fields whose value hactl copies from Home
// Assistant rather than rendering, and where one of the strings above is
// therefore HA's own answer and not a placeholder.
//
// `state` is the only one, and it is genuinely reachable: an input_select or a
// template binary sensor may legitimately hold "yes", "no" or "-". Every other
// field stays covered, including whichever column is added next.
func passedThroughJSONField(field string) bool {
	return field == "state"
}

// assertNoRenderedPlaceholder walks a decoded --json document and fails on any
// string value that is one of the renderers' placeholders, naming the path so
// the offending column is obvious.
func assertNoRenderedPlaceholder(t *testing.T, v any, path, raw string) {
	t.Helper()
	switch node := v.(type) {
	case map[string]any:
		for k, e := range node {
			if passedThroughJSONField(k) {
				continue
			}
			assertNoRenderedPlaceholder(t, e, path+"."+k, raw)
		}
	case []any:
		for i, e := range node {
			assertNoRenderedPlaceholder(t, e, fmt.Sprintf("%s[%d]", path, i), raw)
		}
	case string:
		if why, bad := renderedPlaceholders[node]; bad {
			t.Errorf("--json carries a rendered placeholder at %s: %q is %s.\n"+
				"Give the column its machine value with format.Table.SetMachine, or emit the "+
				"underlying field directly.\noutput:\n%s",
				strings.TrimPrefix(path, "."), node, why, raw)
		}
	}
}

// ---------------------------------------------------------------------------
// H-10, clause (6): a display truncation never reaches a machine.
//
// The third instance of the pole clauses (4) and (5) set. Every log-family
// renderer cut its message to 60 bytes while BUILDING the row — before the cell
// reached format.Table, the only thing that knows whether it is writing for a
// person — so `log --json --full --tokensmax 0` returned messages of exactly 60
// characters for entries whose true text was a multi-kilobyte traceback, and no
// combination of flags could recover them (finding #14). `ent ls --json`
// answered `"state": "2026-07-31T03:13:..."` for 76 of the reference instance's
// 4486 entities while `ent show --json` answered the whole instant for the same
// field — the sibling disagreement clause (5) is also about.
//
// The check is on the SHAPE of the value: format.TruncationMarker is a single
// rune emitted by exactly one function, format.Clip, and only ever for a text
// table. A `…` in a machine document therefore means a cell escaped, whichever
// column it is and whenever it was added. The old marker was "..." and Home
// Assistant's own messages are full of those, which is the other half of why
// the marker is what it is.
// ---------------------------------------------------------------------------

// assertNoDisplayTruncation walks a decoded --json document and fails on any
// string carrying the text renderer's truncation marker.
//
// Unlike clause (5), this one has NO field exemption, and `state` is the reason
// it must not: `ent ls` truncated the state column, and skipping it here would
// leave the check blind to the exact site — 76 of the reference instance's 4486
// entities — that made this clause worth writing. Clause (5) exempts `state`
// because an input_select may honestly hold "yes"; the equivalent worry here is
// a state that legitimately contains "…", and there is not one on the reference
// instance: zero of 4486 rows carry the character anywhere (measured
// 2026-07-31). An exemption inherited from the neighbouring clause without
// re-asking whether it applies is how a gate ends up covering everything but
// the defect.
func assertNoDisplayTruncation(t *testing.T, v any, path, raw string) {
	t.Helper()
	switch node := v.(type) {
	case map[string]any:
		for k, e := range node {
			assertNoDisplayTruncation(t, e, path+"."+k, raw)
		}
	case []any:
		for i, e := range node {
			assertNoDisplayTruncation(t, e, fmt.Sprintf("%s[%d]", path, i), raw)
		}
	case string:
		if strings.Contains(node, format.TruncationMarker) {
			t.Errorf("--json carries a display truncation at %s: %q ends in the text table's "+
				"marker.\nA column too wide to print declares its width with "+
				"format.Table.SetWidth, which only renderText consults — never shorten a value "+
				"while building the row.\noutput:\n%s",
				strings.TrimPrefix(path, "."), node, raw)
		}
	}
}

// TestLogJSON_CarriesTheWholeMessage is clause (6)'s positive half, and the
// direct regression test for finding #14.
//
// The sweep above proves no swept document CONTAINS a truncation; this proves
// the value that used to be truncated is present in full, which a document that
// simply dropped the column would also satisfy.
func TestLogJSON_CarriesTheWholeMessage(t *testing.T) {
	const long = "Shape watch probe could not reach the configured endpoint at 192.0.2.41:8443 " +
		"after 3 attempts; the collector stays degraded until the next successful poll"
	// A first line under the display budget, so the old LENGTH test let it
	// through untouched and its newline reached the table cell.
	const multiline = "loader skipped 2 sources\n  alpha: unparseable manifest\n  beta: no reader"

	ts := startCmdServer(t, map[string]any{
		"system_log/list": []map[string]any{
			{"name": "custom_components.shapewatch.diagnostics.probe", "message": []string{long},
				"level": "ERROR", "timestamp": 1.7e9, "count": 1},
			{"name": "custom_components.shapewatch.helpers.loader", "message": []string{multiline},
				"level": "WARNING", "timestamp": 1.7e9, "count": 1},
		},
	}, nil)
	withFlagDir(t, ts.dir)
	withLogFlags(t, false, "", false)

	oldJSON := flagJSON
	flagJSON = true
	defer func() { flagJSON = oldJSON }()

	var buf bytes.Buffer
	if err := runLog(listingCmd(context.Background(), "log"), &buf, false); err != nil {
		t.Fatalf("runLog: %v", err)
	}
	var rows []map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rows); err != nil {
		t.Fatalf("log --json is not a JSON array: %v\n%s", err, buf.String())
	}
	if len(rows) != 2 {
		t.Fatalf("log --json returned %d rows, want 2:\n%s", len(rows), buf.String())
	}
	got := map[string]string{}
	for _, row := range rows {
		component, _ := row["component"].(string)
		message, _ := row["message"].(string)
		got[component] = message
	}
	// The component field is the FULL logger name — the value --component
	// matched against (finding #16). The table's last-segment form is
	// display-only.
	for component, want := range map[string]string{
		"custom_components.shapewatch.diagnostics.probe": long,
		"custom_components.shapewatch.helpers.loader":    multiline,
	} {
		if got[component] != want {
			t.Errorf("log --json: component %q carries\n got %q\nwant %q", component, got[component], want)
		}
	}
}

// TestLogText_ComponentIsTheLastSegment is the control for the case above: the
// machine value moved, and the reader's column must not have. A fix that made
// both audiences read the full dotted name would satisfy clause (6) and widen
// every log table by 30 characters.
func TestLogText_ComponentIsTheLastSegment(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"system_log/list": []map[string]any{
			{"name": "homeassistant.components.template.config", "message": []string{"bad template"},
				"level": "ERROR", "timestamp": 1.7e9, "count": 1},
		},
	}, nil)
	withFlagDir(t, ts.dir)
	withLogFlags(t, false, "", false)

	var buf bytes.Buffer
	if err := runLog(listingCmd(context.Background(), "log"), &buf, false); err != nil {
		t.Fatalf("runLog: %v", err)
	}
	if strings.Contains(buf.String(), "homeassistant.components.template.config") {
		t.Errorf("the text table prints the whole logger name:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "config") {
		t.Errorf("the text table lost the component column:\n%s", buf.String())
	}
}
