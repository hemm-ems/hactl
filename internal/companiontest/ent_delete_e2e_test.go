//go:build companion

package companiontest

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// ============================================================================
// Restored ghosts and who deletes them (#196, D-245..D-249).
//
// A ghost is made here the way an instance makes one: the definition goes
// away and the registry entry stays. The companion's own DELETE removes the
// automation (or script) from its YAML file and reloads the domain, and does
// nothing to the entity registry — that cleanup is hactl's, so driving the
// companion directly leaves exactly the debris a hand edit plus a reload
// leaves. Home Assistant then writes `unavailable` + `restored: true` for the
// registered entity at once (helpers/entity.py, no restart needed).
// ============================================================================

// makeGhostAutomation creates an automation through hactl, removes its
// definition behind hactl's back, and waits for Home Assistant to restore its
// state. It returns the ghost's attributes, as HA reports them.
func makeGhostAutomation(t *testing.T, configID, alias string) map[string]any {
	t.Helper()
	entityID := "automation." + configID
	content := "id: " + configID + "\nalias: " + alias + "\nmode: single\n" +
		"triggers:\n  - trigger: time\n    at: \"05:00:00\"\nactions:\n  - delay: \"00:00:01\"\n"
	f := writeTempYAML(t, configID+".yaml", content)
	if out, err := runHactlE2E(t, "auto", "create", "--confirm", "-f", f); err != nil {
		t.Fatalf("auto create --confirm: %v\n%s", err, out)
	}
	waitForHAState(t, entityID)
	if _, err := testClient.DeleteAutomationDef(context.Background(), configID); err != nil {
		t.Fatalf("removing %s from automations.yaml through the companion: %v", configID, err)
	}
	return waitForGhost(t, entityID)
}

// makeGhostScript is makeGhostAutomation for a script: the key is the object id.
func makeGhostScript(t *testing.T, key string) {
	t.Helper()
	entityID := "script." + key
	content := key + ":\n  alias: Ghost " + key + "\n  sequence:\n    - delay: \"00:00:01\"\n"
	f := writeTempYAML(t, key+".yaml", content)
	if out, err := runHactlE2E(t, "script", "create", "--confirm", "-f", f); err != nil {
		t.Fatalf("script create --confirm: %v\n%s", err, out)
	}
	waitForHAState(t, entityID)
	if _, err := testClient.DeleteScriptDef(context.Background(), key); err != nil {
		t.Fatalf("removing %s from scripts.yaml through the companion: %v", key, err)
	}
	waitForGhost(t, entityID)
}

// waitForGhost polls until HA reports entityID as restored, and fails when it
// never does — or when its registry entry went with the definition, which
// would make it no ghost at all.
func waitForGhost(t *testing.T, entityID string) map[string]any {
	t.Helper()
	for range 40 {
		state, attrs, ok := haStateOf(t, entityID)
		if ok && attrs["restored"] == true {
			if state != "unavailable" {
				t.Fatalf("%s is restored but its state is %q, not unavailable", entityID, state)
			}
			if !registryHas(t, entityID) {
				t.Fatalf("%s has a restored state but no registry entry", entityID)
			}
			return attrs
		}
		time.Sleep(250 * time.Millisecond)
	}
	state, attrs, ok := haStateOf(t, entityID)
	t.Fatalf("%s never became a restored ghost (present=%v state=%q attrs=%v)", entityID, ok, state, attrs)
	return nil
}

