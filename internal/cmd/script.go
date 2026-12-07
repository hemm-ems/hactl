package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/hemm-ems/hactl/internal/backupfile"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/degeneracy"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/hemm-ems/hactl/internal/resolve"
	"github.com/hemm-ems/hactl/internal/writer"
	"github.com/hemm-ems/hactl/pkg/ids"
)

var flagScriptPattern string
var flagScriptLabel string
var flagScriptFailing bool
var flagScriptFile string
var flagScriptConfirm bool

var scriptCmd = family(&cobra.Command{
	Use:   "script",
	Short: "Manage, inspect and run HA scripts",
	Long:  "List, inspect, diff, apply, and run Home Assistant scripts.",
})

var scriptLsCmd = &cobra.Command{
	Use:   "ls",
	Args:  takesNone(),
	Short: "List scripts",
	Long:  "Show scripts table with state, run counts, and error info.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runScriptLs(cmd, cmd.OutOrStdout())
	},
}

var scriptShowCmd = &cobra.Command{
	Use:   "show <id>",
	Short: "Show script details and recent traces",
	Long:  "Display script summary and the last 5 trace runs.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runScriptShow(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var scriptRunCmd = &cobra.Command{
	Use:   "run <id>",
	Short: "Execute a script (dry-run by default)",
	Long:  "Run a Home Assistant script via service call script.turn_on. Dry-run by default: verifies the script exists and previews the call; use --confirm to actually run it.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runScriptRun(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var scriptCatCmd = &cobra.Command{
	Use:   "cat <id>",
	Short: "Print a script's remote config as YAML",
	Long:  "Fetch and print the current remote YAML definition of a script (via the companion).",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runScriptCat(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var scriptDiffCmd = &cobra.Command{
	Use:   "diff <id>",
	Short: "Show diff between local YAML and remote script config",
	Long:  "Compare a local YAML file (-f) against the current HA script config.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runScriptDiff(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var scriptApplyCmd = &cobra.Command{
	Use:   "apply <id>",
	Short: "Apply a local YAML config to a script (dry-run by default)",
	Long:  "Validate and write script config through the companion. Use --confirm to actually write + reload.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runScriptApply(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var scriptCreateCmd = &cobra.Command{
	Use:   "create",
	Args:  takesNone(),
	Short: "Create a new script from YAML (dry-run by default)",
	Long:  "Create a new script from a local YAML file via the companion. Use --confirm to apply.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runScriptCreate(cmd.Context(), cmd.OutOrStdout())
	},
}

var scriptDeleteCmd = &cobra.Command{
	Use:   "delete <id>",
	Short: "Delete a script (dry-run by default)",
	Long:  "Delete a script from HA via the companion. Use --confirm to apply.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runScriptDelete(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

func init() {
	scriptLsCmd.Flags().StringVar(&flagScriptPattern, "pattern", "", "filter by name (substring or glob, e.g. kino)")
	scriptLsCmd.Flags().StringVar(&flagScriptLabel, "label", "", "filter scripts by label (substring, e.g. ess)")
	scriptLsCmd.Flags().BoolVar(&flagScriptFailing, "failing", false, "show only scripts with recent errors")
	scriptRunCmd.Flags().BoolVar(&flagScriptConfirm, "confirm", false, "actually run the script (default is dry-run)")
	scriptDiffCmd.Flags().StringVarP(&flagScriptFile, "file", "f", "", "local YAML file to diff/apply")
	scriptApplyCmd.Flags().StringVarP(&flagScriptFile, "file", "f", "", "local YAML file to apply")
	scriptApplyCmd.Flags().BoolVar(&flagScriptConfirm, "confirm", false, "actually write + reload (default is dry-run)")
	scriptCreateCmd.Flags().StringVarP(&flagScriptFile, "file", "f", "", "local YAML file for the new script")
	scriptCreateCmd.Flags().BoolVar(&flagScriptConfirm, "confirm", false, "actually create (default is dry-run)")
	scriptDeleteCmd.Flags().BoolVar(&flagScriptConfirm, "confirm", false, "actually delete (default is dry-run)")
	scriptCmd.AddCommand(scriptLsCmd, scriptShowCmd, scriptCatCmd, scriptRunCmd, scriptDiffCmd, scriptApplyCmd, scriptCreateCmd, scriptDeleteCmd)
	rootCmd.AddCommand(scriptCmd)
}

// runScriptCat prints a script's remote YAML config verbatim (pipe-friendly,
// round-trippable with `script diff -f`). The companion returns the definition
// as YAML text in resp.Content.
func runScriptCat(ctx context.Context, w io.Writer, scriptRef string) error {
	markStructuredOutput()
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	target, err := sessionOf(ctx).resolver(cfg, nil).ScriptRef(ctx, "cat", scriptRef)
	if err != nil {
		return err
	}
	resp, err := cc.GetScriptDef(ctx, target.Key)
	if err != nil {
		if isNotFound(err) {
			return target.NotFound(err)
		}
		return fmt.Errorf("fetching script: %w", err)
	}
	_, _ = fmt.Fprint(w, resp.Content)
	return nil
}

// scriptEntity is a script from /api/states.
type scriptEntity struct {
	EntityID   string           `json:"entity_id"`
	State      string           `json:"state"`
	Attributes scriptAttributes `json:"attributes"`
}

type scriptAttributes struct {
	FriendlyName  string `json:"friendly_name"`
	LastTriggered string `json:"last_triggered"`
	Mode          string `json:"mode"`
	Current       int    `json:"current"`
}

// scriptRow holds combined state+trace data for one script.
type scriptRow struct {
	id    string
	state string
	// lastTriggered is HA's attribute verbatim (RFC 3339, empty when null).
	lastTriggered string
	// name is HA's friendly_name: the registry name when one is set, else
	// the config alias (D-235).
	name    string
	lastErr string
	area    string
	labels  string
	runs    int
	errors  int
}

func runScriptLs(cmd *cobra.Command, w io.Writer) error {
	ctx := cmd.Context()
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	// The window is checked before anything is sent (D-233).
	sinceDur, err := parseSince(sinceWindow())
	if err != nil {
		return err
	}
	if err = checkLogbookWindow(sinceDur, sinceWindow()); err != nil {
		return err
	}
	cutoff := time.Now().Add(-sinceDur)

	client := sessionOf(ctx).restFor(cfg)
	scripts, err := fetchScripts(ctx, client)
	if err != nil {
		return err
	}

	// Fetch traces via WebSocket
	traces, wsErr := fetchScriptTraceList(ctx, cfg)
	if wsErr != nil {
		slog.Warn("could not fetch script traces, showing basic info only", "error", wsErr)
	}

	// Fetch registry for area/label enrichment
	var rc *registryContext
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		slog.Warn("could not fetch registry context", "error", connErr)
	} else {
		defer func() { _ = ws.Close() }()
		rc, _ = fetchRegistryContext(ctx, ws)
	}

	// Run counts come later, for the rows that survive the filters (D-232).
	rows := buildScriptRows(scripts, traces, scriptTraceKeys(rc, scripts), cutoff)
	// Before any filter runs — see emptyListing.
	total := len(rows)

	// Enrich with area/labels from registry
	if rc != nil {
		for i := range rows {
			entityID := "script." + rows[i].id
			rows[i].area = rc.areaName(entityID)
			rows[i].labels = rc.labelNames(entityID)
		}
	}

	if flagScriptPattern != "" {
		rows = filterScriptsByPattern(rows, flagScriptPattern)
	}

	if flagScriptLabel != "" {
		rows = filterScriptsByLabel(rows, flagScriptLabel)
	}

	if flagScriptFailing {
		rows = filterScriptsFailing(rows)
	}

	if len(rows) == 0 {
		return emptyListing(cmd, w, "scripts", total, failingHints(flagScriptFailing)...)
	}

	// runs_24h comes from the logbook, not the trace table: HA bounds stored
	// traces per item, so counting them undercounts a busy script. The
	// automation column has done this since H-18; this one had not. Only the
	// listed rows are asked about (D-232).
	ids := make([]string, len(rows))
	ran := false
	for i := range rows {
		ids[i] = "script." + rows[i].id
		// Either source saying "it ran" makes an empty logbook the
		// not-recording case rather than a zero (D-234). rows[i].runs is
		// still the trace count here.
		ran = ran || triggeredSince(rows[i].lastTriggered, cutoff) || rows[i].runs > 0
	}
	fires, fireErr := fetchFireCounts(ctx, client, sinceDur, "script", ids, ran)
	if fireErr != nil {
		slog.Warn("could not fetch logbook run counts; runs_24h will fall back to the (bounded) trace count", "error", fireErr)
	}
	for i := range rows {
		if n, answered := fires.runs("script." + rows[i].id); answered {
			rows[i].runs = n
		}
	}

	window := runWindow(cutoff, time.Now())
	tbl := &format.Table{
		Headers: []string{"id", "state", "area", "labels", runsColumn(sinceWindow()), "errors", "last_err", lastTriggeredColumn, "name"},
		Rows:    make([][]string, len(rows)),
	}
	tbl.SetTimeColumn(lastTriggeredColumn)
	for i, r := range rows {
		tbl.Rows[i] = []string{
			r.id,
			r.state,
			r.area,
			r.labels,
			strconv.Itoa(r.runs),
			strconv.Itoa(r.errors),
			r.lastErr,
			r.lastTriggered,
			r.name,
		}
		tbl.SetMachine(i, lastTriggeredColumn, machineLastTriggered(r.lastTriggered))
		// The canonical keys (D-386), JSON-only beside the columns they retire.
		areaID, areaName := rc.areaKeys("script." + r.id)
		labelIDs, labelNames := rc.labelKeys("script." + r.id)
		setAreaLabelKeys(tbl, i, areaID, areaName, labelIDs, labelNames)
		setRunKeys(tbl, i, r.runs, window)
		tbl.SetMachine(i, "error_count", r.errors)
	}

	return tbl.Render(w, format.RenderOpts{
		Top:     topRows(),
		Full:    flagFull,
		JSON:    flagJSON,
		Compact: true,
	})
}

func runScriptShow(ctx context.Context, w io.Writer, scriptRef string) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	client := sessionOf(ctx).restFor(cfg)

	target, err := sessionOf(ctx).resolver(cfg, nil).ScriptRef(ctx, "show", scriptRef)
	if err != nil {
		return err
	}
	entityID := target.EntityID()

	stateData, err := client.GetState(ctx, entityID)
	if err != nil {
		if isNotFound(err) {
			return target.NotFound(err)
		}
		return fmt.Errorf("fetching script state: %w", err)
	}
	var ent scriptEntity
	if err := json.Unmarshal(stateData, &ent); err != nil {
		return fmt.Errorf("parsing script state: %w", err)
	}
	if err := degeneracy.Check("/api/states/"+entityID, &ent); err != nil {
		return err
	}

	// H-9 for scripts (D-295): HA files a script's traces under
	// script.<config key>, not under its entity_id — the two differ once the
	// entity_id is renamed in the UI, and the trace lookup by entity_id then
	// answered "traces: none" for a script that had run.
	traceKey := "script." + target.Key
	if flagJSON {
		return renderScriptShowJSON(ctx, w, cfg, ent, target.Key, traceKey)
	}

	_, _ = fmt.Fprintf(w, "%s  state=%s  mode=%s  last_triggered=%s\n",
		ent.EntityID, ent.State,
		ent.Attributes.Mode,
		formatShortTime(ent.Attributes.LastTriggered))
	// The config key only when it is not the object id the header shows — a
	// script renamed in the UI (D-341).
	if target.Key != strings.TrimPrefix(ent.EntityID, "script.") {
		_, _ = fmt.Fprintf(w, "config key: %s\n", target.Key)
	}

	// Fetch traces
	traces, wsErr := fetchScriptTraceList(ctx, cfg)
	if wsErr != nil {
		_, _ = fmt.Fprintf(w, "traces: unavailable (%v)\n", wsErr)
		return nil
	}

	scriptTraces := traces[traceKey]
	if len(scriptTraces) == 0 {
		_, _ = fmt.Fprintln(w, "traces: none")
		return nil
	}

	idsPath := filepath.Join(cfg.Dir, "cache", "ids.json")
	reg := ids.NewRegistry(idsPath)
	if loadErr := reg.Load(); loadErr != nil {
		slog.Warn("could not load ids registry", "error", loadErr)
	}

	limit := min(5, len(scriptTraces))
	recent := scriptTraces[:limit]

	_, _ = fmt.Fprintf(w, "traces (last %d):\n", limit)

	tbl := &format.Table{
		Headers: []string{"id", "time", "result", "last_step"},
		Rows:    make([][]string, len(recent)),
	}
	for i, tr := range recent {
		traceKey := tr.Domain + "." + tr.ItemID + "/" + tr.RunID
		shortID := reg.GetOrCreate("trc", traceKey)

		tbl.Rows[i] = []string{
			shortID,
			formatShortTime(tr.Timestamp.Start),
			traceResult(tr),
			tr.LastStep,
		}
	}

	if saveErr := reg.Save(); saveErr != nil {
		slog.Warn("could not save ids registry", "error", saveErr)
	}

	return tbl.Render(w, format.RenderOpts{Full: true})
}

