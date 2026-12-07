package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
)

var (
	flagDevicePattern     string
	flagDeviceName        string
	flagDeviceArea        string
	flagDeviceLabel       string
	flagDeviceRemoveLabel []string
	flagDeviceAreaClear   bool
)

var flagDeviceConfirm bool

var deviceCmd = family(&cobra.Command{
	Use:   "device",
	Short: "Browse, inspect, place, label and delete devices",
	Long:  "List and inspect Home Assistant devices, and assign their area or labels.",
})

var deviceSetAreaCmd = &cobra.Command{
	Use:   "set-area <device> [area]",
	Short: "Place a device in an area, or clear it (dry-run by default)",
	Long: "Assign a device to an area; the device may be given by ID or name, the area by name or ID. " +
		"Every entity of the device without its own area_id inherits the device's area (H-8), so this " +
		"is the one-command way to move a whole device. Use --clear to remove the device's area instead " +
		"of setting one — pass exactly one of <area> or --clear. Use --confirm to apply.",
	Args: takesBetween(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		var area string
		if len(args) > 1 {
			area = args[1]
		}
		return runDeviceSetArea(cmd.Context(), cmd.OutOrStdout(), args[0], area)
	},
}

var deviceSetLabelCmd = &cobra.Command{
	Use:   "set-label <device> [label...]",
	Short: "Add or remove label(s) on a device (dry-run by default)",
	Long: "Merge one or more labels (by name or ID) into a device's labels; the device may be given " +
		"by ID or name. Use --remove <label> (repeatable) to take a label back off instead; it may " +
		"combine with positional labels to add and remove in the same write, but a label cannot be " +
		"named in both. Use --confirm to apply.",
	Args: takesAtLeast(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runDeviceSetLabel(cmd.Context(), cmd.OutOrStdout(), args[0], args[1:])
	},
}

var deviceLsCmd = &cobra.Command{
	Use:   "ls",
	Args:  takesNone(),
	Short: "List devices",
	Long:  "Show devices from the Home Assistant device registry, with entity counts.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runDeviceLs(cmd, cmd.OutOrStdout())
	},
}

