package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
	"github.com/hemm-ems/hactl/internal/policy/request"
)

// The idle guard's default window (D-253, Jan 2026-11-26).
const deviceDeleteIdleDefault = "7d"

var (
	flagDeviceDeleteIdle         string
	flagDeviceDeleteIgnoreIdle   bool
	flagDeviceDeleteForceRefs    bool
	flagDeviceDeleteAllowPartial bool
)

var deviceDeleteCmd = &cobra.Command{
	Use:   "delete <device>",
	Short: "Remove a device and what Home Assistant removes with it (dry-run by default)",
	Long: "Remove a device from the registry the way the UI does: Home Assistant asks the device's " +
		"integration, then removes the device's child devices and its own entities, and detaches " +
		"entities of other integrations. The preview lists all of it. Refused when the integration " +
		"cannot remove single devices (the refusal names what can) — a ZHA device is removed through zha.remove " +
		"instead, with the same preview and checks; when a config file (companion) or a " +
		"dashboard references an entity it would take, unless --force-refs, and when that search could " +
		"not read everything, unless --allow-partial; and while the device is in use: any entity it " +
		"would take had a valid state within --idle (default 7d), or cannot be proven idle. " +
		"--ignore-idle skips that judgement. There is no undo. Use --confirm to apply.",
	Args: takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runDeviceDelete(cmd.Context(), cmd.OutOrStdout(), args[0], cmd.Flags().Changed("idle"))
	},
}

func init() {
	deviceDeleteCmd.Flags().BoolVar(&flagDeviceConfirm, "confirm", false, "actually remove the device (default is dry-run)")
	durationStringVar(deviceDeleteCmd.Flags(), &flagDeviceDeleteIdle, "idle", deviceDeleteIdleDefault,
		"refuse unless every entity the remove takes had no valid state for this long (e.g. 14d, at most 30d)")
	deviceDeleteCmd.Flags().BoolVar(&flagDeviceDeleteIgnoreIdle, "ignore-idle", false,
		"remove the device even though it is in use or cannot be proven idle")
	deviceDeleteCmd.Flags().BoolVar(&flagDeviceDeleteForceRefs, "force-refs", false,
		"remove the device even though config files or dashboards still reference an entity it takes (the references then dangle)")
	deviceDeleteCmd.Flags().BoolVar(&flagDeviceDeleteAllowPartial, "allow-partial", false,
		"remove even when the reference search could not read every config file and dashboard")
	deviceCmd.AddCommand(deviceDeleteCmd)
}

// deviceDeletePlan is everything the preview shows and the confirmed run
// checks against after the write.
type deviceDeletePlan struct {
	device   haapi.DeviceRegistryEntry
	devices  []haapi.DeviceRegistryEntry // the whole device registry, as read
	entry    *configEntry
	removal  reqmap.DeviceRemoval
	via      []string        // devices linked via this one; HA clears the link
	enabled  map[string]bool // the enabled entities among the registry's
	refs     entityRefs      // the reference search over removal.Entities (D-255)
	idleNote string
	// call is the integration's own removal service, for a device whose
	// config entry cannot let it go through the registry (D-290); nil for
	// config/device_registry/remove.
	call *deviceRemovalCall
}

