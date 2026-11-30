package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// D-310: `ref validate` over every source the other reference readers search
// (companion #169, v2026.11.4). The companion answers below are recorded from
// its route as released: a row's `source`, an entry row's `entry_id`,
// `domain` and `title`, and `searched` with the helper scope over entries.

// refValidateCurrentAnswer is a v2026.11.4 companion's answer to
// `GET /v1/ref/entities?sources=config,esphome,entries`.
const refValidateCurrentAnswer = `{"entities":[
	{"location":"automations.yaml","path":"[0].triggers[0].entity_id","key":"entity_id","matched_value":"sensor.gone_cfg","source":"config"},
	{"location":"automations.yaml","path":"[0].actions[0].action","key":"action","matched_value":"light.turn_on","source":"config"},
	{"location":"config_entry:01GRP","path":"options.entities[0]","key":"entities","matched_value":"sensor.gone_grp","source":"entries","entry_id":"01GRP","domain":"group","title":"Desk lights"},
	{"location":"config_entry:01MM","path":"options.entity_ids[0]","key":"entity_ids","matched_value":"sensor.real","source":"entries","entry_id":"01MM","domain":"min_max","title":"Max"},
	{"location":"config_entry:01TPL","path":"options.state","key":"state","matched_value":"sensor.tpl_token","source":"entries","entry_id":"01TPL","domain":"template","title":"Tpl"},
	{"location":"esphome/garage.yaml","path":"sensor[0].entity_id","key":"entity_id","matched_value":"sensor.gone_esp","source":"esphome"},
	{"location":"esphome/garage.yaml","path":"esphome.name","key":"name","matched_value":"garage.node","source":"esphome"}
],"searched":[{"source":"config","files":3,"present":true},{"source":"esphome","files":1,"present":true},
	{"source":"entries","entries":3,"present":true,"scope":"helpers"}]}`

// refValidateOlderAnswer is what a companion before v2026.11.4 answers to the
// same request: it ignores `sources`, walks the include graph alone and sends
// neither `searched` nor a row's `source`.
const refValidateOlderAnswer = `{"entities":[
	{"location":"automations.yaml","path":"[0].triggers[0].entity_id","key":"entity_id","matched_value":"sensor.gone_cfg"}
]}`

// refValidateSourcesRig is a Home Assistant whose registry holds sensor.real
// and a companion answering body, recording the `sources` it was asked for.
func refValidateSourcesRig(t *testing.T, body string) *[]string {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/ref/entities" {
			t.Errorf("unexpected companion path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		asked = append(asked, r.URL.Query().Get("sources"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(companionSrv.Close)
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list":    []any{},
		"lovelace/config":             map[string]any{"views": []any{}},
		"config/entity_registry/list": []any{map[string]any{"entity_id": "sensor.real"}},
	}, statesHandler(`[{"entity_id":"sensor.real","state":"21.5"}]`))
	writeRefEnv(t, ts.dir, ts.srv.URL, companionSrv.URL)
	withFlagDir(t, ts.dir)
	return &asked
}

// TestRefValidateAsksEverySourceAndSaysWhatItSearched — the request names the
// shared source list, the text names what the companion searched with counts
// and what the verdict does not cover (the options of non-helper entries), an
// ESPHome row and a helper-option row are dangling like a config row, a
// helper's template option and an ESPHome non-entity key are not entity
// positions, and --json is the bare array with each row's source.
func TestRefValidateAsksEverySourceAndSaysWhatItSearched(t *testing.T) {
	asked := refValidateSourcesRig(t, refValidateCurrentAnswer)

	var buf bytes.Buffer
	if err := runRefValidate(context.Background(), &buf); err != nil {
		t.Fatalf("runRefValidate: %v\n%s", err, buf.String())
	}
	out := buf.String()
	if len(*asked) != 1 || (*asked)[0] != "config,esphome,entries" {
		t.Errorf("sources asked = %q, want one request for config,esphome,entries (refSearchSources)", *asked)
	}
	for _, want := range []string{
		"searched: config 3 files · esphome 1 files · entries 3 helper entries · dashboards 1",
		"not validated: the options of config entries other than helpers",
		"an ESPHome id built by substitution",
		`config_entry:01GRP (group "Desk lights")`, "options.entities[0]", "sensor.gone_grp",
		"esphome/garage.yaml", "sensor.gone_esp", "sensor.gone_cfg",
		"3 dangling reference(s) to 3 entity(ies)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("validate text lacks %q:\n%s", want, out)
		}
	}
	for _, notWant := range []string{"sensor.tpl_token", "garage.node", "light.turn_on", "sensor.real", "not validated: esphome/"} {
		if strings.Contains(out, notWant) {
			t.Errorf("validate text should not contain %q:\n%s", notWant, out)
		}
	}

	withRefFlag(t, &flagJSON)
	buf.Reset()
	if err := runRefValidate(context.Background(), &buf); err != nil {
		t.Fatalf("--json: %v\n%s", err, buf.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rows); err != nil {
		t.Fatalf("--json is not a bare array (D-7): %v\n%s", err, buf.String())
	}
	got := map[string]string{}
	for _, r := range rows {
		got[fmt.Sprint(r["source"])] = fmt.Sprint(r["location"])
	}
	if len(rows) != 3 || got["config"] != "automations.yaml" || got["esphome"] != "esphome/garage.yaml" ||
		got["entries"] != "config_entry:01GRP" {
		t.Errorf("--json rows = %v, want one per source with the bare location", rows)
	}
}

// TestRefValidateAgainstAnOlderCompanion — a companion before v2026.11.4
// ignores `sources` and sends no `searched`: validate keeps its include-graph
// answer, which is complete for what it read and so not a partial sweep
// (D-284's rule) — --exit-code and --json still answer — and the text says
// the ESPHome node files and the helpers' options were not read.
func TestRefValidateAgainstAnOlderCompanion(t *testing.T) {
	refValidateSourcesRig(t, refValidateOlderAnswer)

	var buf bytes.Buffer
	if err := runRefValidate(context.Background(), &buf); err != nil {
		t.Fatalf("runRefValidate: %v\n%s", err, buf.String())
	}
	out := buf.String()
	for _, want := range []string{
		"searched: config files (configuration.yaml and everything it includes) · dashboards 1",
		"not validated: esphome/ and the helpers' options — " + olderCompanionNote,
		"hactl-companion v2026.11.4 reads both",
		"config  automations.yaml", "sensor.gone_cfg",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("validate text lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "partial sweep") {
		t.Errorf("an older companion's answer is not a partial sweep (D-284):\n%s", out)
	}

	withRefFlag(t, &flagJSON)
	withRefFlag(t, &flagRefExitCode)
	buf.Reset()
	err := runRefValidate(context.Background(), &buf)
	var dangling *danglingRefsError
	if !errors.As(err, &dangling) || dangling.refs != 1 {
		t.Fatalf("--json --exit-code: err = %v, want the dangling verdict, not a refusal\n%s", err, buf.String())
	}
	var rows []map[string]any
	if jerr := json.Unmarshal(buf.Bytes(), &rows); jerr != nil || len(rows) != 1 || rows[0]["source"] != "config" {
		t.Errorf("--json rows = %s (%v), want the one config row", buf.String(), jerr)
	}
}
