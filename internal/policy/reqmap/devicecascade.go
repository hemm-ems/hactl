package reqmap

import (
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
)

// DeviceRemoval is what Home Assistant removes with a device
// (`config/device_registry/remove`, D-252): the device's child devices, and
// every entity on the device or a child whose config entry and subentry are
// that device's. Detached is the rest of the entities on them — another
// integration's, which HA keeps with device_id null.
type DeviceRemoval struct {
	Devices  []string // the device itself first, then its children
	Entities []string
	Detached []string
}

// DeviceRemoveCascade computes the removal from the registries, the way HA's
// device registry (children) and entity registry (`async_device_modified`:
// same config_entry_id and config_subentry_id) do it, as observed by
// TestOracleDeviceRemove. A child device has no children of its own in HA's
// model, so one level is all there is. The preview and the request row both
// call this, so they cannot disagree.
func DeviceRemoveCascade(reg *Registries, deviceID string) DeviceRemoval {
	out := DeviceRemoval{Devices: []string{deviceID}}
	if reg == nil {
		return out
	}
	owner := map[string]haapi.DeviceRegistryEntry{}
	for _, d := range reg.Devices {
		if d.ID == deviceID {
			owner[d.ID] = d
		}
	}
	for _, d := range reg.Devices {
		if d.ParentDeviceID == deviceID && d.ID != deviceID {
			out.Devices = append(out.Devices, d.ID)
			owner[d.ID] = d
		}
	}
	for _, e := range reg.Entities {
		d, on := owner[e.DeviceID]
		if !on {
			continue
		}
		if e.ConfigEntryID == d.ConfigEntryID && e.ConfigSubentryID == d.ConfigSubentryID {
			out.Entities = append(out.Entities, e.EntityID)
		} else {
			out.Detached = append(out.Detached, e.EntityID)
		}
	}
	return out
}

// ConfigEntryRemoval is what Home Assistant removes with a config entry
// (`DELETE /api/config/config_entries/entry/{id}`, D-286): the devices the
// entry owns and their child devices, every entity of the entry, and —
// Detached — the other entries' entities on those devices, which HA keeps
// with device_id null (TestOracleConfigEntryDelete).
type ConfigEntryRemoval struct {
	Devices  []string
	Entities []string
	Detached []string
}

// ConfigEntryRemoveCascade computes the removal from the registries. A device
// goes when the entry is its owner: its config_entry_id (2026.x, one owner per
// device — a helper attached to a device does not join it, oracle 2026.11.2),
// or, on a row without one (before 2026.10), when the entry is the only one in
// its config_entries — HA removes a device with its last entry. A child device
// goes with its parent, as on a device remove. `config delete`'s preview calls
// this; the policy row keeps its deliberate superset (mapConfigEntryDelete).
func ConfigEntryRemoveCascade(reg *Registries, entryID string) ConfigEntryRemoval {
	var out ConfigEntryRemoval
	if reg == nil {
		return out
	}
	gone := map[string]haapi.DeviceRegistryEntry{}
	for _, d := range reg.Devices {
		owned := d.ConfigEntryID == entryID ||
			(d.ConfigEntryID == "" && len(d.ConfigEntries) == 1 && d.ConfigEntries[0] == entryID)
		if _, seen := gone[d.ID]; owned && !seen {
			gone[d.ID] = d
			out.Devices = append(out.Devices, d.ID)
		}
	}
	for _, d := range reg.Devices {
		_, seen := gone[d.ID]
		if _, parentGone := gone[d.ParentDeviceID]; !seen && d.ParentDeviceID != "" && parentGone {
			gone[d.ID] = d
			out.Devices = append(out.Devices, d.ID)
		}
	}
	for _, e := range reg.Entities {
		d, on := gone[e.DeviceID]
		switch {
		case e.ConfigEntryID == entryID:
			out.Entities = append(out.Entities, e.EntityID)
		case on && d.ConfigEntryID != "" && e.ConfigEntryID == d.ConfigEntryID && e.ConfigSubentryID == d.ConfigSubentryID:
			// a child device of another entry goes with its parent, and its
			// own entities with it, as on a device remove (DeviceRemoveCascade)
			out.Entities = append(out.Entities, e.EntityID)
		case on:
			out.Detached = append(out.Detached, e.EntityID)
		}
	}
	return out
}

// mapDeviceRegistryRemove: delete device:{id} + delete device:{c} per child +
// delete entity:{e} per entity HA removes with them (D-252, the D-76
// cascade). A detached entity is not deleted and is not in the plan. Without
// the registries: every device and every entity (kind-wide superset).
func mapDeviceRegistryRemove(c *call) (mapping, error) {
	id, err := c.requiredParam("device_id")
	if err != nil {
		return mapping{}, err
	}
	cs := &cascade{}
	reg := c.fact().Registries
	if reg == nil {
		cs.add(policy.Delete, policy.KindDevice, id, "")
		cs.out = append(cs.out,
			kindWide(policy.Delete, policy.KindDevice, ""),
			kindWide(policy.Delete, policy.KindEntity, ""))
		return mapping{checks: cs.out}, cs.err
	}
	r := DeviceRemoveCascade(reg, id)
	for _, d := range r.Devices {
		cs.add(policy.Delete, policy.KindDevice, d, "")
	}
	for _, e := range r.Entities {
		cs.add(policy.Delete, policy.KindEntity, e, "")
	}
	return mapping{checks: cs.out}, cs.err
}
