package cmd

import (
	"context"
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

// The shared shape (D-298): exact forms, refusal on two, near matches on none.

func TestMatchObjectRefMatchesEveryFormExactly(t *testing.T) {
	cands := []objectRef{
		{Key: "k1", EntityIDs: []string{"script.one"}, Names: []string{"one", "First One"}},
		{Key: "k2", EntityIDs: []string{"script.two"}, Names: []string{"two"}},
	}
	for _, ref := range []string{"k1", "script.one", "one", "First One"} {
		if m := matchObjectRef(cands, ref); len(m) != 1 || m[0].Key != "k1" {
			t.Errorf("%q → %v, want k1", ref, m)
		}
	}
	for _, ref := range []string{"", "  ", "first one", "K1", "script.k1"} {
		if m := matchObjectRef(cands, ref); len(m) != 0 {
			t.Errorf("%q → %v, want nothing (exact, case-sensitive, blank names nothing)", ref, m)
		}
	}
}

func TestMatchObjectRefBlankFieldsMatchNoBlankRef(t *testing.T) {
	// A restored ghost: empty config id, empty name.
	cands := []objectRef{{Key: "", EntityIDs: []string{"automation.ghost"}, Names: []string{""}}}
	if m := matchObjectRef(cands, ""); len(m) != 0 {
		t.Errorf("a blank reference matched %v", m)
	}
}

func TestObjectResolutionAmbiguousListsEveryMatch(t *testing.T) {
	res := objectResolution{kind: automationRefKind, ref: "kitchen"}
	err := res.ambiguous([]objectRef{
		{Key: "111", EntityIDs: []string{"automation.kitchen"}},
		{Key: "222", EntityIDs: []string{"automation.kitchen_lights"}, Names: []string{"kitchen"}},
	})
	for _, want := range []string{`"kitchen" names 2 automations`, "111 (automation.kitchen)", "222 (automation.kitchen_lights)", "none was picked"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("ambiguity error %q lacks %q", err, want)
		}
	}
}

