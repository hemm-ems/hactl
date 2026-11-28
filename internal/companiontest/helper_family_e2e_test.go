//go:build companion

package companiontest

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// ============================================================================
// The helper family end to end, against a real HA and a real companion.
//
// Two defects from the 2026-07-30 live-fire run, neither reachable from a
// stock test instance:
//
//   - every helper on a UI-managed instance is storage-backed, and
//     `helper show`/`helper cat` answered 404 for all 220 of them while
//     `helper ls` listed them;
//   - `input_boolean:` was written inline in configuration.yaml, so every
//     `helper create --confirm` was a structural 400 — and every dry run
//     printed "would create" anyway, 8 domains out of 8.
//
// Both are asserted here through the CLI binary, because that is the only
// surface a user has. The parity halves are written as *equalities* between
// the dry run's verdict and `--confirm`'s: two hand-written expectations can
// drift apart one release later, an equality cannot.
// ============================================================================

// haWSCommand runs one command against HA's WebSocket API and returns its
// result. Collections (`input_boolean/create` and friends) have no REST form,
// so this is the only way to create a helper the way HA's own UI does — which
// is the entire point: the fixture must come from HA, not from us.
func haWSCommand(t *testing.T, msgType string, payload map[string]any) json.RawMessage {
	t.Helper()
	u, err := url.Parse(haURL)
	if err != nil {
		t.Fatalf("parsing HA URL: %v", err)
	}
	u.Scheme = "ws"
	u.Path = "/api/websocket"

	// Not t.Context(): this also runs from t.Cleanup, where that context is
	// already cancelled — the WebSocket delete would then fail as "operation
	// was canceled" and fail the test after its body had passed.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, _, err := websocket.DefaultDialer.DialContext(ctx, u.String(), nil) //nolint:bodyclose
	if err != nil {
		t.Fatalf("ws connect: %v", err)
	}
	defer conn.Close() //nolint:errcheck

	var msg map[string]any
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatalf("reading auth_required: %v", err)
	}
	if err := conn.WriteJSON(map[string]string{"type": "auth", "access_token": haToken}); err != nil {
		t.Fatalf("sending auth: %v", err)
	}
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatalf("reading auth_ok: %v", err)
	}
	if msg["type"] != "auth_ok" {
		t.Fatalf("expected auth_ok, got %v", msg["type"])
	}

	cmd := map[string]any{"id": 1, "type": msgType}
	maps.Copy(cmd, payload)
	if err := conn.WriteJSON(cmd); err != nil {
		t.Fatalf("sending %s: %v", msgType, err)
	}
	var resp struct {
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
		Success bool            `json:"success"`
	}
	if err := conn.ReadJSON(&resp); err != nil {
		t.Fatalf("reading %s response: %v", msgType, err)
	}
	if !resp.Success {
		t.Fatalf("%s failed: %s", msgType, resp.Error)
	}
	return resp.Result
}

// createUIHelper creates a helper the way HA's UI does and returns its
// collection id, registering the WebSocket delete as cleanup.
func createUIHelper(t *testing.T, domain string, payload map[string]any) string {
	t.Helper()
	var item struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(haWSCommand(t, domain+"/create", payload), &item); err != nil {
		t.Fatalf("decoding %s/create result: %v", domain, err)
	}
	if item.ID == "" {
		t.Fatalf("%s/create returned no id", domain)
	}
	// Only while it is still there: a test may delete it itself (D-243), and
	// HA answers a delete of an unknown id with not_found.
	t.Cleanup(func() {
		var items []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(haWSCommand(t, domain+"/list", nil), &items); err != nil {
			t.Fatalf("decoding %s/list: %v", domain, err)
		}
		if slices.ContainsFunc(items, func(it struct {
			ID string `json:"id"`
		}) bool {
			return it.ID == item.ID
		}) {
			haWSCommand(t, domain+"/delete", map[string]any{domain + "_id": item.ID})
		}
	})
	return item.ID
}

