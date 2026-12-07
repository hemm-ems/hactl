package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// healthRig is a Home Assistant whose /api/config says what the case needs,
// and optionally a companion. companion nil means none is configured (and the
// stub has no Supervisor, so discovery finds none); unreachable means one is
// configured whose address answers nothing.
type healthRig struct {
	safeMode, recoveryMode bool
	companion              http.HandlerFunc
	companionUnreachable   bool
}

func (r healthRig) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cfg := fmt.Sprintf(`{"version":"2026.12.0","state":"RUNNING","location_name":"Home","time_zone":"UTC","components":["recorder"],"safe_mode":%t,"recovery_mode":%t}`,
		r.safeMode, r.recoveryMode)
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/config":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, cfg)
		case "/api/error_log":
			_, _ = fmt.Fprint(w, "")
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(ha.Close)

	env := fmt.Sprintf("HA_URL=%s\nHA_TOKEN=tok\n", ha.URL)
	switch {
	case r.companionUnreachable:
		dead := httptest.NewServer(http.NotFoundHandler())
		addr := dead.URL
		dead.Close() // a configured companion whose address answers nothing
		env += "COMPANION_URL=" + addr + "\n"
	case r.companion != nil:
		cs := httptest.NewServer(r.companion)
		t.Cleanup(cs.Close)
		env += "COMPANION_URL=" + cs.URL + "\n"
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	return runArgs(t, append([]string{"hactl", "--dir", dir, "health"}, args...))
}

// companionAnswering is a companion whose health is ok and whose config check
// says valid (or the errors given).
func companionAnswering(checkErrors string, checkStatus int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_, _ = fmt.Fprintf(w, `{"status":"ok","version":"%s"}`, "2026.12.0")
		case "/v1/ha/check-config":
			if checkStatus != 0 {
				http.Error(w, `{"error":"check failed"}`, checkStatus)
				return
			}
			if checkErrors == "" {
				_, _ = fmt.Fprint(w, `{"status":"valid","valid":true,"errors":""}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"status":"invalid","valid":false,"errors":%q}`, checkErrors)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}
}

// TestHealthExitsNonZeroOnEachProblem is D-384: `health` used to print
// `WARNING: SAFE MODE ACTIVE` or `config_check=INVALID: …` and exit 0, so
// `hactl health && deploy` deployed. Each finding that stays broken until
// someone acts is now the exit code, after the report is rendered whole
// (D-33) — in both renderings, and with `problems` naming it under --json.
func TestHealthExitsNonZeroOnEachProblem(t *testing.T) {
	cases := []struct {
		name     string
		rig      healthRig
		args     []string
		problem  string
		textLine string
	}{
		{"safe mode", healthRig{safeMode: true}, nil, problemSafeMode, "WARNING: SAFE MODE ACTIVE"},
		{"recovery mode", healthRig{recoveryMode: true}, nil, problemRecoveryMode, "WARNING: RECOVERY MODE ACTIVE"},
		{"config invalid", healthRig{companion: companionAnswering("bad automation yaml", 0)},
			[]string{"--check-config"}, problemConfigInvalid, "config_check=INVALID: bad automation yaml"},
		{"config check could not run", healthRig{companion: companionAnswering("", http.StatusInternalServerError)},
			[]string{"--check-config"}, problemConfigUnchecked, "config_check=failed:"},
		{"config check asked, no companion", healthRig{},
			[]string{"--check-config"}, problemConfigUnchecked, "config_check=failed: companion not found"},
		{"companion unreachable", healthRig{companionUnreachable: true}, nil, problemCompanionUnreachable, "companion=unreachable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tc.rig.run(t, tc.args...)
			assertHealthVerdict(t, err, tc.problem)
			if !strings.Contains(out, tc.textLine) {
				t.Errorf("the report is not rendered before the verdict: want %q in\n%s", tc.textLine, out)
			}

			out, err = tc.rig.run(t, append(tc.args, "--json")...)
			assertHealthVerdict(t, err, tc.problem)
			var doc struct {
				Problems []string `json:"problems"`
				State    string   `json:"state"`
			}
			if jerr := json.Unmarshal([]byte(out), &doc); jerr != nil {
				t.Fatalf("--json with a problem is not ONE JSON document (the verdict must not append a second): %v\n%s", jerr, out)
			}
			if !slices.Contains(doc.Problems, tc.problem) || doc.State != "RUNNING" {
				t.Errorf("--json problems = %v (state %q), want %q among them and the report whole", doc.Problems, doc.State, tc.problem)
			}
		})
	}
}

func assertHealthVerdict(t *testing.T, err error, problem string) {
	t.Helper()
	var v *healthVerdictError
	if !errors.As(err, &v) {
		t.Fatalf("health with %s: err = %v, want the verdict (exit 1)", problem, err)
	}
	if v.ExitCode() != 1 || !slices.Contains(v.problems, problem) {
		t.Errorf("verdict = %v (exit %d), want %s at exit 1", v.problems, v.ExitCode(), problem)
	}
}

// TestHealthExitsZeroWhenNothingIsWrong is the control: an instance in normal
// mode with a companion that answers and a config that checks valid exits 0
// and names no problem — so the cases above fail for their finding and not
// for the rig.
func TestHealthExitsZeroWhenNothingIsWrong(t *testing.T) {
	rig := healthRig{companion: companionAnswering("", 0)}
	for _, args := range [][]string{{"--check-config"}, {"--check-config", "--json"}} {
		out, err := rig.run(t, args...)
		if err != nil {
			t.Fatalf("health %v on a sound instance: %v\n%s", args, err, out)
		}
		if strings.Contains(out, `"problems"`) {
			t.Errorf("health %v names problems on a sound instance:\n%s", args, out)
		}
	}
}

// TestHealthIgnoresACompanionThatIsNotThere: the companion is optional, and
// whether it is there is `companion status`'s verdict, not `health`'s (D-36:
// the exit code follows the command's subject). Not found is reported, and
// exits 0 — unless --check-config asked a question only it can answer.
func TestHealthIgnoresACompanionThatIsNotThere(t *testing.T) {
	out, err := healthRig{}.run(t)
	if err != nil {
		t.Fatalf("health with no companion: %v\n%s", err, out)
	}
	if !strings.Contains(out, "companion=not found") {
		t.Errorf("the report does not say the companion was not found:\n%s", out)
	}
}

// TestHealthRetriesACompanionBeforeCallingItUnreachable — D-384 (revised after
// the #285 review): "a companion that does not answer" is the verdict only
// after the shared retry policy (internal/httpretry, through the companion
// client) has given up. A companion that answers 502 once — the add-on's
// ingress during a restart — and then ok is healthy; one that keeps answering
// 502 is not.
func TestHealthRetriesACompanionBeforeCallingItUnreachable(t *testing.T) {
	flaky := func(failures int) http.HandlerFunc {
		ok := companionAnswering("", 0)
		var seen int
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/health" && seen < failures {
				seen++
				http.Error(w, "bad gateway", http.StatusBadGateway)
				return
			}
			ok(w, r)
		}
	}
	if out, err := (healthRig{companion: flaky(1)}).run(t); err != nil {
		t.Errorf("a companion that answered 502 once, then ok: %v\n%s", err, out)
	}
	out, err := (healthRig{companion: flaky(100)}).run(t)
	var v *healthVerdictError
	if !errors.As(err, &v) || !slices.Contains(v.problems, problemCompanionUnreachable) {
		t.Errorf("a companion that keeps answering 502: %v, want the companion_unreachable verdict\n%s", err, out)
	}
}
