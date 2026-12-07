package cmd

import (
	"time"

	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
)

// The canonical --json keys D-386 adds beside the ones they retire.
//
// One concept used to be spelled several ways — an area as its name under
// `area`, as `area_id`, and as "Name (id)" under `new_area`; labels as a
// comma-joined string of names in one command and an array of ids in the next —
// so a caller that learned the key in one family read it wrong in another. The
// helpers here are the one way each canonical key is built, so two families
// cannot drift apart again. The old keys stay one release beside these (the
// manual's `## JSON keys` lists them as deprecated); text output does not
// change.

// areaKeys returns an entity's effective area as the canonical pair: its id,
// and its name (the id when the area registry does not name it — what `area`
// always printed). Both are "" for no area or no registry.
func (rc *registryContext) areaKeys(entityID string) (id, name string) {
	if rc == nil {
		return "", ""
	}
	return rc.effectiveAreaID(entityID), rc.areaName(entityID)
}

// labelKeys returns an entity's own labels as the canonical arrays: their ids
// and their names (an id the label registry does not name stands for its
// name, as in `labels`). Never nil, so the JSON type is an array even when
// empty.
func (rc *registryContext) labelKeys(entityID string) (ids, names []string) {
	ids, names = []string{}, []string{}
	if rc == nil {
		return ids, names
	}
	ent, ok := rc.entityByID[entityID]
	if !ok {
		return ids, names
	}
	return labelIDsAndNames(ent.Labels, func(id string) (string, bool) {
		l, ok := rc.labelByID[id]
		return l.Name, ok
	})
}

// labelIDsAndNames pairs label ids with their names, through name; an id it
// cannot name stands for its name.
func labelIDsAndNames(labelIDs []string, name func(id string) (string, bool)) (ids, names []string) {
	ids, names = make([]string, 0, len(labelIDs)), make([]string, 0, len(labelIDs))
	for _, id := range labelIDs {
		ids = append(ids, id)
		if n, ok := name(id); ok {
			names = append(names, n)
		} else {
			names = append(names, id)
		}
	}
	return ids, names
}

// setAreaLabelKeys puts the canonical area and label keys on a table row, as
// JSON-only keys: the text table keeps its `area` and `labels` columns.
func setAreaLabelKeys(tbl *format.Table, i int, areaID, areaName string, labelIDs, labelNames []string) {
	tbl.SetMachine(i, "area_id", areaID)
	tbl.SetMachine(i, "area_name", areaName)
	tbl.SetMachine(i, "label_ids", nonNil(labelIDs))
	tbl.SetMachine(i, "label_names", nonNil(labelNames))
}

// runWindow is the span a run count covers, the object `ent who` prints.
func runWindow(cutoff, now time.Time) entWhoWindowJSON {
	return entWhoWindowJSON{Since: cutoff.Format(time.RFC3339), Until: now.Format(time.RFC3339)}
}

// setRunKeys puts the canonical run count on a table row: `runs`, a number,
// and `window`, the span it counts — a key that no longer changes its name
// with --since (`runs_<since>` is deprecated).
func setRunKeys(tbl *format.Table, i, runs int, window entWhoWindowJSON) {
	tbl.SetMachine(i, "runs", runs)
	tbl.SetMachine(i, "window", window)
}

// areaNameIn is the name of the area id names in areas: "" for no area, the
// id itself when the registry does not hold it.
func areaNameIn(areas []haapi.AreaEntry, id string) string {
	if id == "" {
		return ""
	}
	for _, a := range areas {
		if a.AreaID == id {
			return a.Name
		}
	}
	return id
}

// withAreaChange adds a set-area preview's canonical keys (D-386), JSON-only:
// the object's OWN area before and after — `current_own_area_id`/`_name` and
// `new_own_area_id`/`_name`. Own, not `area_id`: everywhere else `area_id` is
// the effective area, an entity's own or else its device's, and an entity
// that follows its device has no own area while its effective one is the
// device's (#288 review). next is nil for --clear, whose new own area is null.
func (p *dryRunPlan) withAreaChange(areas []haapi.AreaEntry, currentID string, next *haapi.AreaEntry) *dryRunPlan {
	p = p.withJSONOnly("current_own_area_id", currentID).withJSONOnly("current_own_area_name", areaNameIn(areas, currentID))
	if next == nil {
		return p.withJSONOnly("new_own_area_id", nil).withJSONOnly("new_own_area_name", nil)
	}
	return p.withJSONOnly("new_own_area_id", next.AreaID).withJSONOnly("new_own_area_name", next.Name)
}

// namesOf is the names of label ids, an id the registry does not hold
// standing for its name.
func (l labelLookup) namesOf(ids []string) []string {
	_, names := labelIDsAndNames(ids, func(id string) (string, bool) {
		for _, e := range l.labels {
			if e.LabelID == id {
				return e.Name, true
			}
		}
		return "", false
	})
	return names
}

// knownCount is a count as its canonical key carries it: nil (null) for the
// -1 that meant "could not be counted".
func knownCount(n int) *int {
	if n < 0 {
		return nil
	}
	return &n
}
