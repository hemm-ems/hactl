//go:build integration

package integration

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

// ============================================================================
// Oracle for `dash save`'s stale-write guard (issue #219, D-300).
//
// The guard compares a hash of the stored config with the `--base` the caller
// read. Whether hactl can lean on Home Assistant for that — a version, an etag,
// a conditional save — is a question about HA, so it is asked of HA here, over
// the raw websocket (haapi decodes into structs and would hide an extra field):
//
//  1. `lovelace/config` answers the config document and nothing beside it: the
//     envelope carries id/type/success/result only, and the result is the
//     document as saved, with no version or hash key added to it.
//  2. `lovelace/config/save` takes no precondition: an extra key in the
//     command is refused by its schema, so there is no field a caller could
//     send a base in.
//  3. A save made from a stale read succeeds, and it replaces the newer
//     config: the last write wins, silently. A concurrent edit is lost unless
//     the client checks for itself.
//
// If HA grows any of the three, these tests fail and the guard deserves a
// fresh look (D-300).
// ============================================================================

const staleOraclePath = "hactl-oracle-stale"

func TestOracleLovelaceSaveHasNoVersionAndLastWriteWins(t *testing.T) {
	inst := getWriteHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())

	created := ws.mustSucceed(t, map[string]any{
		"type": "lovelace/dashboards/create", "url_path": staleOraclePath,
		"title": "Oracle stale", "require_admin": false, "show_in_sidebar": false,
	})
	var entry struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(created.Result, &entry); err != nil {
		t.Fatalf("parsing created dashboard: %v", err)
	}
	t.Cleanup(func() {
		cws := dialRawWS(t, inst.URL(), inst.Token())
		cws.send(t, map[string]any{"type": "lovelace/dashboards/delete", "dashboard_id": entry.ID})
	})

	v1 := map[string]any{"title": "v1", "views": []any{map[string]any{"path": "a", "cards": []any{}}}}
	ws.mustSucceed(t, map[string]any{"type": "lovelace/config/save", "url_path": staleOraclePath, "config": v1})

	// --- 1. the read carries the document and nothing else ---
	ws.nextID++
	if err := ws.conn.WriteJSON(map[string]any{"id": ws.nextID, "type": "lovelace/config", "url_path": staleOraclePath}); err != nil {
		t.Fatal(err)
	}
	var envelope map[string]json.RawMessage
	if err := ws.conn.ReadJSON(&envelope); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(envelope))
	for k := range envelope {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"id", "result", "success", "type"}; !slices.Equal(keys, want) {
		t.Errorf("lovelace/config's envelope keys are %v, want %v — HA may now send a version beside the config",
			keys, want)
	}
	var got map[string]any
	if err := json.Unmarshal(envelope["result"], &got); err != nil {
		t.Fatalf("parsing result: %v", err)
	}
	if !reflect.DeepEqual(got, roundTrip(t, v1)) {
		t.Errorf("lovelace/config answered %s, want exactly the saved document %s — a key was added",
			envelope["result"], mustJSON(t, v1))
	}

	// --- 2. the save takes no precondition ---
	withBase := ws.send(t, map[string]any{
		"type": "lovelace/config/save", "url_path": staleOraclePath, "config": v1, "hash": "sha256:00",
	})
	if withBase.Success {
		t.Errorf("lovelace/config/save accepted an extra `hash` key — HA may now take a precondition")
	} else if code := withBase.errCode(t); code != "invalid_format" {
		t.Errorf("an extra key was refused with code %q, want invalid_format (schema refusal): %s", code, withBase.Error)
	}

	// --- 3. a save from a stale read wins over the newer config ---
	staleRead := got // client A read v1
	v2 := map[string]any{"title": "v2 (client B)", "views": []any{map[string]any{"path": "a", "cards": []any{}}}}
	ws.mustSucceed(t, map[string]any{"type": "lovelace/config/save", "url_path": staleOraclePath, "config": v2})
	staleRead["title"] = "v3 (client A, from v1)"
	stale := ws.send(t, map[string]any{"type": "lovelace/config/save", "url_path": staleOraclePath, "config": staleRead})
	if !stale.Success {
		t.Fatalf("a save from a stale read was refused (%s) — HA may now detect concurrent edits", stale.Error)
	}
	after := ws.mustSucceed(t, map[string]any{"type": "lovelace/config", "url_path": staleOraclePath})
	var stored map[string]any
	if err := json.Unmarshal(after.Result, &stored); err != nil {
		t.Fatal(err)
	}
	if stored["title"] != "v3 (client A, from v1)" {
		t.Errorf("after a stale save the stored title is %v, want client A's — the last write no longer wins", stored["title"])
	}
}

// roundTrip passes v through JSON so it compares equal to a decoded document.
func roundTrip(t *testing.T, v any) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(mustJSON(t, v)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}