var deviceShowCmd = &cobra.Command{
	Use:   "show <device>",
	Short: "Show device profile",
	Long:  "Display one device with its area, labels, and registered entities. The device argument may be an ID or name.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runDeviceShow(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

func init() {
	deviceLsCmd.Flags().StringVar(&flagDevicePattern, "pattern", "", "filter by device ID/name (substring or glob)")
	deviceLsCmd.Flags().StringVar(&flagDeviceName, "name", "", "filter by device name substring")
	deviceLsCmd.Flags().StringVar(&flagDeviceArea, "area", "", "filter by area/room name or ID substring")
	deviceLsCmd.Flags().StringVar(&flagDeviceLabel, "label", "", "filter by label name or ID substring")
	deviceLsCmd.Flags().Var(&flagDeviceDead, "dead", "show only devices whose entities had no valid state for this long, plus undecided ones (e.g. 7d, at most 30d)")
	deviceSetAreaCmd.Flags().BoolVar(&flagDeviceConfirm, "confirm", false, "actually set the area (default is dry-run)")
	deviceSetAreaCmd.Flags().BoolVar(&flagDeviceAreaClear, "clear", false, "remove the device's area instead of setting one")
	deviceSetLabelCmd.Flags().BoolVar(&flagDeviceConfirm, "confirm", false, "actually set the labels (default is dry-run)")
	deviceSetLabelCmd.Flags().StringArrayVar(&flagDeviceRemoveLabel, "remove", nil,
		"remove this label from the device instead of adding it (repeatable; use 'label ls' to see available labels)")
	deviceCmd.AddCommand(deviceLsCmd, deviceShowCmd, deviceSetAreaCmd, deviceSetLabelCmd)
	rootCmd.AddCommand(deviceCmd)
}

// runDeviceSetArea mirrors runEntSetArea one registry over: resolve the area
// and the device before planning anything, so the dry run fails exactly where
// --confirm would (H-2). The write is DeviceRegistryUpdate — per its doc
// comment the only way to place an existing device into an area.
//
// --clear is finding #81 / H-27: `set-area` could set a device's area but had
// no way to remove one short of `area delete`, which strips the area from
// EVERY device, entity and area instance-wide. See validateAreaTarget and
// clearAreaWireValue in ent.go, which this shares — including the probe that
// established Home Assistant accepts `area_id: null` on the device registry too.
func runDeviceSetArea(ctx context.Context, w io.Writer, deviceRef, area string) error {
	if err := validateAreaTarget(area, flagDeviceAreaClear); err != nil {
		return err
	}

	cfg, err := config.Load(flagDir)
	if err != nil {
		return err
	}

	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return fmt.Errorf("connecting to HA: %w", connErr)
	}
	defer func() { _ = ws.Close() }()

	areas, err := ws.AreaRegistryList(ctx)
	if err != nil {
		return fmt.Errorf("fetching areas: %w", err)
	}
	var areaEntry haapi.AreaEntry
	if !flagDeviceAreaClear {
		var ok bool
		areaEntry, ok = resolveAreaEntry(areas, area)
		if !ok {
			return areaMiss(areas, area)
		}
	}

	devices, err := ws.DeviceRegistryList(ctx)
	if err != nil {
		return fmt.Errorf("fetching device registry: %w", err)
	}
	// H-17: device ls/show print the ID and the name — both resolve here.
	device, err := resolveDevice(devices, deviceRef)
	if err != nil {
		return err
	}

	// The plan (H-29): the device's area_id field, for a set and a --clear
	// alike. Entities inheriting the device's area are not written.
	action := "set device area"
	if flagDeviceAreaClear {
		action = "clear device area"
	}
	note, err := checkWritePlan(w, !flagDeviceConfirm, newWritePlan(action).add(policy.Edit, policy.KindDevice, device.ID, "registry/area_id").
		addRegistryReach(ctx, enforce.RegistryChange{DeviceID: device.ID, AreaSet: true, AreaID: areaEntry.AreaID}))
	if err != nil {
		return err
	}

	if !flagDeviceConfirm {
		if flagDeviceAreaClear {
			return dryRunDeviceClearAreaSummary(device, areas).withPolicy(note).render(w)
		}
		return dryRunDeviceSetAreaSummary(device, areaEntry, areas).withPolicy(note).render(w)
	}

	if err := ws.DeviceRegistryUpdate(ctx, device.ID,
		map[string]any{"area_id": clearAreaWireValue(flagDeviceAreaClear, areaEntry.AreaID)}); err != nil {
		return fmt.Errorf("updating device area: %w", err)
	}

	if flagDeviceAreaClear {
		return done("clear device area").
			with("device_id", device.ID).
			withIf(deviceUserFacingName(device) != "", "device_name", deviceUserFacingName(device)).
			with("area_id", nil).
			with("area_name", nil).
			text("%s: area cleared", device.ID).
			render(w)
	}
	return done("set device area").
		with("device_id", device.ID).
		withIf(deviceUserFacingName(device) != "", "device_name", deviceUserFacingName(device)).
		with("area_id", areaEntry.AreaID).
		with("area_name", areaEntry.Name).
		text("%s: area set to %s", device.ID, areaEntry.AreaID).
		render(w)
}

func dryRunDeviceSetAreaSummary(device haapi.DeviceRegistryEntry, area haapi.AreaEntry, areas []haapi.AreaEntry) *dryRunPlan {
	currentArea := device.AreaID
	for _, a := range areas {
		if a.AreaID == device.AreaID {
			currentArea = fmt.Sprintf("%s (%s)", a.Name, a.AreaID)
			break
		}
	}
	return dryRun("set device area").
		with("device_id", device.ID).
		withIf(deviceUserFacingName(device) != "", "device_name", deviceUserFacingName(device)).
		withIf(currentArea != "", "current_area", currentArea).
		with("new_area", fmt.Sprintf("%s (%s)", area.Name, area.AreaID)).
		withAreaChange(areas, device.AreaID, &area).
		withHint("use --confirm to apply (entities without an own area_id inherit the device's area)")
}

