//go:build companion

package companiontest

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// ============================================================================
// #230: `helper delete` of a helper written inline in configuration.yaml
// (D-343, companion D-14).
//
// The dry run said "would delete helper" and --confirm then got the
// companion's 409, because the companion's delete only spliced a file whose
// root was the domain's mapping. The companion now cuts the entry like
// `config block-rm` and reloads the domain; Home Assistant removes the entity
// and its registry row with the reload (companion oracle
// test_a_removed_key_and_a_reload_leave_no_entity_and_no_registry_row).
// Asserted through the CLI binary against a real HA and a real companion.
// ============================================================================

// inlineHelperFixture is configuration.yaml with its input_boolean, input_number
// and timer keys replaced by the inline mappings below; the original comes
// back, and the three domains are reloaded from it, when the test ends.
const inlineHelperFixture = `
input_boolean:
  e2e_inl_keep:
    name: E2E Inline Keep
  # the drop's own comment
  e2e_inl_drop:
    name: E2E Inline Drop
input_number:
  e2e_inl_num_keep:
    name: E2E Inline Number Keep
    min: 0
    max: 10
  e2e_inl_num_drop:
    name: E2E Inline Number Drop
    min: 0
    max: 10
timer:
  e2e_inl_timer:
    duration: "00:01:00"
`

var inlineHelperDomains = []string{"input_boolean", "input_number", "timer"}

func seedInlineHelpers(t *testing.T, fixture string) {
	t.Helper()
	original := readConfigFileE2E(t, "configuration.yaml")
	stripped := original
	for _, d := range inlineHelperDomains {
		stripped = stripDomainKeys(stripped, d)
	}
	t.Cleanup(func() {
		writeConfigFileE2E(t, "configuration.yaml", original)
		reloadHelperDomains(t)
	})
	writeConfigFileE2E(t, "configuration.yaml", strings.TrimRight(stripped, "\n")+"\n"+fixture)
	reloadHelperDomains(t)
}

func reloadHelperDomains(t *testing.T) {
	t.Helper()
	for _, d := range inlineHelperDomains {
		if _, err := haapi.New(haURL, haToken).CallService(context.Background(), d, "reload", map[string]any{}); err != nil {
			t.Fatalf("%s.reload: %v", d, err)
		}
	}
}

// registryHolds reports whether HA's entity registry has a row for entityID.
func registryHolds(t *testing.T, entityID string) bool {
	t.Helper()
	var rows []struct {
		EntityID string `json:"entity_id"`
	}
	if err := json.Unmarshal(haWSCommand(t, "config/entity_registry/list", nil), &rows); err != nil {
		t.Fatalf("decoding the entity registry: %v", err)
	}
	for _, r := range rows {
		if r.EntityID == entityID {
			return true
		}
	}
	return false
}

// TestE2EHelperDeleteInlineByEitherAddressCLI deletes inline helpers in two
// domains, one by its key and one by its entity_id, after reading both by
// both forms; then the last timer, which leaves `timer:` empty. Every run
// leaves the entity, its registry row and its lines gone and everything else
// in the file in place.
func TestE2EHelperDeleteInlineByEitherAddressCLI(t *testing.T) {
	seedInlineHelpers(t, inlineHelperFixture)
	for _, id := range []string{"input_boolean.e2e_inl_keep", "input_boolean.e2e_inl_drop", "input_number.e2e_inl_num_drop", "timer.e2e_inl_timer"} {
		waitForHAState(t, id)
	}

	// Both address forms read a YAML helper (D-343).
	for _, ref := range []string{"e2e_inl_drop", "input_boolean.e2e_inl_drop"} {
		out, err := runHactlE2E(t, "helper", "show", ref)
		if err != nil || !strings.Contains(out, "E2E Inline Drop") || !strings.Contains(out, "source: yaml") {
			t.Errorf("helper show %s: err=%v\n%s", ref, err, out)
		}
	}
	if out, err := runHactlE2E(t, "helper", "cat", "input_number.e2e_inl_num_drop"); err != nil || !strings.Contains(out, "E2E Inline Number Drop") {
		t.Errorf("helper cat by entity_id: err=%v\n%s", err, out)
	}

	for _, tc := range []inlineDeleteCase{
		{"input_boolean.e2e_inl_drop", "input_boolean.e2e_inl_drop", "# the drop's own comment\n  e2e_inl_drop:", "e2e_inl_keep:"},
		{"e2e_inl_num_drop", "input_number.e2e_inl_num_drop", "e2e_inl_num_drop:", "e2e_inl_num_keep:"},
	} {
		deleteInlineHelperE2E(t, tc)
	}
	waitForHAState(t, "input_boolean.e2e_inl_keep")
	waitForHAState(t, "input_number.e2e_inl_num_keep")

	// The last timer leaves its key empty, which Home Assistant loads as no
	// timers (companion oracle test_an_empty_domain_key_in_a_package_is_valid_and_reloads).
	out, err := runHactlE2E(t, "helper", "delete", "e2e_inl_timer", "--confirm")
	if err != nil {
		t.Fatalf("delete the last timer: %v\n%s", err, out)
	}
	after := readConfigFileE2E(t, "configuration.yaml")
	if strings.Contains(after, "e2e_inl_timer") || !strings.Contains(after, "\ntimer:") {
		t.Errorf("the last timer did not leave an empty timer: key:\n%s", after)
	}
	if strings.Contains(out, "did not reload") {
		t.Errorf("timer did not reload after its last entry went:\n%s", out)
	}
	if _, _, ok := haStateOf(t, "timer.e2e_inl_timer"); ok {
		t.Error("timer.e2e_inl_timer is still a state after the delete")
	}
	if result, errs := haCheckConfig(t); result != "valid" {
		t.Errorf("check_config after the deletes: %s\n%s", result, errs)
	}
}

