package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/analyze"
	"github.com/hemm-ems/hactl/internal/cache"
	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/degeneracy"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/glob"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
)

var (
	flagEntPattern     string
	flagEntDomain      string
	flagEntResample    string
	flagEntAttr        string
	flagEntArea        string
	flagEntLabel       string
	flagEntPlatform    string
	flagEntDevice      string
	flagEntConfirm     bool
	flagEntStale       bool
	flagEntRestored    bool
	flagEntRemoveLabel []string
	flagEntAreaClear   bool
)

var entCmd = family(&cobra.Command{
	Use:        "ent",
	SuggestFor: []string{"entity", "entities", "states", "sensor", "sensors"},
	Short:      "Browse, inspect and manage entities (rename, area, labels, ghost delete)",
	Long: "List, inspect, and analyze Home Assistant entities and their history; rename an entity with every " +
		"reference, set its area and labels, and delete restored ghosts.",
})

var entLsCmd = &cobra.Command{
	Use:   "ls",
	Args:  takesNone(),
	Short: "List entities",
	Long:  "Show entities table, optionally filtered by glob pattern.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runEntLs(cmd, cmd.OutOrStdout())
	},
}

var entShowCmd = &cobra.Command{
	Use:   "show <entity_id>",
	Short: "Show entity profile",
	Long:  "Display entity current state, attributes, and last change.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runEntShow(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var entHistCmd = &cobra.Command{
	Use:   "hist <entity_id>",
	Short: "Show entity history",
	Long: "Display entity time series, auto-resampled to ~50 points by default. " +
		"--long-term reads Home Assistant's long-term statistics instead (hourly aggregates kept after the " +
		"raw history is purged; also external statistic ids such as tibber:…).",
	Args: takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runEntHist(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args[0])
	},
}

var entAnomaliesCmd = &cobra.Command{
	Use:   "anomalies <entity_id>",
	Short: "Detect entity anomalies",
	Long:  "Find gaps, stuck values, and spikes in entity history.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runEntAnomalies(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var entRelatedCmd = &cobra.Command{
	Use:   "related <entity_id>",
	Short: "Show entities related to the given entity",
	Long:  "Spider automations, device siblings, and area neighbors to find related entities.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runEntRelated(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var entSetLabelCmd = &cobra.Command{
	Use:   "set-label <entity_id> [label...]",
	Short: "Add or remove labels on an entity (dry-run by default)",
	Long: "Merge one or more labels onto an entity via the HA entity registry — positional labels are ADDED " +
		"to the existing set, never replacing it. Use --remove <label> (repeatable) to take a label back off " +
		"instead; it may be combined with positional labels to add and remove in the same write, but a label " +
		"cannot be named in both. Dry-run by default: previews the resulting label set; use --confirm to apply.",
	Args: takesAtLeast(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runEntSetLabel(cmd.Context(), cmd.OutOrStdout(), args[0], args[1:])
	},
}

var entSetAreaCmd = &cobra.Command{
	Use:   "set-area <entity_id> [area]",
	Short: "Assign or clear an entity's area (dry-run by default)",
	Long: "Set the area (room) for an entity via the HA entity registry, or use --clear to remove it from its " +
		"current area (the entity then has no area of its own — H-8's inheritance still applies if its device " +
		"has one). Pass exactly one of <area> or --clear. Use --confirm to apply.",
	Args: takesBetween(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		var area string
		if len(args) > 1 {
			area = args[1]
		}
		return runEntSetArea(cmd.Context(), cmd.OutOrStdout(), args[0], area)
	},
}

func init() {
	entLsCmd.Flags().StringVar(&flagEntPattern, "pattern", "", "filter by entity_id — for automations also config id or alias (substring or glob, e.g. sensor.wp_*)")
	entLsCmd.Flags().StringVar(&flagEntDomain, "domain", "", "filter entities by domain (e.g. sensor, binary_sensor)")
	entLsCmd.Flags().StringVar(&flagEntArea, "area", "", "filter entities by area/room name (substring)")
	entLsCmd.Flags().StringVar(&flagEntLabel, "label", "", "filter entities by label name (substring)")
	entLsCmd.Flags().StringVar(&flagEntPlatform, "integration", "", "filter by integration: the entity registry's platform (exact, e.g. hue, mqtt, template)")
	entLsCmd.Flags().StringVar(&flagEntPlatform, "platform", "", "")
	deprecateFlag(entLsCmd, "platform", "--integration", "")
	entLsCmd.Flags().StringVar(&flagEntDevice, "device", "", "filter by device: its ID exactly, or a substring of its name")
	entLsCmd.Flags().Var(&flagEntDead, "dead", "show only entities with no valid state for this long, plus those the recorder cannot decide (e.g. 7d, at most 30d)")
	entLsCmd.Flags().BoolVar(&flagEntRestored, "restored", false, "show only restored 'ghost' entities (state resurrected from the registry with no live entity — deleted or re-authored)")
	durationStringVar(entHistCmd.Flags(), &flagEntResample, "resample", "", "resample bucket duration (e.g. 5m, 1h)")
	entHistCmd.Flags().StringVar(&flagEntAttr, "attr", "", "track a specific attribute instead of state (e.g. brightness)")
	entSetLabelCmd.Flags().BoolVar(&flagEntConfirm, "confirm", false, "actually set labels (default is dry-run)")
	entSetLabelCmd.Flags().StringArrayVar(&flagEntRemoveLabel, "remove", nil,
		"remove this label from the entity instead of adding it (repeatable; use 'label ls' to see available labels)")
	entSetAreaCmd.Flags().BoolVar(&flagEntConfirm, "confirm", false, "actually set area (default is dry-run)")
	entSetAreaCmd.Flags().BoolVar(&flagEntAreaClear, "clear", false, "remove the entity's area instead of setting one")
	entRenameCmd.Flags().BoolVar(&flagEntConfirm, "confirm", false, "actually rename and rewrite references (default is dry-run)")
	entRenameCmd.Flags().BoolVar(&flagEntRenameAllowPartial, "allow-partial", false,
		"rename even when some dashboards cannot be scanned or written "+
			"(references in those dashboards are left unchanged; same posture as ref replace)")
	entRelatedCmd.Flags().BoolVar(&flagEntStale, "stale", false, "if the entity is gone, list where it is still referenced in config")
	entCmd.AddCommand(entLsCmd, entShowCmd, entHistCmd, entAnomaliesCmd, entRelatedCmd, entSetLabelCmd, entSetAreaCmd, entRenameCmd)
	rootCmd.AddCommand(entCmd)
}

// wireAttributes is an entity's attribute map decoded WITHOUT imposing a Go
// numeric type on it.
//
// H-21 established that a domain-specific schema may only be applied to the
// entities a command renders, and #105 fixed the decode half. This is the
// encode half, and it was left standing: `encoding/json` decodes every JSON
// number into `float64` for a `map[string]any`, and marshals `float64(5000)`
// back as `5000`. So `ent show --json` re-emitted HA's `"max": 5000.0` — a
// float by construction on every `number.*` entity, and on climate's
// temperature/min_temp/max_temp — as a bare JSON integer. Python's
// `json.loads` types that as `int`, and any consumer checking against HA's own
// attribute contracts silently disagrees with HA about the entity it is
// looking at. Non-integral floats were unaffected, which is why it survived:
// `12.7` round-trips, `45.0` does not.
//
// `json.Number` keeps the literal HA sent, so the value re-encodes byte for
// byte. The property belongs to the TYPE rather than to `ent show`'s renderer
// on purpose: every decode of an entity state gets it, including the ones
// inside a slice and the ones written next year, and there is no second place
// that has to remember. `toFloat64` already accepted `json.Number` before this
// existed, and nothing in the product asserts `.(float64)` on an attribute.
type wireAttributes map[string]any

// UnmarshalJSON decodes the attribute map with numbers left as their wire
// literal.
func (a *wireAttributes) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return err
	}
	*a = m
	return nil
}

// entityState holds a generic entity from /api/states.
// Context carries HA's trigger metadata; see haapi.Context.
type entityState struct {
	Attributes  wireAttributes `json:"attributes"`
	EntityID    string         `json:"entity_id"`
	State       string         `json:"state"`
	LastChanged string         `json:"last_changed"`
	LastUpdated string         `json:"last_updated"`
	Context     haapi.Context  `json:"context"`
}

func runEntLs(cmd *cobra.Command, w io.Writer) error {
	ctx := cmd.Context()
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	client := sessionOf(ctx).restFor(cfg)
	data, err := client.GetStates(ctx)
	if err != nil {
		return fmt.Errorf("fetching states: %w", err)
	}

	var states []entityState
	if err := json.Unmarshal(data, &states); err != nil {
		return fmt.Errorf("parsing states: %w", err)
	}
	if err := degeneracy.Check("/api/states", &states); err != nil {
		return err
	}

	// Before any filter runs — see emptyListing.
	total := len(states)

	if flagEntDomain != "" {
		filtered := filterEntitiesByDomain(states, flagEntDomain)
		if len(filtered) == 0 {
			return emitEmptyList(w, domainNotFoundHint(flagEntDomain))
		}
		states = filtered
	}

	if flagEntPattern != "" {
		states = filterEntitiesByPattern(states, flagEntPattern)
	}

	// Fetch registry context for area/label/ownership enrichment.
	rc, rcErr := entLsRegistry(ctx, cfg)
	if err := registryFiltersAnswerable(rc, rcErr); err != nil {
		return err
	}

	if flagEntArea != "" {
		states = filterEntitiesByArea(states, rc, flagEntArea)
	}
	if flagEntLabel != "" {
		if !labelExistsInRegistry(rc, flagEntLabel) {
			return emitEmptyList(w, labelNotFoundHint(flagEntLabel))
		}
		states = filterEntitiesByLabel(states, rc, flagEntLabel)
	}
	if flagEntPlatform != "" {
		states = filterEntitiesByPlatform(states, rc, flagEntPlatform)
	}
	if flagEntDevice != "" {
		states = filterEntitiesByDevice(states, rc, flagEntDevice)
	}

	if flagEntRestored {
		states = filterEntitiesByRestored(states)
	}

	var verdicts map[string]deadVerdict
	if flagEntDead.set() {
		var deadErr error
		if states, verdicts, deadErr = filterEntitiesByDead(ctx, client, states); deadErr != nil {
			return deadErr
		}
	}

	if len(states) == 0 {
		return emptyListing(cmd, w, "entities", total)
	}

	// #54: HA marks a state `restored: true` when it was resurrected from the
	// registry/recorder with no live platform entity behind its unique_id — a
	// "ghost" left by a deleted or re-authored automation/helper/script. Surface
	// it as a column, but only when at least one entity is actually restored, so
	// the common all-live listing keeps its narrower shape.
	anyRestored := false
	for i := range states {
		if isRestoredAttr(states[i].Attributes) {
			anyRestored = true
			break
		}
	}

	headers := []string{"entity_id", "state", "area", "labels", "platform", "device", "last_changed"}
	if anyRestored {
		headers = append(headers, restoredColumn)
	}
	tbl := &format.Table{
		Headers: headers,
		Rows:    make([][]string, len(states)),
	}
	// The cell carries the instant; the column decides its shape (#71).
	tbl.SetTimeColumn("last_changed")
	// A state wider than the column is shortened for the reader only. It used
	// to be shortened here, so `ent ls --json` answered
	// `"state": "2026-07-31T03:13:..."` for 76 of the reference instance's 4486
	// entities while `ent show --json` answered `"2026-08-01T03:33:44+00:00"`
	// for the same field of the same entity (H-10, the class behind finding
	// #14).
	tbl.SetWidth("state", entStateWidth)
	for i, s := range states {
		var areaName, lblNames string
		var own entOwnership
		if rc != nil {
			areaName = rc.areaName(s.EntityID)
			lblNames = rc.labelNames(s.EntityID)
			own = rc.ownership(s.EntityID)
		}
		row := []string{
			s.EntityID,
			s.State,
			areaName,
			lblNames,
			own.platform,
			own.device,
			s.LastChanged,
		}
		// The two ids are JSON keys only (D-236): a caller joining on them
		// is a program, and the text table keeps the readable pair.
		tbl.SetMachine(i, "device_id", own.deviceID)
		tbl.SetMachine(i, "config_entry_id", own.configEntryID)
		// The canonical keys (D-386), JSON-only beside the columns they retire.
		areaID, areaNameKey := rc.areaKeys(s.EntityID)
		labelIDs, labelNamesKey := rc.labelKeys(s.EntityID)
		setAreaLabelKeys(tbl, i, areaID, areaNameKey, labelIDs, labelNamesKey)
		if anyRestored {
			row = append(row, boolCell(isRestoredAttr(s.Attributes)))
			// boolCell is a rendering for a person — see its doc comment. The
			// machine gets the boolean (finding #59, one command over).
			tbl.SetMachine(i, restoredColumn, isRestoredAttr(s.Attributes))
		}
		tbl.Rows[i] = row
		// The cell above is the reader's short clock; a machine gets the
		// instant HA sent, with its offset (H-10).
		tbl.SetMachine(i, "last_changed", formatMachineTime(s.LastChanged))
	}
	if verdicts != nil {
		addDeadColumns(tbl, func(i int) deadVerdict { return verdicts[states[i].EntityID] })
	}

	return tbl.Render(w, format.RenderOpts{
		Top:      topRows(),
		Full:     flagFull,
		JSON:     flagJSON,
		Compact:  true,
		MoreHint: "try --pattern '<glob>', --domain <d>, --area <a>, --label <l>, --integration <i>, --device <d>, --restored, --dead <dur>, or --top N",
	})
}