// dryRunDeviceClearAreaSummary mirrors dryRunEntClearAreaSummary one registry
// over.
func dryRunDeviceClearAreaSummary(device haapi.DeviceRegistryEntry, areas []haapi.AreaEntry) *dryRunPlan {
	currentArea := device.AreaID
	for _, a := range areas {
		if a.AreaID == device.AreaID {
			currentArea = fmt.Sprintf("%s (%s)", a.Name, a.AreaID)
			break
		}
	}
	return dryRun("clear device area").
		with("device_id", device.ID).
		withIf(deviceUserFacingName(device) != "", "device_name", deviceUserFacingName(device)).
		withIf(currentArea != "", "current_area", currentArea).
		with("new_area", nil).
		withAreaChange(areas, device.AreaID, nil).
		withHint("use --confirm to apply (entities without an own area_id keep inheriting whatever the device's area becomes)")
}

// runDeviceSetLabel mirrors runEntSetLabel: labels resolve by name or ID and
// merge into the device's existing set, deduplicated. --remove is finding
// #81 / H-27 — see the doc comment on runEntSetLabel.
func runDeviceSetLabel(ctx context.Context, w io.Writer, deviceRef string, labels []string) error {
	if len(labels) == 0 && len(flagDeviceRemoveLabel) == 0 {
		return errors.New("no labels given: pass one or more labels to add, or --remove <label> to take one off " +
			"(use 'label ls' to see available labels)")
	}

	cfg, err := config.Load(flagDir)
	if err != nil {
		return err
	}

	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return fmt.Errorf("connecting to HA: %w", connErr)
	}
	defer func() { _ = ws.Close() }()

	existingLabels, err := ws.LabelRegistryList(ctx)
	if err != nil {
		return fmt.Errorf("fetching labels: %w", err)
	}
	index := labelIndex(existingLabels)

	toAdd, err := resolveLabelRefs(index, labels)
	if err != nil {
		return err
	}
	toRemove, err := resolveLabelRefs(index, flagDeviceRemoveLabel)
	if err != nil {
		return err
	}
	if overlapErr := refuseAddRemoveOverlap(toAdd, toRemove); overlapErr != nil {
		return overlapErr
	}

	devices, err := ws.DeviceRegistryList(ctx)
	if err != nil {
		return fmt.Errorf("fetching device registry: %w", err)
	}
	device, err := resolveDevice(devices, deviceRef)
	if err != nil {
		return err
	}
	final, removed := applyLabelDelta(device.Labels, toAdd, toRemove)

	// The plan (H-29): the device's labels field (--remove writes it too).
	plan := newWritePlan("set device labels").add(policy.Edit, policy.KindDevice, device.ID, "registry/labels").
		addRegistryReach(ctx, enforce.RegistryChange{DeviceID: device.ID, Labels: &final})
	note, err := checkWritePlan(w, !flagDeviceConfirm, plan)
	if err != nil {
		return err
	}

	if !flagDeviceConfirm {
		// Slices, not their %v rendering, so --json carries real arrays.
		return dryRun("set device labels").
			with("device_id", device.ID).
			withIf(deviceUserFacingName(device) != "", "device_name", deviceUserFacingName(device)).
			with("current_labels", nonNil(device.Labels)).
			with("new_labels", nonNil(final)).
			withJSONOnly("current_label_ids", nonNil(device.Labels)).
			withJSONOnly("new_label_ids", nonNil(final)).
			withIf(len(removed) > 0, "removed_labels", removed).
			withPolicy(note).
			render(w)
	}

	// An empty `final` clears every label here exactly as it does on the entity
	// registry — probed 2026-08-01 by TestClearWiresEmptyLabels/device, which
	// asks the device registry its own question rather than inferring it from
	// the entity one.
	if err := ws.DeviceRegistryUpdate(ctx, device.ID, map[string]any{"labels": final}); err != nil {
		return fmt.Errorf("updating device labels: %w", err)
	}

	// Slices, not their %v rendering, so --json carries real arrays — the same
	// reason the preview above does it.
	return done("set device labels").
		with("device_id", device.ID).
		withIf(deviceUserFacingName(device) != "", "device_name", deviceUserFacingName(device)).
		with("labels", nonNil(final)).
		with("label_ids", nonNil(final)).
		with("label_names", index.namesOf(final)).
		withIf(len(removed) > 0, "removed_labels", removed).
		text("%s: labels set to %v", device.ID, final).
		render(w)
}