// scriptShowResult is the structured form of `script show`, used verbatim
// for --json output: a flat config summary plus the trace list.
type scriptShowResult struct {
	// ID is the entity's object id; ConfigKey is the key in scripts.yaml,
	// which the traces, `script cat` and policy rules use. The two differ
	// once the entity_id is renamed in the UI (D-295, D-341).
	ID            string            `json:"id"`
	ConfigKey     string            `json:"config_key"`
	EntityID      string            `json:"entity_id"`
	State         string            `json:"state"`
	Mode          string            `json:"mode"`
	LastTriggered string            `json:"last_triggered,omitempty"`
	Traces        []scriptShowTrace `json:"traces"`
	TracesError   string            `json:"traces_error,omitempty"`
}

// scriptShowTrace is one row of the trace list in scriptShowResult, keyed by
// the same `trc:` short id the text table shows.
type scriptShowTrace struct {
	ID       string `json:"id"`
	Time     string `json:"time"`
	Result   string `json:"result"`
	LastStep string `json:"last_step"`
}

// renderScriptShowJSON writes the --json form of `script show`. Nothing
// precedes it on stdout — no human header line, so the whole of stdout
// parses strictly as JSON.
func renderScriptShowJSON(ctx context.Context, w io.Writer, cfg *config.Config, ent scriptEntity, configKey, traceKey string) error {
	result := scriptShowResult{
		ID:            strings.TrimPrefix(ent.EntityID, "script."),
		ConfigKey:     configKey,
		EntityID:      ent.EntityID,
		State:         ent.State,
		Mode:          ent.Attributes.Mode,
		LastTriggered: ent.Attributes.LastTriggered,
		Traces:        []scriptShowTrace{},
	}

	traces, wsErr := fetchScriptTraceList(ctx, cfg)
	switch {
	case wsErr != nil:
		result.TracesError = wsErr.Error()
	case len(traces[traceKey]) > 0:
		scriptTraces := traces[traceKey]
		idsPath := filepath.Join(cfg.Dir, "cache", "ids.json")
		reg := ids.NewRegistry(idsPath)
		if loadErr := reg.Load(); loadErr != nil {
			slog.Warn("could not load ids registry", "error", loadErr)
		}

		limit := min(5, len(scriptTraces))
		recent := scriptTraces[:limit]
		result.Traces = make([]scriptShowTrace, limit)
		for i, tr := range recent {
			traceKey := tr.Domain + "." + tr.ItemID + "/" + tr.RunID
			result.Traces[i] = scriptShowTrace{
				ID:       reg.GetOrCreate("trc", traceKey),
				Time:     formatMachineTime(tr.Timestamp.Start),
				Result:   traceResult(tr),
				LastStep: tr.LastStep,
			}
		}

		if saveErr := reg.Save(); saveErr != nil {
			slog.Warn("could not save ids registry", "error", saveErr)
		}
	}

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}