// haCheckConfig asks Home Assistant itself whether the config on disk is
// valid: its result ("valid"/"invalid") and errors.
func haCheckConfig(t *testing.T) (result, errs string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, haURL+"/api/config/core/check_config", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+haToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("check_config: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	var body struct {
		Result string  `json:"result"`
		Errors *string `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("check_config answered %s: %v", resp.Status, err)
	}
	if body.Errors != nil {
		errs = *body.Errors
	}
	return body.Result, errs
}

// inlineDeleteCase is one inline helper to delete: the address typed, the
// entity it is, text the cut must take with it and text it must leave.
type inlineDeleteCase struct{ ref, entityID, gone, kept string }

// deleteInlineHelperE2E previews the delete (which must name the file and the
// lines and write nothing), confirms it, and checks the file, the state and
// the registry row afterwards.
func deleteInlineHelperE2E(t *testing.T, tc inlineDeleteCase) {
	t.Helper()
	before := readConfigFileE2E(t, "configuration.yaml")
	preview, err := runHactlE2E(t, "helper", "delete", tc.ref)
	if err != nil {
		t.Fatalf("dry run %s: %v\n%s", tc.ref, err, preview)
	}
	if !strings.Contains(preview, "configuration.yaml") || !strings.Contains(preview, "lines") {
		t.Errorf("dry run %s does not name the file and the lines:\n%s", tc.ref, preview)
	}
	if got := readConfigFileE2E(t, "configuration.yaml"); got != before {
		t.Fatalf("the dry run of %s changed configuration.yaml", tc.ref)
	}

	out, err := runHactlE2E(t, "helper", "delete", tc.ref, "--confirm")
	if err != nil {
		t.Fatalf("delete %s: %v\n%s", tc.ref, err, out)
	}
	if !strings.Contains(out, "configuration.yaml") || !strings.Contains(out, "backup:") {
		t.Errorf("delete %s does not name the file and the backup:\n%s", tc.ref, out)
	}
	if strings.Contains(out, "did not reload") {
		t.Errorf("delete %s: Home Assistant did not reload:\n%s", tc.ref, out)
	}
	after := readConfigFileE2E(t, "configuration.yaml")
	if strings.Contains(after, tc.gone) || !strings.Contains(after, tc.kept) {
		t.Errorf("delete %s cut the wrong lines:\n%s", tc.ref, after)
	}
	if _, _, ok := haStateOf(t, tc.entityID); ok {
		t.Errorf("%s is still a state after the delete", tc.entityID)
	}
	if registryHolds(t, tc.entityID) {
		t.Errorf("%s is still in the entity registry after the delete", tc.entityID)
	}
}

// TestE2EHelperDeleteInlinePreviewRefusesWhatConfirmRefusesCLI — the dry run
// asks the companion's preview, which makes every check the delete makes: a
// helper another one aliases cannot be cut without breaking the alias, so the
// preview refuses it with the same message --confirm prints, and the file is
// untouched by both.
func TestE2EHelperDeleteInlinePreviewRefusesWhatConfirmRefusesCLI(t *testing.T) {
	seedInlineHelpers(t, `
input_boolean:
  e2e_inl_anchor: &e2e_inl_base
    name: E2E Inline Anchor
  e2e_inl_alias: *e2e_inl_base
`)
	before := readConfigFileE2E(t, "configuration.yaml")

	preview, previewErr := runHactlE2E(t, "helper", "delete", "input_boolean.e2e_inl_anchor")
	confirm, confirmErr := runHactlE2E(t, "helper", "delete", "input_boolean.e2e_inl_anchor", "--confirm")
	if previewErr == nil || confirmErr == nil {
		t.Fatalf("an aliased helper's delete was not refused by both runs:\ndry-run (err=%v):\n%s\n--confirm (err=%v):\n%s",
			previewErr, preview, confirmErr, confirm)
	}
	const reason = "Helper 'e2e_inl_anchor' cannot be deleted"
	for run, out := range map[string]string{"dry-run": preview + previewErr.Error(), "--confirm": confirm + confirmErr.Error()} {
		if !strings.Contains(out, reason) {
			t.Errorf("the %s refusal is not the companion's:\n%s", run, out)
		}
		if strings.Contains(out, "use --confirm") {
			t.Errorf("the %s refusal offers --confirm:\n%s", run, out)
		}
	}
	if got := readConfigFileE2E(t, "configuration.yaml"); got != before {
		t.Errorf("a refused delete changed configuration.yaml:\n%s", got)
	}
}