type deviceRegistryContext struct {
	devices    []haapi.DeviceRegistryEntry
	areaByID   map[string]haapi.AreaEntry
	labelByID  map[string]haapi.LabelEntry
	entityByID map[string][]haapi.EntityRegistryEntry
	deviceByID map[string]haapi.DeviceRegistryEntry
}

func runDeviceLs(cmd *cobra.Command, w io.Writer) error {
	ctx := cmd.Context()
	cfg, err := config.Load(flagDir)
	if err != nil {
		return err
	}

	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return fmt.Errorf("connecting to HA: %w", connErr)
	}
	defer func() { _ = ws.Close() }()

	rc, err := fetchDeviceRegistryContext(ctx, ws)
	if err != nil {
		return err
	}

	devices := filterDevices(rc.devices, rc)
	var verdicts map[string]deadVerdict
	if flagDeviceDead.set() && len(devices) > 0 {
		devices, verdicts, err = filterDevicesByDead(ctx, cfg, rc, devices)
		if err != nil {
			return err
		}
	}
	if len(devices) == 0 {
		return emptyListing(cmd, w, "devices", len(rc.devices))
	}

	sort.Slice(devices, func(i, j int) bool {
		return strings.ToLower(deviceUserFacingName(devices[i])) < strings.ToLower(deviceUserFacingName(devices[j]))
	})

	tbl := &format.Table{
		Headers: []string{"device_id", "name", "area", "labels", "entities", "manufacturer", "model"},
		Rows:    make([][]string, len(devices)),
	}
	for i, d := range devices {
		tbl.Rows[i] = []string{
			d.ID,
			deviceUserFacingName(d),
			deviceAreaName(d, rc),
			deviceLabelNames(d, rc),
			strconv.Itoa(len(rc.entityByID[d.ID])),
			d.Manufacturer,
			d.Model,
		}
		// The canonical keys (D-386), JSON-only beside the columns they retire.
		labelIDs, labelNames := deviceLabelKeys(d, rc)
		setAreaLabelKeys(tbl, i, d.AreaID, deviceAreaName(d, rc), labelIDs, labelNames)
		tbl.SetMachine(i, "entity_count", len(rc.entityByID[d.ID]))
	}
	if verdicts != nil {
		addDeadColumns(tbl, func(i int) deadVerdict { return verdicts[devices[i].ID] })
	}

	return tbl.Render(w, format.RenderOpts{
		Top:      topRows(),
		Full:     flagFull,
		JSON:     flagJSON,
		Compact:  true,
		MoreHint: "use --full, --top N, --pattern, --area, or --label to see more",
	})
}