// writeEntShowJSON emits `ent show --json`.
//
// INVARIANT H-10: the JSON carries the same information the human table
// computes — name, unit, area, labels, changed_by — not merely the raw state
// struct. A --json consumer that had to re-derive area or attribution from
// `attributes` would be reimplementing device-area inheritance (H-8) itself.
// D-4: changed_by comes from the shared actor resolution, and the two fields
// beside it name its source — `changed_by_source` ("logbook" | "state
// context") and `logbook_excluded` (true when HA's logbook excludes this
// entity, which is why the state-context fallback answered).
func writeEntShowJSON(
	w io.Writer,
	entityID string,
	ent entityState,
	rc *registryContext,
	ans actorAnswer,
	stats entStatistics,
) error {
	result := map[string]any{
		"entity_id":         ent.EntityID,
		"state":             ent.State,
		"attributes":        ent.Attributes,
		"last_changed":      ent.LastChanged,
		"last_updated":      ent.LastUpdated,
		"context":           ent.Context,
		"changed_by":        ans.ChangedBy,
		"changed_by_source": ans.Source,
		"logbook_excluded":  ans.LogbookExcluded,
	}
	if friendly, ok := ent.Attributes["friendly_name"]; ok {
		result["name"] = friendly
	}
	if unit, ok := ent.Attributes["unit_of_measurement"]; ok {
		result["unit"] = unit
	}
	stats.addJSON(result)
	if rc != nil {
		if areaName := rc.areaName(entityID); areaName != "" {
			result["area"] = areaName
		}
		if labelNames := rc.labelNames(entityID); labelNames != "" {
			result["labels"] = labelNames
		}
		// The canonical keys (D-386): present whenever the registry was read,
		// "" and [] for none — `area` and `labels` above are deprecated.
		result["area_id"], result["area_name"] = rc.areaKeys(entityID)
		result["label_ids"], result["label_names"] = rc.labelKeys(entityID)
		// Ownership: which integration/config entry this entity belongs to —
		// the join a caller otherwise has to leave hactl for (issue #110).
		// Omit-when-empty like area/labels: a YAML-configured platform has no
		// config entry, a state-only entity has no registry entry at all.
		if entry, ok := rc.Entity(entityID); ok {
			if entry.Platform != "" {
				result["platform"] = entry.Platform
			}
			if entry.UniqueID != "" {
				result["unique_id"] = entry.UniqueID
			}
			if entry.ConfigEntryID != "" {
				result["config_entry_id"] = entry.ConfigEntryID
			}
		}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}

// fetchEntityState reads one entity from /api/states and refuses a payload that
// decoded without an entity_id or a state (H-14) — HA answers "unknown" or
// "unavailable" for an entity that has no value, never an empty string, so a
// blank one means the payload did not decode rather than that the entity is
// empty.
func fetchEntityState(ctx context.Context, client *haapi.Client, entityID string) (entityState, error) {
	var ent entityState
	data, err := client.GetState(ctx, entityID)
	if err != nil {
		if isNotFound(err) {
			return ent, entityStateMiss(entityID, "entity_ids with a live state", "", err)
		}
		return ent, fmt.Errorf("fetching entity state: %w", err)
	}
	if err := json.Unmarshal(data, &ent); err != nil {
		return ent, fmt.Errorf("parsing entity state: %w", err)
	}
	if err := degeneracy.Check("/api/states/"+entityID, &ent); err != nil {
		return ent, err
	}
	return ent, nil
}

// changedByLogbookEntries fetches the logbook window `ent show`'s changed_by
// resolution asks about: anchored just before the state's last_changed, so it
// always contains the most recent change's entry whenever the logbook records
// the entity at all. Every failure degrades to nil — the state-context
// fallback — rather than failing the command: `ent show` must keep working on
// an instance whose recorder or logbook is disabled, and its answer then
// honestly names "state context" as its source.
func changedByLogbookEntries(ctx context.Context, client *haapi.Client, ent entityState) []logbookEntry {
	lastChanged, err := time.Parse(time.RFC3339, ent.LastChanged)
	if err != nil {
		return nil
	}
	entries, err := fetchLogbookEntries(ctx, client,
		lastChanged.Add(-time.Minute), time.Now(), ent.EntityID)
	if err != nil {
		slog.Debug("logbook unavailable for changed_by; falling back to state context", "error", err)
		return nil
	}
	return entries
}

// writeEntShowRegistryLines prints the registry-derived lines of the text
// view — area, labels, and ownership (platform / unique_id / config_entry_id).
// H-10 both directions: the same information writeEntShowJSON carries. Every
// line is omit-when-empty; a state-only entity has no registry entry at all.
func writeEntShowRegistryLines(w io.Writer, rc *registryContext, entityID string) {
	if rc == nil {
		return
	}
	if areaName := rc.areaName(entityID); areaName != "" {
		_, _ = fmt.Fprintf(w, "area:         %s\n", areaName)
	}
	if labelNames := rc.labelNames(entityID); labelNames != "" {
		_, _ = fmt.Fprintf(w, "labels:       %s\n", labelNames)
	}
	entry, ok := rc.Entity(entityID)
	if !ok {
		return
	}
	if entry.Platform != "" {
		_, _ = fmt.Fprintf(w, "platform:     %s\n", entry.Platform)
	}
	if entry.UniqueID != "" {
		_, _ = fmt.Fprintf(w, "unique_id:    %s\n", entry.UniqueID)
	}
	if entry.ConfigEntryID != "" {
		_, _ = fmt.Fprintf(w, "config_entry_id: %s\n", entry.ConfigEntryID)
	}
}

func runEntShow(ctx context.Context, w io.Writer, entityID string) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	client := sessionOf(ctx).restFor(cfg)
	ent, err := fetchEntityState(ctx, client, entityID)
	if err != nil {
		return err
	}

	// Fetch registry for area/labels, and users for changed_by attribution.
	var rc *registryContext
	var users map[string]haapi.UserEntry
	stats := entStatistics{err: errors.New("websocket unavailable")}
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if wsErr := ws.Connect(ctx); wsErr == nil {
		rc, _ = fetchRegistryContext(ctx, ws)
		users = loadUsers(ctx, ws)
		stats.meta, stats.err = statisticMetadata(ctx, ws, entityID)
		if errors.Is(stats.err, errNoStatisticMetadata) {
			stats.err = nil
		}
		_ = ws.Close()
	}

	// D-4: changed_by comes from the shared actor resolution — the logbook's
	// answer about the change this line describes when the logbook has one,
	// the state's own context otherwise, either way naming its source.
	ans := resolveActor(changedByLogbookEntries(ctx, client, ent), ent, users)

	if flagJSON {
		return writeEntShowJSON(w, entityID, ent, rc, ans, stats)
	}

	_, _ = fmt.Fprintf(w, "entity:       %s\n", ent.EntityID)
	_, _ = fmt.Fprintf(w, "state:        %s\n", ent.State)
	if isRestoredAttr(ent.Attributes) {
		// #54: HA restored this from the registry with no live entity behind it —
		// a ghost from a deleted/re-authored config, not a repairable reference.
		_, _ = fmt.Fprintf(w, "restored:     true (ghost: restored from registry; no live entity — deleted or re-authored, nothing to repair)\n")
	}
	_, _ = fmt.Fprintf(w, "last_changed: %s\n", formatShortTime(ent.LastChanged))
	_, _ = fmt.Fprintf(w, "last_updated: %s\n", formatShortTime(ent.LastUpdated))
	_, _ = fmt.Fprintf(w, "changed_by:   %s\n", ans.Label())

	if friendly, ok := ent.Attributes["friendly_name"]; ok {
		_, _ = fmt.Fprintf(w, "name:         %v\n", friendly)
	}
	if unit, ok := ent.Attributes["unit_of_measurement"]; ok {
		_, _ = fmt.Fprintf(w, "unit:         %v\n", unit)
	}
	if dc, ok := ent.Attributes["device_class"]; ok {
		_, _ = fmt.Fprintf(w, "device_class: %v\n", dc)
	}
	_, _ = fmt.Fprintf(w, "statistics:   %s\n", stats.label())
	writeEntShowRegistryLines(w, rc, entityID)

	if flagFull {
		// Show all remaining attributes. "restored" is already surfaced above.
		shown := map[string]bool{
			"friendly_name":       true,
			"unit_of_measurement": true,
			"device_class":        true,
			"restored":            true,
		}
		keys := make([]string, 0, len(ent.Attributes))
		for k := range ent.Attributes {
			if !shown[k] {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := ent.Attributes[k]
			switch val := v.(type) {
			case []any:
				_, _ = fmt.Fprintf(w, "%-13s %s\n", k+":", formatAttrList(val))
			default:
				_, _ = fmt.Fprintf(w, "%-13s %v\n", k+":", v)
			}
		}
	} else {
		// Show hint if there are hidden attributes
		numShown := 0
		for _, k := range []string{"friendly_name", "unit_of_measurement", "device_class", "restored"} {
			if _, ok := ent.Attributes[k]; ok {
				numShown++
			}
		}
		total := len(ent.Attributes)
		if total > numShown {
			_, _ = fmt.Fprintf(w, "attributes:   %d total; use --full to see all\n", total)
		}
	}

	return nil
}

func formatAttrList(items []any) string {
	strs := make([]string, len(items))
	for i, item := range items {
		strs[i] = fmt.Sprintf("%v", item)
	}
	return "[" + strings.Join(strs, ", ") + "]"
}

// errUnknownEntity distinguishes a typo from a genuinely quiet entity.
//
// `ent hist`, `ent who` and `ent anomalies` all reach an empty result the same
// way whether the entity does not exist or simply did nothing, and all three
// used to report that as an empty answer at exit 0 — while `ent show`, in the
// same family, correctly 404s. Under the manual's "stop at the first miss"
// rule an agent reads the empty answer as a verified negative, so a mistyped
// entity_id becomes a confident "nothing happened".
//
// Call this only once the result is already empty. An entity that has been
// deleted can still have recorder history, and reporting that history is the
// whole point of asking — so history rows, when there are any, settle the
// question before we ever get here. What remains is: no live state and nothing
// recorded in the window, which is indistinguishable from a typo and is
// reported as one.
func errUnknownEntity(ctx context.Context, client *haapi.Client, entityID string) error {
	_, err := client.GetState(ctx, entityID)
	switch {
	case err == nil:
		return nil // the entity is real; an empty answer about it is a fact
	case isNotFound(err):
		return entityStateMiss(entityID,
			"entity_ids with a live state or recorded history in the last "+sinceWindow(),
			"widen --since", err)
	}
	// Not a 404: the live state could not be read, which says nothing about
	// whether the entity exists (H-7).
	return fmt.Errorf("entity %q: no recorded history in the last %s, and its live state could not be read: %w",
		entityID, sinceWindow(), err)
}

// parseResampleDuration parses --resample and rejects values the resampler
// cannot honour. analyze.ResampleDuration returns its input untouched for a
// zero or negative bucket, so `--resample 0m` and `--resample -5m` used to
// produce ordinary default-resampled output with no indication the flag had
// been ignored — the caller cannot tell an honoured value from a discarded one.
func parseResampleDuration(s string) (time.Duration, error) {
	d, err := parseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid resample duration %q: %w", s, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid resample duration %q: a bucket must be positive (e.g. 5m, 1h)", s)
	}
	return d, nil
}

