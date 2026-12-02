package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// ---------------------------------------------------------------------------
// ent delete (#196, D-245..D-249) at the unit tier.
//
// The rig is one fake instance whose registry and states a remove changes, so
// a confirmed run's read-back sees what Home Assistant would show it. The
// companion is the same server (pointAtCompanion) unless a test leaves it out.
// ---------------------------------------------------------------------------

type entDeleteRig struct {
	t  *testing.T
	ts *cmdTestServer

	mu            sync.Mutex
	registry      []map[string]any
	states        []map[string]any
	entries       []map[string]any
	entriesFail   bool
	dashboard     any
	grepTerms     []string
	grepIDs       []string // each request's `ids` (D-347)
	grepLines     []int    // each request's request-URI length
	grepBody      func(term string) string
	statesReads   int
	onStatesRead  func(n int, r *entDeleteRig) // runs under mu before the answer
	removed       []string
	removeIgnored bool // the remove answers success and changes nothing
}

func ghostState(entityID string) map[string]any {
	return map[string]any{"entity_id": entityID, "state": "unavailable",
		"attributes": map[string]any{"restored": true, "friendly_name": entityID, "supported_features": 0}}
}

func liveState(entityID, state string) map[string]any {
	return map[string]any{"entity_id": entityID, "state": state, "attributes": map[string]any{"friendly_name": entityID}}
}

func regEntry(entityID, platform, configEntryID string) map[string]any {
	return map[string]any{"entity_id": entityID, "platform": platform, "unique_id": "u-" + entityID,
		"config_entry_id": configEntryID, "disabled_by": nil}
}

func newEntDeleteRig(t *testing.T, withCompanion bool) *entDeleteRig {
	t.Helper()
	r := &entDeleteRig{t: t, dashboard: wsErrorResponse{Code: "config_not_found", Message: "No config found."}}
	r.grepBody = func(term string) string {
		return fmt.Sprintf(`{"term":%q,"regex":true,"hits":[],"total":0,"truncated":false,"sources":[],"searched":`+refSearchedAll+`}`, term)
	}
	ws := map[string]any{
		"config/entity_registry/list": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			return append([]map[string]any(nil), r.registry...)
		}),
		"config/entity_registry/remove": wsAnswer(func(cmd map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			id, _ := cmd["entity_id"].(string)
			r.removed = append(r.removed, id)
			if r.removeIgnored {
				return nil
			}
			r.registry = dropEntity(r.registry, id)
			r.states = dropEntity(r.states, id)
			return nil
		}),
		"lovelace/dashboards/list": []any{},
		"lovelace/config": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.dashboard
		}),
	}
	jsonOut := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	httpHandlers := map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			r.mu.Lock()
			r.statesReads++
			if r.onStatesRead != nil {
				r.onStatesRead(r.statesReads, r)
			}
			out := append([]map[string]any(nil), r.states...)
			r.mu.Unlock()
			jsonOut(w, out)
		},
		"/api/config/config_entries/entry": func(w http.ResponseWriter, _ *http.Request) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.entriesFail {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			jsonOut(w, append([]map[string]any{}, r.entries...))
		},
		"/v1/ref/grep": func(w http.ResponseWriter, req *http.Request) {
			term := req.URL.Query().Get("term")
			r.mu.Lock()
			r.grepTerms = append(r.grepTerms, term)
			r.grepIDs = append(r.grepIDs, req.URL.Query().Get("ids"))
			r.grepLines = append(r.grepLines, len(req.URL.RequestURI()))
			body := r.grepBody(term)
			r.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, body)
		},
	}
	r.ts = startCmdServer(t, ws, httpHandlers)
	if withCompanion {
		pointAtCompanion(t, r.ts)
	}
	old := entDeleteReadback
	entDeleteReadback = 300 * time.Millisecond
	t.Cleanup(func() { entDeleteReadback = old })
	return r
}

func dropEntity(list []map[string]any, id string) []map[string]any {
	out := list[:0:0]
	for _, m := range list {
		if m["entity_id"] != id {
			out = append(out, m)
		}
	}
	return out
}

