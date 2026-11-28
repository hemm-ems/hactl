package haapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
)

// Home Assistant's storage collection for helpers (#180, D-239..D-243): the
// WebSocket commands the UI uses to list, create, update and delete a helper
// that lives in `.storage` rather than in a YAML file. Each domain has its own
// four commands; `<domain>/update` and `<domain>/delete` name the item by
// `<domain>_id`.
//
// What the oracle (TestOracleStorageHelperIdentity, HA 2026.11.2) says about
// them, and what the callers rely on:
//
//   - create mints the item id from `name` (slugified; `_2` on a collision,
//     with YAML ids too), and the entity is `<domain>.<id>` unless that
//     entity_id is taken, when it gets `_2` while the item id does not;
//   - update REPLACES the item: a field it does not resend is dropped;
//   - delete removes the entity's registry entry and state too;
//   - list answers the storage items only, never the YAML ones.

// HelperItem is one storage collection item as Home Assistant stores it: its
// `id` and the domain's own fields, free-form per domain.
type HelperItem = map[string]any

// HelperItemID returns an item's id, "" when it has none.
func HelperItemID(it HelperItem) string {
	id, _ := it["id"].(string)
	return id
}

// helperCollection sends one of the 36 collection commands. The type is
// spelled as a literal at every send so the policy surface can key each one
// (H-29) — one switch per operation, over the nine domains; a domain or
// operation outside the table is refused before anything is sent.
func (ws *WSClient) helperCollection(ctx context.Context, domain, op string, params map[string]any) (json.RawMessage, error) {
	switch op {
	case "list":
		return ws.helperCollectionList(ctx, domain, params)
	case "create":
		return ws.helperCollectionCreate(ctx, domain, params)
	case "update":
		return ws.helperCollectionUpdate(ctx, domain, params)
	case "delete":
		return ws.helperCollectionDelete(ctx, domain, params)
	}
	return nil, errNoHelperCollectionCommand(domain, op)
}

func errNoHelperCollectionCommand(domain, op string) error {
	return fmt.Errorf("%s/%s is not a helper storage collection command", domain, op)
}

func (ws *WSClient) helperCollectionList(ctx context.Context, domain string, params map[string]any) (json.RawMessage, error) {
	switch domain {
	case "input_boolean":
		return ws.sendCommand(ctx, "input_boolean/list", params)
	case "input_number":
		return ws.sendCommand(ctx, "input_number/list", params)
	case "input_select":
		return ws.sendCommand(ctx, "input_select/list", params)
	case "input_text":
		return ws.sendCommand(ctx, "input_text/list", params)
	case "input_datetime":
		return ws.sendCommand(ctx, "input_datetime/list", params)
	case "input_button":
		return ws.sendCommand(ctx, "input_button/list", params)
	case "counter":
		return ws.sendCommand(ctx, "counter/list", params)
	case "timer":
		return ws.sendCommand(ctx, "timer/list", params)
	case "schedule":
		return ws.sendCommand(ctx, "schedule/list", params)
	}
	return nil, errNoHelperCollectionCommand(domain, "list")
}

func (ws *WSClient) helperCollectionCreate(ctx context.Context, domain string, params map[string]any) (json.RawMessage, error) {
	switch domain {
	case "input_boolean":
		return ws.sendCommand(ctx, "input_boolean/create", params)
	case "input_number":
		return ws.sendCommand(ctx, "input_number/create", params)
	case "input_select":
		return ws.sendCommand(ctx, "input_select/create", params)
	case "input_text":
		return ws.sendCommand(ctx, "input_text/create", params)
	case "input_datetime":
		return ws.sendCommand(ctx, "input_datetime/create", params)
	case "input_button":
		return ws.sendCommand(ctx, "input_button/create", params)
	case "counter":
		return ws.sendCommand(ctx, "counter/create", params)
	case "timer":
		return ws.sendCommand(ctx, "timer/create", params)
	case "schedule":
		return ws.sendCommand(ctx, "schedule/create", params)
	}
	return nil, errNoHelperCollectionCommand(domain, "create")
}

