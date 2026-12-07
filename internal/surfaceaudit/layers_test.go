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

// TestTransportLinksNoPolicyModel — D-390: haapi and companion link neither
// the request classifier (internal/policy/reqmap), the policy-file model
// (internal/policy) nor its pattern matcher (internal/glob), by any chain of
// imports. Before the request value moved into internal/policy/request, the
// transport linked all three through reqgate (review 2026-12-06, lane A, A1).
func TestTransportLinksNoPolicyModel(t *testing.T) {
	v, err := surfaceaudit.LinkBanViolations(repoRoot(t), surfaceaudit.LinkBans)
	if err != nil {
		t.Fatalf("checking the link bans: %v", err)
	}
	for _, s := range v {
		t.Error(s)
	}
}

// TestRequestSeamIsALeaf — #289 review (P3): internal/policy/request, the
// value the transports build and the policy model decides (D-390), imports
// nothing from the module. The rank table alone would let it import a
// primitive, and every transport would then link it.
func TestRequestSeamIsALeaf(t *testing.T) {
	v, err := surfaceaudit.LeafViolations(repoRoot(t), surfaceaudit.ModuleLeaves)
	if err != nil {
		t.Fatalf("checking the module leaves: %v", err)
	}
	for _, s := range v {
		t.Error(s)
	}
}

// TestLeafGateGoesRed — a leaf importing a module package is reported,
// whatever rank the import has and under any build constraint; its test files
// may import anything; a leaf naming no package is stale; the baseline, where
// the leaf imports only the standard library, is green.
func TestLeafGateGoesRed(t *testing.T) {
	base := map[string]string{
		"internal/policy/request/request.go":      "package request\n\nimport _ \"net/url\"\n",
		"internal/policy/request/request_test.go": "package request\n\nimport _ \"example.com/fx/internal/glob\"\n",
		"internal/glob/glob.go":                   "package glob\n",
		"internal/config/config.go":               "package config\n",
	}
	leaves := []surfaceaudit.ModuleLeaf{{Package: "internal/policy/request", Why: "fixture"}}
	check := func(extra map[string]string, leaves []surfaceaudit.ModuleLeaf) []string {
		t.Helper()
		files := maps.Clone(base)
		maps.Copy(files, extra)
		v, err := surfaceaudit.LeafViolations(writeModule(t, files), leaves)
		if err != nil {
			t.Fatalf("checking the fixture: %v", err)
		}
		return v
	}
	if v := check(nil, leaves); len(v) != 0 {
		t.Fatalf("the baseline fixture is red: %q", v)
	}
	for _, tc := range []struct {
		name  string
		extra map[string]string
		want  string
	}{
		{"the leaf imports a primitive", map[string]string{
			"internal/policy/request/match.go": "package request\n\nimport _ \"example.com/fx/internal/glob\"\n",
		}, "internal/policy/request imports internal/glob (internal/policy/request/match.go)"},
		{"a file for another OS imports config", map[string]string{
			"internal/policy/request/env_plan9.go": "package request\n\nimport _ \"example.com/fx/internal/config\"\n",
		}, "internal/policy/request imports internal/config (internal/policy/request/env_plan9.go)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := check(tc.extra, leaves)
			if len(v) != 1 || !strings.HasPrefix(v[0], tc.want) {
				t.Errorf("want exactly %q, got %q", tc.want, v)
			}
		})
	}
	stale := []surfaceaudit.ModuleLeaf{{Package: "internal/gone", Why: "fixture"}}
	if v := check(nil, stale); len(v) != 1 || !strings.Contains(v[0], "internal/gone") {
		t.Errorf("a leaf naming no package was not reported: %q", v)
	}
}

// TestLinkBanGateGoesRed — a banned package is reported whether the
// transport imports it directly or links it through a chain, with the chain;
// a ban naming no package is stale; the baseline, where the transport imports
// only the request seam, is green.
func TestLinkBanGateGoesRed(t *testing.T) {
	base := map[string]string{
		"internal/policy/request/request.go": "package request\n",
		"internal/policy/reqgate/reqgate.go": "package reqgate\n\nimport _ \"example.com/fx/internal/policy/request\"\n",
		"internal/haapi/haapi.go":            "package haapi\n\nimport _ \"example.com/fx/internal/policy/reqgate\"\n",
		"internal/glob/glob.go":              "package glob\n",
		"internal/policy/policy.go":          "package policy\n\nimport _ \"example.com/fx/internal/glob\"\n",
		"internal/policy/reqmap/reqmap.go":   "package reqmap\n\nimport _ \"example.com/fx/internal/policy\"\n",
		// a test of the transport may link anything
		"internal/haapi/haapi_test.go": "package haapi\n\nimport _ \"example.com/fx/internal/policy/reqmap\"\n",
	}
	bans := []surfaceaudit.LinkBan{{
		From:   []string{"internal/haapi"},
		Banned: []string{"internal/policy", "internal/policy/reqmap", "internal/glob"},
		Why:    "fixture",
	}}
	check := func(extra map[string]string, bans []surfaceaudit.LinkBan) []string {
		t.Helper()
		files := maps.Clone(base)
		maps.Copy(files, extra)
		v, err := surfaceaudit.LinkBanViolations(writeModule(t, files), bans)
		if err != nil {
			t.Fatalf("checking the fixture: %v", err)
		}
		return v
	}
	if v := check(nil, bans); len(v) != 0 {
		t.Fatalf("the baseline fixture is red: %q", v)
	}
	for _, tc := range []struct {
		name  string
		extra map[string]string
		want  []string
	}{
		{"transport imports a primitive the ban names", map[string]string{
			"internal/haapi/match.go": "package haapi\n\nimport _ \"example.com/fx/internal/glob\"\n",
		}, []string{"internal/haapi links internal/glob (internal/haapi → internal/glob)"}},
		{"the seam imports the classifier (the b23448d graph)", map[string]string{
			"internal/policy/reqgate/reqgate.go": "package reqgate\n\nimport _ \"example.com/fx/internal/policy/reqmap\"\n",
		}, []string{
			"internal/haapi links internal/glob (internal/haapi → internal/policy/reqgate → internal/policy/reqmap → internal/policy → internal/glob)",
			"internal/haapi links internal/policy (internal/haapi → internal/policy/reqgate → internal/policy/reqmap → internal/policy)",
			"internal/haapi links internal/policy/reqmap (internal/haapi → internal/policy/reqgate → internal/policy/reqmap)",
		}},
		{"a file for another OS links the policy model", map[string]string{
			"internal/haapi/gate_plan9.go": "package haapi\n\nimport _ \"example.com/fx/internal/policy\"\n",
		}, []string{
			"internal/haapi links internal/glob (internal/haapi → internal/policy → internal/glob)",
			"internal/haapi links internal/policy (internal/haapi → internal/policy)",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := check(tc.extra, bans)
			if len(v) != len(tc.want) {
				t.Fatalf("want %d violations, got %q", len(tc.want), v)
			}
			for i, w := range tc.want {
				if !strings.HasPrefix(v[i], w) {
					t.Errorf("violation %d: want prefix %q, got %q", i, w, v[i])
				}
			}
		})
	}
	stale := []surfaceaudit.LinkBan{{From: []string{"internal/haapi", "internal/gone"}, Banned: bans[0].Banned}}
	if v := check(nil, stale); len(v) != 1 || !strings.Contains(v[0], "internal/gone") {
		t.Errorf("a ban naming no package was not reported: %q", v)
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
