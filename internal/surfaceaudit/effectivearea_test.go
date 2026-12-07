package surfaceaudit_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/hemm-ems/hactl/internal/surfaceaudit"
)

// effectiveAreaModule is a module holding the one implementation H-8 allows
// (internal/registry), an area delete that clears each row's own field, and
// whatever extra files a case adds.
func effectiveAreaModule(manifest string, extra map[string]string) map[string]string {
	files := map[string]string{
		"internal/haapi/registry.go": `package haapi

type EntityRegistryEntry struct{ EntityID, DeviceID, AreaID string }
type DeviceRegistryEntry struct{ ID, AreaID string }
type AreaEntry struct{ AreaID, Name string }
`,
		"internal/registry/registry.go": `package registry

import "example.com/fx/internal/haapi"

type Index struct {
	entities map[string]haapi.EntityRegistryEntry
	devices  map[string]haapi.DeviceRegistryEntry
}

func (ix *Index) EffectiveAreaID(id string) string {
	e := ix.entities[id]
	if e.AreaID == "" && e.DeviceID != "" {
		return ix.devices[e.DeviceID].AreaID
	}
	return e.AreaID
}
`,
		"internal/reqmap/areadelete.go": `package reqmap

import "example.com/fx/internal/haapi"

// Touches both kinds of area, computes no effective area: an area delete.
func Cleared(es []haapi.EntityRegistryEntry, ds []haapi.DeviceRegistryEntry, id string) (n int) {
	for _, e := range es {
		if e.AreaID == id {
			n++
		}
	}
	for _, d := range ds {
		if d.AreaID == id {
			n++
		}
	}
	return n
}

// Reads only the entity's own area and an area row: no site.
func Own(e haapi.EntityRegistryEntry, a haapi.AreaEntry) bool { return e.AreaID == a.AreaID }
`,
		"dev/surfaces/effectivearea.manifest": manifest,
	}
	maps.Copy(files, extra)
	return files
}

const effectiveAreaBaseline = `#ceiling 0
internal/registry/registry.go:(*Index).EffectiveAreaID = proven: TestEffectiveAreaEdgeCases
internal/reqmap/areadelete.go:Cleared = exempt: an area delete counting the rows whose OWN area is the area, nothing inherited
`

func effectiveAreaFixture(t *testing.T, files map[string]string) ([]string, surfaceaudit.Result) {
	t.Helper()
	root := writeModule(t, files)
	s, err := surfaceaudit.EffectiveAreaSurface(root)
	if err != nil {
		t.Fatalf("deriving the effectivearea surface: %v", err)
	}
	keys := make([]string, 0, len(s.Sites))
	for _, site := range s.Sites {
		keys = append(keys, site.Key)
	}
	m, err := surfaceaudit.LoadManifest(root, s.Name)
	if err != nil {
		t.Fatalf("loading the fixture manifest: %v", err)
	}
	return keys, surfaceaudit.Check(s, m, func(string) bool { return true })
}

// TestEffectiveAreaSurfaceDerivesTheFixtureExactly — the "before" of the red
// cases: the index and the area delete are the sites, the own-area read is
// none, and the baseline is green.
func TestEffectiveAreaSurfaceDerivesTheFixtureExactly(t *testing.T) {
	keys, res := effectiveAreaFixture(t, effectiveAreaModule(effectiveAreaBaseline, nil))
	want := []string{"internal/registry/registry.go:(*Index).EffectiveAreaID", "internal/reqmap/areadelete.go:Cleared"}
	if !slices.Equal(keys, want) {
		t.Errorf("sites %q, want %q", keys, want)
	}
	if res.Failed() {
		t.Errorf("the baseline fixture is red:%s", res.Report())
	}
}

// TestEffectiveAreaSurfaceGoesRedOnASecondCopy — the shape of every copy the
// review found: a command reads an entity's area and falls back to its
// device's, over its own redeclared row types (policy's RegistryEntity and
// RegistryDevice, before D-392). The site is unclassified, and a `proven:`
// row for it is misbound: outside internal/registry the rule has one answer,
// call the index.
func TestEffectiveAreaSurfaceGoesRedOnASecondCopy(t *testing.T) {
	second := map[string]string{"internal/cmd/area.go": `package cmd

type row struct{ EntityID, DeviceID, AreaID string }
type dev struct{ ID, AreaID string }

func areaOf(e row, devices map[string]dev) string {
	if e.AreaID != "" {
		return e.AreaID
	}
	return devices[e.DeviceID].AreaID
}
`}
	const key = "internal/cmd/area.go:areaOf"
	keys, res := effectiveAreaFixture(t, effectiveAreaModule(effectiveAreaBaseline, second))
	if !slices.Contains(keys, key) {
		t.Fatalf("a second copy of H-8 is not a site; sites %q", keys)
	}
	if !res.Failed() || !slices.Equal(unclassifiedKeys(res), []string{key}) {
		t.Errorf("the gate did not go red on the copy (unclassified %v)", unclassifiedKeys(res))
	}

	_, res = effectiveAreaFixture(t, effectiveAreaModule(effectiveAreaBaseline+key+" = proven: TestAreaOf\n", second))
	if !res.Failed() || len(res.Misbound) != 1 {
		t.Errorf("a proven row on a copy outside internal/registry passed: misbound %v", res.Misbound)
	}
}
