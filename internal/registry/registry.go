// Package registry is Home Assistant's entity, device, area and label
// registries, indexed for lookup, together with the rules Home Assistant
// itself applies over them that more than one part of hactl needs.
//
// The first such rule is H-8 (INVARIANTS.md): an entity's effective area is
// its own area when it has one, else its device's. It used to be written out
// five times — `ent`'s and `device`'s registry contexts in internal/cmd, the
// enforcement's `where:` answerer and its registry-reach check, and policy
// lint's — each correct, none tied to the others. [Index.EffectiveAreaID] is
// now the only implementation; the effectivearea surface
// (internal/surfaceaudit, dev/surfaces/effectivearea.manifest) fails the build
// on a new copy (D-392).
//
// The index holds haapi's own rows: there is one shape of a registry row in
// the module (D-390), and this package adds lookups, not a second shape.
package registry

import (
	"slices"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// Rows are the registry lists an Index is built from. A list left nil is a
// registry that was not read: lookups into it find nothing, and an entity
// without a readable device row has no inherited area.
type Rows struct {
	Entities []haapi.EntityRegistryEntry
	Devices  []haapi.DeviceRegistryEntry
	Areas    []haapi.AreaEntry
	Labels   []haapi.LabelEntry
}

// Index is the registries keyed for lookup. It is read-only once built.
type Index struct {
	rows             Rows
	entityByID       map[string]haapi.EntityRegistryEntry
	deviceByID       map[string]haapi.DeviceRegistryEntry
	areaByID         map[string]haapi.AreaEntry
	labelByID        map[string]haapi.LabelEntry
	entitiesByDevice map[string][]haapi.EntityRegistryEntry
}

// New indexes rows. A row whose id repeats an earlier one replaces it, as a
// map built by hand over the list did.
func New(rows Rows) *Index {
	ix := &Index{
		rows:             rows,
		entityByID:       make(map[string]haapi.EntityRegistryEntry, len(rows.Entities)),
		deviceByID:       make(map[string]haapi.DeviceRegistryEntry, len(rows.Devices)),
		areaByID:         make(map[string]haapi.AreaEntry, len(rows.Areas)),
		labelByID:        make(map[string]haapi.LabelEntry, len(rows.Labels)),
		entitiesByDevice: map[string][]haapi.EntityRegistryEntry{},
	}
	for _, e := range rows.Entities {
		ix.entityByID[e.EntityID] = e
		if e.DeviceID != "" {
			ix.entitiesByDevice[e.DeviceID] = append(ix.entitiesByDevice[e.DeviceID], e)
		}
	}
	for _, d := range rows.Devices {
		ix.deviceByID[d.ID] = d
	}
	for _, a := range rows.Areas {
		ix.areaByID[a.AreaID] = a
	}
	for _, l := range rows.Labels {
		ix.labelByID[l.LabelID] = l
	}
	return ix
}

// The lists below are copies: a caller sorts, filters in place or appends to
// its own slice, never to the rows a later lookup reads. The lists are a few
// thousand rows at most and each is taken once per command.

// Entities are the entity rows in the order Home Assistant listed them.
func (ix *Index) Entities() []haapi.EntityRegistryEntry { return slices.Clone(ix.rows.Entities) }

// Devices are the device rows in the order Home Assistant listed them.
func (ix *Index) Devices() []haapi.DeviceRegistryEntry { return slices.Clone(ix.rows.Devices) }

// Labels are the label rows in the order Home Assistant listed them.
func (ix *Index) Labels() []haapi.LabelEntry { return slices.Clone(ix.rows.Labels) }

// Entity is the entity registry row of entityID.
func (ix *Index) Entity(entityID string) (haapi.EntityRegistryEntry, bool) {
	e, ok := ix.entityByID[entityID]
	return e, ok
}

// Device is the device registry row of deviceID.
func (ix *Index) Device(deviceID string) (haapi.DeviceRegistryEntry, bool) {
	d, ok := ix.deviceByID[deviceID]
	return d, ok
}

// Area is the area registry row of areaID.
func (ix *Index) Area(areaID string) (haapi.AreaEntry, bool) {
	a, ok := ix.areaByID[areaID]
	return a, ok
}

// Label is the label registry row of labelID.
func (ix *Index) Label(labelID string) (haapi.LabelEntry, bool) {
	l, ok := ix.labelByID[labelID]
	return l, ok
}

// EntitiesOfDevice are the entity rows naming deviceID, in listing order.
func (ix *Index) EntitiesOfDevice(deviceID string) []haapi.EntityRegistryEntry {
	return slices.Clone(ix.entitiesByDevice[deviceID])
}

// InheritsArea reports whether entityID takes its area from its device — it
// is in the registry, has no area of its own and names a device — and which
// device that is. The device row need not be readable: an entity whose device
// is missing (or hidden by the policy profile) still inherits, from nothing.
func (ix *Index) InheritsArea(entityID string) (deviceID string, ok bool) {
	e, in := ix.entityByID[entityID]
	if !in || e.AreaID != "" || e.DeviceID == "" {
		return "", false
	}
	return e.DeviceID, true
}

// EffectiveAreaID is the area entityID is in (H-8): its own area_id when set,
// else its device's area_id — Home Assistant's own rule for area_name() and
// area_entities() (homeassistant/helpers/template/extensions/areas.py).
// Placing the DEVICE in a room is the normal pattern and an entity-level area
// the exception, so most real entities resolve only through the fallback.
//
// "" when the entity is not in the registry, has no area and no device, or
// its device has no area or is not in the device rows. Neither the entity's
// nor the device's disabled_by plays a part, and the area id is returned
// whether or not the area registry holds it — what to show for an unknown
// area is the caller's.
func (ix *Index) EffectiveAreaID(entityID string) string {
	if deviceID, inherits := ix.InheritsArea(entityID); inherits {
		return ix.deviceByID[deviceID].AreaID
	}
	return ix.entityByID[entityID].AreaID
}