// fetchScripts lists the live scripts from /api/states.
//
// INVARIANT H-21, the same as fetchAutomations: filter to `script.` first, and
// decode only the survivors into scriptAttributes. See internal/cmd/states.go.
func fetchScripts(ctx context.Context, client *haapi.Client) ([]scriptEntity, error) {
	states, err := fetchDomainStates(ctx, client, "script.")
	if err != nil {
		return nil, err
	}

	scripts := make([]scriptEntity, 0, len(states))
	for _, s := range states {
		sc := scriptEntity{EntityID: s.EntityID, State: s.State}
		if decErr := decodeStateAttributes(s, &sc.Attributes); decErr != nil {
			return nil, fmt.Errorf("parsing states: %w", decErr)
		}
		scripts = append(scripts, sc)
	}
	return scripts, nil
}

func fetchScriptTraceList(ctx context.Context, cfg *config.Config) (haapi.TraceListResult, error) {
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if err := ws.Connect(ctx); err != nil {
		return nil, fmt.Errorf("websocket connect: %w", err)
	}
	defer func() { _ = ws.Close() }()

	result, err := ws.TraceList(ctx, "script")
	if err != nil {
		return nil, fmt.Errorf("fetching script traces: %w", err)
	}
	return result, nil
}

// scriptTraceKeys maps each script's entity_id to the key HA files its traces
// under, script.<config key> (D-295): the same registry join the script
// resolver uses (resolve.ScriptKeys). A script the registry does not hold, or
// every script when the registry was not read, keeps its entity_id — the two
// agree until the entity_id is renamed in the UI.
func scriptTraceKeys(rc *registryContext, scripts []scriptEntity) map[string]string {
	var rows []haapi.EntityRegistryEntry
	if rc != nil {
		rows = make([]haapi.EntityRegistryEntry, 0, len(rc.entityByID))
		for _, e := range rc.entityByID {
			rows = append(rows, e)
		}
	}
	byEntity := resolve.ScriptKeys(rows, scriptStates(scripts))
	keys := make(map[string]string, len(byEntity))
	for _, s := range scripts {
		if key, ok := byEntity[s.EntityID]; ok {
			keys[s.EntityID] = "script." + key
		}
	}
	return keys
}