// ghost adds a restored ghost with a registry entry (no config entry).
func (r *entDeleteRig) ghost(entityID, platform, configEntryID string) *entDeleteRig {
	r.registry = append(r.registry, regEntry(entityID, platform, configEntryID))
	r.states = append(r.states, ghostState(entityID))
	return r
}

func (r *entDeleteRig) live(entityID, platform, configEntryID string) *entDeleteRig {
	r.registry = append(r.registry, regEntry(entityID, platform, configEntryID))
	r.states = append(r.states, liveState(entityID, "on"))
	return r
}

func (r *entDeleteRig) entry(id, domain, state string) *entDeleteRig {
	r.entries = append(r.entries, map[string]any{"entry_id": id, "domain": domain, "title": domain + " hub", "state": state})
	return r
}

func (r *entDeleteRig) run(args ...string) (string, error) {
	r.t.Helper()
	return runPolicyCLI(r.t, r.ts.dir, append([]string{"ent", "delete"}, args...)...)
}

func (r *entDeleteRig) removes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.removed...)
}

func (r *entDeleteRig) assertNothingRemoved(what string) {
	r.t.Helper()
	if got := r.removes(); len(got) > 0 {
		r.t.Errorf("%s: removed %v although the run refused", what, got)
	}
}

// TestEntDeleteVerdictTable — every row of the eligibility table (D-247),
// setup_retry and setup_error included. This is the only tier the integration-
// down rows are proven at: the Docker rig has no integration it can hold in
// retry.
func TestEntDeleteVerdictTable(t *testing.T) {
	world := &entDeleteWorld{
		states:   map[string]entityState{},
		registry: map[string]haapi.EntityRegistryEntry{},
		entries: map[string]configEntry{
			"e_loaded": {EntryID: "e_loaded", Domain: "hue", State: "loaded"},
			"e_retry":  {EntryID: "e_retry", Domain: "hue", State: "setup_retry"},
			"e_error":  {EntryID: "e_error", Domain: "hue", State: "setup_error"},
			"e_notld":  {EntryID: "e_notld", Domain: "hue", State: "not_loaded"},
		},
	}
	ghost := func(id, entry string) {
		world.registry[id] = haapi.EntityRegistryEntry{EntityID: id, Platform: "hue", ConfigEntryID: entry}
		world.states[id] = entityState{EntityID: id, State: "unavailable", Attributes: wireAttributes{"restored": true}}
	}
	ghost("light.no_entry", "")
	ghost("light.entry_gone", "e_vanished")
	ghost("light.entry_loaded", "e_loaded")
	ghost("light.retry", "e_retry")
	ghost("light.error", "e_error")
	ghost("light.not_loaded", "e_notld")
	world.registry["light.live"] = haapi.EntityRegistryEntry{EntityID: "light.live", Platform: "hue", ConfigEntryID: "e_loaded"}
	world.states["light.live"] = entityState{EntityID: "light.live", State: "unavailable", Attributes: wireAttributes{}}
	world.registry["automation.live"] = haapi.EntityRegistryEntry{EntityID: "automation.live", Platform: "automation"}
	world.states["automation.live"] = entityState{EntityID: "automation.live", State: "on", Attributes: wireAttributes{}}
	world.registry["light.disabled"] = haapi.EntityRegistryEntry{EntityID: "light.disabled", Platform: "hue", DisabledBy: "user"}
	world.registry["light.no_state"] = haapi.EntityRegistryEntry{EntityID: "light.no_state", Platform: "hue"}
	world.states["sensor.state_only"] = entityState{EntityID: "sensor.state_only", State: "1", Attributes: wireAttributes{}}

	cases := []struct {
		id   string
		want string // "" = deleted
	}{
		{"light.no_entry", ""},
		{"light.entry_gone", ""},
		{"light.entry_loaded", ""},
		{"light.retry", "is setup_retry"},
		{"light.error", "is setup_error"},
		{"light.not_loaded", "is not_loaded"},
		{"light.live", `live (state "unavailable")`},
		{"automation.live", "hactl auto delete automation.live"},
		{"light.disabled", "disabled (by user)"},
		{"light.no_state", "has no state"},
		{"sensor.state_only", "not in the entity registry"},
		{"light.nothing", "no such entity"},
	}
	for _, tc := range cases {
		got := entDeleteVerdict(tc.id, world)
		switch {
		case tc.want == "" && got != "":
			t.Errorf("%s: kept (%s), want deleted", tc.id, got)
		case tc.want != "" && !strings.Contains(got, tc.want):
			t.Errorf("%s: verdict %q, want it to contain %q", tc.id, got, tc.want)
		}
	}
	if got := entDeleteVerdict("light.retry", world); !strings.Contains(got, "down, not gone") ||
		!strings.Contains(got, "hactl config delete e_retry") {
		t.Errorf("the setup_retry refusal does not say why and what to do: %q", got)
	}

	world.entriesErr = errors.New("fetching config entries: 500")
	if got := entDeleteVerdict("light.entry_loaded", world); !strings.Contains(got, "could not be read") {
		t.Errorf("a ghost naming an entry, with the entries unread: %q, want a refusal (H-7)", got)
	}
	if got := entDeleteVerdict("light.no_entry", world); got != "" {
		t.Errorf("a ghost naming no entry does not need the entries: %q", got)
	}
}

