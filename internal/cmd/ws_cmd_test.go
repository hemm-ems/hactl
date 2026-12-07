package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hemm-ems/hactl/internal/analyze"
	"github.com/hemm-ems/hactl/internal/cache"
	"github.com/hemm-ems/hactl/pkg/ids"
)

var cmdWSUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// cmdTestServer holds a combined HTTP+WS test server and a temp dir with .env.
type cmdTestServer struct {
	srv       *httptest.Server
	dir       string
	mu        sync.Mutex
	cmdCounts map[string]int
	cmdParams map[string]map[string]any
}

// wsErrorResponse makes startCmdServer answer a WS command with success=false
// and this error envelope — the shape HA uses for e.g. the auto-generated
// default dashboard ({"code":"config_not_found","message":"No config found."},
// captured from HA 2026.7.4; see internal/integration/lovelace_oracle_test.go).
type wsErrorResponse struct {
	Code    string
	Message string
}

// wsAnswer is a WS response computed per request (see startCmdServer).
type wsAnswer func(cmd map[string]any) any

// startCmdServer creates an httptest server serving both HTTP and WS.
// wsResponses maps WS command type → response data (nil → null result, error string → error).
// httpHandlers maps path → HandlerFunc.
func startCmdServer(t *testing.T, wsResponses map[string]any, httpHandlers map[string]http.HandlerFunc) *cmdTestServer {
	t.Helper()
	mux := http.NewServeMux()
	ts := &cmdTestServer{
		cmdCounts: make(map[string]int),
		cmdParams: make(map[string]map[string]any),
	}

	mux.HandleFunc("/api/websocket", func(w http.ResponseWriter, r *http.Request) {
		conn, err := cmdWSUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		// HA auth flow
		_ = conn.WriteJSON(map[string]any{"type": "auth_required", "ha_version": "2026.4"})
		var authMsg map[string]string
		_ = conn.ReadJSON(&authMsg)
		_ = conn.WriteJSON(map[string]any{"type": "auth_ok", "ha_version": "2026.4"})

		for {
			var cmd map[string]any
			if err := conn.ReadJSON(&cmd); err != nil {
				return
			}
			cmdType, _ := cmd["type"].(string)
			ts.mu.Lock()
			ts.cmdCounts[cmdType]++
			ts.cmdParams[cmdType] = cmd
			ts.mu.Unlock()
			respData, ok := wsResponses[cmdType]
			if !ok {
				// Home Assistant's own code for a command nobody registered
				// (oracle: TestOracleConfigEntryDelete), so a rig without an
				// energy fake reads as an instance without energy (D-285).
				_ = conn.WriteJSON(map[string]any{
					"id":      cmd["id"],
					"type":    "result",
					"success": false,
					"error":   map[string]string{"code": "unknown_command", "message": "unknown command " + cmdType},
				})
				continue
			}
			// A wsAnswer computes its answer from the request, for a rig whose
			// state a write changes (the storage helper collection).
			if fn, isFn := respData.(wsAnswer); isFn {
				respData = fn(cmd)
			}
			if wsErr, isErr := respData.(wsErrorResponse); isErr {
				_ = conn.WriteJSON(map[string]any{
					"id":      cmd["id"],
					"type":    "result",
					"success": false,
					"error":   map[string]string{"code": wsErr.Code, "message": wsErr.Message},
				})
				continue
			}
			resultJSON, _ := json.Marshal(respData)
			_ = conn.WriteJSON(map[string]any{
				"id":      cmd["id"],
				"type":    "result",
				"success": true,
				"result":  json.RawMessage(resultJSON),
			})
		}
	})

	for path, h := range httpHandlers {
		mux.HandleFunc(path, h)
	}

	// A rig that does not mention /api/states still describes a REACHABLE
	// instance — one that simply holds no entities. Since H-21/§2a, every
	// command that resolves an automation reference reports a failed states
	// fetch instead of guessing (H-7), so leaving the route to the mux's 404
	// would make each of those rigs assert on an error path no real caller with
	// a working instance reaches. An empty list is the fixture's honest answer.
	if _, ok := httpHandlers["/api/states"]; !ok {
		mux.HandleFunc("/api/states", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[]")
		})
	}

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	envContent := fmt.Sprintf("HA_URL=%s\nHA_TOKEN=test-token\n", srv.URL)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}

	ts.srv = srv
	ts.dir = dir
	return ts
}

// withCompanionEntry adds the companion's single-entry automation route to a
// cmd rig and points the instance's .env at it.
//
// `auto diff`/`apply`/`rollback` write through that route rather than through
// Home Assistant's own config endpoint (D-14, issue #128), so a rig that
// serves only HA describes an instance where these commands cannot run at all.
// entry is YAML TEXT — what the route serves and what the diff compares.
// The returned pointer receives the body of a confirmed write, so a test can
// assert on the bytes that would land rather than on what was printed.
func withCompanionEntry(t *testing.T, entry string, ids ...string) (handlers map[string]http.HandlerFunc, written *string) {
	t.Helper()
	var mu sync.Mutex
	body := new(string)
	// The route holds ONE entry and 404s for anything else, as the real one
	// does. A stub answering every id turns "the preview resolves its target"
	// into a claim nothing can falsify.
	holds := func(id string) bool {
		if len(ids) == 0 {
			return true
		}
		return slices.Contains(ids, id)
	}
	return map[string]http.HandlerFunc{
		"/v1/config/automation": func(w http.ResponseWriter, r *http.Request) {
			if !holds(r.URL.Query().Get("id")) {
				http.Error(w, "Automation not found: "+r.URL.Query().Get("id"), http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodGet:
				payload, _ := json.Marshal(map[string]string{"id": r.URL.Query().Get("id"), "content": entry})
				_, _ = w.Write(payload)
			case http.MethodPut:
				raw, _ := io.ReadAll(r.Body)
				if r.URL.Query().Get("dry_run") != "true" {
					mu.Lock()
					*body = string(raw)
					mu.Unlock()
				}
				_, _ = fmt.Fprint(w, `{"status":"applied","reloaded":true}`)
			default:
				http.Error(w, "not found", http.StatusNotFound)
			}
		},
	}, body
}

// pointAtCompanion rewrites the rig's .env so the companion is the same server.
func pointAtCompanion(t *testing.T, ts *cmdTestServer) {
	t.Helper()
	writeRefEnv(t, ts.dir, ts.srv.URL, ts.srv.URL)
}

func (ts *cmdTestServer) commandCount(cmdType string) int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.cmdCounts[cmdType]
}

// lastParams returns the full envelope of the most recent WS command of that
// type, so a test can assert on what hactl actually put on the wire rather than
// on what it printed afterwards. A flag that is silently dropped before the
// request is invisible to any assertion on hactl's own output — which is how
// `floor create --level 0` shipped.
func (ts *cmdTestServer) lastParams(cmdType string) map[string]any {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.cmdParams[cmdType]
}

// withFlagDir sets flagDir for the duration of a test and restores afterward.
func withFlagDir(t *testing.T, dir string) {
	t.Helper()
	old := flagDir
	flagDir = dir
	t.Cleanup(func() { flagDir = old })
}

// --- runCacheStatus / runCacheClear tests (no network) ---

func TestRunCacheStatus_Empty(t *testing.T) {
	dir := t.TempDir()
	envContent := "HA_URL=http://localhost:9999\nHA_TOKEN=tok\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, dir)

	var buf bytes.Buffer
	if err := runCacheStatus(context.Background(), &buf); err != nil {
		t.Fatalf("runCacheStatus failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "traces") {
		t.Errorf("output missing 'traces': %q", out)
	}
	if !strings.Contains(out, "synced") {
		t.Errorf("output missing 'synced': %q", out)
	}
}

func TestRunCacheStatus_JSON(t *testing.T) {
	dir := t.TempDir()
	envContent := "HA_URL=http://localhost:9999\nHA_TOKEN=tok\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, dir)

	// Seed both caches so the numbers reported below are counts the command had
	// to read out of the two databases, not the zeroes an empty cache reports
	// whether or not the command looked. traces.db and timeseries.db are
	// separate files behind separate handles — a status that only opens one of
	// them still produces valid JSON, so both are seeded with distinct counts.
	ctx := context.Background()
	store, err := cache.Open(ctx, dir)
	if err != nil {
		t.Fatalf("opening cache: %v", err)
	}
	for _, runID := range []string{"run-a", "run-b"} {
		if sErr := store.StoreTrace(ctx, runID, "automation", "climate_schedule",
			"2026-01-01T10:00:00Z", "finished", "", "", "", []byte(`{}`)); sErr != nil {
			t.Fatalf("seeding trace %s: %v", runID, sErr)
		}
	}
	if mErr := store.SetMeta(ctx, "traces_sync", "2026-01-01T10:00:00Z"); mErr != nil {
		t.Fatalf("seeding traces_sync: %v", mErr)
	}
	if cErr := store.Close(); cErr != nil {
		t.Fatalf("closing cache: %v", cErr)
	}
	tsStore, err := cache.OpenTS(ctx, dir)
	if err != nil {
		t.Fatalf("opening timeseries cache: %v", err)
	}
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	if sErr := tsStore.StoreSamples(ctx, "sensor.power",
		[]time.Time{base, base.Add(time.Hour), base.Add(2 * time.Hour)},
		[]float64{1, 2, 3}); sErr != nil {
		t.Fatalf("seeding samples: %v", sErr)
	}
	if cErr := tsStore.Close(); cErr != nil {
		t.Fatalf("closing timeseries cache: %v", cErr)
	}

	old := flagJSON
	flagJSON = true
	defer func() { flagJSON = old }()

	var buf bytes.Buffer
	if err := runCacheStatus(ctx, &buf); err != nil {
		t.Fatalf("runCacheStatus JSON failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(buf.String())), &parsed); err != nil {
		t.Fatalf("JSON output is not valid JSON: %v\noutput: %s", err, buf.String())
	}
	numField := func(key string) float64 {
		t.Helper()
		v, ok := parsed[key].(float64)
		if !ok {
			t.Fatalf("%q missing or not a number in %s", key, buf.String())
		}
		return v
	}
	if got := numField("trace_count"); got != 2 {
		t.Errorf("trace_count = %v, want 2 (two traces were seeded)", got)
	}
	if got := numField("timeseries_sample_count"); got != 3 {
		t.Errorf("timeseries_sample_count = %v, want 3 (three samples were seeded)", got)
	}
	if got := numField("traces_db_size"); got <= 0 {
		t.Errorf("traces_db_size = %v, want the on-disk size of a written traces.db", got)
	}
	if got, _ := parsed["traces_sync"].(string); got != "2026-01-01T10:00:00Z" {
		t.Errorf("traces_sync = %q, want the seeded sync marker", got)
	}
	// The text renderer reports a log size too; JSON must not silently drop it.
	if _, ok := parsed["log_size"]; !ok {
		t.Errorf("log_size missing from JSON output: %s", buf.String())
	}
}

func TestRunCacheClear(t *testing.T) {
	dir := t.TempDir()
	envContent := "HA_URL=http://localhost:9999\nHA_TOKEN=tok\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, dir)

	var buf bytes.Buffer
	if err := runCacheClear(context.Background(), &buf); err != nil {
		t.Fatalf("runCacheClear failed: %v", err)
	}
	if !strings.Contains(buf.String(), "cache cleared") {
		t.Errorf("output = %q, want 'cache cleared'", buf.String())
	}
}

func TestRunCacheStatus_DirInOutput(t *testing.T) {
	dir := t.TempDir()
	envContent := "HA_URL=http://localhost:9999\nHA_TOKEN=tok\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, dir)

	var buf bytes.Buffer
	if err := runCacheStatus(context.Background(), &buf); err != nil {
		t.Fatalf("runCacheStatus failed: %v", err)
	}
	if !strings.Contains(buf.String(), "dir:") {
		t.Errorf("output missing 'dir:' line: %q", buf.String())
	}
}

// --- runLabelLs (WS) ---

func TestRunLabelLs_Empty(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"config/label_registry/list": []any{},
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runLabelLs(context.Background(), &buf); err != nil {
		t.Fatalf("runLabelLs failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no labels") {
		t.Errorf("empty result should say 'no labels': %q", buf.String())
	}
}

func TestRunLabelLs_WithLabels(t *testing.T) {
	labels := []map[string]any{
		{"label_id": "energy", "name": "Energy", "color": "green", "description": "Energy monitoring"},
		{"label_id": "lighting", "name": "Lighting", "color": "", "description": ""},
	}
	ts := startCmdServer(t, map[string]any{
		"config/label_registry/list": labels,
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runLabelLs(context.Background(), &buf); err != nil {
		t.Fatalf("runLabelLs failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "energy") {
		t.Errorf("output missing label 'energy': %q", out)
	}
	if !strings.Contains(out, "Energy") {
		t.Errorf("output missing label name 'Energy': %q", out)
	}
}

// --- runAreaLs (WS) ---

func TestRunAreaLs_Empty(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"config/area_registry/list": []any{},
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runAreaLs(context.Background(), &buf); err != nil {
		t.Fatalf("runAreaLs failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no areas") {
		t.Errorf("empty result should say 'no areas': %q", buf.String())
	}
}

func TestRunAreaLs_WithAreas(t *testing.T) {
	areas := []map[string]any{
		{"area_id": "kitchen", "name": "Kitchen"},
		{"area_id": "bedroom", "name": "Bedroom"},
	}
	ts := startCmdServer(t, map[string]any{
		"config/area_registry/list": areas,
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runAreaLs(context.Background(), &buf); err != nil {
		t.Fatalf("runAreaLs failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "kitchen") {
		t.Errorf("output missing area 'kitchen': %q", out)
	}
	if !strings.Contains(out, "Kitchen") {
		t.Errorf("output missing area name 'Kitchen': %q", out)
	}
}

// --- runFloorLs (WS) ---

func TestRunFloorLs_Empty(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"config/floor_registry/list": []any{},
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runFloorLs(context.Background(), &buf); err != nil {
		t.Fatalf("runFloorLs failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no floors") {
		t.Errorf("empty result should say 'no floors': %q", buf.String())
	}
}

func TestRunFloorLs_WithFloors(t *testing.T) {
	level := float64(0)
	floors := []map[string]any{
		{"floor_id": "ground", "name": "Ground Floor", "level": level},
		{"floor_id": "first", "name": "First Floor", "level": float64(1)},
	}
	ts := startCmdServer(t, map[string]any{
		"config/floor_registry/list": floors,
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runFloorLs(context.Background(), &buf); err != nil {
		t.Fatalf("runFloorLs failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "ground") {
		t.Errorf("output missing floor 'ground': %q", out)
	}
	if !strings.Contains(out, "Ground Floor") {
		t.Errorf("output missing floor name 'Ground Floor': %q", out)
	}
}

// --- runEntLs (HTTP only, WS allowed to fail) ---

func TestRunEntLs_WithStates(t *testing.T) {
	states := []map[string]any{
		{"entity_id": "sensor.temperature", "state": "21.5", "last_changed": "2026-01-01T10:00:00Z"},
		{"entity_id": "light.kitchen", "state": "on", "last_changed": "2026-01-01T09:00:00Z"},
		{"entity_id": "binary_sensor.door", "state": "off", "last_changed": "2026-01-01T08:00:00Z"},
	}
	statesJSON, _ := json.Marshal(states)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagEntDomain
	flagEntDomain = ""
	defer func() { flagEntDomain = old }()

	var buf bytes.Buffer
	if err := runEntLs(listingCmd(context.Background(), "ent", "ls"), &buf); err != nil {
		t.Fatalf("runEntLs failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "sensor.temperature") {
		t.Errorf("output missing entity: %q", out)
	}
	if !strings.Contains(out, "light.kitchen") {
		t.Errorf("output missing light entity: %q", out)
	}
}

func TestRunEntLs_DomainFilter(t *testing.T) {
	states := []map[string]any{
		{"entity_id": "sensor.temp", "state": "21.5", "last_changed": "2026-01-01T10:00:00Z"},
		{"entity_id": "light.kitchen", "state": "on", "last_changed": "2026-01-01T09:00:00Z"},
	}
	statesJSON, _ := json.Marshal(states)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagEntDomain
	flagEntDomain = "sensor"
	defer func() { flagEntDomain = old }()

	var buf bytes.Buffer
	if err := runEntLs(listingCmd(context.Background(), "ent", "ls"), &buf); err != nil {
		t.Fatalf("runEntLs with domain filter failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "sensor.temp") {
		t.Errorf("output missing sensor entity: %q", out)
	}
	if strings.Contains(out, "light.kitchen") {
		t.Errorf("output should not contain light entity (domain filter): %q", out)
	}
}

func TestRunEntLs_Empty(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[]")
		},
	})
	withFlagDir(t, ts.dir)

	old := flagEntDomain
	flagEntDomain = ""
	defer func() { flagEntDomain = old }()

	var buf bytes.Buffer
	if err := runEntLs(listingCmd(context.Background(), "ent", "ls"), &buf); err != nil {
		t.Fatalf("runEntLs empty failed: %v", err)
	}
	// An instance with no entities says so, in one line, and says nothing more:
	// nothing narrowed this listing, so there is no narrowing to name and no
	// count to report. The two failure modes worth separating are a listing
	// that invents rows and a listing that prints nothing at all, leaving the
	// caller unable to tell "no entities" from "the command produced no output".
	//
	// It used to answer with the bare table header. Honest, and mute: the same
	// header is what `ent ls --pattern zzz` printed on an instance holding
	// 4 486 entities, so the two answers a caller most needs to tell apart were
	// byte-identical (live-fire #28).
	out := buf.String()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("empty /api/states rendered %d lines, want one: %q", len(lines), out)
	}
	if lines[0] != "no entities" {
		t.Errorf("empty listing = %q, want %q", lines[0], "no entities")
	}
	// The `restored` column is conditional on at least one restored entity;
	// with no entities at all it must not appear.
	if strings.Contains(out, "restored") {
		t.Errorf("empty listing grew a restored column: %q", out)
	}
}

// --- runLog (HTTP fallback path) ---

// errorLogFixture is what /api/error_log serves to the runLog tests below. It
// is deliberately more than one line: `--errors`, `--component` and `--unique`
// each narrow the list, and a fixture holding a single ERROR from a single
// component cannot tell a filter that works from a filter that returns
// everything or nothing. The two "connection refused" lines are byte-identical
// so the dedup path has something to collapse.
const errorLogFixture = "2026-01-01 10:00:00.000 ERROR (Main) [homeassistant.components.alpha] connection refused\n" +
	"2026-01-01 10:01:00.000 WARNING (Main) [homeassistant.components.beta] slow response\n" +
	"2026-01-01 10:02:00.000 ERROR (Main) [homeassistant.components.alpha] connection refused\n"

// startErrorLogServer starts a cmd server whose only log source is the REST
// /api/error_log fallback: startCmdServer serves no system_log/list, so runLog
// has to fall back exactly as it does against an HA where the WS handler is
// missing.
func startErrorLogServer(t *testing.T) *cmdTestServer {
	t.Helper()
	return startCmdServer(t, map[string]any{
		// `cc logs <name>` resolves the name against HA's own component
		// inventory before it reads a line of log (finding #18), so the two
		// components the fixture logs for have to exist as far as HA is
		// concerned. `log` itself never asks.
		"manifest/list": []map[string]any{
			{"domain": "alpha", "name": "Alpha", "is_built_in": false},
			{"domain": "beta", "name": "Beta", "is_built_in": false},
		},
	}, map[string]http.HandlerFunc{
		"/api/error_log": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprint(w, errorLogFixture)
		},
		// fetchCustomComponents enriches a confirmed component's version from
		// its update.* entity; there is none here, and an unstubbed /api/states
		// would fail the command before the resolution it is stubbed for.
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"entity_id":"sensor.probe","state":"1"}]`)
		},
	})
}

// withLogFlags sets the runLog narrowing flags for one test and restores them.
// It names every one of them, including --warnings: a test that only set the
// flags it cares about would inherit the rest from whichever test ran before
// it, and the filter assertions below would then be about the wrong command.
func withLogFlags(t *testing.T, errorsOnly bool, component string, unique bool) {
	t.Helper()
	oldErrors, oldWarnings := flagLogErrors, flagLogWarnings
	oldComp, oldUniq := flagLogComponent, flagLogUnique
	flagLogErrors, flagLogWarnings = errorsOnly, false
	flagLogComponent, flagLogUnique = component, unique
	t.Cleanup(func() {
		flagLogErrors, flagLogWarnings = oldErrors, oldWarnings
		flagLogComponent, flagLogUnique = oldComp, oldUniq
	})
}

// TestRunLog_HTTPFallback proves the REST fallback renders what HA's error log
// held. The body used to run the command and look at nothing, so an empty
// table — the exact symptom of a fallback that parsed nothing — was green.
func TestRunLog_HTTPFallback(t *testing.T) {
	ts := startErrorLogServer(t)
	withFlagDir(t, ts.dir)
	withLogFlags(t, false, "", false)

	var buf bytes.Buffer
	if err := runLog(listingCmd(context.Background(), "log"), &buf, false); err != nil {
		t.Fatalf("runLog HTTP fallback failed: %v", err)
	}
	out := buf.String()

	// Every record in the fixture, at its own level and component.
	for _, want := range []string{"connection refused", "slow response", "ERROR", "WARNING", "alpha", "beta"} {
		if !strings.Contains(out, want) {
			t.Errorf("runLog dropped %q from the error log:\n%s", want, out)
		}
	}
	if got := strings.Count(out, "connection refused"); got != 2 {
		t.Errorf("runLog rendered %d of the 2 identical ERROR lines; no filter was asked for:\n%s", got, out)
	}
}

// --- runAutoLs (HTTP only, WS allowed to fail) ---

func TestRunAutoLs_WithAutomations(t *testing.T) {
	states := []map[string]any{
		{"entity_id": "automation.climate_schedule", "state": "on", "last_changed": "2026-01-01T10:00:00Z"},
		{"entity_id": "automation.alarm_morning", "state": "on", "last_changed": "2026-01-01T09:00:00Z"},
		{"entity_id": "sensor.temp", "state": "21.5", "last_changed": "2026-01-01T10:00:00Z"},
	}
	statesJSON, _ := json.Marshal(states)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
		"/api/logbook/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[]")
		},
	})
	withFlagDir(t, ts.dir)

	// Reset auto flags
	old := flagAutoPattern
	flagAutoPattern = ""
	defer func() { flagAutoPattern = old }()
	oldLabel := flagAutoLabel
	flagAutoLabel = ""
	defer func() { flagAutoLabel = oldLabel }()
	oldFailing := flagAutoFailing
	flagAutoFailing = false
	defer func() { flagAutoFailing = oldFailing }()
	oldSince := flagSince
	flagSince = "24h"
	defer func() { flagSince = oldSince }()

	var buf bytes.Buffer
	if err := runAutoLs(listingCmd(context.Background(), "auto", "ls"), &buf); err != nil {
		t.Fatalf("runAutoLs failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "climate_schedule") {
		t.Errorf("output missing automation: %q", out)
	}
	if !strings.Contains(out, "alarm_morning") {
		t.Errorf("output missing automation: %q", out)
	}
}

// --- runConfigEntries (HTTP) ---

func TestRunConfigEntries_WithEntries(t *testing.T) {
	entries := []map[string]any{
		{"entry_id": "entry1", "domain": "mqtt", "title": "MQTT Broker", "state": "loaded", "version": 1},
		{"entry_id": "entry2", "domain": "hue", "title": "Philips Hue", "state": "loaded", "version": 2},
	}
	entriesJSON, _ := json.Marshal(entries)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(entriesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagConfigDomain
	flagConfigDomain = ""
	defer func() { flagConfigDomain = old }()

	var buf bytes.Buffer
	if err := runConfigEntries(listingCmd(context.Background(), "config", "entries"), &buf); err != nil {
		t.Fatalf("runConfigEntries failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "mqtt") {
		t.Errorf("output missing 'mqtt': %q", out)
	}
	if !strings.Contains(out, "hue") {
		t.Errorf("output missing 'hue': %q", out)
	}
}

func TestRunConfigEntries_DomainFilter(t *testing.T) {
	entries := []map[string]any{
		{"entry_id": "e1", "domain": "mqtt", "title": "MQTT", "state": "loaded", "version": 1},
		{"entry_id": "e2", "domain": "hue", "title": "Hue", "state": "loaded", "version": 1},
	}
	entriesJSON, _ := json.Marshal(entries)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(entriesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagConfigDomain
	flagConfigDomain = "mqtt"
	defer func() { flagConfigDomain = old }()

	var buf bytes.Buffer
	if err := runConfigEntries(listingCmd(context.Background(), "config", "entries"), &buf); err != nil {
		t.Fatalf("runConfigEntries with filter failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "mqtt") {
		t.Errorf("output missing 'mqtt': %q", out)
	}
	if strings.Contains(out, "hue") {
		t.Errorf("output should not contain 'hue' after domain filter: %q", out)
	}
}

func TestRunConfigEntries_Empty(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[]")
		},
	})
	withFlagDir(t, ts.dir)

	old := flagConfigDomain
	flagConfigDomain = ""
	defer func() { flagConfigDomain = old }()

	var buf bytes.Buffer
	if err := runConfigEntries(listingCmd(context.Background(), "config", "entries"), &buf); err != nil {
		t.Fatalf("runConfigEntries empty failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no config entries") {
		t.Errorf("empty entries should say 'no config entries': %q", buf.String())
	}
}

// --- runConfigShow (diagnostics + options-flow fallback) ---

func configShowEntries() string {
	entries := []map[string]any{
		{"entry_id": "entry1", "domain": "myenergy", "title": "My Energy", "state": "loaded",
			"source": "user", "supports_options": true, "supports_reconfigure": false},
	}
	b, _ := json.Marshal(entries)
	return string(b)
}

func TestRunConfigShow_Diagnostics(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, configShowEntries())
		},
		"/api/diagnostics/config_entry/entry1": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"home_assistant":{"version":"2026.7"},"data":{"entry":{"data":{"price_entity":"sensor.price"},"options":{"threshold":42}}}}`)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runConfigShow(context.Background(), &buf, "entry1"); err != nil {
		t.Fatalf("runConfigShow failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "source: diagnostics") {
		t.Errorf("expected diagnostics source: %q", out)
	}
	if !strings.Contains(out, "price_entity") || !strings.Contains(out, "sensor.price") {
		t.Errorf("diagnostics config not surfaced: %q", out)
	}
	// The envelope's home_assistant block must be stripped, leaving the
	// integration's own data dump.
	if strings.Contains(out, "home_assistant") {
		t.Errorf("envelope leaked into config output: %q", out)
	}
}

// withProbeOptions sets flagConfigProbeOptions for the duration of a test.
func withProbeOptions(t *testing.T, v bool) {
	t.Helper()
	old := flagConfigProbeOptions
	flagConfigProbeOptions = v
	t.Cleanup(func() { flagConfigProbeOptions = old })
}

func TestRunConfigShow_OptionsFlowFallback(t *testing.T) {
	aborted := false
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, configShowEntries())
		},
		// No diagnostics platform for this integration.
		"/api/diagnostics/config_entry/entry1": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		},
		// Options flow start (exact path) returns a form seeded with current values.
		"/api/config/config_entries/options/flow": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"type":"form","flow_id":"flow123","handler":"entry1","step_id":"init","data_schema":[{"name":"price_entity","type":"select","default":"sensor.spot_price"},{"name":"threshold","description":{"suggested_value":42}}]}`)
		},
		// Options flow abort (subtree path) — must be hit for cleanup.
		"/api/config/config_entries/options/flow/": func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				aborted = true
			}
			w.WriteHeader(http.StatusOK)
		},
	})
	withFlagDir(t, ts.dir)
	withProbeOptions(t, true) // the fallback probe is opt-in

	var buf bytes.Buffer
	if err := runConfigShow(context.Background(), &buf, "entry1"); err != nil {
		t.Fatalf("runConfigShow failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "source: options_flow") {
		t.Errorf("expected options_flow source: %q", out)
	}
	if !strings.Contains(out, "price_entity: sensor.spot_price") {
		t.Errorf("current value from 'default' not surfaced: %q", out)
	}
	if !strings.Contains(out, "threshold: 42") {
		t.Errorf("current value from 'suggested_value' not surfaced: %q", out)
	}
	if !strings.Contains(out, "no diagnostics platform") {
		t.Errorf("note should explain the diagnostics fallback: %q", out)
	}
	if !aborted {
		t.Error("options flow was not aborted after readback")
	}
}

func TestRunConfigShow_JSON(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, configShowEntries())
		},
		"/api/diagnostics/config_entry/entry1": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"data":{"options":{"price_entity":"sensor.price"}}}`)
		},
	})
	withFlagDir(t, ts.dir)

	oldJSON := flagJSON
	flagJSON = true
	defer func() { flagJSON = oldJSON }()

	var buf bytes.Buffer
	if err := runConfigShow(context.Background(), &buf, "entry1"); err != nil {
		t.Fatalf("runConfigShow --json failed: %v", err)
	}
	var got configShowResult
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("--json output is not valid JSON: %v\n%s", err, buf.String())
	}
	if got.ConfigSource != "diagnostics" {
		t.Errorf("config_source = %q, want diagnostics", got.ConfigSource)
	}
	if got.Entry == nil || got.Entry.Domain != "myenergy" {
		t.Errorf("entry not populated in JSON: %+v", got.Entry)
	}
	if !strings.Contains(string(got.Config), "price_entity") {
		t.Errorf("config missing in JSON: %s", got.Config)
	}
}

func TestRunConfigShow_UnknownEntry(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, configShowEntries())
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	err := runConfigShow(context.Background(), &buf, "nope")
	if err == nil {
		t.Fatal("expected error for unknown entry")
	}
	if !strings.Contains(err.Error(), `no config entry matches "nope"`) {
		t.Errorf("error = %q, want the config-entry miss", err.Error())
	}
}

// Without --probe-options-flow, a 404 diagnostics must NOT trigger any
// options-flow POST (that POST is the same gated write `config options` makes),
// and the note must point at the flag.
func TestRunConfigShow_NoProbeByDefault(t *testing.T) {
	var mu sync.Mutex
	optionsPosts := 0
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, configShowEntries())
		},
		"/api/diagnostics/config_entry/entry1": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		},
		"/api/config/config_entries/options/flow": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			optionsPosts++
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"type":"form","flow_id":"flow123","handler":"entry1","step_id":"init","data_schema":[]}`)
		},
	})
	withFlagDir(t, ts.dir)
	withProbeOptions(t, false) // default: probe off

	var buf bytes.Buffer
	if err := runConfigShow(context.Background(), &buf, "entry1"); err != nil {
		t.Fatalf("runConfigShow failed: %v", err)
	}
	mu.Lock()
	posts := optionsPosts
	mu.Unlock()
	if posts != 0 {
		t.Errorf("options-flow POST count = %d, want 0 (no probe without --probe-options-flow)", posts)
	}
	out := buf.String()
	if !strings.Contains(out, "--probe-options-flow") {
		t.Errorf("note should point at --probe-options-flow: %q", out)
	}
	if strings.Contains(out, "source: options_flow") {
		t.Errorf("config source must not be options_flow without the flag: %q", out)
	}
}

// The probe must use the single-shot POST: a 5xx from the options-flow start
// yields exactly one attempt, not the retrying doPost's three.
func TestRunConfigShow_ProbeNoRetryOn5xx(t *testing.T) {
	var mu sync.Mutex
	optionsPosts := 0
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, configShowEntries())
		},
		"/api/diagnostics/config_entry/entry1": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		},
		"/api/config/config_entries/options/flow": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			optionsPosts++
			mu.Unlock()
			http.Error(w, "boom", http.StatusInternalServerError)
		},
	})
	withFlagDir(t, ts.dir)
	withProbeOptions(t, true)

	var buf bytes.Buffer
	if err := runConfigShow(context.Background(), &buf, "entry1"); err != nil {
		t.Fatalf("runConfigShow failed: %v", err)
	}
	mu.Lock()
	posts := optionsPosts
	mu.Unlock()
	if posts != 1 {
		t.Errorf("options-flow POST count = %d, want 1 (single-shot, no retry)", posts)
	}
}

// A create_entry outcome means HA persisted options and reloaded the entry; the
// probe must surface a prominent warning rather than treat it as benign, and
// still attempt the abort.
func TestRunConfigShow_ProbeCreateEntryWarning(t *testing.T) {
	aborted := false
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, configShowEntries())
		},
		"/api/diagnostics/config_entry/entry1": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		},
		"/api/config/config_entries/options/flow": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"type":"create_entry","flow_id":"flow123","handler":"entry1","result":{"entry_id":"entry1"}}`)
		},
		"/api/config/config_entries/options/flow/": func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				aborted = true
			}
			w.WriteHeader(http.StatusOK)
		},
	})
	withFlagDir(t, ts.dir)
	withProbeOptions(t, true)

	var buf bytes.Buffer
	if err := runConfigShow(context.Background(), &buf, "entry1"); err != nil {
		t.Fatalf("runConfigShow failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "WARNING") || !strings.Contains(out, "PERSISTED") {
		t.Errorf("create_entry outcome should surface a prominent warning: %q", out)
	}
	if !aborted {
		t.Error("abort should still be attempted for a create_entry outcome")
	}
}