// waitForHelperShow polls `hactl helper show` until it succeeds. Home Assistant
// persists a collection change to `.storage` on a delay, so a helper created a
// moment ago is genuinely not on disk yet — the wait is for HA, not for the
// lookup.
func waitForHelperShow(t *testing.T, entityID string) string {
	t.Helper()
	var out string
	var err error
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if out, err = runHactlE2E(t, "helper", "show", entityID); err == nil {
			return out
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("helper show %s never succeeded (last err %v):\n%s", entityID, err, out)
	return ""
}

// TestE2EHelperShowReadsAUICreatedHelperCLI: a helper made the normal way must
// be readable by the command whose whole job is to read helpers.
func TestE2EHelperShowReadsAUICreatedHelperCLI(t *testing.T) {
	id := createUIHelper(t, "input_boolean", map[string]any{
		"name": "E2E UI Helper",
		"icon": "mdi:toggle-switch",
	})
	entityID := "input_boolean." + id

	out := waitForHelperShow(t, entityID)
	for _, want := range []string{"source: storage", "domain: input_boolean", "E2E UI Helper"} {
		if !strings.Contains(out, want) {
			t.Errorf("helper show does not report %q:\n%s", want, out)
		}
	}

	// `ls` and `show` must agree about the same helper: an identifier hactl
	// prints is an identifier hactl accepts (H-17).
	listing, err := runHactlE2E(t, "helper", "ls", "--pattern", id, "--tokensmax", "0")
	if err != nil {
		t.Fatalf("helper ls failed (exit %v):\n%s", err, listing)
	}
	if !strings.Contains(listing, entityID) || !strings.Contains(listing, "storage") {
		t.Errorf("helper ls does not list %s as storage-backed:\n%s", entityID, listing)
	}

	cat, err := runHactlE2E(t, "helper", "cat", entityID)
	if err != nil {
		t.Fatalf("helper cat failed (exit %v):\n%s", err, cat)
	}
	if !strings.HasPrefix(cat, "# source: storage") {
		t.Errorf("helper cat lost the read-only marker:\n%s", cat)
	}
}

// TestE2EHelperDeleteAgreesWithItselfOnAUIHelperCLI: GET resolves storage
// helpers, so "the lookup succeeded" is not by itself "the delete can happen".
// Preview and confirm must reach the same verdict — this is the direction a fix
// to the read path can silently break. Since D-243 the verdict on a UI helper
// is a delete through Home Assistant's collection, with a backup first: both
// runs succeed, and afterwards the helper is gone.
func TestE2EHelperDeleteAgreesWithItselfOnAUIHelperCLI(t *testing.T) {
	id := createUIHelper(t, "input_boolean", map[string]any{"name": "E2E Delete Storage"})
	entityID := "input_boolean." + id
	waitForHelperShow(t, entityID)

	preview, previewErr := runHactlE2E(t, "helper", "delete", entityID)
	confirm, confirmErr := runHactlE2E(t, "helper", "delete", entityID, "--confirm")

	if (previewErr == nil) != (confirmErr == nil) {
		t.Fatalf("dry run and --confirm disagree on a storage-backed helper:\ndry-run (err=%v):\n%s\n--confirm (err=%v):\n%s",
			previewErr, preview, confirmErr, confirm)
	}
	if previewErr != nil {
		t.Fatalf("a storage helper delete was refused:\ndry-run:\n%s\n--confirm:\n%s", preview, confirm)
	}
	if !strings.Contains(preview, "storage") || !strings.Contains(confirm, "backup:") {
		t.Errorf("the runs do not say they took the storage route with a backup:\ndry-run:\n%s\n--confirm:\n%s", preview, confirm)
	}
	if strings.Contains(confirm, "warning") {
		t.Errorf("Home Assistant kept something behind:\n%s", confirm)
	}
	waitForHelperGone(t, entityID)
}

// waitForHelperGone polls `hactl helper show` until it fails. The companion
// reads `.storage`, which HA writes on a delay: wait for the read to stop
// finding a deleted helper, as waitForHelperShow waits for it to start.
func waitForHelperGone(t *testing.T, entityID string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		out, err := runHactlE2E(t, "helper", "show", entityID)
		if err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the helper is still there a minute after a confirmed delete:\n%s", out)
		}
		time.Sleep(2 * time.Second)
	}
}

