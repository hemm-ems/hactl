//go:build integration

package integration

import (
	"strings"
	"testing"
)

// configBlockRmPolicy allows reading everything and editing every file,
// hactl/ explicitly — which E-8's built-in deny overrides — and denies one
// block of a package and, for trash empty, deleting one batch.
const configBlockRmPolicy = `    default: deny
    allow:
      "*": [read]
      "file:**": [edit, delete]
      "file:hactl/**": [edit]
    deny:
      "file:packages/garden.yaml/block/*": [edit]
`

// TestConfigBlockRmPolicyDenialIncludingTheBuiltinDeny (D-321, D-268) on the
// real binary against a real Home Assistant: block-rm's plan is edit (and
// read) file:<file>, known from the arguments, so it is checked before the
// companion is reached — this tier has none, and a denied file is still
// refused by the policy, naming the rule, with no plan printed as written.
// Under hactl/ the built-in deny refuses it even though the profile allows
// the edit; a deny on a block in the file holds the edit of the file. An
// allowed file goes on to the companion and ends naming it. `config trash
// empty` reads the companion before it has a plan, so it ends naming the
// companion here (the companion tier drives it to the policy:
// TestE2EPolicySweepWritesDenyAllCLI).
func TestConfigBlockRmPolicyDenialIncludingTheBuiltinDeny(t *testing.T) {
	inst := getPolicyEnforceHA(t)
	dir := pgInstanceDir(t, inst.URL(), inst.Token(), huntPolicy(configBlockRmPolicy))
	const builtin = `built-in: deny "file:hactl/**" [control edit create delete] (hactl's own folder)`

	for _, tc := range []struct {
		file, want string
	}{
		{"hactl/notes.yaml", builtin},
		{"HACTL/notes.yaml", builtin},
		{"packages/garden.yaml", `deny "file:packages/garden.yaml/block/*" [edit]`},
	} {
		for _, confirm := range []bool{false, true} {
			args := []string{"config", "block-rm", tc.file, "shell_command.old"}
			if confirm {
				args = append(args, "--confirm")
			}
			out, code := huntRun(t, dir, args...)
			if code != 1 || !strings.Contains(out, "policy_denied: ") || !strings.Contains(out, "edit file:"+tc.file) ||
				!strings.Contains(out, tc.want) || strings.Contains(out, "companion") {
				t.Errorf("%v: exit %d, want 1 refused by %q before the companion is asked\n%s", args, code, tc.want, out)
			}
		}
	}

	out, code := huntRun(t, dir, "config", "block-rm", "packages/other.yaml", "shell_command.old", "--confirm")
	if code == 0 || !strings.Contains(out, "companion") || strings.Contains(out, "policy_denied") {
		t.Errorf("an allowed block-rm without a companion: exit %d, want an error naming the companion, no denial\n%s", code, out)
	}
	for _, args := range [][]string{
		{"config", "trash", "empty", "--older", "30d"},
		{"config", "trash", "empty", "--older", "0", "--confirm"},
	} {
		out, code := huntRun(t, dir, args...)
		if code == 0 || !strings.Contains(out, "companion") || strings.Contains(out, "dry-run: would") {
			t.Errorf("%v without a companion: exit %d, want an error naming the companion and no plan\n%s", args, code, out)
		}
	}
}