// lastIDSegment returns the object_id half of an entity_id, for use in a
// suggested search pattern.
func lastIDSegment(entityID string) string {
	if i := strings.Index(entityID, "."); i >= 0 && i+1 < len(entityID) {
		return entityID[i+1:]
	}
	return entityID
}

func runEntHist(ctx context.Context, w, errW io.Writer, entityID string) error {
	if err := checkEntHistFlags(entityID); err != nil {
		return err
	}

	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	sinceDur, err := parseSince(sinceWindow())
	if err != nil {
		return err
	}

	// Validate --resample before fetching anything. Doing it at the point of
	// use meant only the numeric branch ever checked: a non-numeric entity took
	// the state-timeline path and never saw the flag at all, so `--resample 0m`
	// was rejected for one entity and silently ignored for the next.
	if flagEntResample != "" {
		if _, resErr := parseResampleDuration(flagEntResample); resErr != nil {
			return resErr
		}
	}

	now := time.Now()
	startTime := now.Add(-sinceDur)

	if flagEntLongTerm {
		return runEntHistStats(ctx, w, errW, cfg, entityID, startTime, now, sinceDur)
	}

	client := sessionOf(ctx).restFor(cfg)

	// If --attr is set, fetch attribute history instead of state history
	if flagEntAttr != "" {
		return runEntHistAttr(ctx, w, client, entityID, startTime, now)
	}

	data, err := client.GetHistory(ctx, entityID,
		startTime.Format(time.RFC3339),
		now.Format(time.RFC3339))
	if err != nil {
		// D-47: a long window over a busy sensor is exactly where the raw
		// history gives out (live run: a 60d window answered 504 three times
		// in 272s) and where hourly statistics answer in a tenth of a second.
		return fmt.Errorf("fetching history: %w%s", err,
			statisticsFallbackHint(ctx, cfg, entityID, startTime, now))
	}
	points, err := parseHistoryResponse(data)
	if err != nil {
		return err
	}
	historyStart, err := firstHistoryTime(data)
	if err != nil {
		return err
	}
	// D-47: once the answer is rendered, say whether long-term statistics
	// reach further back than the history it was built from.
	note := func() {
		writeStatisticsCoverageNote(ctx, w, errW, cfg, entityID, startTime, historyStart, now)
	}

	if len(points) == 0 {
		// Try state timeline for non-numeric entities (binary sensors, input_booleans, etc.)
		changes, parseErr := parseStateTimeline(data, now)
		if parseErr != nil {
			return parseErr
		}
		if len(changes) == 0 {
			if err := errUnknownEntity(ctx, client, entityID); err != nil {
				// A deleted entity keeps its statistics; say so rather than
				// letting "no live state, no history" read as "nothing exists".
				return fmt.Errorf("%w%s", err, statisticsFallbackHint(ctx, cfg, entityID, startTime, now))
			}
			if err := emitEmptyList(w, "no history data"); err != nil {
				return err
			}
			note()
			return nil
		}
		if err := renderStateTimeline(w, entityID, changes); err != nil {
			return err
		}
		note()
		return nil
	}

	// Cache the fetched points
	cachePoints(ctx, cfg.Dir, entityID, points)

	// Resample
	if flagEntResample != "" {
		d, parseErr := parseResampleDuration(flagEntResample)
		if parseErr != nil {
			return parseErr
		}
		points = analyze.ResampleDuration(points, d)
	} else {
		points = analyze.Resample(points, defaultResampleTarget)
	}

	if err := renderHistoryPoints(w, entityID, points); err != nil {
		return err
	}
	note()
	return nil
}

// firstHistoryTime returns the time of the first row /api/history/period
// answered, or zero when it answered none. HA clamps that row to the window
// start when the window starts inside the recorded range, so a first row
// AFTER the window start means the history does not reach back that far
// (TestOracleHistoryFirstRowMarksCoverage).
func firstHistoryTime(data []byte) (time.Time, error) {
	var outer [][]historyEntry
	if err := json.Unmarshal(data, &outer); err != nil {
		return time.Time{}, fmt.Errorf("parsing history response: %w", err)
	}
	if err := degeneracy.Check("/api/history/period", &outer); err != nil {
		return time.Time{}, err
	}
	if len(outer) == 0 || len(outer[0]) == 0 {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, outer[0][0].LastChanged)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing history start %q: %w", outer[0][0].LastChanged, err)
	}
	return t, nil
}

// runEntHistAttr fetches history and extracts a specific attribute as numeric timeline.
func runEntHistAttr(ctx context.Context, w io.Writer, client *haapi.Client, entityID string, startTime, endTime time.Time) error {
	data, err := client.GetHistory(ctx, entityID,
		startTime.Format(time.RFC3339),
		endTime.Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("fetching history: %w", err)
	}

	points, err := parseAttrHistoryResponse(data, flagEntAttr)
	if err != nil {
		return err
	}

	if len(points) == 0 {
		// An unknown entity has no attributes either; say which of the two it is.
		if err := errUnknownEntity(ctx, client, entityID); err != nil {
			return err
		}
		return emitEmptyList(w, fmt.Sprintf("no attribute data for %q", flagEntAttr))
	}

	// Resample
	if flagEntResample != "" {
		d, parseErr := parseResampleDuration(flagEntResample)
		if parseErr != nil {
			return parseErr
		}
		points = analyze.ResampleDuration(points, d)
	} else {
		points = analyze.Resample(points, defaultResampleTarget)
	}

	return renderHistoryPoints(w, entityID+" ["+flagEntAttr+"]", points)
}

func runEntAnomalies(ctx context.Context, w io.Writer, entityID string) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	sinceDur, err := parseSince(sinceWindow())
	if err != nil {
		return err
	}

	now := time.Now()
	startTime := now.Add(-sinceDur)

	client := sessionOf(ctx).restFor(cfg)
	points, err := fetchHistoryPoints(ctx, client, entityID, startTime, now)
	if err != nil {
		return err
	}

	if len(points) == 0 {
		// Try state-duration anomaly for non-numeric entities
		data, histErr := client.GetHistory(ctx, entityID,
			startTime.Format(time.RFC3339),
			now.Format(time.RFC3339))
		if histErr != nil {
			return fmt.Errorf("fetching history: %w", histErr)
		}
		changes, parseErr := parseStateTimeline(data, now)
		if parseErr != nil {
			return parseErr
		}
		if len(changes) == 0 {
			if err := errUnknownEntity(ctx, client, entityID); err != nil {
				return err
			}
			return emitEmptyList(w, "no history data")
		}
		return renderStateAnomalies(w, entityID, changes)
	}

	anomalies := analyze.DetectAll(points,
		defaultGapThreshold,
		defaultStuckThreshold,
		defaultSpikeZ,
	)

	if len(anomalies) == 0 {
		return emitEmptyList(w, entityID+": no anomalies detected")
	}

	if !flagJSON {
		_, _ = fmt.Fprintf(w, "%s: %d anomalies\n", entityID, len(anomalies))
	}

	tbl := &format.Table{
		Headers: []string{"type", "time", "detail"},
		Rows:    make([][]string, len(anomalies)),
	}
	tbl.SetTimeColumn("time")
	for i, a := range anomalies {
		tbl.Rows[i] = []string{
			string(a.Type),
			a.Start.Format(time.RFC3339),
			a.Detail,
		}
		tbl.SetMachine(i, "time", formatMachineTime(a.Start.Format(time.RFC3339)))
	}

	return tbl.Render(w, format.RenderOpts{
		Top:     topRows(),
		Full:    flagFull,
		JSON:    flagJSON,
		Compact: true,
	})
}

// Default constants for entity analysis.
const (
	defaultResampleTarget     = 50
	defaultGapThreshold       = 1 * time.Hour
	defaultStuckThreshold     = 2 * time.Hour
	defaultSpikeZ             = 3.0
	defaultStateStuckDuration = 24 * time.Hour
)

// historyEntry is one state record from the HA history API.
type historyEntry struct {
	EntityID    string `json:"entity_id"`
	State       string `json:"state"`
	LastChanged string `json:"last_changed"`
}

func fetchHistoryPoints(ctx context.Context, client *haapi.Client, entityID string, startTime, endTime time.Time) ([]analyze.DataPoint, error) {
	data, err := client.GetHistory(ctx, entityID,
		startTime.Format(time.RFC3339),
		endTime.Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("fetching history: %w", err)
	}

	return parseHistoryResponse(data)
}

