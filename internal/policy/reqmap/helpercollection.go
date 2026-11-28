package reqmap

import (
	"github.com/hemm-ems/hactl/internal/policy"
)

// The storage helper collection (D-242): Home Assistant's own four WebSocket
// commands per helper domain, the ones its UI uses. `helper create --source
// storage` sends create (and update for the display name); `helper delete`
// of a storage helper sends delete; both read list first.

// helperCollectionRows returns the 36 rows, four per helper domain.
func helperCollectionRows() []*row {
	domains := policy.HelperDomains()
	out := make([]*row, 0, 4*len(domains))
	for _, d := range domains {
		out = append(out,
			wsRow(d+"/list", Read, readHelperItems(d)),
			wsRow(d+"/create", Write, mapHelperItemCreate(d)),
			wsRow(d+"/update", Write, mapHelperItemUpdate(d)),
			wsRow(d+"/delete", Write, mapHelperItemDelete(d)),
		)
	}
	return out
}

// readHelperItems filters a `<domain>/list` answer: each row is an item's
// whole definition, read as `helper:<domain>/<id>/config`.
func readHelperItems(domain string) mapper {
	return func(*call) (mapping, error) {
		return mapping{filter: ReadFilter{Kind: FilterHelperItems, Domain: domain}}, nil
	}
}

// mapHelperItemCreate: Home Assistant mints the item id from `name`, and
// hactl sends the id it asks for as the name (D-240), so create is checked on
// helper:<domain>/<name>. A name that is no usable id has no address: the
// request is unmappable, hence refused while a profile is in effect.
func mapHelperItemCreate(domain string) mapper {
	return func(c *call) (mapping, error) {
		name, err := c.requiredParam("name")
		if err != nil {
			return mapping{}, err
		}
		ch, err := check(policy.Create, policy.KindHelper, domain+"/"+name, "")
		return mapping{checks: []Check{ch}}, err
	}
}

// mapHelperItemUpdate: update replaces the item's definition — an edit of its
// config.
func mapHelperItemUpdate(domain string) mapper {
	return func(c *call) (mapping, error) {
		id, err := c.requiredParam(domain + "_id")
		if err != nil {
			return mapping{}, err
		}
		ch, err := check(policy.Edit, policy.KindHelper, domain+"/"+id, "config")
		return mapping{checks: []Check{ch}}, err
	}
}

// mapHelperItemDelete: delete removes the item and, with it, the registry
// entry of platform <domain> whose unique_id is the item id (oracle
// 2026-11-28) — a cascade, checked as delete on that entity (D-76). Without
// the registries, delete on every entity: a superset, never an omission.
func mapHelperItemDelete(domain string) mapper {
	return func(c *call) (mapping, error) {
		id, err := c.requiredParam(domain + "_id")
		if err != nil {
			return mapping{}, err
		}
		cs := &cascade{}
		cs.add(policy.Delete, policy.KindHelper, domain+"/"+id, "")
		reg := c.fact().Registries
		if reg == nil {
			cs.out = append(cs.out, kindWide(policy.Delete, policy.KindEntity, ""))
			return mapping{checks: cs.out}, cs.err
		}
		for _, e := range reg.Entities {
			if e.Platform == domain && e.UniqueID == id {
				cs.add(policy.Delete, policy.KindEntity, e.EntityID, "")
			}
		}
		return mapping{checks: cs.out}, cs.err
	}
}