func runDeviceShow(ctx context.Context, w io.Writer, deviceRef string) error {
	cfg, err := config.Load(flagDir)
	if err != nil {
		return err
	}

	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return fmt.Errorf("connecting to HA: %w", connErr)
	}
	defer func() { _ = ws.Close() }()

	rc, err := fetchDeviceRegistryContext(ctx, ws)
	if err != nil {
		return err
	}

	device, err := resolveDevice(rc.devices, deviceRef)
	if err != nil {
		return err
	}

	entities := append([]haapi.EntityRegistryEntry(nil), rc.entityByID[device.ID]...)
	sort.Slice(entities, func(i, j int) bool {
		return entities[i].EntityID < entities[j].EntityID
	})

	if flagJSON {
		result := map[string]any{
			"device_id":    device.ID,
			"name":         device.Name,
			"area":         deviceAreaName(device, rc),
			"area_id":      device.AreaID,
			"labels":       deviceLabelNameList(device, rc),
			"entity_count": len(entities),
			"manufacturer": device.Manufacturer,
			"model":        device.Model,
			"sw_version":   device.SWVersion,
			"identifiers":  nonNilIdentifiers(device.Identifiers),
			"entities":     deviceEntityRows(entities, rc),
		}
		// The canonical keys (D-386); `area` and `labels` are deprecated.
		result["area_name"] = deviceAreaName(device, rc)
		result["label_ids"], result["label_names"] = deviceLabelKeys(device, rc)
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}

	_, _ = fmt.Fprintf(w, "device_id: %s\n", device.ID)
	_, _ = fmt.Fprintf(w, "name: %s\n", device.Name)
	_, _ = fmt.Fprintf(w, "area: %s\n", deviceAreaName(device, rc))
	_, _ = fmt.Fprintf(w, "labels: %s\n", deviceLabelNames(device, rc))
	if device.Manufacturer != "" {
		_, _ = fmt.Fprintf(w, "manufacturer: %s\n", device.Manufacturer)
	}
	if device.Model != "" {
		_, _ = fmt.Fprintf(w, "model: %s\n", device.Model)
	}
	if device.SWVersion != "" {
		_, _ = fmt.Fprintf(w, "sw_version: %s\n", device.SWVersion)
	}
	// The integration's own names for the device (D-293): a ZHA device's
	// IEEE address is the one zha.remove takes.
	_, _ = fmt.Fprintf(w, "identifiers: %s\n", formatIdentifiers(device.Identifiers))
	_, _ = fmt.Fprintf(w, "entities: %d\n", len(entities))

	if len(entities) == 0 {
		return nil
	}
	_, _ = fmt.Fprintln(w)

	tbl := &format.Table{
		Headers: []string{"entity_id", "name", "area", "labels", "platform"},
		Rows:    deviceEntityRows(entities, rc),
	}
	return tbl.Render(w, format.RenderOpts{
		Top:      topRows(),
		Full:     flagFull,
		JSON:     false,
		Compact:  true,
		MoreHint: "use --full or --top N to see more entities",
	})
}

// nonNilIdentifiers renders a device without identifiers as [], not null.
func nonNilIdentifiers(ids [][]string) [][]string {
	if ids == nil {
		return [][]string{}
	}
	return ids
}

func fetchDeviceRegistryContext(ctx context.Context, ws *haapi.WSClient) (*deviceRegistryContext, error) {
	devices, err := ws.DeviceRegistryList(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching device registry: %w", err)
	}
	entities, err := ws.EntityRegistryList(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching entity registry: %w", err)
	}
	areas, err := ws.AreaRegistryList(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching areas: %w", err)
	}
	labels, err := ws.LabelRegistryList(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching labels: %w", err)
	}

	rc := &deviceRegistryContext{
		devices:    devices,
		areaByID:   make(map[string]haapi.AreaEntry, len(areas)),
		labelByID:  make(map[string]haapi.LabelEntry, len(labels)),
		entityByID: make(map[string][]haapi.EntityRegistryEntry),
		deviceByID: make(map[string]haapi.DeviceRegistryEntry, len(devices)),
	}
	for _, area := range areas {
		rc.areaByID[area.AreaID] = area
	}
	for _, label := range labels {
		rc.labelByID[label.LabelID] = label
	}
	for _, entity := range entities {
		if entity.DeviceID == "" {
			continue
		}
		rc.entityByID[entity.DeviceID] = append(rc.entityByID[entity.DeviceID], entity)
	}
	for _, d := range devices {
		rc.deviceByID[d.ID] = d
	}
	return rc, nil
}