// buildScriptRows counts runs from the traces; the logbook's count replaces
// it later, once the listing is filtered and the logbook asked (D-232).
// traceKeys is scriptTraceKeys: a renamed script's traces sit under its config
// key, not its entity_id (#236 — the row read zero runs and zero errors).
func buildScriptRows(scripts []scriptEntity, traces haapi.TraceListResult, traceKeys map[string]string, cutoff time.Time) []scriptRow {
	rows := make([]scriptRow, 0, len(scripts))
	for _, s := range scripts {
		id := strings.TrimPrefix(s.EntityID, "script.")

		row := scriptRow{
			id:            id,
			state:         s.State,
			lastTriggered: s.Attributes.LastTriggered,
			name:          s.Attributes.FriendlyName,
		}

		key := s.EntityID
		if k, ok := traceKeys[s.EntityID]; ok {
			key = k
		}
		var latestErr time.Time
		tracedRuns := 0
		if ts, ok := traces[key]; ok {
			for _, tr := range ts {
				t, err := time.Parse(time.RFC3339Nano, tr.Timestamp.Start)
				if err != nil {
					continue
				}
				if !t.After(cutoff) {
					continue
				}
				tracedRuns++
				if !isTraceError(tr) {
					continue
				}
				row.errors++
				// "last" means most recent. HA does not guarantee trace order,
				// so compare timestamps rather than keeping whichever arrived
				// first — the rule auto.go has and this loop did not.
				if row.lastErr == "" || t.After(latestErr) {
					latestErr = t
					row.lastErr = formatShortTime(tr.Timestamp.Start) + " " + shortenStep(tr.LastStep)
				}
			}
		}

		row.runs = tracedRuns

		rows = append(rows, row)
	}
	return rows
}

