package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
)

var (
	flagConfigDeleteForceRefs    bool
	flagConfigDeleteAllowPartial bool
)

// configDeleteShown is how many devices and entities the preview names; the
// count is always whole (D-286).
const configDeleteShown = 20

// configDeleteUndo is what the preview and the result say about undoing
// (D-286).
const configDeleteUndo = "none through hactl. Adding the integration again creates a new entry (a new entry_id) " +
	"and its options are not restored; HA keeps the deleted entities' registry tombstones, so a re-add of the " +
	"same devices gets back their entity_ids, names, areas and labels (a tombstone without a config entry is " +
	"purged after 30 days); the recorder history stays"

// cappedList is a count and the first configDeleteShown of a list: the text
// says "all 3" or "the first 20 of 140" above the names, --json is
// {"count": n, "shown": [...]}.
type cappedList struct {
	shown []string
	total int
}

func newCappedList(all []string) cappedList {
	l := cappedList{total: len(all), shown: all}
	if len(all) > configDeleteShown {
		l.shown = all[:configDeleteShown]
	}
	return l
}

func (l cappedList) String() string {
	var b strings.Builder
	switch {
	case l.total == 0:
		return "none"
	case len(l.shown) < l.total:
		fmt.Fprintf(&b, "the first %d of %d", len(l.shown), l.total)
	default:
		fmt.Fprintf(&b, "all %d", l.total)
	}
	for _, p := range l.shown {
		b.WriteString("\n    " + p)
	}
	return b.String()
}

func (l cappedList) MarshalJSON() ([]byte, error) {
	shown := l.shown
	if shown == nil {
		shown = []string{}
	}
	return json.Marshal(struct {
		Count int      `json:"count"`
		Shown []string `json:"shown"`
	}{l.total, shown})
}

// configDeletePlan is what the preview shows and the confirmed run checks
// against after the write.
type configDeletePlan struct {
	entry   *configEntry
	removal reqmap.ConfigEntryRemoval
	refs    entityRefs
}

// runConfigDelete is #221: the dry run is `ent delete`'s and `device
// delete`'s contract (D-286). Every refusal hactl can know beforehand is given
// in the preview by the code the confirmed run runs (H-2): an unknown entry,
// the policy plan, a reference to an entity the delete removes, a search that
// could not read everything.
func runConfigDelete(ctx context.Context, w io.Writer, entryID string) error {
	cfg, err := config.Load(flagDir)
	if err != nil {
		return err
	}
	client := haapi.New(cfg.URL, cfg.Token)

	// Resolve before planning: deleting a config entry removes every entity
	// it owns, so a preview naming an entry HA does not have is a plan for a
	// removal that cannot be reviewed.
	entry, err := resolveConfigEntry(ctx, client, entryID)
	if err != nil {
		return err
	}

	// The plan (H-29): the entry, and every device and entity whose registry
	// row names it — the cascade as a deliberate superset (a device of other
	// entries too is checked), enumerated from the registries exactly as the
	// request layer maps the delete; a device list that does not say which
	// entries a device belongs to makes it every device and entity (D-76,
	// D-88).
	note, err := checkWritePlan(w, !flagConfigConfirm,
		newWritePlan("delete config entry").addRequestMapping(ctx, configEntryDeleteRequest(entryID)))
	if err != nil {
		return err
	}

	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return fmt.Errorf("connecting to HA: %w", connErr)
	}
	defer func() { _ = ws.Close() }()

	plan := &configDeletePlan{entry: entry}
	reg, err := configEntryRegistries(ctx, ws)
	if err != nil {
		return err
	}
	plan.removal = reqmap.ConfigEntryRemoveCascade(reg, entry.EntryID)

	cc, ccErr := discoverOptionalCompanion(ctx, cfg, ws)
	if plan.refs, err = configDeleteReferences(ctx, entityRefSources{ws: ws, cc: cc, ccErr: ccErr}, plan); err != nil {
		return err
	}

	if !flagConfigConfirm {
		return configDeletePreview(plan).withPolicy(note).render(w)
	}

	data, err := client.DeleteConfigEntry(ctx, entryID)
	if err != nil {
		return fmt.Errorf("deleting config entry: %w", err)
	}
	return configDeleteReadback(ctx, ws, plan, data).render(w)
}

// configEntryRegistries reads the device and entity registries whole: an
// entity of the entry with no device goes too, so the walk is not by device.
func configEntryRegistries(ctx context.Context, ws *haapi.WSClient) (*reqmap.Registries, error) {
	devices, err := ws.DeviceRegistryList(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching device registry: %w", err)
	}
	entities, err := ws.EntityRegistryList(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching entity registry: %w", err)
	}
	reg := &reqmap.Registries{}
	for _, d := range devices {
		reg.Devices = append(reg.Devices, reqmap.RegistryDevice{
			ID: d.ID, ConfigEntries: d.ConfigEntries, ConfigEntryID: d.ConfigEntryID,
			ConfigSubentryID: d.ConfigSubentryID, ParentDeviceID: d.ParentDeviceID,
		})
	}
	for _, e := range entities {
		reg.Entities = append(reg.Entities, reqmap.RegistryEntity{
			EntityID: e.EntityID, DeviceID: e.DeviceID, ConfigEntryID: e.ConfigEntryID, ConfigSubentryID: e.ConfigSubentryID,
		})
	}
	return reg, nil
}