func TestObjectResolutionNotFoundNamesNearMatches(t *testing.T) {
	res := objectResolution{kind: scriptRefKind, ref: "mornng", cands: []objectRef{
		{Key: "morning", EntityIDs: []string{"script.morning"}},
		{Key: "evening", EntityIDs: []string{"script.evening"}},
		{Key: "far_away_name", EntityIDs: []string{"script.far_away_name"}},
	}}
	err := res.notFound(nil)
	msg := err.Error()
	for _, want := range []string{`no script matches "mornng"`, "compared with: config keys", "did you mean morning?", "hactl script ls"} {
		if !strings.Contains(msg, want) {
			t.Errorf("not-found %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "far_away") || strings.Contains(msg, "evening") {
		t.Errorf("not-found suggested a distant name: %q", msg)
	}
	if !errors.Is(err, errObjectRefNotFound) {
		t.Error("not-found is not errors.Is errObjectRefNotFound")
	}
}

func TestNearObjectRefsShowsTheCloseFormAndCapsAtThree(t *testing.T) {
	cands := make([]objectRef, 0, 5)
	for i := range 5 {
		cands = append(cands, objectRef{Key: fmt.Sprintf("17000%d", i), Names: []string{fmt.Sprintf("Light Hall %d", i)}})
	}
	got := nearObjectRefs(cands, "light hall")
	if len(got) != 3 {
		t.Fatalf("got %d suggestions %v, want 3", len(got), got)
	}
	if got[0] != `"Light Hall 0" (170000)` {
		t.Errorf("first suggestion %q, want the close form with its canonical id", got[0])
	}
}

func TestNotFoundSaysWhatWasNotRead(t *testing.T) {
	res := objectResolution{kind: automationRefKind, ref: "x", unread: []string{"the entity registry (boom)"}}
	if msg := res.notFound(nil).Error(); !strings.Contains(msg, "not read") || !strings.Contains(msg, "the entity registry (boom)") {
		t.Errorf("not-found hides an unread source: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// Scripts (D-295)
// ---------------------------------------------------------------------------

// scriptRefRig serves a script whose entity_id was renamed in the UI —
// config key "morning", entity script.wake_up, alias "Morning Alias", name
// "Wake Up" — and a second, untouched script "evening". It records the ids the
// companion and the states were asked for.
type scriptRefRig struct {
	ts       *cmdTestServer
	mu       sync.Mutex
	asked    []string // companion GET ids
	stateGet []string // /api/states/<id> paths
}

func newScriptRefRig(t *testing.T, registry any) *scriptRefRig {
	t.Helper()
	r := &scriptRefRig{}
	states := `[
		{"entity_id":"script.wake_up","state":"off","attributes":{"friendly_name":"Wake Up","mode":"single"}},
		{"entity_id":"script.evening","state":"off","attributes":{"friendly_name":"Evening","mode":"single"}},
		{"entity_id":"automation.morning_auto","state":"on","attributes":{"id":"ma"}}]`
	if registry == nil {
		registry = []any{
			map[string]any{"entity_id": "script.wake_up", "platform": "script", "unique_id": "morning", "original_name": "Morning Alias"},
			map[string]any{"entity_id": "script.evening", "platform": "script", "unique_id": "evening", "original_name": "Evening"},
			map[string]any{"entity_id": "sensor.room", "platform": "template", "unique_id": "room"},
		}
	}
	ws := map[string]any{
		"config/entity_registry/list": registry,
		"trace/list": []map[string]any{{
			"run_id": "r1", "domain": "script", "item_id": "morning", "state": "stopped",
			"script_execution": "finished", "last_step": "sequence/0",
			"timestamp": map[string]any{"start": "2026-11-29T07:00:00Z", "finish": "2026-11-29T07:00:01Z"},
		}},
	}
	r.ts = startCmdServer(t, ws, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, states)
		},
		"/api/states/": func(w http.ResponseWriter, req *http.Request) {
			id := strings.TrimPrefix(req.URL.Path, "/api/states/")
			r.mu.Lock()
			r.stateGet = append(r.stateGet, id)
			r.mu.Unlock()
			if id != "script.wake_up" && id != "script.evening" {
				http.Error(w, "Entity not found.", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"entity_id": id, "state": "off", "attributes": map[string]any{"mode": "single"}})
		},
		"/v1/config/script": func(w http.ResponseWriter, req *http.Request) {
			id := req.URL.Query().Get("id")
			r.mu.Lock()
			r.asked = append(r.asked, id)
			r.mu.Unlock()
			if id != "morning" && id != "evening" {
				http.Error(w, "Script not found: "+id, http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "content": "alias: A\nsequence: []\n"})
		},
	})
	pointAtCompanion(t, r.ts)
	return r
}

func (r *scriptRefRig) lastAsked() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.asked) == 0 {
		return ""
	}
	return r.asked[len(r.asked)-1]
}

// TestScriptRefAcceptsEveryForm — #227: `script cat` accepts the config key,
// script.<key>, the renamed entity_id, its object id, the name and the alias,
// and asks the companion for the config key each time.
func TestScriptRefAcceptsEveryForm(t *testing.T) {
	r := newScriptRefRig(t, nil)
	for _, ref := range []string{"morning", "script.morning", "script.wake_up", "wake_up", "Wake Up", "Morning Alias"} {
		out, err := runPolicyCLI(t, r.ts.dir, "script", "cat", ref)
		if err != nil {
			t.Errorf("script cat %q: %v\n%s", ref, err, out)
			continue
		}
		if got := r.lastAsked(); got != "morning" {
			t.Errorf("script cat %q asked the companion for %q, want the config key morning", ref, got)
		}
	}
}