// configShowEntriesNoOptions is like configShowEntries but the entry does NOT
// advertise options support, so the probe must refuse even a typed 404.
func configShowEntriesNoOptions() string {
	entries := []map[string]any{
		{"entry_id": "entry1", "domain": "myenergy", "title": "My Energy", "state": "loaded",
			"source": "user", "supports_options": false, "supports_reconfigure": false},
	}
	b, _ := json.Marshal(entries)
	return string(b)
}

// Even with --probe-options-flow and a typed 404, an entry that does not
// advertise options must NOT trigger the options-flow POST: starting a flow the
// integration never exposes is pointless and the probe gates on it.
func TestRunConfigShow_NoProbeWhenNoOptionsSupport(t *testing.T) {
	var mu sync.Mutex
	optionsPosts := 0
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, configShowEntriesNoOptions())
		},
		"/api/diagnostics/config_entry/entry1": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		},
		"/api/config/config_entries/options/flow": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			optionsPosts++
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"type":"form","flow_id":"flow123","handler":"entry1","step_id":"init","data_schema":[]}`)
		},
	})
	withFlagDir(t, ts.dir)
	withProbeOptions(t, true) // flag on, but the entry supports no options

	var buf bytes.Buffer
	if err := runConfigShow(context.Background(), &buf, "entry1"); err != nil {
		t.Fatalf("runConfigShow failed: %v", err)
	}
	mu.Lock()
	posts := optionsPosts
	mu.Unlock()
	if posts != 0 {
		t.Errorf("options-flow POST count = %d, want 0 (entry advertises no options)", posts)
	}
	if strings.Contains(buf.String(), "source: options_flow") {
		t.Errorf("config source must not be options_flow when the entry supports no options: %q", buf.String())
	}
}

// A non-404 diagnostics error (401/403/5xx) must NOT trigger the options-flow
// POST even with --probe-options-flow and an options-capable entry: the probe
// fires only on a typed 404 (a genuinely absent diagnostics platform), not on
// "diagnostics unavailable" for any other reason.
func TestRunConfigShow_NoProbeOnNon404(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var mu sync.Mutex
			optionsPosts := 0
			ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
				"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
					_, _ = fmt.Fprint(w, configShowEntries()) // supports_options: true
				},
				"/api/diagnostics/config_entry/entry1": func(w http.ResponseWriter, r *http.Request) {
					http.Error(w, "nope", status)
				},
				"/api/config/config_entries/options/flow": func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					optionsPosts++
					mu.Unlock()
					_, _ = fmt.Fprint(w, `{"type":"form","flow_id":"flow123","handler":"entry1","step_id":"init","data_schema":[]}`)
				},
			})
			withFlagDir(t, ts.dir)
			withProbeOptions(t, true)

			var buf bytes.Buffer
			if err := runConfigShow(context.Background(), &buf, "entry1"); err != nil {
				t.Fatalf("runConfigShow failed: %v", err)
			}
			mu.Lock()
			posts := optionsPosts
			mu.Unlock()
			if posts != 0 {
				t.Errorf("options-flow POST count = %d, want 0 (diagnostics error was %d, not a typed 404)", posts, status)
			}
			if strings.Contains(buf.String(), "source: options_flow") {
				t.Errorf("config source must not be options_flow on a non-404 diagnostics error: %q", buf.String())
			}
		})
	}
}

// The abort must fire whenever a flow_id is recoverable, even if the full flow
// response fails to parse: a parse failure does not prove no flow was created.
// Here the response carries a valid flow_id but an unparseable secondary field
// (errors as a string, not a map), so ParseFlowResult fails while flowIDOf
// still recovers the id — the cleanup DELETE must still be issued.
func TestRunConfigShow_ProbeAbortsOnParseFailure(t *testing.T) {
	aborted := false
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, configShowEntries())
		},
		"/api/diagnostics/config_entry/entry1": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		},
		// Valid flow_id, but "errors" is a string where a map is expected, so the
		// full parse fails while the flow_id is still recoverable.
		"/api/config/config_entries/options/flow": func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"type":"form","flow_id":"flow123","handler":"entry1","step_id":"init","errors":"boom","data_schema":[]}`)
		},
		"/api/config/config_entries/options/flow/": func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				aborted = true
			}
			w.WriteHeader(http.StatusOK)
		},
	})
	withFlagDir(t, ts.dir)
	withProbeOptions(t, true)

	var buf bytes.Buffer
	if err := runConfigShow(context.Background(), &buf, "entry1"); err != nil {
		t.Fatalf("runConfigShow failed: %v", err)
	}
	if !aborted {
		t.Error("abort should still fire when the flow response fails to parse but flow_id is recoverable")
	}
	if !strings.Contains(buf.String(), "could not parse options flow") {
		t.Errorf("note should report the parse failure: %q", buf.String())
	}
}

// --- runRTFM ---

func TestRunRTFM(t *testing.T) {
	var buf bytes.Buffer
	if err := runRTFM(&buf); err != nil {
		t.Fatalf("runRTFM failed: %v", err)
	}
	if buf.Len() == 0 {
		t.Error("runRTFM produced no output")
	}
}

// --- runDashSave (dry-run, no WS needed) ---

func TestRunDashSave_DryRun(t *testing.T) {
	dir := t.TempDir()
	// Write a config file
	configFile := filepath.Join(dir, "dash.json")
	if err := os.WriteFile(configFile, []byte(`{"title":"Home","views":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// The preview resolves its target now, so it needs an HA to ask. The
	// empty url_path is the default dashboard, which HA never lists — the
	// one target that is always valid without a lookup.
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []map[string]any{
			{"id": "d1", "url_path": "my-dashboard", "title": "Mine", "mode": "storage"},
		},
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashConfirm
	flagDashConfirm = false
	defer func() { flagDashConfirm = old }()
	oldFile := flagDashFile
	flagDashFile = configFile
	defer func() { flagDashFile = oldFile }()

	var buf bytes.Buffer
	if err := runDashSave(context.Background(), &buf, ""); err != nil {
		t.Fatalf("runDashSave dry-run failed: %v", err)
	}
	if !strings.Contains(buf.String(), "dry-run") {
		t.Errorf("output = %q, want 'dry-run'", buf.String())
	}

	// A url_path HA does not have must be refused, not previewed: `dash save`
	// replaces the WHOLE config, so naming the wrong target is not harmless.
	buf.Reset()
	if err := runDashSave(context.Background(), &buf, "no-such-dash"); err == nil {
		t.Errorf("dry-run planned a full-replacement save against an unknown dashboard:\n%s", buf.String())
	}
}

// --- runDashCreate (dry-run, no WS needed) ---

// TestRunDashCreate_DryRunResolvesItsInput — REWRITTEN. It used to point at a
// dead port (localhost:9999) and assert the preview succeeded anyway, which
// documented the defect as a feature: the plan was printed without reading
// --url-path's own rule ("must contain a hyphen", HA's url_slug validator) and
// without checking the path was free, so --confirm failed on input the preview
// had called fine.
func TestRunDashCreate_DryRunResolvesItsInput(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []map[string]any{
			{"id": "taken1", "url_path": "taken-dash", "title": "Taken"},
		},
	}, nil)
	withFlagDir(t, ts.dir)

	oldConfirm, oldTitle, oldPath := flagDashConfirm, flagDashTitle, flagDashURLPath
	t.Cleanup(func() { flagDashConfirm, flagDashTitle, flagDashURLPath = oldConfirm, oldTitle, oldPath })
	flagDashConfirm, flagDashTitle = false, "Test Dashboard"

	t.Run("a usable path previews", func(t *testing.T) {
		flagDashURLPath = "test-dash"
		var buf bytes.Buffer
		if err := runDashCreate(context.Background(), &buf); err != nil {
			t.Fatalf("runDashCreate dry-run failed: %v", err)
		}
		for _, want := range []string{"dry-run", "test-dash"} {
			if !strings.Contains(buf.String(), want) {
				t.Errorf("output missing %q: %q", want, buf.String())
			}
		}
	})

	t.Run("a path HA would reject is refused, not previewed", func(t *testing.T) {
		flagDashURLPath = "nohyphen"
		var buf bytes.Buffer
		if err := runDashCreate(context.Background(), &buf); err == nil {
			t.Errorf("previewed a url_path with no hyphen, which --confirm would fail on: %q", buf.String())
		}
	})

	t.Run("a path already in use is refused", func(t *testing.T) {
		flagDashURLPath = "taken-dash"
		var buf bytes.Buffer
		if err := runDashCreate(context.Background(), &buf); err == nil {
			t.Errorf("previewed a create over an existing dashboard: %q", buf.String())
		}
	})
}

// --- runDashDelete (dry-run, no WS needed) ---

func TestRunDashDelete_DryRun(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []map[string]any{
			{"id": "d1", "url_path": "my-dashboard", "title": "Mine", "mode": "storage"},
		},
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashConfirm
	flagDashConfirm = false
	defer func() { flagDashConfirm = old }()

	var buf bytes.Buffer
	if err := runDashDelete(context.Background(), &buf, "my-dashboard"); err != nil {
		t.Fatalf("runDashDelete dry-run failed: %v", err)
	}
	if !strings.Contains(buf.String(), "dry-run") {
		t.Errorf("output = %q, want 'dry-run'", buf.String())
	}
	// The title is the witness that the preview asked HA rather than echoing
	// the argument back.
	if !strings.Contains(buf.String(), "Mine") {
		t.Errorf("preview does not name the resolved dashboard: %q", buf.String())
	}

	buf.Reset()
	if err := runDashDelete(context.Background(), &buf, "no-such-dash"); err == nil {
		t.Errorf("dry-run planned a delete for a dashboard HA does not have:\n%s", buf.String())
	}
}

// --- runDashShow (WS) ---

func TestRunDashShow_WithViews(t *testing.T) {
	dashConfig := map[string]any{
		"views": []map[string]any{
			{"title": "Main", "path": "main", "type": "masonry", "cards": []any{}},
			{"title": "Energy", "path": "energy", "type": "sections", "cards": []any{}},
		},
	}
	ts := startCmdServer(t, map[string]any{
		"lovelace/config": dashConfig,
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashRaw
	flagDashRaw = false
	defer func() { flagDashRaw = old }()
	oldView := flagDashView
	flagDashView = ""
	defer func() { flagDashView = oldView }()

	var buf bytes.Buffer
	if err := runDashShow(context.Background(), &buf, ""); err != nil {
		t.Fatalf("runDashShow failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Main") {
		t.Errorf("output missing view title 'Main': %q", out)
	}
}

// --- runDashResources (WS) ---

func TestRunDashResources(t *testing.T) {
	resources := []map[string]any{
		{"id": "1", "type": "module", "url": "/local/custom.js"},
	}
	ts := startCmdServer(t, map[string]any{
		"lovelace/resources": resources,
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runDashResources(context.Background(), &buf); err != nil {
		t.Fatalf("runDashResources failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "/local/custom.js") {
		t.Errorf("output missing resource URL: %q", out)
	}
}

// --- runEntAnomalies (HTTP) ---

func TestRunEntAnomalies_NoHistory(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/history/period/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[[]]")
		},
		// The entity exists and simply has no history — the case this test is
		// about. Without a state, hactl now (correctly) refuses to report an
		// empty answer for what may be a typo.
		"/api/states/sensor.x": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"entity_id":"sensor.x","state":"1","attributes":{}}`)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagSince
	flagSince = "24h"
	defer func() { flagSince = old }()

	var buf bytes.Buffer
	if err := runEntAnomalies(context.Background(), &buf, "sensor.x"); err != nil {
		t.Fatalf("runEntAnomalies no history failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no history") {
		t.Errorf("output = %q, want 'no history'", buf.String())
	}
}

func TestRunEntAnomalies_NumericNoAnomalies(t *testing.T) {
	// Return stable numeric history — should detect no anomalies
	histData := `[[
		{"entity_id":"sensor.temp","state":"21.5","last_changed":"2026-01-01T10:00:00+00:00","attributes":{}},
		{"entity_id":"sensor.temp","state":"21.6","last_changed":"2026-01-01T11:00:00+00:00","attributes":{}},
		{"entity_id":"sensor.temp","state":"21.4","last_changed":"2026-01-01T12:00:00+00:00","attributes":{}}
	]]`

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/history/period/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, histData)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagSince
	flagSince = "24h"
	defer func() { flagSince = old }()

	var buf bytes.Buffer
	if err := runEntAnomalies(context.Background(), &buf, "sensor.temp"); err != nil {
		t.Fatalf("runEntAnomalies numeric failed: %v", err)
	}
	// 21.5/21.6/21.4 an hour apart is the boring case: no spike, no flap, no
	// gap. The command owes an explicit "nothing found" naming the entity, not
	// a bare blank and not a table with rows in it.
	out := buf.String()
	if out != "sensor.temp: no anomalies detected\n" {
		t.Errorf("output = %q, want %q", out, "sensor.temp: no anomalies detected\n")
	}
}

// --- runEntHistAttr (HTTP) ---

func TestRunEntHistAttr_WithData(t *testing.T) { //nolint:dupl
	histData := `[[
		{"entity_id":"light.kitchen","state":"on","last_changed":"2026-01-01T10:00:00+00:00","attributes":{"brightness":200}},
		{"entity_id":"light.kitchen","state":"on","last_changed":"2026-01-01T11:00:00+00:00","attributes":{"brightness":255}}
	]]`

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/history/period/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, histData)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagSince
	flagSince = "24h"
	defer func() { flagSince = old }()
	oldAttr := flagEntAttr
	flagEntAttr = "brightness"
	defer func() { flagEntAttr = oldAttr }()
	oldResample := flagEntResample
	flagEntResample = ""
	defer func() { flagEntResample = oldResample }()

	var buf bytes.Buffer
	// Call runEntHist which branches to runEntHistAttr when flagEntAttr is set
	if err := runEntHist(context.Background(), &buf, io.Discard, "light.kitchen"); err != nil {
		t.Fatalf("runEntHist with attr failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "brightness") {
		t.Errorf("output missing attr name: %q", out)
	}
}

// --- runEntSetLabel (WS) ---

func TestRunEntSetLabel(t *testing.T) {
	// WS: EntityRegistryList + EntityRegistryUpdate
	ts := startCmdServer(t, map[string]any{
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "sensor.temp", "labels": []string{}},
		},
		"config/label_registry/list": []map[string]any{
			{"label_id": "energy", "name": "Energy"},
		},
		"config/entity_registry/update": map[string]any{"entity_id": "sensor.temp"},
	}, nil)
	withFlagDir(t, ts.dir)
	oldConfirm := flagEntConfirm
	flagEntConfirm = true
	defer func() { flagEntConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runEntSetLabel(context.Background(), &buf, "sensor.temp", []string{"energy"}); err != nil {
		t.Fatalf("runEntSetLabel failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "sensor.temp") {
		t.Errorf("output missing entity: %q", out)
	}
}

// TestRunEntSetLabel_DryRun verifies the default (no --confirm) previews the
// merged label set and sends no registry update.
func TestRunEntSetLabel_DryRun(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "sensor.temp", "labels": []string{}},
		},
		"config/label_registry/list": []map[string]any{
			{"label_id": "energy", "name": "Energy"},
		},
		"config/entity_registry/update": map[string]any{"entity_id": "sensor.temp"},
	}, nil)
	withFlagDir(t, ts.dir)
	oldConfirm := flagEntConfirm
	flagEntConfirm = false
	defer func() { flagEntConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runEntSetLabel(context.Background(), &buf, "sensor.temp", []string{"energy"}); err != nil {
		t.Fatalf("runEntSetLabel dry-run failed: %v", err)
	}
	if !strings.Contains(buf.String(), "dry-run") {
		t.Errorf("output missing dry-run marker: %q", buf.String())
	}
	if got := ts.commandCount("config/entity_registry/update"); got != 0 {
		t.Fatalf("dry-run sent %d entity registry updates, want 0", got)
	}
}