// helperCreateRefusal extracts the companion's refusal text from CLI output, so
// the preview's explanation can be compared with the confirmed run's rather
// than merely their exit codes.
// Bounded by a newline and by the double quote that ends the JSON string the
// confirmed run's error carries its body in — the message itself uses single
// quotes, so the two runs' reasons compare as the same text.
var helperCreateRefusal = regexp.MustCompile(`Home Assistant reads [^\n"]*`)

// readConfigFileE2E / writeConfigFileE2E own their own context so the test body
// carries none: `runHactlE2E` spawns the CLI under the test's context, and a
// context in scope there makes contextcheck ask for one it must not receive.
func readConfigFileE2E(t *testing.T, path string) string {
	t.Helper()
	resp, err := testClient.ReadConfigFileRaw(context.Background(), path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return resp.Content
}

func writeConfigFileE2E(t *testing.T, path, content string) {
	t.Helper()
	if err := putConfigFile(context.Background(), path, content); err != nil {
		t.Fatalf("writing %s: %v — if HA rejected it, this is not a layout a real instance can have", path, err)
	}
}

// TestE2EHelperCreatePreviewMatchesConfirmOnEveryLayoutCLI is the defect
// itself: on an instance whose helper domain is written inline in
// configuration.yaml, every create is a 400 and every preview used to promise
// one anyway. Asserted as an equality across both layouts.
func TestE2EHelperCreatePreviewMatchesConfirmOnEveryLayoutCLI(t *testing.T) {
	original := readConfigFileE2E(t, "configuration.yaml")
	stripped := stripDomainKeys(original, "input_boolean")
	t.Cleanup(func() { writeConfigFileE2E(t, "configuration.yaml", original) })
	writeConfigFileE2E(t, "input_boolean.yaml", "# e2e parity probe\n")

	for _, tc := range []struct {
		name       string
		config     string
		helperID   string
		mustRefuse bool
	}{
		{
			name:       "inline",
			config:     stripped + "\ninput_boolean:\n  e2e_inline_flag:\n    name: E2E Inline\n",
			helperID:   "e2e_parity_inline",
			mustRefuse: true,
		},
		{
			name:     "included",
			config:   stripped + "\ninput_boolean: !include input_boolean.yaml\n",
			helperID: "e2e_parity_included",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeConfigFileE2E(t, "configuration.yaml", tc.config)
			file := writeTempYAML(t, "parity.yaml", tc.helperID+":\n  name: E2E Parity Probe\n")

			preview, previewErr := runHactlE2E(t, "helper", "create", "input_boolean", "-f", file)
			confirm, confirmErr := runHactlE2E(t, "helper", "create", "input_boolean", "-f", file, "--confirm")
			if confirmErr == nil {
				t.Cleanup(func() { _, _ = runHactlE2E(t, "helper", "delete", tc.helperID, "--confirm") })
			}

			if (previewErr == nil) != (confirmErr == nil) {
				t.Fatalf("preview and --confirm disagree on the %s layout:\ndry-run (err=%v):\n%s\n--confirm (err=%v):\n%s",
					tc.name, previewErr, preview, confirmErr, confirm)
			}
			if tc.mustRefuse == (previewErr == nil) {
				t.Fatalf("the %s layout should refuse=%v, got dry-run err=%v:\n%s", tc.name, tc.mustRefuse, previewErr, preview)
			}
			if previewErr == nil {
				return
			}
			// Same verdict is not enough: a preview that refuses for its own
			// reason sends the operator somewhere else than the run it predicts.
			previewReason := helperCreateRefusal.FindString(preview)
			confirmReason := helperCreateRefusal.FindString(confirm)
			if previewReason == "" || previewReason != confirmReason {
				t.Errorf("preview and --confirm explain the refusal differently:\npreview: %q\nconfirm: %q",
					previewReason, confirmReason)
			}
			// And both name the way out the layout leaves (D-239).
			for run, out := range map[string]string{"preview": preview, "--confirm": confirm} {
				if !strings.Contains(out, "--source storage") {
					t.Errorf("the %s refusal does not name the storage route:\n%s", run, out)
				}
			}
		})
	}
}

