//go:build integration

package integration

import (
	"strings"
	"testing"
)

// configRmPolicy allows writing every file and, explicitly, deleting under
// hactl/ — which E-8's built-in deny overrides — and denies deleting under
// appdaemon/secrets.
const configRmPolicy = `    default: deny
    allow:
      "*": [read]
      "file:**": [write]
      "file:hactl/**": [delete]
    deny:
      "file:appdaemon/secrets/**": [delete]
`

// TestConfigRmPolicyDenialIncludingTheBuiltinDeny (D-267, D-268) on the real
// binary against a real Home Assistant: the verbs `config rm` is planned with
// are decided as the manual says — delete file:<p> per path, refused by a deny
// on one file of a directory, and refused under hactl/ by the built-in deny
// even though the profile allows it, while reading hactl/ stays allowed. This
// tier has no companion, so `config rm` itself ends naming the companion
// before any plan (the companion tier drives it to the policy:
// TestE2EPolicySweepWritesDenyAllCLI, TestE2EConfigRmRefusalsChangeNothing).
func TestConfigRmPolicyDenialIncludingTheBuiltinDeny(t *testing.T) {
	inst := getPolicyEnforceHA(t)
	dir := pgInstanceDir(t, inst.URL(), inst.Token(), huntPolicy(configRmPolicy))
	const builtin = `built-in: deny "file:hactl/**" [control edit create delete] (hactl's own folder)`

	for _, tc := range []struct {
		resource, verb string
		code           int
		want           string
	}{
		{"file:hactl/notes.yaml", "delete", 1, builtin},
		{"file:HACTL/notes.yaml", "delete", 1, builtin},
		{"file:hactl/notes.yaml", "edit", 1, builtin},
		{"file:hactl/notes.yaml", "write", 1, builtin},
		{"file:hactl/notes.yaml", "read", 0, ""},
		{"file:hactlx/notes.yaml", "delete", 0, ""},
		{"file:appdaemon/secrets/key.txt", "delete", 1, `deny "file:appdaemon/secrets/**" [delete]`},
		{"file:appdaemon/apps/a.py", "delete", 0, ""},
		{"file:notebooks", "delete", 0, ""},
	} {
		out, code := huntRun(t, dir, "policy", "check", tc.resource, tc.verb)
		if code != tc.code || !strings.Contains(out, tc.want) {
			t.Errorf("policy check %s %s: exit %d, want %d naming %q\n%s", tc.resource, tc.verb, code, tc.code, tc.want, out)
		}
	}

	out, code := huntRun(t, dir, "config", "rm", "hactl/notes.yaml", "--confirm")
	if code == 0 || !strings.Contains(out, "companion") || strings.Contains(out, "dry-run: would") {
		t.Errorf("config rm without a companion: exit %d, want an error naming the companion and no plan\n%s", code, out)
	}
}
