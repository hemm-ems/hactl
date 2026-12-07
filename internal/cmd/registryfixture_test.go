package cmd

import (
	"sort"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/registry"
)

// regFixture is the map-keyed shape the registry tests were written in,
// before `ent`'s and `device`'s two registry contexts became one over
// registry.Index (D-392). rc builds the index from it, each map in key order
// so a test never depends on map iteration.
type regFixture struct {
	entityByID map[string]haapi.EntityRegistryEntry
	areaByID   map[string]haapi.AreaEntry
	labelByID  map[string]haapi.LabelEntry
	deviceByID map[string]haapi.DeviceRegistryEntry
	// devices and entitiesOfDevice are the former device context's ordered
	// device list and its entities keyed by device.
	devices          []haapi.DeviceRegistryEntry
	entitiesOfDevice map[string][]haapi.EntityRegistryEntry
	devicesErr       error
}

func (f regFixture) rc() *registryContext {
	var rows registry.Rows
	for _, k := range sortedMapKeys(f.entityByID) {
		rows.Entities = append(rows.Entities, f.entityByID[k])
	}
	for _, k := range sortedMapKeys(f.entitiesOfDevice) {
		rows.Entities = append(rows.Entities, f.entitiesOfDevice[k]...)
	}
	rows.Devices = append(rows.Devices, f.devices...)
	for _, k := range sortedMapKeys(f.deviceByID) {
		rows.Devices = append(rows.Devices, f.deviceByID[k])
	}
	for _, k := range sortedMapKeys(f.areaByID) {
		rows.Areas = append(rows.Areas, f.areaByID[k])
	}
	for _, k := range sortedMapKeys(f.labelByID) {
		rows.Labels = append(rows.Labels, f.labelByID[k])
	}
	return &registryContext{Index: registry.New(rows), devicesErr: f.devicesErr}
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
