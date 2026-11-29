package policy_test

import (
	"testing"

	"github.com/hemm-ems/hactl/internal/policy"
)

// TestBuiltinDenyOnHactlFolderIsUnremovable — E-8, D-268: under every profile
// in effect, every verb but read on hactl's own folder is denied before any
// rule — no allow, no `default: allow` lifts it — and nothing else is touched.
// With no policy file, or under the implicit allow-all, nothing is checked.
func TestBuiltinDenyOnHactlFolderIsUnremovable(t *testing.T) {
	for name, body := range map[string]string{
		"default allow": "version: 1\nactive: agent\nprofiles:\n  agent: {}\n",
		"explicit allow": "version: 1\nactive: agent\nprofiles:\n  agent:\n    default: deny\n    allow:\n" +
			"      \"file:**\": [read, write]\n      \"file:hactl/**\": [read, write]\n      \"*\": [read, write]\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := mustLoad(t, writePolicy(t, body))
			assertHactlFolderDenied(t, p)
			assertOnlyTheRootFolderIsHeld(t, p)
			assertBuiltinDenyKindWide(t, p)
		})
	}

	for name, dir := range map[string]string{
		"no policy file":     t.TempDir(),
		"implicit allow-all": writePolicy(t, "version: 1\nprofiles:\n  agent: {}\n"),
	} {
		p := mustLoad(t, dir)
		if got := p.Decide(mustResource(t, "file:hactl/notes.yaml"), policy.Delete, nil); !got.Allowed {
			t.Errorf("%s: delete file:hactl/notes.yaml denied by %q; with no profile in effect nothing is checked (D-58)", name, got.Rule)
		}
	}
}

// assertHactlFolderDenied: every verb but read on hactl/, in any case, is
// denied by the built-in deny — by Decide and by the deny-only half alike.
func assertHactlFolderDenied(t *testing.T, p *policy.Policy) {
	t.Helper()
	for _, res := range []string{"file:hactl", "file:hactl/notes.yaml", "file:HACTL/x/y.yaml", "file:Hactl/x.yaml/block/b"} {
		r := mustResource(t, res)
		for _, v := range []policy.Verb{policy.Edit, policy.Delete, policy.Create, policy.Control} {
			if got := p.Decide(r, v, nil); got.Allowed || got.Rule != policy.RuleBuiltinHactlFolder || got.Line != 0 {
				t.Errorf("%s %s = allowed %v by %q line %d; want denied by the built-in deny", v, res, got.Allowed, got.Rule, got.Line)
			}
			if got := p.DecideDenyOnly(r, v); got.Allowed || got.Rule != policy.RuleBuiltinHactlFolder {
				t.Errorf("deny-only %s %s = allowed %v by %q; want denied by the built-in deny", v, res, got.Allowed, got.Rule)
			}
		}
		if got := p.Decide(r, policy.Read, nil); !got.Allowed {
			t.Errorf("read %s = denied by %q; the built-in deny holds no read", res, got.Rule)
		}
	}
	whatIf, err := p.As("agent")
	if err != nil {
		t.Fatal(err)
	}
	if got := whatIf.Decide(mustResource(t, "file:hactl/notes.yaml"), policy.Delete, nil); got.Allowed || !got.WhatIf {
		t.Errorf("--as agent: delete file:hactl/notes.yaml = allowed %v what-if %v; want denied, what-if", got.Allowed, got.WhatIf)
	}
}

// assertOnlyTheRootFolderIsHeld: a folder merely named like it, or one
// deeper, is not hactl's.
func assertOnlyTheRootFolderIsHeld(t *testing.T, p *policy.Policy) {
	t.Helper()
	for _, res := range []string{"file:hactlx/a.yaml", "file:packages/hactl/a.yaml", "file:packages/hactl.yaml"} {
		if got := p.Decide(mustResource(t, res), policy.Delete, nil); !got.Allowed {
			t.Errorf("delete %s = denied by %q; only the root folder hactl/ is held", res, got.Rule)
		}
	}
}

// assertBuiltinDenyKindWide: a kind-wide write on file:* includes hactl/, so
// it is denied; a kind-wide read, or another kind, is not.
func assertBuiltinDenyKindWide(t *testing.T, p *policy.Policy) {
	t.Helper()
	for _, v := range []policy.Verb{policy.Edit, policy.Delete} {
		if got := p.DecideKindWide(policy.KindFile, "", v); got.Allowed || got.Rule != policy.RuleBuiltinHactlFolder {
			t.Errorf("kind-wide %s file:* = allowed %v by %q; every file includes hactl/", v, got.Allowed, got.Rule)
		}
		if got := p.DecideKindWideDenyOnly(policy.KindFile, "", v); got.Allowed || got.Rule != policy.RuleBuiltinHactlFolder {
			t.Errorf("kind-wide deny-only %s file:* = allowed %v by %q", v, got.Allowed, got.Rule)
		}
	}
	if got := p.DecideKindWide(policy.KindFile, "", policy.Read); !got.Allowed {
		t.Errorf("kind-wide read file:* denied by %q", got.Rule)
	}
	if got := p.DecideKindWide(policy.KindEntity, "", policy.Delete); !got.Allowed {
		t.Errorf("kind-wide delete entity:* denied by %q; the built-in deny is file-only", got.Rule)
	}
}