// TestScriptRefRenamedEntityID — `script show` by the config key reads the
// renamed entity's state and finds the traces HA files under script.<key>;
// `script run` previews the resolved key and entity_id; `script delete`
// previews both.
func TestScriptRefRenamedEntityID(t *testing.T) {
	r := newScriptRefRig(t, nil)
	out, err := runPolicyCLI(t, r.ts.dir, "script", "show", "script.morning")
	if err != nil {
		t.Fatalf("script show: %v\n%s", err, out)
	}
	if !strings.Contains(out, "script.wake_up") || strings.Contains(out, "traces: none") || !strings.Contains(out, "trc:") {
		t.Errorf("script show by key: want the renamed entity's state and its trace:\n%s", out)
	}
	// #237 (D-341): the config key, named in text because it is not the
	// object id, and in --json beside the unchanged id.
	if !strings.Contains(out, "config key: morning\n") {
		t.Errorf("script show of a renamed script does not name its config key:\n%s", out)
	}
	out, err = runPolicyCLI(t, r.ts.dir, "script", "show", "wake_up", "--json")
	if err != nil {
		t.Fatalf("script show --json: %v\n%s", err, out)
	}
	var shown scriptShowResult
	if jsonErr := json.Unmarshal([]byte(out), &shown); jsonErr != nil {
		t.Fatalf("script show --json: %v\n%s", jsonErr, out)
	}
	if shown.ID != "wake_up" || shown.ConfigKey != "morning" || shown.EntityID != "script.wake_up" || len(shown.Traces) != 1 {
		t.Errorf("script show --json = %+v, want id wake_up, config_key morning, entity_id script.wake_up and its trace", shown)
	}
	if out, err = runPolicyCLI(t, r.ts.dir, "script", "show", "evening"); err != nil || strings.Contains(out, "config key:") {
		t.Errorf("script show of a script whose key is its object id names the key anyway (or failed: %v):\n%s", err, out)
	}
	out, err = runPolicyCLI(t, r.ts.dir, "script", "run", "morning")
	if err != nil {
		t.Fatalf("script run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "script:    morning") || !strings.Contains(out, "entity_id: script.wake_up") {
		t.Errorf("script run preview lacks the resolved key and entity_id:\n%s", out)
	}
	out, err = runPolicyCLI(t, r.ts.dir, "script", "delete", "Wake Up")
	if err != nil {
		t.Fatalf("script delete: %v\n%s", err, out)
	}
	if !strings.Contains(out, "id:        morning") || !strings.Contains(out, "entity_id: script.wake_up") {
		t.Errorf("script delete preview lacks the resolved key and entity_id:\n%s", out)
	}
}

func TestScriptRefRefusesAnotherFamilysID(t *testing.T) {
	r := newScriptRefRig(t, nil)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"script", "cat", "automation.morning_auto"}, "use hactl auto cat automation.morning_auto"},
		{[]string{"script", "run", "automation.morning_auto"}, "use hactl auto show automation.morning_auto"},
		{[]string{"script", "cat", "sensor.room"}, "use hactl tpl cat sensor.room"},
	} {
		_, err := runPolicyCLI(t, r.ts.dir, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err = %v, want %q", tc.args, err, tc.want)
		}
	}
	if got := r.lastAsked(); got != "" {
		t.Errorf("a foreign reference reached the companion as %q", got)
	}
}

func TestScriptRefRefusesAnAmbiguousReference(t *testing.T) {
	// "evening" is one script's key and the other's registry name.
	r := newScriptRefRig(t, []any{
		map[string]any{"entity_id": "script.wake_up", "platform": "script", "unique_id": "morning", "name": "evening"},
		map[string]any{"entity_id": "script.evening", "platform": "script", "unique_id": "evening"},
	})
	_, err := runPolicyCLI(t, r.ts.dir, "script", "delete", "evening")
	if err == nil || !strings.Contains(err.Error(), "names 2 scripts") ||
		!strings.Contains(err.Error(), "morning (script.wake_up)") || !strings.Contains(err.Error(), "evening (script.evening)") {
		t.Errorf("err = %v, want a refusal listing both", err)
	}
	if got := r.lastAsked(); got != "" {
		t.Errorf("an ambiguous reference reached the companion as %q", got)
	}
}

