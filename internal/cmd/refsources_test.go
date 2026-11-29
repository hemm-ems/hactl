package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hemm-ems/hactl/internal/companion"
)

// D-263: grep, ref scan, ref replace and ent rename search the ESPHome node
// files and config-entry options too, say what they searched, and a rename
// refuses what it finds and does not write.

// refSourcesSearched is a `searched` the companion sends when asked for every
// source; scope is "helpers" for grep and "all" for scan and replace.
func refSourcesSearched(scope string) string {
	return `[{"source":"config","files":142,"present":true},{"source":"esphome","files":23,"present":true},` +
		`{"source":"entries","entries":61,"present":true,"scope":"` + scope + `"}]`
}

// TestGrepNamesWhatTheCompanionSearched: a companion that reports `searched`
// gets its sources named with counts — in the header, the per-source totals,
// and the miss — and an entries hit reads with its helper in text and carries
// it under --json.
func TestGrepNamesWhatTheCompanionSearched(t *testing.T) {
	hit := `{"term":"balkony","regex":false,"case_sensitive":false,"total":3,"truncated":false,
		"hits":[
		 {"location":"automations.yaml","path":"[0].trigger[0].entity_id","key":"entity_id","kind":"value","matched_value":"sensor.balkony_p","source":"config"},
		 {"location":"esphome/balkon.yaml","path":"sensor[0].entity_id","key":"entity_id","kind":"value","matched_value":"sensor.balkony_p","source":"esphome"},
		 {"location":"config_entry:01E","path":"options.entity_ids[0]","key":"entity_ids","kind":"value","matched_value":"sensor.balkony_p",
		  "source":"entries","entry_id":"01E","domain":"min_max","title":"Balkon avg"}],
		"sources":[{"source":"config","location":"automations.yaml","key_hits":0,"value_hits":1},
		           {"source":"esphome","location":"esphome/balkon.yaml","key_hits":0,"value_hits":1},
		           {"source":"entries","location":"config_entry:01E","key_hits":0,"value_hits":1}],
		"searched":` + refSourcesSearched("helpers") + `}`
	cc := startGrepCompanion(t, 0, hit)
	grepFixture(t, cc, []any{}, map[string]any{"views": []any{}})

	var buf bytes.Buffer
	if err := runGrep(context.Background(), &buf, "balkony"); err != nil {
		t.Fatalf("grep: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"config files 1, esphome 1, entries 1, dashboards 0",
		"searched: config 142 files · esphome 23 files · entries 61 helper entries · dashboards 1",
		`config_entry:01E (min_max "Balkon avg")`,
		"esphome/balkon.yaml",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("grep output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, olderCompanionNote) {
		t.Errorf("a companion that reports its sources is called an older version:\n%s", out)
	}

	withRefFlag(t, &flagJSON)
	buf.Reset()
	if err := runGrep(context.Background(), &buf, "balkony"); err != nil {
		t.Fatalf("grep --json: %v", err)
	}
	ans := decodeGrepAnswer(t, buf.String())
	if len(ans.Searched) != 4 || ans.Searched[3].Source != "dashboard" || *ans.Searched[3].Dashboards != 1 ||
		*ans.Searched[2].Entries != 61 || ans.Searched[2].Scope != companion.SearchedScopeHelpers {
		t.Errorf("searched = %+v", ans.Searched)
	}
	var entry *grepRow
	for i := range ans.Hits {
		if ans.Hits[i].Source == companion.RefSourceEntries {
			entry = &ans.Hits[i]
		}
	}
	if entry == nil || entry.Location != "config_entry:01E" || entry.EntryID != "01E" || entry.Domain != "min_max" ||
		entry.Title != "Balkon avg" {
		t.Errorf("entries hit = %+v, want its bare location and its helper", entry)
	}
	if ans.Sources[1].Source != companion.RefSourceESPHome {
		t.Errorf("sources = %+v, want each row's own source", ans.Sources)
	}
}

// TestGrepMissNamesTheSearchedSourcesAndTheBlindSpots: the negative covers
// exactly what `searched` says — esphome is no longer "not searched" — and
// names what stays out inside the sources it did read.
func TestGrepMissNamesTheSearchedSourcesAndTheBlindSpots(t *testing.T) {
	miss := `{"term":"x","regex":false,"case_sensitive":false,"hits":[],"total":0,"truncated":false,"sources":[],
		"searched":` + refSourcesSearched("helpers") + `}`
	cc := startGrepCompanion(t, 0, miss)
	grepFixture(t, cc, []any{}, map[string]any{"views": []any{}})

	var buf bytes.Buffer
	if err := runGrep(context.Background(), &buf, "balkony"); err != nil {
		t.Fatalf("grep: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		`no hit for "balkony" in config 142 files · esphome 23 files · entries 61 helper entries · dashboards 1`,
		"not searched: the options of config entries other than helpers, blueprints, custom_components",
		"config-entry data and subentries (bayesian observations)",
		"an ESPHome id built by substitution",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the miss does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "esphome/,") {
		t.Errorf("the miss lists esphome as not searched although it was:\n%s", out)
	}
}

// TestGrepOlderCompanionSaysItDoesNotReportSources: an answer without
// `searched` is an older companion's, which ignores `sources` and walks the
// include graph alone. The old wording stands and says why; --json carries no
// `searched` rather than one that pretends.
func TestGrepOlderCompanionSaysItDoesNotReportSources(t *testing.T) {
	cc := startGrepCompanion(t, 0, grepEmptyConfig)
	grepFixture(t, cc, []any{}, balkonyDashboard())

	var buf bytes.Buffer
	if err := runGrep(context.Background(), &buf, "nothing_here"); err != nil {
		t.Fatalf("grep: %v", err)
	}
	for _, want := range []string{"configuration.yaml and everything it includes", "not searched: esphome/", olderCompanionNote} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("an older companion's miss does not say %q:\n%s", want, buf.String())
		}
	}

	buf.Reset()
	if err := runGrep(context.Background(), &buf, "balkony"); err != nil {
		t.Fatalf("grep: %v", err)
	}
	for _, want := range []string{"config files 0, dashboards 1", olderCompanionNote} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("an older companion's hit header does not say %q:\n%s", want, buf.String())
		}
	}

	withRefFlag(t, &flagJSON)
	buf.Reset()
	if err := runGrep(context.Background(), &buf, "balkony"); err != nil {
		t.Fatalf("grep --json: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if _, has := doc["searched"]; has {
		t.Errorf("an older companion's answer carries `searched`: %v", doc["searched"])
	}
}