func attrKeys(attrs map[string]any) []string {
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestE2EGhostAutomationAttributes records ORACLE-1 of the #196 research: does
// a restored automation ghost still carry its config `id` attribute? R3 read
// the code as "no". HA 2026.11.2 answers yes — `id` is the automation's
// capability attribute, kept in the registry's capabilities and written back
// by write_unavailable_state. The design (D-246) does not rest on either
// answer: the YAML entry is gone, so `auto delete` has nothing to delete
// whatever the state says. The keys are logged so the observation is on
// record per HA version.
func TestE2EGhostAutomationAttributes(t *testing.T) {
	attrs := makeGhostAutomation(t, "e2e_ghost_attrs", "E2E Ghost Attrs")
	t.Logf("restored ghost automation attributes on this HA: %v (keys %v)", attrs, attrKeys(attrs))
	if restored, _ := attrs["restored"].(bool); !restored {
		t.Fatalf("the ghost's state does not carry restored: true, so nothing in hactl could tell it "+
			"from a live automation: %v", attrs)
	}
	if _, has := attrs["id"]; has {
		t.Logf("ORACLE-1: this HA keeps attributes.id on a restored automation (%v)", attrs["id"])
	} else {
		t.Logf("ORACLE-1: this HA drops attributes.id on a restored automation")
	}
	assertNoGhostCleanup(t, "automation.e2e_ghost_attrs")
}

// TestE2EAutoDeleteGhostRefusesInPreview is the reproduction of the H-2
// inversion R3 §1.3 read out of the code: `auto delete <ghost>` used to
// preview "would delete automation", and `--confirm` then failed with the
// companion's 404 and left the ghost in place. The preview now refuses and
// names `ent delete`, and the confirmed run refuses with the same words before
// it writes anything.
func TestE2EAutoDeleteGhostRefusesInPreview(t *testing.T) {
	const configID = "e2e_ghost_autodel"
	const entityID = "automation." + configID
	makeGhostAutomation(t, configID, "E2E Ghost Autodel")

	preview, previewErr := runHactlE2E(t, "auto", "delete", entityID)
	t.Logf("auto delete %s (preview), err=%v:\n%s", entityID, previewErr, preview)
	confirm, confirmErr := runHactlE2E(t, "auto", "delete", "--confirm", entityID)
	t.Logf("auto delete --confirm %s, err=%v:\n%s", entityID, confirmErr, confirm)

	for name, run := range map[string]struct {
		out string
		err error
	}{"preview": {preview, previewErr}, "confirm": {confirm, confirmErr}} {
		if run.err == nil {
			t.Errorf("%s: auto delete of a restored ghost exited 0:\n%s", name, run.out)
		}
		if strings.Contains(run.out, "would delete automation") || strings.Contains(run.out, "deleted automation") {
			t.Errorf("%s: auto delete promised or reported a delete it cannot do:\n%s", name, run.out)
		}
		if !strings.Contains(run.out, "hactl ent delete "+entityID) {
			t.Errorf("%s: the refusal does not name `hactl ent delete %s`:\n%s", name, entityID, run.out)
		}
	}
	// The refusal wrote nothing: the ghost is still there for ent delete.
	if !registryHas(t, entityID) {
		t.Errorf("%s left the registry although auto delete refused", entityID)
	}
	assertNoGhostCleanup(t, entityID)
}

// assertNoGhostCleanup removes a ghost a test made, so the next test in the
// tier does not inherit it. It goes through the registry directly: whether
// `ent delete` works is what the other tests here assert, and cleanup is not
// the place to depend on it.
func assertNoGhostCleanup(t *testing.T, entityID string) {
	t.Helper()
	t.Cleanup(func() {
		ctx := context.Background()
		if present, err := entityRegistryContains(ctx, entityID); err != nil || !present {
			return
		}
		removeRegistryEntry(t, entityID)
	})
}

// removeRegistryEntry removes entityID from HA's entity registry directly.
func removeRegistryEntry(t *testing.T, entityID string) {
	t.Helper()
	ctx := context.Background()
	ws := haapi.NewWSClient(haURL, haToken)
	if err := ws.Connect(ctx); err != nil {
		t.Errorf("cleanup: connecting to HA: %v", err)
		return
	}
	defer func() { _ = ws.Close() }()
	if err := ws.EntityRegistryRemove(ctx, entityID); err != nil {
		t.Errorf("cleanup: removing %s from the registry: %v", entityID, err)
	}
}

// TestE2EEntDeleteRemovesAGhost — writeback row: a restored ghost previews as
// a delete, and the confirmed run leaves no registry entry and no state,
// read back over HA's own API.
func TestE2EEntDeleteRemovesAGhost(t *testing.T) {
	const entityID = "automation.e2e_ghost_entdel"
	makeGhostAutomation(t, "e2e_ghost_entdel", "E2E Ghost Entdel")
	assertNoGhostCleanup(t, entityID)

	preview, err := runHactlE2E(t, "ent", "delete", entityID)
	t.Logf("ent delete %s (preview), err=%v:\n%s", entityID, err, preview)
	if err != nil || !strings.Contains(preview, entityID+": delete") || !strings.Contains(preview, "none found") {
		t.Fatalf("preview: %v\n%s", err, preview)
	}
	if !registryHas(t, entityID) {
		t.Fatalf("the preview removed %s", entityID)
	}
	out, err := runHactlE2E(t, "ent", "delete", "--confirm", entityID)
	t.Logf("ent delete --confirm %s, err=%v:\n%s", entityID, err, out)
	if err != nil || !strings.Contains(out, "deleted registry entry "+entityID) || strings.Contains(out, "warning:") {
		t.Fatalf("confirm: %v\n%s", err, out)
	}
	assertNoGhost(t, entityID)
}

// TestE2EEntDeleteRefusesALiveEntity — a live automation is refused, with or
// without --confirm, and its registry entry stays.
func TestE2EEntDeleteRefusesALiveEntity(t *testing.T) {
	const configID = "e2e_entdel_live"
	const entityID = "automation." + configID
	content := "id: " + configID + "\nalias: E2E Entdel Live\nmode: single\n" +
		"triggers:\n  - trigger: time\n    at: \"05:10:00\"\nactions:\n  - delay: \"00:00:01\"\n"
	if out, err := runHactlE2E(t, "auto", "create", "--confirm", "-f", writeTempYAML(t, configID+".yaml", content)); err != nil {
		t.Fatalf("auto create: %v\n%s", err, out)
	}
	waitForHAState(t, entityID)
	t.Cleanup(func() { _, _ = runHactlE2E(t, "auto", "delete", "--confirm", configID) })

	for _, args := range [][]string{{"ent", "delete", entityID}, {"ent", "delete", "--confirm", "--force-refs", entityID}} {
		out, err := runHactlE2E(t, args...)
		if err == nil || !strings.Contains(out, "live") || !strings.Contains(out, "hactl auto delete "+entityID) {
			t.Errorf("%v: err = %v, want a live refusal naming auto delete\n%s", args, err, out)
		}
	}
	if !registryHas(t, entityID) {
		t.Errorf("%s left the registry although ent delete refused", entityID)
	}
}

// TestE2EEntDeleteBlockedByAReference — a ghost script that a live automation
// still calls is blocked, naming the reference; --force-refs then deletes it.
func TestE2EEntDeleteBlockedByAReference(t *testing.T) {
	const key = "e2e_ghost_reffed"
	const scriptEntity = "script." + key
	makeGhostScript(t, key)
	assertNoGhostCleanup(t, scriptEntity)

	const autoID = "e2e_entdel_referrer"
	content := "id: " + autoID + "\nalias: E2E Entdel Referrer\nmode: single\n" +
		"triggers:\n  - trigger: time\n    at: \"05:20:00\"\nactions:\n  - action: script.turn_on\n    target:\n      entity_id: " + scriptEntity + "\n"
	if out, err := runHactlE2E(t, "auto", "create", "--confirm", "-f", writeTempYAML(t, autoID+".yaml", content)); err != nil {
		t.Fatalf("auto create: %v\n%s", err, out)
	}
	t.Cleanup(func() { _, _ = runHactlE2E(t, "auto", "delete", "--confirm", autoID) })

	out, err := runHactlE2E(t, "ent", "delete", "--confirm", scriptEntity)
	t.Logf("ent delete --confirm %s (referenced), err=%v:\n%s", scriptEntity, err, out)
	if err == nil || !strings.Contains(out, "still referenced") || !strings.Contains(out, "automations.yaml") ||
		!strings.Contains(out, "--force-refs") {
		t.Fatalf("a referenced ghost was not blocked: %v\n%s", err, out)
	}
	if !registryHas(t, scriptEntity) {
		t.Fatalf("%s left the registry although the delete was blocked", scriptEntity)
	}

	out, err = runHactlE2E(t, "ent", "delete", "--confirm", "--force-refs", scriptEntity)
	if err != nil || !strings.Contains(out, "deleted registry entry "+scriptEntity) {
		t.Fatalf("--force-refs: %v\n%s", err, out)
	}
	assertNoGhost(t, scriptEntity)
}

// TestE2EScriptDeleteGhostRefuses — `script delete <ghost>` refuses in the
// preview and names ent delete, as auto delete does.
func TestE2EScriptDeleteGhostRefuses(t *testing.T) {
	const key = "e2e_ghost_scriptdel"
	makeGhostScript(t, key)
	assertNoGhostCleanup(t, "script."+key)
	for _, args := range [][]string{{"script", "delete", key}, {"script", "delete", "--confirm", key}} {
		out, err := runHactlE2E(t, args...)
		t.Logf("%v, err=%v:\n%s", args, err, out)
		if err == nil || !strings.Contains(out, "hactl ent delete script."+key) {
			t.Errorf("%v: err = %v, want a refusal naming ent delete\n%s", args, err, out)
		}
	}
	if !registryHas(t, "script."+key) {
		t.Errorf("script.%s left the registry although script delete refused", key)
	}
}