func filterScriptsByPattern(rows []scriptRow, pattern string) []scriptRow {
	result := make([]scriptRow, 0, len(rows))
	for _, r := range rows {
		if matchPattern(r.id, pattern) || matchPattern("script."+r.id, pattern) {
			result = append(result, r)
		}
	}
	return result
}

func filterScriptsByLabel(rows []scriptRow, label string) []scriptRow {
	result := make([]scriptRow, 0, len(rows))
	for _, r := range rows {
		if strings.Contains(strings.ToLower(r.labels), strings.ToLower(label)) {
			result = append(result, r)
		}
	}
	return result
}

func filterScriptsFailing(rows []scriptRow) []scriptRow {
	result := make([]scriptRow, 0, len(rows))
	for _, r := range rows {
		if r.errors > 0 {
			result = append(result, r)
		}
	}
	return result
}

type scriptConfigCandidate struct {
	ID      string
	Config  map[string]any
	Content string
}

func runScriptDiff(ctx context.Context, w io.Writer, scriptRef string) error {
	if flagScriptFile == "" {
		return errors.New("--file / -f is required for diff")
	}

	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}
	target, err := sessionOf(ctx).resolver(cfg, nil).ScriptRef(ctx, "diff", scriptRef)
	if err != nil {
		return err
	}
	candidate, err := loadScriptCandidate(flagScriptFile, target.Key)
	if err != nil {
		return err
	}

	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	remote, err := cc.GetScriptDef(ctx, candidate.ID)
	if err != nil {
		if isNotFound(err) {
			return target.NotFound(err)
		}
		return fmt.Errorf("fetching remote script: %w", err)
	}
	remoteCandidate, err := normalizeScriptYAML([]byte(remote.Content), candidate.ID)
	if err != nil {
		return fmt.Errorf("normalizing remote script: %w", err)
	}

	diff := scriptConfigDiff(remoteCandidate.Content, candidate.Content)
	if !scriptDiffHasChanges(diff) {
		_, _ = fmt.Fprintf(w, "%s: no changes\n", candidate.ID)
		return nil
	}

	_, _ = fmt.Fprintf(w, "%s: diff\n", candidate.ID)
	for _, line := range diff {
		_, _ = fmt.Fprintln(w, line)
	}
	return nil
}

