package registry_test

import (
	"slices"
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/registry"
)

// edgeRows is the edge-case fixture the five implementations the index
// replaced were compared on before they were deleted (D-392): every one of
// them answered every row below exactly as the table does.
func edgeRows() registry.Rows {
	return registry.Rows{
		Entities: []haapi.EntityRegistryEntry{
			{EntityID: "e.own_nodev", AreaID: "kitchen"},
			{EntityID: "e.own_dev", AreaID: "kitchen", DeviceID: "d_hall"},
			{EntityID: "e.inherit", DeviceID: "d_hall"},
			{EntityID: "e.inherit_empty", DeviceID: "d_none"},
			{EntityID: "e.nodev"},
			{EntityID: "e.missingdev", DeviceID: "d_missing"},
			{EntityID: "e.disableddev", DeviceID: "d_disabled"},
			{EntityID: "e.disabled_entity", DeviceID: "d_hall", DisabledBy: "user"},
			{EntityID: "e.ghost_own", AreaID: "ghost"},
			{EntityID: "e.ghost_dev", DeviceID: "d_ghost"},
		},
		Devices: []haapi.DeviceRegistryEntry{
			{ID: "d_hall", AreaID: "hall"},
			{ID: "d_none"},
			{ID: "d_disabled", AreaID: "hall", DisabledBy: "user"},
			{ID: "d_ghost", AreaID: "ghost"},
		},
		Areas: []haapi.AreaEntry{{AreaID: "kitchen", Name: "Kitchen"}, {AreaID: "hall", Name: "Hall"}},
	}
}

// TestEffectiveAreaEdgeCases pins H-8 — the entity's own area, else its
// device's — on every edge the old copies could have disagreed on: own area
// beside a device in another area, a device without an area, no device, a
// device the rows do not hold, disabled devices and entities (no part in the
// rule), an area id the area registry does not hold (returned as is), and an
// entity the registry does not hold.
func TestEffectiveAreaEdgeCases(t *testing.T) {
	ix := registry.New(edgeRows())
	for _, tc := range []struct {
		entity, want, inheritsFrom string
	}{
		{"e.own_nodev", "kitchen", ""},
		{"e.own_dev", "kitchen", ""},
		{"e.inherit", "hall", "d_hall"},
		{"e.inherit_empty", "", "d_none"},
		{"e.nodev", "", ""},
		{"e.missingdev", "", "d_missing"},
		{"e.disableddev", "hall", "d_disabled"},
		{"e.disabled_entity", "hall", "d_hall"},
		{"e.ghost_own", "ghost", ""},
		{"e.ghost_dev", "ghost", "d_ghost"},
		{"e.absent", "", ""},
	} {
		if got := ix.EffectiveAreaID(tc.entity); got != tc.want {
			t.Errorf("EffectiveAreaID(%s) = %q, want %q", tc.entity, got, tc.want)
		}
		dev, ok := ix.InheritsArea(tc.entity)
		if dev != tc.inheritsFrom || ok != (tc.inheritsFrom != "") {
			t.Errorf("InheritsArea(%s) = %q, %v; want %q", tc.entity, dev, ok, tc.inheritsFrom)
		}
	}
}

// TestIndexLookups: the lookups keep listing order and find nothing in a
// registry that was not read.
func TestIndexLookups(t *testing.T) {
	ix := registry.New(edgeRows())
	got := ix.EntitiesOfDevice("d_hall")
	if len(got) != 3 || got[0].EntityID != "e.own_dev" || got[1].EntityID != "e.inherit" || got[2].EntityID != "e.disabled_entity" {
		t.Errorf("EntitiesOfDevice(d_hall) = %v", got)
	}
	if len(ix.EntitiesOfDevice("")) != 0 {
		t.Error("an entity without a device is filed under the empty device")
	}
	if a, ok := ix.Area("hall"); !ok || a.Name != "Hall" {
		t.Errorf("Area(hall) = %v, %v", a, ok)
	}
	if _, ok := ix.Area("ghost"); ok {
		t.Error("Area(ghost) found an area the registry does not hold")
	}
	if d, ok := ix.Device("d_hall"); !ok || d.AreaID != "hall" {
		t.Errorf("Device(d_hall) = %v, %v", d, ok)
	}
	if e, ok := ix.Entity("e.inherit"); !ok || e.DeviceID != "d_hall" {
		t.Errorf("Entity(e.inherit) = %v, %v", e, ok)
	}
	if ids := entityIDs(ix.Entities()); !slices.Equal(ids[:2], []string{"e.own_nodev", "e.own_dev"}) {
		t.Errorf("Entities() lost listing order: %v", ids)
	}

	empty := registry.New(registry.Rows{Entities: []haapi.EntityRegistryEntry{{EntityID: "e.x", DeviceID: "d"}}})
	if _, ok := empty.Label("l"); ok || len(empty.Labels()) != 0 || len(empty.Devices()) != 0 {
		t.Error("an unread registry answered a lookup")
	}
	if got := empty.EffectiveAreaID("e.x"); got != "" {
		t.Errorf("an unread device registry gave e.x the area %q", got)
	}
}

func entityIDs(rows []haapi.EntityRegistryEntry) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.EntityID
	}
	return out
}

// TestListsAreCopies: a caller that sorts, filters in place or appends to a
// list the index returned changes its own copy, never the index — the rows a
// later lookup or another command reads.
func TestListsAreCopies(t *testing.T) {
	ix := registry.New(edgeRows())
	ents, devs, ofDev := ix.Entities(), ix.Devices(), ix.EntitiesOfDevice("d_hall")
	ents[0].AreaID = "garden"
	devs[0].AreaID = "garden"
	ofDev[1].DeviceID = ""
	_ = append(ofDev[:1], haapi.EntityRegistryEntry{EntityID: "e.intruder"})
	if got := ix.Entities()[0].AreaID; got != "kitchen" {
		t.Errorf("writing Entities()'s answer changed the index: %q", got)
	}
	if got := ix.Devices()[0].AreaID; got != "hall" {
		t.Errorf("writing Devices()'s answer changed the index: %q", got)
	}
	if got := ix.EntitiesOfDevice("d_hall"); got[1].EntityID != "e.inherit" || got[1].DeviceID != "d_hall" {
		t.Errorf("writing EntitiesOfDevice's answer changed the index: %v", got[1])
	}
	labels := registry.New(registry.Rows{Labels: []haapi.LabelEntry{{LabelID: "l", Name: "L"}}})
	labels.Labels()[0].Name = "changed"
	if got := labels.Labels()[0].Name; got != "L" {
		t.Errorf("writing Labels()'s answer changed the index: %q", got)
	}
}
