package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/degeneracy"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/jsonwalk"
)

var (
	flagRefConfirm      bool
	flagRefExitCode     bool
	flagRefGhosts       bool
	flagRefAllowPartial bool
)

var refCmd = family(&cobra.Command{
	Use:   "ref",
	Short: "Find and rename entity references across config files and dashboards",
	Long: "Scan and rewrite literal entity_id references everywhere they appear — YAML config files " +
		"(via the companion, following !include) and Lovelace dashboards (via the WebSocket API) — in one pass.",
})

var refScanCmd = &cobra.Command{
	Use:   "scan <target>",
	Short: "Find every reference to a value across config and dashboards",
	Long: "Scan all YAML config files (following !include), the ESPHome node files under esphome/, " +
		"the options of every config entry and every dashboard for an exact string (typically an " +
		"entity_id) and report the source, location, and path of each reference. The line above the " +
		"table names what was searched, with counts. Not seen: an ESPHome id built by substitution, " +
		"config-entry data and subentries, blueprints and custom_components. Before deleting a helper, " +
		"read this together with `hactl ent related`.",
	Args: takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runRefScan(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var refReplaceCmd = &cobra.Command{
	Use:   "replace <old> <new>",
	Short: "Rename an entity reference everywhere (dry-run by default)",
	Long: "Replace every exact occurrence of <old> with <new> across all YAML config files and every " +
		"writable dashboard in one pass — including the default dashboard whenever it has a stored " +
		"config. Dry-run by default; use --confirm to apply. References in YAML-mode dashboards " +
		"cannot be rewritten over the API, and a dashboard that cannot be scanned leaves the rename " +
		"unverifiable — both refuse loudly unless --allow-partial is given. A reference in an ESPHome " +
		"node file or a config entry's options is found and never written (reflash the node; step " +
		"through the helper's options flow): it is listed apart, and refuses the same way.",
	Args: takes(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		return refReplaceWithOptions(cmd.Context(), cmd.OutOrStdout(), args[0], args[1], flagRefConfirm, flagRefAllowPartial)
	},
}

var refValidateCmd = &cobra.Command{
	Use:   "validate",
	Short: "Find dangling entity references — pointers to entities that no longer exist",
	Long: "Sweep every YAML config file (via the companion, following !include), the ESPHome node files " +
		"under esphome/, the options of every helper config entry and every dashboard for entity_id " +
		"references, then report the ones that no longer map to a live Home Assistant entity. The line " +
		"above the findings names what was searched, with counts; the options of config entries other " +
		"than helpers are not read (the companion reads the helper domains alone here), and a companion " +
		"older than v2026.11.4 reads the include graph alone, which the answer says. " +
		"The live set is the union of the entity registry and the current states, so state-only entities " +
		"(sun.sun, zone.home, weather.*, template sensors) are not falsely flagged.\n\n" +
		"Conservative by design: only values in known entity-holding positions are checked " +
		"(entity_id/entity in config; entity/entities/badges/camera_image in dashboards), so service " +
		"names like `light.turn_on` are never mistaken for entities; an ESPHome node is read like a config " +
		"file, a helper's options by the keys its config flow keeps entities under (entities, entity_ids, " +
		"entity_id, source, heater, target_sensor, …). Two blind spots are the accepted " +
		"trade for zero false positives: entities embedded in templates (`{{ states('sensor.x') }}`) and " +
		"entities under non-standard custom-card keys are not detected. validate reports; it does not fix " +
		"— rename each dangling id with `hactl ref replace <old> <new>`.\n\n" +
		"The energy configuration is checked too (its entity-shaped statistic ids). A reference to a " +
		"restored ghost — registered, only its restored state left, the entities `ent delete` removes — " +
		"is reported with status ghost, and counts toward --exit-code; --ghosts=false counts it as live.\n\n" +
		"validate reads these sources: the entity registry and live states (whose union is the live set), " +
		"the config files, the ESPHome node files and the helpers' options, every dashboard, the energy " +
		"configuration, and — for the ghost rule — the " +
		"config entries. Any source it could not read makes the answer partial, " +
		"and the answer says so: in plain text the report body names each unread source, why, and how " +
		"many dashboards of how many were swept. Under --exit-code or --json — where the answer is a CI " +
		"verdict or a parsed document and a warning on stderr is invisible — a partial sweep instead " +
		"REFUSES with a non-zero exit and certifies nothing, unless --allow-partial is given.\n\n" +
		"Live states are the one source that is stricter than that, and deliberately so: without them " +
		"the registry alone omits every state-only entity and would report all of them as dangling, " +
		"which is not a usable answer to hand anyone. So an unreadable /api/states refuses in EVERY " +
		"mode, plain text included, unless --allow-partial. The other three degrade the answer without " +
		"destroying it — a missing registry, for instance, costs the live set its disabled and " +
		"currently-unloaded entities, so references to those are reported dangling when they are not. " +
		"An auto-generated default dashboard is not a partial sweep at all: HA holds no config for it, " +
		"so it has no references to miss.\n\n" +
		"A companion that cannot be discovered is NOT one of those four sources degrading, and " +
		"--allow-partial does not cover it. The companion is the transport the config half is read " +
		"over, and validate connects to it before it reads anything at all, so a discovery failure " +
		"aborts the command in every mode — on an install without the add-on (HA Container, HA Core) " +
		"validate does not run.",
	Args: takesNone(),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runRefValidate(cmd.Context(), cmd.OutOrStdout())
	},
}

func init() {
	refScanCmd.Flags().BoolVar(&flagRefAllowPartial, "allow-partial", false,
		"search whatever could be read when a source is unavailable — the config files (or some of "+
			"them), or a dashboard whose config cannot be fetched. Without it, plain text still answers "+
			"and states the scope beside the hits, while --json refuses: its document is a bare array "+
			"of rows with nowhere to say the search was incomplete")
	refReplaceCmd.Flags().BoolVar(&flagRefConfirm, "confirm", false, "actually apply changes (default is dry-run)")
	refReplaceCmd.Flags().BoolVar(&flagRefAllowPartial, "allow-partial", false,
		"rename in whatever can be scanned and written even when some dashboards cannot be "+
			"(references in those dashboards are left unchanged)")
	refValidateCmd.Flags().BoolVar(&flagRefExitCode, "exit-code", false, "exit 1 if any dangling reference is found (for CI/pre-commit gating)")
	refValidateCmd.Flags().BoolVar(&flagRefGhosts, "ghosts", true,
		"report a reference to a restored ghost (registered, state restored, nothing provides it — the "+
			"entities `ent delete` removes) with status ghost; --ghosts=false counts a ghost as live")
	refValidateCmd.Flags().BoolVar(&flagRefAllowPartial, "allow-partial", false,
		"answer from what could be read when a source of the sweep is unavailable — the entity registry, "+
			"live states, config files, or a dashboard whose config cannot be fetched (without it, "+
			"--exit-code and --json refuse rather than certify a partial sweep, and unreadable live "+
			"states refuse in every mode, because the registry alone would report every state-only "+
			"entity as dangling). Does not cover a companion that cannot be discovered: that is the "+
			"transport the config half is read over, not a source that degrades, so validate aborts "+
			"before it reads anything, in every mode")
	refCmd.AddCommand(refScanCmd, refReplaceCmd, refValidateCmd)
	rootCmd.AddCommand(refCmd)
}

// refSources bundles the connections a ref command needs: a live WS client for
// dashboards (and the entity registry), a companion client for config files, and
// a REST client for /api/states (used by `ref validate` to build the live set).
type refSources struct {
	ws   *haapi.WSClient
	cc   *companion.Client
	rest *haapi.Client
}

func (s *refSources) close() {
	if s.ws != nil {
		_ = s.ws.Close()
	}
}

// connectRefSources connects to HA over WebSocket and discovers the companion.
func connectRefSources(ctx context.Context) (*refSources, error) {
	cfg, err := config.Load(flagDir)
	if err != nil {
		return nil, err
	}
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return nil, fmt.Errorf("connecting to HA: %w", connErr)
	}
	companionURL, err := companion.Discover(ctx, cfg, ws)
	if err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("companion discovery: %w", err)
	}
	cc := companion.New(companionURL, cfg.CompanionToken).WithIngressAuth(ws)
	rest := haapi.New(cfg.URL, cfg.Token)
	return &refSources{ws: ws, cc: cc, rest: rest}, nil
}

// refRow is one merged reference across sources for `ref scan`.
type refRow struct {
	source   string // "config" | "esphome" | "entries" | "dashboard"
	location string
	path     string
	entry    companion.EntryRef // an entries hit's helper, for the text location
}