func parseHistoryResponse(data []byte) ([]analyze.DataPoint, error) {
	var outer [][]historyEntry
	if err := json.Unmarshal(data, &outer); err != nil {
		return nil, fmt.Errorf("parsing history response: %w", err)
	}
	if err := degeneracy.Check("/api/history/period", &outer); err != nil {
		return nil, err
	}

	if len(outer) == 0 || len(outer[0]) == 0 {
		return nil, nil
	}

	var points []analyze.DataPoint
	for _, entry := range outer[0] {
		val, parseErr := strconv.ParseFloat(entry.State, 64)
		if parseErr != nil {
			continue // skip non-numeric states
		}
		t, timeErr := time.Parse(time.RFC3339Nano, entry.LastChanged)
		if timeErr != nil {
			t, timeErr = time.Parse(time.RFC3339, entry.LastChanged)
			if timeErr != nil {
				continue
			}
		}
		points = append(points, analyze.DataPoint{
			Time:  t,
			Value: val,
		})
	}

	return points, nil
}

// historyEntryFull is a history entry with full attributes (for --attr parsing).
// Source: HA /api/history/period/ returns attributes in each state object.
type historyEntryFull struct {
	Attributes  wireAttributes `json:"attributes"`
	EntityID    string         `json:"entity_id"`
	State       string         `json:"state"`
	LastChanged string         `json:"last_changed"`
}

func parseAttrHistoryResponse(data []byte, attr string) ([]analyze.DataPoint, error) {
	var outer [][]historyEntryFull
	if err := json.Unmarshal(data, &outer); err != nil {
		return nil, fmt.Errorf("parsing history response: %w", err)
	}
	if err := degeneracy.Check("/api/history/period", &outer); err != nil {
		return nil, err
	}

	if len(outer) == 0 || len(outer[0]) == 0 {
		return nil, nil
	}

	var points []analyze.DataPoint
	for _, entry := range outer[0] {
		raw, ok := entry.Attributes[attr]
		if !ok {
			continue
		}
		val, parseErr := toFloat64(raw)
		if parseErr != nil {
			continue
		}
		t, timeErr := time.Parse(time.RFC3339Nano, entry.LastChanged)
		if timeErr != nil {
			t, timeErr = time.Parse(time.RFC3339, entry.LastChanged)
			if timeErr != nil {
				continue
			}
		}
		points = append(points, analyze.DataPoint{
			Time:  t,
			Value: val,
		})
	}

	return points, nil
}

// toFloat64 converts a JSON value to float64.
func toFloat64(v any) (float64, error) {
	switch val := v.(type) {
	case float64:
		return val, nil
	case json.Number:
		return val.Float64()
	case string:
		return strconv.ParseFloat(val, 64)
	default:
		return 0, fmt.Errorf("cannot convert %T to float64", v)
	}
}

func parseStateTimeline(data []byte, now time.Time) ([]analyze.StateChange, error) {
	var outer [][]historyEntry
	if err := json.Unmarshal(data, &outer); err != nil {
		return nil, fmt.Errorf("parsing history response: %w", err)
	}
	if err := degeneracy.Check("/api/history/period", &outer); err != nil {
		return nil, err
	}

	if len(outer) == 0 || len(outer[0]) == 0 {
		return nil, nil
	}

	parseTime := func(s string) (time.Time, bool) {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t, err = time.Parse(time.RFC3339, s)
		}
		return t, err == nil
	}

	// Collapse consecutive records that report the SAME state into one run.
	//
	// HA's history returns a record per state *update*, and an attribute-only
	// update repeats the state unchanged — so a sensor that held one value for
	// 40 minutes arrives as eight records five minutes apart. Rendering one row
	// each turned 37 real state runs into 287 rows of `5m0s`, and left the
	// reader to re-derive the runs this command exists to produce. A run keeps
	// the time the state was ENTERED, and lasts until the next different state
	// (or until now).
	//
	// unavailable/unknown records get no row, but they are not nothing: the
	// entity stopped reporting a state at that moment. The run before an outage
	// ENDS where the outage begins — lasting until the next run, or until now
	// for an outage still going on, would claim the state was held right
	// through it. The first record after an outage starts a new run even when it
	// reports the same state again, so two runs either side of an outage stay
	// two runs. HA records the outage as a row of its own, stamped with the
	// moment it began (TestOracleEntHistOutageEndsTheRun).
	type run struct {
		at    time.Time
		state string
		end   time.Time // where an outage cut the run short; zero if none did
	}
	runs := make([]run, 0, len(outer[0]))
	gap := false
	for _, e := range outer[0] {
		t, ok := parseTime(e.LastChanged)
		if e.State == "unavailable" || e.State == "unknown" {
			if n := len(runs); n > 0 && !gap && ok && !t.Before(runs[n-1].at) {
				runs[n-1].end = t
			}
			gap = true
			continue
		}
		if !ok {
			continue
		}
		if n := len(runs); n > 0 && runs[n-1].state == e.State && !gap {
			continue // same state, still the same run
		}
		runs = append(runs, run{at: t, state: e.State})
		gap = false
	}
	if len(runs) == 0 {
		return nil, nil
	}

	changes := make([]analyze.StateChange, len(runs))
	for i, r := range runs {
		end := now
		switch {
		case !r.end.IsZero():
			end = r.end
		case i+1 < len(runs):
			end = runs[i+1].at
		}
		changes[i] = analyze.StateChange{
			Time:     r.at,
			State:    r.state,
			Duration: end.Sub(r.at),
		}
	}

	return changes, nil
}

func renderStateTimeline(w io.Writer, entityID string, changes []analyze.StateChange) error {
	if !flagJSON {
		_, _ = fmt.Fprintf(w, "%s: %d state changes\n", entityID, len(changes))
	}

	tbl := &format.Table{
		Headers: []string{"time", "state", "duration"},
		Rows:    make([][]string, len(changes)),
	}
	tbl.SetTimeColumn("time")
	for i, c := range changes {
		tbl.Rows[i] = []string{
			c.Time.Format(time.RFC3339),
			c.State,
			formatDuration(c.Duration),
		}
		tbl.SetMachine(i, "time", formatMachineTime(c.Time.Format(time.RFC3339)))
	}

	return tbl.Render(w, format.RenderOpts{
		Top:     topRows(),
		Full:    flagFull,
		JSON:    flagJSON,
		Compact: true,
	})
}

func renderStateAnomalies(w io.Writer, entityID string, changes []analyze.StateChange) error {
	var anomalies []analyze.Anomaly
	for _, c := range changes {
		if c.Duration >= defaultStateStuckDuration {
			anomalies = append(anomalies, analyze.Anomaly{
				Type:     analyze.AnomalyStuck,
				Start:    c.Time,
				End:      c.Time.Add(c.Duration),
				Duration: c.Duration,
				Detail:   fmt.Sprintf("stuck %q for %s", c.State, formatDuration(c.Duration)),
			})
		}
	}

	if len(anomalies) == 0 {
		return emitEmptyList(w, entityID+": no anomalies detected")
	}

	if !flagJSON {
		_, _ = fmt.Fprintf(w, "%s: %d anomalies\n", entityID, len(anomalies))
	}

	tbl := &format.Table{
		Headers: []string{"type", "time", "detail"},
		Rows:    make([][]string, len(anomalies)),
	}
	tbl.SetTimeColumn("time")
	for i, a := range anomalies {
		tbl.Rows[i] = []string{
			string(a.Type),
			a.Start.Format(time.RFC3339),
			a.Detail,
		}
		tbl.SetMachine(i, "time", formatMachineTime(a.Start.Format(time.RFC3339)))
	}

	return tbl.Render(w, format.RenderOpts{
		Top:     topRows(),
		Full:    flagFull,
		JSON:    flagJSON,
		Compact: true,
	})
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return d.Truncate(time.Second).String()
	}
	if d < time.Hour {
		return d.Truncate(time.Second).String()
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	return fmt.Sprintf("%dh%02dm", h, m)
}

func cachePoints(ctx context.Context, instanceDir, entityID string, points []analyze.DataPoint) {
	ts, err := cache.OpenTS(ctx, instanceDir)
	if err != nil {
		slog.Debug("could not open timeseries cache", "error", err)
		return
	}
	defer func() { _ = ts.Close() }()

	times := make([]time.Time, len(points))
	values := make([]float64, len(points))
	for i, p := range points {
		times[i] = p.Time
		values[i] = p.Value
	}

	if storeErr := ts.StoreSamples(ctx, entityID, times, values); storeErr != nil {
		slog.Debug("could not cache timeseries", "error", storeErr)
	}
}

func renderHistoryPoints(w io.Writer, entityID string, points []analyze.DataPoint) error {
	if !flagJSON {
		_, _ = fmt.Fprintf(w, "%s: %d points\n", entityID, len(points))
	}

	tbl := &format.Table{
		Headers: []string{"time", "value"},
		Rows:    make([][]string, len(points)),
	}
	tbl.SetTimeColumn("time")
	for i, p := range points {
		tbl.Rows[i] = []string{
			p.Time.Format(time.RFC3339),
			strconv.FormatFloat(p.Value, 'f', 2, 64),
		}
		tbl.SetMachine(i, "time", formatMachineTime(p.Time.Format(time.RFC3339)))
	}

	return tbl.Render(w, format.RenderOpts{
		Top:     topRows(),
		Full:    flagFull,
		JSON:    flagJSON,
		Compact: true,
	})
}

// filterEntitiesByPattern keeps entities matching pattern on the entity_id or
// on any other identifier hactl prints for them (D-1, invariant H-17).
//
// Today that second set is exactly the automation's other two names: the config
// `id:` and the alias. HA carries them as attributes.id and
// attributes.friendly_name; `auto show --json` prints the former as config_id,
// `auto cat`/`diff`/`apply` require it, and every `auto` target command
// resolves the latter — so a caller can be holding either when they reach for
// the discovery fallback the manual points them at, `ent ls --pattern`.
// Matching only entity_id answered "nothing", which under the
// stop-at-the-first-miss rule reads as "no such entity" (D6/R2).
func filterEntitiesByPattern(states []entityState, pattern string) []entityState {
	result := make([]entityState, 0, len(states))
	for _, s := range states {
		if matchPattern(s.EntityID, pattern) {
			result = append(result, s)
			continue
		}
		if cfgID := entityConfigID(s); cfgID != "" && matchPattern(cfgID, pattern) {
			result = append(result, s)
			continue
		}
		if alias := entityAlias(s); alias != "" && matchPattern(alias, pattern) {
			result = append(result, s)
		}
	}
	return result
}

// entityConfigID returns the config `id:` HA carries for an automation entity,
// or "" for anything else. Only the automation domain is claimed here: it is the
// domain where HA's config id and entity_id are independent strings by design,
// and the only one hactl prints the config id for.
func entityConfigID(s entityState) string {
	if haapi.EntityIDDomain(s.EntityID) != "automation" {
		return ""
	}
	id, _ := s.Attributes["id"].(string)
	return id
}

