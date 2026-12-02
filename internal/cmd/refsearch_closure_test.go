package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The closure of the reference search (D-288). Every command that asks "does
// anything still name this entity?" is driven here against one rig, once per
// kind of place a reference can sit (refSearchKinds), with the reference in
// that place alone. A kind added to refSearchKinds without a fixture here
// fails TestEveryReferenceReaderCoversEverySource; a reader that does not see
// a kind fails it too, unless the kind is in that reader's gaps with the
// reason it cannot.

const (
	closureGhost = "sensor.ref_target" // a restored ghost on device dev1 of entry ent1
	closureStat  = "sensor.ref_stat"   // an orphaned statistic: no entity, no state
)

// closureRig is one Home Assistant + companion holding a reference to both ids
// in exactly one kind of place.
type closureRig struct {
	*cmdTestServer

	kind string

	mu         sync.Mutex
	entryState string // ent1's state
	entriesErr bool   // the config entry list answers 500
	energyErr  bool   // energy/get_prefs fails
}

// closureFixture is where each kind puts its references, as the delete
// commands name the place (the part of each hit that does not depend on the
// id).
var closureFixture = map[string]struct {
	deleteWords string // in a delete's refusal
	scanWords   string // in ref scan's row
}{
	"config":    {"automations.yaml: [0].triggers[0].entity_id", "automations.yaml"},
	"esphome":   {"esphome/garage.yaml: sensor[0].entity_id", "esphome/garage.yaml"},
	"entries":   {`config_entry:01JX (min_max "Avg"): options.entity_ids[0]`, `config_entry:01JX (min_max "Avg")`},
	"energy":    {"energy: device_consumption[", "device_consumption["},
	"dashboard": {"dashboard (default): views[0].cards[", "views[0].cards["},
}