func runRefScan(ctx context.Context, w io.Writer, target string) error {
	// A target the matcher cannot honour is the caller's mistake, not a source
	// that went unread, and it ends the command before anything is contacted
	// (the client enforces the same rule for every other caller of the route).
	if err := companion.RefTargetError(target); err != nil {
		return err
	}

	src, err := connectRefSources(ctx)
	if err != nil {
		return err
	}
	defer src.close()

	var rows []refRow
	var scope sweepScope
	var coverage searchCoverage

	// Config files (companion). This half is 21 of the 24 references to a
	// typical id on a real instance, and its failure used to reach the caller
	// only as a slog.Warn — so `ref scan <id> --json --timeout 2s` returned the
	// three dashboard hits as a complete-looking array at exit 0 (#34).
	//
	// It searches every source the companion has (D-263): the include graph,
	// the ESPHome node files and the options of every config entry.
	scope.askedIDs = []string{target}
	if scan, scanErr := src.cc.RefScan(ctx, target, refSearchSources, scope.askedIDs); scanErr != nil {
		scope.configErr = scanErr
	} else {
		recordSkipped(&scope, scan.Skipped)
		coverage.searched = scan.Searched
		for _, h := range scan.Hits {
			rows = append(rows, refRow{h.Ref().SourceOrConfig(), h.Location, h.Path, h.Ref()})
		}
	}

	// Dashboards (WS).
	dashboards, err := src.ws.DashboardList(ctx)
	if err != nil {
		return fmt.Errorf("listing dashboards: %w", err)
	}
	hits, dashScope := scanDashboards(ctx, src.ws, dashboardScanTargets(dashboards), target)
	scope.dash = dashScope
	coverage.dashboards = dashScope.scanned
	for _, h := range hits {
		rows = append(rows, refRow{source: "dashboard", location: h.dashboard, path: h.path})
	}

	// The energy configuration (D-285), read by hactl itself: every string in
	// it that IS the target, under any key.
	energyRows, energyWords, energyErr := scanEnergyReferences(ctx, src.ws, target)
	scope.energyErr = energyErr
	coverage.energy = energyWords
	rows = append(rows, energyRows...)

	// `ref scan` answers "where is X?", so it still answers over what it could
	// read — but it says so where the answer goes (D-7 as amended): in the body
	// for a person, and by refusing under --json, where the document is a bare
	// array with nowhere to put the caveat (H-10).
	if gateErr := searchScopeGateError(scope, flagRefAllowPartial, bareArrayJSON); gateErr != nil {
		return gateErr
	}
	reportSweepScope(w, scope)

	if len(rows) == 0 {
		// Same D-10 rule as runDashGrep's miss: name the matching contract
		// instead of claiming a verified negative for a query never run. A
		// partial scan is the purest form of a query never run, so it gets the
		// honest sentence instead: on the reference instance this message
		// claimed an id with two config references was referenced nowhere.
		if scope.partial() {
			return emitEmptyList(w, "no reference to "+target+" in what could be scanned "+
				"(see the partial-sweep note above — the rest was not searched)")
		}
		return emitEmptyList(w, target+": not referenced as an id in "+coverage.searchedWords()+
			" ("+coverage.notSearchedWords()+"; scan matches ids, not free text — for a term or fragment: hactl grep "+target+")")
	}

	// The text answer says what it searched above the rows (D-263 (b)); --json
	// stays the bare array (D-7), whose rows say their source.
	if !flagJSON {
		_, _ = fmt.Fprintln(w, coverage.headerLine())
	}
	tbl := &format.Table{
		Headers: []string{"source", "location", "path"},
		Rows:    make([][]string, len(rows)),
	}
	for i, r := range rows {
		location := r.location
		if !flagJSON {
			location = hitLocationText(r.location, r.entry)
		}
		tbl.Rows[i] = []string{r.source, location, r.path}
	}
	return tbl.Render(w, format.RenderOpts{Top: topRows(), Full: true, JSON: flagJSON})
}

// scanEnergyReferences is `ref scan`'s energy half (D-285): the rows for every
// string of the energy configuration equal to target, and the half's words
// for the `searched:` line. No configuration is a complete zero; any other
// failure is returned for the scope.
func scanEnergyReferences(ctx context.Context, ws *haapi.WSClient, target string) ([]refRow, string, error) {
	doc, err := ws.EnergyPrefsDocument(ctx)
	switch {
	case isEnergyAbsent(err):
		return nil, "energy none (not set up)", nil
	case err != nil:
		return nil, "energy unread", fmt.Errorf("energy/get_prefs: %w", err)
	}
	var rows []refRow
	walkEnergyStrings(doc, "", func(path, value string) {
		if value == target {
			rows = append(rows, refRow{source: "energy", location: "energy", path: path})
		}
	})
	return rows, "energy", nil
}

// dashReplacePlan is one dashboard's pending rewrite for `ref replace`.
type dashReplacePlan struct {
	label   string
	urlPath string
	// stored is the config as read, result the config to save; their diff is
	// the policy plan's dashboard part (D-66).
	stored   any
	result   any
	changed  []jsonwalk.Path
	writable bool
}

// refReplaceWithOptions is `ref replace`'s entrypoint with the two behaviour
// switches as explicit parameters, so a composing command (`ent rename`) can
// drive the rewrite half without mutating another command's flag globals.
func refReplaceWithOptions(ctx context.Context, w io.Writer, oldVal, newVal string, confirm, allowPartial bool) error {
	return refReplaceRun(ctx, w, oldVal, newVal, confirm, allowPartial, nil, false, nil)
}

// energyRead is one read of the energy configuration for a rewrite (D-340,
// D-359): the references found there, which hactl never writes; the
// `searched:` header's words for it; and the error when it could not be read.
type energyRead struct {
	hits  []companion.UnwritableHit
	words string
	err   error
}

// refReplaceEnergy reads the energy configuration as `ref scan` does (D-285)
// and turns every hit into a reference the rewrite reports and does not write.
func refReplaceEnergy(ctx context.Context, ws *haapi.WSClient, oldVal, newVal string) *energyRead {
	rows, words, err := scanEnergyReferences(ctx, ws, oldVal)
	return &energyRead{hits: energyUnwritable(rows, oldVal, newVal), words: words, err: err}
}

// refReplaceRun is ref replace. checked is the plan a composing command (`ent
// rename`) already checked in this invocation, before its own first write; nil
// when the rewrite checks its own plan (D-77): under a profile a confirmed run
// first asks the companion for the rewrite as a dry run, checks it, and only
// then sends the real one. prechecked says the composing command already
// refused the references the companion does not write (`ent rename` does, from
// its scan, before the registry update), so this run asks no dry run for them.
// energy is the composing command's own read of the energy configuration
// (`ent rename`, D-340), so a rename reads it once; nil when this run reads it
// itself (D-359). Its hits are listed with the companion's unwritable rows.
func refReplaceRun(ctx context.Context, w io.Writer, oldVal, newVal string, confirm, allowPartial bool,
	checked *refCheckedPlan, prechecked bool, energy *energyRead) error {
	// Both sides before anything is contacted: `ref replace . X` planned 2747
	// rewrites of real config files on the reference instance, because `\b.\b`
	// matches the dot inside every id. The client refuses this too — this is the
	// same rule, called early so the refusal costs no connection (H-2: the
	// preview refuses exactly what --confirm would).
	if err := companion.RefTargetError(oldVal); err != nil {
		return err
	}
	if err := companion.RefTargetError(newVal); err != nil {
		return err
	}

	src, err := connectRefSources(ctx)
	if err != nil {
		return err
	}
	defer src.close()

	// --- Dashboard side first: read-only planning (D-6) ---
	// The whole dashboard plan is computed before the companion writes
	// anything, so a partial-scan or yaml-mode refusal aborts with nothing
	// written anywhere.
	dashboards, err := src.ws.DashboardList(ctx)
	if err != nil {
		return fmt.Errorf("listing dashboards: %w", err)
	}
	plans, scope := planDashboardReplacements(ctx, src.ws, dashboards, oldVal, newVal)
	// The energy configuration (D-359): read as `ref scan` reads it, never
	// written — every hit is a reference this run reports and leaves.
	if energy == nil {
		energy = refReplaceEnergy(ctx, src.ws, oldVal, newVal)
	}
	sweep := sweepScope{askedIDs: []string{oldVal}, dash: scope, energyErr: energy.err}

	// A dashboard or an energy configuration that could not be read means the
	// rename cannot claim to cover every reference — a silent skip here is
	// exactly the failure this command exists to prevent (mirrors `ref
	// validate`'s asymmetric-failure design: partial is refused unless
	// explicitly allowed). Under --allow-partial the report names what went
	// unread (D-359).
	if sweep.partial() && !allowPartial {
		return fmt.Errorf("%s could not be read, so this rename cannot claim to cover every reference; "+
			"nothing was renamed. Re-run with --allow-partial to rename in what could be read: %s",
			strings.Join(sweep.unreadSources(), " and "), renameScopeDetail(sweep))
	}

	// References found in YAML-mode dashboards cannot be rewritten over the
	// API. A confirmed run that proceeded anyway would leave them dangling, so
	// it refuses up front — before the companion writes the config half.
	skippedHits, skippedLabels := unwritableHits(plans)

	// A confirmed run must know what the companion finds and does not write — a
	// reference in an ESPHome node or a config entry's options (D-263 (e),
	// companion C-19) — before its first write, and the write's own answer says
	// so only after the config files are written. So it asks for the dry run
	// first, unless --allow-partial already accepted them: the same dry run a
	// profile's check reads (D-77).
	//
	// Without a profile a YAML-mode hit refuses the run on its own, before the
	// companion is contacted at all (D-6); under one, the plan's check comes
	// first, as before, and the refusal names every kind of hit.
	checkPlan := confirm && checked == nil && policySession != nil
	refuseUnwritable := confirm && !allowPartial
	if refuseUnwritable && skippedHits > 0 && !checkPlan && len(energy.hits) == 0 {
		return yamlHitsError(skippedHits, skippedLabels, oldVal)
	}
	var dry *companion.RefReplaceResponse
	if checkPlan || (refuseUnwritable && !prechecked) {
		if dry, err = src.cc.RefReplace(ctx, oldVal, newVal, true, refSearchSources, []string{oldVal}); err != nil {
			return fmt.Errorf("companion ref replace (use `hactl dash replace` for dashboard-only renames): %w", err)
		}
	}

	// The plan, under a profile (D-77): a confirmed run checks the companion's
	// dry run of the same {old, new} before its first write. With no profile
	// nothing is asked or checked (D-58).
	if checkPlan {
		if checked, err = checkRefReplacePlan(ctx, w, src.cc, oldVal, newVal, dry.Changes, plans, false); err != nil {
			return err
		}
	}

	if refuseUnwritable {
		var dryUnwritable []companion.UnwritableHit
		if dry != nil {
			dryUnwritable = dry.Unwritable
		}
		dryUnwritable = append(slices.Clone(dryUnwritable), energy.hits...)
		if refusal := unwritableRefusal(oldVal, skippedHits, skippedLabels, dryUnwritable); refusal != nil {
			return refusal
		}
	}

	// --- Config side (companion) ---
	// A write that silently skips config files is exactly the failure this tool
	// exists to prevent, so a companion error aborts before anything is written.
	cfgResp, err := src.cc.RefReplace(ctx, oldVal, newVal, !confirm, refSearchSources, []string{oldVal})
	if err != nil {
		return fmt.Errorf("companion ref replace (use `hactl dash replace` for dashboard-only renames): %w", err)
	}

	// The preview checks the plan its answer describes before it prints it
	// (H-29's command layer), exactly as --confirm checks it above.
	var note *planPolicyNote
	if !confirm && policySession != nil {
		var plan *refCheckedPlan
		if plan, err = checkRefReplacePlan(ctx, w, src.cc, oldVal, newVal, cfgResp.Changes, plans, true); err != nil {
			return err
		}
		note = plan.note
	}

	return finishRefReplace(ctx, w, src, refReplaceOutcome{
		oldVal: oldVal, newVal: newVal, confirm: confirm, allowPartial: allowPartial,
		plans: plans, skippedHits: skippedHits, skippedLabels: skippedLabels,
		cfgResp: cfgResp, note: note, checked: checked, dashboardsScanned: scope.scanned, energy: energy,
		sweep: sweep,
	})
}

