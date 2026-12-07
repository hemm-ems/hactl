package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hemm-ems/hactl/internal/policy"
)

// storageRig is a stubbed Home Assistant holding storage helpers the way HA
// does (oracle 2026-11-28, TestOracleStorageHelperIdentity): `<d>/create`
// mints the item id from the name and registers `<d>.<id>` with platform <d>
// and unique_id <id>; `<d>/update` replaces the item; `<d>/delete` removes the
// item, its registry entry and its state. No companion unless a test adds one.
type storageRig struct {
	ts       *cmdTestServer
	items    map[string][]map[string]any
	registry []map[string]any
	states   []map[string]any
	// failUpdate answers every `<d>/update` with an error.
	failUpdate bool
	// keepState leaves the state behind on a delete.
	keepState bool
	// onDelete runs before a delete is applied.
	onDelete func()
	mu       sync.Mutex
}

func newStorageRig(t *testing.T) *storageRig {
	t.Helper()
	r := &storageRig{items: map[string][]map[string]any{}}
	ws := map[string]any{
		"config/entity_registry/list": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			return slices.Clone(r.registry)
		}),
		"config/device_registry/list": []any{},
		"config/area_registry/list":   []any{},
		"config/label_registry/list":  []any{},
		"config/floor_registry/list":  []any{},
	}
	for _, d := range helperDomains {
		ws[d+"/list"] = wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			return slices.Clone(r.items[d])
		})
		ws[d+"/create"] = wsAnswer(func(cmd map[string]any) any { return r.create(d, cmd) })
		ws[d+"/update"] = wsAnswer(func(cmd map[string]any) any { return r.update(d, cmd) })
		ws[d+"/delete"] = wsAnswer(func(cmd map[string]any) any { return r.remove(d, cmd) })
	}
	r.ts = startCmdServer(t, ws, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			r.mu.Lock()
			defer r.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(r.states)
		},
	})
	return r
}

func requestFields(cmd map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range cmd {
		if k != "type" && k != "id" {
			out[k] = v
		}
	}
	return out
}

// add puts a storage item, its registry entry and its state in the rig.
func (r *storageRig) add(domain string, item map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, _ := item["id"].(string)
	r.items[domain] = append(r.items[domain], item)
	r.registry = append(r.registry, map[string]any{"entity_id": domain + "." + id, "platform": domain, "unique_id": id, "labels": []string{}})
	r.states = append(r.states, map[string]any{"entity_id": domain + "." + id, "state": "off",
		"attributes": map[string]any{"editable": true, "friendly_name": item["name"]}})
}

func (r *storageRig) create(domain string, cmd map[string]any) any {
	item := requestFields(cmd)
	id, _ := item["name"].(string)
	item["id"] = id
	r.add(domain, item)
	return item
}