// TestEntDeleteRemovesARestoredGhost — the preview names the ghost and what
// the search covered and writes nothing; the confirmed run removes exactly
// that registry entry and reports it.
func TestEntDeleteRemovesARestoredGhost(t *testing.T) {
	r := newEntDeleteRig(t, true).ghost("automation.old_x", "automation", "")
	out, err := r.run("automation.old_x")
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	for _, want := range []string{"dry-run: would delete entity", "automation.old_x:", "delete", "deleting:",
		"none found in " + refSearchedWords + " and 1 of 1 dashboard(s)", "not_searched:", "undo:", "tombstone"} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	r.assertNothingRemoved("preview")

	out, err = r.run("automation.old_x", "--confirm")
	if err != nil {
		t.Fatalf("confirm: %v\n%s", err, out)
	}
	if got := r.removes(); len(got) != 1 || got[0] != "automation.old_x" {
		t.Errorf("removes = %v, want [automation.old_x]", got)
	}
	if !strings.Contains(out, "deleted registry entry automation.old_x") || strings.Contains(out, "warning:") {
		t.Errorf("result:\n%s", out)
	}
}

// TestEntDeleteJSONPlanAndResult — --json is one object on both branches.
func TestEntDeleteJSONPlanAndResult(t *testing.T) {
	r := newEntDeleteRig(t, true).ghost("sensor.gone", "template", "")
	out, err := r.run("sensor.gone", "--json")
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	plan := decodeObject(t, out)
	details, _ := plan["details"].(map[string]any)
	if plan["dry_run"] != true || details["sensor.gone"] != "delete" || details["deleting"] != float64(1) {
		t.Errorf("plan = %v", plan)
	}
	out, err = r.run("sensor.gone", "--json", "--confirm")
	if err != nil {
		t.Fatalf("confirm: %v\n%s", err, out)
	}
	res := decodeObject(t, out)
	details, _ = res["details"].(map[string]any)
	deleted, _ := details["deleted"].([]any)
	if res["ok"] != true || res["dry_run"] != false || len(deleted) != 1 || deleted[0] != "sensor.gone" {
		t.Errorf("result = %v", res)
	}
}

// TestEntDeleteRefusesALiveEntity — no flag deletes a live entity; the
// refusal names the owner's delete, and nothing is removed.
func TestEntDeleteRefusesALiveEntity(t *testing.T) {
	r := newEntDeleteRig(t, true).live("script.morning", "script", "").live("light.desk", "hue", "e1").entry("e1", "hue", "loaded")
	for _, tc := range []struct{ id, want string }{
		{"script.morning", "hactl script delete script.morning"},
		{"light.desk", "hactl config delete e1"},
	} {
		for _, extra := range [][]string{nil, {"--confirm"}, {"--confirm", "--force-refs", "--allow-partial"}} {
			out, err := r.run(append([]string{tc.id}, extra...)...)
			if err == nil || !strings.Contains(err.Error(), "live") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s %v: err = %v, want a live refusal naming %q\n%s", tc.id, extra, err, tc.want, out)
			}
		}
	}
	r.assertNothingRemoved("live")
}