// refReplaceOutcome is what ref replace knows once the companion answered.
type refReplaceOutcome struct {
	oldVal, newVal        string
	confirm, allowPartial bool
	plans                 []dashReplacePlan
	skippedHits           int
	skippedLabels         []string
	cfgResp               *companion.RefReplaceResponse
	note                  *planPolicyNote
	checked               *refCheckedPlan
	dashboardsScanned     int
	// energy is the read of the energy configuration (D-340, D-359).
	energy *energyRead
	// sweep is what the run read outside the companion: the dashboards and
	// the energy configuration, with what went unread (D-359).
	sweep sweepScope
}

// finishRefReplace reports the rewrite: it refuses a preview over unread
// config files, saves the dashboards of a confirmed run, renders the report and
// names what the run could not do.
func finishRefReplace(ctx context.Context, w io.Writer, src *refSources, o refReplaceOutcome) error {
	oldVal, newVal, confirm, allowPartial, cfgResp := o.oldVal, o.newVal, o.confirm, o.allowPartial, o.cfgResp
	// What the run found and does not write: the companion's rows, then the
	// energy configuration's (D-340, D-359).
	unwritable := append(slices.Clone(cfgResp.Unwritable), o.energy.hits...)
	// The same failure one level in: the companion answers 200 and names, in
	// `skipped`, each file the walk could not read. A file that keeps the old id
	// is a dangling pointer left behind a success message — the companion's own
	// docstring says so.
	//
	// The DRY RUN refuses, and that is the gate that matters: a first --confirm
	// is refused non-interactively (confirmGuard), so the preview is what a
	// caller sees first, and it refuses with nothing written anywhere. A
	// confirmed run cannot refuse here — the companion has already written the
	// files it could read — so it says what it did and what it could not, and
	// never that nothing was renamed.
	cfgSkipped := sweepScope{askedIDs: []string{oldVal}}
	recordSkipped(&cfgSkipped, cfgResp.Skipped)
	if cfgSkipped.partial() && !allowPartial && !confirm {
		return fmt.Errorf("%s could not be read (%v), so this rename cannot claim to cover every "+
			"reference and nothing was renamed. Re-run with --allow-partial to rename in what could be read",
			cfgSkipped.configHalfName(), cfgSkipped.configReason())
	}

	total := len(cfgResp.Changes)
	for _, p := range o.plans {
		total += len(p.changed)
	}
	coverage := searchCoverage{searched: cfgResp.Searched, dashboards: o.dashboardsScanned, energy: o.energy.words}
	// Everything that went unread, the companion's skipped files included, is
	// named where the answer is read (D-359): the `partial sweep:` lines in
	// text, `unread` in a --json preview, the log beside a --json report.
	report := o.sweep
	recordSkipped(&report, cfgResp.Skipped)
	if total == 0 && len(unwritable) == 0 {
		reportSweepScope(w, report)
		return emitEmptyList(w, fmt.Sprintf("%q not found in %s (%s)", oldVal, coverage.searchedWords(), coverage.notSearchedWords()))
	}

	if !flagJSON {
		// What it found and does not write is counted apart (D-263 (e)): the
		// occurrences are what the rename moves.
		notWritten := ""
		if n := len(unwritable); n > 0 {
			notWritten = fmt.Sprintf("; not written: %d (%s)", n, unwritableCounts(unwritable))
		}
		if confirm {
			_, _ = fmt.Fprintf(w, "renamed %q → %q (%d occurrence(s))%s\n", oldVal, newVal, total, notWritten)
		} else {
			_, _ = fmt.Fprintf(w, "dry-run: would rename %q → %q (%d occurrence(s))%s\n", oldVal, newVal, total, notWritten)
			writePolicyNoteLine(w, o.note)
		}
		_, _ = fmt.Fprintln(w, coverage.headerLine())
	}
	if !flagJSON || confirm {
		reportPartialSources(w, report)
	}
	unread := ""
	if report.partial() {
		unread = renameScopeDetail(report)
	}

	rows, saveErrs := buildReplaceRows(ctx, src.ws, cfgResp.Changes, o.plans, confirm)
	for _, u := range unwritable {
		rows = append(rows, []string{u.Ref().SourceOrConfig(), u.Location, u.Path, "skipped: " + u.Reason})
	}
	// A file the companion could not read but whose text does not contain the
	// old value is no gap (D-347); its row says it went unread, and why that
	// does not matter.
	rows = append(rows, ruledOutReplaceRows(cfgSkipped)...)

	// A confirmed write that changed a file its checked plan did not list is
	// reported after the fact (D-77, A-7): under --json the refusal is the
	// run's one document, in text it follows the report.
	outside := writtenOutsidePlan(refReplaceAction(oldVal, newVal), o.checked, cfgResp.Changes)
	if outside != nil && flagJSON {
		return renderWrittenOutsidePlan(w, outside)
	}
	if err := renderReplaceReport(w, rows, oldVal, newVal, total, len(unwritable), unread, confirm, o.note); err != nil {
		return err
	}
	if !flagJSON {
		noteReformattedFiles(w, cfgResp.Changes, confirm)
	}
	if outside != nil {
		return renderWrittenOutsidePlan(w, outside)
	}

	// The preview fails exactly where the confirmed run would (H-2): yaml-mode
	// hits and references the companion does not write made the confirmed run
	// refuse above, so the dry run reports the same refusal — after rendering
	// the plan, so the caller sees what is stuck.
	if !confirm && !allowPartial {
		if refusal := unwritableRefusal(oldVal, o.skippedHits, o.skippedLabels, unwritable); refusal != nil {
			return refusal
		}
	}
	// A confirmed run over a config half with an unread file is a partial rename
	// that already happened. It cannot be undone by refusing, so the report
	// stands and the error names the files that kept the old id — the one thing
	// a success message must not swallow.
	if confirm && cfgSkipped.partial() {
		return fmt.Errorf("renamed what could be read, but %s could not be read (%v) and may still "+
			"reference %q; fix those files and re-run `hactl ref replace %q %q --confirm` (idempotent)",
			cfgSkipped.configHalfName(), cfgSkipped.configReason(), oldVal, oldVal, newVal)
	}
	// A confirmed run can still meet a reference it does not write that its
	// check before the write did not see (one written in the moment between,
	// or `ent rename`'s scan racing the rewrite). The rename stands; the error
	// names what kept the old id.
	if confirm && !allowPartial && len(cfgResp.Unwritable) > 0 {
		return fmt.Errorf("renamed what hactl writes, but %d reference(s) to %q sit where it does not write (%s) "+
			"and still name it; change them by hand", len(cfgResp.Unwritable), oldVal,
			unwritableCounts(cfgResp.Unwritable))
	}
	// A confirmed run whose dashboard saves failed is a partial rename: the
	// config half is written, so say so loudly. Re-running is idempotent (the
	// literal is gone from config, so only dashboards get rewritten on retry).
	if confirm && len(saveErrs) > 0 {
		return fmt.Errorf("config files were updated, but %d dashboard(s) failed to save (%s); re-run "+
			"`hactl ref replace %q %q --confirm` (idempotent) once HA is reachable",
			len(saveErrs), strings.Join(saveErrs, "; "), oldVal, newVal)
	}
	return nil
}