// runDeviceDelete is #197. Every refusal HA would give that hactl can know
// beforehand is given in the preview, by the same code the confirmed run
// runs (H-2): an unknown device, an integration without a removal hook
// (D-251), the idle guard (D-253) and the policy plan (D-252). The one
// refusal nobody can foresee is the integration's own veto, which reaches
// the caller verbatim. A reference to an entity the remove takes refuses it
// too (D-255), between the integration and the idle guard.
func runDeviceDelete(ctx context.Context, w io.Writer, ref string, idleSet bool) error {
	var window time.Duration
	switch {
	case flagDeviceDeleteIgnoreIdle && idleSet:
		return errors.New("--idle and --ignore-idle contradict each other: pass one, or neither for the 7d default")
	case !flagDeviceDeleteIgnoreIdle:
		d, err := parseIdleWindow(flagDeviceDeleteIdle)
		if err != nil {
			return err
		}
		window = d
	}

	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return fmt.Errorf("connecting to HA: %w", connErr)
	}
	defer func() { _ = ws.Close() }()
	client := sessionOf(ctx).restFor(cfg)

	plan, err := planDeviceDelete(ctx, ws, ref)
	if err != nil {
		return err
	}

	// The config entry is read before the policy, because it says which
	// request removes the device — HA's registry remove, or the
	// integration's own service (D-290) — and that request is the plan. Its
	// refusals still come after the policy's: a profile that refuses the
	// remove refuses it whatever the integration would say.
	entry, entryErr := lookupDeviceEntry(ctx, client, plan.device)
	var callErr error
	if entryErr == nil && !entry.SupportsRemoveDevice {
		if svc, ok := deviceRemovalServices[entry.Domain]; ok {
			plan.call, callErr = svc.build(plan, entry)
		}
	}
	wp := newWritePlan("delete device")
	if plan.call != nil {
		// The service call's own mapping: control service:<d>.<s> and, for
		// zha.remove, the device delete it is (D-291).
		wp.addServiceCall(ctx, plan.call.domain, plan.call.service, plan.call.data)
	} else {
		wp.addRequestMapping(ctx, deviceRemoveRequest(plan.device.ID))
	}
	note, err := checkWritePlan(ctx, w, !flagDeviceConfirm, wp)
	if err != nil {
		return err
	}
	if plan.entry, err = deviceRemovable(plan, entry, entryErr, callErr); err != nil {
		return err
	}

	// References before the idle guard (D-255): the search reads the
	// companion and the dashboards, the guard the recorder per entity — and a
	// device that cannot be removed has been refused already, so nobody is
	// sent to fix references for a remove that cannot happen.
	cc, ccErr := discoverOptionalCompanion(ctx, cfg, ws)
	if plan.refs, err = deviceDeleteReferences(ctx, entityRefSources{ws: ws, cc: cc, ccErr: ccErr}, plan); err != nil {
		return err
	}

	plan.idleNote = "skipped (--ignore-idle)"
	if !flagDeviceDeleteIgnoreIdle {
		if plan.idleNote, err = guardDeviceIdle(ctx, client, plan, window); err != nil {
			return err
		}
	}

	if !flagDeviceConfirm {
		return deviceDeletePreview(plan).withPolicy(note).render(w)
	}

	if plan.call != nil {
		return runDeviceRemovalCall(ctx, w, client, ws, plan)
	}
	if err := ws.DeviceRegistryRemove(ctx, plan.device.ID); err != nil {
		var apiErr *haapi.APIError
		if errors.As(err, &apiErr) {
			return fmt.Errorf("home assistant refused to remove device %q (%s): %s — nothing was removed",
				deviceUserFacingName(plan.device), plan.device.ID, apiErr.Message)
		}
		return fmt.Errorf("removing device: %w", err)
	}
	return deviceDeleteReadback(ctx, ws, plan).render(w)
}

// deviceRemoveRequest is the websocket message `device delete` sends
// (haapi.WSClient.DeviceRegistryRemove).
func deviceRemoveRequest(deviceID string) request.Request {
	return request.Request{
		Transport: request.WS,
		Type:      "config/device_registry/remove",
		Params:    map[string]any{"device_id": deviceID},
	}
}

// parseIdleWindow reads --idle: --dead's window and cap, under its own name.
func parseIdleWindow(raw string) (time.Duration, error) {
	d, err := parseDeadWindow(raw)
	if err != nil {
		return 0, errors.New(strings.Replace(err.Error(), "--dead", "--idle", 2))
	}
	return d, nil
}