func TestScriptRefNotFoundSuggestsANearMatch(t *testing.T) {
	r := newScriptRefRig(t, nil)
	for _, verb := range []string{"cat", "show", "run", "delete"} {
		_, err := runPolicyCLI(t, r.ts.dir, "script", verb, "mornin")
		if err == nil || !strings.Contains(err.Error(), `no script matches "mornin"`) || !strings.Contains(err.Error(), "did you mean morning") {
			t.Errorf("script %s mornin: err = %v", verb, err)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range r.stateGet {
		if id == "script.mornin" {
			continue // a reference no source names is still asked for, as typed
		}
		if strings.Contains(id, " ") {
			t.Errorf("a guessed address reached HA: %q", id)
		}
	}
}

// TestScriptRefKeyFormsSurviveAnUnreadableRegistry — the key forms resolve
// without the registry; a miss then says the registry was not read.
func TestScriptRefKeyFormsSurviveAnUnreadableRegistry(t *testing.T) {
	r := newScriptRefRig(t, wsErrorResponse{Code: "unknown_error", Message: "registry down"})
	if out, err := runPolicyCLI(t, r.ts.dir, "script", "cat", "script.morning"); err != nil {
		t.Fatalf("script cat script.morning without the registry: %v\n%s", err, out)
	}
	if got := r.lastAsked(); got != "morning" {
		t.Errorf("asked the companion for %q, want morning", got)
	}
	_, err := runPolicyCLI(t, r.ts.dir, "script", "cat", "Morning Alias")
	if err == nil || !strings.Contains(err.Error(), "not read") || !strings.Contains(err.Error(), "the entity registry") {
		t.Errorf("err = %v, want a not-found that names the unread registry", err)
	}
}

// ---------------------------------------------------------------------------
// Templates (D-296)
// ---------------------------------------------------------------------------

type tplRefRig struct {
	ts    *cmdTestServer
	mu    sync.Mutex
	asked []string
}

// newTplRefRig serves two template file entries — "plain", and "inner" in a
// block with unique_id "blk" (registered as "blk-inner") — a UI template
// helper, a hue light, an automation, and a registry row whose unique_id no
// file holds.
func newTplRefRig(t *testing.T, listed bool) *tplRefRig {
	t.Helper()
	r := &tplRefRig{}
	ws := map[string]any{"config/entity_registry/list": []any{
		map[string]any{"entity_id": "sensor.plain", "platform": "template", "unique_id": "plain"},
		map[string]any{"entity_id": "sensor.inner", "platform": "template", "unique_id": "blk-inner"},
		map[string]any{"entity_id": "binary_sensor.inner_flag", "platform": "template", "unique_id": "blk-inner"},
		map[string]any{"entity_id": "sensor.ui_helper", "platform": "template", "unique_id": "01HELPER", "config_entry_id": "01HELPER"},
		map[string]any{"entity_id": "light.desk", "platform": "hue", "unique_id": "abc", "config_entry_id": "e1"},
		map[string]any{"entity_id": "automation.morning", "platform": "automation", "unique_id": "m1"},
		map[string]any{"entity_id": "sensor.stale", "platform": "template", "unique_id": "gone-thing"},
	}}
	handlers := map[string]http.HandlerFunc{
		"/v1/config/template": func(w http.ResponseWriter, req *http.Request) {
			id := req.URL.Query().Get("id")
			r.mu.Lock()
			r.asked = append(r.asked, id)
			r.mu.Unlock()
			if id != "plain" && id != "inner" {
				http.Error(w, "Template not found: "+id, http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"unique_id": id, "content": "name: X\nstate: '1'\n"})
		},
	}
	if listed {
		handlers["/v1/config/templates"] = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"templates":[{"unique_id":"plain","domain":"sensor"},{"unique_id":"inner","domain":"sensor"},{"unique_id":"inner","domain":"binary_sensor"}]}`)
		}
	}
	r.ts = startCmdServer(t, ws, handlers)
	pointAtCompanion(t, r.ts)
	return r
}

func (r *tplRefRig) lastAsked() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.asked) == 0 {
		return ""
	}
	return r.asked[len(r.asked)-1]
}

// TestTemplateRefAcceptsEveryForm — #220: `tpl cat` accepts the file's
// unique_id, the registry's (block-prefixed) unique_id and the entity_id —
// with the companion's list, and without it, where the registry's forms are
// asked in turn.
func TestTemplateRefAcceptsEveryForm(t *testing.T) {
	for _, listed := range []bool{true, false} {
		r := newTplRefRig(t, listed)
		for _, tc := range []struct{ ref, want string }{
			{"plain", "plain"}, {"sensor.plain", "plain"},
			{"inner", "inner"}, {"blk-inner", "inner"}, {"sensor.inner", "inner"}, {"binary_sensor.inner_flag", "inner"},
		} {
			if !listed && tc.ref == "blk-inner" {
				continue // a registry unique_id that is no entity_id needs the list
			}
			out, err := runPolicyCLI(t, r.ts.dir, "tpl", "cat", tc.ref)
			if err != nil {
				t.Errorf("listed=%v tpl cat %q: %v\n%s", listed, tc.ref, err, out)
				continue
			}
			if got := r.lastAsked(); got != tc.want {
				t.Errorf("listed=%v tpl cat %q asked for %q, want %q", listed, tc.ref, got, tc.want)
			}
		}
	}
}

// TestTplDeletePreviewNamesTheUniqueIDAndEveryEntity — the preview of a
// delete by entity_id names the file's unique_id and every entity of it,
// including the block entity the old exact-unique_id lookup missed.
func TestTplDeletePreviewNamesTheUniqueIDAndEveryEntity(t *testing.T) {
	r := newTplRefRig(t, true)
	out, err := runPolicyCLI(t, r.ts.dir, "tpl", "delete", "sensor.inner")
	if err != nil {
		t.Fatalf("tpl delete: %v\n%s", err, out)
	}
	for _, want := range []string{"unique_id: inner", "sensor.inner", "binary_sensor.inner_flag"} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
}

func TestTemplateRefUIHelperPointsAtConfig(t *testing.T) {
	r := newTplRefRig(t, true)
	for _, verb := range []string{"cat", "delete"} {
		_, err := runPolicyCLI(t, r.ts.dir, "tpl", verb, "sensor.ui_helper")
		if err == nil || !strings.Contains(err.Error(), "made in the UI") ||
			!strings.Contains(err.Error(), "hactl config delete 01HELPER") || !strings.Contains(err.Error(), "hactl config show 01HELPER") {
			t.Errorf("tpl %s sensor.ui_helper: err = %v", verb, err)
		}
	}
	if got := r.lastAsked(); got != "" {
		t.Errorf("a UI helper reached the companion as %q", got)
	}
}

func TestTemplateRefRefusesOtherIntegrations(t *testing.T) {
	r := newTplRefRig(t, true)
	for _, tc := range []struct{ ref, want string }{
		{"light.desk", "under the hue integration"},
		{"automation.morning", "use hactl auto cat automation.morning"},
		{"script.anything", "use hactl script cat script.anything"},
	} {
		_, err := runPolicyCLI(t, r.ts.dir, "tpl", "cat", tc.ref)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("tpl cat %s: err = %v, want %q", tc.ref, err, tc.want)
		}
	}
}

func TestTemplateRefNamesTheRegistryUniqueIDNoFileHolds(t *testing.T) {
	r := newTplRefRig(t, true)
	_, err := runPolicyCLI(t, r.ts.dir, "tpl", "delete", "sensor.stale")
	if err == nil || !strings.Contains(err.Error(), `template unique_id "gone-thing"`) || !strings.Contains(err.Error(), `"thing"`) {
		t.Errorf("err = %v, want the registry unique_id and its suffix form named", err)
	}
}

func TestTemplateRefNotFoundSuggestsANearMatch(t *testing.T) {
	r := newTplRefRig(t, true)
	_, err := runPolicyCLI(t, r.ts.dir, "tpl", "cat", "plian")
	if err == nil || !strings.Contains(err.Error(), `no template matches "plian"`) || !strings.Contains(err.Error(), "did you mean plain") {
		t.Errorf("err = %v", err)
	}
}

// ---------------------------------------------------------------------------
// Automations (D-297)
// ---------------------------------------------------------------------------

// autoRefRig: automation config id "cfg1", renamed in the UI to "New Name"
// (friendly_name), alias "Old Alias" kept as the registry original_name; and
// a second automation whose object id is "kitchen" while the first's registry
// name is also "kitchen" in the ambiguity case.
func autoRefRig(t *testing.T, registry []any) *cmdTestServer {
	t.Helper()
	states := `[
		{"entity_id":"automation.old_alias","state":"on","attributes":{"id":"cfg1","friendly_name":"New Name","mode":"single"}},
		{"entity_id":"automation.kitchen","state":"on","attributes":{"id":"cfg2","friendly_name":"Kitchen","mode":"single"}}]`
	if registry == nil {
		registry = []any{
			map[string]any{"entity_id": "automation.old_alias", "platform": "automation", "unique_id": "cfg1", "original_name": "Old Alias", "name": "New Name"},
			map[string]any{"entity_id": "automation.kitchen", "platform": "automation", "unique_id": "cfg2", "original_name": "Kitchen"},
			map[string]any{"entity_id": "script.morning", "platform": "script", "unique_id": "morning"},
		}
	}
	ts := startCmdServer(t, map[string]any{"config/entity_registry/list": registry, "trace/list": map[string]any{}},
		map[string]http.HandlerFunc{
			"/api/states": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, states)
			},
			"/api/states/": func(w http.ResponseWriter, req *http.Request) {
				id := strings.TrimPrefix(req.URL.Path, "/api/states/")
				if id != "automation.old_alias" && id != "automation.kitchen" {
					http.Error(w, "Entity not found.", http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"entity_id": id, "state": "on", "attributes": map[string]any{"mode": "single"}})
			},
		})
	withFlagDir(t, ts.dir)
	return ts
}

// TestResolveAutomationByConfigAliasAfterARename — #208: the config alias
// still resolves after a rename in the UI, through the registry's
// original_name; the new name and every D-1 form still do.
func TestResolveAutomationByConfigAliasAfterARename(t *testing.T) {
	ts := autoRefRig(t, nil)
	client := haapi.New(ts.srv.URL, "test-token")
	for _, ref := range []string{"Old Alias", "New Name", "cfg1", "automation.old_alias", "old_alias"} {
		a, ok, err := resolveAutomation(context.Background(), client, ref)
		if err != nil || !ok || a.EntityID != "automation.old_alias" || a.Attributes.ID != "cfg1" {
			t.Errorf("%q → %+v ok=%v err=%v, want automation.old_alias / cfg1", ref, a, ok, err)
		}
	}
	if _, ok, err := resolveAutomation(context.Background(), client, "Nothing Like It"); ok || err != nil {
		t.Errorf("an unknown reference: ok=%v err=%v, want a plain miss", ok, err)
	}
}

func TestResolveAutomationRefusesAnAmbiguousReference(t *testing.T) {
	// automation.old_alias's friendly_name is the other's object id.
	ts := startCmdServer(t, map[string]any{"config/entity_registry/list": []any{}}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[
				{"entity_id":"automation.a","state":"on","attributes":{"id":"1","friendly_name":"kitchen"}},
				{"entity_id":"automation.kitchen","state":"on","attributes":{"id":"2","friendly_name":"Kitchen"}}]`)
		},
	})
	withFlagDir(t, ts.dir)
	_, ok, err := resolveAutomation(context.Background(), haapi.New(ts.srv.URL, "test-token"), "kitchen")
	if ok || err == nil || !strings.Contains(err.Error(), "names 2 automations") {
		t.Errorf("ok=%v err=%v, want a refusal (the first in state order used to win)", ok, err)
	}
}