// ruledOutReplaceRows is one `ref replace` row per ruled-out file (D-347):
// source config, no path, status "unread: unparseable; text does not contain
// sensor.x".
func ruledOutReplaceRows(scope sweepScope) [][]string {
	rows := make([][]string, 0, len(scope.configRuledOut))
	for _, f := range scope.configRuledOut {
		rows = append(rows, []string{companion.RefSourceConfig, f.Location, "",
			"unread: " + f.Reason + "; " + strings.TrimPrefix(scope.ruledOutText(), "its ")})
	}
	return rows
}

// renderReplaceReport renders the merged rows as a table, a dry-run plan
// object under --json, or the plain table for a confirmed run.
// unread names what went unread for a --json preview (D-359); "" when nothing.
func renderReplaceReport(w io.Writer, rows [][]string, oldVal, newVal string, total, unwritable int, unread string,
	confirm bool, note *planPolicyNote) error {
	// Under --json a preview and a completed rename used to return structurally
	// identical documents, differing only in a `status` cell reading "pending"
	// rather than "applied". A caller must be able to tell a plan from a result
	// by looking at the object, not by remembering which flags it passed
	// (H-2), so the preview renders as a plan whose details carry the rows.
	if !confirm && flagJSON {
		return dryRun(fmt.Sprintf("rename %q to %q", oldVal, newVal)).
			with("from", oldVal).
			with("to", newVal).
			with("occurrences", total).
			withIf(unwritable > 0, "not_written", unwritable).
			withIf(unread != "", "unread", unread).
			with("rows", rows).
			withPolicy(note).
			render(w)
	}

	tbl := &format.Table{
		Headers: []string{"source", "location", "path", "status"},
		Rows:    rows,
	}
	if err := tbl.Render(w, format.RenderOpts{Full: true, JSON: flagJSON}); err != nil {
		return err
	}

	if !confirm && !flagJSON {
		_, _ = fmt.Fprintln(w, "use --confirm to apply")
	}
	return nil
}

// unwritableHits counts the pending changes that sit in dashboards hactl
// cannot save back, and names those dashboards.
func unwritableHits(plans []dashReplacePlan) (int, []string) {
	var n int
	var labels []string
	for _, p := range plans {
		if !p.writable {
			n += len(p.changed)
			labels = append(labels, p.label)
		}
	}
	return n, labels
}

// yamlHitsError is the loud half of D-6: references in YAML-mode dashboards
// would survive a confirmed rename as dangling pointers, so the run refuses
// unless the caller explicitly accepts a partial rename.
func yamlHitsError(n int, labels []string, oldVal string) error {
	return fmt.Errorf("%d reference(s) to %q sit in YAML-mode dashboard(s) hactl cannot write (%s); a "+
		"confirmed rename would leave them dangling, so nothing was renamed. Rename them in the "+
		"dashboards' YAML files, or re-run with --allow-partial to rename everywhere else",
		n, oldVal, strings.Join(labels, ", "))
}

// planDashboardReplacements computes the pending rewrite for every dashboard,
// recording which are writable, and returns the scope the walk covered.
//
// It reads dashboards through the one shared walk (walkDashboardConfigs), so
// every dashboard is classified rather than fetched blindly (D-6): a stored
// config joins the plan as writable; a dashboard HA holds no config for has no
// references either — a complete answer of zero hits, not a failure; any other
// failure lands in the scope's unscanned list for the caller to surface.
//
// A LISTED default (url_path "lovelace", see dashboardScanTargets) is scanned
// once, under its own entry, and its writability comes from that entry's mode:
// `yaml` when configuration.yaml pins it, `storage` when HA's own migration
// moved a stored default into the collection. Only an UNLISTED default reaches
// the visitor under the "" pseudo-target, and nothing but storage mode produces
// an unlisted default — so the empty url_path is exactly the writable case.
func planDashboardReplacements(ctx context.Context, ws *haapi.WSClient, dashboards []haapi.LovelaceDashboard, oldVal, newVal string) (plans []dashReplacePlan, scope dashboardScanScope) {
	modeByPath := make(map[string]string, len(dashboards))
	for _, d := range dashboards {
		modeByPath[d.URLPath] = d.Mode
	}

	scope = walkDashboardConfigs(ctx, ws, dashboardScanTargets(dashboards), func(t dashScanTarget, root any) {
		result, changed := jsonwalk.Replace(root, oldVal, newVal)
		if len(changed) == 0 {
			return
		}
		plans = append(plans, dashReplacePlan{
			label:    t.label,
			urlPath:  t.urlPath,
			stored:   root,
			result:   result,
			changed:  changed,
			writable: t.urlPath == "" || modeByPath[t.urlPath] == dashboardStorageMode,
		})
	})
	return plans, scope
}

// buildReplaceRows renders the merged config+dashboard change rows, applying the
// dashboard writes when confirm is set. Config changes are already applied (or
// dry-run reported) by the companion before this is called. saveErrs carries
// the confirmed saves that failed, one entry per dashboard.
func buildReplaceRows(ctx context.Context, ws *haapi.WSClient, configChanges []companion.RefChange, plans []dashReplacePlan, confirm bool) (rows [][]string, saveErrs []string) {
	configStatus := "pending"
	if confirm {
		configStatus = "applied" // the companion already wrote the files
	}
	for _, c := range configChanges {
		status := configStatus
		if c.Reformatted {
			status += reformattedStatus(confirm)
		}
		rows = append(rows, []string{"config", c.Location, c.Path, status})
	}
	for _, p := range plans {
		status := dashboardStatus(ctx, ws, p, confirm)
		if confirm && strings.HasPrefix(status, "error: ") {
			saveErrs = append(saveErrs, p.label+": "+strings.TrimPrefix(status, "error: "))
		}
		for _, path := range p.changed {
			rows = append(rows, []string{"dashboard", p.label, path.String(), status})
		}
	}
	return rows, saveErrs
}

// reformattedStatus is the suffix a config row's status carries when the
// companion re-serialized (or, in a dry run, would re-serialize) its file whole.
func reformattedStatus(confirm bool) string {
	if confirm {
		return " (file re-serialized whole)"
	}
	return " (would re-serialize the file whole)"
}

// noteReformattedFiles names, after the table, every file the companion
// re-serialized whole rather than splicing (hactl-companion#88) — the replace
// counterpart of warnIfReformatted. The row says it per change; the note says
// what it costs, once per file, where a reader of a long table will see it.
func noteReformattedFiles(w io.Writer, changes []companion.RefChange, confirm bool) {
	seen := map[string]bool{}
	for _, c := range changes {
		if !c.Reformatted || seen[c.Location] {
			continue
		}
		seen[c.Location] = true
		if confirm {
			_, _ = fmt.Fprintf(w, "note: %s was re-serialized whole, not just the replaced values — "+
				"formatting elsewhere in %s may have changed\n", c.Location, c.Location)
		} else {
			_, _ = fmt.Fprintf(w, "note: applying would re-serialize %s whole, not just the replaced values — "+
				"formatting elsewhere in %s may change\n", c.Location, c.Location)
		}
	}
}

// dashboardStatus applies a single dashboard's rewrite when confirmed and
// writable, returning the per-dashboard status string for the report.
func dashboardStatus(ctx context.Context, ws *haapi.WSClient, p dashReplacePlan, confirm bool) string {
	if !p.writable {
		// Reaching here without --allow-partial only happens on a dry run —
		// the confirmed run refuses these hits before writing anything.
		return "skipped: yaml-mode (rename it in the dashboard's YAML file)"
	}
	if !confirm {
		return "pending"
	}
	out, err := json.Marshal(p.result)
	if err != nil {
		return "error: " + err.Error()
	}
	// Snapshot the current config before overwriting (asymmetric with the YAML
	// side otherwise, which always backs up first).
	snapshotDashboardBeforeSave(ctx, ws, p.urlPath)
	if err := ws.DashboardConfigSave(ctx, p.urlPath, out); err != nil {
		return "error: " + err.Error()
	}
	return "saved"
}

// --- ref validate ---

// entityIDShapeRe matches the entity_id shape domain.object_id. It is
// deliberately identical to the companion's _ENTITY_ID_RE so both reference
// sources classify leaves the same way. Note the shape also matches service
// names (light.turn_on) — the key allowlists below, not this regex, exclude those.
var entityIDShapeRe = regexp.MustCompile(`^[a-z_]+\.[a-z0-9_]+$`)

func isEntityIDShaped(s string) bool { return entityIDShapeRe.MatchString(s) }