// planDeviceDelete resolves the device and computes the cascade from the
// registries.
func planDeviceDelete(ctx context.Context, ws *haapi.WSClient, ref string) (*deviceDeletePlan, error) {
	rc, err := fetchDeviceRegistryContext(ctx, ws)
	if err != nil {
		return nil, err
	}
	device, err := resolveDevice(rc.Devices(), ref)
	if err != nil {
		return nil, err
	}
	plan := &deviceDeletePlan{device: device, devices: rc.Devices(), enabled: map[string]bool{}}
	for _, d := range rc.Devices() {
		for _, e := range rc.EntitiesOfDevice(d.ID) {
			if e.DisabledBy == "" {
				plan.enabled[e.EntityID] = true
			}
		}
	}
	plan.removal = reqmap.DeviceRemoveCascade(deviceRemoveRegistries(rc), device.ID)
	for _, d := range rc.Devices() {
		if d.ViaDeviceID == device.ID && !slices.Contains(plan.removal.Devices, d.ID) {
			plan.via = append(plan.via, d.ID)
		}
	}
	return plan, nil
}

// lookupDeviceEntry finds the device's config entry, refusing in HA's words
// when there is none.
func lookupDeviceEntry(ctx context.Context, client *haapi.Client, device haapi.DeviceRegistryEntry) (*configEntry, error) {
	name := deviceUserFacingName(device)
	if device.ConfigEntryID == "" {
		return nil, fmt.Errorf("device %q (%s) names no config entry; Home Assistant answers %q for it", name, device.ID, "Unknown config entry")
	}
	entry, err := resolveConfigEntry(ctx, client, device.ConfigEntryID)
	if err != nil {
		return nil, fmt.Errorf("device %q (%s): its config entry %s is not in Home Assistant's list, which answers %q: %w",
			name, device.ID, device.ConfigEntryID, "Unknown config entry", err)
	}
	return entry, nil
}

// deviceRemovable is the capability refusal (D-251, D-290): an entry that
// could not be found; an integration without a removal hook and without a
// wired removal service, refused in HA's words and naming what can remove
// the device; and a wired service that cannot take this device (callErr).
func deviceRemovable(plan *deviceDeletePlan, entry *configEntry, entryErr, callErr error) (*configEntry, error) {
	switch {
	case entryErr != nil:
		return nil, entryErr
	case entry.SupportsRemoveDevice || plan.call != nil:
		return entry, nil
	case callErr != nil:
		return nil, callErr
	}
	return nil, fmt.Errorf("device %q (%s) cannot be removed on its own: its integration, %s, has no device removal "+
		"(Home Assistant answers %q).\n%s",
		deviceUserFacingName(plan.device), plan.device.ID, entry.Domain, "Config entry does not support device removal", deviceRemoveAlternative(entry))
}

// deviceRemoveAlternative names what removes a device whose integration
// cannot remove single devices (R3 §2.2, D-251), and, for an integration
// known to have its own removal that `device delete` does not send yet, what
// that removal is (D-290). A ZHA device never reaches here: zha.remove is
// wired (deviceRemovalServices).
func deviceRemoveAlternative(entry *configEntry) string {
	if alt, ok := deviceRemovalUnwired[entry.Domain]; ok {
		return alt
	}
	if entry.Domain == "esphome" {
		return fmt.Sprintf("An ESPHome node is its own config entry: remove it with `hactl config delete %s`.", entry.EntryID)
	}
	return fmt.Sprintf("Remove the whole integration with `hactl config delete %s` (every device and entity it owns goes with it), "+
		"or use %s's own settings in the Home Assistant UI.", entry.EntryID, entry.Domain)
}