func newClosureRig(t *testing.T, kind string) *closureRig {
	t.Helper()
	r := &closureRig{kind: kind, entryState: "loaded"}
	ids := []string{closureGhost, closureStat}

	companionHit := func(id string) map[string]any {
		h := map[string]any{"matched_value": id, "key": "entity_id", "kind": "value"}
		switch kind {
		case "config":
			h["location"], h["path"], h["source"] = "automations.yaml", "[0].triggers[0].entity_id", "config"
		case "esphome":
			h["location"], h["path"], h["source"] = "esphome/garage.yaml", "sensor[0].entity_id", "esphome"
		case "entries":
			h["location"], h["path"], h["source"] = "config_entry:01JX", "options.entity_ids[0]", "entries"
			h["entry_id"], h["domain"], h["title"] = "01JX", "min_max", "Avg"
		default:
			return nil
		}
		return h
	}
	var searched any
	_ = json.Unmarshal([]byte(refSearchedAll), &searched)
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}

	energy := any(wsErrorResponse{Code: "not_found", Message: "No prefs"})
	if kind == "energy" {
		energy = map[string]any{
			"energy_sources": []any{},
			"device_consumption": []any{
				map[string]any{"stat_consumption": closureGhost}, map[string]any{"stat_consumption": closureStat},
			},
		}
	}
	dashboard := any(wsErrorResponse{Code: "config_not_found", Message: "No config found."})
	if kind == "dashboard" {
		dashboard = map[string]any{"views": []any{map[string]any{"cards": []any{
			map[string]any{"entity": closureGhost}, map[string]any{"entity": closureStat},
		}}}}
	}
	// A °C mean: an energy statistic would be kept before its references are
	// searched (D-346).
	statMeta := map[string]any{"statistic_id": closureStat, "source": "recorder", "name": nil,
		"display_unit_of_measurement": "°C", "statistics_unit_of_measurement": "°C", "unit_class": "temperature",
		"has_mean": true, "has_sum": false}

	ws := map[string]any{
		"config/entity_registry/list": []any{map[string]any{
			"entity_id": closureGhost, "device_id": "dev1", "config_entry_id": "ent1", "config_subentry_id": nil,
			"platform": "kitchen_sink", "unique_id": "u1", "labels": []string{}, "disabled_by": nil,
		}},
		"config/device_registry/list": []any{ddDevice("dev1", "Meter", "ent1")},
		"config/area_registry/list":   []any{},
		"config/label_registry/list":  []any{},
		"config/floor_registry/list":  []any{},
		"lovelace/dashboards/list":    []any{},
		"lovelace/config":             dashboard,
		"energy/get_prefs": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.energyErr {
				return wsErrorResponse{Code: "home_assistant_error", Message: "not ready"}
			}
			return energy
		}),
		"recorder/list_statistic_ids": []any{statMeta},
		"recorder/get_statistics_metadata": wsAnswer(func(map[string]any) any {
			return []any{statMeta}
		}),
		"recorder/validate_statistics": map[string]any{closureStat: []any{
			map[string]any{"type": statsNoState, "data": map[string]any{"statistic_id": closureStat}},
		}},
		"trace/list":      []any{},
		"system_log/list": []any{},
		"search/related":  map[string]any{},
	}
	httpH := map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, []any{map[string]any{"entity_id": closureGhost, "state": "unavailable",
				"attributes": map[string]any{"restored": true}}})
		},
		"/api/config/config_entries/entry": func(w http.ResponseWriter, _ *http.Request) {
			r.mu.Lock()
			state, fail := r.entryState, r.entriesErr
			r.mu.Unlock()
			if fail {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			writeJSON(w, []any{map[string]any{"entry_id": "ent1", "domain": "kitchen_sink", "title": "Meter hub",
				"state": state, "source": "user", "supports_remove_device": true}})
		},
		"/api/history/period/": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, []any{}) },
		"/api/error_log":       func(http.ResponseWriter, *http.Request) {},
		"/v1/ref/grep": func(w http.ResponseWriter, req *http.Request) {
			term := req.URL.Query().Get("term")
			hits := []any{}
			for _, id := range ids {
				if h := companionHit(id); h != nil && strings.Contains(term, regexp.QuoteMeta(id)) {
					hits = append(hits, h)
				}
			}
			writeJSON(w, map[string]any{"term": term, "regex": true, "hits": hits, "total": len(hits),
				"truncated": false, "sources": []any{}, "searched": searched})
		},
		"/v1/ref/scan": func(w http.ResponseWriter, req *http.Request) {
			target := req.URL.Query().Get("target")
			hits := []any{}
			if h := companionHit(target); h != nil && slices.Contains(ids, target) {
				hits = append(hits, h)
			}
			writeJSON(w, map[string]any{"target": target, "hits": hits, "searched": searched})
		},
		"/v1/ref/entities": func(w http.ResponseWriter, req *http.Request) {
			// The companion's answer since v2026.11.4 (#169): a row from the
			// source the reference sits in, and `searched`, when the request
			// names `sources`; without it, the include graph alone.
			asked := req.URL.Query().Has("sources")
			ents := []any{}
			if h := companionHit(closureStat); h != nil && (asked || kind == "config") {
				h["key"] = map[string]string{"config": "entity_id", "esphome": "entity_id", "entries": "entity_ids"}[kind]
				delete(h, "kind")
				if !asked {
					delete(h, "source")
				}
				ents = append(ents, h)
			}
			body := map[string]any{"entities": ents}
			if asked {
				body["searched"] = searched
			}
			writeJSON(w, body)
		},
	}
	r.cmdTestServer = startCmdServer(t, ws, httpH)
	pointAtCompanion(t, r.cmdTestServer)
	return r
}

// closureReader is one command that reads references, and what it must show
// for a kind.
type closureReader struct {
	name string
	args []string
	// gaps are the kinds this reader cannot see, each with why.
	gaps map[string]string
	// check asserts the reader saw the reference of kind; out and err are its
	// output and error.
	check func(t *testing.T, kind, out string, err error)
}

// refusesNaming is a delete's check: refused, the place named, nothing done.
func refusesNaming(id string) func(t *testing.T, kind, out string, err error) {
	return func(t *testing.T, kind, out string, err error) {
		t.Helper()
		words := closureFixture[kind].deleteWords
		if err == nil || !strings.Contains(err.Error(), words) || !strings.Contains(err.Error(), id) {
			t.Errorf("err = %v, want a refusal naming %s at %q\n%s", err, id, words, out)
		}
	}
}