// configEntityKeys / dashEntityKeys are ALLOWLISTS of the mapping keys whose
// entity_id-shaped values are real entity references. An allowlist (not a
// denylist) is deliberate: for a safety sweep, false positives erode trust worse
// than a missed exotic position, so favor precision. Services drop out for free
// — `service`/`action`/`service_template`/`tap_action.service` are simply absent.
// These are conservative by design and miss template-embedded entities and
// non-standard custom-card keys; extend them as real configs reveal gaps.
var (
	configEntityKeys = map[string]bool{"entity_id": true, "entity": true}
	dashEntityKeys   = map[string]bool{
		"entity": true, "entity_id": true, "camera_image": true, "entities": true, "badges": true,
	}
	// helperOptionEntityKeys is the same allowlist for a helper config
	// entry's options (D-310): the option keys the helper domains the
	// companion reads over `entries` (D-10) keep their source entities under,
	// read off each domain's config flow (its EntitySelector fields, HA
	// 2026.11.2; random, template and tod have none). A
	// template helper's `state` and the like are Jinja, the blind spot config
	// files have too, so they are not on it.
	helperOptionEntityKeys = map[string]bool{
		// filter, history_stats, statistics, switch_as_x, threshold, trend
		"entity_id": true, "entity": true,
		"entities":   true, // group
		"entity_ids": true, // min_max
		"source":     true, // derivative, integration, utility_meter
		// generic_thermostat; target_sensor and humidifier also generic_hygrostat
		"heater": true, "target_sensor": true, "humidifier": true,
		// mold_indicator
		"indoor_temp_sensor": true, "outdoor_temp_sensor": true, "indoor_humidity_sensor": true,
	}
)

// entityPosition reports whether a /v1/ref/entities row sits in a known
// entity-holding position of its source (D-310): an ESPHome node file names
// Home Assistant entities under the same keys as a config file
// (`platform: homeassistant` + `entity_id`, an action's `entity_id`), a
// helper's options under helperOptionEntityKeys.
func entityPosition(e *companion.RefEntity) bool {
	if e.Ref().SourceOrConfig() == companion.RefSourceEntries {
		return helperOptionEntityKeys[e.Key]
	}
	return configEntityKeys[e.Key]
}

// danglingRef is one entity reference found in a known entity position whose
// value is not in the live set.
type danglingRef struct {
	source   string // "config" | "esphome" | "entries" | "dashboard" | "energy"
	location string
	path     string
	entity   string
	status   string             // refStatusDangling | refStatusGhost (D-287)
	entry    companion.EntryRef // an entries row's helper, for the text location
}

// The two statuses of a `ref validate` row (D-287).
const (
	refStatusDangling = "dangling"
	refStatusGhost    = "ghost"
)

// collectEnergyEntityRefs is validate's energy half (D-285): every
// entity-shaped string of the energy configuration, under any key. No
// configuration is a complete zero.
//
// words is the half's words for the `searched:` line, as ref scan's.
func collectEnergyEntityRefs(ctx context.Context, ws *haapi.WSClient) (refs []danglingRef, words string, err error) {
	doc, err := ws.EnergyPrefsDocument(ctx)
	switch {
	case isEnergyAbsent(err):
		return nil, "energy none (not set up)", nil
	case err != nil:
		return nil, "energy unread", fmt.Errorf("energy/get_prefs: %w", err)
	}
	walkEnergyStrings(doc, "", func(path, value string) {
		if isEntityIDShaped(value) {
			refs = append(refs, danglingRef{source: "energy", location: "energy", path: path, entity: value})
		}
	})
	return refs, "energy", nil
}

