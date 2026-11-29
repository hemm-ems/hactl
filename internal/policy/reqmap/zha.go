package reqmap

import (
	"encoding/hex"
	"strings"

	"github.com/hemm-ems/hactl/internal/policy"
)

// ZHADomain is the integration domain of Zigbee Home Automation, and the
// domain of the identifier a ZHA device's IEEE address is registered under.
const ZHADomain = "zha"

// NormalizeIEEE reads an IEEE address the way zha.remove's schema does —
// zigpy's EUI64.convert: colons and whitespace dropped, eight bytes of hex,
// any case (zigpy types/named.py `_hex_string_to_bytes`, `EUI64.convert`) —
// and writes it the way ZHA registers it: lower-case, colon-separated
// (`str(EUI64)`, the device registry identifier; D-289). ok is false for
// anything else, a ZHA group device's synthetic identifier among them.
func NormalizeIEEE(s string) (string, bool) {
	cleaned := strings.Join(strings.Fields(strings.ReplaceAll(s, ":", "")), "")
	b, err := hex.DecodeString(cleaned)
	if err != nil || len(b) != 8 {
		return "", false
	}
	parts := make([]string, len(b))
	for i, x := range b {
		parts[i] = hex.EncodeToString([]byte{x})
	}
	return strings.Join(parts, ":"), true
}

// ZHAIEEE is a device's IEEE address from its registry identifiers: the
// `zha` identifiers that read as one (a group device's
// `<entry_id>_group_0x<id>` does not). ok is false for none, and for two that
// disagree — nothing then says which one zha.remove would take.
func ZHAIEEE(identifiers [][]string) (string, bool) {
	found := ""
	for _, pair := range identifiers {
		if len(pair) != 2 || pair[0] != ZHADomain {
			continue
		}
		ieee, ok := NormalizeIEEE(pair[1])
		if !ok {
			continue
		}
		if found != "" && found != ieee {
			return "", false
		}
		found = ieee
	}
	return found, found != ""
}

// zhaRemoveFields maps zha.remove (D-291): the call removes the ZHA device
// its `ieee` names — or the deprecated `ieee_address`, which ZHA's schema
// moves to `ieee` (HA zha/services.py SERVICE_SCHEMAS[IEEE_SERVICE]) — and
// Home Assistant then removes it from the device registry with the same
// registry call as config/device_registry/remove, so it is checked as that
// delete: delete device:{id} + its cascade (DeviceRemoveCascade, D-252).
// Registries unread, an address that is no IEEE address, or one no registered
// device carries: delete device:* and delete entity:* (the kind-wide
// superset; ZHA may know a device the registry does not).
func zhaRemoveFields(cs *cascade, data map[string]any, _ *liveIndex, reg *Registries) {
	raw, _ := data["ieee"].(string)
	if raw == "" {
		raw, _ = data["ieee_address"].(string)
	}
	ieee, ok := NormalizeIEEE(raw)
	var devices []string
	if ok && reg != nil {
		for _, d := range reg.Devices {
			if got, has := ZHAIEEE(d.Identifiers); has && got == ieee {
				devices = append(devices, d.ID)
			}
		}
	}
	if len(devices) == 0 {
		if cs.err == nil {
			cs.out = append(cs.out, kindWide(policy.Delete, policy.KindDevice, ""), kindWide(policy.Delete, policy.KindEntity, ""))
		}
		return
	}
	for _, id := range devices {
		r := DeviceRemoveCascade(reg, id)
		for _, d := range r.Devices {
			cs.add(policy.Delete, policy.KindDevice, d, "")
		}
		for _, e := range r.Entities {
			cs.add(policy.Delete, policy.KindEntity, e, "")
		}
	}
}