// TestEntDeleteRefusesAGhostWhoseIntegrationIsDown — D-247 through the CLI:
// a restored entity of a config entry in setup_retry is kept; in bulk it is
// listed as kept and the other ghost still goes.
func TestEntDeleteRefusesAGhostWhoseIntegrationIsDown(t *testing.T) {
	r := newEntDeleteRig(t, true).
		ghost("light.porch", "hue", "e_retry").entry("e_retry", "hue", "setup_retry").
		ghost("light.old", "hue", "")
	out, err := r.run("light.porch", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "down, not gone") {
		t.Errorf("named: err = %v\n%s", err, out)
	}
	r.assertNothingRemoved("named setup_retry")

	out, err = r.run("--restored", "--domain", "light", "--confirm")
	if err != nil {
		t.Fatalf("bulk: %v\n%s", err, out)
	}
	if got := r.removes(); len(got) != 1 || got[0] != "light.old" {
		t.Errorf("bulk removes = %v, want only light.old", got)
	}
	if !strings.Contains(out, "kept light.porch: its integration is down") {
		t.Errorf("bulk result does not list the kept ghost:\n%s", out)
	}
}

// TestEntDeleteRefusesWhenConfigEntriesCannotBeRead — no answer is not "no
// such entry" (H-7).
func TestEntDeleteRefusesWhenConfigEntriesCannotBeRead(t *testing.T) {
	r := newEntDeleteRig(t, true).ghost("light.porch", "hue", "e1")
	r.entriesFail = true
	out, err := r.run("light.porch", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Errorf("err = %v\n%s", err, out)
	}
	r.assertNothingRemoved("entries unread")
}

// TestEntDeleteDryRunRefusesUnresolvable — confirm.manifest [target]: an id
// with no entity, a state-only entity and a disabled entry end the preview
// before any plan is printed.
func TestEntDeleteDryRunRefusesUnresolvable(t *testing.T) {
	r := newEntDeleteRig(t, true)
	r.states = append(r.states, liveState("sensor.state_only", "3"))
	r.registry = append(r.registry, map[string]any{"entity_id": "light.off", "platform": "hue", "disabled_by": "user"})
	for _, tc := range []struct{ id, want string }{
		{"sensor.nope", "no such entity"},
		{"sensor.state_only", "not in the entity registry"},
		{"light.off", "disabled"},
	} {
		out, err := r.run(tc.id)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.id, err, tc.want)
		}
		if strings.Contains(out, "dry-run:") {
			t.Errorf("%s: a refusal printed a plan first:\n%s", tc.id, out)
		}
	}
}

// TestEntDeleteSelectionRefusesWhatItCannotSelect — confirm.manifest [value]:
// every selection the run cannot honour is refused before anything is planned.
func TestEntDeleteSelectionRefusesWhatItCannotSelect(t *testing.T) {
	r := newEntDeleteRig(t, true).ghost("automation.a", "automation", "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "name the entities"},
		{[]string{"--restored"}, "--restored alone"},
		{[]string{"--domain", "automation"}, "add --restored"},
		{[]string{"--pattern", "automation.*"}, "add --restored"},
		{[]string{"automation.a", "--restored", "--domain", "automation"}, "not both"},
		{[]string{"automation.a", "--max", "-1"}, "--max -1"},
		{[]string{"--restored", "--domain", "light"}, "no restored ghost matches --restored --domain light"},
	} {
		out, err := r.run(tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err = %v, want %q\n%s", tc.args, err, tc.want, out)
		}
		if strings.Contains(out, "dry-run:") {
			t.Errorf("%v: printed a plan:\n%s", tc.args, out)
		}
	}
}