// entityAlias returns the alias HA carries for an automation entity (verbatim,
// as friendly_name), or "" for anything else. The scope bound is the same as
// entityConfigID's, and for the same reason: an automation's alias is an
// identifier — every `auto` target command resolves it (D-1) — while another
// domain's friendly_name is a display name no hactl command resolves anything
// by, so matching it would widen the filter past what hactl accepts.
func entityAlias(s entityState) string {
	if haapi.EntityIDDomain(s.EntityID) != "automation" {
		return ""
	}
	alias, _ := s.Attributes["friendly_name"].(string)
	return alias
}

func filterEntitiesByRestored(states []entityState) []entityState {
	result := make([]entityState, 0, len(states))
	for _, s := range states {
		if isRestoredAttr(s.Attributes) {
			result = append(result, s)
		}
	}
	return result
}

// isRestoredAttr reports whether HA flagged this state as restored — i.e. it was
// resurrected from the entity registry/recorder because no active platform
// entity backs its unique_id anymore. It is HA's own marker for an orphaned
// "ghost" entry: the automation/script/helper was deleted or re-authored under a
// new id, so there is no config left to repair (nothing for ref scan/replace to
// find). See issue #54.
func isRestoredAttr(attrs map[string]any) bool {
	b, _ := attrs["restored"].(bool)
	return b
}

// restoredColumn is the header of the ghost column `ent ls` and `auto ls` add
// under --restored. It is a constant because the header and the SetMachine key
// beside it must be the same string: SetMachine on a header that does not exist
// adds a NEW json key instead of overriding the cell, silently, and the reader
// of a `restored` field would never learn there was a `restred` one too.
const restoredColumn = "restored"

// boolCell renders a boolean for table output: "yes" when true, empty otherwise
// (so the compact renderer keeps the majority of rows quiet).
//
// A cell it fills is a HUMAN rendering, so a table that reaches --json must
// pair it with format.Table.SetMachine carrying the bool itself — the same rule
// yesNo carries, for the same reason. "yes" and "" happen to be truthy and
// falsy in most languages, which made this the quiet half of finding #59: the
// type is wrong, a consumer comparing against `true` reads every ghost as not
// a ghost, and nothing about the output says so.
func boolCell(b bool) string {
	if b {
		return "yes"
	}
	return ""
}

// filterEntitiesByDomain keeps the entities in exactly one domain, matched
// without regard to case (D-2).
//
// It compared with `==`, so `ent ls --domain SENSOR` answered for 2 551 real
// sensors on the reference instance — through domainNotFoundHint, which then
// told the caller to "verify the domain exists". Entity domains are always
// lowercase in HA, which is exactly why this flag had no stake in the case
// question and why it went on answering it wrongly: the pole D-2 decided
// covers every filter, not the ones where case can obviously bite.
func filterEntitiesByDomain(states []entityState, domain string) []entityState {
	result := make([]entityState, 0, len(states))
	for _, s := range states {
		if strings.EqualFold(haapi.EntityIDDomain(s.EntityID), domain) {
			result = append(result, s)
		}
	}
	return result
}

// matchPattern matches a record's name against a glob or substring pattern,
// ignoring case. If the pattern contains no glob characters (* or ?), it is
// treated as a substring match. Otherwise it is matched as a glob.
//
// Case is ignored because every sibling filter ignores it — `--name`, `--area`
// and `--label` all do — and because the values this matches are not always
// machine-cased. The doc comment used to say "matches entity IDs", which are
// always lowercase, so case genuinely could not bite; then `device ls
// --pattern` reused the function against `name`, which Home Assistant carries
// exactly as a human typed it ("WoziSued", "Wozi Tv"). `--pattern wozi`
// answered "no devices" for eight matching devices, and an empty listing reads
// as "no such thing" rather than "not spelled the way I store it".
//
// `device ls --pattern` was in fact case-insensitive once. Commit 17039dd
// deleted the strings.ToLower to make it consistent with `ent ls --pattern` —
// harmonising toward the sibling with no stake in the answer. Consistency was
// the right instinct and the wrong direction.
// A glob is anchored at BOTH identifier forms a listing prints (D-28). The
// substring form matches anywhere in the id, so `--pattern anwesenheit` finds
// `input_boolean.anwesenheit_flur`; the glob form is anchored, so
// `--pattern 'anwesen*'` found nothing at all — the id it is anchored against
// begins with the domain, not with the name (finding #29). `helper ls` makes
// that unanswerable rather than merely surprising: it prints a bare YAML slug
// for a companion-managed row and a full entity_id for a storage-backed one, in
// the same column, so ONE anchor cannot serve both and `--pattern 'pg_*'`
// matched half a listing by which source the row happened to come from.
//
// So a qualified identifier has two anchors: the id as printed, and the part
// after the domain. A pattern carrying a dot (`sensor.*`) still selects by
// domain, because the tail of `binary_sensor.foo` is `foo` and does not match
// it. A value with a dot that is not a domain — a device named "Sonos v1.2" —
// gains an anchor it has no use for, which is a false positive in the
// permissive direction on a filter and cannot turn a match into a miss.
//
// The glob engine itself lives in internal/glob, shared with the policy
// evaluator (one matcher, never two). Only the substring convenience for a
// wildcard-free pattern is the filter's own.
func matchPattern(s, pattern string) bool {
	if pattern == "" {
		return s == ""
	}
	if !glob.HasWildcard(pattern) {
		return strings.Contains(strings.ToLower(s), strings.ToLower(pattern))
	}
	return glob.MatchQualified(s, pattern)
}

// entStateWidth is how wide the state column renders for a reader; the machine
// contract carries what Home Assistant sent. See the SetWidth call in
// writeEntListing.
const entStateWidth = 20

// The domain half of an entity_id is haapi.EntityIDDomain. This file used to
// carry its own `parseEntityDomain`, which differed in one case — a dotless id
// came back whole rather than empty — and the rename check then had to agree
// with it about what "the domain" is. Two functions answering one question is
// how #30's display and --name halves came to disagree; there is one now.
// filterEntitiesByArea matches an area by the id `area ls` prints in its first
// column, or by its name — the same pair `device ls --area` has always matched.
//
// It matched the name only. `area ls` prints `area_id` first, and
// docs/manual.md routes a caller who cannot find something to "the matching
// registry `ls`" — which handed them the id that returned zero rows, exit 0,
// while `device ls --area <same id>` returned the row. H-17: an identifier
// hactl prints is an identifier hactl accepts.
// entLsRegistry reads the registries `ent ls` enriches and filters with.
// A failure is returned, not swallowed: the listing still renders without
// the registry, but a filter that needs it must not (D-236).
func entLsRegistry(ctx context.Context, cfg *config.Config) (*registryContext, error) {
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if err := ws.Connect(ctx); err != nil {
		slog.Warn("could not connect to WS for registry data", "error", err)
		return nil, err
	}
	defer func() { _ = ws.Close() }()
	return fetchRegistryContext(ctx, ws)
}

// registryFiltersAnswerable refuses a registry-bound filter the registries
// cannot answer. `--area` and `--label` used to be skipped when the WS
// session failed, so a narrowed question came back as the whole instance
// (H-7: no answer is not an answer).
func registryFiltersAnswerable(rc *registryContext, rcErr error) error {
	needs := []struct{ flag, value string }{
		{"--area", flagEntArea}, {"--label", flagEntLabel},
		{"--integration", flagEntPlatform}, {"--device", flagEntDevice},
	}
	for _, n := range needs {
		if n.value == "" {
			continue
		}
		if rc == nil {
			return fmt.Errorf("%s needs the entity registry, which could not be read: %w", n.flag, rcErr)
		}
		if n.flag == "--device" && rc.devicesErr != nil {
			return fmt.Errorf("--device needs the device registry, which could not be read: %w", rc.devicesErr)
		}
	}
	return nil
}

// entOwnership is who owns an entity, as `ent ls` prints it (D-236).
type entOwnership struct {
	platform, device, deviceID, configEntryID string
}

// ownership reads an entity's owner from the registries already fetched.
// device and deviceID come only from a readable device row, so a device the
// policy profile hides leaves both empty.
func (rc *registryContext) ownership(entityID string) entOwnership {
	ent, ok := rc.Entity(entityID)
	if !ok {
		return entOwnership{}
	}
	own := entOwnership{platform: ent.Platform, configEntryID: ent.ConfigEntryID}
	if d, ok := rc.deviceOf(entityID); ok {
		own.device = deviceUserFacingName(d)
		own.deviceID = d.ID
	}
	return own
}

// filterEntitiesByPlatform keeps the entities whose registry platform is
// platform, ignoring case (D-2, D-236). A state-only entity has no registry
// row and so no platform.
func filterEntitiesByPlatform(states []entityState, rc *registryContext, platform string) []entityState {
	out := make([]entityState, 0, len(states))
	for _, s := range states {
		if strings.EqualFold(rc.ownership(s.EntityID).platform, platform) {
			out = append(out, s)
		}
	}
	return out
}

// filterEntitiesByDevice keeps the entities on a device whose id is device
// (ignoring case) or whose name contains it (D-236).
func filterEntitiesByDevice(states []entityState, rc *registryContext, device string) []entityState {
	out := make([]entityState, 0, len(states))
	for _, s := range states {
		d, ok := rc.deviceOf(s.EntityID)
		if ok && (strings.EqualFold(d.ID, device) || deviceMatchesName(d, device)) {
			out = append(out, s)
		}
	}
	return out
}

func filterEntitiesByArea(states []entityState, rc *registryContext, area string) []entityState {
	result := make([]entityState, 0, len(states))
	for _, s := range states {
		areaID := rc.EffectiveAreaID(s.EntityID)
		if areaID == "" {
			continue
		}
		if containsFold(areaID, area) || containsFold(rc.areaName(s.EntityID), area) {
			result = append(result, s)
		}
	}
	return result
}

// labelNotFoundHint returns the user-facing message when a --label value isn't
// in the registry. It names the flag as well as the value: this is one of the
// empty answers a listing can give, and every one of them says which narrowing
// produced it (live-fire #28, TestEveryNarrowedListingSaysWhatNarrowedIt).
func labelNotFoundHint(label string) string {
	return fmt.Sprintf("no entities match --label %q: that label is not in the registry (try: hactl label ls)", label)
}

// domainNotFoundHint returns the user-facing message when --domain matches no
// entities. "helper" is the common trap: helpers live in input_* / counter /
// timer / schedule domains and have their own listing command.
func domainNotFoundHint(domain string) string {
	if domain == "helper" || domain == "helpers" {
		return fmt.Sprintf("no entities match --domain %q: that is not an entity domain — "+
			"list helpers with: hactl helper ls", domain)
	}
	return fmt.Sprintf("no entities match --domain %q — verify the domain exists "+
		"(e.g. sensor, light, input_boolean) before reporting a negative result", domain)
}

// labelExistsInRegistry returns true if the given label value matches (by
// substring on id or name) at least one registered label.
func labelExistsInRegistry(rc *registryContext, label string) bool {
	return len(matchingLabelIDs(rc.Labels(), label)) > 0
}