// ghostRefs is the rows of refs whose entity is live but a restored ghost by
// `ent delete`'s rule (entDeleteVerdict, D-247). The config entries are read
// only when a candidate names one: the rule needs them for that case alone. An
// entries read that fails leaves those candidates live (the rule cannot say)
// and is returned for the scope.
func ghostRefs(ctx context.Context, src *refSources, world *entDeleteWorld, refs []danglingRef,
	live map[string]bool) ([]danglingRef, error) {
	var candidates []danglingRef
	needEntries := false
	for _, r := range refs {
		reg, registered := world.registry[r.entity]
		st, hasState := world.states[r.entity]
		if !live[r.entity] || !registered || !hasState || !isRestoredAttr(st.Attributes) {
			continue
		}
		candidates = append(candidates, r)
		needEntries = needEntries || reg.ConfigEntryID != ""
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if needEntries && world.entries == nil && world.entriesErr == nil {
		world.entries, world.entriesErr = readConfigEntries(ctx, src.rest)
	}
	var out []danglingRef
	for _, r := range candidates {
		if entDeleteVerdict(r.entity, world) == "" {
			r.status = refStatusGhost
			out = append(out, r)
		}
	}
	return out, world.entriesErr
}

// ghostSummary is the line under the summary that says how much of it is
// ghosts, so the count above stays the one sentence both outputs use (#36).
func ghostSummary(rows []danglingRef) string {
	var ghosts []danglingRef
	for _, r := range rows {
		if r.status == refStatusGhost {
			ghosts = append(ghosts, r)
		}
	}
	if len(ghosts) == 0 {
		return ""
	}
	return fmt.Sprintf("of which %d to %d restored ghost(s) (registered, but only Home Assistant's restored "+
		"state is left; `hactl ent delete` removes them, and --ghosts=false counts them as live)",
		len(ghosts), len(uniqueDanglingEntities(ghosts)))
}

// danglingRefsError makes `ref validate --exit-code` exit non-zero when
// references are found, without treating the finding as a command failure. The
// report is printed before this is returned, and — since the entry point stopped
// discarding the buffer on the error path — actually reaches stdout.
//
// It carries BOTH counts because it used to carry one and name the other: the
// message said "%d dangling reference(s) found" and was constructed with
// `len(uniq)`, the deduplicated ENTITY count. On the reference instance the same
// run's report body said "429 dangling reference(s) to 318 entity(ies)" while
// the summary said "318 dangling reference(s) found" — H-11's reconciliation
// clause, broken between two outputs of one command (#36).
type danglingRefsError struct{ refs, entities int }

func (e *danglingRefsError) Error() string { return danglingSummary(e.refs, e.entities) }

// danglingSummary is the one sentence both outputs use, so the two numbers
// cannot drift into disagreeing about which is which.
func danglingSummary(refs, entities int) string {
	return fmt.Sprintf("%d dangling reference(s) to %d entity(ies)", refs, entities)
}
func (e *danglingRefsError) ExitCode() int { return 1 }

// validateAnswersAMachine reports whether this `ref validate` invocation is
// answering a machine rather than a person. --exit-code makes the answer a CI
// verdict; --json makes it a parsed document (H-10). In both cases a warning on
// stderr is invisible to the consumer, so a silently-partial sweep reads as a
// clean tree — which is the whole of D-7.
func validateAnswersAMachine() bool { return flagRefExitCode || flagJSON }

// validateScanGateError decides whether a source of the sweep that could not be
// read must fail the command. Interactively a partial validate still has value
// and the missing source is stated in the report, so the failure is not fatal.
// But when the answer goes to a machine (validateAnswersAMachine) a
// silently-skipped source makes the certificate vacuous — a companion outage, an
// unreadable dashboard or an entity registry that would not list would each let
// the verdict drift with nothing on stdout to say so — so it is fatal unless the
// caller opts into a partial answer with --allow-partial (the same flag the
// live-set halves take). half names what could not be read: "the entity
// registry", "config files", "1 of 2 dashboard(s)".
//
// THREE of the sweep's four sources take this gate: the entity registry, the
// config files, and the dashboards. Live states do not, and that is deliberate,
// not an oversight to harmonise away. They refuse unconditionally from their own
// branch in liveEntitySet, before any of this runs, so a states failure only ever
// reaches here-and-beyond because --allow-partial was given — which this gate
// would wave through anyway. Folding them in would mean an "always refuses"
// posture flag plus a second message body, because the thing that has to be
// explained is different in kind: not "a piece of the tree went unread" (this
// function's sentence) but "the live set that is left is unusable, and every
// state-only entity in the tree would be reported dangling". Two messages behind
// one boolean is not one gate shape; it is two gates sharing a name.
//
// What IS universal — the rule a source added later must satisfy, and the one
// the registry broke — is one line down: every source is recorded in
// sweepScope, so it reaches the reader through reportSweepScope. The
// registry sat outside both, warning to a channel no machine reads. Take this
// gate too, unless the source is unusable-in-kind the way live states are; if it
// is, refuse where you read it and say why there, as liveEntitySet does.
func validateScanGateError(half string, cause error, answersAMachine, allowPartial bool) error {
	if cause == nil || !answersAMachine || allowPartial {
		return nil
	}
	return fmt.Errorf("%s could not be read, so this run cannot certify anything is free of dangling "+
		"references and nothing was certified: %w; re-run with --allow-partial to validate against what "+
		"could be read", half, cause)
}

// sweepScope is what one sweep over the instance actually covered: which halves
// of the live entity set could be read, how much of the config half the
// companion could read, and which dashboards. EVERY source a sweep reads is
// carried here and reported by the same code, because they are the same law — a
// source nobody could read makes the whole answer partial, whichever it was.
//
// The registry was the half that proved the point: it degraded the live set at
// slog.Warn and reached neither the gate nor the report, so `--json --exit-code`
// certified a tree against an entity set it knew was incomplete. configSkipped
// is the same lesson one layer along: the config half is ONE wire call over N
// files, so a 200 with a non-empty `skipped` is a partial answer that looks
// complete. D-7 recorded that as a known limit until the companion released the
// field; it has, hactl has decoded it since the v2026.7.9 spec sync, and this is
// the change that reads it.
//
// It is shared by the search commands (`ref scan`, `dash grep`) and the
// certifying ones (`ref validate`, `ref replace`), because "which sources went
// unread" is one question — only what a command DOES about it differs.
type sweepScope struct {
	registryErr   error // non-nil when the entity registry could not be listed
	statesErr     error // non-nil when /api/states could not be read (only reachable with --allow-partial)
	configErr     error // non-nil when the companion could not be asked at all
	configSkipped []companion.SkippedFile
	// configRuledOut are files the companion could not read either, but whose
	// raw text contains none of askedIDs (`mentions: false`, D-347): they hold
	// no reference to those ids, so they are reported and never make the
	// sweep partial. Kept apart from configSkipped, never in it.
	configRuledOut []companion.SkippedFile
	// askedIDs are the ids the sweep sent as `ids`, for the words that say
	// what a ruled-out file's text does not contain.
	askedIDs []string
	dash     dashboardScanScope
	// energyErr is non-nil when the energy configuration could not be read
	// (D-285). An instance without one is not an error: nothing is there.
	energyErr error
	// entriesErr is non-nil when `ref validate` could not list the config
	// entries its ghost rule needs (D-287).
	entriesErr error
}

func (s sweepScope) partial() bool {
	return s.registryErr != nil || s.statesErr != nil || s.configErr != nil ||
		len(s.configSkipped) > 0 || s.dash.partial() || s.energyErr != nil || s.entriesErr != nil
}

// unreadConfigFiles keeps the skips that actually hide references. Every site
// that records a companion walk's `skipped` array goes through it (by way of
// appendUnreadConfigFiles; the policy relabel check directly), so "a target
// that is not there is not a target that went unread" is one rule rather than
// four — see companion.SkippedFile.HidesReferences for why the distinction is
// load-bearing.
func unreadConfigFiles(skipped []companion.SkippedFile) []companion.SkippedFile {
	var out []companion.SkippedFile
	for i := range skipped {
		if skipped[i].HidesReferences() {
			out = append(out, skipped[i])
		}
	}
	return out
}

// recordSkipped records into s one companion answer's `skipped` (D-342, D-347): a
// file it ruled out for the ids asked about goes to configRuledOut, every
// other unread file to configSkipped, each location once. A file is ruled out
// only while every answer that named it said so: a search asks once per chunk
// of ids, and one chunk whose ids the file's text does contain makes it
// unread for the whole sweep, whichever answer came first.
func recordSkipped(s *sweepScope, skipped []companion.SkippedFile) {
	at := func(loc string) func(companion.SkippedFile) bool {
		return func(g companion.SkippedFile) bool { return g.Location == loc }
	}
	for _, f := range unreadConfigFiles(skipped) {
		if f.RuledOut() {
			if !slices.ContainsFunc(s.configSkipped, at(f.Location)) && !slices.ContainsFunc(s.configRuledOut, at(f.Location)) {
				s.configRuledOut = append(s.configRuledOut, f)
			}
			continue
		}
		s.configRuledOut = slices.DeleteFunc(s.configRuledOut, at(f.Location))
		s.configSkipped = appendUnreadConfigFiles(s.configSkipped, []companion.SkippedFile{f})
	}
}

// ruledOutClauses is each ruled-out file in D-347's words: "esphome/bad.yaml
// unread (unparseable) but its text does not contain sensor.x", or "… contains
// none of the 3 ids" when the sweep asked about several. Every surface that
// names such a file says it this way, in text and under --json.
func (s sweepScope) ruledOutClauses() []string {
	out := make([]string, 0, len(s.configRuledOut))
	for _, f := range s.configRuledOut {
		out = append(out, fmt.Sprintf("%s unread (%s) but %s", f.Location, f.Reason, s.ruledOutText()))
	}
	return out
}

// ruledOutText is what a ruled-out file's text lacks: "its text does not
// contain sensor.x", or "its text contains none of the 3 ids".
func (s sweepScope) ruledOutText() string {
	if len(s.askedIDs) == 1 {
		return "its text does not contain " + s.askedIDs[0]
	}
	return fmt.Sprintf("its text contains none of the %d ids", len(s.askedIDs))
}

// appendUnreadConfigFiles adds a companion walk's `skipped` to the unread
// files a sweep has recorded: the skips that hide references
// (unreadConfigFiles), each location once, with the first reason it was given
// (D-342). Every site that records a walk goes through it, so a search that
// asks the companion once per chunk of ids — and hears the same unread file in
// every answer — still counts files, not answers: one file on a real instance
// read "could not read 6 config file(s)".
func appendUnreadConfigFiles(recorded, skipped []companion.SkippedFile) []companion.SkippedFile {
	for _, f := range unreadConfigFiles(skipped) {
		if !slices.ContainsFunc(recorded, func(g companion.SkippedFile) bool { return g.Location == f.Location }) {
			recorded = append(recorded, f)
		}
	}
	return recorded
}

// configExceptWords is the config half's exception clause when the companion
// answered without some files (D-342): " except esphome/bad.yaml
// (unparseable)", several joined with " and "; "" when it skipped none. A
// skipped file is an exception to a source that was searched — every other
// file's hits count — never the whole source unread.
func (s sweepScope) configExceptWords() string {
	if len(s.configSkipped) == 0 {
		return ""
	}
	parts := make([]string, 0, len(s.configSkipped))
	for _, f := range s.configSkipped {
		parts = append(parts, fmt.Sprintf("%s (%s)", f.Location, f.Reason))
	}
	return " except " + strings.Join(parts, " and ")
}

// configReason is the config half's failure as one error, whether the companion
// could not be asked at all or answered over fewer files than the config has.
// Both mean the same thing to a caller: references in what went unread are
// unknown.
func (s sweepScope) configReason() error {
	if s.configErr != nil {
		return s.configErr
	}
	if len(s.configSkipped) == 0 {
		return nil
	}
	parts := make([]string, 0, len(s.configSkipped))
	for _, f := range s.configSkipped {
		parts = append(parts, fmt.Sprintf("%s: %s", f.Location, f.Reason))
	}
	return errors.New(strings.Join(parts, "; "))
}

// configHalfName is what a refusal calls the config half, which is not the same
// sentence in the two shapes: the companion could not be asked at all, or it
// answered without some of the files.
func (s sweepScope) configHalfName() string {
	if s.configErr != nil {
		return "config files"
	}
	return fmt.Sprintf("%d config file(s)", len(s.configSkipped))
}

// unreadSources names each source of this sweep that went unread, in the words
// a refusal has to use. It is what makes one gate able to speak for all of them.
func (s sweepScope) unreadSources() []string {
	var out []string
	if s.registryErr != nil {
		out = append(out, "the entity registry")
	}
	if s.statesErr != nil {
		out = append(out, "live states")
	}
	if s.configErr != nil || len(s.configSkipped) > 0 {
		out = append(out, s.configHalfName())
	}
	if s.dash.partial() {
		out = append(out, fmt.Sprintf("%d of %d dashboard(s)", len(s.dash.unscanned), s.dash.total()))
	}
	if s.energyErr != nil {
		out = append(out, "the energy configuration")
	}
	if s.entriesErr != nil {
		out = append(out, "the config entries")
	}
	return out
}

// searchScopeGateError is the search half of D-7 as amended by WP7.
//
// A search command ("where is X?") answers over what it could read and states
// the scope beside the answer — that is still right, and it is what a person
// sees. Under --json it is not: the document is a bare array of rows, clause (1)
// of H-10 forbids a note beside it, and the caller receives a short list that
// parses perfectly. On the reference instance that was three dashboard hits out
// of twenty-four references, at exit 0; for an id whose references are all in
// config files it was `[]`, which reads as "not referenced anywhere" — a
// verified negative for a query that never ran.
//
// So when the medium cannot carry the caveat, the answer refuses and prints
// nothing, exactly as `ref validate` does — and --allow-partial is the
// acknowledgement, in the same words, on the same flag.
//
// why names what makes the medium unsafe for the caveat, and it differs by
// command: ref scan and dash grep emit a bare array with no field to carry the
// scope, while grep's document has one (`partial`) that a consumer can still
// read past — the refusal must give the reason that is true of its own output.
func searchScopeGateError(scope sweepScope, allowPartial bool, why string) error {
	if !scope.partial() || allowPartial || !flagJSON {
		return nil
	}
	return fmt.Errorf("this answer would be incomplete — %s could not be read — and %s, so nothing was "+
		"printed. Re-run with --allow-partial to search what could be read, or without --json to see the "+
		"scope beside the hits",
		strings.Join(scope.unreadSources(), " and "), why)
}

// bareArrayJSON is searchScopeGateError's reason for a command whose --json is
// a list of rows.
const bareArrayJSON = "--json is a bare array of rows with nowhere to say so"

// reportSweepScope states a partial sweep where the caller will actually see
// it: in the report body. A skip that only reaches slog is invisible in the
// answer, which is how a partial validate could read as a clean tree (D-7) and
// how a partial scan could read as three hits out of twenty-four (#34).
//
// Under --json the scope goes to slog instead, because the document's shape is
// a machine contract (H-10) — and a machine can only reach a partial answer by
// passing --allow-partial, which is itself the acknowledgement.
func reportSweepScope(w io.Writer, scope sweepScope) {
	reportRuledOutFiles(w, scope)
	reportPartialSources(w, scope)
}

// reportPartialSources is reportSweepScope's `partial sweep: …` half: one
// line per unread source in text, the log under --json. `ref replace` has its
// ruled-out files as rows already, so it prints only this half (D-359).
func reportPartialSources(w io.Writer, scope sweepScope) {
	if !scope.partial() {
		return
	}
	if flagJSON {
		slog.Warn("partial sweep (--allow-partial): references in what could not be read are unknown",
			"registry_error", scope.registryErr, "states_error", scope.statesErr,
			"config_error", scope.configReason(), "dashboards_scanned", scope.dash.scanned,
			"dashboards_total", scope.dash.total(), "dashboards_unscanned", scope.dash.unscanned,
			"energy_error", scope.energyErr, "entries_error", scope.entriesErr)
		return
	}
	if scope.registryErr != nil {
		_, _ = fmt.Fprintf(w, "partial sweep: the entity registry could not be listed, so the live set is "+
			"missing every disabled or currently-unloaded entity and references to those are reported "+
			"dangling when they are not:\n  %v\n", scope.registryErr)
	}
	if scope.statesErr != nil {
		_, _ = fmt.Fprintf(w, "partial sweep: live states could not be read, so the live set is missing every "+
			"state-only entity (sun.sun, zone.home, weather.*, template sensors) and references to those "+
			"are reported dangling when they are not:\n  %v\n", scope.statesErr)
	}
	if scope.configErr != nil {
		_, _ = fmt.Fprintf(w, "partial sweep: config files could not be scanned, so references in them "+
			"are unknown:\n  %v\n", scope.configErr)
	}
	// A 200 that skipped files is the case that looks complete: the companion
	// answered, over fewer files than the config has. Named one per line, the
	// way unread dashboards are, because the reader's next question is which.
	if len(scope.configSkipped) > 0 {
		_, _ = fmt.Fprintf(w, "partial sweep: %d config file(s) could not be read, so references in them "+
			"are unknown:\n", len(scope.configSkipped))
		for _, f := range scope.configSkipped {
			_, _ = fmt.Fprintf(w, "  %s: %s\n", f.Location, f.Reason)
		}
	}
	if scope.dash.partial() {
		_, _ = fmt.Fprintf(w, "partial sweep: %d of %d dashboard(s) scanned; %d could not be read, "+
			"so references in them are unknown:\n", scope.dash.scanned, scope.dash.total(), len(scope.dash.unscanned))
		for _, u := range scope.dash.unscanned {
			_, _ = fmt.Fprintf(w, "  %s\n", u)
		}
	}
	if scope.energyErr != nil {
		_, _ = fmt.Fprintf(w, "partial sweep: the energy configuration could not be read, so references in "+
			"it are unknown:\n  %v\n", scope.energyErr)
	}
	if scope.entriesErr != nil {
		_, _ = fmt.Fprintf(w, "partial sweep: the config entries could not be listed, so a reference to a "+
			"restored ghost may be reported as live (--ghosts=false skips this read):\n  %v\n", scope.entriesErr)
	}
}

// reportRuledOutFiles names the files the companion could not read but whose
// text does not contain the ids asked about (D-347). They are no gap, so this
// is no `partial sweep:` line and nothing refuses for it; it is said anyway,
// because the file was not read. A --json document that is a bare array has no
// place for it (H-10), so there it goes to the log.
func reportRuledOutFiles(w io.Writer, scope sweepScope) {
	if len(scope.configRuledOut) == 0 {
		return
	}
	if flagJSON {
		slog.Info("not a gap: config files that could not be read, but hold no reference to what was asked",
			"unread_without_id", strings.Join(scope.ruledOutClauses(), "; "))
		return
	}
	_, _ = fmt.Fprintf(w, "not a gap: these config file(s) could not be read, but %s:\n",
		strings.Replace(scope.ruledOutText(), "its text", "their text", 1))
	for _, f := range scope.configRuledOut {
		_, _ = fmt.Fprintf(w, "  %s: %s\n", f.Location, f.Reason)
	}
}

func runRefValidate(ctx context.Context, w io.Writer) error {
	src, err := connectRefSources(ctx)
	if err != nil {
		return err
	}
	defer src.close()

	var refs []danglingRef
	var scope sweepScope
	answersAMachine := validateAnswersAMachine()

	// The live entity set (registry ∪ states). A states failure has already
	// refused inside liveEntitySet unless --allow-partial; a registry failure
	// leaves a live set that is short every disabled or unloaded entity, which is
	// the same kind of partial as an unread dashboard and takes the same gate —
	// otherwise a machine consumer receives a degraded verdict with nothing on
	// stdout to tell it so (D-7, H-10).
	live, world, err := liveEntitySet(ctx, src, &scope)
	if err != nil {
		return err
	}
	if gateErr := validateScanGateError("the entity registry", scope.registryErr,
		answersAMachine, flagRefAllowPartial); gateErr != nil {
		return gateErr
	}

	// Config files (companion). A companion failure is a warning, not fatal —
	// a partial validate over dashboards alone still has value.
	//
	// A 200 is not automatically a whole answer: the walk names every file it
	// could not read in `skipped` (a renamed !include target, a file the path
	// guard refuses), and references in those are unknown, so the same gate
	// applies to both shapes of the same fact.
	//
	// It reads every source the other reference readers search (D-288,
	// D-310): the include graph, the ESPHome node files and the helpers'
	// options (companion #169; over entries the helper domains alone, D-10).
	// An older companion ignores `sources`, walks the include graph alone and
	// says nothing about it (no `searched`): that is not partial — the answer
	// is complete for what it read, as D-284 rules for the deletes — but the
	// text says the other two were not read.
	var coverage searchCoverage
	refs = append(refs, collectCompanionEntityRefs(ctx, src.cc, &scope, &coverage)...)
	if gateErr := validateScanGateError(scope.configHalfName(), scope.configReason(),
		answersAMachine, flagRefAllowPartial); gateErr != nil {
		return gateErr
	}

	// Dashboards (WS). A dashboard hactl could not read holds unknown
	// references, so certifying the tree over what was readable is exactly the
	// vacuous gate this command exists to be (D-7): refuse before printing
	// anything, so nothing is certified.
	dashboards, err := src.ws.DashboardList(ctx)
	if err != nil {
		return fmt.Errorf("listing dashboards: %w", err)
	}
	dashRefs, dashScope := collectDashboardEntityRefs(ctx, src.ws, dashboardScanTargets(dashboards))
	if gateErr := validateScanGateError(
		fmt.Sprintf("%d of %d dashboard(s)", len(dashScope.unscanned), dashScope.total()),
		dashScope.reason(), answersAMachine, flagRefAllowPartial); gateErr != nil {
		return gateErr
	}
	scope.dash = dashScope
	coverage.dashboards = dashScope.scanned
	refs = append(refs, dashRefs...)

	// The energy configuration (D-285): every entity-shaped string in it is a
	// statistic id, and the recorder's own are entity_ids.
	energyRefs, energyWords, energyErr := collectEnergyEntityRefs(ctx, src.ws)
	coverage.energy = energyWords
	if energyErr != nil {
		scope.energyErr = energyErr
	}
	if gateErr := validateScanGateError("the energy configuration", energyErr,
		answersAMachine, flagRefAllowPartial); gateErr != nil {
		return gateErr
	}
	refs = append(refs, energyRefs...)

	var dangling []danglingRef
	for _, r := range refs {
		if !live[r.entity] {
			r.status = refStatusDangling
			dangling = append(dangling, r)
		}
	}
	// A reference to a restored ghost (D-287): live by the set, gone by every
	// other measure — `ent delete`'s rule, so it is the entity a cleanup takes.
	if flagRefGhosts && world != nil {
		ghosts, entriesErr := ghostRefs(ctx, src, world, refs, live)
		if entriesErr != nil {
			scope.entriesErr = entriesErr
		}
		if gateErr := validateScanGateError("the config entries", entriesErr,
			answersAMachine, flagRefAllowPartial); gateErr != nil {
			return gateErr
		}
		dangling = append(dangling, ghosts...)
	}
	dangling = dedupeSortRefs(dangling)

	// The scope prefixes the findings: whatever follows — a table or a clean
	// bill of health — is only as complete as these lines say it is. The
	// `searched:` line is the companion's own statement of what it read
	// (D-310); --json stays the bare array (D-7), whose rows say their source.
	if !flagJSON && scope.configErr == nil {
		_, _ = fmt.Fprintln(w, validateSearchedLine(coverage))
		_, _ = fmt.Fprintln(w, validateNotCoveredLine(coverage))
	}
	reportSweepScope(w, scope)

	if len(dangling) == 0 {
		if flagJSON {
			return renderValidateTable(w, nil)
		}
		_, _ = fmt.Fprintln(w, "no dangling references found")
		_, _ = fmt.Fprintln(w, "(note: entities embedded in templates like \"{{ states('sensor.x') }}\" are not checked)")
		return nil
	}

	if err := renderValidateTable(w, dangling); err != nil {
		return err
	}

	uniq := uniqueDanglingEntities(dangling)
	if !flagJSON {
		_, _ = fmt.Fprintf(w, "\n%s: %s\n", danglingSummary(len(dangling), len(uniq)), strings.Join(uniq, ", "))
		if line := ghostSummary(dangling); line != "" {
			_, _ = fmt.Fprintln(w, line)
		}
		_, _ = fmt.Fprintln(w, "rename each with `hactl ref replace <old> <new>`")
	}

	if flagRefExitCode {
		return &danglingRefsError{refs: len(dangling), entities: len(uniq)}
	}
	return nil
}

// liveEntitySet builds the set of entity_ids that currently exist, as the union
// of the entity registry (catches disabled and currently-unloaded entities) and
// /api/states (catches state-only entities with no registry entry — sun.sun,
// zone.home, weather.*, template sensors).
//
// Either half that could not be read is recorded in scope, so it reaches the
// report body and the shared machine gate like every other source of the sweep.
// Leaving the registry failure at slog.Warn was the third half D-7 missed: a
// warning is invisible to a machine consumer, so `--json`/`--exit-code` returned
// a clean verdict computed from an entity set hactl knew was incomplete.
//
// The two half-failures are NOT symmetric, and their postures differ to match.
// A missing registry degrades toward FALSE POSITIVES that are still recognisable
// as such — a reference to a disabled or unloaded entity is reported dangling —
// so it takes the shared gate: fatal only when the answer goes to a machine. A
// missing states half is worse in kind: the registry alone omits every
// state-only entity and would flag them all, which is not a usable live set at
// all, so it refuses in EVERY mode, plain text included, unless --allow-partial.
//
// That unconditional refusal below is the sweep's ONE source that does not go
// through validateScanGateError — deliberately, for the reason set out in that
// function's note. What both halves do share is scope: whichever one degraded is
// recorded there, so it reaches the reader.
func liveEntitySet(ctx context.Context, src *refSources, scope *sweepScope) (map[string]bool, *entDeleteWorld, error) {
	live := make(map[string]bool)
	world := &entDeleteWorld{states: map[string]entityState{}, registry: map[string]haapi.EntityRegistryEntry{}}

	reg, regErr := src.ws.EntityRegistryList(ctx)
	if regErr == nil {
		for _, e := range reg {
			if e.EntityID != "" {
				live[e.EntityID] = true
				world.registry[e.EntityID] = e
			}
		}
	}
	states, statesErr := fetchStates(ctx, src.rest)
	if statesErr == nil {
		for _, st := range states {
			live[st.EntityID] = true
			world.states[st.EntityID] = st
		}
	}
	// The ghost rule needs both halves; with one missing nothing is a ghost.
	if regErr != nil || statesErr != nil {
		world = nil
	}

	switch {
	case regErr != nil && statesErr != nil:
		return nil, nil, fmt.Errorf("cannot validate: no live entity set available: %w",
			errors.Join(fmt.Errorf("registry: %w", regErr), fmt.Errorf("states: %w", statesErr)))
	case statesErr != nil:
		if !flagRefAllowPartial {
			return nil, nil, fmt.Errorf("cannot fetch live states: %w; the entity registry alone omits state-only "+
				"entities (sun.sun, zone.home, weather.*, template sensors) and would report them all as "+
				"dangling. Re-run with --allow-partial to validate against the registry anyway", statesErr)
		}
		scope.statesErr = statesErr
		slog.Warn("validating against the entity registry only; state-only entities may be falsely reported as dangling", "error", statesErr)
	case regErr != nil:
		scope.registryErr = regErr
		slog.Warn("entity registry unavailable; validating against live states only", "error", regErr)
	}
	return live, world, nil
}

// fetchStates pulls every state from /api/states via REST.
func fetchStates(ctx context.Context, rest *haapi.Client) ([]entityState, error) {
	data, err := rest.GetStates(ctx)
	if err != nil {
		return nil, err
	}
	var states []entityState
	if err := json.Unmarshal(data, &states); err != nil {
		return nil, fmt.Errorf("parsing states: %w", err)
	}
	if err := degeneracy.Check("/api/states", &states); err != nil {
		return nil, err
	}
	return states, nil
}

// collectDashboardEntityRefs walks each dashboard for entity_id-shaped string
// leaves in a known entity position (per dashEntityKeys), returning the
// references found plus the scope the walk covered. Unlike scanDashboards it
// matches by shape+position rather than an exact target; both go through the one
// shared walk, so a dashboard that could not be read is named rather than
// silently dropped (D-7).
func collectDashboardEntityRefs(ctx context.Context, ws *haapi.WSClient, targets []dashScanTarget) ([]danglingRef, dashboardScanScope) {
	var refs []danglingRef
	scope := walkDashboardConfigs(ctx, ws, targets, func(t dashScanTarget, root any) {
		jsonwalk.Walk(root, func(p jsonwalk.Path, v any) {
			s, ok := v.(string)
			if !ok || !isEntityIDShaped(s) || !dashEntityKeys[p.TerminalKey()] {
				return
			}
			refs = append(refs, danglingRef{source: "dashboard", location: t.label, path: p.String(), entity: s})
		})
	})
	return refs, scope
}

// dedupeSortRefs removes exact duplicate rows and sorts deterministically.
func dedupeSortRefs(refs []danglingRef) []danglingRef {
	seen := make(map[danglingRef]bool, len(refs))
	out := make([]danglingRef, 0, len(refs))
	for _, r := range refs {
		if seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case a.source != b.source:
			return a.source < b.source
		case a.location != b.location:
			return a.location < b.location
		case a.path != b.path:
			return a.path < b.path
		default:
			return a.entity < b.entity
		}
	})
	return out
}