// configDeleteReferences is the reference search over the entities the delete
// removes (D-286, the search of D-284/D-285): a partial search refuses unless
// --allow-partial, a reference unless --force-refs.
func configDeleteReferences(ctx context.Context, src entityRefSources, plan *configDeletePlan) (entityRefs, error) {
	refs := searchEntityReferences(ctx, src, plan.removal.Entities)
	name := configEntryName(plan.entry)
	if refs.scope.partial() && !flagConfigDeleteAllowPartial {
		return refs, fmt.Errorf("%s could not be read, so this run cannot say that nothing references the entities "+
			"config entry %s takes with it; nothing was deleted. Re-run with --allow-partial to delete it over what "+
			"could be read: %s",
			strings.Join(refs.scope.unreadSources(), " and "), name, renameScopeDetail(refs.scope))
	}
	if flagConfigDeleteForceRefs {
		return refs, nil
	}
	var referenced []string
	for _, id := range plan.removal.Entities {
		if where := refs.hits[id]; len(where) > 0 {
			referenced = append(referenced, fmt.Sprintf("%s in %d place(s) (%s)", id, len(where), entDeleteFirst(where, 3)))
		}
	}
	if len(referenced) == 0 {
		return refs, nil
	}
	return refs, fmt.Errorf("config entry %s is not deleted: entities it removes are still referenced — %s. Deleting "+
		"it leaves them dangling; see 'hactl ref scan <entity_id>', or pass --force-refs",
		name, strings.Join(referenced, "; "))
}

// configEntryName is `01J… (template "Living room avg")`.
func configEntryName(e *configEntry) string {
	return fmt.Sprintf("%s (%s %q)", e.EntryID, e.Domain, e.Title)
}

// configEntryStateWords is the preview's state line: a loaded entry is
// unloaded first, so its entities stop the moment the delete runs.
func configEntryStateWords(e *configEntry) string {
	if e.State == "loaded" {
		return "loaded — warning: Home Assistant unloads it first, so its entities stop now, not at the next restart"
	}
	return e.State
}

func configDeletePreview(plan *configDeletePlan) *dryRunPlan {
	return dryRun("delete config entry").
		with("entry_id", plan.entry.EntryID).
		with("domain", plan.entry.Domain).
		with("title", plan.entry.Title).
		with("state", configEntryStateWords(plan.entry)).
		with("devices_removed", newCappedList(plan.removal.Devices)).
		with("entities_removed", newCappedList(plan.removal.Entities)).
		with("entities_detached", newCappedList(plan.removal.Detached)).
		with("references", entityRefSummary(plan.refs, len(plan.removal.Entities), "the delete takes no entity",
			"the entities listed as removed leave them dangling")).
		with("not_searched", plan.refs.notSearched()).
		with("undo", configDeleteUndo).
		withHint("use --confirm to delete the config entry")
}

// configDeleteReadback reads the registries back once after the delete and
// warns about anything the plan said would go and is still there. HA's own
// answer is carried, not echoed: `require_restart` keeps its name inside the
// result.
func configDeleteReadback(ctx context.Context, ws *haapi.WSClient, plan *configDeletePlan, answer []byte) *writeResult {
	res := done("delete config entry").
		with("entry_id", plan.entry.EntryID).
		with("domain", plan.entry.Domain).
		with("title", plan.entry.Title).
		with("devices_removed", newCappedList(plan.removal.Devices)).
		with("entities_removed", newCappedList(plan.removal.Entities)).
		with("entities_detached", newCappedList(plan.removal.Detached)).
		with("undo", configDeleteUndo).
		text("deleted config entry %q: %d device(s) and %d entities with it; %d entities detached",
			plan.entry.EntryID, len(plan.removal.Devices), len(plan.removal.Entities), len(plan.removal.Detached))
	var haAnswer struct {
		RequireRestart bool `json:"require_restart"`
	}
	if json.Unmarshal(answer, &haAnswer) == nil {
		res = res.with("require_restart", haAnswer.RequireRestart)
		if haAnswer.RequireRestart {
			res = res.warn("Home Assistant needs a restart to finish removing the entry")
		}
	}
	devices, derr := ws.DeviceRegistryList(ctx)
	ents, eerr := ws.EntityRegistryList(ctx)
	if derr != nil || eerr != nil {
		return res.warn("deleted, but the registries could not be read back: %v", errors.Join(derr, eerr))
	}
	for _, d := range devices {
		if slices.Contains(plan.removal.Devices, d.ID) {
			res = res.warn("device %s is still registered", d.ID)
		}
	}
	for _, e := range ents {
		switch {
		case slices.Contains(plan.removal.Entities, e.EntityID):
			res = res.warn("%s is still registered", e.EntityID)
		case slices.Contains(plan.removal.Detached, e.EntityID) && e.DeviceID != "":
			res = res.warn("%s is still on device %s", e.EntityID, e.DeviceID)
		}
	}
	return res
}