func runScriptApply(ctx context.Context, w io.Writer, scriptRef string) error {
	if flagScriptFile == "" {
		return errors.New("--file / -f is required for apply")
	}

	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	// Resolved first: the candidate file is checked against the config key,
	// which is what the companion writes under and the preview prints (D-298).
	target, err := sessionOf(ctx).resolver(cfg, nil).ScriptRef(ctx, "apply", scriptRef)
	if err != nil {
		return err
	}
	candidate, err := loadScriptCandidate(flagScriptFile, target.Key)
	if err != nil {
		return err
	}

	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	remote, err := cc.GetScriptDef(ctx, candidate.ID)
	if err != nil {
		if isNotFound(err) {
			return target.NotFound(err)
		}
		return fmt.Errorf("fetching remote script: %w", err)
	}
	remoteCandidate, err := normalizeScriptYAML([]byte(remote.Content), candidate.ID)
	if err != nil {
		return fmt.Errorf("normalizing remote script: %w", err)
	}

	diff := scriptConfigDiff(remoteCandidate.Content, candidate.Content)
	if !scriptDiffHasChanges(diff) {
		// A no-op is still an outcome a machine caller has to be able to read:
		// under --json this was the prose line "no changes detected" and exit 0,
		// indistinguishable from a command that printed nothing at all.
		return done("apply script").
			with("script", candidate.ID).
			with("changed_lines", 0).
			text("no changes detected").
			asPreview(!flagScriptConfirm).
			render(w)
	}

	// The policy plan (H-29's command layer), checked before the diff is
	// printed and before the companion's dry-run PUT, which the request layer
	// maps like the real write (D-74): the write itself, and the script.reload
	// hactl sends on its own after it (D-73) — so a profile that may edit the
	// script but not reload scripts is refused up front, never after a write
	// that HA then does not activate. Same plan in the preview and under
	// --confirm; nothing with no profile in effect (D-58).
	note, err := checkWritePlan(ctx, w, !flagScriptConfirm, scriptApplyPlan(ctx, candidate.ID).addCandidate(ctx, "script", []byte(candidate.Content)))
	if err != nil {
		return err
	}

	if !flagJSON {
		_, _ = fmt.Fprintln(w, "diff:")
		for _, line := range diff {
			_, _ = fmt.Fprintln(w, line)
		}
	}

	client := sessionOf(ctx).restFor(cfg)
	validated, err := validateScriptCandidate(ctx, cfg, candidate.Config)
	if err != nil {
		return err
	}
	// The verdict is carried, not printed, so the preview can render it as one
	// field of a machine object instead of a prose line ahead of one.
	var scriptValidation string
	switch {
	case validated:
		scriptValidation = "ok (HA validate_config)"
	case !flagScriptConfirm:
		scriptValidation = "skipped (validate_config unavailable)"
	default:
		return errors.New("script validation unavailable; refusing confirmed apply")
	}
	if flagScriptConfirm && !flagJSON {
		_, _ = fmt.Fprintf(w, "\nvalidation: %s\n", scriptValidation)
	}

	if !flagScriptConfirm {
		if _, dryErr := cc.WriteScriptDef(ctx, candidate.ID, candidate.Content, true); dryErr != nil {
			return fmt.Errorf("dry-run script write check: %w", dryErr)
		}
		return dryRun("apply script").
			with("script", candidate.ID).
			with("validation", scriptValidation).
			withPolicy(note).
			render(w)
	}

	backupPath, err := backupScriptConfig(cfg.Dir, candidate.ID, remote.Content)
	if err != nil {
		return err
	}

	if _, err := cc.WriteScriptDef(ctx, candidate.ID, candidate.Content, false); err != nil {
		return fmt.Errorf("writing script: %w", err)
	}

	reloaded := false
	if _, reloadErr := client.CallService(ctx, scriptReloadDomain, scriptReloadService, nil); reloadErr != nil {
		slog.Warn("script reload failed, config was written but not activated", "error", reloadErr)
	} else {
		reloaded = true
	}

	res := done("apply script").
		with("script", candidate.ID).
		with("validation", scriptValidation).
		with("changed_lines", writer.ChangedLines(diff)).
		with("backup", backupPath).
		with("reloaded", reloaded).
		text("applied: %s", candidate.ID).
		text("backup:  %s", backupPath)
	if reloaded {
		res = res.text("reload:  ok")
	}
	// The resolved entity_id: after a rename in the UI, script.<key> is not
	// the script's entity and its state echo answered 404 (D-295).
	entityID := target.EntityID()
	if stateData, stateErr := client.GetState(ctx, entityID); stateErr == nil {
		var ent scriptEntity
		if jsonErr := json.Unmarshal(stateData, &ent); jsonErr == nil {
			// Best-effort echo: Check poisons EntityID/State in place, so a
			// degenerate payload prints the marker instead of a blank line.
			_ = degeneracy.Check("/api/states/"+entityID, &ent)
			res = res.with("entity_id", ent.EntityID).
				with("state", ent.State).
				text("state:   %s %s", ent.EntityID, ent.State)
		}
	}
	return res.render(w)
}

func loadScriptCandidate(path, scriptID string) (*scriptConfigCandidate, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("reading local file: %w", err)
	}
	return normalizeScriptYAML(data, scriptID)
}

func normalizeScriptYAML(data []byte, scriptID string) (*scriptConfigCandidate, error) {
	id := normalizeScriptID(scriptID)
	if id == "" {
		return nil, errors.New("script id must not be empty")
	}

	var top map[string]any
	if err := yaml.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("parsing script YAML: %w", err)
	}
	if len(top) == 0 {
		return nil, errors.New("script YAML must be a non-empty mapping")
	}

	cfg := top
	if len(top) == 1 {
		for key, value := range top {
			keyID := normalizeScriptID(key)
			if keyID == id {
				inner, ok := value.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("script %q must be a YAML mapping", key)
				}
				cfg = inner
			} else if !isScriptDefinitionKey(key) {
				return nil, fmt.Errorf("script wrapper id %q does not match target %q", key, id)
			}
		}
	}

	sequence, ok := cfg["sequence"]
	if !ok || sequence == nil {
		return nil, errors.New("script YAML must include sequence")
	}
	if _, ok := sequence.([]any); !ok {
		return nil, errors.New("script sequence must be a list")
	}

	contentBytes, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshaling normalized script YAML: %w", err)
	}
	return &scriptConfigCandidate{
		ID:      id,
		Config:  cfg,
		Content: string(contentBytes),
	}, nil
}

// normalizeScriptCreateYAML validates a `script create` input, where the id is
// not supplied separately but is the file's single top-level key — the shape
// the companion's POST route requires.
func normalizeScriptCreateYAML(content string) (*scriptConfigCandidate, error) {
	var top map[string]any
	if err := yaml.Unmarshal([]byte(content), &top); err != nil {
		return nil, fmt.Errorf("parsing script YAML: %w", err)
	}
	if len(top) != 1 {
		return nil, fmt.Errorf(
			"script YAML must be a mapping with exactly one top-level key (the script id), got %d", len(top))
	}
	for id := range top {
		return normalizeScriptYAML([]byte(content), id)
	}
	return nil, errors.New("script YAML must not be empty")
}