// filterEntitiesByLabel keeps entities carrying any label matched by
// matchingLabelIDs — see its doc comment for the substring rule and the two
// bugs (pre-check/filter disagreement, cross-label joined-string false
// positives) this replaced.
func filterEntitiesByLabel(states []entityState, rc *registryContext, label string) []entityState {
	matchIDs := matchingLabelIDs(rc.Labels(), label)
	if len(matchIDs) == 0 {
		return nil
	}
	result := make([]entityState, 0, len(states))
	for _, s := range states {
		ent, ok := rc.Entity(s.EntityID)
		if !ok {
			continue
		}
		for _, lid := range ent.Labels {
			if matchIDs[lid] {
				result = append(result, s)
				break
			}
		}
	}
	return result
}

var flagEntRenameAllowPartial bool

var entRenameCmd = &cobra.Command{
	Use:   "rename <old_entity_id> <new_entity_id>",
	Short: "Rename an entity and rewrite every reference (dry-run by default)",
	Long: "Rename a registry entity (config/entity_registry/update with new_entity_id), then rewrite " +
		"every literal reference across YAML config files and dashboards — the ref replace pass — in " +
		"one command (registry first, it is the authoritative object). Dry-run by default: the " +
		"preview resolves the old id against the registry, pre-checks the new id for collisions, and " +
		"counts the references a confirmed run would rewrite. Requires hactl-companion (it rewrites " +
		"the config half). A dashboard that cannot be scanned refuses the run unless --allow-partial, " +
		"and so does a reference hactl finds but does not write — in an ESPHome node file, a config " +
		"entry's options or the energy configuration — which is counted apart in the preview and refused " +
		"before the registry update.",
	Args: takes(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runEntRename(cmd.Context(), cmd.OutOrStdout(), args[0], args[1])
	},
}

// runEntRename composes the two halves of a rename per D-11: registry rename
// first (a failure there leaves every reference untouched), reference rewrite
// second (a failure there names the completed half and the idempotent
// remediation, never a silent rollback).
func runEntRename(ctx context.Context, w io.Writer, oldID, newID string) error {
	// Shape refusals before any connection (H-2: the preview fails exactly
	// where --confirm would, and HA refuses a malformed id at confirm time).
	//
	// This used to check only that the id had a dot with something on both
	// sides, so `input_boolean.pg w5 bad`, `input_boolean.PG_w5_Bad!`,
	// `input_boolean.pg_w5_🔥bad`, `input_boolean.pg.w5.bad` and the
	// cross-domain `switch.pg_w5_renamed` all printed a confident "would
	// rename … references: 2" at exit 0 — and `config/entity_registry/update`
	// answers "Invalid entity ID" or "New entity ID should be same domain" to
	// every one of them (measured on a live instance, 2026-07-31). The comment
	// above was already the promise; the code kept half of it, which is the
	// shape of every defect in dev/surfaces/README.md.
	if !haapi.ValidEntityID(newID) {
		return fmt.Errorf("new entity_id %q is not one Home Assistant accepts: <domain>.<object_id>, both "+
			"lowercase letters, digits and underscores, no leading, trailing or doubled underscore "+
			"(HA answers \"Invalid entity ID\")", newID)
	}
	if from, to := haapi.EntityIDDomain(oldID), haapi.EntityIDDomain(newID); from != to {
		return fmt.Errorf("renaming %s to %s would move it from the %s domain to %s — Home Assistant refuses "+
			"that (\"New entity ID should be same domain\"); an entity's domain follows its platform, "+
			"not its id", oldID, newID, from, to)
	}
	if newID == oldID {
		return errors.New("old and new entity_id are identical — nothing to rename")
	}

	// The companion is the transport for the reference half; without it this
	// command does not run at all (same posture as ref replace).
	src, err := connectRefSources(ctx)
	if err != nil {
		return err
	}
	defer src.close()

	entries, err := src.ws.EntityRegistryList(ctx)
	if err != nil {
		return fmt.Errorf("fetching entity registry: %w", err)
	}
	entry, ok := findEntityRegistryEntry(entries, oldID)
	if !ok {
		return fmt.Errorf("%w — only registry entities can be renamed; a state-only entity has no registry entry "+
			"('ent show' tells the two apart)", entityRegistryMiss(entries, oldID))
	}
	// Collision pre-check; HA also refuses on a race ("Entity with this ID is
	// already registered", oracle-verified), so this is the friendlier first
	// line of the same defense, not the only one.
	if _, exists := findEntityRegistryEntry(entries, newID); exists {
		return fmt.Errorf("entity %q already exists — renaming onto it would collide (HA refuses this too)", newID)
	}

	// Both paths scan first: the preview reports the reference count, and the
	// confirmed run must refuse a partial dashboard scan BEFORE the registry
	// write, or the refusal would arrive with the rename already done.
	refs, unwritable, scope, energy, err := countRenameReferences(ctx, src, oldID, newID)
	if err != nil {
		return err
	}
	if scope.partial() && !flagEntRenameAllowPartial {
		return fmt.Errorf("%s could not be read, so this rename cannot claim to cover every reference; "+
			"nothing was renamed. Re-run with --allow-partial to proceed over what could be read: %s",
			strings.Join(scope.unreadSources(), " and "), renameScopeDetail(scope))
	}

	// The plan (E-5 + E-7, D-77), checked in the preview and again before the
	// registry update, which is the first write: the rename itself and every
	// resource the reference rewrite after it touches. With no profile nothing
	// is asked or checked (D-58).
	var note *planPolicyNote
	var checked *refCheckedPlan
	if policyInEffect(ctx) {
		plan := newWritePlan("rename entity").
			add(policy.Edit, policy.KindEntity, oldID, "registry/entity_id").
			add(policy.Create, policy.KindEntity, newID, "").
			addRegistryReach(ctx, enforce.RegistryChange{EntityID: oldID, NewEntityID: newID})
		if checked, err = addRenameReferences(ctx, plan, src, oldID, newID); err != nil {
			return err
		}
		if note, err = checkWritePlan(ctx, w, !flagEntConfirm, plan); err != nil {
			return err
		}
	}

	// A reference in an ESPHome node, a config entry's options or the energy
	// configuration is found and never written (D-263 (e), companion C-19,
	// D-340). The preview counts it apart and
	// then refuses, exactly where the confirmed run refuses — before the
	// registry update, so a refused rename has renamed nothing.
	refusal := unwritableRefusal(oldID, 0, nil, unwritable)
	if flagEntRenameAllowPartial {
		refusal = nil
	}
	if !flagEntConfirm {
		if err := dryRun("rename entity").
			with("entity_id", oldID).
			with("new_entity_id", newID).
			withIf(entry.Platform != "", "platform", entry.Platform).
			with("references", refs).
			withIf(len(unwritable) > 0, "unwritable_references", len(unwritable)).
			withIf(len(unwritable) > 0, "unwritable", renameUnwritableRows(unwritable)).
			withIf(scope.partial(), "unread", renameScopeDetail(scope)).
			withIf(len(scope.configRuledOut) > 0, "unread_without_id", strings.Join(scope.ruledOutClauses(), "; ")).
			withPolicy(note).
			withHint("use --confirm to rename the registry entry and rewrite every reference " +
				"(reference detail: hactl ref scan " + oldID + ")").
			render(w); err != nil {
			return err
		}
		return refusal
	}
	if refusal != nil {
		return refusal
	}

	if err := src.ws.EntityRegistryUpdate(ctx, oldID, map[string]any{"new_entity_id": newID}); err != nil {
		return fmt.Errorf("renaming registry entry: %w", err)
	}
	if !flagJSON {
		_, _ = fmt.Fprintf(w, "renamed registry entry %s -> %s\n", oldID, newID)
	}

	// The energy read rides along to the report, so a rename --allow-partial
	// names its rows skipped beside the companion's (D-340), or names it
	// unread (D-359), without reading it twice.
	if err := refReplaceRun(ctx, w, oldID, newID, true, flagEntRenameAllowPartial, checked, true, energy); err != nil {
		var refusal *enforce.DeniedError
		if errors.As(err, &refusal) {
			return err // its report already said what was written (D-77)
		}
		return fmt.Errorf("registry entry renamed to %s, but the reference rewrite failed: %w — "+
			"references may still point at %s; re-run 'hactl ref replace %s %s --confirm' (idempotent)",
			newID, err, oldID, oldID, newID)
	}
	return nil
}

// addRenameReferences declares the reference half of a rename, under a
// profile: the companion's dry run of the rewrite and every dashboard it would
// change, as `ref replace` checks them (D-77) — computed before the registry
// update so the whole rename is refused before anything is written (E-7).
func addRenameReferences(ctx context.Context, plan *writePlan, src *refSources, oldID, newID string) (*refCheckedPlan, error) {
	dashboards, err := src.ws.DashboardList(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing dashboards: %w", err)
	}
	dashPlans, _ := planDashboardReplacements(ctx, src.ws, dashboards, oldID, newID)
	dry, err := src.cc.RefReplace(ctx, oldID, newID, true, refSearchSources, []string{oldID})
	if err != nil {
		return nil, fmt.Errorf("companion ref replace: %w", err)
	}
	return addRefReplace(ctx, plan, src.cc, oldID, newID, dry.Changes, dashPlans), nil
}

// renameScopeDetail names what went unread, one clause per source, so the
// refusal says which dashboard and which file rather than only how many.
func renameScopeDetail(scope sweepScope) string {
	var parts []string
	if reason := scope.configReason(); reason != nil {
		parts = append(parts, reason.Error())
	}
	if scope.dash.partial() {
		parts = append(parts, strings.Join(scope.dash.unscanned, "; "))
	}
	if scope.energyErr != nil {
		parts = append(parts, "energy configuration: "+scope.energyErr.Error())
	}
	if scope.entriesErr != nil {
		parts = append(parts, "config entries: "+scope.entriesErr.Error())
	}
	return strings.Join(parts, "; ")
}

// countRenameReferences runs the read-only halves of the ref scan so the
// rename preview can report how many references a confirmed run would move —
// and which it found and will not move (D-263 (e), D-340): a hit in an ESPHome
// node, a config entry's options or the energy configuration, which the scan
// reports and the rewrite does not write.
//
// It returns the whole sweepScope, not just the dashboard half: the companion
// names the config files its walk could not read, and a file that keeps the old
// id after a confirmed rename is a dangling pointer left behind a success
// message. Counting the hits from a partial answer and dropping the reason was
// how the count could look complete.
func countRenameReferences(ctx context.Context, src *refSources, target, newID string) (int, []companion.UnwritableHit, sweepScope, *energyRead, error) {
	cfgResp, err := src.cc.RefScan(ctx, target, refSearchSources, []string{target})
	if err != nil {
		return 0, nil, sweepScope{}, nil, fmt.Errorf("companion ref scan: %w", err)
	}
	dashboards, err := src.ws.DashboardList(ctx)
	if err != nil {
		return 0, nil, sweepScope{}, nil, fmt.Errorf("listing dashboards: %w", err)
	}
	hits, dashScope := scanDashboards(ctx, src.ws, dashboardScanTargets(dashboards), target)
	unwritable := unwritableFromScan(cfgResp.Hits, newID)
	writable := len(cfgResp.Hits) - len(unwritable) + len(hits)
	// The energy configuration, read as `ref scan` reads it (D-285); hactl
	// never writes it, so every hit is unwritable (D-340).
	energy := refReplaceEnergy(ctx, src.ws, target, newID)
	unwritable = append(unwritable, energy.hits...)
	scope := sweepScope{askedIDs: []string{target}, dash: dashScope, energyErr: energy.err}
	recordSkipped(&scope, cfgResp.Skipped)
	return writable, unwritable, scope, energy, nil
}