func TestResolveAutomationRefusesAScriptID(t *testing.T) {
	ts := autoRefRig(t, nil)
	_, _, err := resolveAutomation(context.Background(), haapi.New(ts.srv.URL, "test-token"), "script.morning")
	if err == nil || !strings.Contains(err.Error(), "use hactl script show script.morning") {
		t.Errorf("err = %v", err)
	}
}

// TestAutoShowNotFoundNamesNearMatches — a miss is a not-found with the close
// spellings, never a 404 on a guessed `automation.<ref>`.
func TestAutoShowNotFoundNamesNearMatches(t *testing.T) {
	ts := autoRefRig(t, nil)
	_, err := runPolicyCLI(t, ts.dir, "auto", "show", "Old Alas")
	if err == nil || !strings.Contains(err.Error(), `no automation matches "Old Alas"`) ||
		!strings.Contains(err.Error(), `did you mean "Old Alias" (cfg1)`) || strings.Contains(err.Error(), "/api/states/automation.") {
		t.Errorf("err = %v", err)
	}
}

func TestAutoShowNotFoundNamesAnUnreadRegistry(t *testing.T) {
	ts := startCmdServer(t, map[string]any{"config/entity_registry/list": wsErrorResponse{Code: "unknown_error", Message: "down"}},
		map[string]http.HandlerFunc{
			"/api/states": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `[]`)
			},
		})
	_, err := runPolicyCLI(t, ts.dir, "auto", "show", "Old Alias")
	if err == nil || !strings.Contains(err.Error(), "the entity registry, which holds the config alias") {
		t.Errorf("err = %v, want the unread registry named", err)
	}
}