// stripDomainKeys removes every top-level `<domain>:` / `<domain> <label>:`
// line, mirroring HA's own extract_domain_configs matching so the result is a
// config HA genuinely does not read the domain's file from.
func stripDomainKeys(config, domain string) string {
	key := regexp.MustCompile(`^` + regexp.QuoteMeta(domain) + `(| .+):`)
	var kept []string
	for line := range strings.SplitSeq(config, "\n") {
		if !key.MatchString(line) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// TestE2EHelperCreateDomainSetMatchesTheCompanionCLI — live-fire #63's remnant,
// pinned against the service that owns the answer.
//
// hactl refuses a domain `helper create` cannot write BEFORE asking anything,
// because the remote check it used to rely on answers a different question: the
// C-10 wiring probe knows every domain the companion has a create route for,
// which includes `script`, `automation` and `template`. That local refusal is a
// copy of the companion's ALLOWED_DOMAINS, and a copy with no oracle is
// folklore one release later — so this asks the companion itself.
//
// The companion states the set in its own 400: "Invalid helper domain: X.
// Allowed: a, b, c". Reading it back out is not elegant, and it is the only
// place the set crosses the wire — the OpenAPI schema types `domain` as a bare
// string. A message change fails this test, which is the correct outcome: the
// day the wording moves is the day the mirror needs re-deriving.
func TestE2EHelperCreateDomainSetMatchesTheCompanionCLI(t *testing.T) {
	file := writeTempYAML(t, "domainset.yaml", "e2e_domain_set_probe:\n  name: E2E Domain Set\n")

	// A domain no create route writes at all, so the refusal is the domain
	// check's and nothing downstream can produce it.
	out, err := runHactlE2E(t, "helper", "create", "e2e_not_a_domain", "-f", file)
	if err == nil {
		t.Fatalf("`helper create e2e_not_a_domain` was accepted:\n%s", out)
	}
	local := allowedDomainsFrom(out)
	if len(local) == 0 {
		t.Fatalf("hactl's refusal does not state which domains it writes:\n%s", out)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		compURL+"/v1/config/helper?domain=e2e_not_a_domain", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+companionToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("asking the companion which helper domains it writes: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("the companion answered %d to an invalid helper domain, want 400: %s", resp.StatusCode, body)
	}
	remote := allowedDomainsFrom(string(body))
	if len(remote) == 0 {
		t.Fatalf("the companion's refusal no longer lists its allowed domains, so this oracle has "+
			"stopped asking anything: %s", body)
	}

	if !slices.Equal(local, remote) {
		t.Errorf("hactl writes %v, the companion allows %v — helperCreateDomains "+
			"(internal/cmd/helper.go) has drifted from routes/helpers.py ALLOWED_DOMAINS, and the "+
			"gap is a preview that promises a create the confirmed run refuses (H-2)", local, remote)
	}
}

// allowedDomainsRE matches the "Allowed: a, b, c" tail both refusals carry.
var allowedDomainsRE = regexp.MustCompile(`(?i)Allowed: ([a-z_, ]+)`)

func allowedDomainsFrom(s string) []string {
	m := allowedDomainsRE.FindStringSubmatch(s)
	if m == nil {
		return nil
	}
	var out []string
	for d := range strings.SplitSeq(m[1], ",") {
		if d = strings.TrimSpace(strings.TrimRight(d, `."\`)); d != "" {
			out = append(out, d)
		}
	}
	slices.Sort(out)
	return out
}
