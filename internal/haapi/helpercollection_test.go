package haapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWSSkipsAFrameForAnEarlierRequest — D-244, from the #180 oracle: Home
// Assistant 2026.11.2 answers `<domain>/delete` of an unknown id twice, a
// not_found error and then `success: true, result: null` for the same id
// (`ws_delete_item` does not return after send_error). The client took the
// next frame as the next answer, so every later request on the connection
// read the answer meant for the one before it.
//
// The rig answers exactly as HA did. The assertion is on the requests AFTER
// the double answer: each must get its own result, through sendCommand and
// through a direct sender (SystemLogList) alike.
func TestWSSkipsAFrameForAnEarlierRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_ = c.WriteJSON(map[string]string{"type": "auth_required"})
		var auth map[string]any
		_ = c.ReadJSON(&auth)
		_ = c.WriteJSON(map[string]string{"type": "auth_ok"})
		for {
			var cmd map[string]any
			if c.ReadJSON(&cmd) != nil {
				return
			}
			switch cmd["type"] {
			case "input_boolean/delete":
				_ = c.WriteJSON(map[string]any{"id": cmd["id"], "type": "result", "success": false,
					"error": map[string]string{"code": "not_found", "message": "Unable to find input_boolean_id no_such_item"}})
				_ = c.WriteJSON(map[string]any{"id": cmd["id"], "type": "result", "success": true, "result": nil})
			case "input_boolean/list":
				_ = c.WriteJSON(map[string]any{"id": cmd["id"], "type": "result", "success": true,
					"result": []any{map[string]any{"id": "pg_store_key", "name": "Store"}}})
			case "system_log/list":
				_ = c.WriteJSON(map[string]any{"id": cmd["id"], "type": "result", "success": true,
					"result": []any{map[string]any{"name": "homeassistant.core", "level": "ERROR", "message": []string{"m"}}}})
			}
		}
	}))
	defer srv.Close()

	ws := NewWSClient(srv.URL, "tok")
	ctx := context.Background()
	if err := ws.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()

	err := ws.HelperItemDelete(ctx, "input_boolean", "no_such_item")
	if err == nil || !strings.Contains(err.Error(), "Unable to find") {
		t.Fatalf("delete of an unknown id = %v, want HA's not_found error", err)
	}
	items, err := ws.HelperItemList(ctx, "input_boolean")
	if err != nil {
		t.Fatalf("the list after the double answer: %v (it read the delete's second frame)", err)
	}
	if len(items) != 1 || HelperItemID(items[0]) != "pg_store_key" {
		t.Fatalf("the list after the double answer = %v, want its own one item", items)
	}

	if delErr := ws.HelperItemDelete(ctx, "input_boolean", "no_such_item"); delErr == nil {
		t.Fatal("second delete of an unknown id succeeded")
	}
	logs, err := ws.SystemLogList(ctx)
	if err != nil || len(logs) != 1 || logs[0].Name != "homeassistant.core" {
		t.Fatalf("a direct sender after the double answer = %v, %v; want its own one entry", logs, err)
	}
}

// TestHelperCollectionRefusesWhatItHasNoCommandFor — the literal switch is the
// whole table: a domain or operation outside it is never sent.
func TestHelperCollectionRefusesWhatItHasNoCommandFor(t *testing.T) {
	ws := NewWSClient("http://127.0.0.1:1", "tok")
	for _, c := range [][2]string{{"zone", "create"}, {"input_boolean", "rename"}, {"script", "delete"}} {
		if _, err := ws.helperCollection(context.Background(), c[0], c[1], nil); err == nil ||
			!strings.Contains(err.Error(), "not a helper storage collection command") {
			t.Errorf("%s/%s: %v, want a refusal before anything is sent", c[0], c[1], err)
		}
	}
}