// --- runEntSetArea (WS) ---

func TestRunEntSetArea(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"config/area_registry/list": []map[string]any{
			{"area_id": "kitchen_id", "name": "Kitchen"},
		},
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "light.kitchen", "area_id": "old_area"},
		},
	}, nil)
	withFlagDir(t, ts.dir)
	oldConfirm := flagEntConfirm
	flagEntConfirm = false
	defer func() { flagEntConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runEntSetArea(context.Background(), &buf, "light.kitchen", "Kitchen"); err != nil {
		t.Fatalf("runEntSetArea failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "light.kitchen") {
		t.Errorf("output missing entity: %q", out)
	}
	if !strings.Contains(out, "dry-run") {
		t.Errorf("output missing dry-run marker: %q", out)
	}
	if got := ts.commandCount("config/entity_registry/update"); got != 0 {
		t.Fatalf("dry-run sent %d entity registry updates, want 0", got)
	}
}

func TestRunEntSetArea_ConfirmWritesOnce(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"config/area_registry/list": []map[string]any{
			{"area_id": "kitchen_id", "name": "Kitchen"},
		},
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "light.kitchen", "area_id": "old_area"},
		},
		"config/entity_registry/update": map[string]any{"entity_id": "light.kitchen"},
	}, nil)
	withFlagDir(t, ts.dir)
	oldConfirm := flagEntConfirm
	flagEntConfirm = true
	defer func() { flagEntConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runEntSetArea(context.Background(), &buf, "light.kitchen", "Kitchen"); err != nil {
		t.Fatalf("runEntSetArea --confirm failed: %v", err)
	}
	if got := ts.commandCount("config/entity_registry/update"); got != 1 {
		t.Fatalf("confirm sent %d entity registry updates, want 1", got)
	}
	out := buf.String()
	if !strings.Contains(out, "area set to kitchen_id") {
		t.Errorf("output missing confirmed area: %q", out)
	}
}

// --- runDeviceLs / runDeviceShow (WS) ---

func TestRunDeviceLs(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"config/device_registry/list": []map[string]any{
			{
				"id": "dev_heat", "name": "Heat Pump", "area_id": "basement",
				"manufacturer": "Summt", "model": "HP1", "labels": []string{"heat_pump"},
			},
			{
				"id": "dev_light", "name": "Kitchen Light", "area_id": "kitchen",
				"labels": []string{},
			},
		},
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "sensor.heat_temp", "device_id": "dev_heat"},
			{"entity_id": "climate.heat_pump", "device_id": "dev_heat"},
			{"entity_id": "light.kitchen", "device_id": "dev_light"},
		},
		"config/area_registry/list": []map[string]any{
			{"area_id": "basement", "name": "Basement"},
			{"area_id": "kitchen", "name": "Kitchen"},
		},
		"config/label_registry/list": []map[string]any{
			{"label_id": "heat_pump", "name": "Heat Pump"},
		},
	}, nil)
	withFlagDir(t, ts.dir)
	oldLabel := flagDeviceLabel
	flagDeviceLabel = "heat"
	defer func() { flagDeviceLabel = oldLabel }()

	var buf bytes.Buffer
	if err := runDeviceLs(listingCmd(context.Background(), "device", "ls"), &buf); err != nil {
		t.Fatalf("runDeviceLs failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "dev_heat") || !strings.Contains(out, "Heat Pump") {
		t.Errorf("output missing heat pump device: %q", out)
	}
	if strings.Contains(out, "dev_light") {
		t.Errorf("label filter should exclude dev_light: %q", out)
	}
	if !strings.Contains(out, "2") {
		t.Errorf("output missing entity count: %q", out)
	}
}

func TestRunDeviceShow(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"config/device_registry/list": []map[string]any{
			{"id": "dev_heat", "name": "Heat Pump", "area_id": "basement", "labels": []string{"heat_pump"}},
		},
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "sensor.heat_temp", "device_id": "dev_heat", "area_id": "basement", "platform": "mqtt"},
			{"entity_id": "climate.heat_pump", "device_id": "dev_heat", "area_id": "basement", "platform": "mqtt"},
		},
		"config/area_registry/list": []map[string]any{
			{"area_id": "basement", "name": "Basement"},
		},
		"config/label_registry/list": []map[string]any{
			{"label_id": "heat_pump", "name": "Heat Pump"},
		},
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runDeviceShow(context.Background(), &buf, "Heat Pump"); err != nil {
		t.Fatalf("runDeviceShow failed: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"device_id: dev_heat", "sensor.heat_temp", "climate.heat_pump", "Basement"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q: %q", want, out)
		}
	}
}

// TestRunDeviceShowIdentifiers — D-293: device show prints the device's
// identifiers, so a ZHA device's IEEE address (what zha.remove takes) is
// visible, in text and JSON; a device without any says none / [].
func TestRunDeviceShowIdentifiers(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"config/device_registry/list": []map[string]any{
			{"id": "zbulb", "name": "Zigbee bulb", "labels": []string{},
				"identifiers": [][]string{{"zha", "00:0d:6f:00:0a:90:69:e8"}, {"other", "x1"}}},
			{"id": "bare", "name": "Bare", "labels": []string{}},
		},
		"config/entity_registry/list": []map[string]any{},
		"config/area_registry/list":   []map[string]any{},
		"config/label_registry/list":  []map[string]any{},
	}, nil)
	withFlagDir(t, ts.dir)
	oldJSON := flagJSON
	t.Cleanup(func() { flagJSON = oldJSON })

	for ref, want := range map[string]string{
		"zbulb": "identifiers: other x1, zha 00:0d:6f:00:0a:90:69:e8\n",
		"bare":  "identifiers: none\n",
	} {
		flagJSON = false
		var buf bytes.Buffer
		if err := runDeviceShow(context.Background(), &buf, ref); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), want) {
			t.Errorf("%s: text missing %q:\n%s", ref, want, buf.String())
		}
	}
	flagJSON = true
	for ref, want := range map[string]string{
		"zbulb": `[["zha","00:0d:6f:00:0a:90:69:e8"],["other","x1"]]`,
		"bare":  `[]`,
	} {
		var buf bytes.Buffer
		if err := runDeviceShow(context.Background(), &buf, ref); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(m["identifiers"]); string(got) != want {
			t.Errorf("%s: identifiers = %s, want %s", ref, got, want)
		}
	}
}

// --- runConfigFlowStart (HTTP) ---

func TestRunConfigFlowStart(t *testing.T) {
	flowResponse := `{"flow_id":"f1","type":"abort","step_id":"","handler":"mqtt","reason":"single_instance_allowed"}`
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/flow": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, flowResponse)
		},
	})
	withFlagDir(t, ts.dir)
	oldConfirm := flagConfigConfirm
	flagConfigConfirm = true
	defer func() { flagConfigConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runConfigFlowStart(context.Background(), &buf, "mqtt"); err != nil {
		t.Fatalf("runConfigFlowStart failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "f1") {
		t.Errorf("output missing flow_id: %q", out)
	}
}

// A flow-start dry run must resolve the domain against HA's config-flow handler
// list (GET /api/config/config_entries/flow_handlers) — the authority on what a
// confirmed StartConfigFlow accepts — not manifest/list, which reports only
// *loaded* integrations and so rejected every not-yet-configured integration,
// the whole reason to start a flow. Reverting the resolver to manifest/list
// leaves the empty WS stub answering "unknown command manifest/list", which
// turns the met_eireann preview red — the mutation check for this fix.
func TestRunConfigFlowStart_DryRunResolvesViaFlowHandlers(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/flow_handlers": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `["met_eireann","mqtt"]`)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagConfigConfirm
	flagConfigConfirm = false
	defer func() { flagConfigConfirm = old }()

	// met_eireann is not loaded (no manifest, no config entry) but has a config
	// flow — the dry run must preview it, not error.
	var buf bytes.Buffer
	if err := runConfigFlowStart(context.Background(), &buf, "met_eireann"); err != nil {
		t.Fatalf("dry-run flow-start for a flow-capable but unloaded domain must preview, got: %v", err)
	}
	if out := buf.String(); !strings.Contains(out, "met_eireann") || !strings.Contains(out, "dry-run") {
		t.Errorf("preview missing domain or dry-run marker: %q", out)
	}

	// A domain with no config flow must be refused, exactly where --confirm 404s.
	buf.Reset()
	err := runConfigFlowStart(context.Background(), &buf, "no_such_domain")
	if err == nil {
		t.Fatal("dry-run flow-start for a domain with no config flow must error")
	}
	if !strings.Contains(err.Error(), "no config flow for domain") {
		t.Errorf("unexpected error: %v", err)
	}
}

// --- runConfigFlowInspect (HTTP) ---

func TestRunConfigFlowInspect(t *testing.T) {
	flowResponse := `{"flow_id":"f1","type":"form","step_id":"init","handler":"mqtt","data_schema":[{"name":"broker","required":true,"type":"string"}]}`
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/flow/f1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, flowResponse)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagFlowOptions
	flagFlowOptions = false
	defer func() { flagFlowOptions = old }()

	var buf bytes.Buffer
	if err := runConfigFlowInspect(context.Background(), &buf, "f1"); err != nil {
		t.Fatalf("runConfigFlowInspect failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "f1") {
		t.Errorf("output missing flow_id: %q", out)
	}
	if !strings.Contains(out, "broker") {
		t.Errorf("output missing schema field: %q", out)
	}
}

// --- runTplEval (HTTP) ---

func TestRunTplEval_Basic(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/template": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprint(w, "42.5")
		},
	})
	withFlagDir(t, ts.dir)

	old := flagTplFile
	flagTplFile = ""
	defer func() { flagTplFile = old }()

	var buf bytes.Buffer
	buf.Reset()
	rootCmd.SetOut(&buf)
	rootCmd.SetArgs([]string{"tpl", "eval", "{{ states('sensor.x') }}", "--dir", ts.dir})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("tpl eval failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "42.5") {
		t.Errorf("output missing template result: %q", out)
	}
}

// --- runDashSave (confirm=true, WS) ---

