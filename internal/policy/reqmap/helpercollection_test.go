package reqmap_test

import (
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
)

// The storage helper collection (D-242): four rows per helper domain, each
// held by one vector per domain here, beside the JSON vectors in
// testdata/policy/requests/vectors.json that hold the manifest.
func init() {
	helperReg := &reqmap.Registries{Entities: []haapi.EntityRegistryEntry{
		{EntityID: "input_boolean.guest_mode", UniqueID: "guest_mode", Platform: "input_boolean"},
		{EntityID: "sensor.guest_mode", UniqueID: "guest_mode", Platform: "template"},
	}}
	for _, d := range policy.HelperDomains() {
		writeVectors = append(writeVectors,
			vector{
				name: d + " create is create on the name it asks for (D-240)",
				req:  ws(d+"/create", map[string]any{"name": "pg_store", "icon": "mdi:x"}),
				disp: reqmap.Write, row: "ws " + d + "/create",
				checks: []string{"create helper:" + d + "/pg_store"},
			},
			vector{
				name: d + " update edits the config",
				req:  ws(d+"/update", map[string]any{d + "_id": "pg_store", "name": "Store"}),
				disp: reqmap.Write, row: "ws " + d + "/update",
				checks: []string{"edit helper:" + d + "/pg_store/config"},
			},
			vector{
				name:  d + " delete without a registry entry of its own is the delete alone",
				req:   ws(d+"/delete", map[string]any{d + "_id": "pg_store"}),
				facts: &reqmap.Facts{Registries: helperReg},
				disp:  reqmap.Write, row: "ws " + d + "/delete",
				checks: []string{"delete helper:" + d + "/pg_store"},
			},
		)
		readVectors = append(readVectors, vector{
			name: d + " list is filtered per item", req: ws(d+"/list", nil),
			disp: reqmap.Read, row: "ws " + d + "/list", filter: reqmap.FilterHelperItems,
		})
	}
	writeVectors = append(writeVectors,
		vector{
			name:  "a storage helper delete cascades to its own registry entry only (D-76)",
			req:   ws("input_boolean/delete", map[string]any{"input_boolean_id": "guest_mode"}),
			facts: &reqmap.Facts{Registries: helperReg},
			disp:  reqmap.Write, row: "ws input_boolean/delete",
			checks: []string{"delete entity:input_boolean.guest_mode", "delete helper:input_boolean/guest_mode"},
		},
		vector{
			name: "a storage helper delete without the registries deletes every entity (superset)",
			req:  ws("input_boolean/delete", map[string]any{"input_boolean_id": "guest_mode"}),
			disp: reqmap.Write, row: "ws input_boolean/delete",
			checks: []string{"delete entity:*", "delete helper:input_boolean/guest_mode"},
		},
		vector{
			name: "a storage create whose name is no id is refused",
			req:  ws("input_boolean/create", map[string]any{"name": "Küche Licht"}),
			disp: reqmap.Unmappable, row: "ws input_boolean/create",
			refused: "fail-closed: unmappable request",
		},
	)
}