// TestScriptLsCountsARenamedScriptsTraces — #236: `script ls` reads a
// script's traces under script.<config key> (D-295), so a script whose
// entity_id was renamed in the UI shows its runs and errors, not zeros. The
// logbook answers nothing, so runs_24h is the trace count.
func TestScriptLsCountsARenamedScriptsTraces(t *testing.T) {
	start := func(ago time.Duration) map[string]any {
		return map[string]any{"start": time.Now().Add(-ago).UTC().Format(time.RFC3339Nano)}
	}
	ts := startCmdServer(t, map[string]any{
		"config/entity_registry/list": []any{
			map[string]any{"entity_id": "script.wake_up", "platform": "script", "unique_id": "morning"},
			map[string]any{"entity_id": "script.evening", "platform": "script", "unique_id": "evening"},
		},
		"config/area_registry/list":   []any{},
		"config/label_registry/list":  []any{},
		"config/floor_registry/list":  []any{},
		"config/device_registry/list": []any{},
		"trace/list": []map[string]any{
			{"run_id": "r1", "domain": "script", "item_id": "morning", "state": "stopped",
				"script_execution": "finished", "last_step": "sequence/0", "timestamp": start(time.Hour)},
			{"run_id": "r2", "domain": "script", "item_id": "morning", "state": "stopped",
				"script_execution": "error", "error": "boom", "last_step": "sequence/1", "timestamp": start(2 * time.Hour)},
		},
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[
				{"entity_id":"script.wake_up","state":"off","attributes":{"friendly_name":"Wake Up","mode":"single"}},
				{"entity_id":"script.evening","state":"off","attributes":{"friendly_name":"Evening","mode":"single"}}]`)
		},
		"/api/logbook/": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[]`)
		},
	})
	out, err := runPolicyCLI(t, ts.dir, "script", "ls", "--json")
	if err != nil {
		t.Fatalf("script ls --json: %v\n%s", err, out)
	}
	var rows []map[string]any
	if jsonErr := json.Unmarshal([]byte(out), &rows); jsonErr != nil {
		t.Fatalf("not an array: %v\n%s", jsonErr, out)
	}
	got := map[string]map[string]any{}
	for _, r := range rows {
		got[fmt.Sprint(r["id"])] = r
	}
	if r := got["wake_up"]; r == nil || fmt.Sprint(r["runs_24h"]) != "2" || fmt.Sprint(r["errors"]) != "1" {
		t.Errorf("the renamed script's row = %v, want runs_24h 2 and errors 1 (traces under script.morning)", got["wake_up"])
	}
	if r := got["evening"]; r == nil || fmt.Sprint(r["runs_24h"]) != "0" {
		t.Errorf("evening's row = %v, want no runs", got["evening"])
	}
}