func (r *storageRig) update(domain string, cmd map[string]any) any {
	if r.failUpdate {
		return wsErrorResponse{Code: "invalid_format", Message: "extra keys not allowed @ data['bogus']"}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	fields := requestFields(cmd)
	id, _ := fields[domain+"_id"].(string)
	delete(fields, domain+"_id")
	for i, it := range r.items[domain] {
		if it["id"] == id {
			fields["id"] = id
			r.items[domain][i] = fields
			return fields
		}
	}
	return wsErrorResponse{Code: "not_found", Message: "Unable to find " + domain + "_id " + id}
}

func (r *storageRig) remove(domain string, cmd map[string]any) any {
	if r.onDelete != nil {
		r.onDelete()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	id, _ := cmd[domain+"_id"].(string)
	n := len(r.items[domain])
	r.items[domain] = slices.DeleteFunc(r.items[domain], func(it map[string]any) bool { return it["id"] == id })
	if len(r.items[domain]) == n {
		return wsErrorResponse{Code: "not_found", Message: "Unable to find " + domain + "_id " + id}
	}
	r.registry = slices.DeleteFunc(r.registry, func(e map[string]any) bool {
		return e["platform"] == domain && e["unique_id"] == id
	})
	if !r.keepState {
		r.states = slices.DeleteFunc(r.states, func(s map[string]any) bool { return s["entity_id"] == domain+"."+id })
	}
	return nil
}

func (r *storageRig) count(typ string) int {
	r.ts.mu.Lock()
	defer r.ts.mu.Unlock()
	return r.ts.cmdCounts[typ]
}

func (r *storageRig) params(typ string) map[string]any {
	r.ts.mu.Lock()
	defer r.ts.mu.Unlock()
	return r.ts.cmdParams[typ]
}

// runStorageCreate runs `helper create <domain> --source storage -f <file>`.
func runStorageCreate(t *testing.T, dir, domain, content string, confirm bool) (string, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "helper.yaml")
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil { //nolint:gosec // the test's own temp dir
		t.Fatal(err)
	}
	withFlagDir(t, dir)
	oldFile, oldConfirm, oldSource := flagHelperFile, flagHelperConfirm, flagHelperSource
	flagHelperFile, flagHelperConfirm, flagHelperSource = file, confirm, helperSourceStorage
	defer func() { flagHelperFile, flagHelperConfirm, flagHelperSource = oldFile, oldConfirm, oldSource }()
	var buf bytes.Buffer
	err := runHelperCreate(context.Background(), &buf, domain)
	return buf.String(), err
}

func runStorageDelete(t *testing.T, dir, ref string, confirm bool) (string, error) {
	t.Helper()
	withFlagDir(t, dir)
	oldConfirm := flagHelperConfirm
	flagHelperConfirm = confirm
	defer func() { flagHelperConfirm = oldConfirm }()
	var buf bytes.Buffer
	err := runHelperDelete(context.Background(), &buf, ref)
	return buf.String(), err
}

// TestHelperCreateRefusalNamesTheStorageRoute — #180: on an instance that
// writes `input_boolean:` inline, the YAML route can only refuse, and the
// refusal is where the caller learns that a route which works exists (D-239).
// A probe that could not be asked names no route: it says nothing about the
// layout.
func TestHelperCreateRefusalNamesTheStorageRoute(t *testing.T) {
	const reason = "Home Assistant reads input_boolean config, but not from a file this route can extend: " +
		"'input_boolean:' is defined inline, and appending to an inline mapping is not safe."
	refused := func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, fmt.Sprintf(`{"error":{"code":400,"message":%q}}`, reason), http.StatusBadRequest)
	}
	inline := jsonRoute(fmt.Sprintf(`{"domain":"input_boolean","wired":false,"reason":%q}`, reason))
	unreachable := func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"code":404,"message":"not found"}}`, http.StatusNotFound)
	}
	// A wired preview plans the create, so "wired" is a confirmed run only.
	for _, tc := range []struct {
		name    string
		wiring  func(w http.ResponseWriter, r *http.Request)
		confirm bool
		names   bool
	}{
		{"inline", inline, false, true},
		{"inline", inline, true, true},
		{"wired", jsonRoute(`{"domain":"input_boolean","wired":true,"reason":""}`), true, false},
		{"probe unreachable", unreachable, false, false},
		{"probe unreachable", unreachable, true, false},
	} {
		confirm := tc.confirm
		t.Run(fmt.Sprintf("%s/confirm=%v", tc.name, confirm), func(t *testing.T) {
			dir := helperFamilyEnv(t, map[string]func(http.ResponseWriter, *http.Request){
				"/v1/config/wiring": tc.wiring,
				"/v1/config/helper": refused,
			})
			withFlagDir(t, dir)
			file := filepath.Join(dir, "probe.yaml")
			if err := os.WriteFile(file, []byte("probe:\n  name: Probe\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			oldFile, oldSource, oldConfirm := flagHelperFile, flagHelperSource, flagHelperConfirm
			flagHelperFile, flagHelperSource, flagHelperConfirm = file, helperSourceYAML, confirm
			defer func() { flagHelperFile, flagHelperSource, flagHelperConfirm = oldFile, oldSource, oldConfirm }()

			err := runHelperCreate(context.Background(), &bytes.Buffer{}, "input_boolean")
			if err == nil {
				t.Fatal("the YAML route went ahead on an inline layout")
			}
			if confirm && !strings.Contains(err.Error(), reason) {
				t.Errorf("the confirmed refusal %v lost the companion's reason", err)
			}
			if tc.names && (!strings.Contains(err.Error(), reason) || !strings.Contains(err.Error(), "\nhint: `hactl helper create input_boolean --source storage`")) {
				t.Errorf("refusal = %v, want the companion's reason and the storage route on a line of its own", err)
			}
			if !tc.names && strings.Contains(err.Error(), "--source storage") {
				t.Errorf("the storage route was named without a not-wired verdict: %v", err)
			}
		})
	}
}

// TestHelperCreateStorageNeedsNoCompanion — the storage route is Home
// Assistant's own API; an instance with no companion configured gets a plan
// and a create (D-239), in all nine domains — input_button included, which the
// YAML route has no schema for.
func TestHelperCreateStorageNeedsNoCompanion(t *testing.T) {
	r := newStorageRig(t)
	if env, err := os.ReadFile(filepath.Join(r.ts.dir, ".env")); err != nil || strings.Contains(string(env), "COMPANION") {
		t.Fatalf("the rig configures a companion: %s %v", env, err)
	}
	for _, d := range helperDomains {
		out, err := runStorageCreate(t, r.ts.dir, d, "pg_store:\n  icon: mdi:test-tube\n", false)
		if err != nil {
			t.Fatalf("%s preview without a companion: %v", d, err)
		}
		if !strings.Contains(out, "dry-run: would create helper") || !strings.Contains(out, d+".pg_store") {
			t.Errorf("%s preview does not name the entity it would mint:\n%s", d, out)
		}
		if _, err := runStorageCreate(t, r.ts.dir, d, "pg_store:\n  icon: mdi:test-tube\n", true); err != nil {
			t.Fatalf("%s create without a companion: %v", d, err)
		}
	}
	if got := r.count("input_button/create"); got != 1 {
		t.Errorf("input_button/create sent %d times, want 1", got)
	}
	// The domain set is the storage one, not the YAML one, and still closed.
	if _, err := runStorageCreate(t, r.ts.dir, "script", "pg_store: {}\n", false); err == nil ||
		!strings.Contains(err.Error(), "input_button") {
		t.Errorf("script with --source storage = %v, want the nine storage domains named", err)
	}
}

// TestHelperCreateStorageWritesOnceWhenTheNameIsTheKey — D-240: the create
// sends the key as the name, so a body without a name, or with the key as its
// name, is one write and no update.
func TestHelperCreateStorageWritesOnceWhenTheNameIsTheKey(t *testing.T) {
	for _, body := range []string{"pg_store:\n  icon: mdi:x\n", "pg_store:\n  name: pg_store\n  icon: mdi:x\n"} {
		r := newStorageRig(t)
		out, err := runStorageCreate(t, r.ts.dir, "input_boolean", body, true)
		if err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		if r.count("input_boolean/create") != 1 || r.count("input_boolean/update") != 0 {
			t.Errorf("%q: create %d, update %d; want one create and no update", body,
				r.count("input_boolean/create"), r.count("input_boolean/update"))
		}
		p := r.params("input_boolean/create")
		if p["name"] != "pg_store" || p["icon"] != "mdi:x" {
			t.Errorf("%q: create sent %v, want name pg_store and the icon", body, p)
		}
		if !strings.Contains(out, "entity_id: input_boolean.pg_store") {
			t.Errorf("%q: result does not report the registered entity:\n%s", body, out)
		}
	}
}

// TestHelperCreateStorageSecondWriteCarriesTheFullBody — D-240: Home
// Assistant's update replaces the item, so the display-name write resends
// every field; an update with the name alone would drop the icon and initial
// the create just set (oracle 2026-11-28).
func TestHelperCreateStorageSecondWriteCarriesTheFullBody(t *testing.T) {
	r := newStorageRig(t)
	out, err := runStorageCreate(t, r.ts.dir, "input_boolean",
		"pg_store:\n  name: Store Display\n  icon: mdi:x\n  initial: true\n", true)
	if err != nil {
		t.Fatal(err)
	}
	c := r.params("input_boolean/create")
	if c["name"] != "pg_store" || c["icon"] != "mdi:x" || c["initial"] != true {
		t.Errorf("create sent %v, want name pg_store with icon and initial", c)
	}
	u := r.params("input_boolean/update")
	if u["input_boolean_id"] != "pg_store" || u["name"] != "Store Display" || u["icon"] != "mdi:x" || u["initial"] != true {
		t.Errorf("update sent %v, want every field and the display name, addressed by the key", u)
	}
	r.mu.Lock()
	item := r.items["input_boolean"][0]
	r.mu.Unlock()
	if item["name"] != "Store Display" || item["icon"] != "mdi:x" {
		t.Errorf("the stored item is %v after the two writes", item)
	}
	if !strings.Contains(out, "entity_id: input_boolean.pg_store") {
		t.Errorf("result:\n%s", out)
	}
}

// TestHelperCreateStorageReportsAFailedSecondWrite — D-240: when the
// display-name write fails, the helper exists under its key; the error says so
// and what failed, and the exit is non-zero.
func TestHelperCreateStorageReportsAFailedSecondWrite(t *testing.T) {
	r := newStorageRig(t)
	r.failUpdate = true
	_, err := runStorageCreate(t, r.ts.dir, "input_boolean", "pg_store:\n  name: Store Display\n", true)
	if err == nil {
		t.Fatal("a failed second write reported success")
	}
	for _, want := range []string{"was created", "pg_store", "Store Display", "extra keys not allowed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

// TestHelperCreateStorageRefusesWhatWouldBeSuffixed — D-241: Home Assistant
// does not refuse a create whose address is taken, it succeeds as `<key>_2`
// or `<domain>.<key>_2`. Each holder of the address alone produces a suffix,
// so each alone is refused, in the preview and again in the confirmed run, and
// nothing is sent.
func TestHelperCreateStorageRefusesWhatWouldBeSuffixed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(r *storageRig)
		want  string
	}{
		{"in the states", func(r *storageRig) {
			r.states = append(r.states, map[string]any{"entity_id": "input_boolean.pg_store", "state": "on", "attributes": map[string]any{}})
		}, "in Home Assistant's states"},
		{"an entity_id in the registry", func(r *storageRig) {
			r.registry = append(r.registry, map[string]any{"entity_id": "input_boolean.pg_store", "platform": "template", "unique_id": "u1"})
		}, `platform "template"`},
		{"an item with the id", func(r *storageRig) {
			r.items["input_boolean"] = append(r.items["input_boolean"], map[string]any{"id": "pg_store", "name": "Other"})
		}, `storage input_boolean helper with id "pg_store"`},
		{"a registry entry with the unique_id", func(r *storageRig) {
			r.registry = append(r.registry, map[string]any{"entity_id": "input_boolean.renamed", "platform": "input_boolean", "unique_id": "pg_store"})
		}, `unique_id "pg_store"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newStorageRig(t)
			tc.setup(r)
			for _, confirm := range []bool{false, true} {
				_, err := runStorageCreate(t, r.ts.dir, "input_boolean", "pg_store:\n  icon: mdi:x\n", confirm)
				if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "pg_store_2") {
					t.Errorf("confirm=%v: %v, want a refusal naming %q and the suffix", confirm, err, tc.want)
				}
			}
			if n := r.count("input_boolean/create"); n != 0 {
				t.Errorf("a refused create was sent %d times", n)
			}
		})
	}
}