var closureReaders = []closureReader{
	{name: "ent delete", args: []string{"ent", "delete", closureGhost}, check: refusesNaming(closureGhost)},
	{name: "device delete", args: []string{"device", "delete", "dev1", "--ignore-idle"}, check: refusesNaming(closureGhost)},
	{name: "config delete", args: []string{"config", "delete", "ent1"}, check: refusesNaming(closureGhost)},
	{name: "stats clear", args: []string{"stats", "clear", closureStat}, check: refusesNaming(closureStat)},
	{name: "ref scan", args: []string{"ref", "scan", closureGhost}, check: func(t *testing.T, kind, out string, err error) {
		t.Helper()
		source := kind
		if err != nil || !strings.Contains(out, source) || !strings.Contains(out, closureFixture[kind].scanWords) {
			t.Errorf("err = %v, want a %s row at %q:\n%s", err, source, closureFixture[kind].scanWords, out)
		}
	}},
	{
		name: "ref validate", args: []string{"ref", "validate"},
		check: func(t *testing.T, kind, out string, err error) {
			t.Helper()
			source := kind
			found := false
			for line := range strings.SplitSeq(out, "\n") {
				if strings.Contains(line, closureStat) && strings.Contains(line, source) && strings.Contains(line, "dangling") {
					found = true
				}
			}
			if err != nil || !found {
				t.Errorf("err = %v, want a dangling %s row for %s:\n%s", err, source, closureStat, out)
			}
		},
	},
	// ent rename (D-263 (e), D-340): a reference it writes is counted in the
	// preview; one it finds and does not write refuses the preview, named.
	{
		name: "ent rename", args: []string{"ent", "rename", closureGhost, closureGhost + "_renamed"},
		check: func(t *testing.T, kind, out string, err error) {
			t.Helper()
			unwritable := map[string]string{
				"esphome": "esphome/garage.yaml at sensor[0].entity_id: esphome (reflash needed)",
				"entries": `config_entry:01JX (min_max "Avg") at options.entity_ids[0]: config entry 01JX (use the options flow)`,
				"energy":  "energy: device_consumption[0].stat_consumption (change it in the Energy dashboard)",
			}
			if words, ok := unwritable[kind]; ok {
				if err == nil || !strings.Contains(err.Error(), words) {
					t.Errorf("err = %v, want a refusal naming %q\n%s", err, words, out)
				}
				return
			}
			if err != nil || !strings.Contains(strings.Join(strings.Fields(out), " "), "references: 1") {
				t.Errorf("err = %v, want a preview counting the %s reference:\n%s", err, kind, out)
			}
		},
	},
}

// TestEveryReferenceReaderCoversEverySource — D-288: every reader sees every
// kind of reference (refSearchKinds), or names the kind as a gap with why.
func TestEveryReferenceReaderCoversEverySource(t *testing.T) {
	for _, kind := range refSearchKinds {
		if _, ok := closureFixture[kind]; !ok {
			t.Errorf("refSearchKinds has %q, and this test has no fixture for it: add one, so every reader is "+
				"proven against it", kind)
		}
	}
	for kind := range closureFixture {
		if !slices.Contains(refSearchKinds, kind) {
			t.Errorf("fixture %q is not in refSearchKinds", kind)
		}
	}
	for _, reader := range closureReaders {
		for _, kind := range refSearchKinds {
			t.Run(fmt.Sprintf("%s/%s", reader.name, kind), func(t *testing.T) {
				if why, gap := reader.gaps[kind]; gap {
					t.Skipf("known gap: %s", why)
				}
				rig := newClosureRig(t, kind)
				out, err := runPolicyCLI(t, rig.dir, reader.args...)
				reader.check(t, kind, out, err)
			})
		}
	}
}

// TestEveryDeleteRefusesOnEveryKindUnlessForced — --force-refs lets each
// delete's dry run through, whatever kind the reference is.
func TestEveryDeleteRefusesOnEveryKindUnlessForced(t *testing.T) {
	for _, reader := range closureReaders[:4] {
		for _, kind := range refSearchKinds {
			t.Run(reader.name+"/"+kind, func(t *testing.T) {
				rig := newClosureRig(t, kind)
				out, err := runPolicyCLI(t, rig.dir, append(slices.Clone(reader.args), "--force-refs")...)
				if err != nil || !strings.Contains(out, "dry-run") {
					t.Errorf("--force-refs: err = %v\n%s", err, out)
				}
			})
		}
	}
}

