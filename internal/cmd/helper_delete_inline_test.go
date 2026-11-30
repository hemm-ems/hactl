package cmd

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

// --- #230: a YAML helper wherever it is written, by either address (D-343) ---

// inlineHelperRig is a companion that answers like v2026.11.7's helper routes
// for one YAML helper kept inline in configuration.yaml: GET resolves its key,
// <domain>.<key> and its renamed registry entity_id, with path and entity_id;
// DELETE answers a preview or a delete, or refuses both alike. An empty path
// makes it an older companion, which neither says path nor knows preview.
type inlineHelperRig struct {
	ts      *cmdTestServer
	path    string
	refuse  string
	mu      sync.Mutex
	deletes []string
}

func newInlineHelperRig(t *testing.T, path, refuse string) *inlineHelperRig {
	t.Helper()
	r := &inlineHelperRig{path: path, refuse: refuse}
	route := func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		switch req.Method {
		case http.MethodGet:
			switch q.Get("id") {
			case "porch_timer", "timer.porch_timer", "timer.veranda":
				body := map[string]any{"id": "porch_timer", "domain": "timer", "source": "yaml",
					"content": "porch_timer:\n  duration: '00:05:00'\n"}
				if r.path != "" {
					body["path"] = r.path
					body["entity_id"] = "timer.veranda"
				}
				typedJSON(w, http.StatusOK, body)
			default:
				typedJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "Helper not found: " + q.Get("id")}})
			}
		case http.MethodDelete:
			r.mu.Lock()
			r.deletes = append(r.deletes, req.URL.RawQuery)
			r.mu.Unlock()
			if r.refuse != "" {
				typedJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": 409, "message": r.refuse}})
				return
			}
			status := "deleted"
			if q.Get("preview") == "true" {
				status = "preview"
			}
			typedJSON(w, http.StatusOK, map[string]any{"status": status, "id": "porch_timer", "domain": "timer",
				"path": r.path, "lines": []int{7, 8}, "comments": 1, "validated": status == "deleted",
				"backup": "configuration.yaml.20261130T120000Z.bak", "reloaded": status == "deleted"})
		}
	}
	r.ts = startCmdServer(t, map[string]any{
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "timer.veranda", "platform": "timer", "unique_id": "porch_timer"},
		},
		"config/entity_registry/remove": map[string]any{},
		"timer/list":                    []any{},
	}, map[string]http.HandlerFunc{"/v1/config/helper": route})
	pointAtCompanion(t, r.ts)
	return r
}

func (r *inlineHelperRig) sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.deletes
	r.deletes = nil
	return out
}

// TestHelperDeleteTakesAYAMLHelperByEitherAddress — an entity_id used to go
// straight to the storage route, which refused a YAML helper ("A YAML helper
// is deleted by its id"), while `helper show` took the same entity_id. Every
// form the companion resolves now deletes the key it resolved to: the DELETE
// names the key and domain, never the typed address.
func TestHelperDeleteTakesAYAMLHelperByEitherAddress(t *testing.T) {
	r := newInlineHelperRig(t, "configuration.yaml", "")
	for _, ref := range []string{"porch_timer", "timer.porch_timer", "timer.veranda"} {
		out, err := runPolicyCLI(t, r.ts.dir, "helper", "delete", ref, "--confirm")
		if err != nil {
			t.Errorf("%s: %v\n%s", ref, err, out)
			continue
		}
		if got := r.sent(); !slices.Equal(got, []string{"domain=timer&id=porch_timer"}) {
			t.Errorf("%s: deletes sent %q, want exactly one naming the key and its domain", ref, got)
		}
		for _, want := range []string{"configuration.yaml", "7–8", "backup"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: the result does not name %q:\n%s", ref, want, out)
			}
		}
	}
	if n := r.ts.commandCount("timer/delete"); n != 0 {
		t.Errorf("a YAML helper was sent to the storage route %d times", n)
	}
}

// TestHelperDeleteDryRunMakesTheDeletesChecks — the dry run used to say
// "would delete helper" for an inline helper whose --confirm the companion
// then refused with 409. It now asks the companion's preview, which makes
// every check the delete makes, so a refusal is the preview's too, with the
// same message; an allowed preview names the file and the lines.
func TestHelperDeleteDryRunMakesTheDeletesChecks(t *testing.T) {
	const refusal = "Helper 'porch_timer' cannot be deleted: the cut cannot be proven. Nothing was written."
	r := newInlineHelperRig(t, "configuration.yaml", refusal)
	for _, confirm := range []bool{false, true} {
		args := []string{"helper", "delete", "timer.veranda"}
		if confirm {
			args = append(args, "--confirm")
		}
		out, err := runPolicyCLI(t, r.ts.dir, args...)
		if err == nil || !strings.Contains(err.Error(), refusal) {
			t.Errorf("confirm=%v: %v, want the companion's refusal\n%s", confirm, err, out)
		}
		if strings.Contains(out, "use --confirm") {
			t.Errorf("confirm=%v: a refused delete offered --confirm:\n%s", confirm, out)
		}
	}
	if got := r.sent(); !slices.Equal(got, []string{"domain=timer&id=porch_timer&preview=true", "domain=timer&id=porch_timer"}) {
		t.Errorf("requests sent %q, want the preview, then the delete", got)
	}

	r = newInlineHelperRig(t, "configuration.yaml", "")
	out, err := runPolicyCLI(t, r.ts.dir, "helper", "delete", "porch_timer")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"dry-run", "configuration.yaml", "7–8"} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview does not name %q:\n%s", want, out)
		}
	}
	if got := r.sent(); !slices.Equal(got, []string{"domain=timer&id=porch_timer&preview=true"}) {
		t.Errorf("the dry run sent %q, want exactly the preview", got)
	}
}

// TestHelperDeleteDryRunNeverAsksAnOldCompanionToPreview — a companion whose
// GET has no path predates the preview and would take ?preview=true for a
// delete. The dry run sends it no DELETE at all, and says it checked nothing
// there.
func TestHelperDeleteDryRunNeverAsksAnOldCompanionToPreview(t *testing.T) {
	r := newInlineHelperRig(t, "", "")
	out, err := runPolicyCLI(t, r.ts.dir, "helper", "delete", "porch_timer")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := r.sent(); len(got) != 0 {
		t.Errorf("the dry run sent %q to a companion that cannot preview", got)
	}
	if !strings.Contains(out, "predates the delete preview") {
		t.Errorf("the preview does not say it could not check the delete:\n%s", out)
	}
}