func normalizeScriptID(id string) string {
	return resolve.ScriptKey(id)
}

func isScriptDefinitionKey(key string) bool {
	switch key {
	case "alias", "description", "sequence", "mode", "fields", "variables", "icon", "max", "max_exceeded", "trace":
		return true
	default:
		return false
	}
}

func scriptConfigDiff(remote, local string) []string {
	return writer.DiffLines(remote, local)
}

func scriptDiffHasChanges(lines []string) bool {
	return writer.HasChanges(lines)
}

func validateScriptCandidate(ctx context.Context, cfg *config.Config, candidate map[string]any) (bool, error) {
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if err := ws.Connect(ctx); err != nil {
		slog.Warn("could not connect WebSocket for script validation", "error", err)
		return false, nil
	}
	defer func() { _ = ws.Close() }()

	results, err := ws.ValidateConfig(ctx, nil, nil, candidate["sequence"])
	if err != nil {
		slog.Warn("script validation unavailable", "error", err)
		return false, nil
	}
	if r, ok := results["actions"]; ok && !r.Valid {
		return false, fmt.Errorf("HA rejected the script sequence: %s", r.Error)
	}
	return true, nil
}

// backupScriptConfig preserves a script's stored text before a confirmed write
// replaces it. Named through backupfile so it cannot overwrite another
// caller's recovery point (H-26) — the sibling defect to the automation
// backup's, in the sibling command, which is why both go through one writer.
func backupScriptConfig(dir, scriptID, content string) (string, error) {
	safeID := strings.ReplaceAll(scriptID, string(os.PathSeparator), "_")
	return backupfile.Write(filepath.Join(dir, "backups"), 0o600, []byte(content),
		func(stamp string) string { return fmt.Sprintf("%s_script_%s.yaml", stamp, safeID) })
}

func runScriptRun(ctx context.Context, w io.Writer, scriptRef string) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	client := sessionOf(ctx).restFor(cfg)

	target, err := sessionOf(ctx).resolver(cfg, nil).ScriptRef(ctx, "run", scriptRef)
	if err != nil {
		return err
	}
	entityID := target.EntityID()

	// Verify the script entity exists before calling the service (also in
	// dry-run, so the preview is truthful about what would run).
	if _, stateErr := client.GetState(ctx, entityID); stateErr != nil {
		if isNotFound(stateErr) {
			return target.NotFound(stateErr)
		}
		return fmt.Errorf("fetching script state %s: %w", entityID, stateErr)
	}

	// The policy plan (H-29's command layer): the script.turn_on call this
	// command sends, mapped as the request layer maps it — the service, the
	// script entity and its run, script:<config key>/run (D-73, D-84) —
	// checked in the preview and again before the call. Nothing with no
	// profile in effect (D-58).
	note, err := checkWritePlan(ctx, w, !flagScriptConfirm, newWritePlan("execute "+entityID).addScriptRun(ctx, entityID))
	if err != nil {
		return err
	}

	if !flagScriptConfirm {
		return dryRun("execute "+entityID).
			with("script", target.Key).
			with("entity_id", entityID).
			with("via", "script.turn_on").
			withPolicy(note).
			withHint("use --confirm to run it").
			render(w)
	}

	changed, err := client.CallService(ctx, "script", "turn_on", scriptRunData(entityID))
	if err != nil {
		return fmt.Errorf("running script %s: %w", entityID, err)
	}

	// `executed` is HA's verdict that the script started, not that its steps
	// reached anything: a step aimed at a missing entity succeeds silently, and
	// only HA's log says so (D-131). Exit 0 either way — the script did run.
	res := done("execute "+entityID).
		with("script", target.Key).
		with("entity_id", entityID).
		with("via", "script.turn_on").
		text("executed %s", entityID)
	for _, msg := range scriptRunLogWarnings(ctx, cfg, entityID, changed) {
		res = res.warn("%s", msg)
	}
	return res.render(w)
}