// TestRefValidateReportsGhosts — D-287: a reference to a restored ghost (the
// rule `ent delete` deletes by) is a row with status ghost beside the
// dangling ones; the summary counts both and says how many are ghosts;
// --exit-code fails on it; --ghosts=false counts it as live. A ghost whose
// integration is only down is not one, and an entry list that cannot be read
// is a partial sweep.
func TestRefValidateReportsGhosts(t *testing.T) {
	rig := newClosureRig(t, "dashboard")
	out, err := runPolicyCLI(t, rig.dir, "ref", "validate", "--json")
	if err != nil {
		t.Fatalf("--json: %v\n%s", err, out)
	}
	var rows []map[string]any
	if jsonErr := json.Unmarshal([]byte(out), &rows); jsonErr != nil {
		t.Fatalf("not an array: %v\n%s", jsonErr, out)
	}
	status := map[string]any{}
	for _, r := range rows {
		status[fmt.Sprint(r["entity"])] = r["status"]
	}
	if status[closureGhost] != "ghost" || status[closureStat] != "dangling" || len(rows) != 2 {
		t.Errorf("rows = %v, want %s ghost and %s dangling", rows, closureGhost, closureStat)
	}

	out, err = runPolicyCLI(t, rig.dir, "ref", "validate", "--exit-code")
	if err == nil || !strings.Contains(out, "2 dangling reference(s) to 2 entity(ies)") ||
		!strings.Contains(out, "of which 1 to 1 restored ghost(s)") {
		t.Errorf("--exit-code: err = %v\n%s", err, out)
	}

	out, err = runPolicyCLI(t, rig.dir, "ref", "validate", "--ghosts=false", "--json")
	if err != nil || strings.Contains(out, closureGhost) || !strings.Contains(out, closureStat) {
		t.Errorf("--ghosts=false: %v\n%s", err, out)
	}

	rig.mu.Lock()
	rig.entryState = "setup_retry"
	rig.mu.Unlock()
	out, err = runPolicyCLI(t, rig.dir, "ref", "validate", "--json")
	if err != nil || strings.Contains(out, closureGhost) {
		t.Errorf("a ghost of an integration that is down: %v\n%s", err, out)
	}

	rig.mu.Lock()
	rig.entriesErr = true
	rig.mu.Unlock()
	if out, err = runPolicyCLI(t, rig.dir, "ref", "validate", "--exit-code"); err == nil ||
		!strings.Contains(err.Error(), "config entries") || !strings.Contains(err.Error(), "--allow-partial") {
		t.Errorf("unreadable entries under --exit-code: err = %v\n%s", err, out)
	}
	if out, err = runPolicyCLI(t, rig.dir, "ref", "validate"); !strings.Contains(out, "partial sweep: the config entries could not be listed") {
		t.Errorf("unreadable entries in text: err = %v\n%s", err, out)
	}
	if out, err = runPolicyCLI(t, rig.dir, "ref", "validate", "--ghosts=false", "--json"); err != nil {
		t.Errorf("--ghosts=false does not read the entries: %v\n%s", err, out)
	}
}

// TestRefValidateEnergyUnreadIsPartial — an energy configuration that could not
// be read refuses a machine answer, as an unread dashboard does (D-285).
func TestRefValidateEnergyUnreadIsPartial(t *testing.T) {
	rig := newClosureRig(t, "config")
	rig.mu.Lock()
	rig.energyErr = true
	rig.mu.Unlock()
	out, err := runPolicyCLI(t, rig.dir, "ref", "validate", "--exit-code")
	if err == nil || !strings.Contains(err.Error(), "energy configuration") {
		t.Errorf("err = %v\n%s", err, out)
	}
	if out, err = runPolicyCLI(t, rig.dir, "ref", "scan", closureGhost, "--json"); err == nil {
		t.Errorf("ref scan --json over an unread energy configuration: %s", out)
	}
	if out, _ = runPolicyCLI(t, rig.dir, "ref", "scan", closureGhost); !strings.Contains(out, "energy unread") {
		t.Errorf("ref scan header lacks the energy state:\n%s", out)
	}
}