func (ws *WSClient) helperCollectionUpdate(ctx context.Context, domain string, params map[string]any) (json.RawMessage, error) {
	switch domain {
	case "input_boolean":
		return ws.sendCommand(ctx, "input_boolean/update", params)
	case "input_number":
		return ws.sendCommand(ctx, "input_number/update", params)
	case "input_select":
		return ws.sendCommand(ctx, "input_select/update", params)
	case "input_text":
		return ws.sendCommand(ctx, "input_text/update", params)
	case "input_datetime":
		return ws.sendCommand(ctx, "input_datetime/update", params)
	case "input_button":
		return ws.sendCommand(ctx, "input_button/update", params)
	case "counter":
		return ws.sendCommand(ctx, "counter/update", params)
	case "timer":
		return ws.sendCommand(ctx, "timer/update", params)
	case "schedule":
		return ws.sendCommand(ctx, "schedule/update", params)
	}
	return nil, errNoHelperCollectionCommand(domain, "update")
}

func (ws *WSClient) helperCollectionDelete(ctx context.Context, domain string, params map[string]any) (json.RawMessage, error) {
	switch domain {
	case "input_boolean":
		return ws.sendCommand(ctx, "input_boolean/delete", params)
	case "input_number":
		return ws.sendCommand(ctx, "input_number/delete", params)
	case "input_select":
		return ws.sendCommand(ctx, "input_select/delete", params)
	case "input_text":
		return ws.sendCommand(ctx, "input_text/delete", params)
	case "input_datetime":
		return ws.sendCommand(ctx, "input_datetime/delete", params)
	case "input_button":
		return ws.sendCommand(ctx, "input_button/delete", params)
	case "counter":
		return ws.sendCommand(ctx, "counter/delete", params)
	case "timer":
		return ws.sendCommand(ctx, "timer/delete", params)
	case "schedule":
		return ws.sendCommand(ctx, "schedule/delete", params)
	}
	return nil, errNoHelperCollectionCommand(domain, "delete")
}

// HelperItemList returns `<domain>/list`: every storage item of the domain.
func (ws *WSClient) HelperItemList(ctx context.Context, domain string) ([]HelperItem, error) {
	raw, err := ws.helperCollection(ctx, domain, "list", nil)
	if err != nil {
		return nil, err
	}
	var items []HelperItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("parsing %s/list: %w", domain, err)
	}
	for _, it := range items {
		if HelperItemID(it) == "" {
			return nil, fmt.Errorf("%s/list answered an item without an id", domain)
		}
	}
	return items, nil
}

// HelperItemCreate sends `<domain>/create` with fields and returns the item
// Home Assistant stored.
func (ws *WSClient) HelperItemCreate(ctx context.Context, domain string, fields map[string]any) (HelperItem, error) {
	raw, err := ws.helperCollection(ctx, domain, "create", fields)
	if err != nil {
		return nil, err
	}
	return decodeHelperItem(domain+"/create", raw)
}

// HelperItemUpdate sends `<domain>/update` for the item id. Home Assistant
// replaces the item with fields, so fields must be the whole item.
func (ws *WSClient) HelperItemUpdate(ctx context.Context, domain, id string, fields map[string]any) (HelperItem, error) {
	params := make(map[string]any, len(fields)+1)
	maps.Copy(params, fields)
	params[domain+"_id"] = id
	raw, err := ws.helperCollection(ctx, domain, "update", params)
	if err != nil {
		return nil, err
	}
	return decodeHelperItem(domain+"/update", raw)
}

// HelperItemDelete sends `<domain>/delete` for the item id.
func (ws *WSClient) HelperItemDelete(ctx context.Context, domain, id string) error {
	_, err := ws.helperCollection(ctx, domain, "delete", map[string]any{domain + "_id": id})
	return err
}

func decodeHelperItem(cmdType string, raw json.RawMessage) (HelperItem, error) {
	var it HelperItem
	if err := json.Unmarshal(raw, &it); err != nil {
		return nil, fmt.Errorf("parsing %s answer: %w", cmdType, err)
	}
	if HelperItemID(it) == "" {
		return nil, errors.New(cmdType + " answered an item without an id")
	}
	return it, nil
}
