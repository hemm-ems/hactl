package haapi

// Registry types for Home Assistant entity, area, label, and floor registries.
//
// Source: https://github.com/home-assistant/core/blob/dev/homeassistant/components/config/entity_registry.py
// Source: https://github.com/home-assistant/core/blob/dev/homeassistant/components/config/area_registry.py
// Source: https://github.com/home-assistant/core/blob/dev/homeassistant/components/config/label_registry.py
// Source: https://github.com/home-assistant/core/blob/dev/homeassistant/components/config/floor_registry.py

// EntityRegistryEntry is an entry from the HA entity registry.
// WS command: config/entity_registry/list
// Source: homeassistant/components/config/entity_registry.py → websocket_list_entities
type EntityRegistryEntry struct {
	// ID is the registry entry's own id, the uuid a device action names its
	// target entity by (D-137, TestOracleDeviceActionEntityIdentifier).
	ID         string            `json:"id"`
	Categories map[string]string `json:"categories"`
	EntityID   string            `json:"entity_id"`
	Name       string            `json:"name"`
	Icon       string            `json:"icon"`
	Platform   string            `json:"platform"`
	DeviceID   string            `json:"device_id"`
	// ConfigEntryID names the config entry that owns this entity — empty for
	// YAML-configured platforms. Carried by config/entity_registry/list;
	// TestOracleEntityRegistryListCarriesIdentityFields is the wire proof.
	ConfigEntryID string `json:"config_entry_id"`
	// ConfigSubentryID is the subentry of ConfigEntryID, "" for none: a
	// device remove takes the entities whose entry AND subentry are the
	// device's (D-252).
	ConfigSubentryID string   `json:"config_subentry_id"`
	AreaID           string   `json:"area_id"`
	DisabledBy       string   `json:"disabled_by"`
	HiddenBy         string   `json:"hidden_by"`
	OrigName         string   `json:"original_name"`
	UniqueID         string   `json:"unique_id"`
	Labels           []string `json:"labels"`
	Aliases          []string `json:"aliases"`
}

// AreaEntry is an entry from the HA area (room) registry.
// WS command: config/area_registry/list
// Source: homeassistant/components/config/area_registry.py → websocket_list_areas
type AreaEntry struct {
	AreaID  string   `json:"area_id"`
	Name    string   `json:"name"`
	FloorID string   `json:"floor_id"`
	Picture string   `json:"picture"`
	Icon    string   `json:"icon"`
	Labels  []string `json:"labels"`
	Aliases []string `json:"aliases"`
}

// LabelEntry is an entry from the HA label registry.
// WS command: config/label_registry/list
// Source: homeassistant/components/config/label_registry.py → websocket_list_labels
type LabelEntry struct {
	LabelID     string  `json:"label_id"`
	Name        string  `json:"name"`
	Color       string  `json:"color"`
	Description string  `json:"description"`
	Icon        string  `json:"icon"`
	CreatedAt   float64 `json:"created_at"`
	ModifiedAt  float64 `json:"modified_at"`
}

// FloorEntry is an entry from the HA floor registry.
// WS command: config/floor_registry/list
// Source: homeassistant/components/config/floor_registry.py → websocket_list_floors
type FloorEntry struct {
	Level      *int     `json:"level"`
	FloorID    string   `json:"floor_id"`
	Name       string   `json:"name"`
	Icon       string   `json:"icon"`
	Aliases    []string `json:"aliases"`
	CreatedAt  float64  `json:"created_at"`
	ModifiedAt float64  `json:"modified_at"`
}

// Context is the trigger metadata HA attaches to every state change and event.
// Present on /api/states and /api/states/<entity_id> responses.
// Source: homeassistant/core.py → State._as_dict, Context._as_dict (HA 2026.4.4).
//
//   - ID:       unique id of this state change (used to filter logbook via ?context_id=).
//   - ParentID: id of the context that caused this one (e.g. an automation's trigger).
//   - UserID:   HA user uuid that initiated the change. Empty when the change came
//     from an automation, integration, or HA itself.
type Context struct {
	ID       string `json:"id"`
	ParentID string `json:"parent_id"`
	UserID   string `json:"user_id"`
}

// UserEntry is a HA user account.
// WS command: config/auth/list (admin-only).
// Source: homeassistant/components/config/auth.py → websocket_list (HA 2026.4.4).
type UserEntry struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Username        string `json:"username"`
	IsOwner         bool   `json:"is_owner"`
	IsActive        bool   `json:"is_active"`
	SystemGenerated bool   `json:"system_generated"`
	LocalOnly       bool   `json:"local_only"`
}

// DeviceRegistryEntry is an entry from the HA device registry.
// WS command: config/device_registry/list
// Source: homeassistant/components/config/device_registry.py → websocket_list_devices
type DeviceRegistryEntry struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	NameByUser   string   `json:"name_by_user"`
	Manufacturer string   `json:"manufacturer"`
	Model        string   `json:"model"`
	AreaID       string   `json:"area_id"`
	SWVersion    string   `json:"sw_version"`
	Labels       []string `json:"labels"`
	// ConfigEntryID is the one config entry the device belongs to (HA
	// 2026.10+; the deprecated `config_entries` list is still sent beside
	// it), ConfigSubentryID its subentry or "". Removing the device removes
	// the entities of exactly this entry and subentry (D-250, D-252).
	ConfigEntryID    string `json:"config_entry_id"`
	ConfigSubentryID string `json:"config_subentry_id"`
	// ConfigEntries is the deprecated list: on 2026.x a one-element echo of
	// ConfigEntryID; before 2026.10 the only field, and possibly several.
	ConfigEntries []string `json:"config_entries"`
	// ParentDeviceID names the device a child device belongs to (a power
	// strip's outlet); removing the parent removes it. ViaDeviceID names the
	// device this one is reached through, a link HA clears rather than
	// following (D-252). DisabledBy is "config_entry" while the entry is
	// disabled.
	ParentDeviceID string `json:"parent_device_id"`
	ViaDeviceID    string `json:"via_device_id"`
	DisabledBy     string `json:"disabled_by"`
	// Identifiers are the integration's own names for the device, as
	// [domain, id] pairs (HA's DeviceEntry.identifiers, a set of str
	// tuples, sent as a list of two-element lists). A ZHA device's is
	// ["zha", "<ieee>"], the IEEE address `zha.remove` takes (D-289).
	Identifiers [][]string `json:"identifiers"`
}
