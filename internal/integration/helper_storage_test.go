//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/hatest"
)

// The storage route of `helper create` / `helper delete` (#180, D-239..D-243)
// against a real Home Assistant, with no companion. The oracle fixture writes
// `input_boolean:` inline in configuration.yaml — the layout #180 reports,
// where the YAML route can only refuse.
var (
	storageHelperOnce sync.Once
	storageHelperHA   *hatest.Instance
)

func getStorageHelperHA(t *testing.T) *hatest.Instance {
	t.Helper()
	storageHelperOnce.Do(func() {
		storageHelperHA = hatest.StartShared(t, hatest.WithFixture("oracle"))
		waitForRunning(t, storageHelperHA)
	})
	if storageHelperHA == nil {
		t.Fatal("storage helper HA instance unavailable")
	}
	return storageHelperHA
}

func writeHelperInput(t *testing.T, content string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "helper.yaml")
	if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// storageItem reads one input_boolean storage item back over the WebSocket,
// never through hactl (H-12).
func storageItem(t *testing.T, ws *haapi.WSClient, id string) (haapi.HelperItem, bool) {
	t.Helper()
	items, err := ws.HelperItemList(context.Background(), "input_boolean")
	if err != nil {
		t.Fatalf("input_boolean/list: %v", err)
	}
	for _, it := range items {
		if haapi.HelperItemID(it) == id {
			return it, true
		}
	}
	return nil, false
}

func registryHas(t *testing.T, ws *haapi.WSClient, pred func(haapi.EntityRegistryEntry) bool) (haapi.EntityRegistryEntry, bool) {
	t.Helper()
	entries, err := ws.EntityRegistryList(context.Background())
	if err != nil {
		t.Fatalf("entity registry: %v", err)
	}
	for _, e := range entries {
		if pred(e) {
			return e, true
		}
	}
	return haapi.EntityRegistryEntry{}, false
}