func TestRunDashSave_Confirm(t *testing.T) {
	dir := t.TempDir()
	configFile := filepath.Join(dir, "dash.json")
	if err := os.WriteFile(configFile, []byte(`{"views":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []any{},
		"lovelace/config/save":     nil,
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashConfirm
	flagDashConfirm = true
	defer func() { flagDashConfirm = old }()
	oldFile := flagDashFile
	flagDashFile = configFile
	defer func() { flagDashFile = oldFile }()

	var buf bytes.Buffer
	if err := runDashSave(context.Background(), &buf, ""); err != nil {
		t.Fatalf("runDashSave confirm failed: %v", err)
	}
	if !strings.Contains(buf.String(), "saved") {
		t.Errorf("output = %q, want 'saved'", buf.String())
	}
}

// --- runCCShow (HTTP) ---

func TestRunCCShow_NotFound(t *testing.T) {
	states := []map[string]any{
		{"entity_id": "sensor.temp", "state": "21.5"},
	}
	statesJSON, _ := json.Marshal(states)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	err := runCCShow(context.Background(), &buf, "nonexistent_component")
	if err == nil {
		t.Fatal("expected error for not-found component, got nil")
	}
	if !strings.Contains(err.Error(), "no custom component matches") {
		t.Errorf("error = %q, want the custom-component miss", err.Error())
	}
}

// --- runCCLogs (WS+HTTP fallback) ---

// TestRunCCLogs_HTTPFallback proves `cc logs <component>` renders that
// component's records from the REST fallback, and only that component's.
//
// The fixture carries a second component so the filter has something to
// exclude; with the single hacs line the old test used, "no log entries for
// hacs" and a correct answer produced the same nil error and nobody looked.
func TestRunCCLogs_HTTPFallback(t *testing.T) {
	ts := startErrorLogServer(t)
	withFlagDir(t, ts.dir)
	withCCLogsUnique(t, false)

	var buf bytes.Buffer
	if err := runCCLogs(context.Background(), &buf, "alpha", false); err != nil {
		t.Fatalf("runCCLogs HTTP fallback failed: %v", err)
	}
	out := buf.String()
	if got := strings.Count(out, "connection refused"); got != 2 {
		t.Errorf("cc logs alpha rendered %d of alpha's 2 records:\n%s", got, out)
	}
	if strings.Contains(out, "beta") || strings.Contains(out, "slow response") {
		t.Errorf("cc logs alpha included beta's record:\n%s", out)
	}
}

// withCCLogsUnique sets flagCCLogsUnique for one test and restores it.
func withCCLogsUnique(t *testing.T, unique bool) {
	t.Helper()
	old := flagCCLogsUnique
	flagCCLogsUnique = unique
	t.Cleanup(func() { flagCCLogsUnique = old })
}

// --- runRollback (HTTP) ---

func TestRunRollback_WithBackup(t *testing.T) {
	handlers, written := withCompanionEntry(t, "alias: Current\ntrigger: []\ncondition: []\naction: []\n")
	ts := startCmdServer(t, map[string]any{}, handlers)
	pointAtCompanion(t, ts)
	withFlagDir(t, ts.dir)

	// Create backup dir in the flagDir
	backupDir := filepath.Join(ts.dir, "backups")
	if err := os.MkdirAll(backupDir, 0o750); err != nil {
		t.Fatal(err)
	}
	backupFile := filepath.Join(backupDir, "2026-01-01T09-00-00_test_auto.yaml")
	if err := os.WriteFile(backupFile, []byte("id: test_auto\nalias: Backup\ntrigger: []\ncondition: []\naction: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	oldConfirm := flagRollbackConfirm
	flagRollbackConfirm = true
	defer func() { flagRollbackConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runRollback(context.Background(), &buf, "test_auto"); err != nil {
		t.Fatalf("runRollback failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "rolled back") {
		t.Errorf("output missing 'rolled back': %q", out)
	}
	// An undo restores what was taken: the backup's own bytes go back, not a
	// re-serialization of them.
	if want := "id: test_auto\nalias: Backup\ntrigger: []\ncondition: []\naction: []\n"; *written != want {
		t.Errorf("rollback wrote %q, want the backup file verbatim %q", *written, want)
	}
}

// TestRunRollback_DryRun verifies the default (no --confirm) previews the
// backup that would be restored and does not write to HA.
func TestRunRollback_DryRun(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/automation/config/test_auto": func(w http.ResponseWriter, r *http.Request) {
			t.Error("dry-run must not write automation config")
		},
	})
	withFlagDir(t, ts.dir)

	backupDir := filepath.Join(ts.dir, "backups")
	if err := os.MkdirAll(backupDir, 0o750); err != nil {
		t.Fatal(err)
	}
	backupFile := filepath.Join(backupDir, "2026-01-01T09-00-00_test_auto.yaml")
	if err := os.WriteFile(backupFile, []byte("id: test_auto\nalias: Backup\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	oldConfirm := flagRollbackConfirm
	flagRollbackConfirm = false
	defer func() { flagRollbackConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runRollback(context.Background(), &buf, "test_auto"); err != nil {
		t.Fatalf("runRollback dry-run failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "dry-run") {
		t.Errorf("output missing dry-run marker: %q", out)
	}
	if !strings.Contains(out, "test_auto") {
		t.Errorf("output missing backup preview: %q", out)
	}
}

// --- runLogShow (uses config + cache/ids registry) ---

func TestRunLogShow_NotFound(t *testing.T) {
	dir := t.TempDir()
	envContent := "HA_URL=http://localhost:9999\nHA_TOKEN=tok\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, dir)

	var buf bytes.Buffer
	err := runLogShow(context.Background(), &buf, "nonexistent_id")
	if err == nil {
		t.Fatal("expected error for nonexistent ID, got nil")
	}
}

// logShowFixture writes a .env and pre-populates the ids registry with one
// "log:" entry, returning the dir and the minted short ID.
func logShowFixture(t *testing.T, logKey string) (dir, shortID string) {
	t.Helper()
	dir = t.TempDir()
	envContent := "HA_URL=http://localhost:9999\nHA_TOKEN=tok\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	idsPath := filepath.Join(dir, "cache", "ids.json")
	reg := ids.NewRegistry(idsPath)
	shortID = reg.GetOrCreate("log", logKey)
	if err := reg.Save(); err != nil {
		t.Fatalf("saving ids registry: %v", err)
	}
	return dir, shortID
}

func TestRunLogShow_Found(t *testing.T) {
	dir, shortID := logShowFixture(t, "2026-01-01 10:00:00.000|homeassistant.components.zha|Failed to connect")
	withFlagDir(t, dir)

	var buf bytes.Buffer
	if err := runLogShow(context.Background(), &buf, shortID); err != nil {
		t.Fatalf("runLogShow found failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "homeassistant.components.zha") {
		t.Errorf("output missing component: %q", out)
	}
	if !strings.Contains(out, "Failed to connect") {
		t.Errorf("output missing message: %q", out)
	}
}

func TestRunLogShow_JSON(t *testing.T) {
	dir, shortID := logShowFixture(t, "2026-01-01 10:00:00.000|homeassistant.components.zha|Failed to connect")
	withFlagDir(t, dir)

	oldJSON := flagJSON
	flagJSON = true
	defer func() { flagJSON = oldJSON }()

	var buf bytes.Buffer
	if err := runLogShow(context.Background(), &buf, shortID); err != nil {
		t.Fatalf("runLogShow --json failed: %v", err)
	}
	var got struct {
		ID        string `json:"id"`
		Timestamp string `json:"timestamp"`
		Component string `json:"component"`
		Message   string `json:"message"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("output not valid JSON: %v\n%s", err, buf.String())
	}
	if got.ID != shortID {
		t.Errorf("id = %q, want %q", got.ID, shortID)
	}
	if got.Component != "homeassistant.components.zha" {
		t.Errorf("component = %q, want 'homeassistant.components.zha'", got.Component)
	}
	if got.Message != "Failed to connect" {
		t.Errorf("message = %q, want 'Failed to connect'", got.Message)
	}
}

// TestRunLogShow_RejectsForeignNamespace is the direct defect regression:
// pkg/ids.Registry.Resolve doesn't check which prefix minted an ID, so
// without an explicit "log:" prefix check, an "anom:" ID (key shape
// "entity_id|type|start_time" — the same pipe-delimited 3-part shape as a log
// key) would resolve cleanly and print entity_id as "timestamp", type as
// "component", and start_time as "message": fabricated fields lifted from an
// unrelated record.
func TestRunLogShow_RejectsForeignNamespace(t *testing.T) {
	dir := t.TempDir()
	envContent := "HA_URL=http://localhost:9999\nHA_TOKEN=tok\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, dir)

	idsPath := filepath.Join(dir, "cache", "ids.json")
	reg := ids.NewRegistry(idsPath)
	anomID := reg.GetOrCreate("anom", "sensor.temp|stuck|2026-01-01T00:00:00Z")
	if err := reg.Save(); err != nil {
		t.Fatalf("saving ids registry: %v", err)
	}

	var buf bytes.Buffer
	err := runLogShow(context.Background(), &buf, anomID)
	if err == nil {
		t.Fatalf("runLogShow accepted a foreign-namespace (anom:) ID and printed: %q", buf.String())
	}
}

// --- runCCShow --json ---

func TestRunCCShow_JSON(t *testing.T) {
	states := []map[string]any{
		{
			"entity_id": "update.hacs_update",
			"state":     "off",
			"attributes": map[string]any{
				"installed_version": "1.32.0",
				"title":             "HACS",
			},
		},
	}
	statesJSON, _ := json.Marshal(states)

	manifests := []map[string]any{
		{"domain": "hacs_update", "name": "HACS Update", "is_built_in": false},
	}

	ts := startCmdServer(t, map[string]any{
		"manifest/list": manifests,
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "update.hacs_update", "platform": "hacs_update", "unique_id": "u1"},
		},
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	oldJSON := flagJSON
	flagJSON = true
	defer func() { flagJSON = oldJSON }()

	var buf bytes.Buffer
	if err := runCCShow(context.Background(), &buf, "hacs_update"); err != nil {
		t.Fatalf("runCCShow --json failed: %v", err)
	}
	var got struct {
		Domain      string   `json:"domain"`
		Name        string   `json:"name"`
		Version     string   `json:"version"`
		IsBuiltIn   bool     `json:"is_built_in"`
		EntityCount int      `json:"entity_count"`
		EntityIDs   []string `json:"entity_ids"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("output not valid JSON: %v\n%s", err, buf.String())
	}
	if got.Domain != "hacs_update" {
		t.Errorf("domain = %q, want 'hacs_update'", got.Domain)
	}
	if got.Version != "1.32.0" {
		t.Errorf("version = %q, want '1.32.0'", got.Version)
	}
	if got.IsBuiltIn {
		t.Errorf("is_built_in = true, want false (it was only returned because manifest/list said non-built-in)")
	}
}

// TestRunCCShow_ReconcilesWithTheRegistry is the second half of finding #15,
// and it exists because the live oracle owed for the first half turned it up.
//
// Comparing `cc show` against the entity registry for all fourteen custom
// components on the reference instance: eleven agree exactly (ovms 467,
// powercalc 218) and three do not — dwd_weather 19 against 75, hacs 19 against
// 38, homematicip_local 159 against 402. Every entity in every difference is
// DISABLED, and across all 5524 registry rows on that instance there is not one
// that lacks a live state for any other reason.
//
// So the live-state filter never did what its comment said ("a stale registry
// row for a removed device does not inflate the answer"); what it removed was
// entities the integration owns and somebody turned off, silently, up to 60% of
// them. Both counts are reported now, which is H-11: a count reconciles with
// the count its source reported.
func TestRunCCShow_ReconcilesWithTheRegistry(t *testing.T) {
	states := []map[string]any{
		{"entity_id": "sensor.watch_alpha", "state": "1", "attributes": map[string]any{}},
		{"entity_id": "sensor.watch_beta", "state": "2", "attributes": map[string]any{}},
	}
	statesJSON, _ := json.Marshal(states)

	ts := startCmdServer(t, map[string]any{
		"manifest/list": []map[string]any{
			{"domain": "shapewatch", "name": "Shape Watch", "is_built_in": false},
		},
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "sensor.watch_alpha", "platform": "shapewatch", "unique_id": "a"},
			{"entity_id": "sensor.watch_beta", "platform": "shapewatch", "unique_id": "b"},
			// Owned by the integration, disabled by it, so HA holds no state.
			{"entity_id": "sensor.watch_gamma", "platform": "shapewatch", "unique_id": "c",
				"disabled_by": "integration"},
			// Owned by the integration, disabled by the user.
			{"entity_id": "sensor.watch_delta", "platform": "shapewatch", "unique_id": "d",
				"disabled_by": "user"},
			// A different integration's entity in the same entity domain: the
			// control that keeps the join honest.
			{"entity_id": "sensor.somebody_else", "platform": "other", "unique_id": "e"},
		},
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	oldJSON := flagJSON
	flagJSON = true
	defer func() { flagJSON = oldJSON }()

	var buf bytes.Buffer
	if err := runCCShow(context.Background(), &buf, "shapewatch"); err != nil {
		t.Fatalf("runCCShow --json failed: %v", err)
	}
	var got struct {
		EntityCount       int      `json:"entity_count"`
		EntityIDs         []string `json:"entity_ids"`
		DisabledCount     int      `json:"disabled_count"`
		DisabledEntityIDs []string `json:"disabled_entity_ids"`
		RegistryCount     int      `json:"registry_count"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("output not valid JSON: %v\n%s", err, buf.String())
	}

	if got.EntityCount != 2 {
		t.Errorf("entity_count = %d, want 2 (the entities HA holds a state for)", got.EntityCount)
	}
	if got.DisabledCount != 2 {
		t.Errorf("disabled_count = %d, want 2 — a disabled entity is owned by the integration "+
			"and was being subtracted with nothing naming it", got.DisabledCount)
	}
	if got.RegistryCount != 4 {
		t.Errorf("registry_count = %d, want 4 — the count the registry itself reports for this "+
			"platform, which is what the other two have to reconcile against (H-11)", got.RegistryCount)
	}
	for _, id := range got.EntityIDs {
		if strings.Contains(id, "somebody_else") {
			t.Errorf("entity_ids carries %q, owned by another integration", id)
		}
	}
	if len(got.DisabledEntityIDs) != 2 {
		t.Errorf("disabled_entity_ids = %v, want both disabled entities named — a count a caller "+
			"cannot expand into ids is a number they have to take on trust", got.DisabledEntityIDs)
	}
}

// TestRunCCShow_StaleRegistryRowIsVisibleNotSubtracted — a registry row that is
// neither live nor disabled is the case the old filter SAID it was handling. It
// is counted in registry_count and named nowhere else, so the three numbers stop
// adding up and say so, instead of the row being quietly removed.
func TestRunCCShow_StaleRegistryRowIsVisibleNotSubtracted(t *testing.T) {
	states := []map[string]any{
		{"entity_id": "sensor.watch_alpha", "state": "1", "attributes": map[string]any{}},
	}
	statesJSON, _ := json.Marshal(states)

	ts := startCmdServer(t, map[string]any{
		"manifest/list": []map[string]any{
			{"domain": "shapewatch", "name": "Shape Watch", "is_built_in": false},
		},
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "sensor.watch_alpha", "platform": "shapewatch", "unique_id": "a"},
			{"entity_id": "sensor.watch_ghost", "platform": "shapewatch", "unique_id": "g"},
		},
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	oldJSON := flagJSON
	flagJSON = true
	defer func() { flagJSON = oldJSON }()

	var buf bytes.Buffer
	if err := runCCShow(context.Background(), &buf, "shapewatch"); err != nil {
		t.Fatalf("runCCShow --json failed: %v", err)
	}
	var got struct {
		EntityCount   int `json:"entity_count"`
		DisabledCount int `json:"disabled_count"`
		RegistryCount int `json:"registry_count"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("output not valid JSON: %v\n%s", err, buf.String())
	}
	if got.EntityCount != 1 || got.DisabledCount != 0 || got.RegistryCount != 2 {
		t.Errorf("entity_count=%d disabled_count=%d registry_count=%d; want 1/0/2 — "+
			"the stale row is in the registry total and in neither list, which is how it stays "+
			"visible", got.EntityCount, got.DisabledCount, got.RegistryCount)
	}
}

// --- formatSyncAge additional cases ---

func TestFormatSyncAge_Recent(t *testing.T) {
	// 30 seconds ago
	t0 := time.Now().Add(-30 * time.Second).UTC().Format(time.RFC3339)
	got := formatSyncAge(t0)
	if got != "just now" {
		t.Errorf("formatSyncAge(30s ago) = %q, want 'just now'", got)
	}
}

func TestFormatSyncAge_Minutes(t *testing.T) {
	// 5 minutes ago
	t0 := time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339)
	got := formatSyncAge(t0)
	if !strings.HasSuffix(got, "m ago") {
		t.Errorf("formatSyncAge(5m ago) = %q, want '5m ago'", got)
	}
}

func TestFormatSyncAge_Hours(t *testing.T) {
	// 2 hours ago
	t0 := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	got := formatSyncAge(t0)
	if !strings.HasSuffix(got, "h ago") {
		t.Errorf("formatSyncAge(2h ago) = %q, want '2h ago'", got)
	}
}

func TestFormatSyncAge_Days(t *testing.T) {
	// 3 days ago
	t0 := time.Now().Add(-3 * 24 * time.Hour).UTC().Format(time.RFC3339)
	got := formatSyncAge(t0)
	if !strings.HasSuffix(got, "d ago") {
		t.Errorf("formatSyncAge(3d ago) = %q, want '3d ago'", got)
	}
}

// --- runTraceShow (WS) ---

func TestRunTraceShow_DirectKey(t *testing.T) {
	// Real trace/get wire shape: metadata at the top level, step map under "trace".
	traceJSON := `{"run_id":"run-001","domain":"automation","item_id":"climate_schedule","timestamp":{"start":"2026-01-01T10:00:00Z"},"script_execution":"finished","last_step":"action/0","trace":{"action/0":[{"path":"action/0","timestamp":"2026-01-01T10:00:01Z"}]}}`

	ts := startCmdServer(t, map[string]any{
		"trace/get": json.RawMessage(traceJSON),
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagFull
	flagFull = false
	defer func() { flagFull = old }()

	var buf bytes.Buffer
	if err := runTraceShow(context.Background(), &buf, "automation.climate_schedule/run-001"); err != nil {
		t.Fatalf("runTraceShow failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "climate_schedule") {
		t.Errorf("output missing automation ID: %q", out)
	}
}

// --- resolveTraceID ---

func idsRegistry(path string) *ids.Registry {
	return ids.NewRegistry(path)
}

func TestResolveTraceID_DirectKey(t *testing.T) {
	idsPath := filepath.Join(t.TempDir(), "ids.json")
	reg := idsRegistry(idsPath)

	domain, itemID, runID, err := resolveTraceID(reg, "automation.test_auto/run-001")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if domain != "automation" {
		t.Errorf("domain = %q, want 'automation'", domain)
	}
	if itemID != "test_auto" {
		t.Errorf("itemID = %q, want 'test_auto'", itemID)
	}
	if runID != "run-001" {
		t.Errorf("runID = %q, want 'run-001'", runID)
	}
}

// TestResolveTraceID_NeitherAddressForm was TestResolveTraceID_InvalidFormat,
// and the rename is the fix (#66): "invalid_format" is not invalid, it is an
// automation reference, and calling it malformed is what made `trace show
// 24v_booster_schalten` refuse an identifier the manual promises it accepts.
// The assertion is now on the SENTINEL rather than on "an error", because the
// caller branches on it.
func TestResolveTraceID_NeitherAddressForm(t *testing.T) {
	idsPath := filepath.Join(t.TempDir(), "ids.json")
	reg := idsRegistry(idsPath)

	_, _, _, err := resolveTraceID(reg, "invalid_format") //nolint:dogsled
	if !errors.Is(err, errNotATraceReference) {
		t.Fatalf("resolveTraceID = %v, want errNotATraceReference", err)
	}
}

// --- RunWithOutput (integration-level) ---

func TestRunWithOutput_Version(t *testing.T) {
	dir := t.TempDir()
	envContent := "HA_URL=http://localhost:9999\nHA_TOKEN=tok\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := RunWithOutput([]string{"hactl", "version"}, &buf); err != nil {
		t.Fatalf("RunWithOutput(version) failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "hactl") {
		t.Errorf("output missing 'hactl': %q", out)
	}
}

// --- runHelperLs (companion via .env COMPANION_URL) ---

func TestRunHelperLs_WithCompanion(t *testing.T) {
	// Start a companion mock HTTP server
	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"status":"ok","version":"1.0.0"}`)
		case "/v1/config/helpers":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"helpers":[{"id":"guest_mode","name":"Guest Mode","domain":"input_boolean"}]}`)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer companionSrv.Close()

	// Start HA mock server
	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer haSrv.Close()

	// Create env dir with both HA_URL and COMPANION_URL
	envDir := t.TempDir()
	envContent := fmt.Sprintf("HA_URL=%s\nHA_TOKEN=tok\nCOMPANION_URL=%s\n", haSrv.URL, companionSrv.URL)
	if err := os.WriteFile(filepath.Join(envDir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, envDir)

	old := flagHelperDomain
	flagHelperDomain = ""
	defer func() { flagHelperDomain = old }()

	var buf bytes.Buffer
	if err := runHelperLs(listingCmd(context.Background(), "helper", "ls"), &buf); err != nil {
		t.Fatalf("runHelperLs failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "guest_mode") {
		t.Errorf("output missing helper: %q", out)
	}
}

func TestRunHelperLs_Empty(t *testing.T) {
	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"helpers":[]}`)
	}))
	defer companionSrv.Close()

	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer haSrv.Close()

	envDir := t.TempDir()
	envContent := fmt.Sprintf("HA_URL=%s\nHA_TOKEN=tok\nCOMPANION_URL=%s\n", haSrv.URL, companionSrv.URL)
	if err := os.WriteFile(filepath.Join(envDir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, envDir)

	old := flagHelperDomain
	flagHelperDomain = ""
	defer func() { flagHelperDomain = old }()

	var buf bytes.Buffer
	if err := runHelperLs(listingCmd(context.Background(), "helper", "ls"), &buf); err != nil {
		t.Fatalf("runHelperLs empty failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no helpers") {
		t.Errorf("empty should say 'no helpers': %q", buf.String())
	}
}

// --- runHelperShow (companion) ---

func TestRunHelperShow_Found(t *testing.T) {
	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/config/helpers":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"helpers":[{"id":"guest_mode","name":"Guest Mode","domain":"input_boolean"}]}`)
		case "/v1/config/helper":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"id":"guest_mode","domain":"input_boolean","content":"guest_mode:\n  name: Guest Mode\n"}`)
		}
	}))
	defer companionSrv.Close()

	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer haSrv.Close()

	envDir := t.TempDir()
	envContent := fmt.Sprintf("HA_URL=%s\nHA_TOKEN=tok\nCOMPANION_URL=%s\n", haSrv.URL, companionSrv.URL)
	if err := os.WriteFile(filepath.Join(envDir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, envDir)

	var buf bytes.Buffer
	if err := runHelperShow(context.Background(), &buf, "guest_mode"); err != nil {
		t.Fatalf("runHelperShow failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "guest_mode") {
		t.Errorf("output missing helper ID: %q", out)
	}
}

// --- runScriptRun (HTTP) ---

func TestRunScriptRun_Success(t *testing.T) {
	stateData := map[string]any{
		"entity_id": "script.welcome_home", "state": "off",
	}
	stateJSON, _ := json.Marshal(stateData)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states/script.welcome_home": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(stateJSON)
		},
		"/api/services/script/turn_on": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, `{}`)
		},
	})
	withFlagDir(t, ts.dir)
	oldConfirm := flagScriptConfirm
	flagScriptConfirm = true
	defer func() { flagScriptConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runScriptRun(context.Background(), &buf, "welcome_home"); err != nil {
		t.Fatalf("runScriptRun failed: %v", err)
	}
	if !strings.Contains(buf.String(), "executed") {
		t.Errorf("output missing 'executed': %q", buf.String())
	}
}

// TestRunScriptRun_DryRun verifies the default (no --confirm) previews the run
// after confirming the script exists, and calls no service.
func TestRunScriptRun_DryRun(t *testing.T) {
	stateData := map[string]any{"entity_id": "script.welcome_home", "state": "off"}
	stateJSON, _ := json.Marshal(stateData)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states/script.welcome_home": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(stateJSON)
		},
		"/api/services/script/turn_on": func(w http.ResponseWriter, r *http.Request) {
			t.Error("dry-run must not call script.turn_on")
		},
	})
	withFlagDir(t, ts.dir)
	oldConfirm := flagScriptConfirm
	flagScriptConfirm = false
	defer func() { flagScriptConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runScriptRun(context.Background(), &buf, "welcome_home"); err != nil {
		t.Fatalf("runScriptRun dry-run failed: %v", err)
	}
	if !strings.Contains(buf.String(), "dry-run") {
		t.Errorf("output missing dry-run marker: %q", buf.String())
	}
}

// --- refreshTracesFromHA / runCacheRefresh (full cycle) ---

func TestRunCacheRefresh_TracesAndLogs(t *testing.T) {
	// TraceList returns empty for both automation and script domains
	// Logs fetched via HTTP error_log fallback (WS system_log not handled)
	logText := "2026-01-01 10:00:00.000 INFO (Main) [comp] Test log\n"

	ts := startCmdServer(t, map[string]any{
		"trace/list": []any{}, // empty traces for both automation and script
	}, map[string]http.HandlerFunc{
		"/api/error_log": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprint(w, logText)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runCacheRefresh(context.Background(), &buf, ""); err != nil {
		t.Fatalf("runCacheRefresh full failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "traces refreshed") {
		t.Errorf("output missing 'traces refreshed': %q", out)
	}
	if !strings.Contains(out, "logs refreshed") {
		t.Errorf("output missing 'logs refreshed': %q", out)
	}
}

// --- runCacheRefresh (traces via WS, logs via HTTP fallback) ---

func TestRunCacheRefresh_LogsOnly(t *testing.T) {
	// TraceList returns empty (WS succeeds but no traces)
	// Logs fetched via HTTP fallback (WS system_log unavailable)
	logText := "2026-01-01 10:00:00.000 ERROR (Main) [comp.test] Test error\n"

	// Create multi-command WS server that handles trace/list
	ts := startCmdServer(t, map[string]any{
		"trace/list": []any{}, // empty traces
	}, map[string]http.HandlerFunc{
		"/api/error_log": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprint(w, logText)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	// Test with "logs" category to exercise refreshLogsFromHA
	if err := runCacheRefresh(context.Background(), &buf, "logs"); err != nil {
		t.Fatalf("runCacheRefresh logs failed: %v", err)
	}
	if !strings.Contains(buf.String(), "logs refreshed") {
		t.Errorf("output = %q, want 'logs refreshed'", buf.String())
	}
}

// --- runDashDelete (confirm=true, WS) ---

func TestRunDashDelete_Confirm(t *testing.T) {
	dashboards := []map[string]any{
		{"id": "energy-id", "url_path": "energy", "title": "Energy", "mode": "storage"},
	}
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list":   dashboards,
		"lovelace/dashboards/delete": nil,
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashConfirm
	flagDashConfirm = true
	defer func() { flagDashConfirm = old }()

	var buf bytes.Buffer
	if err := runDashDelete(context.Background(), &buf, "energy"); err != nil {
		t.Fatalf("runDashDelete confirm failed: %v", err)
	}
	if !strings.Contains(buf.String(), "deleted") {
		t.Errorf("output missing 'deleted': %q", buf.String())
	}
}

// --- runConfigOptions (HTTP) ---

func TestRunConfigOptions(t *testing.T) {
	flowResponse := `{"flow_id":"opt1","type":"form","step_id":"init","handler":"mqtt","data_schema":[{"name":"port","required":true,"type":"integer","default":1883}]}`
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/options/flow": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, flowResponse)
		},
		// The entry is resolved before the flow is started, so a preview can
		// say whether it exists and supports options at all.
		"/api/config/config_entries/entry": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"entry_id":"entry-123","domain":"mqtt","title":"MQTT","supports_options":true}]`)
		},
	})
	withFlagDir(t, ts.dir)
	oldConfirm := flagConfigConfirm
	flagConfigConfirm = true
	defer func() { flagConfigConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runConfigOptions(context.Background(), &buf, "entry-123"); err != nil {
		t.Fatalf("runConfigOptions failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "opt1") {
		t.Errorf("output missing flow_id: %q", out)
	}
}

// --- runConfigFlowStep ---

func TestRunConfigFlowStep_JSON(t *testing.T) {
	flowResponse := `{"flow_id":"f1","type":"form","step_id":"user","handler":"mqtt","data_schema":[]}`
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config/config_entries/flow/f1": func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Errorf("method = %s, want POST", r.Method)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, flowResponse)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagFlowData
	flagFlowData = `{"host":"192.168.1.1"}`
	defer func() { flagFlowData = old }()
	oldOpts := flagFlowOptions
	flagFlowOptions = false
	defer func() { flagFlowOptions = oldOpts }()
	oldConfirm := flagConfigConfirm
	flagConfigConfirm = true
	defer func() { flagConfigConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runConfigFlowStep(context.Background(), &buf, "f1"); err != nil {
		t.Fatalf("runConfigFlowStep failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "f1") {
		t.Errorf("output missing flow_id: %q", out)
	}
}

// --- runEntRelated (HTTP+WS) ---

func TestRunEntRelated_NoRelations(t *testing.T) {
	states := []map[string]any{
		{"entity_id": "sensor.temp", "state": "21.5", "attributes": map[string]any{}},
	}
	statesJSON, _ := json.Marshal(states)

	ts := startCmdServer(t, map[string]any{
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "sensor.temp"},
		},
		"config/area_registry/list":  []any{},
		"config/label_registry/list": []any{},
		"config/floor_registry/list": []any{},
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runEntRelated(context.Background(), &buf, "sensor.temp"); err != nil {
		t.Fatalf("runEntRelated failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no related") {
		t.Errorf("output = %q, want 'no related'", buf.String())
	}
}

func TestRunEntRelated_MergesCompanionAndRegistryWithoutAutomationConfigFetch(t *testing.T) {
	states := []map[string]any{
		{"entity_id": "sensor.source_power", "state": "21.5", "attributes": map[string]any{}},
		{"entity_id": "sensor.generated_power", "state": "42", "attributes": map[string]any{}},
		{"entity_id": "automation.expensive_lookup", "state": "on", "attributes": map[string]any{"id": "expensive_lookup"}},
	}
	statesJSON, _ := json.Marshal(states)

	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/related/entity" {
			t.Fatalf("unexpected companion path: %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("entity_id"); got != "sensor.source_power" {
			t.Fatalf("entity_id query = %q, want sensor.source_power", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"entity_id":"sensor.source_power","related":[{"entity_id":"sensor.generated_power","relationship":"config-entry-reference","detail":"config_entry=cfg_generated"}]}`)
	}))
	defer companionSrv.Close()

	ts := startCmdServer(t, map[string]any{
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "sensor.source_power", "device_id": "dev1", "area_id": "office"},
			{"entity_id": "sensor.sibling_power", "device_id": "dev1", "area_id": "office"},
			{"entity_id": "sensor.generated_power", "device_id": "dev2", "area_id": "office"},
		},
		"config/area_registry/list":  []map[string]any{{"area_id": "office", "name": "Office"}},
		"config/label_registry/list": []any{},
		"config/floor_registry/list": []any{},
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
		"/api/config/automation/config/expensive_lookup": func(w http.ResponseWriter, r *http.Request) {
			t.Fatalf("runEntRelated must not fetch automation config in the default path: %s", r.URL.Path)
		},
	})
	envContent := fmt.Sprintf("HA_URL=%s\nHA_TOKEN=test-token\nCOMPANION_URL=%s\nCOMPANION_TOKEN=test-token\n", ts.srv.URL, companionSrv.URL)
	if err := os.WriteFile(filepath.Join(ts.dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runEntRelated(context.Background(), &buf, "sensor.source_power"); err != nil {
		t.Fatalf("runEntRelated failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "sensor.generated_power") {
		t.Errorf("output missing companion relation: %q", out)
	}
	if !strings.Contains(out, "sensor.sibling_power") {
		t.Errorf("output missing registry relation: %q", out)
	}
	if !strings.Contains(out, "config-entry-reference") {
		t.Errorf("output missing companion relationship: %q", out)
	}
}

// --- runAutoShow with traces (WS+HTTP) ---

func TestRunAutoShow_WithTraces(t *testing.T) {
	stateData := map[string]any{
		"entity_id": "automation.alarm_morning",
		"state":     "on",
		"attributes": map[string]any{
			"mode":           "single",
			"last_triggered": "2026-01-01T10:00:00Z",
		},
	}
	stateJSON, _ := json.Marshal(stateData)

	traces := []map[string]any{
		{
			"run_id":    "run1",
			"domain":    "automation",
			"item_id":   "alarm_morning",
			"state":     "stopped",
			"execution": "finished",
			"trigger":   "time",
			"last_step": "action/0",
			"timestamp": map[string]any{
				"start":  "2026-01-01T10:00:00Z",
				"finish": "2026-01-01T10:00:01Z",
			},
		},
	}

	ts := startCmdServer(t, map[string]any{
		"trace/list": traces,
	}, map[string]http.HandlerFunc{
		"/api/states/automation.alarm_morning": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(stateJSON)
		},
		// The resolver reads the list: a reference it does not find there is
		// a not-found, no longer a guessed "automation." + ref (D-297).
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(append(append([]byte("["), stateJSON...), ']'))
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runAutoShow(context.Background(), &buf, "alarm_morning"); err != nil {
		t.Fatalf("runAutoShow with traces failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "automation.alarm_morning") {
		t.Errorf("output missing entity ID: %q", out)
	}
}

// --- runAutoLs with WS traces ---

func TestRunAutoLs_WithTraces(t *testing.T) {
	states := []map[string]any{
		{"entity_id": "automation.climate_schedule", "state": "on", "last_changed": "2026-01-01T10:00:00Z"},
	}
	statesJSON, _ := json.Marshal(states)

	traces := []map[string]any{
		{
			"run_id":    "run1",
			"domain":    "automation",
			"item_id":   "climate_schedule",
			"state":     "stopped",
			"execution": "finished",
			"trigger":   "time_pattern",
			"last_step": "action/0",
			"timestamp": map[string]any{
				"start":  "2026-01-01T10:00:00Z",
				"finish": "2026-01-01T10:00:01Z",
			},
		},
	}

	ts := startCmdServer(t, map[string]any{
		"trace/list":                  traces,
		"config/entity_registry/list": []any{},
		"config/area_registry/list":   []any{},
		"config/label_registry/list":  []any{},
		"config/floor_registry/list":  []any{},
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
		"/api/logbook/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"entity_id":"automation.climate_schedule","domain":"automation"}]`)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagAutoPattern
	flagAutoPattern = ""
	defer func() { flagAutoPattern = old }()
	oldLabel := flagAutoLabel
	flagAutoLabel = ""
	defer func() { flagAutoLabel = oldLabel }()
	oldFailing := flagAutoFailing
	flagAutoFailing = false
	defer func() { flagAutoFailing = oldFailing }()
	oldSince := flagSince
	flagSince = "24h"
	defer func() { flagSince = oldSince }()

	var buf bytes.Buffer
	if err := runAutoLs(listingCmd(context.Background(), "auto", "ls"), &buf); err != nil {
		t.Fatalf("runAutoLs with traces failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "climate_schedule") {
		t.Errorf("output missing automation: %q", out)
	}
}

// --- runEntHist with resample ---

func TestRunEntHist_NumericWithResample(t *testing.T) {
	histData := `[[
		{"entity_id":"sensor.power","state":"100.0","last_changed":"2026-01-01T10:00:00+00:00","attributes":{}},
		{"entity_id":"sensor.power","state":"110.0","last_changed":"2026-01-01T11:00:00+00:00","attributes":{}},
		{"entity_id":"sensor.power","state":"105.0","last_changed":"2026-01-01T12:00:00+00:00","attributes":{}}
	]]`

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/history/period/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, histData)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagSince
	flagSince = "24h"
	defer func() { flagSince = old }()
	oldAttr := flagEntAttr
	flagEntAttr = ""
	defer func() { flagEntAttr = oldAttr }()
	oldResample := flagEntResample
	flagEntResample = "1h"
	defer func() { flagEntResample = oldResample }()

	var buf bytes.Buffer
	if err := runEntHist(context.Background(), &buf, io.Discard, "sensor.power"); err != nil {
		t.Fatalf("runEntHist with resample failed: %v", err)
	}
	// Three hourly samples over a 2h span, bucketed at 1h, collapse to two
	// buckets: 10:00-11:00 holds 100.0 alone, the closing bucket holds 110.0
	// and 105.0 → 107.50. 105.0 is the newest reading, and a resampler whose
	// last bucket is half-open drops it and reports 110.00 here instead — which
	// is exactly what this command used to do (see analyze.Resample).
	out := buf.String()
	if !strings.HasPrefix(out, "sensor.power: 2 points\n") {
		t.Errorf("output does not report 2 resampled points: %q", out)
	}
	values := histValueColumn(t, out)
	want := []string{"100.00", "107.50"}
	if len(values) != len(want) {
		t.Fatalf("value column = %v, want %v", values, want)
	}
	for i := range want {
		if values[i] != want[i] {
			t.Errorf("bucket %d value = %s, want %s (full output: %q)", i, values[i], want[i], out)
		}
	}
}

// histValueColumn returns the `value` column of an `ent hist` table, skipping
// the summary line and the header. The time column is rendered in local time,
// so only the values are portable enough to assert on.
func histValueColumn(t *testing.T, out string) []string {
	t.Helper()
	var values []string
	for line := range strings.SplitSeq(strings.TrimRight(out, "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		last := fields[len(fields)-1]
		if last == "value" || strings.HasSuffix(line, "points") {
			continue
		}
		values = append(values, last)
	}
	return values
}

// --- runAreaDelete (confirm=true, WS) ---

func TestRunAreaDelete_Confirm(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		// The confirmed run resolves the id first, like the preview does.
		"config/area_registry/list":   []map[string]any{{"area_id": "kitchen", "name": "Kitchen"}},
		"config/area_registry/delete": nil,
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagAreaConfirm
	flagAreaConfirm = true
	defer func() { flagAreaConfirm = old }()

	var buf bytes.Buffer
	if err := runAreaDelete(context.Background(), &buf, "kitchen"); err != nil {
		t.Fatalf("runAreaDelete confirm failed: %v", err)
	}
	if !strings.Contains(buf.String(), "deleted") {
		t.Errorf("output missing 'deleted': %q", buf.String())
	}
}

// --- runFloorDelete (confirm=true, WS) ---

func TestRunFloorDelete_Confirm(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"config/floor_registry/list":   []map[string]any{{"floor_id": "ground", "name": "Ground Floor"}},
		"config/floor_registry/delete": nil,
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagFloorConfirm
	flagFloorConfirm = true
	defer func() { flagFloorConfirm = old }()

	var buf bytes.Buffer
	if err := runFloorDelete(context.Background(), &buf, "ground"); err != nil {
		t.Fatalf("runFloorDelete confirm failed: %v", err)
	}
	if !strings.Contains(buf.String(), "deleted") {
		t.Errorf("output missing 'deleted': %q", buf.String())
	}
}

// --- runLabelDelete (confirm=true, WS) ---

func TestRunLabelDelete_Confirm(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"config/label_registry/list":   []map[string]any{{"label_id": "energy", "name": "Energy"}},
		"config/label_registry/delete": nil,
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagLabelConfirm
	flagLabelConfirm = true
	defer func() { flagLabelConfirm = old }()

	var buf bytes.Buffer
	if err := runLabelDelete(context.Background(), &buf, "energy"); err != nil {
		t.Fatalf("runLabelDelete confirm failed: %v", err)
	}
	if !strings.Contains(buf.String(), "deleted") {
		t.Errorf("output missing 'deleted': %q", buf.String())
	}
}

// --- runAutoDelete (confirm=true, companion) ---

func TestRunAutoDelete_Confirm(t *testing.T) {
	const configID = "automation.climate_schedule"
	const liveEntityID = "automation.climate_schedule_live"

	statesJSON, _ := json.Marshal([]map[string]any{
		{
			"entity_id":  liveEntityID,
			"state":      "on",
			"attributes": map[string]any{"id": configID, "friendly_name": "Climate Schedule"},
		},
	})

	ts := startCmdServer(t, map[string]any{
		"config/entity_registry/remove": nil,
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})

	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Query().Get("id") != configID {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":"deleted","reloaded":true}`)
	}))
	defer companionSrv.Close()

	envContent, err := os.ReadFile(filepath.Join(ts.dir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	envContent = fmt.Appendf(envContent, "COMPANION_URL=%s\n", companionSrv.URL)
	if err := os.WriteFile(filepath.Join(ts.dir, ".env"), envContent, 0o600); err != nil { //nolint:gosec // test fixture dir from t.TempDir(), not user input
		t.Fatal(err)
	}
	withFlagDir(t, ts.dir)

	old := flagAutoConfirm
	flagAutoConfirm = true
	defer func() { flagAutoConfirm = old }()

	var buf bytes.Buffer
	if err := runAutoDelete(context.Background(), &buf, configID); err != nil {
		t.Fatalf("runAutoDelete confirm failed: %v", err)
	}
	if !strings.Contains(buf.String(), "deleted") {
		t.Errorf("output missing 'deleted': %q", buf.String())
	}

	if count := ts.commandCount("config/entity_registry/remove"); count != 1 {
		t.Errorf("expected EntityRegistryRemove to be called once, got %d", count)
	}
}

// TestRunAutoDelete_Confirm_ByAlias covers deleting by the human-readable
// alias (HA's attributes.friendly_name), not just config id or entity_id —
// the resolver previously only matched entity_id/attributes.id/the entity_id
// slug, silently skipping registry cleanup for this case.
//
// The fake companion accepts the CONFIG id, not the alias: since D-1 the CLI
// resolves whatever the caller held to the canonical config id before calling
// the companion, so that the object id `auto ls` prints — which the companion
// alone cannot resolve — deletes like every other printed identifier.
func TestRunAutoDelete_Confirm_ByAlias(t *testing.T) {
	const alias = "Climate Schedule Alias Case"
	const configID = "climate_schedule_config_id"
	const liveEntityID = "automation.climate_schedule_alias_case"

	statesJSON, _ := json.Marshal([]map[string]any{
		{
			"entity_id":  liveEntityID,
			"state":      "on",
			"attributes": map[string]any{"id": configID, "friendly_name": alias},
		},
	})

	ts := startCmdServer(t, map[string]any{
		"config/entity_registry/remove": nil,
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})

	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Query().Get("id") != configID {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":"deleted","reloaded":true}`)
	}))
	defer companionSrv.Close()

	envContent, err := os.ReadFile(filepath.Join(ts.dir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	envContent = fmt.Appendf(envContent, "COMPANION_URL=%s\n", companionSrv.URL)
	if err := os.WriteFile(filepath.Join(ts.dir, ".env"), envContent, 0o600); err != nil { //nolint:gosec // test fixture dir from t.TempDir(), not user input
		t.Fatal(err)
	}
	withFlagDir(t, ts.dir)

	old := flagAutoConfirm
	flagAutoConfirm = true
	defer func() { flagAutoConfirm = old }()

	var buf bytes.Buffer
	if err := runAutoDelete(context.Background(), &buf, alias); err != nil {
		t.Fatalf("runAutoDelete confirm failed: %v", err)
	}
	if !strings.Contains(buf.String(), "deleted") {
		t.Errorf("output missing 'deleted': %q", buf.String())
	}

	if count := ts.commandCount("config/entity_registry/remove"); count != 1 {
		t.Errorf("expected EntityRegistryRemove to be called once when deleting by alias, got %d", count)
	}
}

// --- runHelperCreate (confirm=true, companion) ---

func TestRunHelperCreate_Confirm(t *testing.T) {
	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Query().Get("domain") != "input_boolean" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(
			w,
			`{"status":"created","id":"party_mode","entity_id":"input_boolean.party_mode","reloaded":true,"entity_created":true}`,
		)
	}))
	defer companionSrv.Close()

	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer haSrv.Close()

	dir := t.TempDir()
	envContent := fmt.Sprintf("HA_URL=%s\nHA_TOKEN=tok\nCOMPANION_URL=%s\n", haSrv.URL, companionSrv.URL)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, dir)

	yamlFile := filepath.Join(dir, "helper.yaml")
	if err := os.WriteFile(yamlFile, []byte("party_mode:\n  name: Party Mode\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldFile := flagHelperFile
	flagHelperFile = yamlFile
	defer func() { flagHelperFile = oldFile }()

	old := flagHelperConfirm
	flagHelperConfirm = true
	defer func() { flagHelperConfirm = old }()

	var buf bytes.Buffer
	if err := runHelperCreate(context.Background(), &buf, "input_boolean"); err != nil {
		t.Fatalf("runHelperCreate confirm failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "created helper") {
		t.Errorf("output missing 'created helper': %q", out)
	}
	if !strings.Contains(out, "entity_id: input_boolean.party_mode") {
		t.Errorf("output missing entity_id confirmation: %q", out)
	}
	if strings.Contains(out, "warning") {
		t.Errorf("did not expect a warning when entity_created is true: %q", out)
	}
}

func TestRunHelperCreate_Confirm_EntityNotCreated(t *testing.T) {
	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(
			w,
			`{"status":"created","id":"party_mode","entity_id":"input_boolean.party_mode","reloaded":true,"entity_created":false}`,
		)
	}))
	defer companionSrv.Close()

	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer haSrv.Close()

	dir := t.TempDir()
	envContent := fmt.Sprintf("HA_URL=%s\nHA_TOKEN=tok\nCOMPANION_URL=%s\n", haSrv.URL, companionSrv.URL)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, dir)

	yamlFile := filepath.Join(dir, "helper.yaml")
	if err := os.WriteFile(yamlFile, []byte("party_mode:\n  name: Party Mode\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldFile := flagHelperFile
	flagHelperFile = yamlFile
	defer func() { flagHelperFile = oldFile }()

	old := flagHelperConfirm
	flagHelperConfirm = true
	defer func() { flagHelperConfirm = old }()

	var buf bytes.Buffer
	if err := runHelperCreate(context.Background(), &buf, "input_boolean"); err != nil {
		t.Fatalf("runHelperCreate confirm failed: %v", err)
	}
	if !strings.Contains(buf.String(), "warning") {
		t.Errorf("expected a warning when entity_created is false: %q", buf.String())
	}
}

// --- runCCShow (fetches custom components from states) ---

func TestRunCCShow_Found(t *testing.T) {
	// The component inventory comes from WS manifest/list; a built-in sits
	// alongside the custom one so "found hacs" cannot be a fluke of taking
	// whatever manifest happened to be first.
	manifests := []map[string]any{
		{"domain": "mqtt", "name": "MQTT", "version": "", "is_built_in": true},
		{"domain": "hacs", "name": "HACS", "version": "1.34.0", "is_built_in": false},
	}
	// update.hacs carries the *installed* version, which must win over the
	// manifest's 1.34.0.
	//
	// `entities:` counts what the REGISTRY attributes to the hacs platform, not
	// what happens to be spelled `hacs.*`. sensor.hacs_downloads is the case
	// that matters: it belongs to hacs and its entity_id begins with `sensor.`,
	// so the prefix match this replaced could never see it — which is why the
	// count came back 0 for virtually every real component (P2 #16). mqtt.broker
	// and sensor.temp belong to other platforms and must stay out.
	states := []map[string]any{
		{
			"entity_id": "update.hacs",
			"state":     "off",
			"attributes": map[string]any{
				"installed_version": "1.32.0",
				"latest_version":    "1.34.0",
				"title":             "HACS",
			},
		},
		{"entity_id": "hacs.default", "state": "ok"},
		{"entity_id": "hacs.repositories", "state": "ok"},
		{"entity_id": "sensor.hacs_downloads", "state": "42"},
		{"entity_id": "mqtt.broker", "state": "ok"},
		{"entity_id": "sensor.temp", "state": "21.5"},
	}
	statesJSON, _ := json.Marshal(states)

	registry := []map[string]any{
		{"entity_id": "update.hacs", "platform": "hacs", "unique_id": "h0"},
		{"entity_id": "hacs.default", "platform": "hacs", "unique_id": "h1"},
		{"entity_id": "hacs.repositories", "platform": "hacs", "unique_id": "h2"},
		{"entity_id": "sensor.hacs_downloads", "platform": "hacs", "unique_id": "h3"},
		{"entity_id": "mqtt.broker", "platform": "mqtt", "unique_id": "m1"},
		{"entity_id": "sensor.temp", "platform": "met", "unique_id": "t1"},
	}

	ts := startCmdServer(t, map[string]any{
		"manifest/list":               manifests,
		"config/entity_registry/list": registry,
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	oldFull, oldJSON := flagFull, flagJSON
	flagFull, flagJSON = false, false
	defer func() { flagFull, flagJSON = oldFull, oldJSON }()

	var buf bytes.Buffer
	if err := runCCShow(context.Background(), &buf, "hacs"); err != nil {
		t.Fatalf("runCCShow hacs failed: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"domain:   hacs",
		"name:     HACS",
		"version:  1.32.0", // installed_version from update.hacs, not the manifest
		"entities: 4",      // every entity the registry attributes to hacs, whatever its entity domain
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q: %q", want, out)
		}
	}
	// Without --full the entity ids stay off the report.
	if strings.Contains(out, "hacs.default") {
		t.Errorf("entity ids listed without --full: %q", out)
	}
}

// --- runDashShow (raw mode) ---

func TestRunDashShow_RawMode(t *testing.T) {
	rawConfig := `{"title":"Home","views":[{"title":"Main"}]}`
	ts := startCmdServer(t, map[string]any{
		"lovelace/config": json.RawMessage(rawConfig),
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashRaw
	flagDashRaw = true
	defer func() { flagDashRaw = old }()
	oldView := flagDashView
	flagDashView = ""
	defer func() { flagDashView = oldView }()

	var buf bytes.Buffer
	if err := runDashShow(context.Background(), &buf, ""); err != nil {
		t.Fatalf("runDashShow raw mode failed: %v", err)
	}
	if !strings.Contains(buf.String(), "Home") {
		t.Errorf("output missing 'Home': %q", buf.String())
	}
}

// --- runDashShow (yaml mode) ---

func TestRunDashShow_YAMLMode(t *testing.T) {
	rawConfig := `{"title":"Home","views":[{"title":"Main","path":"main"}]}`
	ts := startCmdServer(t, map[string]any{
		"lovelace/config": json.RawMessage(rawConfig),
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashYAML
	flagDashYAML = true
	defer func() { flagDashYAML = old }()
	oldView := flagDashView
	flagDashView = ""
	defer func() { flagDashView = oldView }()

	var buf bytes.Buffer
	if err := runDashShow(context.Background(), &buf, ""); err != nil {
		t.Fatalf("runDashShow yaml mode failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "title: Home") || !strings.Contains(out, "views:") {
		t.Errorf("expected YAML output, got: %q", out)
	}
	if strings.Contains(out, `"title"`) {
		t.Errorf("output looks like JSON, not YAML: %q", out)
	}
}

func TestRunDashShow_YAMLView(t *testing.T) {
	rawConfig := `{"title":"Home","views":[{"title":"Main","path":"main"},{"title":"Other","path":"other"}]}`
	ts := startCmdServer(t, map[string]any{
		"lovelace/config": json.RawMessage(rawConfig),
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashYAML
	flagDashYAML = true
	defer func() { flagDashYAML = old }()
	oldView := flagDashView
	flagDashView = "other"
	defer func() { flagDashView = oldView }()

	var buf bytes.Buffer
	if err := runDashShow(context.Background(), &buf, ""); err != nil {
		t.Fatalf("runDashShow yaml --view failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Other") {
		t.Errorf("expected the 'other' view in output, got: %q", out)
	}
	if strings.Contains(out, "Main") {
		t.Errorf("--view should narrow to a single view, got: %q", out)
	}
}

// --- runDashGrep / runDashReplace (reference rename) ---

func TestRunDashGrep_FindsReferences(t *testing.T) {
	cfg := `{"views":[{"cards":[{"type":"entity","entity":"light.gone"}]}]}`
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []map[string]any{{"id": "lovelace-home", "url_path": "lovelace-home", "title": "Home", "mode": "storage"}},
		"lovelace/config":          json.RawMessage(cfg),
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runDashGrep(context.Background(), &buf, "light.gone"); err != nil {
		t.Fatalf("runDashGrep failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "views[0].cards[0].entity") {
		t.Errorf("expected the reference path, got: %q", out)
	}
	if !strings.Contains(out, "lovelace-home") {
		t.Errorf("expected the dashboard label, got: %q", out)
	}
}

func TestRunDashGrep_NoReferences(t *testing.T) {
	cfg := `{"views":[{"cards":[{"entity":"light.other"}]}]}`
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []any{},
		"lovelace/config":          json.RawMessage(cfg),
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runDashGrep(context.Background(), &buf, "light.gone"); err != nil {
		t.Fatalf("runDashGrep failed: %v", err)
	}
	// D-10: the miss names its matching contract and routes term discovery —
	// a bare "not referenced" reads as a verified negative for substring
	// intents the whole-value walk never tested.
	for _, want := range []string{
		"not referenced as a whole value",
		"hactl grep light.gone",
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("miss output missing %q, got: %q", want, buf.String())
		}
	}
}

func TestRunDashReplace_DryRunDoesNotSave(t *testing.T) {
	cfg := `{"views":[{"cards":[{"entity":"light.old"}]}]}`
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []any{},
		"lovelace/config":          json.RawMessage(cfg),
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashConfirm
	flagDashConfirm = false
	defer func() { flagDashConfirm = old }()

	var buf bytes.Buffer
	if err := runDashReplace(context.Background(), &buf, "light.old", "light.new", ""); err != nil {
		t.Fatalf("runDashReplace dry-run failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "dry-run") || !strings.Contains(out, "views[0].cards[0].entity") {
		t.Errorf("dry-run should show the path-level diff, got: %q", out)
	}
	if !strings.Contains(out, "light.old") || !strings.Contains(out, "light.new") {
		t.Errorf("dry-run should show old→new, got: %q", out)
	}
	if n := ts.commandCount("lovelace/config/save"); n != 0 {
		t.Errorf("dry-run must not save, but save was called %d time(s)", n)
	}
}

func TestRunDashReplace_ConfirmSaves(t *testing.T) {
	cfg := `{"views":[{"cards":[{"entity":"light.old"}]}]}`
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []any{},
		"lovelace/config":          json.RawMessage(cfg),
		"lovelace/config/save":     nil,
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashConfirm
	flagDashConfirm = true
	defer func() { flagDashConfirm = old }()

	var buf bytes.Buffer
	if err := runDashReplace(context.Background(), &buf, "light.old", "light.new", ""); err != nil {
		t.Fatalf("runDashReplace confirm failed: %v", err)
	}
	if n := ts.commandCount("lovelace/config/save"); n != 1 {
		t.Errorf("confirm should save exactly once, got %d", n)
	}
	if !strings.Contains(buf.String(), "replaced") {
		t.Errorf("expected 'replaced' confirmation, got: %q", buf.String())
	}
}

func TestRunDashReplace_NotFound(t *testing.T) {
	cfg := `{"views":[{"cards":[{"entity":"light.other"}]}]}`
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []any{},
		"lovelace/config":          json.RawMessage(cfg),
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runDashReplace(context.Background(), &buf, "light.old", "light.new", ""); err != nil {
		t.Fatalf("runDashReplace failed: %v", err)
	}
	if !strings.Contains(buf.String(), "not found") {
		t.Errorf("expected 'not found', got: %q", buf.String())
	}
}

// --- resolveTraceID with trc: prefix ---

func TestResolveTraceID_TrcPrefix_NotFound(t *testing.T) {
	idsPath := filepath.Join(t.TempDir(), "ids.json")
	reg := ids.NewRegistry(idsPath)

	_, _, _, err := resolveTraceID(reg, "trc:unknown") //nolint:dogsled
	if err == nil {
		t.Fatal("expected error for unknown trc: ID, got nil")
	}
	if !strings.Contains(err.Error(), `no trace id matches "trc:unknown"`) {
		t.Errorf("error = %q, want the trace-id miss", err.Error())
	}
}

func TestResolveTraceID_TrcPrefix_Found(t *testing.T) {
	idsPath := filepath.Join(t.TempDir(), "ids.json")
	reg := ids.NewRegistry(idsPath)
	// Register a trace ID first
	shortID := reg.GetOrCreate("trc", "automation.test_auto/run-abc")
	_ = reg.Save()

	domain, itemID, runID, err := resolveTraceID(reg, shortID)
	if err != nil {
		t.Fatalf("resolveTraceID with valid trc: ID failed: %v", err)
	}
	if domain != "automation" || itemID != "test_auto" || runID != "run-abc" {
		t.Errorf("resolveTraceID = (%q, %q, %q), want (automation, test_auto, run-abc)", domain, itemID, runID)
	}
}

// --- runScriptCreate confirm=true (with companion) ---

func TestRunScriptCreate_Confirm(t *testing.T) {
	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/v1/config/script") {
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"status":"created","id":"new_script"}`)
		} else {
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer companionSrv.Close()

	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer haSrv.Close()

	envDir := t.TempDir()
	envContent := fmt.Sprintf("HA_URL=%s\nHA_TOKEN=tok\nCOMPANION_URL=%s\n", haSrv.URL, companionSrv.URL)
	if err := os.WriteFile(filepath.Join(envDir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, envDir)

	scriptFile := filepath.Join(envDir, "new_script.yaml")
	if err := os.WriteFile(scriptFile, []byte("new_script:\n  alias: New Script\n  sequence: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	old := flagScriptFile
	flagScriptFile = scriptFile
	defer func() { flagScriptFile = old }()
	oldConfirm := flagScriptConfirm
	flagScriptConfirm = true
	defer func() { flagScriptConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runScriptCreate(context.Background(), &buf); err != nil {
		t.Fatalf("runScriptCreate confirm failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "created") {
		t.Errorf("output missing 'created': %q", out)
	}
}

// --- runScriptRun - not found path ---

func TestRunScriptRun_NotFound(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states/script.nonexistent": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	err := runScriptRun(context.Background(), &buf, "nonexistent")
	if err == nil {
		t.Fatal("expected error for not-found script, got nil")
	}
}

// --- runSetup (interactive, but takes io.Reader) ---

func TestRunSetup_NewConfig(t *testing.T) {
	// Mock HA server for connectivity test
	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"message":"API running."}`)
		} else {
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer haSrv.Close()

	// Create a temp dir for the .env file
	dir := t.TempDir()
	withFlagDir(t, dir)

	// Simulate user input: URL + token
	input := haSrv.URL + "\ntest-long-lived-token-123\n"
	reader := strings.NewReader(input)

	var buf bytes.Buffer
	if err := runSetup(context.Background(), &buf, reader); err != nil {
		t.Fatalf("runSetup failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Setup complete") {
		t.Errorf("output missing 'Setup complete': %q", out)
	}
	if !strings.Contains(out, "OK") && !strings.Contains(out, "FAILED") {
		t.Errorf("output missing connection status: %q", out)
	}
}

func TestRunSetup_ExistingConfig_KeepExisting(t *testing.T) {
	dir := t.TempDir()
	envContent := "HA_URL=http://old.example.com\nHA_TOKEN=old-token\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, dir)

	// User says 'N' to keep existing
	input := "N\n"
	reader := strings.NewReader(input)

	var buf bytes.Buffer
	if err := runSetup(context.Background(), &buf, reader); err != nil {
		t.Fatalf("runSetup (keep existing) failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Keeping existing") {
		t.Errorf("output missing 'Keeping existing': %q", out)
	}
}

func TestRunSetup_ExistingConfig_Overwrite(t *testing.T) {
	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"message":"API running."}`)
		} else {
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer haSrv.Close()

	dir := t.TempDir()
	envContent := "HA_URL=http://old.example.com\nHA_TOKEN=old-token\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, dir)

	// User says 'y' to overwrite, provides new URL + token
	input := fmt.Sprintf("y\n%s\nnew-token-456\n", haSrv.URL)
	reader := strings.NewReader(input)

	var buf bytes.Buffer
	if err := runSetup(context.Background(), &buf, reader); err != nil {
		t.Fatalf("runSetup (overwrite) failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Setup complete") {
		t.Errorf("output missing 'Setup complete': %q", out)
	}
}

// --- readLine ---

func TestReadLine(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader("hello world\n"))
	got := readLine(reader)
	if got != "hello world" {
		t.Errorf("readLine = %q, want 'hello world'", got)
	}
}

// --- runAutoDiff (HTTP) ---

func TestRunAutoDiff_NoChanges(t *testing.T) {
	const stored = "alias: Climate Schedule\ntrigger: []\ncondition: []\naction: []\n"
	handlers, _ := withCompanionEntry(t, stored)
	ts := startCmdServer(t, map[string]any{}, handlers)
	pointAtCompanion(t, ts)
	withFlagDir(t, ts.dir)

	// The local file IS the stored entry — the `auto cat > file` round trip the
	// manual teaches. That is what "no changes" means now.
	//
	// It used to mean something weaker and wrong. This case fed the same keys
	// in a DIFFERENT order and asserted "no changes", with a comment claiming
	// "the whole point of the diff is that key order is not a change". Key
	// order is exactly what a confirmed write puts on disk (finding #93): the
	// diff was silent about it because both of its sides had been sorted, and
	// this test pinned that silence as correct.
	localFile := filepath.Join(ts.dir, "climate_schedule.yaml")
	if err := os.WriteFile(localFile, []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}

	old := flagAutoFile
	flagAutoFile = localFile
	defer func() { flagAutoFile = old }()

	var buf bytes.Buffer
	if err := runAutoDiff(context.Background(), &buf, "climate_schedule"); err != nil {
		t.Fatalf("runAutoDiff failed: %v", err)
	}
	out := buf.String()
	if out != "climate_schedule: no changes\n" {
		t.Errorf("output = %q, want %q", out, "climate_schedule: no changes\n")
	}

	// The other half of the correction: a file that says the same thing in a
	// different order IS a change, because a confirmed write would land it.
	reordered := "trigger: []\nalias: Climate Schedule\naction: []\ncondition: []\n"
	if err := os.WriteFile(localFile, []byte(reordered), 0o600); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := runAutoDiff(context.Background(), &buf, "climate_schedule"); err != nil {
		t.Fatalf("runAutoDiff on the reordered file: %v", err)
	}
	if strings.Contains(buf.String(), "no changes") {
		t.Errorf("a reordered file reports no changes; the confirmed write would reorder the entry on disk:\n%s", buf.String())
	}
}

func TestRunAutoDiff_WithChanges(t *testing.T) {
	handlers, _ := withCompanionEntry(t, "alias: Old Name\ntrigger: []\ncondition: []\naction: []\n")
	ts := startCmdServer(t, map[string]any{}, handlers)
	pointAtCompanion(t, ts)
	withFlagDir(t, ts.dir)

	localFile := filepath.Join(ts.dir, "my_auto.yaml")
	if err := os.WriteFile(localFile, []byte("alias: New Name\ntrigger: []\ncondition: []\naction: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	old := flagAutoFile
	flagAutoFile = localFile
	defer func() { flagAutoFile = old }()

	var buf bytes.Buffer
	if err := runAutoDiff(context.Background(), &buf, "my_auto"); err != nil {
		t.Fatalf("runAutoDiff with changes failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "my_auto") {
		t.Errorf("output missing automation ID: %q", out)
	}
}

// --- runAutoApply (HTTP, no WS needed for dry-run) ---

func TestRunAutoApply_DryRun(t *testing.T) {
	handlers, _ := withCompanionEntry(t, "alias: Current\ntrigger: []\ncondition: []\naction: []\n")
	ts := startCmdServer(t, map[string]any{}, handlers)
	pointAtCompanion(t, ts)
	withFlagDir(t, ts.dir)

	localFile := filepath.Join(ts.dir, "test_auto.yaml")
	if err := os.WriteFile(localFile, []byte("id: test_auto\nalias: Updated\ntrigger: []\ncondition: []\naction: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	old := flagAutoFile
	flagAutoFile = localFile
	defer func() { flagAutoFile = old }()
	oldConfirm := flagAutoConfirm
	flagAutoConfirm = false
	defer func() { flagAutoConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runAutoApply(context.Background(), &buf, "test_auto"); err != nil {
		t.Fatalf("runAutoApply dry-run failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "dry-run") || !strings.Contains(out, "test_auto") {
		t.Errorf("output = %q, want 'dry-run' and 'test_auto'", out)
	}
}

func TestRunAutoApply_Confirm(t *testing.T) {
	// Record what was actually written: an apply that prints "applied" without
	// putting the caller's file on the wire is the failure this test exists to
	// catch. The reload is the companion's now — it reloads the domain as part
	// of the same route and reports what happened, so a second reload call from
	// hactl would be a second opinion nobody asked for.
	handlers, written := withCompanionEntry(t, "id: the_auto\nalias: Old\ntrigger: []\ncondition: []\naction: []\n")
	ts := startCmdServer(t, map[string]any{}, handlers)
	pointAtCompanion(t, ts)
	withFlagDir(t, ts.dir)

	localFile := filepath.Join(ts.dir, "the_auto.yaml")
	if err := os.WriteFile(localFile, []byte("id: the_auto\nalias: New\ntrigger: []\ncondition: []\naction: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	old := flagAutoFile
	flagAutoFile = localFile
	defer func() { flagAutoFile = old }()
	oldConfirm := flagAutoConfirm
	flagAutoConfirm = true
	defer func() { flagAutoConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runAutoApply(context.Background(), &buf, "the_auto"); err != nil {
		t.Fatalf("runAutoApply confirm failed: %v (output: %q)", err, buf.String())
	}

	// What reached the instance matters more than what was printed — and it is
	// the caller's own bytes, not a re-serialization of them (finding #93).
	pushed := *written
	if pushed == "" {
		t.Fatal("confirmed apply never wrote the automation entry")
	}
	if want := "id: the_auto\nalias: New\ntrigger: []\ncondition: []\naction: []\n"; pushed != want {
		t.Errorf("wrote %q, want the local file verbatim %q", pushed, want)
	}

	out := buf.String()
	// The diff shown before applying has to be the real one: alias Old → New.
	if !strings.Contains(out, "-alias: Old") || !strings.Contains(out, "+alias: New") {
		t.Errorf("output does not show the alias change it applied: %q", out)
	}
	if !strings.Contains(out, "applied: the_auto") {
		t.Errorf("output does not confirm which automation was applied: %q", out)
	}
	if !strings.Contains(out, "reload:  ok") {
		t.Errorf("output does not report the reload result: %q", out)
	}
	// A confirmed apply must leave a restorable copy of the pre-change config
	// behind, and must say where it is.
	backupLine := ""
	for line := range strings.SplitSeq(out, "\n") {
		if rest, ok := strings.CutPrefix(line, "backup:"); ok {
			backupLine = strings.TrimSpace(rest)
		}
	}
	if backupLine == "" {
		t.Fatalf("output names no backup file: %q", out)
	}
	backupBody, err := os.ReadFile(backupLine)
	if err != nil {
		t.Fatalf("backup named in the output does not exist: %v", err)
	}
	if !strings.Contains(string(backupBody), "Old") {
		t.Errorf("backup does not hold the pre-apply config: %q", backupBody)
	}
}

// --- runHealth (HTTP + companion) ---

func TestRunHealth_Basic(t *testing.T) {
	haConfigJSON := `{"version":"2026.4.0","state":"RUNNING","location_name":"Home","time_zone":"UTC","components":["recorder","automation","homeassistant"],"safe_mode":false}`
	logText := "2026-01-01 10:00:00.000 ERROR (Main) [comp] Test error\n"

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, haConfigJSON)
		},
		"/api/error_log": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprint(w, logText)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagJSON
	flagJSON = false
	defer func() { flagJSON = old }()

	var buf bytes.Buffer
	if err := runHealth(context.Background(), &buf); err != nil {
		t.Fatalf("runHealth failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "2026.4.0") {
		t.Errorf("output missing HA version: %q", out)
	}
	if !strings.Contains(out, "RUNNING") {
		t.Errorf("output missing state: %q", out)
	}
}

func TestRunHealth_JSON(t *testing.T) {
	haConfigJSON := `{"version":"2026.4.0","state":"RUNNING","location_name":"Home","time_zone":"UTC","components":["recorder"],"safe_mode":false}`

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/config": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, haConfigJSON)
		},
		"/api/error_log": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagJSON
	flagJSON = true
	defer func() { flagJSON = old }()

	var buf bytes.Buffer
	if err := runHealth(context.Background(), &buf); err != nil {
		t.Fatalf("runHealth JSON failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(buf.String())), &parsed); err != nil {
		t.Fatalf("JSON output is not valid: %v\n%s", err, buf.String())
	}
	for _, tc := range []struct{ key, want string }{
		{"version", "2026.4.0"},
		{"state", "RUNNING"},
		{"location", "Home"},
		{"timezone", "UTC"},
		// components lists "recorder", so recorder is loaded.
		{"recorder", "ok"},
	} {
		if got, _ := parsed[tc.key].(string); got != tc.want {
			t.Errorf("%s = %q, want %q (full output: %s)", tc.key, got, tc.want, buf.String())
		}
	}
	// /api/error_log 404s in this fixture, so the error count is unknown. The
	// sentinel matters: reporting 0 here would tell an operator the instance is
	// clean when in fact nothing could be read.
	errs, ok := parsed["errors"].(float64)
	if !ok {
		t.Fatalf("errors missing or not a number: %s", buf.String())
	}
	if errs != -1 {
		t.Errorf("errors = %v, want -1 (unknown) when the error log cannot be read", errs)
	}
}

func TestRunHealth_WithCompanion(t *testing.T) {
	haConfigJSON := `{"version":"2026.4.0","state":"RUNNING","location_name":"Test","time_zone":"UTC","components":[],"safe_mode":false}`

	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"ok","version":"1.2.0"}`)
	}))
	defer companionSrv.Close()

	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/config":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, haConfigJSON)
		case "/api/error_log":
			_, _ = fmt.Fprint(w, "")
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer haSrv.Close()

	envDir := t.TempDir()
	envContent := fmt.Sprintf("HA_URL=%s\nHA_TOKEN=tok\nCOMPANION_URL=%s\n", haSrv.URL, companionSrv.URL)
	if err := os.WriteFile(filepath.Join(envDir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, envDir)

	old := flagJSON
	flagJSON = false
	defer func() { flagJSON = old }()

	var buf bytes.Buffer
	if err := runHealth(context.Background(), &buf); err != nil {
		t.Fatalf("runHealth with companion failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "companion") {
		t.Errorf("output missing companion status: %q", out)
	}
}

func TestRunHealth_CheckConfig(t *testing.T) {
	haConfigJSON := `{"version":"2026.4.0","state":"RUNNING","location_name":"Test","time_zone":"UTC","components":[],"safe_mode":false}`

	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_, _ = fmt.Fprint(w, `{"status":"ok","version":"1.2.0"}`)
		case "/v1/ha/check-config":
			_, _ = fmt.Fprint(w, `{"status":"invalid","valid":false,"errors":"bad automation yaml"}`)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer companionSrv.Close()

	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/config":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, haConfigJSON)
		case "/api/error_log":
			_, _ = fmt.Fprint(w, "")
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer haSrv.Close()

	envDir := t.TempDir()
	envContent := fmt.Sprintf("HA_URL=%s\nHA_TOKEN=tok\nCOMPANION_URL=%s\n", haSrv.URL, companionSrv.URL)
	if err := os.WriteFile(filepath.Join(envDir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	withFlagDir(t, envDir)

	oldJSON := flagJSON
	flagJSON = false
	oldCheck := flagHealthCheckConfig
	flagHealthCheckConfig = true
	defer func() {
		flagJSON = oldJSON
		flagHealthCheckConfig = oldCheck
	}()

	var buf bytes.Buffer
	err := runHealth(context.Background(), &buf)
	// An INVALID config is the verdict (D-384): the report is still rendered
	// whole, and the exit code says something is wrong.
	var verdict *healthVerdictError
	if !errors.As(err, &verdict) || verdict.ExitCode() != 1 {
		t.Fatalf("runHealth with an invalid config: err = %v, want a healthVerdictError (exit 1)", err)
	}
	out := buf.String()
	if !strings.Contains(out, "config_check=INVALID: bad automation yaml") {
		t.Errorf("output missing invalid config result: %q", out)
	}
}

// --- printVersion ---

func TestPrintVersion_WithTestedHA(t *testing.T) {
	old := testedHA
	testedHA = "2026.4, 2026.3"
	defer func() { testedHA = old }()

	var buf bytes.Buffer
	printVersion(&buf)
	out := buf.String()
	if !strings.Contains(out, "hactl") {
		t.Errorf("printVersion missing 'hactl': %q", out)
	}
	if !strings.Contains(out, "tested") {
		t.Errorf("printVersion with testedHA missing 'tested': %q", out)
	}
	if !strings.Contains(out, "2026.4") {
		t.Errorf("printVersion missing HA version: %q", out)
	}
}

func TestPrintVersion_ProjectURLs(t *testing.T) {
	var buf bytes.Buffer
	printVersion(&buf)
	out := buf.String()
	if !strings.Contains(out, "https://github.com/hemm-ems/hactl") {
		t.Errorf("printVersion missing project URL: %q", out)
	}
	if !strings.Contains(out, "https://github.com/hemm-ems/hactl/issues") {
		t.Errorf("printVersion missing issues URL: %q", out)
	}
}

func TestPrintVersion_NoTestedHA(t *testing.T) {
	old := testedHA
	testedHA = ""
	defer func() { testedHA = old }()

	var buf bytes.Buffer
	printVersion(&buf)
	out := buf.String()
	if strings.Contains(out, "tested") {
		t.Errorf("printVersion without testedHA should not show tested line: %q", out)
	}
}

// --- runLabelCreate (WS) ---

func TestRunLabelCreate(t *testing.T) {
	createdLabel := map[string]any{"label_id": "new_energy", "name": "Energy", "color": "green"}
	ts := startCmdServer(t, map[string]any{
		"config/label_registry/create": createdLabel,
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagLabelColor
	flagLabelColor = "green"
	defer func() { flagLabelColor = old }()
	oldIcon := flagLabelIcon
	flagLabelIcon = ""
	defer func() { flagLabelIcon = oldIcon }()
	oldDesc := flagLabelDesc
	flagLabelDesc = ""
	defer func() { flagLabelDesc = oldDesc }()

	oldConfirm := flagLabelConfirm
	flagLabelConfirm = true
	defer func() { flagLabelConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runLabelCreate(context.Background(), &buf, "Energy"); err != nil {
		t.Fatalf("runLabelCreate failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "created") {
		t.Errorf("output missing 'created': %q", out)
	}
}

// --- runAreaCreate (WS) ---

func TestRunAreaCreate(t *testing.T) {
	createdArea := map[string]any{"area_id": "new_kitchen", "name": "Kitchen"}
	ts := startCmdServer(t, map[string]any{
		"config/area_registry/create": createdArea,
	}, nil)
	withFlagDir(t, ts.dir)

	oldIcon := flagAreaIcon
	flagAreaIcon = ""
	defer func() { flagAreaIcon = oldIcon }()
	oldFloor := flagAreaFloor
	flagAreaFloor = ""
	defer func() { flagAreaFloor = oldFloor }()

	oldConfirm := flagAreaConfirm
	flagAreaConfirm = true
	defer func() { flagAreaConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runAreaCreate(context.Background(), &buf, "Kitchen"); err != nil {
		t.Fatalf("runAreaCreate failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "created") {
		t.Errorf("output missing 'created': %q", out)
	}
}

// --- runFloorCreate (WS) ---

func TestRunFloorCreate(t *testing.T) {
	level := 0
	createdFloor := map[string]any{"floor_id": "ground", "name": "Ground", "level": float64(level)}
	ts := startCmdServer(t, map[string]any{
		"config/floor_registry/create": createdFloor,
	}, nil)
	withFlagDir(t, ts.dir)

	oldConfirm := flagFloorConfirm
	flagFloorConfirm = true
	defer func() { flagFloorConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runFloorCreate(context.Background(), &buf, "Ground", &level); err != nil {
		t.Fatalf("runFloorCreate failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "created") {
		t.Errorf("output missing 'created': %q", out)
	}
}

// --- runChanges (HTTP) ---

func TestRunChanges_Empty(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/logbook/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[]")
		},
	})
	withFlagDir(t, ts.dir)

	old := flagSince
	flagSince = "24h"
	defer func() { flagSince = old }()

	var buf bytes.Buffer
	if err := runChanges(context.Background(), &buf); err != nil {
		t.Fatalf("runChanges failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no changes") {
		t.Errorf("empty logbook should say 'no changes': %q", buf.String())
	}
}

func TestRunChanges_WithEntries(t *testing.T) {
	entries := []map[string]any{
		{"entity_id": "light.kitchen", "state": "on", "when": "2026-01-01T10:00:00Z", "name": "Kitchen Light", "domain": "light"},
		{"entity_id": "automation.climate", "state": "triggered", "when": "2026-01-01T10:01:00Z", "message": "Climate triggered"},
	}
	entriesJSON, _ := json.Marshal(entries)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/logbook/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(entriesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagSince
	flagSince = "24h"
	defer func() { flagSince = old }()

	var buf bytes.Buffer
	if err := runChanges(context.Background(), &buf); err != nil {
		t.Fatalf("runChanges failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "light.kitchen") {
		t.Errorf("output missing entity: %q", out)
	}
}

// --- runIssues (WS repairs/list_issues) ---

func TestRunIssues_Empty(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"repairs/list_issues": map[string]any{"issues": []any{}},
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runIssues(context.Background(), &buf); err != nil {
		t.Fatalf("runIssues failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no active issues") {
		t.Errorf("empty issues should say 'no active issues': %q", buf.String())
	}
}

func TestRunIssues_WithIssues(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"repairs/list_issues": map[string]any{"issues": []map[string]any{
			{"domain": "recorder", "issue_id": "setup_failed", "severity": "error", "is_fixable": false},
		}},
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runIssues(context.Background(), &buf); err != nil {
		t.Fatalf("runIssues failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "recorder") {
		t.Errorf("output missing domain 'recorder': %q", out)
	}
	if !strings.Contains(out, "setup_failed") {
		t.Errorf("output missing issue_id: %q", out)
	}
}

// TestRunIssues_ShowsWarnings guards the reported regression: a genuinely
// active WARNING-severity domain repair must appear (issues does not filter by
// severity), not be swallowed into "no active issues".
func TestRunIssues_ShowsWarnings(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"repairs/list_issues": map[string]any{"issues": []map[string]any{
			{"domain": "myenergy", "issue_id": "price_unavailable", "severity": "warning", "is_fixable": false},
		}},
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runIssues(context.Background(), &buf); err != nil {
		t.Fatalf("runIssues failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "price_unavailable") {
		t.Errorf("warning-severity repair missing from output: %q", out)
	}
	if !strings.Contains(out, "warning") {
		t.Errorf("severity column missing 'warning': %q", out)
	}
}

// TestRunIssues_IgnoredFiltered checks that ignored issues are hidden by
// default and surfaced with --all.
func TestRunIssues_IgnoredFiltered(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"repairs/list_issues": map[string]any{"issues": []map[string]any{
			{"domain": "recorder", "issue_id": "setup_failed", "severity": "error", "is_fixable": false},
			{"domain": "zwave", "issue_id": "old_dongle", "severity": "warning", "is_fixable": false, "ignored": true},
		}},
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagIssuesAll
	defer func() { flagIssuesAll = old }()

	flagIssuesAll = false
	var buf bytes.Buffer
	if err := runIssues(context.Background(), &buf); err != nil {
		t.Fatalf("runIssues failed: %v", err)
	}
	if out := buf.String(); strings.Contains(out, "old_dongle") {
		t.Errorf("ignored issue should be hidden without --all: %q", out)
	}

	flagIssuesAll = true
	buf.Reset()
	if err := runIssues(context.Background(), &buf); err != nil {
		t.Fatalf("runIssues --all failed: %v", err)
	}
	if out := buf.String(); !strings.Contains(out, "old_dongle") {
		t.Errorf("ignored issue should appear with --all: %q", out)
	}
}

// TestRunIssues_HintOnlyWhenFiltered checks that the "--all" hint appears only
// when filtering actually dropped rows: an all-ignored list collapses to empty
// and should mention --all, but a genuinely empty list should not.
func TestRunIssues_HintOnlyWhenFiltered(t *testing.T) {
	old := flagIssuesAll
	defer func() { flagIssuesAll = old }()
	flagIssuesAll = false

	// Every issue is ignored → filtered to empty → hint should show.
	ts := startCmdServer(t, map[string]any{
		"repairs/list_issues": map[string]any{"issues": []map[string]any{
			{"domain": "zwave", "issue_id": "old_dongle", "severity": "warning", "ignored": true},
		}},
	}, nil)
	withFlagDir(t, ts.dir)
	var buf bytes.Buffer
	if err := runIssues(context.Background(), &buf); err != nil {
		t.Fatalf("runIssues failed: %v", err)
	}
	if out := buf.String(); !strings.Contains(out, "use --all") {
		t.Errorf("hint expected when rows were filtered: %q", out)
	}

	// Nothing to filter → no hint.
	ts2 := startCmdServer(t, map[string]any{
		"repairs/list_issues": map[string]any{"issues": []any{}},
	}, nil)
	withFlagDir(t, ts2.dir)
	buf.Reset()
	if err := runIssues(context.Background(), &buf); err != nil {
		t.Fatalf("runIssues failed: %v", err)
	}
	if out := buf.String(); strings.Contains(out, "use --all") {
		t.Errorf("no hint expected when nothing was filtered: %q", out)
	}
}

// --- runScriptLs (HTTP, WS optional) ---

func TestRunScriptLs_WithScripts(t *testing.T) {
	states := []map[string]any{
		{"entity_id": "script.welcome_home", "state": "off", "last_changed": "2026-01-01T10:00:00Z"},
		{"entity_id": "script.good_night", "state": "off", "last_changed": "2026-01-01T09:00:00Z"},
		{"entity_id": "sensor.temp", "state": "21.5", "last_changed": "2026-01-01T10:00:00Z"},
	}
	statesJSON, _ := json.Marshal(states)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
		"/api/logbook/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[]")
		},
	})
	withFlagDir(t, ts.dir)

	// Reset script flags
	old := flagScriptPattern
	flagScriptPattern = ""
	defer func() { flagScriptPattern = old }()
	oldLabel := flagScriptLabel
	flagScriptLabel = ""
	defer func() { flagScriptLabel = oldLabel }()
	oldFailing := flagScriptFailing
	flagScriptFailing = false
	defer func() { flagScriptFailing = oldFailing }()
	oldSince := flagSince
	flagSince = "24h"
	defer func() { flagSince = oldSince }()

	var buf bytes.Buffer
	if err := runScriptLs(listingCmd(context.Background(), "script", "ls"), &buf); err != nil {
		t.Fatalf("runScriptLs failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "welcome_home") {
		t.Errorf("output missing script: %q", out)
	}
	if strings.Contains(out, "sensor.temp") {
		t.Errorf("output should not contain non-script entities: %q", out)
	}
}

// --- runDashLs (WS) ---

func TestRunDashLs_Empty(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []any{},
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runDashLs(context.Background(), &buf); err != nil {
		t.Fatalf("runDashLs failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no dashboards") {
		t.Errorf("empty result should say 'no dashboards': %q", buf.String())
	}
}

func TestRunAutoShow_WithState(t *testing.T) {
	stateData := map[string]any{
		"entity_id": "automation.climate_schedule",
		"state":     "on",
		"attributes": map[string]any{
			"mode":           "single",
			"last_triggered": "2026-01-01T10:00:00Z",
			"friendly_name":  "Climate Schedule",
		},
		"last_changed": "2026-01-01T10:00:00Z",
	}
	stateJSON, _ := json.Marshal(stateData)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states/automation.climate_schedule": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(stateJSON)
		},
		// The resolver reads the list: a reference it does not find there is
		// a not-found, no longer a guessed "automation." + ref (D-297).
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(append(append([]byte("["), stateJSON...), ']'))
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	// WS will fail (no trace/list handler), but the function should still show state
	if err := runAutoShow(context.Background(), &buf, "climate_schedule"); err != nil {
		t.Fatalf("runAutoShow failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "automation.climate_schedule") {
		t.Errorf("output missing entity ID: %q", out)
	}
	if !strings.Contains(out, "state=on") {
		t.Errorf("output missing state: %q", out)
	}
}

// autoShowConfigIDStatesEnv wires an HA states server (list + single-entity)
// with a fixture matching the issue #70 repro: config id
// "aufstehzeit_wochentag", alias "Aufstehzeit - Mo bis Fr", entity_id
// "automation.aufstehzeit_mo_bis_fr" (HA derives entity_id from the alias,
// not the config id, so the caller may only hold the config id or alias).
func autoShowConfigIDStatesEnv(t *testing.T) {
	t.Helper()
	const entityID = "automation.aufstehzeit_mo_bis_fr"
	const configID = "aufstehzeit_wochentag"
	const alias = "Aufstehzeit - Mo bis Fr"

	attrs := map[string]any{"id": configID, "friendly_name": alias, "mode": "single"}
	statesJSON, _ := json.Marshal([]map[string]any{
		{"entity_id": entityID, "state": "on", "attributes": attrs},
	})
	stateJSON, _ := json.Marshal(map[string]any{
		"entity_id": entityID, "state": "on", "attributes": attrs,
	})

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
		"/api/states/" + entityID: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(stateJSON)
		},
	})
	withFlagDir(t, ts.dir)
}

// TestRunAutoShow_ByConfigID covers the issue #70 repro: the caller only has
// the config id (as printed by `auto cat`/`diff`/`apply`), which show used to
// reject outright by blindly prefixing "automation." onto it.
func TestRunAutoShow_ByConfigID(t *testing.T) {
	autoShowConfigIDStatesEnv(t)

	var buf bytes.Buffer
	if err := runAutoShow(context.Background(), &buf, "aufstehzeit_wochentag"); err != nil {
		t.Fatalf("runAutoShow by config id failed: %v", err)
	}
	if !strings.Contains(buf.String(), "automation.aufstehzeit_mo_bis_fr") {
		t.Errorf("output missing resolved entity ID: %q", buf.String())
	}
}

// TestRunAutoShow_ByAlias covers resolving by the human-readable alias
// (attributes.friendly_name).
func TestRunAutoShow_ByAlias(t *testing.T) {
	autoShowConfigIDStatesEnv(t)

	var buf bytes.Buffer
	if err := runAutoShow(context.Background(), &buf, "Aufstehzeit - Mo bis Fr"); err != nil {
		t.Fatalf("runAutoShow by alias failed: %v", err)
	}
	if !strings.Contains(buf.String(), "automation.aufstehzeit_mo_bis_fr") {
		t.Errorf("output missing resolved entity ID: %q", buf.String())
	}
}

func TestRunCCLs_Empty(t *testing.T) {
	// No update.* entities → no custom components
	states := []map[string]any{
		{"entity_id": "sensor.temp", "state": "21.5"},
		{"entity_id": "binary_sensor.door", "state": "off"},
	}
	statesJSON, _ := json.Marshal(states)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runCCLs(context.Background(), &buf); err != nil {
		t.Fatalf("runCCLs failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no custom components") {
		t.Errorf("empty result should say 'no custom components': %q", buf.String())
	}
}

// --- runEntShow (HTTP) ---

func TestRunEntShow_Basic(t *testing.T) {
	stateData := map[string]any{
		"entity_id":    "sensor.temperature",
		"state":        "21.5",
		"last_changed": "2026-01-01T10:00:00Z",
		"last_updated": "2026-01-01T10:00:00Z",
		"attributes": map[string]any{
			"friendly_name":       "Temperature",
			"unit_of_measurement": "°C",
			"device_class":        "temperature",
		},
	}
	stateJSON, _ := json.Marshal(stateData)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states/sensor.temperature": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(stateJSON)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagFull
	flagFull = false
	defer func() { flagFull = old }()

	var buf bytes.Buffer
	if err := runEntShow(context.Background(), &buf, "sensor.temperature"); err != nil {
		t.Fatalf("runEntShow failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "sensor.temperature") {
		t.Errorf("output missing entity ID: %q", out)
	}
	if !strings.Contains(out, "21.5") {
		t.Errorf("output missing state: %q", out)
	}
	if !strings.Contains(out, "Temperature") {
		t.Errorf("output missing friendly_name: %q", out)
	}
}

func TestRunEntShow_JSON(t *testing.T) {
	stateData := map[string]any{
		"entity_id":    "light.kitchen",
		"state":        "on",
		"last_changed": "2026-01-01T10:00:00Z",
		"last_updated": "2026-01-01T10:00:00Z",
		"attributes":   map[string]any{"brightness": 255},
	}
	stateJSON, _ := json.Marshal(stateData)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states/light.kitchen": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(stateJSON)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagJSON
	flagJSON = true
	defer func() { flagJSON = old }()

	var buf bytes.Buffer
	if err := runEntShow(context.Background(), &buf, "light.kitchen"); err != nil {
		t.Fatalf("runEntShow JSON failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(buf.String())), &parsed); err != nil {
		t.Fatalf("JSON output is not valid JSON: %v\n%s", err, buf.String())
	}
	// --json is the machine-readable contract: the whole state object, not the
	// human summary. Attributes in particular are dropped by the default
	// rendering, so their survival here is the thing worth pinning.
	for _, tc := range []struct{ key, want string }{
		{"entity_id", "light.kitchen"},
		{"state", "on"},
		{"last_changed", "2026-01-01T10:00:00Z"},
		{"last_updated", "2026-01-01T10:00:00Z"},
	} {
		if got, _ := parsed[tc.key].(string); got != tc.want {
			t.Errorf("%s = %q, want %q (full output: %s)", tc.key, got, tc.want, buf.String())
		}
	}
	attrs, ok := parsed["attributes"].(map[string]any)
	if !ok {
		t.Fatalf("attributes missing or not an object: %s", buf.String())
	}
	if bright, _ := attrs["brightness"].(float64); bright != 255 {
		t.Errorf("attributes.brightness = %v, want 255", attrs["brightness"])
	}
}

// --- runEntHist (HTTP) ---

func TestRunEntHist_NumericData(t *testing.T) {
	// Return numeric history data for a temperature sensor
	histData := `[[
		{"entity_id":"sensor.temp","state":"21.5","last_changed":"2026-01-01T10:00:00+00:00","attributes":{}},
		{"entity_id":"sensor.temp","state":"22.0","last_changed":"2026-01-01T11:00:00+00:00","attributes":{}},
		{"entity_id":"sensor.temp","state":"21.8","last_changed":"2026-01-01T12:00:00+00:00","attributes":{}}
	]]`

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/history/period/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, histData)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagSince
	flagSince = "24h"
	defer func() { flagSince = old }()
	oldAttr := flagEntAttr
	flagEntAttr = ""
	defer func() { flagEntAttr = oldAttr }()
	oldResample := flagEntResample
	flagEntResample = ""
	defer func() { flagEntResample = oldResample }()

	var buf bytes.Buffer
	if err := runEntHist(context.Background(), &buf, io.Discard, "sensor.temp"); err != nil {
		t.Fatalf("runEntHist numeric failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "sensor.temp") {
		t.Errorf("output missing entity ID: %q", out)
	}
}

func TestRunEntHist_BinarySensor(t *testing.T) {
	// Non-numeric: binary sensor (on/off)
	histData := `[[
		{"entity_id":"binary_sensor.door","state":"off","last_changed":"2026-01-01T10:00:00+00:00","attributes":{}},
		{"entity_id":"binary_sensor.door","state":"on","last_changed":"2026-01-01T10:05:00+00:00","attributes":{}},
		{"entity_id":"binary_sensor.door","state":"off","last_changed":"2026-01-01T10:10:00+00:00","attributes":{}}
	]]`

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/history/period/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, histData)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagSince
	flagSince = "24h"
	defer func() { flagSince = old }()
	oldAttr := flagEntAttr
	flagEntAttr = ""
	defer func() { flagEntAttr = oldAttr }()
	oldResample := flagEntResample
	flagEntResample = ""
	defer func() { flagEntResample = oldResample }()

	var buf bytes.Buffer
	if err := runEntHist(context.Background(), &buf, io.Discard, "binary_sensor.door"); err != nil {
		t.Fatalf("runEntHist binary failed: %v", err)
	}
	out := buf.String()
	// Should render as state timeline since states are non-numeric
	if !strings.Contains(out, "binary_sensor.door") {
		t.Errorf("output missing entity ID: %q", out)
	}
}

func TestRunEntHist_NoData(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/history/period/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[[]]")
		},
		// A real entity with no recorded history, which is what this test is
		// about; a missing state now means "unknown entity" instead.
		"/api/states/sensor.x": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"entity_id":"sensor.x","state":"1","attributes":{}}`)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagSince
	flagSince = "24h"
	defer func() { flagSince = old }()
	oldAttr := flagEntAttr
	flagEntAttr = ""
	defer func() { flagEntAttr = oldAttr }()
	oldResample := flagEntResample
	flagEntResample = ""
	defer func() { flagEntResample = oldResample }()

	var buf bytes.Buffer
	if err := runEntHist(context.Background(), &buf, io.Discard, "sensor.x"); err != nil {
		t.Fatalf("runEntHist no data failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no history") {
		t.Errorf("empty history should say 'no history': %q", buf.String())
	}
}

// --- runScriptShow (HTTP) ---

func TestRunScriptShow_Basic(t *testing.T) {
	stateData := map[string]any{
		"entity_id":    "script.welcome_home",
		"state":        "off",
		"last_changed": "2026-01-01T10:00:00Z",
		"last_updated": "2026-01-01T10:00:00Z",
		"attributes": map[string]any{
			"friendly_name": "Welcome Home",
		},
	}
	stateJSON, _ := json.Marshal(stateData)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states/script.welcome_home": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(stateJSON)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runScriptShow(context.Background(), &buf, "welcome_home"); err != nil {
		t.Fatalf("runScriptShow failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "script.welcome_home") {
		t.Errorf("output missing entity ID: %q", out)
	}
	if !strings.Contains(out, "state=off") {
		t.Errorf("output missing state: %q", out)
	}
}

func TestRunDashLs_WithDashboards(t *testing.T) {
	// Every entry in lovelace/dashboards/list carries both an id and a
	// url_path — url_path is vol.Required in HA's dashboard create schema, and
	// it is the only thing `dash show`/`dash replace` can address a dashboard
	// by. A stub that omits one describes a wire HA cannot emit.
	dashboards := []map[string]any{
		{"id": "lovelace", "url_path": "lovelace", "title": "Home", "mode": "storage"},
		{"id": "energy", "url_path": "energy", "title": "Energy", "mode": "storage"},
	}
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": dashboards,
	}, nil)
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runDashLs(context.Background(), &buf); err != nil {
		t.Fatalf("runDashLs with dashboards failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Home") {
		t.Errorf("output missing default dashboard title 'Home': %q", out)
	}
	if !strings.Contains(out, "energy") {
		t.Errorf("output missing 'energy' dashboard: %q", out)
	}
}

// --- runCCShow found path ---

// TestRunCCShow_WithEntityCount previously stubbed NO manifest/list response
// and still expected "hacs_update" to be found — defect #4: `cc ls`/`cc show`
// treated any update.* entity carrying title+installed_version as a genuine
// custom component, with no is_built_in check. HA's manifest/list (WS
// "manifest/list", haapi.IntegrationManifest.IsBuiltIn) is the only
// authoritative source for that; a domain now has to be confirmed
// non-built-in there before an update.* entity's version can even attach to
// it. The update.* entity payload alone (as before) doesn't produce a row.
func TestRunCCShow_WithEntityCount(t *testing.T) {
	states := []map[string]any{
		{
			"entity_id": "update.hacs_update",
			"state":     "off",
			"attributes": map[string]any{
				"installed_version": "1.32.0",
				"title":             "HACS",
			},
		},
		{"entity_id": "hacs_update.some_entity", "state": "on"},
	}
	statesJSON, _ := json.Marshal(states)

	manifests := []map[string]any{
		{"domain": "hacs_update", "name": "HACS Update", "is_built_in": false},
	}

	// Only some_entity is attributed to the platform. update.hacs_update is the
	// update entity HA's own `update` integration publishes ABOUT it, which is
	// why attribution cannot be read off an entity_id in either direction.
	registry := []map[string]any{
		{"entity_id": "hacs_update.some_entity", "platform": "hacs_update", "unique_id": "s1"},
		{"entity_id": "update.hacs_update", "platform": "update", "unique_id": "u1"},
	}

	ts := startCmdServer(t, map[string]any{
		"manifest/list":               manifests,
		"config/entity_registry/list": registry,
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runCCShow(context.Background(), &buf, "hacs_update"); err != nil {
		t.Fatalf("runCCShow found failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "hacs_update") {
		t.Errorf("output missing domain: %q", out)
	}
	if !strings.Contains(out, "1.32.0") {
		t.Errorf("output missing version: %q", out)
	}
	if !strings.Contains(out, "entities: 1") {
		t.Errorf("output missing honest entity count (the registry attributes only hacs_update.some_entity to this platform): %q", out)
	}
}

// TestRunCCShow_RejectsBuiltInDomain is the direct defect #4 regression at the
// `cc show` layer: an update.* entity from a BUILT-IN integration (as HA's own
// manifest/list reports it) must not be shown as a custom component, even
// though it has the same title+installed_version shape HACS entities have.
func TestRunCCShow_RejectsBuiltInDomain(t *testing.T) {
	states := []map[string]any{
		{
			"entity_id": "update.demo_update",
			"state":     "off",
			"attributes": map[string]any{
				"installed_version": "1.0.0",
				"title":             "Demo",
			},
		},
	}
	statesJSON, _ := json.Marshal(states)

	manifests := []map[string]any{
		{"domain": "demo_update", "name": "Demo Update", "is_built_in": true},
	}

	ts := startCmdServer(t, map[string]any{
		"manifest/list": manifests,
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	err := runCCShow(context.Background(), &buf, "demo_update")
	if err == nil {
		t.Fatalf("runCCShow found a built-in domain as a custom component: %q", buf.String())
	}
	if !strings.Contains(err.Error(), "no custom component matches") {
		t.Errorf("error = %q, want the custom-component miss", err.Error())
	}
}

// --- runCCLs with components ---

// TestRunCCLs_WithHACSComponents previously stubbed no manifest/list response
// at all and still expected "hacs_update" to appear — see the comment on
// TestRunCCShow_WithEntityCount; this is the `cc ls` half of the same
// inversion (defect #4).
func TestRunCCLs_WithHACSComponents(t *testing.T) {
	states := []map[string]any{
		{
			"entity_id": "update.hacs_update",
			"state":     "off",
			"attributes": map[string]any{
				"installed_version": "1.32.0",
				"title":             "HACS",
			},
		},
	}
	statesJSON, _ := json.Marshal(states)

	manifests := []map[string]any{
		{"domain": "hacs_update", "name": "HACS Update", "is_built_in": false},
	}

	ts := startCmdServer(t, map[string]any{
		"manifest/list": manifests,
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runCCLs(context.Background(), &buf); err != nil {
		t.Fatalf("runCCLs with components failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "hacs_update") {
		t.Errorf("output missing component domain: %q", out)
	}
	if !strings.Contains(out, "1.32.0") {
		t.Errorf("output missing version: %q", out)
	}
}

// TestRunCCLs_ExcludesBuiltInUpdateEntities is the direct defect #4
// regression: an update.* entity shaped exactly like a HACS component
// (title+installed_version) but belonging to a BUILT-IN integration (per HA's
// own manifest/list) must not appear in `cc ls`. This is precisely what the
// `demo` integration does on live HA — it ships several such update.*
// entities and none of them are custom components.
func TestRunCCLs_ExcludesBuiltInUpdateEntities(t *testing.T) {
	states := []map[string]any{
		{
			"entity_id": "update.demo_update",
			"state":     "off",
			"attributes": map[string]any{
				"installed_version": "1.0.0",
				"title":             "Demo",
			},
		},
	}
	statesJSON, _ := json.Marshal(states)

	manifests := []map[string]any{
		{"domain": "demo_update", "name": "Demo Update", "is_built_in": true},
		{"domain": "demo", "name": "Demo", "is_built_in": true},
	}

	ts := startCmdServer(t, map[string]any{
		"manifest/list": manifests,
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runCCLs(context.Background(), &buf); err != nil {
		t.Fatalf("runCCLs failed: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "demo_update") {
		t.Errorf("cc ls invented a custom component from a built-in integration's update.* entity: %q", out)
	}
	if !strings.Contains(out, "no custom components") {
		t.Errorf("expected 'no custom components' (both domains are built-in): %q", out)
	}
}

// --- runLog filter flags ---

// TestRunLog_ErrorsFilter proves --errors narrows to ERROR. Both halves matter:
// the ERROR records survive and the WARNING record does not. The old fixture
// held a single ERROR line and asserted nothing, so a filter that dropped
// everything and a filter that dropped nothing were the same green.
func TestRunLog_ErrorsFilter(t *testing.T) {
	ts := startErrorLogServer(t)
	withFlagDir(t, ts.dir)
	withLogFlags(t, true, "", false)

	var buf bytes.Buffer
	if err := runLog(listingCmd(context.Background(), "log"), &buf, false); err != nil {
		t.Fatalf("runLog --errors failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "connection refused") {
		t.Errorf("--errors dropped the ERROR records:\n%s", out)
	}
	if strings.Contains(out, "slow response") || strings.Contains(out, "WARNING") {
		t.Errorf("--errors kept a WARNING record:\n%s", out)
	}
}

func TestRunLog_WarningsFilter(t *testing.T) {
	logText := "2026-01-01 10:00:00.000 ERROR (Main) [comp.a] boom\n" +
		"2026-01-01 10:00:01.000 WARNING (Main) [comp.b] skipping solve (no synthetic fallback)\n" +
		"2026-01-01 10:00:02.000 INFO (Main) [comp.c] all good\n"
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/error_log": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprint(w, logText)
		},
	})
	withFlagDir(t, ts.dir)

	restore := func(errs, warns, uniq bool, comp string) {
		flagLogErrors, flagLogWarnings, flagLogUnique, flagLogComponent = errs, warns, uniq, comp
	}
	oe, ow, ou, oc := flagLogErrors, flagLogWarnings, flagLogUnique, flagLogComponent
	defer restore(oe, ow, ou, oc)

	// --warnings alone: only the WARNING line.
	restore(false, true, false, "")
	var buf bytes.Buffer
	if err := runLog(listingCmd(context.Background(), "log"), &buf, false); err != nil {
		t.Fatalf("runLog --warnings failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "skipping solve") {
		t.Errorf("--warnings should show the WARNING line: %q", out)
	}
	if strings.Contains(out, "boom") || strings.Contains(out, "all good") {
		t.Errorf("--warnings should exclude ERROR/INFO: %q", out)
	}

	// --errors --warnings: both, but not INFO.
	restore(true, true, false, "")
	buf.Reset()
	if err := runLog(listingCmd(context.Background(), "log"), &buf, false); err != nil {
		t.Fatalf("runLog --errors --warnings failed: %v", err)
	}
	out = buf.String()
	if !strings.Contains(out, "boom") || !strings.Contains(out, "skipping solve") {
		t.Errorf("--errors --warnings should show both: %q", out)
	}
	if strings.Contains(out, "all good") {
		t.Errorf("--errors --warnings should exclude INFO: %q", out)
	}
}

// TestRunLog_ComponentFilter proves --component selects one logger and excludes
// the others, across levels: the fixture's beta record is a WARNING, so a
// component filter that quietly degenerated into a level filter fails here.
func TestRunLog_ComponentFilter(t *testing.T) {
	ts := startErrorLogServer(t)
	withFlagDir(t, ts.dir)
	withLogFlags(t, false, "alpha", false)

	var buf bytes.Buffer
	if err := runLog(listingCmd(context.Background(), "log"), &buf, false); err != nil {
		t.Fatalf("runLog --component failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "connection refused") {
		t.Errorf("--component alpha dropped alpha's own records:\n%s", out)
	}
	if strings.Contains(out, "beta") || strings.Contains(out, "slow response") {
		t.Errorf("--component alpha kept a record from beta:\n%s", out)
	}
}

// TestRunLog_Unique proves --unique collapses repeats and counts them.
//
// The count is the point. A "dedup" that simply dropped later occurrences would
// also render one row, and the old test — one line in the fixture, nothing
// asserted — could not have noticed either way.
func TestRunLog_Unique(t *testing.T) {
	ts := startErrorLogServer(t)
	withFlagDir(t, ts.dir)
	withLogFlags(t, false, "", true)

	var buf bytes.Buffer
	if err := runLog(listingCmd(context.Background(), "log"), &buf, false); err != nil {
		t.Fatalf("runLog --unique failed: %v", err)
	}
	out := buf.String()
	if got := strings.Count(out, "connection refused"); got != 1 {
		t.Errorf("--unique rendered the repeated ERROR %d times, want 1:\n%s", got, out)
	}
	if !strings.Contains(out, "slow response") {
		t.Errorf("--unique dropped the record that occurred once:\n%s", out)
	}
	// The deduped table leads with the log: id the manual's drill-down takes,
	// then the count; the repeated record must carry 2 and the single one 1.
	for _, want := range []struct{ count, message string }{{"2", "connection refused"}, {"1", "slow response"}} {
		if !regexp.MustCompile(`(?m)^log:\S+\s+` + want.count + `\b.*` + want.message).MatchString(out) {
			t.Errorf("--unique did not report %q with an id and count %s:\n%s", want.message, want.count, out)
		}
	}
}

// --- runSvcCall success path ---

func TestRunSvcCall_Success(t *testing.T) {
	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/services/": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, `[]`)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagSvcData
	flagSvcData = "{}"
	defer func() { flagSvcData = old }()

	oldConfirm := flagSvcConfirm
	flagSvcConfirm = true
	defer func() { flagSvcConfirm = oldConfirm }()

	var buf bytes.Buffer
	if err := runSvcCall(context.Background(), &buf, "group.reload"); err != nil {
		t.Fatalf("runSvcCall success failed: %v", err)
	}
	if !strings.Contains(buf.String(), "called group.reload") {
		t.Errorf("output = %q, want 'called group.reload'", buf.String())
	}
}

// --- runAutoLs filter flags ---

func TestRunAutoLs_WithPattern(t *testing.T) {
	states := []map[string]any{
		{"entity_id": "automation.climate_schedule", "state": "on", "last_changed": "2026-01-01T10:00:00Z"},
		{"entity_id": "automation.alarm_morning", "state": "on", "last_changed": "2026-01-01T09:00:00Z"},
	}
	statesJSON, _ := json.Marshal(states)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
		"/api/logbook/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[]")
		},
	})
	withFlagDir(t, ts.dir)

	old := flagAutoPattern
	flagAutoPattern = "climate*"
	defer func() { flagAutoPattern = old }()
	oldLabel := flagAutoLabel
	flagAutoLabel = ""
	defer func() { flagAutoLabel = oldLabel }()
	oldFailing := flagAutoFailing
	flagAutoFailing = false
	defer func() { flagAutoFailing = oldFailing }()
	oldSince := flagSince
	flagSince = "24h"
	defer func() { flagSince = oldSince }()

	var buf bytes.Buffer
	if err := runAutoLs(listingCmd(context.Background(), "auto", "ls"), &buf); err != nil {
		t.Fatalf("runAutoLs with pattern failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "climate_schedule") {
		t.Errorf("output missing climate_schedule: %q", out)
	}
	if strings.Contains(out, "alarm_morning") {
		t.Errorf("output should NOT contain alarm_morning (filtered): %q", out)
	}
}

func TestRunAutoLs_WithFailing(t *testing.T) {
	// Two automations: one that errored in the window and one that ran cleanly.
	// A --failing that returns everything and a --failing that returns nothing
	// are both wrong, and a single-automation fixture cannot tell either apart
	// from a filter that works.
	states := []map[string]any{
		{"entity_id": "automation.climate_schedule", "state": "on", "last_changed": "2026-01-01T10:00:00Z"},
		{"entity_id": "automation.morning_lights", "state": "on", "last_changed": "2026-01-01T10:00:00Z"},
	}
	statesJSON, _ := json.Marshal(states)

	ts := startCmdServer(t, map[string]any{
		// Provide traces with errors for climate_schedule (flat array format)
		"trace/list": []map[string]any{
			{
				"run_id":           "run-001",
				"domain":           "automation",
				"item_id":          "climate_schedule",
				"timestamp":        map[string]any{"start": time.Now().Add(-1 * time.Hour).Format(time.RFC3339Nano)},
				"script_execution": "error",
				"error":            "template error",
			},
			{
				"run_id":           "run-002",
				"domain":           "automation",
				"item_id":          "morning_lights",
				"timestamp":        map[string]any{"start": time.Now().Add(-2 * time.Hour).Format(time.RFC3339Nano)},
				"script_execution": "finished",
			},
		},
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
		"/api/logbook/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[]")
		},
	})
	withFlagDir(t, ts.dir)

	old := flagAutoPattern
	flagAutoPattern = ""
	defer func() { flagAutoPattern = old }()
	oldLabel := flagAutoLabel
	flagAutoLabel = ""
	defer func() { flagAutoLabel = oldLabel }()
	oldFailing := flagAutoFailing
	flagAutoFailing = true
	defer func() { flagAutoFailing = oldFailing }()
	oldSince := flagSince
	flagSince = "24h"
	defer func() { flagSince = oldSince }()

	var buf bytes.Buffer
	// runAutoLs with --failing - should include only automations with errors
	if err := runAutoLs(listingCmd(context.Background(), "auto", "ls"), &buf); err != nil {
		t.Fatalf("runAutoLs --failing failed: %v", err)
	}
	out := buf.String()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("--failing rendered %d lines (header + rows), want header + 1 row: %q", len(lines), out)
	}
	header, row := lines[0], lines[1]
	for _, col := range []string{"runs_24h", "errors", "last_err"} {
		if !strings.Contains(header, col) {
			t.Errorf("--failing header missing %q column: %q", col, header)
		}
	}
	if !strings.HasPrefix(row, "climate_schedule ") {
		t.Errorf("row = %q, want the failing automation climate_schedule", row)
	}
	if strings.Contains(out, "morning_lights") {
		t.Errorf("--failing listed the automation whose only trace finished cleanly: %q", out)
	}
	// climate_schedule has exactly one trace in the window and it errored, so
	// runs_24h and errors are both 1. Reading them by column keeps the check
	// honest about which number is which.
	if got := tableCell(t, header, row, "runs_24h"); got != "1" {
		t.Errorf("runs_24h = %q, want 1", got)
	}
	if got := tableCell(t, header, row, "errors"); got != "1" {
		t.Errorf("errors = %q, want 1", got)
	}
	if got := tableCell(t, header, row, "last_err"); got == "" {
		t.Errorf("last_err is blank for an automation the fixture says errored: %q", row)
	}
}

// tableCell reads one cell out of a padded table row by column name. Splitting
// on whitespace does not work: area and labels are blank for these fixtures, so
// the nth whitespace-separated field is not the nth column.
func tableCell(t *testing.T, header, row, name string) string {
	t.Helper()
	cols := strings.Fields(header)
	starts := make([]int, len(cols))
	cursor := 0
	for i, col := range cols {
		off := strings.Index(header[cursor:], col)
		if off < 0 {
			t.Fatalf("column %q not found in header %q", col, header)
		}
		starts[i] = cursor + off
		cursor = starts[i] + len(col)
	}
	for i, col := range cols {
		if col != name {
			continue
		}
		if starts[i] >= len(row) {
			return ""
		}
		end := len(row)
		if i+1 < len(cols) && starts[i+1] < end {
			end = starts[i+1]
		}
		return strings.TrimSpace(row[starts[i]:end])
	}
	t.Fatalf("no %q column in header %q", name, header)
	return ""
}

// --- runTraceShow full JSON mode ---

func TestRunTraceShow_FullJSON(t *testing.T) {
	// Real trace/get wire shape: metadata at the top level, step map under "trace".
	traceJSON := `{"run_id":"run-001","domain":"automation","item_id":"climate_schedule","timestamp":{"start":"2026-01-01T10:00:00Z"},"script_execution":"finished","trace":{}}`

	ts := startCmdServer(t, map[string]any{
		"trace/get": json.RawMessage(traceJSON),
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagFull
	flagFull = true
	defer func() { flagFull = old }()

	var buf bytes.Buffer
	if err := runTraceShow(context.Background(), &buf, "automation.climate_schedule/run-001"); err != nil {
		t.Fatalf("runTraceShow --full failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "climate_schedule") {
		t.Errorf("output missing automation ID: %q", out)
	}
}

// --- runCCLogs unique mode ---

// TestRunCCLogs_Unique proves `cc logs --unique` collapses the component's
// repeats and reports how many there were, rather than silently discarding all
// but the first.
func TestRunCCLogs_Unique(t *testing.T) {
	ts := startErrorLogServer(t)
	withFlagDir(t, ts.dir)
	withCCLogsUnique(t, true)

	var buf bytes.Buffer
	if err := runCCLogs(context.Background(), &buf, "alpha", false); err != nil {
		t.Fatalf("runCCLogs --unique failed: %v", err)
	}
	out := buf.String()
	if got := strings.Count(out, "connection refused"); got != 1 {
		t.Errorf("cc logs --unique rendered alpha's repeated record %d times, want 1:\n%s", got, out)
	}
	if !regexp.MustCompile(`(?m)^log:\S+\s+2\b.*connection refused`).MatchString(out) {
		t.Errorf("cc logs --unique did not report the record with an id and a count of two:\n%s", out)
	}
}

// --- runEntHistAttr resample flag ---

func TestRunEntHistAttr_Resample(t *testing.T) {
	histData := `[[
		{"entity_id":"light.kitchen","state":"on","last_changed":"2026-01-01T10:00:00+00:00","attributes":{"brightness":200}},
		{"entity_id":"light.kitchen","state":"on","last_changed":"2026-01-01T11:00:00+00:00","attributes":{"brightness":255}},
		{"entity_id":"light.kitchen","state":"on","last_changed":"2026-01-01T12:00:00+00:00","attributes":{"brightness":100}}
	]]`

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/history/period/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, histData)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagSince
	flagSince = "24h"
	defer func() { flagSince = old }()
	oldAttr := flagEntAttr
	flagEntAttr = "brightness"
	defer func() { flagEntAttr = oldAttr }()
	oldResample := flagEntResample
	flagEntResample = "1h"
	defer func() { flagEntResample = oldResample }()

	var buf bytes.Buffer
	if err := runEntHist(context.Background(), &buf, io.Discard, "light.kitchen"); err != nil {
		t.Fatalf("runEntHist with resample failed: %v", err)
	}
	// Same bucketing as TestRunEntHist_NumericWithResample, but the series is
	// the `brightness` attribute rather than the state: 200 alone in the first
	// bucket, then 255 and 100 averaged to 177.50. The heading has to name the
	// attribute, otherwise the numbers cannot be told apart from the state
	// series of the same entity.
	out := buf.String()
	if !strings.HasPrefix(out, "light.kitchen [brightness]: 2 points\n") {
		t.Errorf("output does not report 2 resampled brightness points: %q", out)
	}
	values := histValueColumn(t, out)
	want := []string{"200.00", "177.50"}
	if len(values) != len(want) {
		t.Fatalf("value column = %v, want %v", values, want)
	}
	for i := range want {
		if values[i] != want[i] {
			t.Errorf("bucket %d value = %s, want %s (full output: %q)", i, values[i], want[i], out)
		}
	}
}

// --- runEntShow --full and --json paths ---

func TestRunEntShow_Full(t *testing.T) {
	stateData := map[string]any{
		"entity_id":    "sensor.temperature",
		"state":        "21.5",
		"last_changed": "2026-01-01T10:00:00Z",
		"last_updated": "2026-01-01T10:00:00Z",
		"attributes": map[string]any{
			"friendly_name":       "Temperature",
			"unit_of_measurement": "°C",
			"device_class":        "temperature",
			"state_class":         "measurement",
			"extra_attr":          "some value",
		},
	}
	stateJSON, _ := json.Marshal(stateData)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states/sensor.temperature": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(stateJSON)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagFull
	flagFull = true
	defer func() { flagFull = old }()
	oldJSON := flagJSON
	flagJSON = false
	defer func() { flagJSON = oldJSON }()

	var buf bytes.Buffer
	if err := runEntShow(context.Background(), &buf, "sensor.temperature"); err != nil {
		t.Fatalf("runEntShow --full failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "sensor.temperature") {
		t.Errorf("output missing entity ID: %q", out)
	}
	if !strings.Contains(out, "extra_attr") {
		t.Errorf("output missing extra attribute: %q", out)
	}
}

func TestRunEntShow_JSONOutput(t *testing.T) {
	stateData := map[string]any{
		"entity_id":  "sensor.temp2",
		"state":      "21.5",
		"attributes": map[string]any{},
	}
	stateJSON, _ := json.Marshal(stateData)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/states/sensor.temp2": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(stateJSON)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagJSON
	flagJSON = true
	defer func() { flagJSON = old }()
	oldFull := flagFull
	flagFull = false
	defer func() { flagFull = oldFull }()

	var buf bytes.Buffer
	if err := runEntShow(context.Background(), &buf, "sensor.temp2"); err != nil {
		t.Fatalf("runEntShow --json failed: %v", err)
	}
	if !strings.Contains(buf.String(), "sensor.temp2") {
		t.Errorf("output missing entity ID in JSON: %q", buf.String())
	}
}

// --- runDashShow edge cases ---

func TestRunDashShow_NoViews(t *testing.T) {
	dashConfig := map[string]any{"views": []any{}}
	ts := startCmdServer(t, map[string]any{
		"lovelace/config": dashConfig,
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashRaw
	flagDashRaw = false
	defer func() { flagDashRaw = old }()
	oldView := flagDashView
	flagDashView = ""
	defer func() { flagDashView = oldView }()

	var buf bytes.Buffer
	if err := runDashShow(context.Background(), &buf, ""); err != nil {
		t.Fatalf("runDashShow empty views failed: %v", err)
	}
	if !strings.Contains(buf.String(), "no views") {
		t.Errorf("output = %q, want 'no views'", buf.String())
	}
}

func TestRunDashShow_ViewFlag(t *testing.T) {
	dashConfig := map[string]any{
		"views": []map[string]any{
			{"title": "Main", "path": "main"},
			{"title": "Energy", "path": "energy"},
		},
	}
	ts := startCmdServer(t, map[string]any{
		"lovelace/config": dashConfig,
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashRaw
	flagDashRaw = false
	defer func() { flagDashRaw = old }()
	oldView := flagDashView
	flagDashView = "energy"
	defer func() { flagDashView = oldView }()

	var buf bytes.Buffer
	if err := runDashShow(context.Background(), &buf, ""); err != nil {
		t.Fatalf("runDashShow --view failed: %v", err)
	}
	if !strings.Contains(buf.String(), "energy") {
		t.Errorf("output missing view: %q", buf.String())
	}
}

// --- runScriptShow with WS trace data ---

func TestRunScriptShow_WithTraces(t *testing.T) {
	stateData := map[string]any{
		"entity_id":    "script.welcome_home",
		"state":        "off",
		"last_changed": "2026-01-01T10:00:00Z",
		"last_updated": "2026-01-01T10:00:00Z",
		"attributes": map[string]any{
			"friendly_name":  "Welcome Home",
			"mode":           "single",
			"last_triggered": "2026-01-01T10:00:00Z",
		},
	}
	stateJSON, _ := json.Marshal(stateData)

	// trace/list returns a flat array of TraceSummary objects
	traces := []map[string]any{
		{
			"run_id":           "run-001",
			"domain":           "script",
			"item_id":          "welcome_home",
			"timestamp":        map[string]any{"start": "2026-01-01T10:00:00Z"},
			"script_execution": "finished",
			"last_step":        "action/0",
		},
	}

	ts := startCmdServer(t, map[string]any{
		"trace/list": traces,
	}, map[string]http.HandlerFunc{
		"/api/states/script.welcome_home": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(stateJSON)
		},
	})
	withFlagDir(t, ts.dir)

	var buf bytes.Buffer
	if err := runScriptShow(context.Background(), &buf, "welcome_home"); err != nil {
		t.Fatalf("runScriptShow with traces failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "script.welcome_home") {
		t.Errorf("output missing entity ID: %q", out)
	}
	if !strings.Contains(out, "run-001") && !strings.Contains(out, "trc:") {
		t.Errorf("output missing trace info: %q", out)
	}
}

// --- runDashCreate confirm path ---

func TestRunDashCreate_Confirm(t *testing.T) {
	dashboard := map[string]any{
		"id":              "new-dash",
		"url_path":        "new-dash",
		"title":           "New Dashboard",
		"mode":            "storage",
		"show_in_sidebar": true,
		"require_admin":   false,
	}
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/create": dashboard,
	}, nil)
	withFlagDir(t, ts.dir)

	old := flagDashConfirm
	flagDashConfirm = true
	defer func() { flagDashConfirm = old }()
	oldURL := flagDashURLPath
	flagDashURLPath = "new-dash"
	defer func() { flagDashURLPath = oldURL }()
	oldTitle := flagDashTitle
	flagDashTitle = "New Dashboard"
	defer func() { flagDashTitle = oldTitle }()

	var buf bytes.Buffer
	if err := runDashCreate(context.Background(), &buf); err != nil {
		t.Fatalf("runDashCreate --confirm failed: %v", err)
	}
	if !strings.Contains(buf.String(), "created dashboard") {
		t.Errorf("output = %q, want 'created dashboard'", buf.String())
	}
}

// --- runEntAnomalies with numeric anomaly ---

func TestRunEntAnomalies_WithAnomaly(t *testing.T) {
	// Provide a large gap in the data → DetectAll should find a gap anomaly
	// Points spread over 10 hours with a 4-hour gap in the middle
	now := time.Now()
	histData := fmt.Sprintf(`[[
		{"entity_id":"sensor.power","state":"100.0","last_changed":"%s"},
		{"entity_id":"sensor.power","state":"101.0","last_changed":"%s"},
		{"entity_id":"sensor.power","state":"102.0","last_changed":"%s"}
	]]`,
		now.Add(-10*time.Hour).Format(time.RFC3339),
		now.Add(-9*time.Hour).Format(time.RFC3339),
		now.Add(-1*time.Hour).Format(time.RFC3339), // 8h gap before last point
	)

	ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
		"/api/history/period/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, histData)
		},
	})
	withFlagDir(t, ts.dir)

	old := flagSince
	flagSince = "24h"
	defer func() { flagSince = old }()

	var buf bytes.Buffer
	// runEntAnomalies with a 8h gap → should detect gap anomaly
	if err := runEntAnomalies(context.Background(), &buf, "sensor.power"); err != nil {
		t.Fatalf("runEntAnomalies with anomaly failed: %v", err)
	}
	// The fixture holds exactly one defect — the 8h reporting gap between the
	// second and third sample — and the values themselves (100/101/102) are
	// unremarkable. So the count, the kind and the measured gap are all pinned:
	// "1 anomalies" alone would pass on a spike or a flap detected by accident.
	out := buf.String()
	if !strings.HasPrefix(out, "sensor.power: 1 anomalies\n") {
		t.Errorf("output does not report exactly one anomaly for sensor.power: %q", out)
	}
	if !strings.Contains(out, "gap") {
		t.Errorf("anomaly is not classified as a gap: %q", out)
	}
	if !strings.Contains(out, "no data for 8h0m0s") {
		t.Errorf("gap detail does not report the 8h hole in the fixture: %q", out)
	}
}

// --- runAutoLs with registry context (fetchRegistryContext body) ---

func TestRunAutoLs_WithRegistryContext(t *testing.T) {
	states := []map[string]any{
		{"entity_id": "automation.climate_schedule", "state": "on", "last_changed": "2026-01-01T10:00:00Z"},
	}
	statesJSON, _ := json.Marshal(states)

	ts := startCmdServer(t, map[string]any{
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "automation.climate_schedule", "area_id": "living_room", "labels": []string{}},
		},
		"config/area_registry/list": []map[string]any{
			{"area_id": "living_room", "name": "Living Room", "labels": []string{}, "floor_id": ""},
		},
		"config/label_registry/list": []map[string]any{
			{"label_id": "energy", "name": "Energy", "color": "", "icon": "", "description": ""},
		},
		"config/floor_registry/list": []map[string]any{
			{"floor_id": "ground", "name": "Ground Floor", "level": 0, "aliases": []string{}},
		},
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(statesJSON)
		},
		"/api/logbook/": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[]")
		},
	})
	withFlagDir(t, ts.dir)

	old := flagAutoPattern
	flagAutoPattern = ""
	defer func() { flagAutoPattern = old }()
	oldLabel := flagAutoLabel
	flagAutoLabel = ""
	defer func() { flagAutoLabel = oldLabel }()
	oldFailing := flagAutoFailing
	flagAutoFailing = false
	defer func() { flagAutoFailing = oldFailing }()
	oldSince := flagSince
	flagSince = "24h"
	defer func() { flagSince = oldSince }()

	var buf bytes.Buffer
	if err := runAutoLs(listingCmd(context.Background(), "auto", "ls"), &buf); err != nil {
		t.Fatalf("runAutoLs with registry failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "climate_schedule") {
		t.Errorf("output missing automation: %q", out)
	}
}

// An entity HA holds no state for, and for which the recorder returns nothing,
// is indistinguishable from a mistyped entity_id — and must be reported as one
// rather than as an empty answer at exit 0. `ent show` always 404'd here; these
// three did not, so a typo read as a verified negative.
func TestEntCommands_UnknownEntityIsAnError(t *testing.T) {
	emptyHistory := map[string]http.HandlerFunc{
		"/api/history/period/": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[[]]")
		},
		"/api/logbook/": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "[]")
		},
	}

	old := flagSince
	flagSince = "24h"
	defer func() { flagSince = old }()
	oldAttr := flagEntAttr
	flagEntAttr = ""
	defer func() { flagEntAttr = oldAttr }()

	for name, run := range map[string]func(context.Context, io.Writer, string) error{
		"hist": func(ctx context.Context, w io.Writer, id string) error {
			return runEntHist(ctx, w, io.Discard, id)
		},
		"anomalies": runEntAnomalies,
		"who":       runEntWho,
	} {
		t.Run(name, func(t *testing.T) {
			ts := startCmdServer(t, map[string]any{}, emptyHistory)
			withFlagDir(t, ts.dir)

			var buf bytes.Buffer
			err := run(context.Background(), &buf, "sensor.not_a_real_entity")
			if err == nil {
				t.Errorf("ent %s returned nil for an entity with no state and no history; output: %q",
					name, buf.String())
			}
		})
	}
}

// `log --since` and `cc logs --since` used to accept a value and ignore it
// completely. They now narrow the buffer client-side when the flag is actually
// passed, and leave the whole buffer alone when it is not — honouring the 24h
// default would hide older entries that HA's buffer still holds, which is the
// opposite of what this command is for.
func TestApplyLogSince(t *testing.T) {
	old := flagSince
	defer func() { flagSince = old }()

	now := time.Now()
	entries := []analyze.LogEntry{
		{Timestamp: now.Add(-30 * time.Minute).Format("2006-01-02 15:04:05.000"), Message: "recent"},
		{Timestamp: now.Add(-72 * time.Hour).Format("2006-01-02 15:04:05.000"), Message: "old"},
	}

	flagSince = "1h"
	got, err := applyLogSince(entries, false)
	if err != nil {
		t.Fatalf("applyLogSince(unset): %v", err)
	}
	if len(got) != 2 {
		t.Errorf("an unset --since must not narrow anything, got %d of 2 entries", len(got))
	}

	got, err = applyLogSince(entries, true)
	if err != nil {
		t.Fatalf("applyLogSince(set): %v", err)
	}
	if len(got) != 1 || got[0].Message != "recent" {
		t.Errorf("--since 1h kept %+v, want only the recent entry", got)
	}

	flagSince = "not-a-duration"
	if _, err := applyLogSince(entries, true); err == nil {
		t.Error("an unparseable --since must be an error, not a silently skipped filter")
	}
}
