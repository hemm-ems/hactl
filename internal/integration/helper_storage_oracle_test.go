//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/hatest"
)

// TestOracleStorageHelperIdentity asks Home Assistant how a storage (UI)
// helper created through the collection WebSocket API is identified (#180,
// R3 ORACLE-7/8). The answers decided what `helper create --source storage`
// sends and which address its policy plan names (D-240..D-244); each is
// asserted here, so a Home Assistant that answers differently fails this test
// before it fails a user.
//
// The oracle fixture writes `input_boolean:` inline in configuration.yaml —
// the exact layout #180 reports, where the YAML route refuses.
//
// It runs on an instance of its own: it creates and deletes helpers.
func TestOracleStorageHelperIdentity(t *testing.T) {
	inst := hatest.Start(t, hatest.WithFixture("oracle"))
	waitForRunning(t, inst)
	o := &helperOracle{
		t:      t,
		ws:     &matchedWS{rawWS: dialRawWS(t, inst.URL(), inst.Token())},
		hws:    oracleWS(t, inst),
		client: haapi.New(inst.URL(), inst.Token()),
	}

	oracleNameIsTheID(t, o)
	oracleUpdateReplaces(t, o)
	oracleListHoldsStorageOnly(t, o)
	oracleTakenAddressesAreSuffixed(t, o)
	oracleDeleteCascades(t, o)
	oracleUnknownDeleteAnswersTwice(t, o)
	oracleSchemaIsHomeAssistants(t, o)
}

// The helper the oracle's steps share: step 1 asserts Home Assistant gives it
// exactly this identity (Fatalf otherwise), so the later steps can name it.
const (
	oracleStoreID  = "pg_store_key"
	oracleStoreEID = "input_boolean.pg_store_key"
)

// helperOracle holds the connections the oracle asks over: a raw socket that
// sees every frame, and hactl's own client.
type helperOracle struct {
	t      *testing.T
	ws     *matchedWS
	hws    *haapi.WSClient
	client *haapi.Client
}

func (o *helperOracle) registryByUID(platform, uid string) (haapi.EntityRegistryEntry, bool) {
	o.t.Helper()
	entries, err := o.hws.EntityRegistryList(context.Background())
	if err != nil {
		o.t.Fatalf("entity registry: %v", err)
	}
	for _, e := range entries {
		if e.Platform == platform && e.UniqueID == uid {
			return e, true
		}
	}
	return haapi.EntityRegistryEntry{}, false
}