func runScriptCreate(ctx context.Context, w io.Writer) error {
	if flagScriptFile == "" {
		return errors.New("--file / -f is required for create")
	}

	data, err := os.ReadFile(flagScriptFile) //nolint:gosec // file path provided by user via CLI flag
	if err != nil {
		return fmt.Errorf("reading file: %w", err)
	}
	content := string(data)

	// Parse the input before planning. The preview used to report only the
	// file's size, so a file the companion rejects — unparseable YAML, or a
	// script with no `sequence` — previewed as a confident plan and failed
	// only on --confirm.
	candidate, err := normalizeScriptCreateYAML(content)
	if err != nil {
		return err
	}

	// The plan: create on the file's top-level key, as the companion keys it.
	note, err := checkWritePlan(ctx, w, !flagScriptConfirm, scriptCreatePlan(content).addCandidate(ctx, "script", []byte(content)))
	if err != nil {
		return err
	}

	if !flagScriptConfirm {
		if _, connErr := connectCompanion(ctx); connErr != nil {
			return connErr
		}
		return dryRun("create script").
			with("id", candidate.ID).
			with("file", flagScriptFile).
			with("bytes", len(data)).
			withPolicy(note).
			render(w)
	}

	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}

	resp, err := cc.CreateScriptDef(ctx, content)
	if err != nil {
		return fmt.Errorf("creating script: %w", err)
	}

	res := done("create script").
		with("id", resp.ID).
		with("reloaded", resp.Reloaded).
		withIf(resp.EntityCreated != nil, "entity_created", resp.EntityCreated).
		withIf(resp.EntityID != "", "entity_id", resp.EntityID).
		text("created script %q", resp.ID)
	// The companion reports whether HA reloaded; saying "created" without it
	// is the issue-#40 failure mode — a definition on disk that HA never read.
	//
	// A reload it DID do is still not proof of an entity: HA validates each
	// script entry during the reload and skips a bad one while answering the
	// reload service call 200, so `reloaded` alone reports success for a script
	// that does not exist. That is finding #91's mechanism, one route over from
	// the templates it was reported against.
	switch {
	case !resp.Reloaded:
		res = res.warn("script written but HA did not confirm reload%s", reloadReasonSuffix(resp.ReloadError))
	case resp.EntityCreated != nil && !*resp.EntityCreated:
		// Only an explicit false. A companion too old to send the field says
		// nothing about the entity, and nothing is not a negative.
		res = res.warn("script written and HA reloaded, but no script entity appeared for %q — "+
			"HA dropped the entry during reload; `hactl log --component config` carries its reason", resp.ID)
	}
	res = warnIfReformatted(res, resp.Reformatted)
	return res.render(w)
}

func runScriptDelete(ctx context.Context, w io.Writer, scriptRef string) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}

	// Resolve before planning, so the dry run fails exactly where the
	// confirmed run would rather than describing a delete that cannot happen.
	target, err := sessionOf(ctx).resolver(cfg, nil).ScriptRef(ctx, "delete", scriptRef)
	if err != nil {
		return err
	}
	scriptID := target.Key
	remote, err := cc.GetScriptDef(ctx, scriptID)
	if err != nil {
		// A restored ghost has no config for the companion to find, and its
		// registry entry is ent delete's (D-246).
		if isNotFound(err) {
			if entityID := restoredScriptGhost(ctx, cfg, target.EntityID()); entityID != "" {
				return ghostRefusal("script", entityID)
			}
			return target.NotFound(err)
		}
		return fmt.Errorf("fetching script %q: %w", scriptID, err)
	}

	// Resolve while the entity is still real; afterwards a registry entry is
	// indistinguishable from an older ghost. The preview resolves it too while
	// a profile is in effect, because the cleanup is part of the plan (D-78);
	// without one it stays the confirmed run's read (D-58).
	orphan := ""
	if flagScriptConfirm || policyInEffect(ctx) {
		switch {
		case target.Registered:
			orphan = target.EntityID()
		case !target.RegistryRead:
			orphan = registeredEntityID(ctx, cfg, target.EntityID())
		}
	}
	note, err := checkWritePlan(ctx, w, !flagScriptConfirm, deletePlan("delete script", policy.KindScript, scriptID, orphan))
	if err != nil {
		return err
	}

	if !flagScriptConfirm {
		return dryRun("delete script").
			with("id", remote.ID).
			withIf(target.Matched, "entity_id", target.EntityID()).
			with("bytes", len(remote.Content)).
			withPolicy(note).
			render(w)
	}

	if _, err := cc.DeleteScriptDef(ctx, scriptID); err != nil {
		return fmt.Errorf("deleting script: %w", err)
	}

	removeOrphanedEntity(ctx, cfg, orphan)
	return done("delete script").
		with("id", scriptID).
		withIf(orphan != "", "entity_id", orphan).
		text("deleted script %q", scriptID).
		render(w)
}

// restoredScriptGhost returns entityID when Home Assistant reports it as a
// restored ghost, and "" otherwise — also when the states cannot be read, in
// which case the caller's own not-found error stands. entityID is the
// resolved one: after a rename in the UI it is not script.<key>.
func restoredScriptGhost(ctx context.Context, cfg *config.Config, entityID string) string {
	states, err := fetchDomainStates(ctx, sessionOf(ctx).restFor(cfg), entityID)
	if err != nil {
		return ""
	}
	for _, st := range states {
		if st.EntityID != entityID {
			continue
		}
		var attrs struct {
			Restored bool `json:"restored"`
		}
		if decodeStateAttributes(st, &attrs) == nil && attrs.Restored {
			return entityID
		}
	}
	return ""
}