// renameUnwritableRows is the preview's `unwritable` detail: each reference
// the rename found and does not write, with why, as one line a plan's text
// rendering can print (`ref scan` has the rows).
func renameUnwritableRows(rows []companion.UnwritableHit) string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, unwritableHitText(r))
	}
	return strings.Join(out, "; ")
}

// runEntSetLabel adds and/or removes labels on an entity (finding #81, H-27):
// `set-label` could only ever grow an entity's label set, so taking one label
// back off — without touching its siblings, and without touching the same
// label on every OTHER entity the way `label delete` does — had no command.
// Positional labels keep the original merge-only behaviour (TestEntSetLabelRoundTrip
// pins it as intentional); --remove is the unmake half, additive to it rather
// than replacing it.
func runEntSetLabel(ctx context.Context, w io.Writer, entityID string, labels []string) error {
	if len(labels) == 0 && len(flagEntRemoveLabel) == 0 {
		return errors.New("no labels given: pass one or more labels to add, or --remove <label> to take one off " +
			"(use 'label ls' to see available labels)")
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

	// Validate labels exist
	existingLabels, err := ws.LabelRegistryList(ctx)
	if err != nil {
		return fmt.Errorf("fetching labels: %w", err)
	}
	index := labelIndex(existingLabels)

	toAdd, err := resolveLabelRefs(index, labels)
	if err != nil {
		return err
	}
	toRemove, err := resolveLabelRefs(index, flagEntRemoveLabel)
	if err != nil {
		return err
	}
	if overlapErr := refuseAddRemoveOverlap(toAdd, toRemove); overlapErr != nil {
		return overlapErr
	}

	// Resolve the entity before planning anything. Labels live in the entity
	// registry, so an entity that is not in it cannot carry one — HA rejects
	// the update. Resolving here makes the dry run fail exactly where the
	// confirmed run would, and matches what `ent set-area` has always done:
	// the two commands used to disagree on the same unregistered entity, one
	// erroring and one printing a confident plan at exit 0.
	entries, err := ws.EntityRegistryList(ctx)
	if err != nil {
		return fmt.Errorf("fetching entity registry: %w", err)
	}
	entry, ok := findEntityRegistryEntry(entries, entityID)
	if !ok {
		return entityRegistryMiss(entries, entityID)
	}
	currentLabels := entry.Labels
	final, removed := applyLabelDelta(currentLabels, toAdd, toRemove)

	// The plan (H-29), at the finest address the write has: the entity's
	// labels field — never the entity as a whole, and never label:<id>
	// (assigning a label does not edit it). --remove writes the same field.
	plan := newWritePlan("set entity labels").add(policy.Edit, policy.KindEntity, entityID, "registry/labels").
		addRegistryReach(ctx, enforce.RegistryChange{EntityID: entityID, Labels: &final})
	note, err := checkWritePlan(ctx, w, !flagEntConfirm, plan)
	if err != nil {
		return err
	}

	if !flagEntConfirm {
		return dryRunEntSetLabelSummary(entityID, currentLabels, final, removed).withPolicy(note).render(w)
	}

	// An empty `final` is sent as `labels: []`, which clears every label rather
	// than no-opping. Probed 2026-08-01 against HA 2026.7.4 by
	// TestClearWiresEmptyLabels (internal/integration/registry_clear_oracle_test.go):
	// it sets one real label, asserts the setup took, then sends the empty list
	// and reads the entry back with no labels. The non-empty case was already
	// proven by TestEntSetLabelRoundTrip; the empty one had never been sent.
	if err := ws.EntityRegistryUpdate(ctx, entityID, map[string]any{"labels": final}); err != nil {
		return fmt.Errorf("updating entity labels: %w", err)
	}

	// Slices, not their %v rendering: under --json a caller gets real arrays.
	return done("set entity labels").
		with("entity_id", entityID).
		with("labels", nonNil(final)).
		with("label_ids", nonNil(final)).
		with("label_names", index.namesOf(final)).
		withIf(len(removed) > 0, "removed_labels", removed).
		text("%s: labels set to %v", entityID, final).
		render(w)
}

func dryRunEntSetLabelSummary(entityID string, current, final, removed []string) *dryRunPlan {
	// Slices, not their %v rendering: under --json a caller gets real arrays.
	return dryRun("set entity labels").
		with("entity_id", entityID).
		with("current_labels", nonNil(current)).
		with("new_labels", nonNil(final)).
		withJSONOnly("current_label_ids", nonNil(current)).
		withJSONOnly("new_label_ids", nonNil(final)).
		withIf(len(removed) > 0, "removed_labels", removed)
}

// nonNil turns a nil slice into an empty one, so --json emits [] rather than
// null for "this entity has no labels".
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// runEntSetArea sets, or — with --clear — removes an entity's own area
// (finding #81, H-27). Clearing sends `area_id: nil` over the same
// EntityRegistryUpdate a set does; clearAreaWireValue carries the probe that
// established Home Assistant accepts it.
func runEntSetArea(ctx context.Context, w io.Writer, entityID, area string) error {
	if err := validateAreaTarget(area, flagEntAreaClear); err != nil {
		return err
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

	// Fetched either way: a clear's preview still names the area it is
	// leaving, the same way a set's preview names the one it is replacing.
	areas, err := ws.AreaRegistryList(ctx)
	if err != nil {
		return fmt.Errorf("fetching areas: %w", err)
	}
	var areaEntry haapi.AreaEntry
	if !flagEntAreaClear {
		var ok bool
		areaEntry, ok = resolveAreaEntry(areas, area)
		if !ok {
			return areaMiss(areas, area)
		}
	}

	entries, err := ws.EntityRegistryList(ctx)
	if err != nil {
		return fmt.Errorf("fetching entity registry: %w", err)
	}
	entityEntry, ok := findEntityRegistryEntry(entries, entityID)
	if !ok {
		return entityRegistryMiss(entries, entityID)
	}

	// The plan (H-29): the entity's own area_id field, for a set and a
	// --clear alike.
	action := "set entity area"
	if flagEntAreaClear {
		action = "clear entity area"
	}
	note, err := checkWritePlan(ctx, w, !flagEntConfirm, newWritePlan(action).add(policy.Edit, policy.KindEntity, entityID, "registry/area_id").
		addRegistryReach(ctx, enforce.RegistryChange{EntityID: entityID, AreaSet: true, AreaID: areaEntry.AreaID}))
	if err != nil {
		return err
	}

	if !flagEntConfirm {
		if flagEntAreaClear {
			return dryRunEntClearAreaSummary(entityEntry, areas).withPolicy(note).render(w)
		}
		return dryRunEntSetAreaSummary(entityEntry, areaEntry, areas).withPolicy(note).render(w)
	}

	if err := ws.EntityRegistryUpdate(ctx, entityID,
		map[string]any{"area_id": clearAreaWireValue(flagEntAreaClear, areaEntry.AreaID)}); err != nil {
		return fmt.Errorf("updating entity area: %w", err)
	}

	if flagEntAreaClear {
		return done("clear entity area").
			with("entity_id", entityID).
			with("area_id", nil).
			with("area_name", nil).
			text("%s: area cleared", entityID).
			render(w)
	}
	return done("set entity area").
		with("entity_id", entityID).
		with("area_id", areaEntry.AreaID).
		with("area_name", areaEntry.Name).
		text("%s: area set to %s", entityID, areaEntry.AreaID).
		render(w)
}

// clearAreaWireValue is the one place the assumption behind `--clear` turns
// into a wire value, for both `ent set-area` and `device set-area`.
//
// Probed 2026-08-01, not assumed: `config/entity_registry/update` and the
// device registry's equivalent both accept `area_id: null` and read the entry
// back with its area cleared. TestClearWiresNullAreaID
// (internal/integration/registry_clear_oracle_test.go) asks Home Assistant
// directly, bypassing this code so the answer never travels through what it
// judges.
//
// The version matters and is why the question was asked at all: the claim was
// originally read off HA core's dev branch, which is not evidence for the
// version under test. The `stable` image the rig boots is 2026.7.4 — the same
// version the reference instance runs — so the probe covers both profiles
// rather than only the rig.
func clearAreaWireValue(wantClear bool, areaID string) any {
	if wantClear {
		return nil
	}
	return areaID
}

// validateAreaTarget applies H-25's exclusivity clause to `set-area`'s two
// ways of naming what the entity's (or device's) area should become: the
// <area> positional and --clear. Passing both names the target twice; passing
// neither names it zero times. Shared by `ent set-area` and `device set-area`
// so the two commands cannot answer the same input differently (D-44).
func validateAreaTarget(area string, wantClear bool) error {
	if wantClear && area != "" {
		return &flagContractError{fmt.Sprintf(
			"the area argument %q and --clear each say what the area should become and cannot both be honoured; pass one",
			area)}
	}
	if !wantClear && area == "" {
		return errors.New("no area given: pass an area, or --clear to remove the current one " +
			"(use 'area ls' to see available areas)")
	}
	return nil
}

func resolveAreaEntry(areas []haapi.AreaEntry, area string) (haapi.AreaEntry, bool) {
	areaLower := strings.ToLower(area)
	for _, a := range areas {
		if strings.ToLower(a.Name) == areaLower || strings.ToLower(a.AreaID) == areaLower {
			return a, true
		}
	}
	return haapi.AreaEntry{}, false
}

func findEntityRegistryEntry(entries []haapi.EntityRegistryEntry, entityID string) (haapi.EntityRegistryEntry, bool) {
	for _, e := range entries {
		if e.EntityID == entityID {
			return e, true
		}
	}
	return haapi.EntityRegistryEntry{}, false
}

func dryRunEntSetAreaSummary(entity haapi.EntityRegistryEntry, area haapi.AreaEntry, areas []haapi.AreaEntry) *dryRunPlan {
	currentArea := entity.AreaID
	for _, a := range areas {
		if a.AreaID == entity.AreaID {
			currentArea = fmt.Sprintf("%s (%s)", a.Name, a.AreaID)
			break
		}
	}

	return dryRun("set entity area").
		with("entity_id", entity.EntityID).
		withIf(currentArea != "", "current_area", currentArea).
		with("new_area", fmt.Sprintf("%s (%s)", area.Name, area.AreaID)).
		withAreaChange(areas, entity.AreaID, &area)
}

// dryRunEntClearAreaSummary mirrors dryRunEntSetAreaSummary for --clear: same
// current-area lookup, but the plan's destination is "no area" rather than a
// resolved one.
func dryRunEntClearAreaSummary(entity haapi.EntityRegistryEntry, areas []haapi.AreaEntry) *dryRunPlan {
	currentArea := entity.AreaID
	for _, a := range areas {
		if a.AreaID == entity.AreaID {
			currentArea = fmt.Sprintf("%s (%s)", a.Name, a.AreaID)
			break
		}
	}
	return dryRun("clear entity area").
		with("entity_id", entity.EntityID).
		withIf(currentArea != "", "current_area", currentArea).
		with("new_area", nil).
		withAreaChange(areas, entity.AreaID, nil)
}

// relatedEntry holds one edge in the entity relationship graph.
type relatedEntry struct {
	entityID     string
	relationship string
	detail       string
}

func runEntRelated(ctx context.Context, w io.Writer, entityID string) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	client := sessionOf(ctx).restFor(cfg)

	// Fetch all states for automation scanning
	statesData, err := client.GetStates(ctx)
	if err != nil {
		return fmt.Errorf("fetching states: %w", err)
	}
	var states []entityState
	if unmarshalErr := json.Unmarshal(statesData, &states); unmarshalErr != nil {
		return fmt.Errorf("parsing states: %w", unmarshalErr)
	}
	if degErr := degeneracy.Check("/api/states", &states); degErr != nil {
		return degErr
	}

	// Fetch entity registry for device/area relationships
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if wsErr := ws.Connect(ctx); wsErr != nil {
		return fmt.Errorf("connecting to HA: %w", wsErr)
	}
	defer func() { _ = ws.Close() }()

	rc, err := fetchRegistryContext(ctx, ws)
	if err != nil {
		return fmt.Errorf("fetching registry: %w", err)
	}

	related := make([]relatedEntry, 0, len(states))

	// 1. Ask the companion's generic storage/YAML graph first. This avoids the
	// old per-automation config spider, which is slow on large HA instances.
	// With --stale, the companion also returns where a gone entity is still
	// referenced in config (staleRefs).
	companionRelated, staleRefs := findCompanionRelations(ctx, cfg, ws, entityID, flagEntStale)
	related = append(related, companionRelated...)

	// 2. Find device siblings (same device_id)
	related = append(related, findDeviceSiblings(rc, entityID)...)

	// 3. Find area neighbors (same area, same domain)
	related = append(related, findAreaNeighbors(rc, entityID)...)

	// 4. Find groups that contain this entity
	related = append(related, findGroupMemberships(states, entityID)...)
	related = dedupeAndSortRelated(related)

	// A stale/renamed/deleted entity is absent from both the live registry and
	// the state machine. Without this check an empty result is reported as
	// "no related entities found" — indistinguishable from a live entity that
	// genuinely has no relations — silently hiding that the entity is gone.
	known := entityKnown(rc, states, entityID)

	// --stale: for a gone entity, surface where it is still referenced in config
	// (the companion's literal scan) so the reference can be found and repaired.
	if flagEntStale && !known {
		return renderStaleRefs(w, entityID, staleRefs)
	}

	// An entity that is in neither the registry nor the state machine AND has
	// no references anywhere is a miss, and a miss is an error — the rule
	// `ent hist`, `ent who`, `ent anomalies` and `ent show` already follow.
	//
	// Only the empty case. An unknown entity WITH references is a real and
	// useful answer: a config-only entity that HA never instantiated still has
	// automations pointing at it, and reporting those dangling references is
	// most of why this command exists.
	//
	// The narrow case was broken in one output mode only. Text said "not in the
	// registry (stale/renamed or deleted); 0 relations found"; --json returned
	// before `known` was ever consulted and emitted `[]` — the identical
	// document a live entity with no relations produces. The manual tells a
	// caller "an empty answer means the entity was quiet, never that it was
	// mistyped", and TestEmptyResultJSON_EntRelated pinned that [] as correct.
	//
	// `--stale` is the documented way to ask about an entity that is gone and
	// has already returned above, so this cannot break it.
	if len(related) == 0 {
		if !known {
			return fmt.Errorf("entity %q is not in the registry or the state machine and nothing references it "+
				"(stale, renamed, deleted, or mistyped) — use 'ent related %s --stale' to search the config files",
				entityID, entityID)
		}
		if flagJSON {
			return writeEmptyJSONArray(w)
		}
		_, _ = fmt.Fprintf(w, "%s: no related entities found\n", entityID)
		return nil
	}

	if !flagJSON {
		if known {
			_, _ = fmt.Fprintf(w, "%s: %d related entities\n", entityID, len(related))
		} else {
			_, _ = fmt.Fprintf(w, "%s: not in the registry (stale/renamed or deleted); %d dangling reference(s) still point here\n", entityID, len(related))
		}
	}

	tbl := &format.Table{
		Headers: []string{"entity_id", "relationship", "detail"},
		Rows:    make([][]string, len(related)),
	}
	for i, r := range related {
		tbl.Rows[i] = []string{
			r.entityID,
			r.relationship,
			r.detail,
		}
	}

	return tbl.Render(w, format.RenderOpts{
		Top:     topRows(),
		Full:    flagFull,
		JSON:    flagJSON,
		Compact: true,
	})
}

// entityKnown reports whether entityID currently exists in HA — either in the
// live entity registry or the current state machine. A stale/renamed/deleted
// entity is in neither; checking both (rather than the companion's on-disk
// registry snapshot) avoids false "stale" positives for YAML-only entities that
// have a state but no registry entry. rc may be nil if the registry fetch failed.
func entityKnown(rc *registryContext, states []entityState, entityID string) bool {
	if rc != nil {
		if _, ok := rc.Entity(entityID); ok {
			return true
		}
	}
	for i := range states {
		if states[i].EntityID == entityID {
			return true
		}
	}
	return false
}

// findCompanionRelations asks the companion for the config/YAML half of the
// relation graph. Failures are warned about rather than swallowed: `ent related`
// guides delete decisions, so answering "no related entities found" when the
// config scan never ran is a harmful wrong answer, and slog.Debug is invisible
// at the default log level.
func findCompanionRelations(ctx context.Context, cfg *config.Config, ws *haapi.WSClient, entityID string, stale bool) ([]relatedEntry, []companion.StaleRef) {
	companionURL, err := companion.Discover(ctx, cfg, ws)
	if err != nil {
		var de *companion.DiscoveryError
		if errors.As(err, &de) {
			slog.Warn("companion unavailable; config files were not scanned for references", "reason", string(de.Reason))
		} else {
			slog.Warn("companion unavailable; config files were not scanned for references", "error", err)
		}
		return nil, nil
	}
	cc := companion.New(companionURL, cfg.CompanionToken).WithIngressAuth(ws)
	res, err := cc.RelatedEntity(ctx, entityID, stale)
	if err != nil {
		slog.Warn("companion related-graph call failed; config files were not scanned for references", "error", err)
		return nil, nil
	}
	related := make([]relatedEntry, 0, len(res.Related))
	for _, item := range res.Related {
		if item.EntityID == "" || item.EntityID == entityID {
			continue
		}
		related = append(related, relatedEntry{
			entityID:     item.EntityID,
			relationship: item.Relationship,
			detail:       item.Detail,
		})
	}
	return related, res.StaleRefs
}

// renderStaleRefs reports where a gone entity is still referenced in config.
func renderStaleRefs(w io.Writer, entityID string, refs []companion.StaleRef) error {
	if len(refs) == 0 {
		return emitEmptyList(w, entityID+": no stale references found (entity fully cleaned up or config unavailable)")
	}
	if !flagJSON {
		_, _ = fmt.Fprintf(w, "%s: stale (renamed/deleted); %d config reference(s):\n", entityID, len(refs))
	}
	tbl := &format.Table{
		Headers: []string{"location", "path", "matched_value"},
		Rows:    make([][]string, len(refs)),
	}
	for i, r := range refs {
		tbl.Rows[i] = []string{r.Location, r.Path, r.MatchedValue}
	}
	return tbl.Render(w, format.RenderOpts{
		Top:  topRows(),
		Full: true,
		JSON: flagJSON,
	})
}

func dedupeAndSortRelated(entries []relatedEntry) []relatedEntry {
	if len(entries) < 2 {
		return entries
	}
	seen := make(map[relatedEntry]bool, len(entries))
	out := make([]relatedEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.entityID == "" || seen[entry] {
			continue
		}
		seen[entry] = true
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].entityID != out[j].entityID {
			return out[i].entityID < out[j].entityID
		}
		if out[i].relationship != out[j].relationship {
			return out[i].relationship < out[j].relationship
		}
		return out[i].detail < out[j].detail
	})
	return out
}