// uniqueDanglingEntities returns the distinct dangling entity_ids, sorted — the
// list a user renames one at a time with `ref replace`.
func uniqueDanglingEntities(refs []danglingRef) []string {
	seen := make(map[string]bool, len(refs))
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		if !seen[r.entity] {
			seen[r.entity] = true
			out = append(out, r.entity)
		}
	}
	sort.Strings(out)
	return out
}

// renderValidateTable renders the dangling-reference rows (or an empty table in
// JSON mode) with the same options as the other ref commands.
func renderValidateTable(w io.Writer, refs []danglingRef) error {
	tbl := &format.Table{
		Headers: []string{"source", "location", "path", "entity", "status"},
		Rows:    make([][]string, len(refs)),
	}
	for i, r := range refs {
		location := r.location
		if !flagJSON {
			location = hitLocationText(r.location, r.entry)
		}
		tbl.Rows[i] = []string{r.source, location, r.path, r.entity, r.status}
		// The canonical key (D-386), JSON-only; `entity` is deprecated.
		tbl.SetMachine(i, "entity_id", r.entity)
	}
	return tbl.Render(w, format.RenderOpts{Top: topRows(), Full: true, JSON: flagJSON})
}

// collectCompanionEntityRefs is validate's companion half: every row of
// /v1/ref/entities over refSearchSources in a known entity position of its
// source. A failure or an unread file lands in scope; what the companion says
// it searched lands in coverage (nil from an older companion).
func collectCompanionEntityRefs(ctx context.Context, cc *companion.Client, scope *sweepScope, coverage *searchCoverage) []danglingRef {
	resp, err := cc.RefEntities(ctx, refSearchSources)
	if err != nil {
		scope.configErr = err
		slog.Warn("companion config entity scan failed; config files were not validated", "error", err)
		return nil
	}
	scope.configSkipped = appendUnreadConfigFiles(scope.configSkipped, resp.Skipped)
	coverage.searched = resp.Searched
	var refs []danglingRef
	for i := range resp.Entities {
		e := &resp.Entities[i]
		if entityPosition(e) {
			refs = append(refs, danglingRef{source: e.Ref().SourceOrConfig(), location: e.Location, path: e.Path,
				entity: e.MatchedValue, entry: e.Ref()})
		}
	}
	return refs
}