func friendlyName(t *testing.T, client *haapi.Client, entityID string) (string, bool) {
	t.Helper()
	raw, err := client.GetState(context.Background(), entityID)
	if err != nil {
		return "", false
	}
	var st struct {
		Attributes map[string]any `json:"attributes"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("decoding %s: %v", entityID, err)
	}
	name, _ := st.Attributes["friendly_name"].(string)
	return name, true
}

// TestHelperStorageCreateDeleteRoundTrip — #180 end to end: on the inline
// layout, with no companion, a helper is created with its display name
// (D-240), deleted by entity_id with a backup first (D-243) — Home Assistant
// removing the registry entry and the state — and made again from the backup
// with the same entity_id.
func TestHelperStorageCreateDeleteRoundTrip(t *testing.T) {
	inst := getStorageHelperHA(t)
	dir := inst.Dir()
	ws := oracleWS(t, inst)
	client := haapi.New(inst.URL(), inst.Token())
	const entityID = "input_boolean.pg_round_trip"

	file := writeHelperInput(t, "pg_round_trip:\n  name: Round Trip\n  icon: mdi:sync\n")
	create := storageCreateArgs(file)
	if preview := runHactlDir(t, dir, create...); !strings.Contains(preview, "dry-run: would create helper") || !strings.Contains(preview, entityID) {
		t.Fatalf("preview:\n%s", preview)
	}
	if _, ok := storageItem(t, ws, "pg_round_trip"); ok {
		t.Fatal("the preview created the helper")
	}
	out := runHactlDir(t, dir, withConfirm(create)...)
	if !strings.Contains(out, "entity_id: "+entityID) || strings.Contains(out, "warning") {
		t.Fatalf("create:\n%s", out)
	}
	item, ok := storageItem(t, ws, "pg_round_trip")
	if !ok || item["name"] != "Round Trip" || item["icon"] != "mdi:sync" {
		t.Fatalf("the stored item is %v (found %v), want the display name and the icon", item, ok)
	}
	waitFor(t, func() bool { n, _ := friendlyName(t, client, entityID); return n == "Round Trip" })

	if preview := runHactlDir(t, dir, "helper", "delete", entityID); !strings.Contains(preview, "dry-run: would delete helper") {
		t.Fatalf("delete preview:\n%s", preview)
	}
	out = runHactlDir(t, dir, "helper", "delete", entityID, "--confirm")
	if strings.Contains(out, "warning") {
		t.Errorf("the read-back found something left behind:\n%s", out)
	}
	if _, ok := storageItem(t, ws, "pg_round_trip"); ok {
		t.Error("the item outlived the delete")
	}
	if _, ok := registryHas(t, ws, func(e haapi.EntityRegistryEntry) bool { return e.EntityID == entityID }); ok {
		t.Error("the registry entry outlived the delete")
	}
	if _, ok := friendlyName(t, client, entityID); ok {
		t.Error("the state outlived the delete")
	}

	backups, err := filepath.Glob(filepath.Join(dir, "backups", "helpers", "*_input_boolean_pg_round_trip.yaml"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups %v (%v), want one", backups, err)
	}
	if !strings.Contains(out, backups[0]) {
		t.Errorf("the result does not print the backup %s:\n%s", backups[0], out)
	}
	recreate := storageCreateArgs(backups[0])
	runHactlDir(t, dir, recreate...)
	if again := runHactlDir(t, dir, withConfirm(recreate)...); !strings.Contains(again, "entity_id: "+entityID) {
		t.Fatalf("re-create from the backup:\n%s", again)
	}
	if item, ok := storageItem(t, ws, "pg_round_trip"); !ok || item["name"] != "Round Trip" || item["icon"] != "mdi:sync" {
		t.Errorf("re-created as %v (found %v)", item, ok)
	}
}

// TestHelperStorageCreateRefusesASquattedEntityID — D-241 on the real thing:
// the item id is free, but another registry entry holds `<domain>.<key>`, and
// Home Assistant would answer the create with `<domain>.<key>_2` (oracle). The
// preview refuses, naming the holder, and so does --confirm; nothing is made.
func TestHelperStorageCreateRefusesASquattedEntityID(t *testing.T) {
	inst := getStorageHelperHA(t)
	dir := inst.Dir()
	ws := oracleWS(t, inst)
	if err := ws.EntityRegistryUpdate(context.Background(), "input_boolean.oracle_trigger_b",
		map[string]any{"new_entity_id": "input_boolean.pg_squatted"}); err != nil {
		t.Fatalf("squat setup: %v", err)
	}
	t.Cleanup(func() {
		_ = ws.EntityRegistryUpdate(context.Background(), "input_boolean.pg_squatted",
			map[string]any{"new_entity_id": "input_boolean.oracle_trigger_b"})
	})

	args := storageCreateArgs(writeHelperInput(t, "pg_squatted:\n  name: Squatted\n"))
	for _, confirm := range []bool{false, true} {
		a := args
		if confirm {
			a = withConfirm(args)
		}
		out, err := runHactlDirErr(t, dir, a...)
		if err == nil {
			t.Fatalf("confirm=%v: a create HA would suffix was not refused:\n%s", confirm, out)
		}
		if !strings.Contains(err.Error(), "input_boolean.pg_squatted") || !strings.Contains(err.Error(), "pg_squatted_2") {
			t.Errorf("confirm=%v: refusal %v does not name the holder and the suffix", confirm, err)
		}
	}
	if _, ok := storageItem(t, ws, "pg_squatted"); ok {
		t.Error("a refused create made the helper")
	}
}

// storageCreateArgs is `helper create input_boolean --source storage -f file`.
func storageCreateArgs(file string) []string {
	return []string{"helper", "create", "input_boolean", "--source", "storage", "-f", file}
}

// withConfirm returns args with --confirm appended, leaving args alone.
func withConfirm(args []string) []string {
	return append(append(make([]string, 0, len(args)+1), args...), "--confirm")
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 10s")
		}
		time.Sleep(200 * time.Millisecond)
	}
}