func findDeviceSiblings(rc *registryContext, entityID string) []relatedEntry {
	ent, ok := rc.Entity(entityID)
	if !ok || ent.DeviceID == "" {
		return nil
	}
	var result []relatedEntry
	for _, e := range rc.EntitiesOfDevice(ent.DeviceID) {
		if e.EntityID != entityID {
			result = append(result, relatedEntry{
				entityID:     e.EntityID,
				relationship: "device-sibling",
				detail:       "device=" + ent.DeviceID,
			})
		}
	}
	return result
}

// findAreaNeighbors lists other same-domain entities in entityID's EFFECTIVE
// area (rc.EffectiveAreaID — entity's own area, else its device's, per H-8).
// Reading ent.AreaID/e.AreaID directly here would miss every entity whose
// area only exists via its device, which is the common case.
func findAreaNeighbors(rc *registryContext, entityID string) []relatedEntry {
	if _, ok := rc.Entity(entityID); !ok {
		return nil
	}
	areaID := rc.EffectiveAreaID(entityID)
	if areaID == "" {
		return nil
	}
	// Every entity in the area, whatever its domain. This used to also require
	// haapi.EntityIDDomain(e) == haapi.EntityIDDomain(entityID), which made "area
	// neighbors" mean "same area AND same domain" — narrower than `ent ls
	// --area` and than HA's own area_entities(), which has no notion of a
	// domain. The restriction was invisible in the output (there is no domain
	// column, and the manual qualifies nothing), so the light in the same room
	// as the sensor you are about to delete simply never appeared.
	area, _ := rc.Area(areaID)
	areaName := area.Name
	var result []relatedEntry
	for _, e := range rc.Entities() {
		if e.EntityID == entityID {
			continue
		}
		if rc.EffectiveAreaID(e.EntityID) == areaID {
			result = append(result, relatedEntry{
				entityID:     e.EntityID,
				relationship: "area-neighbor",
				detail:       "area=" + areaName,
			})
		}
	}
	return result
}

func findGroupMemberships(states []entityState, entityID string) []relatedEntry {
	var result []relatedEntry
	for _, s := range states {
		if haapi.EntityIDDomain(s.EntityID) != "group" {
			continue
		}
		members, ok := s.Attributes["entity_id"].([]any)
		if !ok {
			continue
		}
		for _, m := range members {
			if mStr, ok := m.(string); ok && mStr == entityID {
				result = append(result, relatedEntry{
					entityID:     s.EntityID,
					relationship: "group-member",
					detail:       "group contains this entity",
				})
			}
		}
	}
	return result
}
