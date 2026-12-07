package surfaceaudit_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/surfaceaudit"
)

// TestObjectResolutionLivesInResolve — D-395 (review 2026-12-06, lane A, C2 /
// R15): the automation, script and template resolvers are methods of
// internal/resolve's Resolver, and the command layer declares no resolver of
// its own. The ref surfaces hold every command to REACH a resolver; this holds
// that there is one.
func TestObjectResolutionLivesInResolve(t *testing.T) {
	v, err := surfaceaudit.ObjectResolutionViolations(repoRoot(t))
	if err != nil {
		t.Fatalf("checking where object resolution lives: %v", err)
	}
	for _, s := range v {
		t.Error(s)
	}
}

// TestObjectResolutionGateFlagsARegrownResolver feeds the gate a tree whose
// command layer grew private resolvers back (one per name branch: auto,
// script, template, tpl), declared a method under a resolver's name, and whose
// internal/resolve lost the template resolver — and requires exactly those
// flagged, with the wrapper that calls the real resolver and a resolve…
// function of no held family left alone.
func TestObjectResolutionGateFlagsARegrownResolver(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"internal/resolve/resolver.go": `package resolve

type Resolver struct{}

func (r *Resolver) AutomationRef(ctx context.Context, verb, ref string) (Target, error) { return Target{}, nil }
func (r *Resolver) ScriptRef(ctx context.Context, verb, ref string) (Target, error)     { return Target{}, nil }
func TemplateRef(ctx context.Context, verb, ref string) (Target, error)                 { return Target{}, nil }
`,
		"internal/cmd/thing.go": `package cmd

func resolveAutomationConfigID(ctx context.Context, r *resolve.Resolver, ref string) (string, error) {
	t, err := r.AutomationRef(ctx, "show", ref)
	return t.Key, err
}

func resolveScriptRef(ctx context.Context, ref string) (string, error) {
	for _, s := range scripts {
		if s.key == ref {
			return s.key, nil
		}
	}
	return ref, nil
}

func resolveAutomationAgain(ref string) string { return ref }

func resolveTemplateUID(ref string) string { return ref }

func resolveTplRef(ref string) string { return ref }

func resolveDeviceRef(ref string) string { return ref }

type fake struct{}

func (fake) ScriptRef(ctx context.Context, verb, ref string) (int, error) { return 0, nil }

func templateSource(args []string) string { return args[0] }
`,
	}
	for rel, src := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	v, err := surfaceaudit.ObjectResolutionViolations(root)
	if err != nil {
		t.Fatalf("checking: %v", err)
	}
	// Every family branch of the name rule is exercised; resolveDeviceRef
	// names no family the gate holds and is left alone.
	want := []string{
		"internal/cmd/thing.go:ScriptRef carries the name",
		"internal/cmd/thing.go:resolveAutomationAgain resolves automation references without",
		"internal/cmd/thing.go:resolveScriptRef resolves script references without",
		"internal/cmd/thing.go:resolveTemplateUID resolves template references without",
		"internal/cmd/thing.go:resolveTplRef resolves template references without",
		"internal/resolve declares no Resolver.TemplateRef",
	}
	if len(v) != len(want) {
		t.Fatalf("want %d violations, got %d: %v", len(want), len(v), v)
	}
	for i, w := range want {
		if !strings.HasPrefix(v[i], w) {
			t.Errorf("violation %d = %q, want it to start %q", i, v[i], w)
		}
	}
}