// deviceRemoveRegistries hands the registries this command read to the
// cascade the policy row computes, so preview and plan agree by construction.
//
// The rows go across whole, as haapi decoded them (D-390): the cascade reads
// ConfigEntryID, ConfigSubentryID and ParentDeviceID of a device and the
// device and entry of an entity, and a copy narrowed to those fields is the
// hand conversion D-390 deleted — one more place for a field the cascade
// starts reading to be left out. ConfigEntries on these rows is the raw
// deprecated list haapi decoded from config/device_registry/list, NOT the
// DeviceConfigEntries read the policy's own fetcher (enforce/hafetch.go)
// overwrites it with and whose completeness it reports. That is safe only
// because reqmap.DeviceRemoveCascade never reads the list (it keys on
// ConfigEntryID and ConfigSubentryID); ConfigEntryRemoveCascade does, as its
// pre-2026.10 fallback — hand it these rows and the difference matters.
func deviceRemoveRegistries(rc *registryContext) *reqmap.Registries {
	reg := &reqmap.Registries{Devices: rc.Devices()}
	// Only an entity on a device can go with one: walk the devices, in the
	// registry's order, and each one's entities.
	for _, d := range rc.Devices() {
		reg.Entities = append(reg.Entities, rc.EntitiesOfDevice(d.ID)...)
	}
	return reg
}

// guardDeviceIdle is D-253: every enabled entity with a state that the remove
// takes is judged over the window by D-238's rule. One in use, or one the
// recorder cannot answer for, refuses the remove. It answers the preview's
// idle_check line.
func guardDeviceIdle(ctx context.Context, client deviceIdleClient, plan *deviceDeletePlan, window time.Duration) (string, error) {
	states, err := statesByEntityID(ctx, client, "device delete")
	if err != nil {
		return "", err
	}
	var judged []entityState
	for _, id := range plan.removal.Entities {
		if s, ok := states[id]; ok && plan.enabled[id] {
			judged = append(judged, s)
		}
	}
	span := formatIdleWindow(window)
	if len(judged) == 0 {
		return "passed: no enabled entity with a state to judge", nil
	}
	verdicts, err := judgeDead(ctx, client, judged, time.Now(), deadOpts{window: window}) // one device: not capped (D-271)
	if err != nil {
		return "", errors.New(strings.Replace(err.Error(), "--dead", "device delete", 1))
	}
	var busy []string
	for _, s := range judged {
		v, decided := verdicts[s.EntityID]
		switch {
		case !decided:
			busy = append(busy, fmt.Sprintf("%s had a valid state within %s", s.EntityID, span))
		case !v.dead:
			busy = append(busy, fmt.Sprintf("%s cannot be proven idle (%s)", s.EntityID, v.reason))
		}
	}
	if len(busy) > 0 {
		return "", fmt.Errorf("device %q (%s) is in use, so it is not removed: %s.\n"+
			"Check what still uses it; to judge another window pass --idle <dur>, to remove it anyway --ignore-idle",
			deviceUserFacingName(plan.device), plan.device.ID, strings.Join(busy, "; "))
	}
	return fmt.Sprintf("passed: %d entities without a valid state for %s", len(judged), span), nil
}

// deviceIdleClient is what the idle guard reads: the states and the
// recorder (*haapi.Client).
type deviceIdleClient interface {
	deadHistory
	GetStates(ctx context.Context) ([]byte, error)
}

// formatIdleWindow prints a window the way it was most likely typed.
func formatIdleWindow(d time.Duration) string {
	if d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	}
	return d.String()
}

