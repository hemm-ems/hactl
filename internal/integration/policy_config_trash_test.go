//go:build integration

package integration

import (
	"strings"
	"testing"
)

// configTrashPolicy allows reading everything and, explicitly, creating under
// hactl/ — which E-8's built-in deny overrides — and denies creating one
// file of appdaemon/.
const configTrashPolicy = `    default: deny
    allow:
      "*": [read]
      "file:**": [delete]
      "file:hactl/**": [create]
      "file:appdaemon/**": [create]
    deny:
      "file:appdaemon/secrets.yaml": [create]
`

// TestConfigTrashRestorePolicyDenialIncludingTheBuiltinDeny (D-281, D-282) on
// the real binary against a real Home Assistant: a restore is planned as
// create file:<p> per path it brings back, so a deny on one restored file
// refuses it, and so does `delete` alone — removing is not restoring. Under
// hactl/ the built-in deny refuses it even though the profile allows it,
// while reading there stays allowed. This tier has no companion, so `config trash restore` itself ends
// naming the companion before any plan (the companion tier drives it to the
// policy: TestE2EPolicySweepWritesDenyAllCLI).
func TestConfigTrashRestorePolicyDenialIncludingTheBuiltinDeny(t *testing.T) {
	inst := getPolicyEnforceHA(t)
	dir := pgInstanceDir(t, inst.URL(), inst.Token(), huntPolicy(configTrashPolicy))
	const builtin = `built-in: deny "file:hactl/**" [control edit create delete] (hactl's own folder)`

	for _, tc := range []struct {
		resource, verb string
		code           int
		want           string
	}{
		{"file:hactl/notes.yaml", "create", 1, builtin},
		{"file:Hactl/notes.yaml", "create", 1, builtin},
		{"file:appdaemon/apps/a.py", "create", 0, ""},
		{"file:appdaemon/secrets.yaml", "create", 1, `deny "file:appdaemon/secrets.yaml" [create]`},
		{"file:notebooks/a.yaml", "create", 1, "default: deny"},
		{"file:notebooks/a.yaml", "delete", 0, ""},
		{"file:hactl/notes.yaml", "read", 0, ""},
	} {
		out, code := huntRun(t, dir, "policy", "check", tc.resource, tc.verb)
		if code != tc.code || !strings.Contains(out, tc.want) {
			t.Errorf("policy check %s %s: exit %d, want %d naming %q\n%s", tc.resource, tc.verb, code, tc.code, tc.want, out)
		}
	}

	for _, args := range [][]string{
		{"config", "trash", "restore", "20261129T143005Z", "--confirm"},
		{"config", "trash", "ls"},
	} {
		out, code := huntRun(t, dir, args...)
		if code == 0 || !strings.Contains(out, "companion") || strings.Contains(out, "dry-run: would") {
			t.Errorf("%v without a companion: exit %d, want an error naming the companion and no plan\n%s", args, code, out)
		}
	}
}
