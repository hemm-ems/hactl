package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func writeEnv(t *testing.T, dir, haURL string) {
	t.Helper()
	content := "HA_URL=" + haURL + "\nHA_TOKEN=test\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// configEntriesServer serves HA's config-entry list plus whatever the caller
// adds, and records every non-list request — so a test can prove a dry run
// resolved its target (a GET) without performing the write (a DELETE).
func configEntriesServer(t *testing.T, entries string, extra http.HandlerFunc) (*httptest.Server, *[]string) {
	t.Helper()
	var writes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/config/config_entries/entry" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(entries))
			return
		}
		writes = append(writes, r.Method+" "+r.URL.Path)
		if extra != nil {
			extra(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, &writes
}

const oneConfigEntry = `[{"entry_id":"abc123","domain":"mqtt","title":"MQTT","state":"loaded","supports_options":true}]`

// TestConfigDeleteDryRunRefusesUnknownEntry is the inverted assertion: an
// entry_id HA does not have must fail the preview, not plan a removal.
func TestConfigDeleteDryRunRefusesUnknownEntry(t *testing.T) {
	srv, writes := configEntriesServer(t, oneConfigEntry, nil)

	dir := t.TempDir()
	writeEnv(t, dir, srv.URL)

	flagConfigConfirm = false
	buf := new(bytes.Buffer)
	rootCmd.SetOut(buf)
	rootCmd.SetErr(buf)
	rootCmd.SetArgs([]string{"config", "delete", "no_such_entry", "--dir", dir})

	if err := rootCmd.Execute(); err == nil {
		t.Fatalf("dry-run planned a delete for an entry HA does not have:\n%s", buf.String())
	}
	if len(*writes) != 0 {
		t.Errorf("refused dry-run still performed a write: %v", *writes)
	}
}

// configDeleteRig is an instance with a kitchen_sink entry that owns a hub,
// the hub's child outlet and a deviceless sensor, a template helper's entity
// sitting on the hub, and a demo lamp of its own entry.
type configDeleteRig struct {
	*cmdTestServer

	t *testing.T

	mu       sync.Mutex
	removed  bool
	stuck    bool // the registries still list switch.hub after the delete
	extra    int  // more kitchen_sink entities, for the cap
	state    string
	grepBody func(term string) string
	energy   any
	deletes  []string
}

func newConfigDeleteRig(t *testing.T, withCompanion bool) *configDeleteRig {
	t.Helper()
	r := &configDeleteRig{
		t:     t,
		state: "loaded",
		grepBody: func(term string) string {
			return fmt.Sprintf(`{"term":%q,"regex":true,"hits":[],"total":0,"truncated":false,"sources":[],"searched":`+refSearchedAll+`}`, term)
		},
		energy: wsErrorResponse{Code: "not_found", Message: "No prefs"},
	}
	ws := map[string]any{
		"config/device_registry/list": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			out := []any{ddDevice("lamp", "Lamp", "demo")}
			if !r.removed {
				out = append(out, ddDevice("hub", "Hub", "ks"), ddDevice("outlet", "Outlet", "ks", "parent_device_id", "hub"))
			}
			return out
		}),
		"config/entity_registry/list": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			tplDevice := any("hub")
			out := []any{ddEntity("light.lamp", "lamp", "demo", false)}
			if r.removed {
				tplDevice = nil
			}
			tpl := ddEntity("sensor.tpl_on_hub", "", "tpl", false)
			tpl["device_id"] = tplDevice
			out = append(out, tpl)
			if !r.removed || r.stuck {
				out = append(out, ddEntity("switch.hub", "hub", "ks", false))
			}
			if !r.removed {
				loose := ddEntity("sensor.ks_loose", "", "ks", true)
				loose["device_id"] = nil
				out = append(out, ddEntity("switch.outlet", "outlet", "ks", false), loose)
				for i := range r.extra {
					out = append(out, ddEntity(fmt.Sprintf("sensor.ks_extra_%02d", i), "hub", "ks", false))
				}
			}
			return out
		}),
		"energy/get_prefs": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.energy
		}),
		"lovelace/dashboards/list": []any{},
		"lovelace/config":          dashboardConfigWith("light.lamp"),
	}
	httpH := map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, _ *http.Request) {
			r.mu.Lock()
			state := r.state
			r.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"entry_id": "ks", "domain": "kitchen_sink", "title": "Kitchen Sink", "state": state, "source": "import"},
				map[string]any{"entry_id": "tpl", "domain": "template", "title": "Tpl", "state": "loaded", "source": "user"},
				map[string]any{"entry_id": "demo", "domain": "demo", "title": "Demo", "state": "loaded", "source": "import"},
			})
		},
		"/api/config/config_entries/entry/": func(w http.ResponseWriter, req *http.Request) {
			r.mu.Lock()
			r.deletes = append(r.deletes, req.Method+" "+req.URL.Path)
			if req.Method == http.MethodDelete {
				r.removed = true
			}
			r.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"require_restart":false}`))
		},
		"/v1/ref/grep": func(w http.ResponseWriter, req *http.Request) {
			r.mu.Lock()
			body := r.grepBody(req.URL.Query().Get("term"))
			r.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, body)
		},
	}
	r.cmdTestServer = startCmdServer(t, ws, httpH)
	if withCompanion {
		pointAtCompanion(t, r.cmdTestServer)
	}
	return r
}

func (r *configDeleteRig) run(args ...string) (string, error) {
	r.t.Helper()
	return runPolicyCLI(r.t, r.dir, append([]string{"config", "delete"}, args...)...)
}

func (r *configDeleteRig) sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.deletes...)
}

// TestConfigDeletePreviewIsTheDeleteContract — D-286: the dry run names the
// entry and its state (a loaded one warned), what goes (the entry's devices,
// the child of one, its entities with and without a device) and what stays
// detached (the template helper's entity on the hub), the reference search's
// verdict and scope, what it cannot see, and the undo. Nothing is written.
func TestConfigDeletePreviewIsTheDeleteContract(t *testing.T) {
	r := newConfigDeleteRig(t, true)
	out, err := r.run("ks", "--json")
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	d, _ := decodeObject(t, out)["details"].(map[string]any)
	list := func(key string) (float64, []any) {
		m, _ := d[key].(map[string]any)
		n, _ := m["count"].(float64)
		shown, _ := m["shown"].([]any)
		return n, shown
	}
	for key, want := range map[string]string{
		"devices_removed":   "[hub outlet]",
		"entities_removed":  "[switch.hub switch.outlet sensor.ks_loose]",
		"entities_detached": "[sensor.tpl_on_hub]",
	} {
		n, shown := list(key)
		if fmt.Sprint(shown) != want || int(n) != len(shown) {
			t.Errorf("%s = %v (count %v), want %s", key, shown, n, want)
		}
	}
	for key, want := range map[string]string{
		"entry_id":   "ks",
		"domain":     "kitchen_sink",
		"state":      "loaded — warning: Home Assistant unloads it first",
		"references": "none found in " + refSearchedWords + " and 1 of 1 dashboard(s)",
		"undo":       "creates a new entry",
	} {
		if got, _ := d[key].(string); !strings.Contains(got, want) {
			t.Errorf("%s = %q, want it to contain %q", key, got, want)
		}
	}
	if ns, _ := d["not_searched"].(string); !strings.Contains(ns, "the options of config entries other than helpers") {
		t.Errorf("not_searched = %q", ns)
	}
	if got := r.sent(); len(got) != 0 {
		t.Errorf("the preview wrote: %v", got)
	}

	r.mu.Lock()
	r.state = "setup_retry"
	r.mu.Unlock()
	out, _ = r.run("ks", "--json")
	if d, _ := decodeObject(t, out)["details"].(map[string]any); d["state"] != "setup_retry" {
		t.Errorf("a not-loaded entry's state = %v, want it plain", d["state"])
	}
}

// TestConfigDeletePreviewCapsItsLists — the lists name the first 20; the count
// is whole, in text and --json.
func TestConfigDeletePreviewCapsItsLists(t *testing.T) {
	r := newConfigDeleteRig(t, true)
	r.extra = 30
	out, err := r.run("ks", "--json")
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	d, _ := decodeObject(t, out)["details"].(map[string]any)
	m, _ := d["entities_removed"].(map[string]any)
	if shown, _ := m["shown"].([]any); m["count"] != float64(33) || len(shown) != configDeleteShown {
		t.Errorf("entities_removed = %v, want count 33 and %d shown", m, configDeleteShown)
	}
	out, err = r.run("ks")
	if err != nil || !strings.Contains(out, "the first 20 of 33") {
		t.Errorf("text preview: %v\n%s", err, out)
	}
}

// TestConfigDeleteReferenceBlocksUnlessForced — a reference to an entity the
// delete removes refuses it, naming where; one to a detached entity does not;
// --force-refs proceeds.
func TestConfigDeleteReferenceBlocksUnlessForced(t *testing.T) {
	r := newConfigDeleteRig(t, true)
	r.grepBody = ddGrepHit("sensor.ks_loose")
	for _, extra := range [][]string{nil, {"--confirm"}} {
		_, err := r.run(append([]string{"ks"}, extra...)...)
		if err == nil || !strings.Contains(err.Error(), "sensor.ks_loose in 1 place(s) (automations.yaml:") ||
			!strings.Contains(err.Error(), "--force-refs") {
			t.Errorf("%v: err = %v", extra, err)
		}
	}
	if got := r.sent(); len(got) != 0 {
		t.Fatalf("a referenced entry was deleted: %v", got)
	}

	r.grepBody = ddGrepHit("sensor.tpl_on_hub")
	if out, err := r.run("ks"); err != nil {
		t.Errorf("a reference to a detached entity refused the delete: %v\n%s", err, out)
	}

	r.grepBody = ddGrepHit("switch.hub")
	out, err := r.run("ks", "--force-refs", "--json")
	if err != nil {
		t.Fatalf("--force-refs preview: %v\n%s", err, out)
	}
	if d, _ := decodeObject(t, out)["details"].(map[string]any); !strings.HasPrefix(fmt.Sprint(d["references"]), "1 found in") {
		t.Errorf("references = %v", d["references"])
	}
}

// TestConfigDeleteRefusesAPartialSearch — no companion, or an energy
// configuration that could not be read, refuses; --allow-partial proceeds and
// says what went unread.
func TestConfigDeleteRefusesAPartialSearch(t *testing.T) {
	r := newConfigDeleteRig(t, false)
	_, err := r.run("ks")
	if err == nil || !strings.Contains(err.Error(), "config files could not be read") || !strings.Contains(err.Error(), "--allow-partial") {
		t.Errorf("no companion: err = %v", err)
	}
	out, err := r.run("ks", "--allow-partial")
	if err != nil || !strings.Contains(out, "config files unread") {
		t.Errorf("--allow-partial: %v\n%s", err, out)
	}

	r = newConfigDeleteRig(t, true)
	r.energy = wsErrorResponse{Code: "home_assistant_error", Message: "energy manager not ready"}
	_, err = r.run("ks")
	if err == nil || !strings.Contains(err.Error(), "the energy configuration could not be read") {
		t.Errorf("energy unread: err = %v", err)
	}
	out, err = r.run("ks", "--allow-partial")
	if err != nil || !strings.Contains(out, "energy configuration unread: ") {
		t.Errorf("energy unread, --allow-partial: %v\n%s", err, out)
	}
	if got := r.sent(); len(got) != 0 {
		t.Errorf("a partial search wrote: %v", got)
	}
}

// TestConfigDeleteConfirm — --confirm sends the DELETE once, carries HA's
// require_restart, reads the registries back and is quiet when they agree.
func TestConfigDeleteConfirm(t *testing.T) {
	r := newConfigDeleteRig(t, true)
	out, err := r.run("ks", "--confirm")
	if err != nil {
		t.Fatalf("--confirm: %v\n%s", err, out)
	}
	if got := r.sent(); len(got) != 1 || got[0] != "DELETE /api/config/config_entries/entry/ks" {
		t.Errorf("sent %v, want one DELETE of ks", got)
	}
	for _, want := range []string{"deleted config entry \"ks\"", "2 device(s) and 3 entities", "1 entities detached"} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "warning") {
		t.Errorf("a clean read-back warned:\n%s", out)
	}

	r = newConfigDeleteRig(t, true)
	out, err = r.run("ks", "--confirm", "--json")
	if d, _ := decodeObject(t, out)["details"].(map[string]any); err != nil || d["require_restart"] != false {
		t.Errorf("--json result: %v\n%s", err, out)
	}

	r = newConfigDeleteRig(t, true)
	r.stuck = true
	out, err = r.run("ks", "--confirm")
	if err != nil || !strings.Contains(out, "switch.hub is still registered") {
		t.Errorf("a left-behind entity: %v\n%s", err, out)
	}
}

// TestConfigDeleteAgainstAnOlderCompanion — a companion that does not report
// its sources searched the config files alone, and the preview says so instead
// of claiming ESPHome and the helpers' options.
func TestConfigDeleteAgainstAnOlderCompanion(t *testing.T) {
	r := newConfigDeleteRig(t, true)
	r.grepBody = func(term string) string {
		return fmt.Sprintf(`{"term":%q,"regex":true,"hits":[],"total":0,"truncated":false,"sources":[]}`, term)
	}
	out, err := r.run("ks", "--json")
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	d, _ := decodeObject(t, out)["details"].(map[string]any)
	if want := "none found in the config files, the energy configuration (none set up) and 1 of 1 dashboard(s) " +
		"(esphome/ and config-entry options not searched: " + olderCompanionNote + ")"; d["references"] != want {
		t.Errorf("references = %v\nwant %s", d["references"], want)
	}
	if ns, _ := d["not_searched"].(string); !strings.Contains(ns, "esphome/") || !strings.Contains(ns, olderCompanionNote) {
		t.Errorf("not_searched = %q", ns)
	}
}