// deviceDeleteReferences searches for every entity the remove takes — never a
// detached one, which stays registered — and refuses a partial search unless
// --allow-partial and any reference unless --force-refs (D-255, the rules of
// `ent delete`'s D-248). One device is one write, so a reference refuses the
// whole remove.
func deviceDeleteReferences(ctx context.Context, src entityRefSources, plan *deviceDeletePlan) (entityRefs, error) {
	refs := searchEntityReferences(ctx, src, plan.removal.Entities)
	name := deviceUserFacingName(plan.device)
	if refs.scope.partial() && !flagDeviceDeleteAllowPartial {
		return refs, fmt.Errorf("%s could not be read, so this run cannot say that nothing references the entities "+
			"device %q (%s) takes with it; nothing was removed. Re-run with --allow-partial to remove it over what "+
			"could be read: %s",
			strings.Join(refs.scope.unreadSources(), " and "), name, plan.device.ID, renameScopeDetail(refs.scope))
	}
	if flagDeviceDeleteForceRefs {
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
	return refs, fmt.Errorf("device %q (%s) is not removed: entities it takes are still referenced — %s. Removing "+
		"it leaves them dangling; see 'hactl ref scan <entity_id>', or pass --force-refs",
		name, plan.device.ID, strings.Join(referenced, "; "))
}

func deviceDeletePreview(plan *deviceDeletePlan) *dryRunPlan {
	return dryRun("delete device").
		with("device_id", plan.device.ID).
		withIf(deviceUserFacingName(plan.device) != "", "device_name", deviceUserFacingName(plan.device)).
		with("integration", plan.entry.Domain).
		with("config_entry", plan.entry.EntryID).
		with("devices_removed", nonNil(plan.removal.Devices)).
		with("entities_removed", nonNil(plan.removal.Entities)).
		with("entities_detached", nonNil(plan.removal.Detached)).
		with("via_unlinked", nonNil(plan.via)).
		with("references", entityRefSummary(plan.refs, len(plan.removal.Entities), "the remove takes no entity",
			"the entities listed as removed leave them dangling")).
		with("not_searched", plan.refs.notSearched()).
		with("idle_check", plan.idleNote).
		withIf(plan.call != nil, "removal", plan.call.describe()).
		with("undo", deviceDeleteUndo(plan)).
		withHint("use --confirm to remove the device")
}

// deviceDeleteUndo is the preview's undo line: the registry's tombstone for
// config/device_registry/remove (D-254), the removal service's own for a
// routed device (D-290).
func deviceDeleteUndo(plan *deviceDeletePlan) string {
	if plan.call != nil {
		return plan.call.undo
	}
	return "none: Home Assistant keeps a tombstone, so the device comes back if the integration reports it again"
}

// deviceDeleteReadback is D-254: both registries are read back (HA finishes
// the cascade before it answers) and anything still there is a warning.
func deviceDeleteReadback(ctx context.Context, ws *haapi.WSClient, plan *deviceDeletePlan) *writeResult {
	res := deviceDeleteResult(plan).
		text("removed device %s (%s): %d device(s), %d entities with it; %d entities detached",
			deviceUserFacingName(plan.device), plan.device.ID, len(plan.removal.Devices), len(plan.removal.Entities), len(plan.removal.Detached))
	devices, derr := ws.DeviceRegistryList(ctx)
	ents, eerr := ws.EntityRegistryList(ctx)
	if derr != nil || eerr != nil {
		return res.warn("removed, but the registries could not be read back: %v", errors.Join(derr, eerr))
	}
	return deviceDeleteLeftovers(res, plan, devices, ents)
}

// deviceDeleteResult is the result's details, shared by both removals.
func deviceDeleteResult(plan *deviceDeletePlan) *writeResult {
	return done("delete device").
		with("device_id", plan.device.ID).
		withIf(deviceUserFacingName(plan.device) != "", "device_name", deviceUserFacingName(plan.device)).
		with("devices_removed", nonNil(plan.removal.Devices)).
		with("entities_removed", nonNil(plan.removal.Entities)).
		with("entities_detached", nonNil(plan.removal.Detached))
}

// deviceDeleteLeftovers warns about everything the registries still hold
// that the remove should have taken or detached (D-254).
func deviceDeleteLeftovers(res *writeResult, plan *deviceDeletePlan, devices []haapi.DeviceRegistryEntry, ents []haapi.EntityRegistryEntry) *writeResult {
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