func filterDevices(devices []haapi.DeviceRegistryEntry, rc *deviceRegistryContext) []haapi.DeviceRegistryEntry {
	result := make([]haapi.DeviceRegistryEntry, 0, len(devices))
	for _, d := range devices {
		if flagDevicePattern != "" && !deviceMatchesPattern(d, flagDevicePattern) {
			continue
		}
		if flagDeviceName != "" && !deviceMatchesName(d, flagDeviceName) {
			continue
		}
		if flagDeviceArea != "" && !containsFold(d.AreaID, flagDeviceArea) && !containsFold(deviceAreaName(d, rc), flagDeviceArea) {
			continue
		}
		if flagDeviceLabel != "" && !deviceHasLabel(d, rc, flagDeviceLabel) {
			continue
		}
		result = append(result, d)
	}
	return result
}

// deviceMatchesPattern matches the device id or its user-facing name,
// case-insensitively like every other filter on this command (matchPattern
// handles the folding).
//
// The name checked is deviceUserFacingName, not the raw Name: `--name` has
// honoured name_by_user since issue #72, and a --pattern that did not would be
// the same defect one flag over.
func deviceMatchesPattern(d haapi.DeviceRegistryEntry, pattern string) bool {
	return matchPattern(d.ID, pattern) || matchPattern(d.NameByUser, pattern) || matchPattern(d.Name, pattern)
}

// deviceHasLabel matches via the same matchingLabelIDs substring rule ent.go's
// filterEntitiesByLabel uses (see its doc comment in label.go), so `device ls
// --label` and `ent ls --label` agree with each other.
func deviceHasLabel(d haapi.DeviceRegistryEntry, rc *deviceRegistryContext, label string) bool {
	matchIDs := matchingLabelIDs(rc.labelByID, label)
	if len(matchIDs) == 0 {
		return false
	}
	for _, id := range d.Labels {
		if matchIDs[id] {
			return true
		}
	}
	return false
}

// errNoDeviceGiven is what resolveDevice answers a blank reference with.
var errNoDeviceGiven = errors.New("no device given (use 'device ls' to see available devices)")

