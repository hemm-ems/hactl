package cmd

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestIntegrationFlagFiltersLikeThePlatformFlag (D-381): --integration is the
// one spelling of "the integration that owns it" — `ent ls` by the registry's
// platform, `config entries` by the entry's domain — and the deprecated
// --platform / --domain answer byte for byte the same.
func TestIntegrationFlagFiltersLikeThePlatformFlag(t *testing.T) {
	ts := inventoryServer(t, inventoryWS(true))
	for _, tc := range []struct {
		cur, old   []string
		keep, drop string
	}{
		{
			[]string{"ent", "ls", "--integration", "HUE", "--json"},
			[]string{"ent", "ls", "--platform", "HUE", "--json"},
			"light.flur", "sensor.tpl",
		},
		{
			[]string{"config", "entries", "--integration", "Hue", "--json"},
			[]string{"config", "entries", "--domain", "Hue", "--json"},
			"entry_hue", "entry_dead",
		},
	} {
		cur, _, err := runSplit(t, append(tc.cur, "--dir", ts.dir)...)
		if err != nil {
			t.Fatalf("hactl %s: %v", strings.Join(tc.cur, " "), err)
		}
		if !strings.Contains(cur, tc.keep) || strings.Contains(cur, tc.drop) {
			t.Errorf("hactl %s kept the wrong rows (want %s, not %s):\n%s", strings.Join(tc.cur, " "), tc.keep, tc.drop, cur)
		}
		old, _, err := runSplit(t, append(tc.old, "--dir", ts.dir)...)
		if err != nil {
			t.Fatalf("hactl %s: %v", strings.Join(tc.old, " "), err)
		}
		if old != cur {
			t.Errorf("hactl %s and hactl %s differ:\n%s\n---\n%s", strings.Join(tc.old, " "), strings.Join(tc.cur, " "), old, cur)
		}
	}
}

// TestLogLevelIsAMinimum (D-381): `log --level <l>` keeps every entry at l or
// above, in any case; an unknown level is refused naming the five. The
// deprecated --errors / --warnings keep their exact, single-level meaning
// for their last release.
func TestLogLevelIsAMinimum(t *testing.T) {
	for _, tc := range []struct {
		level string
		want  []string
	}{
		{"debug", []string{"DEBUG", "INFO", "WARNING", "ERROR", "CRITICAL"}},
		{"Warning", []string{"WARNING", "ERROR", "CRITICAL"}},
		{"ERROR", []string{"ERROR", "CRITICAL"}},
		{"critical", []string{"CRITICAL"}},
	} {
		setFlagForTest(t, &flagLogLevel, tc.level)
		got, err := logLevelFilter()
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("--level %s keeps %v (%v), want %v", tc.level, got, err, tc.want)
		}
	}
	setFlagForTest(t, &flagLogLevel, "verbose")
	_, err := logLevelFilter()
	var fc *flagContractError
	if !errors.As(err, &fc) || !strings.Contains(err.Error(), "debug, info, warning, error, critical") {
		t.Errorf("--level verbose: %v, want a flag-contract refusal naming the five levels", err)
	}
	setFlagForTest(t, &flagLogLevel, "")
	setFlagForTest(t, &flagLogWarnings, true)
	if got, _ := logLevelFilter(); !slices.Equal(got, []string{"WARNING"}) {
		t.Errorf("deprecated --warnings keeps %v, want exactly WARNING as before", got)
	}
	setFlagForTest(t, &flagLogWarnings, false)

	// Through the command: the fixture's two records are ERROR.
	fixture := buildContractFixture(t)
	for _, tc := range []struct {
		level string
		rows  bool
	}{{"warning", true}, {"error", true}, {"CRITICAL", false}} {
		out, _, err := runSplit(t, "log", "--level", tc.level, "--dir", fixture.dir)
		if err != nil {
			t.Fatalf("log --level %s: %v", tc.level, err)
		}
		if strings.Contains(out, "boom") != tc.rows {
			t.Errorf("log --level %s: rows %v, want %v:\n%s", tc.level, !tc.rows, tc.rows, out)
		}
	}
}

// TestFlowStartOptionsIsTheOptionsFlow (D-380): `config flow-start --options
// <entry_id>` starts the entry's options flow — the request `config options`
// sent — and plain `config flow-start <domain>` still starts a config flow.
func TestFlowStartOptionsIsTheOptionsFlow(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	record := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			sent = append(sent, r.Method+" "+r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, body)
		}
	}
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/options/flow": record(
			`{"flow_id":"opt1","type":"form","step_id":"init","handler":"entry-123","data_schema":[]}`),
		"/api/config/config_entries/flow": record(
			`{"flow_id":"cf1","type":"form","step_id":"user","handler":"mqtt","data_schema":[]}`),
		"/api/config/config_entries/entry": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"entry_id":"entry-123","domain":"mqtt","title":"MQTT","supports_options":true}]`)
		},
	})

	out, _, err := runSplit(t, "config", "flow-start", "--options", "entry-123", "--confirm", "--dir", ts.dir)
	if err != nil || !strings.Contains(out, "opt1") {
		t.Fatalf("flow-start --options: %v\n%s", err, out)
	}
	old, _, err := runSplit(t, "config", "options", "entry-123", "--confirm", "--dir", ts.dir)
	if err != nil || old != out {
		t.Errorf("config options answers differently from flow-start --options (%v):\n%s\n---\n%s", err, old, out)
	}
	out, _, err = runSplit(t, "config", "flow-start", "mqtt", "--confirm", "--dir", ts.dir)
	if err != nil || !strings.Contains(out, "cf1") {
		t.Fatalf("flow-start mqtt: %v\n%s", err, out)
	}
	want := []string{
		"POST /api/config/config_entries/options/flow",
		"POST /api/config/config_entries/options/flow",
		"POST /api/config/config_entries/flow",
	}
	if !slices.Equal(sent, want) {
		t.Errorf("sent %v, want %v", sent, want)
	}
}