func (o *helperOracle) stateOf(entityID string) (map[string]any, bool) {
	o.t.Helper()
	raw, err := o.client.GetState(context.Background(), entityID)
	if err != nil {
		return nil, false
	}
	var st struct {
		Attributes map[string]any `json:"attributes"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		o.t.Fatalf("decoding %s: %v", entityID, err)
	}
	return st.Attributes, true
}

// waitAttrs polls the state of entityID until done holds for its attributes
// (nil when there is no state), failing after 10s.
func (o *helperOracle) waitAttrs(entityID string, done func(map[string]any, bool) bool) map[string]any {
	o.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		attrs, ok := o.stateOf(entityID)
		if done(attrs, ok) {
			return attrs
		}
		if time.Now().After(deadline) {
			o.t.Fatalf("state of %s never reached the expected shape (last: %v, present %v)", entityID, attrs, ok)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// identity creates an input_boolean from fields and returns its item id and
// the entity_id Home Assistant registered for it.
func (o *helperOracle) identity(fields map[string]any) (string, string) {
	o.t.Helper()
	msg := map[string]any{"type": "input_boolean/create"}
	maps.Copy(msg, fields)
	env := o.ws.mustSucceed(o.t, msg)
	var item map[string]any
	if err := json.Unmarshal(env.Result, &item); err != nil {
		o.t.Fatalf("decoding create result %s: %v", env.Result, err)
	}
	id, _ := item["id"].(string)
	reg, ok := o.registryByUID("input_boolean", id)
	if !ok {
		o.t.Fatalf("create %v: no registry entry with unique_id %q", fields, id)
	}
	return id, reg.EntityID
}

func (o *helperOracle) errorOf(env rawWSEnvelope) string {
	o.t.Helper()
	if env.Success {
		o.t.Fatalf("succeeded with %s, want an error", env.Result)
	}
	return env.errCode(o.t) + ": " + string(env.Error)
}

// 1. name == a valid slug: the item id and the entity's object id are the
// name (D-240: the create sends the key as the name).
func oracleNameIsTheID(t *testing.T, o *helperOracle) {
	t.Helper()
	id, eid := o.identity(map[string]any{"name": oracleStoreID, "icon": "mdi:test-tube"})
	if id != oracleStoreID || eid != oracleStoreEID {
		t.Fatalf("create name=pg_store_key → id %q entity_id %q, want the name in both", id, eid)
	}
	attrs := o.waitAttrs(eid, func(_ map[string]any, ok bool) bool { return ok })
	if attrs["icon"] != "mdi:test-tube" || attrs["friendly_name"] != "pg_store_key" {
		t.Errorf("state attributes %v", attrs)
	}
}

// 2. update replaces the item (D-240: the second write resends every field),
// and leaves the entity_id alone.
func oracleUpdateReplaces(t *testing.T, o *helperOracle) {
	t.Helper()
	id, eid := oracleStoreID, oracleStoreEID
	o.ws.mustSucceed(t, map[string]any{"type": "input_boolean/update", "input_boolean_id": id, "name": "Store Display"})
	attrs := o.waitAttrs(eid, func(a map[string]any, _ bool) bool { return a["friendly_name"] == "Store Display" })
	if attrs["icon"] != nil {
		t.Errorf("after a name-only update the icon is %v, want it gone (update replaces)", attrs["icon"])
	}
	if reg, _ := o.registryByUID("input_boolean", id); reg.EntityID != eid {
		t.Errorf("the rename moved the entity to %q", reg.EntityID)
	}
}

// 3. list holds the storage items only — the fixture's YAML helpers are not in
// it (D-243 confirms a storage target there).
func oracleListHoldsStorageOnly(t *testing.T, o *helperOracle) {
	t.Helper()
	env := o.ws.mustSucceed(t, map[string]any{"type": "input_boolean/list"})
	var items []map[string]any
	if err := json.Unmarshal(env.Result, &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0]["id"] != oracleStoreID {
		t.Errorf("input_boolean/list → %s, want the one storage item", env.Result)
	}
}

// 4.–6. A name that is no slug is slugified into the id (why a create whose
// name is not a usable id is unmappable to the policy, D-242), and a taken
// address is not refused but suffixed (D-241): both suffixed over a YAML
// helper's id, the entity_id alone when only it is taken.
func oracleTakenAddressesAreSuffixed(t *testing.T, o *helperOracle) {
	t.Helper()
	if id, eid := o.identity(map[string]any{"name": "Küche Licht"}); id != "kuche_licht" || eid != "input_boolean.kuche_licht" {
		t.Errorf("create name=Küche Licht → id %q entity_id %q", id, eid)
	}
	if id, eid := o.identity(map[string]any{"name": "oracle_trigger_a"}); id != "oracle_trigger_a_2" || eid != "input_boolean.oracle_trigger_a_2" {
		t.Errorf("create over a YAML helper's id → id %q entity_id %q, want both suffixed", id, eid)
	}
	if err := o.hws.EntityRegistryUpdate(context.Background(), "input_boolean.oracle_never",
		map[string]any{"new_entity_id": "input_boolean.pg_squat"}); err != nil {
		t.Fatalf("squat setup: %v", err)
	}
	if id, eid := o.identity(map[string]any{"name": "pg_squat"}); id != "pg_squat" || eid != "input_boolean.pg_squat_2" {
		t.Errorf("create over a squatted entity_id → id %q entity_id %q, want pg_squat / input_boolean.pg_squat_2", id, eid)
	}
}

// 7. delete removes the registry entry and the state itself (D-243: no
// entity_registry/remove), and a re-create gets the same entity_id back.
func oracleDeleteCascades(t *testing.T, o *helperOracle) {
	t.Helper()
	id, eid := oracleStoreID, oracleStoreEID
	if err := o.hws.EntityRegistryUpdate(context.Background(), eid, map[string]any{"area_id": nil, "labels": []string{}}); err != nil {
		t.Fatalf("registry touch: %v", err)
	}
	o.ws.mustSucceed(t, map[string]any{"type": "input_boolean/delete", "input_boolean_id": id})
	o.waitAttrs(eid, func(_ map[string]any, ok bool) bool { return !ok })
	if _, still := o.registryByUID("input_boolean", id); still {
		t.Error("the registry entry outlived the delete")
	}
	if id2, eid2 := o.identity(map[string]any{"name": "pg_store_key"}); id2 != id || eid2 != eid {
		t.Errorf("re-create → id %q entity_id %q, want %q / %q", id2, eid2, id, eid)
	}
}

// 8. a delete of an unknown id — or of a YAML helper's — is not_found, and
// then a second frame for the same id (D-244); hactl's own client, given that
// answer, still reads the next request's own.
func oracleUnknownDeleteAnswersTwice(t *testing.T, o *helperOracle) {
	t.Helper()
	before := o.ws.strays
	if got := o.errorOf(o.ws.send(t, map[string]any{"type": "input_boolean/delete", "input_boolean_id": "no_such_item"})); !strings.HasPrefix(got, "not_found") {
		t.Errorf("delete unknown → %s", got)
	}
	o.ws.mustSucceed(t, map[string]any{"type": "input_boolean/list"})
	if o.ws.strays != before+1 {
		t.Errorf("a delete of an unknown id sent %d extra frames, want 1 (D-244)", o.ws.strays-before)
	}
	if got := o.errorOf(o.ws.send(t, map[string]any{"type": "input_boolean/delete", "input_boolean_id": "oracle_trigger_b"})); !strings.HasPrefix(got, "not_found") {
		t.Errorf("delete of a YAML id → %s", got)
	}

	ctx := context.Background()
	if err := o.hws.HelperItemDelete(ctx, "input_boolean", "no_such_item"); err == nil || !strings.Contains(err.Error(), "Unable to find") {
		t.Errorf("HelperItemDelete of an unknown id = %v", err)
	}
	list, err := o.hws.HelperItemList(ctx, "input_boolean")
	if err != nil {
		t.Fatalf("the list after the double answer: %v", err)
	}
	found := false
	for _, it := range list {
		found = found || haapi.HelperItemID(it) == oracleStoreID
	}
	if !found {
		t.Errorf("the list after the double answer = %v, want its own items", list)
	}
}

// 9.–10. The schema is Home Assistant's: required fields and unknown keys are
// refused in its words, which hactl passes through; every helper domain has
// the collection, input_button included.
func oracleSchemaIsHomeAssistants(t *testing.T, o *helperOracle) {
	t.Helper()
	if got := o.errorOf(o.ws.send(t, map[string]any{"type": "input_number/create", "name": "pg_num"})); !strings.HasPrefix(got, "invalid_format") ||
		!strings.Contains(got, "'min'") || !strings.Contains(got, "'max'") {
		t.Errorf("input_number without min/max → %s", got)
	}
	if got := o.errorOf(o.ws.send(t, map[string]any{"type": "input_boolean/create", "name": "pg_extra", "bogus": 1})); !strings.HasPrefix(got, "invalid_format") ||
		!strings.Contains(got, "bogus") {
		t.Errorf("unknown key → %s", got)
	}
	o.ws.mustSucceed(t, map[string]any{"type": "input_boolean/create", "name": "pg_initial", "initial": true})
	for _, d := range []string{"input_number", "input_select", "input_text", "input_datetime", "input_button", "counter", "timer", "schedule"} {
		o.ws.mustSucceed(t, map[string]any{"type": d + "/list"})
	}
}

// matchedWS reads past any frame whose id is not the one just sent, counting
// it: rawWS.send takes the next frame as the answer, and a stray frame shifts
// every later answer by one.
type matchedWS struct {
	*rawWS

	strays int
}

func (m *matchedWS) send(t *testing.T, msg map[string]any) rawWSEnvelope {
	t.Helper()
	env := m.rawWS.send(t, msg)
	for env.ID != m.nextID {
		m.strays++
		t.Logf("stray frame before the answer to %v: id=%d success=%v result=%s", msg["type"], env.ID, env.Success, env.Result)
		if err := m.conn.ReadJSON(&env); err != nil {
			t.Fatalf("reading %v response: %v", msg["type"], err)
		}
	}
	return env
}

func (m *matchedWS) mustSucceed(t *testing.T, msg map[string]any) rawWSEnvelope {
	t.Helper()
	env := m.send(t, msg)
	if !env.Success {
		t.Fatalf("%v failed: %s", msg["type"], env.Error)
	}
	return env
}