// TestEntDeleteBulkNeedsANarrowing — --restored with --domain, --pattern or
// --max selects ghosts only, never a live entity of the same domain.
func TestEntDeleteBulkNeedsANarrowing(t *testing.T) {
	r := newEntDeleteRig(t, true).
		ghost("automation.old_a", "automation", "").
		ghost("automation.old_b", "automation", "").
		ghost("sensor.old_c", "template", "").
		live("automation.kept", "automation", "")
	out, err := r.run("--restored", "--domain", "automation")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "automation.old_a:") || !strings.Contains(out, "automation.old_b:") ||
		strings.Contains(out, "sensor.old_c") || strings.Contains(out, "automation.kept") {
		t.Errorf("--domain selection:\n%s", out)
	}
	out, err = r.run("--restored", "--pattern", "*old_c")
	if err != nil || !strings.Contains(out, "sensor.old_c:") || strings.Contains(out, "automation.old_a") {
		t.Errorf("--pattern selection: %v\n%s", err, out)
	}
	out, err = r.run("--restored", "--max", "3")
	if err != nil || !strings.Contains(out, "deleting:") || strings.Contains(out, "automation.kept") {
		t.Errorf("--max selection: %v\n%s", err, out)
	}
}

// TestEntDeleteMaxRefusesInsteadOfCutting — a run that would delete more than
// --max is refused whole; nothing is cut and nothing removed.
func TestEntDeleteMaxRefusesInsteadOfCutting(t *testing.T) {
	r := newEntDeleteRig(t, true).
		ghost("automation.a", "automation", "").
		ghost("automation.b", "automation", "").
		ghost("automation.c", "automation", "")
	out, err := r.run("--restored", "--domain", "automation", "--max", "2", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "would delete 3 entities, more than --max 2") {
		t.Errorf("err = %v\n%s", err, out)
	}
	r.assertNothingRemoved("--max")
	if _, err := r.run("--restored", "--domain", "automation", "--max", "3", "--confirm"); err != nil {
		t.Errorf("--max equal to the count: %v", err)
	}
	if got := r.removes(); len(got) != 3 {
		t.Errorf("removes = %v, want all three", got)
	}
}

// TestEntDeleteNamedIsAllOrNothing — one named entity that is refused refuses
// the run; the ghost named beside it stays.
func TestEntDeleteNamedIsAllOrNothing(t *testing.T) {
	r := newEntDeleteRig(t, true).ghost("sensor.ghost", "template", "").live("sensor.live", "template", "")
	out, err := r.run("sensor.ghost", "sensor.live", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "nothing was deleted") || !strings.Contains(err.Error(), "sensor.live") {
		t.Errorf("err = %v\n%s", err, out)
	}
	r.assertNothingRemoved("all or nothing")
}

// TestEntDeleteReferenceBlocksUnlessForced — a config-file hit and a dashboard
// hit each block the delete and name where; --force-refs deletes anyway.
func TestEntDeleteReferenceBlocksUnlessForced(t *testing.T) {
	r := newEntDeleteRig(t, true).ghost("sensor.dash_ref", "template", "").ghost("sensor.cfg_ref", "template", "")
	r.dashboard = dashboardConfigWith("sensor.dash_ref")
	r.grepBody = func(term string) string {
		return fmt.Sprintf(`{"term":%q,"regex":true,"total":1,"truncated":false,"sources":[],"searched":`+refSearchedAll+`,"hits":[
			{"location":"automations.yaml","path":"[3].triggers[0].entity_id","key":"entity_id","kind":"value","matched_value":"sensor.cfg_ref"}]}`, term)
	}
	for _, tc := range []struct{ id, where string }{
		{"sensor.dash_ref", "dashboard (default): views[0].cards[0].entity"},
		{"sensor.cfg_ref", "automations.yaml: [3].triggers[0].entity_id"},
	} {
		out, err := r.run(tc.id, "--confirm")
		if err == nil || !strings.Contains(err.Error(), "still referenced") || !strings.Contains(err.Error(), tc.where) ||
			!strings.Contains(err.Error(), "--force-refs") {
			t.Errorf("%s: err = %v, want a block naming %q\n%s", tc.id, err, tc.where, out)
		}
	}
	r.assertNothingRemoved("referenced")

	out, err := r.run("--restored", "--domain", "sensor")
	if err != nil || strings.Count(out, "keep: still referenced") != 2 {
		t.Errorf("bulk preview keeps both referenced ghosts: %v\n%s", err, out)
	}

	out, err = r.run("sensor.dash_ref", "--force-refs", "--confirm")
	if err != nil {
		t.Fatalf("--force-refs: %v\n%s", err, out)
	}
	if got := r.removes(); len(got) != 1 || got[0] != "sensor.dash_ref" {
		t.Errorf("removes = %v", got)
	}
}