// TestRunRefScan_NamesSearchedSourcesAndEntryRows: ref scan asks for every
// source, says above its table what it searched, renders an entry row with its
// helper — and its --json stays the bare array (D-7), each row with its source
// and its bare location.
func TestRunRefScan_NamesSearchedSourcesAndEntryRows(t *testing.T) {
	var gotSources string
	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSources = r.URL.Query().Get("sources")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"target":"sensor.old","hits":[
			{"location":"automations.yaml","path":"[0].trigger[0].entity_id","matched_value":"sensor.old","source":"config"},
			{"location":"config_entry:01E","path":"options.entity_ids[0]","matched_value":"sensor.old","source":"entries",
			 "entry_id":"01E","domain":"group","title":"Lights"},
			{"location":"esphome/node.yaml","path":"sensor[0].entity_id","matched_value":"sensor.old","source":"esphome"}],
			"searched":`+refSourcesSearched("all")+`}`)
	}))
	defer companionSrv.Close()
	scanFixture(t, companionSrv, dashboardConfigWith("sensor.other"))

	var buf bytes.Buffer
	if err := runRefScan(context.Background(), &buf, "sensor.old"); err != nil {
		t.Fatalf("runRefScan: %v", err)
	}
	if gotSources != "config,esphome,entries" {
		t.Errorf("sources sent %q, want every source", gotSources)
	}
	for _, want := range []string{
		"searched: config 142 files · esphome 23 files · entries 61 entries · dashboards 1",
		`config_entry:01E (group "Lights")`, "esphome/node.yaml", "entries", "esphome",
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("scan output missing %q:\n%s", want, buf.String())
		}
	}

	withRefFlag(t, &flagJSON)
	buf.Reset()
	if err := runRefScan(context.Background(), &buf, "sensor.old"); err != nil {
		t.Fatalf("runRefScan --json: %v", err)
	}
	var rows []map[string]string
	if err := json.Unmarshal(buf.Bytes(), &rows); err != nil {
		t.Fatalf("ref scan --json is not a bare array of rows: %v\n%s", err, buf.String())
	}
	got := map[string]string{}
	for _, r := range rows {
		got[r["source"]] = r["location"]
	}
	if got["entries"] != "config_entry:01E" || got["esphome"] != "esphome/node.yaml" || got["config"] != "automations.yaml" {
		t.Errorf("rows = %v, want each source with its bare location", rows)
	}
}

// TestRunRefScan_OlderCompanionMissSaysSo: the D-50 miss for an answer without
// `searched`, with the note that the companion does not report its sources.
func TestRunRefScan_OlderCompanionMissSaysSo(t *testing.T) {
	companionSrv := refScanServer(t, http.StatusOK, `{"target":"sensor.absent","hits":[]}`)
	scanFixture(t, companionSrv, dashboardConfigWith("sensor.other"))

	var buf bytes.Buffer
	if err := runRefScan(context.Background(), &buf, "sensor.absent"); err != nil {
		t.Fatalf("runRefScan: %v", err)
	}
	for _, want := range []string{"configuration.yaml and everything it includes", olderCompanionNote} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("miss missing %q: %q", want, buf.String())
		}
	}
}

// unwritableCompanion answers /v1/ref/scan and /v1/ref/replace with one
// config hit and two hits the companion does not write, and records each
// replace's dry_run.
type unwritableCompanion struct {
	srv     *httptest.Server
	mu      sync.Mutex
	dryRuns []any
	sources []any
}

func (u *unwritableCompanion) replaces() (dry, sources []any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]any(nil), u.dryRuns...), append([]any(nil), u.sources...)
}

func startUnwritableCompanion(t *testing.T) *unwritableCompanion {
	t.Helper()
	u := &unwritableCompanion{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/ref/scan":
			_, _ = fmt.Fprint(w, `{"target":"sensor.old","hits":[
				{"location":"automations.yaml","path":"[0].trigger[0].entity_id","matched_value":"sensor.old","source":"config"},
				{"location":"esphome/node.yaml","path":"sensor[0].entity_id","matched_value":"sensor.old","source":"esphome"},
				{"location":"config_entry:01E","path":"options.entity_id","matched_value":"sensor.old","source":"entries",
				 "entry_id":"01E","domain":"min_max","title":"Avg"}],
				"searched":`+refSourcesSearched("all")+`}`)
		case "/v1/ref/replace":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			u.mu.Lock()
			u.dryRuns = append(u.dryRuns, body["dry_run"])
			u.sources = append(u.sources, body["sources"])
			u.mu.Unlock()
			status := "applied"
			if body["dry_run"] == true {
				status = "dry_run"
			}
			_, _ = fmt.Fprintf(w, `{"status":%q,
				"changes":[{"location":"automations.yaml","path":"[0].trigger[0].entity_id","before":"sensor.old","after":"sensor.new"}],
				"searched":%s,
				"unwritable":[
				 {"source":"esphome","location":"esphome/node.yaml","path":"sensor[0].entity_id","before":"sensor.old","after":"sensor.new",
				  "reason":"esphome (reflash needed)"},
				 {"source":"entries","location":"config_entry:01E","path":"options.entity_id","before":"sensor.old","after":"sensor.new",
				  "reason":"config entry 01E (use the options flow)","entry_id":"01E","domain":"min_max","title":"Avg"}]}`,
				status, refSourcesSearched("all"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// TestRefReplaceRefusesUnwritableHitsUnlessAllowPartial (D-263 (e)): a
// reference in an ESPHome node or a config entry's options is found and not
// written. The preview renders it apart and refuses; a confirmed run refuses
// before the companion writes anything; --allow-partial renames the rest and
// reports them skipped.
func TestRefReplaceRefusesUnwritableHitsUnlessAllowPartial(t *testing.T) {
	cc := startUnwritableCompanion(t)
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []any{},
		"lovelace/config":          dashboardConfigWith("sensor.other"),
	}, nil)
	writeRefEnv(t, ts.dir, ts.srv.URL, cc.srv.URL)
	withFlagDir(t, ts.dir)

	// Preview: the plan, counted apart, then the refusal naming each reason.
	var buf bytes.Buffer
	err := refReplaceWithOptions(context.Background(), &buf, "sensor.old", "sensor.new", false, false)
	if err == nil {
		t.Fatalf("a preview with unwritable references must refuse:\n%s", buf.String())
	}
	for _, want := range []string{"esphome/node.yaml at sensor[0].entity_id: esphome (reflash needed)",
		`config_entry:01E (min_max "Avg") at options.entity_id: config entry 01E (use the options flow)`,
		"--allow-partial", "nothing was renamed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal missing %q: %v", want, err)
		}
	}
	for _, want := range []string{`(1 occurrence(s)); not written: 2 (esphome 1, entries 1)`,
		"skipped: esphome (reflash needed)", "searched: config 142 files"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("preview missing %q:\n%s", want, buf.String())
		}
	}

	// Confirmed, no --allow-partial: a dry run, then the refusal — no write.
	buf.Reset()
	if err := refReplaceWithOptions(context.Background(), &buf, "sensor.old", "sensor.new", true, false); err == nil ||
		!strings.Contains(err.Error(), "reflash needed") {
		t.Fatalf("confirmed run must refuse before writing, got %v\n%s", err, buf.String())
	}
	dry, sources := cc.replaces()
	for i, d := range dry {
		if d != true {
			t.Errorf("replace call %d was a write (dry_run=%v) before the refusal", i, d)
		}
		if sources[i] != "config,esphome,entries" {
			t.Errorf("replace call %d sent sources %v", i, sources[i])
		}
	}

	// --allow-partial: renamed, the two reported skipped, exit 0.
	buf.Reset()
	if err := refReplaceWithOptions(context.Background(), &buf, "sensor.old", "sensor.new", true, true); err != nil {
		t.Fatalf("--allow-partial run: %v\n%s", err, buf.String())
	}
	for _, want := range []string{"renamed", "not written: 2", "skipped: config entry 01E (use the options flow)", "applied"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("confirmed --allow-partial output missing %q:\n%s", want, buf.String())
		}
	}
	if dry, _ = cc.replaces(); dry[len(dry)-1] != false {
		t.Errorf("the --allow-partial run sent no write: %v", dry)
	}
}

// TestEntRenameRefusesUnwritableHitsBeforeTheRegistryWrite (D-263 (e)): the
// preview counts what it would rewrite apart from what it found and cannot
// write, then refuses; the confirmed run refuses before the registry update, so
// nothing is renamed; --allow-partial renames.
func TestEntRenameRefusesUnwritableHitsBeforeTheRegistryWrite(t *testing.T) {
	cc := startUnwritableCompanion(t)
	ts := startCmdServer(t, map[string]any{
		"config/entity_registry/list": []any{
			map[string]any{"entity_id": "sensor.old", "unique_id": "u-old", "platform": "template"},
		},
		"config/entity_registry/update": map[string]any{"entity_entry": map[string]any{"entity_id": "sensor.new"}},
		"lovelace/dashboards/list":      []any{},
		"lovelace/config":               dashboardConfigWith("sensor.old"),
		"lovelace/config/save":          map[string]any{},
	}, nil)
	writeRefEnv(t, ts.dir, ts.srv.URL, cc.srv.URL)
	withFlagDir(t, ts.dir)

	withFlagJSON(t, true)
	var buf bytes.Buffer
	err := runEntRename(context.Background(), &buf, "sensor.old", "sensor.new")
	if err == nil || !strings.Contains(err.Error(), "reflash needed") {
		t.Fatalf("the preview must refuse after its plan, got %v", err)
	}
	obj, _ := assertValidJSON(t, buf.String()).(map[string]any)
	details, _ := obj["details"].(map[string]any)
	if details["references"] != 2.0 || details["unwritable_references"] != 2.0 {
		t.Errorf("preview counts: references %v (want 2: config + dashboard), unwritable_references %v (want 2)",
			details["references"], details["unwritable_references"])
	}
	withFlagJSON(t, false)

	old := flagEntConfirm
	flagEntConfirm = true
	t.Cleanup(func() { flagEntConfirm = old })
	buf.Reset()
	if err := runEntRename(context.Background(), &buf, "sensor.old", "sensor.new"); err == nil ||
		!strings.Contains(err.Error(), "nothing was renamed") {
		t.Fatalf("confirmed rename must refuse, got %v", err)
	}
	if n := ts.commandCount("config/entity_registry/update"); n != 0 {
		t.Errorf("the registry was renamed %d time(s) before the refusal", n)
	}
	if dry, _ := cc.replaces(); len(dry) != 0 {
		t.Errorf("the refused rename asked the companion to replace: %v", dry)
	}

	withRefFlag(t, &flagEntRenameAllowPartial)
	buf.Reset()
	if err := runEntRename(context.Background(), &buf, "sensor.old", "sensor.new"); err != nil {
		t.Fatalf("--allow-partial rename: %v\n%s", err, buf.String())
	}
	if n := ts.commandCount("config/entity_registry/update"); n != 1 {
		t.Errorf("registry updates = %d, want 1", n)
	}
	if !strings.Contains(buf.String(), "skipped: esphome (reflash needed)") {
		t.Errorf("the --allow-partial report does not name the skipped references:\n%s", buf.String())
	}
}

// TestPolicyConfigGrepSendsNoSources (D-263 (g), D-186): the relabel check's
// config grep stays on the route default — no `sources` parameter at all —
// because its verdicts were built on that search and a wider one would move
// them. This fails the moment it starts sending one.
func TestPolicyConfigGrepSendsNoSources(t *testing.T) {
	var sent []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.URL.Query().Has("sources"))
		_ = json.NewEncoder(w).Encode(map[string]any{"term": "x", "regex": true, "case_sensitive": false,
			"total": 0, "truncated": false, "hits": []any{}, "sources": []any{}})
	}))
	defer srv.Close()
	grep := policyConfigGrep(func(context.Context) (*companion.Client, error) { return companion.New(srv.URL, "t"), nil })
	if _, err := grep(context.Background(), "downstairs"); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || sent[0] {
		t.Errorf("policyConfigGrep's requests carried `sources`: %v", sent)
	}
}

// refSearchedAll is a current companion's `searched` for a grep over every
// source (D-263, D-284): helper entries only, as the grep route reads them.
const refSearchedAll = `[{"source":"config","files":3,"present":true},` +
	`{"source":"esphome","files":1,"present":true},` +
	`{"source":"entries","entries":2,"present":true,"scope":"helpers"}]`

// refSearchedWords is how entityRefScope names refSearchedAll's companion half
// on an instance without an energy configuration.
const refSearchedWords = "the config files, esphome/, the helpers' options, the energy configuration (none set up)"