func resolveDevice(devices []haapi.DeviceRegistryEntry, ref string) (haapi.DeviceRegistryEntry, error) {
	// A blank reference matches nothing. HA leaves a device's registry `name`
	// empty in ordinary cases (a user-renamed device carries the override in
	// name_by_user), so the exact-match pass below matched `""` and answered
	// `device show ''` with an arbitrary real device. The H-22 contract refuses
	// the empty string at the CLI boundary; this refuses it where the wrong
	// match was made. `resolveRegistryTarget` has had the same guard since it
	// was written — this resolver is the one that never got it.
	if strings.TrimSpace(ref) == "" {
		return haapi.DeviceRegistryEntry{}, errNoDeviceGiven
	}
	refLower := strings.ToLower(ref)
	for _, d := range devices {
		if strings.ToLower(d.ID) == refLower || strings.ToLower(d.Name) == refLower {
			return d, nil
		}
	}

	var matches []haapi.DeviceRegistryEntry
	for _, d := range devices {
		if containsFold(d.ID, ref) || containsFold(d.Name, ref) {
			matches = append(matches, d)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		names := make([]string, len(matches))
		for i, d := range matches {
			names[i] = fmt.Sprintf("%s (%s)", deviceUserFacingName(d), d.ID)
		}
		sort.Strings(names)
		return haapi.DeviceRegistryEntry{}, ambiguousRef("device", ref, names)
	}
	return haapi.DeviceRegistryEntry{}, registryResolution("device", "device", ref, len(devices), func(i int) (string, string) {
		return devices[i].ID, deviceUserFacingName(devices[i])
	}).notFound(nil)
}

func deviceAreaName(d haapi.DeviceRegistryEntry, rc *deviceRegistryContext) string {
	if d.AreaID == "" {
		return ""
	}
	if area, ok := rc.areaByID[d.AreaID]; ok {
		return area.Name
	}
	return d.AreaID
}

func deviceLabelNames(d haapi.DeviceRegistryEntry, rc *deviceRegistryContext) string {
	return strings.Join(deviceLabelNameList(d, rc), ", ")
}

func deviceLabelNameList(d haapi.DeviceRegistryEntry, rc *deviceRegistryContext) []string {
	names := make([]string, 0, len(d.Labels))
	for _, labelID := range d.Labels {
		if label, ok := rc.labelByID[labelID]; ok {
			names = append(names, label.Name)
		} else {
			names = append(names, labelID)
		}
	}
	sort.Strings(names)
	return names
}

// deviceLabelKeys is a device's labels as the canonical arrays (D-386).
func deviceLabelKeys(d haapi.DeviceRegistryEntry, rc *deviceRegistryContext) (ids, names []string) {
	return labelIDsAndNames(d.Labels, func(id string) (string, bool) {
		l, ok := rc.labelByID[id]
		return l.Name, ok
	})
}

func deviceEntityRows(entities []haapi.EntityRegistryEntry, rc *deviceRegistryContext) [][]string {
	rows := make([][]string, len(entities))
	for i, e := range entities {
		rows[i] = []string{
			e.EntityID,
			firstNonEmpty(e.Name, e.OrigName),
			registryEntityAreaName(e, rc),
			registryEntityLabelNames(e, rc),
			e.Platform,
		}
	}
	return rows
}

// registryEntityAreaName is the `device show` entity-row equivalent of
// registryContext.areaName in label.go: the entity's own area wins, else it
// falls back to its (containing) device's area (H-8). Every entity passed in
// here came from rc.entityByID[device.ID], so e.DeviceID is always that
// device — but look it up via rc.deviceByID rather than assume, in case a
// future caller reuses this on an entity from elsewhere.
func registryEntityAreaName(e haapi.EntityRegistryEntry, rc *deviceRegistryContext) string {
	areaID := e.AreaID
	if areaID == "" && e.DeviceID != "" {
		areaID = rc.deviceByID[e.DeviceID].AreaID
	}
	if areaID == "" {
		return ""
	}
	if area, ok := rc.areaByID[areaID]; ok {
		return area.Name
	}
	return areaID
}

func registryEntityLabelNames(e haapi.EntityRegistryEntry, rc *deviceRegistryContext) string {
	names := make([]string, 0, len(e.Labels))
	for _, labelID := range e.Labels {
		if label, ok := rc.labelByID[labelID]; ok {
			names = append(names, label.Name)
		} else {
			names = append(names, labelID)
		}
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// deviceUserFacingName is the name HA's own UI shows: the user's override when
// they set one, otherwise the name the integration supplied.
//
// There used to be a second function, deviceDisplayName, answering
// firstNonEmpty(d.Name, d.ID) — and that split was the defect (live-fire
// finding #30). The listing, the sort and the ambiguity report went through it
// and rendered the registry name, so a device its owner had renamed appeared
// under a name that exists nowhere in their house: 17 of 307 devices on the
// reference instance, e.g. "Wozi-Yeelight10" for a lamp the owner calls
// "Wohnzimmer Tisch Licht Pendelleuchte". One name, one function.
func deviceUserFacingName(d haapi.DeviceRegistryEntry) string {
	return firstNonEmpty(d.NameByUser, d.Name, d.ID)
}

// deviceMatchesName reports whether a search term matches EITHER name a device
// carries.
//
// A renamed device has two, and matching one of them is what the code did in
// both directions at once: the listing rendered `name` while `--name` matched
// only `name_by_user`, so `--name Pendelleuchte` found the lamp and
// `--name Yeelight10` — the name still printed on the device and in every
// integration log — found nothing. Whichever of the two names a user knows is
// the right one to search by, because HA keeps both.
func deviceMatchesName(d haapi.DeviceRegistryEntry, term string) bool {
	return containsFold(d.NameByUser, term) || containsFold(d.Name, term)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func containsFold(s, substr string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(substr))
}