// validateSearchedLine is the `searched:` line above validate's findings
// (D-310): the companion's `searched` with counts, then the dashboards and
// the energy configuration hactl read itself. An older companion's answer
// names no sources, and then the line says it read the include graph alone.
func validateSearchedLine(c searchCoverage) string {
	if !c.reported() {
		parts := []string{"config files (configuration.yaml and everything it includes)",
			fmt.Sprintf("dashboards %d", c.dashboards)}
		if c.energy != "" {
			parts = append(parts, c.energy)
		}
		return "searched: " + strings.Join(parts, " · ")
	}
	return "searched: " + c.searchedWords()
}

// validateNotCoveredLine names what validate's verdict does not cover, built
// from what was searched, so a source the companion did read is never listed
// (D-310). The options of config entries other than helpers are always among
// them: the companion reads the helper domains alone on this route (D-10).
func validateNotCoveredLine(c searchCoverage) string {
	var out []string
	if !c.reported() {
		out = append(out, "esphome/ and the helpers' options — "+olderCompanionNote+
			" and reads the include graph alone; hactl-companion v2026.11.4 reads both —")
	} else {
		if _, ok := c.has(companion.RefSourceESPHome); !ok {
			out = append(out, "esphome/")
		}
		if _, ok := c.has(companion.RefSourceEntries); !ok {
			out = append(out, "config-entry options (helpers made in the UI)")
		}
	}
	out = append(out, "the options of config entries other than helpers", "entities inside templates",
		"blueprints", "custom_components")
	if _, ok := c.has(companion.RefSourceESPHome); ok {
		out = append(out, "an ESPHome id built by substitution (${name}_x)")
	}
	return "not validated: " + strings.Join(out, ", ")
}