// TestEntDeleteRefusesAPartialSearch — partialscope row: no companion, a file
// the companion skipped, a truncated answer, and an unreadable dashboard each
// refuse the run; --allow-partial proceeds over what was read.
func TestEntDeleteRefusesAPartialSearch(t *testing.T) {
	t.Run("no companion", func(t *testing.T) {
		r := newEntDeleteRig(t, false).ghost("sensor.g", "template", "")
		out, err := r.run("sensor.g", "--confirm")
		if err == nil || !strings.Contains(err.Error(), "config files could not be read") ||
			!strings.Contains(err.Error(), "--allow-partial") || !strings.Contains(err.Error(), "nothing was deleted") {
			t.Errorf("err = %v\n%s", err, out)
		}
		r.assertNothingRemoved("no companion")
		out, err = r.run("sensor.g", "--allow-partial")
		if err != nil || !strings.Contains(out, "only the energy configuration (none set up) and 1 of 1 dashboard(s) (config files unread") {
			t.Errorf("--allow-partial preview: %v\n%s", err, out)
		}
		if out, err = r.run("sensor.g", "--allow-partial", "--confirm"); err != nil {
			t.Errorf("--allow-partial confirm: %v\n%s", err, out)
		}
		if got := r.removes(); len(got) != 1 {
			t.Errorf("removes = %v", got)
		}
	})
	for name, body := range map[string]string{
		"skipped file": `{"term":"x","hits":[],"total":0,"truncated":false,"sources":[],"skipped":[{"location":"packages/heat.yaml","reason":"unreadable"}]}`,
		"truncated":    `{"term":"x","hits":[],"total":900,"truncated":true,"sources":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newEntDeleteRig(t, true).ghost("sensor.g", "template", "")
			r.grepBody = func(string) string { return body }
			out, err := r.run("sensor.g", "--confirm")
			if err == nil || !strings.Contains(err.Error(), "--allow-partial") {
				t.Errorf("err = %v\n%s", err, out)
			}
			r.assertNothingRemoved(name)
		})
	}
	t.Run("dashboard unreadable", func(t *testing.T) {
		r := newEntDeleteRig(t, true).ghost("sensor.g", "template", "")
		r.dashboard = wsErrorResponse{Code: "unknown_error", Message: "boom"}
		out, err := r.run("sensor.g", "--confirm")
		if err == nil || !strings.Contains(err.Error(), "1 of 1 dashboard(s)") {
			t.Errorf("err = %v\n%s", err, out)
		}
		r.assertNothingRemoved("dashboard unreadable")
	})
}

// TestEntDeleteNamesASkippedFileOnceAcrossChunks — #247, D-342: a search over
// many ids asks the companion once per chunk, and every answer names the same
// skipped file. The refusal counts it once and names it once, and the
// references line says the config files were searched except that file —
// not "only the energy configuration … (config files unread …)".
func TestEntDeleteNamesASkippedFileOnceAcrossChunks(t *testing.T) {
	r := newEntDeleteRig(t, true)
	for i := range 300 {
		r.ghost(fmt.Sprintf("sensor.ghost_number_%04d", i), "template", "")
	}
	r.grepBody = func(term string) string {
		return fmt.Sprintf(`{"term":%q,"regex":true,"hits":[],"total":0,"truncated":false,"sources":[],"searched":`+
			refSearchedAll+`,"skipped":[{"location":"esphome/bad.yaml","reason":"unparseable"}]}`, term)
	}

	out, err := r.run("--restored", "--domain", "sensor")
	if n := len(r.grepTerms); n < 2 {
		t.Fatalf("the fixture must take several requests, took %d", n)
	}
	if err == nil {
		t.Fatalf("a skipped file did not refuse the search:\n%s", out)
	}
	if !strings.Contains(err.Error(), "1 config file(s) could not be read") ||
		strings.Count(err.Error(), "esphome/bad.yaml") != 1 {
		t.Errorf("the refusal does not count and name the file once: %v", err)
	}

	out, err = r.run("--restored", "--domain", "sensor", "--allow-partial", "--json")
	if err != nil {
		t.Fatalf("--allow-partial preview: %v\n%s", err, out)
	}
	d, _ := decodeObject(t, out)["details"].(map[string]any)
	want := "none found in the config files except esphome/bad.yaml (unparseable), esphome/, the helpers' options, " +
		"the energy configuration (none set up) and 1 of 1 dashboard(s)"
	if ref, _ := d["references"].(string); ref != want {
		t.Errorf("references = %q\nwant         %q", ref, want)
	}
}

// TestEntDeleteChunksTheSearch — many ghosts are searched with a few
// alternations, none longer than the chunk, and every id is in one of them.
func TestEntDeleteChunksTheSearch(t *testing.T) {
	ids := make([]string, 0, 400)
	for i := range 400 {
		ids = append(ids, fmt.Sprintf("sensor.ghost_number_%04d", i))
	}
	chunks := entDeleteGrepChunks(ids)
	terms := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		terms = append(terms, entDeleteGrepTerm(chunk))
	}
	if len(terms) < 2 || len(terms) > 10 {
		t.Fatalf("%d terms for 400 ids", len(terms))
	}
	seen := 0
	for _, term := range terms {
		if len(term) > entDeleteGrepChunk+len(`\b(?:)\b`) {
			t.Errorf("term of %d characters", len(term))
		}
		seen += strings.Count(term, "sensor\\.ghost_number_")
	}
	if seen != len(ids) {
		t.Errorf("terms carry %d ids, want %d", seen, len(ids))
	}

	r := newEntDeleteRig(t, true)
	for _, id := range ids[:150] {
		r.ghost(id, "template", "")
	}
	if out, err := r.run("--restored", "--domain", "sensor"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if n := len(r.grepTerms); n < 2 || n > 4 {
		t.Errorf("150 ghosts took %d companion searches", n)
	}
}

// TestEntDeleteRechecksBeforeItDeletes — the confirmed run reads the instance
// again right before the removes: a ghost that came back to life in between
// is not deleted (named: the run refuses; bulk: it is kept).
func TestEntDeleteRechecksBeforeItDeletes(t *testing.T) {
	revive := func(n int, r *entDeleteRig) {
		if n == 2 {
			for i, st := range r.states {
				if st["entity_id"] == "light.flaky" {
					r.states[i] = liveState("light.flaky", "on")
				}
			}
		}
	}
	r := newEntDeleteRig(t, true).ghost("light.flaky", "hue", "")
	r.onStatesRead = revive
	out, err := r.run("light.flaky", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "changed since the check") ||
		!strings.Contains(err.Error(), "read again right before the delete") {
		t.Errorf("named: err = %v\n%s", err, out)
	}
	r.assertNothingRemoved("revived, named")

	r = newEntDeleteRig(t, true).ghost("light.flaky", "hue", "").ghost("light.gone", "hue", "")
	r.onStatesRead = revive
	out, err = r.run("--restored", "--domain", "light", "--confirm")
	if err != nil {
		t.Fatalf("bulk: %v\n%s", err, out)
	}
	if got := r.removes(); len(got) != 1 || got[0] != "light.gone" {
		t.Errorf("removes = %v, want only light.gone", got)
	}
	if !strings.Contains(out, "kept light.flaky: changed since the check") {
		t.Errorf("bulk result:\n%s", out)
	}
}

// TestEntDeleteReportsAnEntryLeftBehind — a remove HA answered but that left
// the entry in place is reported, not claimed as done silently.
func TestEntDeleteReportsAnEntryLeftBehind(t *testing.T) {
	r := newEntDeleteRig(t, true).ghost("sensor.sticky", "template", "")
	r.removeIgnored = true
	out, err := r.run("sensor.sticky", "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "warning: Home Assistant accepted the removes, but after") ||
		!strings.Contains(out, "sensor.sticky is still in the registry") {
		t.Errorf("result does not report the leftover:\n%s", out)
	}
}

// TestEntDeleteRefusedByItsPlan — policy.manifest row: a deny on deleting the
// entity refuses the preview and the confirmed run before any remove.
func TestEntDeleteRefusedByItsPlan(t *testing.T) {
	r := newEntDeleteRig(t, true).ghost("automation.prod_old", "automation", "")
	writePolicyFile(t, r.ts.dir, agentPolicy("    deny:\n      \"entity:automation.prod_*\": [delete]\n"))
	const want = `delete entity:automation.prod_old — deny "entity:automation.prod_*" [delete] (line 6)`
	out, err := r.run("automation.prod_old")
	assertRefused(t, "preview", out, err, want)
	out, err = r.run("automation.prod_old", "--confirm")
	assertRefused(t, "--confirm", out, err, want)
	r.assertNothingRemoved("policy")

	writePolicyFile(t, r.ts.dir, policyAllowEverything)
	out, err = r.run("automation.prod_old")
	if err != nil || !strings.Contains(out, "1 checked, allowed (profile agent)") {
		t.Errorf("allowed preview: %v\n%s", err, out)
	}
}

// TestAutoDeleteRefusesARestoredGhost — D-246: a ghost automation whose config
// is gone resolves as a live entity and the companion 404s; the preview and
// the confirmed run refuse and name ent delete.
func TestAutoDeleteRefusesARestoredGhost(t *testing.T) {
	handlers, _ := withCompanionEntry(t, "id: other\n", "other")
	handlers["/api/states"] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `[{"entity_id":"automation.ghost","state":"unavailable",
			"attributes":{"id":"ghost","friendly_name":"Ghost","restored":true,"supported_features":0}}]`)
	}
	ts := startCmdServer(t, map[string]any{"config/entity_registry/list": []any{}}, handlers)
	pointAtCompanion(t, ts)
	for _, extra := range [][]string{nil, {"--confirm"}} {
		out, err := runPolicyCLI(t, ts.dir, append([]string{"auto", "delete", "automation.ghost"}, extra...)...)
		if err == nil || !strings.Contains(err.Error(), "hactl ent delete automation.ghost") ||
			strings.Contains(out, "would delete automation") {
			t.Errorf("%v: err = %v\n%s", extra, err, out)
		}
	}
	if n := ts.commandCount("config/entity_registry/remove"); n != 0 {
		t.Errorf("a refused delete removed %d registry entries", n)
	}
}

// TestScriptDeleteRefusesARestoredGhost — the same for a script.
func TestScriptDeleteRefusesARestoredGhost(t *testing.T) {
	ts := startCmdServer(t, nil, map[string]http.HandlerFunc{
		"/v1/config/script": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Script not found: ghost", http.StatusNotFound)
		},
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"entity_id":"script.ghost","state":"unavailable","attributes":{"restored":true}},
				{"entity_id":"script.ghost_2","state":"off","attributes":{}}]`)
		},
	})
	pointAtCompanion(t, ts)
	for _, extra := range [][]string{nil, {"--confirm"}} {
		out, err := runPolicyCLI(t, ts.dir, append([]string{"script", "delete", "ghost"}, extra...)...)
		if err == nil || !strings.Contains(err.Error(), "hactl ent delete script.ghost") {
			t.Errorf("%v: err = %v\n%s", extra, err, out)
		}
	}
	// A script that is simply not there is still "not found", naming the
	// reference (D-298).
	out, err := runPolicyCLI(t, ts.dir, "script", "delete", "nope")
	if err == nil || !strings.Contains(err.Error(), `no script matches "nope"`) {
		t.Errorf("unknown script: err = %v\n%s", err, out)
	}
}