// TestHelperStorageCreateRefusedWhenConfigEditIsDenied — D-242: the
// display-name write is edit on the helper's config, and the plan names it, so
// a policy that denies it refuses the preview before anything is sent — while
// a create that needs no second write passes the same policy.
func TestHelperStorageCreateRefusedWhenConfigEditIsDenied(t *testing.T) {
	r := newStorageRig(t)
	body := "version: 1\nactive: agent\nprofiles:\n  agent:\n    deny:\n      \"helper:*/*/config\": [edit]\n"
	if err := os.WriteFile(filepath.Join(r.ts.dir, policy.FileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	write := func(content string) string {
		f := filepath.Join(t.TempDir(), "h.yaml")
		if err := os.WriteFile(f, []byte(content), 0o600); err != nil { //nolint:gosec // f is under t.TempDir(), not user input
			t.Fatal(err)
		}
		return f
	}

	out, err := runPolicyCLI(t, r.ts.dir, "helper", "create", "input_boolean", "--source", "storage",
		"-f", write("pg_store:\n  name: Store Display\n"))
	if err == nil || policyErrorClass(err) != "policy_denied" {
		t.Fatalf("a display-name create under a config-edit deny: %v (class %q)\n%s", err, policyErrorClass(err), out)
	}
	if !strings.Contains(out, "edit helper:input_boolean/pg_store/config") {
		t.Errorf("the refusal does not name the denied write:\n%s", out)
	}

	out, err = runPolicyCLI(t, r.ts.dir, "helper", "create", "input_boolean", "--source", "storage",
		"-f", write("pg_store:\n  icon: mdi:x\n"))
	if err != nil {
		t.Fatalf("a create with no second write was refused: %v\n%s", err, out)
	}
	if n := r.count("input_boolean/create") + r.count("input_boolean/update"); n != 0 {
		t.Errorf("a preview sent %d writes", n)
	}
}

// TestHelperDeleteStorageWritesTheBackupFirst — D-243: a storage helper's
// definition lives only in `.storage`, so the delete keeps a copy first, as a
// `-f` file the storage create takes back; it is on disk before the delete is
// sent, and the read-back confirms the registry entry and state went with it.
func TestHelperDeleteStorageWritesTheBackupFirst(t *testing.T) {
	r := newStorageRig(t)
	r.add("input_boolean", map[string]any{"id": "anwesenheit_flur", "name": "Anwesenheit Flur", "icon": "mdi:walk"})
	backupDir := filepath.Join(r.ts.dir, "backups", "helpers")
	var atDelete []os.DirEntry
	r.onDelete = func() { atDelete, _ = os.ReadDir(backupDir) }

	out, err := runStorageDelete(t, r.ts.dir, "input_boolean.anwesenheit_flur", false)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if !strings.Contains(out, "dry-run: would delete helper") || !strings.Contains(out, "storage") {
		t.Errorf("preview:\n%s", out)
	}
	if entries, _ := os.ReadDir(backupDir); len(entries) != 0 {
		t.Fatalf("the preview wrote a backup: %v", entries)
	}

	out, err = runStorageDelete(t, r.ts.dir, "input_boolean.anwesenheit_flur", true)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(atDelete) != 1 {
		t.Fatalf("backups present when the delete was sent: %v, want exactly one", atDelete)
	}
	backup := filepath.Join(backupDir, atDelete[0].Name())
	if !strings.Contains(out, backup) || !strings.Contains(out, "--source storage -f "+backup) {
		t.Errorf("the result does not print the backup and how to use it:\n%s", out)
	}
	if strings.Contains(out, "warning") {
		t.Errorf("the read-back warned although the registry entry and state are gone:\n%s", out)
	}
	if r.params("input_boolean/delete")["input_boolean_id"] != "anwesenheit_flur" {
		t.Errorf("delete sent %v", r.params("input_boolean/delete"))
	}
	if n := r.count("config/entity_registry/remove"); n != 0 {
		t.Errorf("sent entity_registry/remove %d times; HA's delete removes the entry itself", n)
	}

	// The backup is a create input, and it makes the same helper again.
	data, err := os.ReadFile(backup) //nolint:gosec // the path the command printed, in the test's temp dir
	if err != nil {
		t.Fatal(err)
	}
	id, body, err := helperCreateID(string(data))
	if err != nil || id != "anwesenheit_flur" || body["name"] != "Anwesenheit Flur" || body["icon"] != "mdi:walk" {
		t.Fatalf("backup %q decodes to %q %v %v", data, id, body, err)
	}
	if _, has := body["id"]; has {
		t.Errorf("the backup repeats the id inside the body: %s", data)
	}
	if _, err := runStorageCreate(t, r.ts.dir, "input_boolean", string(data), true); err != nil {
		t.Fatalf("re-creating from the backup: %v", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.items["input_boolean"]) != 1 || r.items["input_boolean"][0]["name"] != "Anwesenheit Flur" ||
		r.registry[0]["entity_id"] != "input_boolean.anwesenheit_flur" {
		t.Errorf("re-created as %v / %v", r.items["input_boolean"], r.registry)
	}
}

// TestHelperDeleteStorageAcceptsTheEntityID — D-243: the entity_id form needs
// no companion and resolves through the registry and `<d>/list`, renamed
// entity included; the bare id the companion resolves as storage takes the
// same route. An entity_id that is not a storage item is refused, naming what
// it is, in the preview and with --confirm alike, and nothing is deleted.
func TestHelperDeleteStorageAcceptsTheEntityID(t *testing.T) {
	r := newStorageRig(t)
	r.add("input_boolean", map[string]any{"id": "anwesenheit_flur", "name": "Anwesenheit Flur"})
	r.add("counter", map[string]any{"id": "renamed_item", "name": "Renamed"})
	r.mu.Lock()
	r.registry[1]["entity_id"] = "counter.besucher"
	r.registry = append(r.registry,
		map[string]any{"entity_id": "input_boolean.guest_mode", "platform": "input_boolean", "unique_id": "guest_mode"},
		map[string]any{"entity_id": "input_boolean.from_template", "platform": "template", "unique_id": "t1"})
	r.mu.Unlock()

	for _, ref := range []string{"input_boolean.anwesenheit_flur", "counter.besucher", "counter.renamed_item"} {
		out, err := runStorageDelete(t, r.ts.dir, ref, false)
		if err != nil {
			t.Errorf("%s: %v", ref, err)
			continue
		}
		if !strings.Contains(out, "source") || !strings.Contains(out, "storage") {
			t.Errorf("%s: preview does not say it is the storage route:\n%s", ref, out)
		}
	}
	for ref, want := range map[string]string{
		"input_boolean.guest_mode":    "A YAML helper is deleted through the companion, which did not resolve it",
		"input_boolean.from_template": `platform "template"`,
		"input_boolean.nothing":       `no storage helper matches "input_boolean.nothing"`,
	} {
		for _, confirm := range []bool{false, true} {
			if _, err := runStorageDelete(t, r.ts.dir, ref, confirm); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s confirm=%v: %v, want a refusal holding %q", ref, confirm, err, want)
			}
		}
	}
	if n := r.count("input_boolean/delete"); n != 0 {
		t.Errorf("a refused delete was sent %d times", n)
	}

	// The bare id, resolved by the companion as source: storage.
	comp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/config/helper" && req.Method == http.MethodGet {
			jsonRoute(storageHelperBody)(w, req)
			return
		}
		http.Error(w, `{"error":{"code":409,"message":"Helper is storage-backed"}}`, http.StatusConflict)
	}))
	t.Cleanup(comp.Close)
	envPath := filepath.Join(r.ts.dir, ".env")
	env, err := os.ReadFile(envPath) //nolint:gosec // the rig's own file
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envPath, append(env, []byte("COMPANION_URL="+comp.URL+"\n")...), 0o600); err != nil { //nolint:gosec // the rig's own .env
		t.Fatal(err)
	}
	if _, err := runStorageDelete(t, r.ts.dir, "anwesenheit_flur", true); err != nil {
		t.Fatalf("bare id resolved as storage: %v", err)
	}
	if r.params("input_boolean/delete")["input_boolean_id"] != "anwesenheit_flur" {
		t.Errorf("delete sent %v", r.params("input_boolean/delete"))
	}
}

// TestHelperDeleteStorageWarnsWhatHAKeptBehind — the read-back is a check, not
// a formality: a state Home Assistant still holds after the bound is named.
func TestHelperDeleteStorageWarnsWhatHAKeptBehind(t *testing.T) {
	old := helperStorageReadback
	helperStorageReadback = 0
	t.Cleanup(func() { helperStorageReadback = old })
	r := newStorageRig(t)
	r.keepState = true
	r.add("input_boolean", map[string]any{"id": "pg_store", "name": "Store"})
	out, err := runStorageDelete(t, r.ts.dir, "input_boolean.pg_store", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "its state is still there") || strings.Contains(out, "registry entry is still there") {
		t.Errorf("read-back warning:\n%s", out)
	}
}
