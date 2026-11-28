//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/hatest"
)

// TestOracleStorageHelperIdentity asks Home Assistant how a storage (UI)
// helper created through the collection WebSocket API is identified (#180,
// R3 ORACLE-7/8). The answers decide what `helper create --source storage`
// sends and which address its policy plan names.
//
// The oracle fixture writes `input_boolean:` inline in configuration.yaml —
// the exact layout #180 reports, where the YAML route refuses.
//
// It runs on an instance of its own: it creates and deletes helpers.
func TestOracleStorageHelperIdentity(t *testing.T) {
	inst := hatest.Start(t, hatest.WithFixture("oracle"))
	waitForRunning(t, inst)
	ws := &matchedWS{dialRawWS(t, inst.URL(), inst.Token())}
	hws := oracleWS(t, inst)
	client := haapi.New(inst.URL(), inst.Token())
	ctx := context.Background()

	registryByUID := func(platform, uid string) (haapi.EntityRegistryEntry, bool) {
		t.Helper()
		entries, err := hws.EntityRegistryList(ctx)
		if err != nil {
			t.Fatalf("entity registry: %v", err)
		}
		for _, e := range entries {
			if e.Platform == platform && e.UniqueID == uid {
				return e, true
			}
		}
		return haapi.EntityRegistryEntry{}, false
	}
	stateOf := func(entityID string) (map[string]any, bool) {
		t.Helper()
		raw, err := client.GetState(ctx, entityID)
		if err != nil {
			return nil, false
		}
		var st struct {
			Attributes map[string]any `json:"attributes"`
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatalf("decoding %s: %v", entityID, err)
		}
		return st.Attributes, true
	}
	waitState := func(entityID string, want bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, ok := stateOf(entityID); ok == want {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	itemID := func(env rawWSEnvelope) string {
		t.Helper()
		var item map[string]any
		if err := json.Unmarshal(env.Result, &item); err != nil {
			t.Fatalf("decoding create result %s: %v", env.Result, err)
		}
		id, _ := item["id"].(string)
		return id
	}

	// 1. name == a valid slug: item id, entity_id.
	env := ws.mustSucceed(t, map[string]any{"type": "input_boolean/create", "name": "pg_store_key", "icon": "mdi:test-tube"})
	t.Logf("ORACLE create name=pg_store_key → result %s", env.Result)
	id1 := itemID(env)
	reg1, ok := registryByUID("input_boolean", id1)
	t.Logf("ORACLE registry for unique_id %q: found=%v entity_id=%q name=%v", id1, ok, reg1.EntityID, reg1.Name)
	waitState(reg1.EntityID, true)
	attrs, _ := stateOf(reg1.EntityID)
	t.Logf("ORACLE state attrs: %v", attrs)

	// 2. partial update (name only): accepted? merged or replaced?
	env = ws.send(t, map[string]any{"type": "input_boolean/update", "input_boolean_id": id1, "name": "Store Display"})
	t.Logf("ORACLE update name-only → success=%v result=%s error=%s", env.Success, env.Result, env.Error)
	time.Sleep(time.Second)
	reg1b, _ := registryByUID("input_boolean", id1)
	attrs, _ = stateOf(reg1b.EntityID)
	t.Logf("ORACLE after item rename: entity_id=%q friendly_name=%v icon=%v", reg1b.EntityID, attrs["friendly_name"], attrs["icon"])

	// 3. list: storage items only, or YAML ones too?
	env = ws.mustSucceed(t, map[string]any{"type": "input_boolean/list"})
	t.Logf("ORACLE input_boolean/list → %s", env.Result)

	// 4. name that is not a slug: what id and entity_id?
	env = ws.mustSucceed(t, map[string]any{"type": "input_boolean/create", "name": "Küche Licht"})
	id4 := itemID(env)
	reg4, _ := registryByUID("input_boolean", id4)
	t.Logf("ORACLE create name=%q → id %q entity_id %q", "Küche Licht", id4, reg4.EntityID)

	// 5. name colliding with a YAML helper id (oracle_trigger_a): _2?
	env = ws.send(t, map[string]any{"type": "input_boolean/create", "name": "oracle_trigger_a"})
	t.Logf("ORACLE create name=oracle_trigger_a (YAML id exists) → success=%v result=%s error=%s", env.Success, env.Result, env.Error)
	if env.Success {
		id5 := itemID(env)
		reg5, _ := registryByUID("input_boolean", id5)
		t.Logf("ORACLE   → id %q entity_id %q", id5, reg5.EntityID)
	}

	// 6. name whose slug is free as an item id but whose entity_id is taken by
	// a registry entry of another platform: rename a YAML helper's entity first.
	if err := hws.EntityRegistryUpdate(ctx, "input_boolean.oracle_never", map[string]any{"new_entity_id": "input_boolean.pg_squat"}); err != nil {
		t.Logf("ORACLE squat setup failed: %v", err)
	} else {
		env = ws.mustSucceed(t, map[string]any{"type": "input_boolean/create", "name": "pg_squat"})
		id6 := itemID(env)
		reg6, _ := registryByUID("input_boolean", id6)
		t.Logf("ORACLE create name=pg_squat (entity_id squatted) → id %q entity_id %q", id6, reg6.EntityID)
	}

	// 7. delete: registry entry and state gone? Then re-create: same entity_id?
	if err := hws.EntityRegistryUpdate(ctx, reg1b.EntityID, map[string]any{"area_id": nil, "labels": []string{}}); err != nil {
		t.Logf("registry touch: %v", err)
	}
	env = ws.send(t, map[string]any{"type": "input_boolean/delete", "input_boolean_id": id1})
	t.Logf("ORACLE delete → success=%v result=%s error=%s", env.Success, env.Result, env.Error)
	waitState(reg1b.EntityID, false)
	_, stillReg := registryByUID("input_boolean", id1)
	_, stillState := stateOf(reg1b.EntityID)
	t.Logf("ORACLE after delete: registry=%v state=%v", stillReg, stillState)
	env = ws.mustSucceed(t, map[string]any{"type": "input_boolean/create", "name": "pg_store_key"})
	id7 := itemID(env)
	reg7, _ := registryByUID("input_boolean", id7)
	t.Logf("ORACLE re-create name=pg_store_key → id %q entity_id %q", id7, reg7.EntityID)

	// 8. delete of an unknown id, and of a YAML id.
	env = ws.send(t, map[string]any{"type": "input_boolean/delete", "input_boolean_id": "no_such_item"})
	t.Logf("ORACLE delete unknown → success=%v error=%s", env.Success, env.Error)
	env = ws.send(t, map[string]any{"type": "input_boolean/delete", "input_boolean_id": "oracle_trigger_b"})
	t.Logf("ORACLE delete YAML id → success=%v error=%s", env.Success, env.Error)

	// 9. required fields per domain: input_number without min/max; a field
	// the schema does not know.
	env = ws.send(t, map[string]any{"type": "input_number/create", "name": "pg_num"})
	t.Logf("ORACLE input_number/create without min/max → success=%v error=%s", env.Success, env.Error)
	env = ws.send(t, map[string]any{"type": "input_boolean/create", "name": "pg_extra", "bogus": 1})
	t.Logf("ORACLE input_boolean/create with unknown key → success=%v error=%s", env.Success, env.Error)
	env = ws.send(t, map[string]any{"type": "input_boolean/create", "name": "pg_initial", "initial": true})
	t.Logf("ORACLE input_boolean/create with initial → success=%v result=%s error=%s", env.Success, env.Result, env.Error)

	// 10. every domain's list answers (the eight helper create domains + input_button).
	for _, d := range []string{"input_number", "input_select", "input_text", "input_datetime", "input_button", "counter", "timer", "schedule"} {
		env = ws.send(t, map[string]any{"type": d + "/list"})
		t.Logf("ORACLE %s/list → success=%v bytes=%d error=%s", d, env.Success, len(env.Result), env.Error)
	}
}

// matchedWS reads past any frame whose id is not the one just sent, logging
// it: rawWS.send takes the next frame as the answer, and a stray frame shifts
// every later answer by one.
type matchedWS struct{ *rawWS }

func (m *matchedWS) send(t *testing.T, msg map[string]any) rawWSEnvelope {
	t.Helper()
	env := m.rawWS.send(t, msg)
	for env.ID != m.nextID {
		t.Logf("ORACLE stray frame for %v: id=%d type=%s success=%v result=%s", msg["type"], env.ID, env.Type, env.Success, env.Result)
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
