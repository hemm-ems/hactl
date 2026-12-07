package surfaceaudit_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/surfaceaudit"
)

// TestImportLayersHold — D-373: every package of the module is in one layer
// of the declared table, a product package imports nothing above its own
// layer, and nothing in the product imports a test-support package. Before
// this, depguard was off and no test looked at the import graph: the layering
// held by discipline (review 2026-12-06, lane A, R2/R3).
func TestImportLayersHold(t *testing.T) {
	v, err := surfaceaudit.ImportLayerViolations(repoRoot(t), surfaceaudit.ImportLayers)
	if err != nil {
		t.Fatalf("checking the import layers: %v", err)
	}
	for _, s := range v {
		t.Error(s)
	}
}

// layerFixture is a module laid out like the product: a transport, a domain
// package, the command layer, its entry point, and a test-support package.
func layerFixture(extra map[string]string) map[string]string {
	files := map[string]string{
		"internal/haapi/haapi.go":       "package haapi\n\nfunc Get() {}\n",
		"internal/analyze/analyze.go":   "package analyze\n\nimport _ \"example.com/fx/internal/haapi\"\n",
		"internal/cmd/cmd.go":           "package cmd\n\nimport _ \"example.com/fx/internal/analyze\"\n",
		"internal/cmd/cmd_test.go":      "package cmd\n\nimport _ \"example.com/fx/internal/realdata\"\n",
		"cmd/hactl/main.go":             "package main\n\nimport _ \"example.com/fx/internal/cmd\"\n\nfunc main() {}\n",
		"internal/realdata/realdata.go": "package realdata\n\nimport _ \"example.com/fx/internal/cmd\"\n",
	}
	maps.Copy(files, extra)
	return files
}

var fixtureLayers = []surfaceaudit.Layer{
	{Name: "transport", Rank: 2, Packages: []string{"internal/haapi"}},
	{Name: "domain", Rank: 3, Packages: []string{"internal/analyze"}},
	{Name: "command", Rank: 4, Packages: []string{"internal/cmd"}},
	{Name: "entry", Rank: 5, Packages: []string{"cmd/hactl"}},
	{Name: "test support", Rank: surfaceaudit.TestSupport, Packages: []string{"internal/realdata"}},
}

// TestImportLayerGateGoesRed — each forbidden shape, injected into a module
// that passes, is reported, and only it: a transport importing a domain
// package, product code importing a test-support package (a test file of the
// product may) — under any build constraint, a tag no tier builds and an OS
// the gate does not run on included (#283 review, P2-1) — a domain package
// importing the command layer, a package nobody placed, and a table naming a
// package that is gone.
func TestImportLayerGateGoesRed(t *testing.T) {
	check := func(files map[string]string, layers []surfaceaudit.Layer) []string {
		t.Helper()
		v, err := surfaceaudit.ImportLayerViolations(writeModule(t, files), layers)
		if err != nil {
			t.Fatalf("checking the fixture: %v", err)
		}
		return v
	}
	if v := check(layerFixture(nil), fixtureLayers); len(v) != 0 {
		t.Fatalf("the baseline fixture is red: %q", v)
	}
	for _, tc := range []struct {
		name  string
		extra map[string]string
		want  string
	}{
		{"transport imports domain", map[string]string{
			"internal/haapi/up.go": "package haapi\n\nimport _ \"example.com/fx/internal/analyze\"\n",
			// analyze would then cycle through haapi: give it nothing to import.
			"internal/analyze/analyze.go": "package analyze\n",
		}, "internal/haapi (transport, rank 2) imports internal/analyze (domain, rank 3), a layer above it"},
		{"product imports test support", map[string]string{
			"internal/realdata/realdata.go": "package realdata\n",
			"internal/cmd/rig.go":           "package cmd\n\nimport _ \"example.com/fx/internal/realdata\"\n",
		}, "internal/cmd (command) imports internal/realdata, a test-support package"},
		{"a tagged product file imports test support", map[string]string{
			"internal/realdata/realdata.go": "package realdata\n",
			"internal/cmd/rig.go":           "//go:build livefire\n\npackage cmd\n\nimport _ \"example.com/fx/internal/realdata\"\n",
		}, "internal/cmd (command) imports internal/realdata, a test-support package"},
		{"a file under a tag no tier builds imports test support", map[string]string{
			"internal/realdata/realdata.go": "package realdata\n",
			"internal/cmd/zz_wg.go":         "//go:build wg\n\npackage cmd\n\nimport _ \"example.com/fx/internal/realdata\"\n",
		}, "internal/cmd (command) imports internal/realdata, a test-support package"},
		{"a file for another OS imports test support", map[string]string{
			"internal/realdata/realdata.go": "package realdata\n",
			"internal/cmd/rig_plan9.go":     "package cmd\n\nimport _ \"example.com/fx/internal/realdata\"\n",
		}, "internal/cmd (command) imports internal/realdata, a test-support package"},
		{"a linux-only transport file imports domain", map[string]string{
			"internal/haapi/up.go":        "//go:build linux\n\npackage haapi\n\nimport _ \"example.com/fx/internal/analyze\"\n",
			"internal/analyze/analyze.go": "package analyze\n",
		}, "internal/haapi (transport, rank 2) imports internal/analyze (domain, rank 3), a layer above it"},
		{"domain imports cmd", map[string]string{
			"internal/dash/dash.go": "package dash\n\nimport _ \"example.com/fx/internal/cmd\"\n",
		}, "internal/dash (domain, rank 3) imports internal/cmd (command, rank 4), a layer above it"},
		{"unclassified package", map[string]string{
			"internal/newpkg/newpkg.go": "package newpkg\n",
		}, "unclassified: internal/newpkg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layers := slices.Clone(fixtureLayers)
			if _, ok := tc.extra["internal/dash/dash.go"]; ok {
				layers[1].Packages = []string{"internal/analyze", "internal/dash"}
			}
			v := check(layerFixture(tc.extra), layers)
			if len(v) != 1 || !strings.HasPrefix(v[0], tc.want) {
				t.Errorf("want exactly %q, got %q", tc.want, v)
			}
		})
	}
	stale := slices.Clone(fixtureLayers)
	stale[0].Packages = []string{"internal/haapi", "internal/gone"}
	if v := check(layerFixture(nil), stale); len(v) != 1 || !strings.Contains(v[0], "internal/gone") {
		t.Errorf("a table entry naming no package was not reported: %q", v)
	}
}
