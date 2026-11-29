package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/degeneracy"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
)

// ---------------------------------------------------------------------------
// stats ls / stats clear — long-term statistics nothing owns any more (#200).
//
// HA keeps the hourly statistics of a sensor after the sensor is gone, and its
// own Developer Tools → Statistics page reports them as `no_state`. `stats ls`
// lists every statistic with the issues HA's validation reports for it, and
// `--orphaned` the ones no entity owns and nothing references; `stats clear`
// deletes them (D-256…D-262). Statistics are their own family since D-256 —
// D-47 kept them inside `ent hist` while they could only be read.
// ---------------------------------------------------------------------------

var (
	flagStatsLsPattern      string
	flagStatsLsIssue        string
	flagStatsLsOrphaned     bool
	flagStatsConfirm        bool
	flagStatsClearOrphaned  bool
	flagStatsClearPattern   string
	flagStatsClearMax       int
	flagStatsClearForceRefs bool
	flagStatsClearPartial   bool
	flagStatsClearWait      time.Duration
)

// statsClearChunk is how many statistic ids one recorder/clear_statistics
// request carries (D-261). HA runs one clear job per request on its recorder
// thread and stops waiting for it after 10 s; a chunk small enough to finish
// inside that keeps the common run confirmed by HA's own answer.
const statsClearChunk = 50

// statsClearWaitDefault is --wait's default: how long a run waits, per chunk,
// for the cleared statistics to leave the metadata after HA answered or timed
// out (D-272, which replaced D-261's 60 s). On a real SQLite recorder with
// years of statistics one chunk of 50 took minutes (#222).
const statsClearWaitDefault = 10 * time.Minute

// statsClearPoll is the first interval of that wait; it doubles up to
// statsClearPollMax.
var statsClearPoll = 250 * time.Millisecond

// statsClearPollMax is the longest interval between two read-backs.
var statsClearPollMax = 5 * time.Second

// statsClearProgressEvery is how often the wait prints a progress line.
var statsClearProgressEvery = 10 * time.Second

// statsClearReadFailures is how many read-backs in a row may fail before the
// wait gives up: the metadata is the only proof a chunk is gone (D-272).
const statsClearReadFailures = 3

// statsClock is the wait's clock, so a test can run a ten-minute wait at once.
type statsClock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration)
}

type realStatsClock struct{}

func (realStatsClock) Now() time.Time { return time.Now() }

func (realStatsClock) Sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

var statsClearClock statsClock = realStatsClock{}

// statsNoState is HA's issue type for a statistic whose entity has no state.
const statsNoState = "no_state"

// statsClearUndo is what the preview and the result say about undoing.
const statsClearUndo = "none: HA deletes the rows and the metadata from the recorder database; only a backup " +
	"taken before the clear has them"

var statsCmd = family(&cobra.Command{
	Use:   "stats",
	Short: "List and clear long-term statistics (orphaned statistics cleanup)",
	Long: "Long-term statistics are the hourly aggregates HA's recorder keeps forever — also after the entity " +
		"they were compiled from is gone. `stats ls` lists them with the issues HA's own validation reports " +
		"(Developer Tools → Statistics), `stats ls --orphaned` the ones no entity owns; `stats clear` deletes " +
		"them (dry-run by default). Reading one statistic's rows is `ent hist <id> --stats`.",
})

var statsLsCmd = &cobra.Command{
	Use:   "ls",
	Short: "List long-term statistics and the issues HA's validation reports for them",
	Long: "List every statistic HA keeps (recorder/list_statistic_ids) with its source, unit and the issue " +
		"types recorder/validate_statistics reports for it. --issue narrows to one issue type (no_state, " +
		"units_changed, entity_no_longer_recorded, …); --orphaned to the statistics no entity owns — HA reports " +
		"no_state, the entity registry has no entry for the id, and it is the recorder's own (never an " +
		"external `domain:name` statistic) — each with whether the energy configuration, a config file or a " +
		"dashboard still names it.",
	Args: takesNone(),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runStatsLs(cmd, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

var statsClearCmd = &cobra.Command{
	Use:   "clear [statistic_id...]",
	Short: "Delete long-term statistics no entity owns (dry-run by default)",
	Long: "Delete the long-term statistics (rows and metadata) of the named statistic ids, or of every " +
		"orphaned statistic with --orphaned (see `stats ls --orphaned`). A statistic of a registered entity is " +
		"refused (delete the entity first: `ent delete`), and so is one whose entity has a state — HA compiles " +
		"it again. Before it clears, it searches the energy configuration, the config files (companion) and " +
		"every dashboard for the id: a reference blocks the clear unless --force-refs, and a search that " +
		"could not read everything refuses unless --allow-partial. Named ids are all-or-nothing; --orphaned " +
		"clears what it can and lists the rest as kept, with the reason. A confirmed run clears 50 at a time and " +
		"waits, up to --wait per chunk, until HA's statistics no longer hold them before it sends the next; it " +
		"ends with a summary line and, when something is left, the command that resumes it. Dry-run by default.",
	Args: takesAtLeast(0),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runStatsClear(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args)
	},
}

func init() {
	lf := statsLsCmd.Flags()
	lf.StringVar(&flagStatsLsPattern, "pattern", "", "filter by statistic id (substring or glob, case-insensitive)")
	lf.StringVar(&flagStatsLsIssue, "issue", "",
		"filter to statistics HA's validation reports this issue type for (e.g. no_state, units_changed)")
	lf.BoolVar(&flagStatsLsOrphaned, "orphaned", false,
		"show only orphaned statistics: no_state, no entity registry entry, recorder source — with what still references them")

	cf := statsClearCmd.Flags()
	cf.BoolVar(&flagStatsConfirm, "confirm", false, "actually delete the statistics (default is dry-run)")
	cf.BoolVar(&flagStatsClearOrphaned, "orphaned", false,
		"select every orphaned statistic (what `stats ls --orphaned` lists) instead of naming ids")
	cf.StringVar(&flagStatsClearPattern, "pattern", "",
		"with --orphaned: only statistic ids that match (substring or glob, case-insensitive)")
	cf.IntVar(&flagStatsClearMax, "max", 0, "refuse a run that would clear more than this many statistics (0: no bound)")
	cf.BoolVar(&flagStatsClearForceRefs, "force-refs", false,
		"clear a statistic even though the energy configuration, a config file or a dashboard still names it")
	cf.BoolVar(&flagStatsClearPartial, "allow-partial", false,
		"clear even when the reference search could not read the energy configuration, every config file and every dashboard")
	cf.DurationVar(&flagStatsClearWait, "wait", statsClearWaitDefault,
		"how long to wait, per chunk of 50, until the cleared statistics are gone before the run stops (e.g. 30m)")

	statsCmd.AddCommand(statsLsCmd, statsClearCmd)
	rootCmd.AddCommand(statsCmd)
}

// --- the world one run reads ---------------------------------------------------

// statsSession is the connections one run uses; the companion is optional, its
// absence a partial reference search (D-248, as `ent delete`).
type statsSession struct {
	ws    *haapi.WSClient
	rest  *haapi.Client
	cc    *companion.Client
	ccErr error
}

func openStats(ctx context.Context, withCompanion bool) (*statsSession, error) {
	cfg, err := config.Load(flagDir)
	if err != nil {
		return nil, err
	}
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return nil, fmt.Errorf("connecting to HA: %w", connErr)
	}
	s := &statsSession{ws: ws, rest: haapi.New(cfg.URL, cfg.Token)}
	if withCompanion {
		s.cc, s.ccErr = discoverOptionalCompanion(ctx, cfg, ws)
	}
	return s, nil
}

func (s *statsSession) close() { _ = s.ws.Close() }

// statsWorld is one reading of what the verdicts depend on (D-258). The
// confirmed clear takes it twice — once to plan, once right before the clears.
type statsWorld struct {
	meta     map[string]haapi.StatisticMetadata
	issues   map[string][]haapi.StatisticIssue
	registry map[string]haapi.EntityRegistryEntry
	states   map[string]bool
}

// readStatistics reads what a listing shows: every statistic and HA's
// validation of them.
func (s *statsSession) readStatistics(ctx context.Context, w *statsWorld) error {
	list, err := s.ws.ListStatisticIDs(ctx)
	if err != nil {
		return fmt.Errorf("listing statistics: %w", err)
	}
	issues, err := s.ws.ValidateStatistics(ctx)
	if err != nil {
		return fmt.Errorf("reading HA's statistics validation: %w", err)
	}
	w.meta = make(map[string]haapi.StatisticMetadata, len(list))
	for _, m := range list {
		w.meta[m.StatisticID] = m
	}
	w.issues = issues
	return nil
}

// readOwners reads what decides whether something owns a statistic: the
// entity registry and the states.
func (s *statsSession) readOwners(ctx context.Context, w *statsWorld) error {
	reg, err := s.ws.EntityRegistryList(ctx)
	if err != nil {
		return fmt.Errorf("fetching entity registry: %w", err)
	}
	data, err := s.rest.GetStates(ctx)
	if err != nil {
		return fmt.Errorf("fetching states: %w", err)
	}
	var states []statesEnvelope
	if jsonErr := json.Unmarshal(data, &states); jsonErr != nil {
		return fmt.Errorf("parsing states: %w", jsonErr)
	}
	if degErr := degeneracy.Check("/api/states", &states); degErr != nil {
		return degErr
	}
	w.registry = make(map[string]haapi.EntityRegistryEntry, len(reg))
	for _, e := range reg {
		w.registry[e.EntityID] = e
	}
	w.states = make(map[string]bool, len(states))
	for _, st := range states {
		w.states[st.EntityID] = true
	}
	return nil
}

func (s *statsSession) read(ctx context.Context) (*statsWorld, error) {
	w := &statsWorld{}
	if err := s.readStatistics(ctx, w); err != nil {
		return nil, err
	}
	if err := s.readOwners(ctx, w); err != nil {
		return nil, err
	}
	return w, nil
}

// isExternalStatistic reports a `domain:name` statistic id — one an
// integration imports, which has no entity and no address in the policy
// grammar (D-257).
func isExternalStatistic(id string) bool { return strings.Contains(id, ":") }

// hasIssue reports whether HA reports an issue of type typ for id, the type
// compared ignoring case (D-2: a filter value read off the screen matches
// whatever case it is typed in).
func (w *statsWorld) hasIssue(id, typ string) bool {
	return slices.ContainsFunc(w.issues[id], func(i haapi.StatisticIssue) bool { return strings.EqualFold(i.Type, typ) })
}

// lsKeeps is `stats ls`'s filter: --pattern on the statistic id, --issue on
// the issue types HA reports for it; an empty value does not narrow.
func (w *statsWorld) lsKeeps(id, pattern, issue string) bool {
	return (pattern == "" || matchPattern(id, pattern)) && (issue == "" || w.hasIssue(id, issue))
}

// issueTypes is the sorted, distinct issue types HA reports for id.
func (w *statsWorld) issueTypes(id string) []string {
	var out []string
	for _, i := range w.issues[id] {
		if !slices.Contains(out, i.Type) {
			out = append(out, i.Type)
		}
	}
	sort.Strings(out)
	return out
}

// orphanCandidate reports whether id is one `--orphaned` decides about: HA
// reports no_state for it and it is the recorder's own statistic (D-258).
// validate_statistics names only recorder-source statistics; the metadata
// check holds that against a future HA that validates more.
func (w *statsWorld) orphanCandidate(id string) bool {
	if isExternalStatistic(id) || !w.hasIssue(id, statsNoState) {
		return false
	}
	m, known := w.meta[id]
	return !known || m.Source == "" || m.Source == "recorder"
}

// ownerVerdict is "" when nothing owns the statistic, otherwise why it is
// kept: its entity is registered (enabled or disabled), or has a state
// (D-258). HA reports a disabled registered sensor `no_state` exactly like a
// deleted one (TestOracleValidateStatisticsDisabledSensorIsNoState) — only
// the registry tells them apart.
func (w *statsWorld) ownerVerdict(id string) string {
	if isExternalStatistic(id) {
		return ""
	}
	if reg, ok := w.registry[id]; ok {
		if reg.DisabledBy != "" {
			return fmt.Sprintf("disabled: %s is a registered entity, disabled by %s — HA writes no state for it, "+
				"but the entity still owns its statistics (remove the entity first: hactl ent show %s)",
				id, reg.DisabledBy, id)
		}
		return fmt.Sprintf("registered: %s is in the entity registry and owns its statistics — remove the "+
			"entity first (hactl ent delete %s); stats clear never clears a registered entity's statistics", id, id)
	}
	if w.states[id] {
		return fmt.Sprintf("live: %s has a state, and HA compiles its statistics again every hour — a clear "+
			"would not stick", id)
	}
	return ""
}

// --- references -----------------------------------------------------------------

// statsRefs is what the reference search found per statistic: the energy
// configuration, plus `ent delete`'s search over config files and dashboards.
type statsRefs struct {
	entityRefs

	energyErr error // the energy configuration could not be read
	energyOff bool  // the instance has no energy configuration
	policyHid int   // rows the policy hid from the searched reads (stats ls)
}

func (r statsRefs) partial() bool {
	return r.scope.partial() || r.energyErr != nil || r.policyHid > 0
}

// unread names what the search could not read, for a refusal.
func (r statsRefs) unread() []string {
	out := r.scope.unreadSources()
	if r.energyErr != nil {
		out = append([]string{"the energy configuration"}, out...)
	}
	if r.policyHid > 0 {
		out = append(out, fmt.Sprintf("%d row(s) the policy hid", r.policyHid))
	}
	return out
}

func (r statsRefs) detail() string {
	var parts []string
	if r.energyErr != nil {
		parts = append(parts, "energy configuration: "+r.energyErr.Error())
	}
	if r.scope.partial() {
		parts = append(parts, renameScopeDetail(r.scope))
	}
	if r.policyHid > 0 {
		parts = append(parts, fmt.Sprintf("the policy hid %d row(s) of what was searched", r.policyHid))
	}
	return strings.Join(parts, "; ")
}

// energyWord states the energy half of the search, for previews and notes.
func (r statsRefs) energyWord() string {
	switch {
	case r.energyErr != nil:
		return "unread: " + r.energyErr.Error()
	case r.energyOff:
		return "not configured on this instance"
	default:
		return "searched"
	}
}

// searchStatisticReferences searches for each id (D-258): every string of the
// energy configuration that IS the id — under any key, so `stat_rate_*`,
// `stat_soc`, `included_in_stat` and keys a later HA adds are covered alike —
// and, through `ent delete`'s search, the config files and every dashboard.
func searchStatisticReferences(ctx context.Context, s *statsSession, ids []string) statsRefs {
	var hiddenBefore int
	if policySession != nil {
		hiddenBefore, _, _ = policySession.ReadCounts()
	}
	out := statsRefs{entityRefs: searchEntityReferences(ctx, entityRefSources{ws: s.ws, cc: s.cc, ccErr: s.ccErr}, ids)}
	if len(ids) == 0 {
		return out
	}
	doc, err := s.ws.EnergyPrefsDocument(ctx)
	switch {
	case isEnergyUnconfigured(err):
		out.energyOff = true
	case err != nil:
		out.energyErr = err
	default:
		want := make(map[string]bool, len(ids))
		for _, id := range ids {
			want[id] = true
		}
		walkEnergyStrings(doc, "", func(path, value string) {
			if want[value] {
				out.hits[value] = append(out.hits[value], "energy: "+path)
			}
		})
	}
	if policySession != nil {
		if after, _, _ := policySession.ReadCounts(); after > hiddenBefore {
			out.policyHid = after - hiddenBefore
		}
	}
	for id := range out.hits {
		sort.Strings(out.hits[id])
	}
	return out
}

// walkEnergyStrings calls fn for every string in v with its JSON path, map
// keys in sorted order so the paths come out the same on every run.
func walkEnergyStrings(v any, path string, fn func(path, value string)) {
	switch t := v.(type) {
	case string:
		fn(path, t)
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := k
			if path != "" {
				p = path + "." + k
			}
			walkEnergyStrings(t[k], p, fn)
		}
	case []any:
		for i, e := range t {
			walkEnergyStrings(e, fmt.Sprintf("%s[%d]", path, i), fn)
		}
	}
}

// statsRefSummary states what the search found and over what, in one line.
func statsRefSummary(refs statsRefs, searched int, forced string) string {
	line := entityRefSummary(refs.entityRefs, searched, "nothing would be cleared", forced)
	if searched == 0 {
		return line
	}
	return line + "; energy configuration " + refs.energyWord()
}

// --- stats ls -------------------------------------------------------------------

// statsLsRow is one listed statistic.
type statsLsRow struct {
	ID         string
	Source     string
	Unit       string
	Issues     []string
	Status     string // --orphaned: orphaned | referenced | unproven
	References []string
}

func runStatsLs(cmd *cobra.Command, w, errw io.Writer) error {
	ctx := cmd.Context()
	s, err := openStats(ctx, flagStatsLsOrphaned)
	if err != nil {
		return err
	}
	defer s.close()

	world := &statsWorld{}
	if err := s.readStatistics(ctx, world); err != nil {
		return err
	}
	// Every statistic HA knows of, plus the ids only its validation names:
	// `entity_not_recorded` is about a sensor with no statistic at all.
	ids := make([]string, 0, len(world.meta)+len(world.issues))
	for id := range world.meta {
		ids = append(ids, id)
	}
	for id := range world.issues {
		if _, listed := world.meta[id]; !listed {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	total := len(ids)

	var notes []string
	if flagStatsLsOrphaned {
		var hiddenBefore int
		if policySession != nil {
			hiddenBefore, _, _ = policySession.ReadCounts()
		}
		if err := s.readOwners(ctx, world); err != nil {
			return err
		}
		var owned, disabled int
		var candidates []string
		for _, id := range ids {
			if !world.orphanCandidate(id) || !world.lsKeeps(id, flagStatsLsPattern, flagStatsLsIssue) {
				continue
			}
			if reason := world.ownerVerdict(id); reason != "" {
				owned++
				if strings.HasPrefix(reason, "disabled") {
					disabled++
				}
				continue
			}
			candidates = append(candidates, id)
		}
		refs := searchStatisticReferences(ctx, s, candidates)
		if policySession != nil {
			if after, _, _ := policySession.ReadCounts(); after > hiddenBefore {
				refs.policyHid = after - hiddenBefore
			}
		}
		ids = candidates
		notes = statsLsOrphanNotes(refs, len(candidates), owned, disabled)
		return renderStatsLs(cmd, w, errw, world, ids, total, &refs, notes)
	}
	return renderStatsLs(cmd, w, errw, world, ids, total, nil, notes)
}

func renderStatsLs(cmd *cobra.Command, w, errw io.Writer, world *statsWorld, ids []string, total int,
	refs *statsRefs, notes []string) error {
	rows := make([]statsLsRow, 0, len(ids))
	for _, id := range ids {
		if !world.lsKeeps(id, flagStatsLsPattern, flagStatsLsIssue) {
			continue
		}
		m := world.meta[id]
		r := statsLsRow{ID: id, Source: m.Source, Issues: world.issueTypes(id)}
		if m.DisplayUnit != nil {
			r.Unit = *m.DisplayUnit
		}
		if refs != nil {
			r.References = refs.hits[id]
			switch {
			case len(r.References) > 0:
				r.Status = "referenced"
			case refs.partial():
				r.Status = "unproven"
			default:
				r.Status = "orphaned"
			}
		}
		rows = append(rows, r)
	}

	if len(rows) == 0 {
		if err := emptyListing(cmd, w, "statistics", total); err != nil {
			return err
		}
		return statsNotes(w, errw, notes)
	}

	headers := []string{"statistic_id", "source", "unit", "issues"}
	if refs != nil {
		headers = append(headers, "status", "references")
	}
	tbl := &format.Table{Headers: headers, Rows: make([][]string, len(rows))}
	for i, r := range rows {
		issues := strings.Join(r.Issues, ",")
		if issues == "" {
			issues = "-"
		}
		cells := []string{r.ID, r.Source, r.Unit, issues}
		if refs != nil {
			cells = append(cells, r.Status, statsFirstRefs(r.References))
		}
		tbl.Rows[i] = cells
		tbl.SetMachine(i, "issues", nonNil(r.Issues))
		if refs != nil {
			tbl.SetMachine(i, "references", nonNil(r.References))
		}
	}
	tbl.SetWidth("references", 60)
	if err := tbl.Render(w, format.RenderOpts{Top: flagTop, Full: flagFull, JSON: flagJSON, Compact: true,
		MoreHint: "narrow with --pattern or --issue"}); err != nil {
		return err
	}
	return statsNotes(w, errw, notes)
}

func statsFirstRefs(where []string) string {
	if len(where) == 0 {
		return "-"
	}
	return entDeleteFirst(where, 2)
}

// statsNotes prints what a listing's rows cannot say: on stdout in text, on
// stderr under --json so the document stays one array (as ent hist's notes).
func statsNotes(w, errw io.Writer, notes []string) error {
	out := w
	if flagJSON {
		out = errw
	}
	for _, n := range notes {
		if _, err := fmt.Fprintln(out, "note: "+n); err != nil {
			return err
		}
	}
	return nil
}

func statsLsOrphanNotes(refs statsRefs, candidates, owned, disabled int) []string {
	var notes []string
	if owned > 0 {
		notes = append(notes, fmt.Sprintf("%d no_state statistic(s) belong to registered entities (%d disabled) — "+
			"not orphaned: the entity owns them (ent delete removes a ghost entity first)", owned, disabled))
	}
	if candidates > 0 {
		notes = append(notes, "references: "+statsRefSummary(refs, candidates, "the statistics listed as referenced lose what names them"))
		if refs.partial() {
			notes = append(notes, "unproven: the reference search could not read "+strings.Join(refs.unread(), " and ")+
				" — "+refs.detail())
		}
		notes = append(notes, "not searched: "+refSearchNotSearched)
		notes = append(notes, "clear the orphaned ones: hactl stats clear --orphaned (dry-run first)")
	}
	return notes
}

// --- stats clear ----------------------------------------------------------------

// statsClearRow is one selected statistic and what the run does with it.
type statsClearRow struct {
	ID     string
	Reason string // why it is kept; "" when it is cleared
}

func (r statsClearRow) clears() bool { return r.Reason == "" }

func statsClearing(rows []statsClearRow) []string {
	var out []string
	for _, r := range rows {
		if r.clears() {
			out = append(out, r.ID)
		}
	}
	return out
}

// statsClearSelect turns the arguments into the statistics a run decides
// about (D-259).
func statsClearSelect(args []string, world *statsWorld) ([]string, error) {
	if flagStatsClearMax < 0 {
		return nil, fmt.Errorf("--max %d: the bound is a count of statistics, 0 or more", flagStatsClearMax)
	}
	bulk := flagStatsClearOrphaned
	switch {
	case len(args) > 0 && bulk:
		return nil, errors.New("name the statistics to clear, or select them with --orphaned — not both")
	case flagStatsClearPattern != "" && !bulk:
		return nil, errors.New("--pattern selects orphaned statistics only: add --orphaned (or name the ids)")
	case len(args) == 0 && !bulk:
		return nil, errors.New("name the statistics to clear (hactl stats clear <statistic_id>…), or select " +
			"orphaned ones with --orphaned (see hactl stats ls --orphaned)")
	}
	if !bulk {
		var out []string
		for _, a := range args {
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
		return out, nil
	}
	var out []string
	for id := range world.issues {
		if world.orphanCandidate(id) && (flagStatsClearPattern == "" || matchPattern(id, flagStatsClearPattern)) {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		sel := "--orphaned"
		if flagStatsClearPattern != "" {
			sel += " --pattern " + flagStatsClearPattern
		}
		return nil, fmt.Errorf("no statistic HA reports %s for matches %s — nothing to clear (hactl stats ls "+
			"--orphaned lists them)", statsNoState, sel)
	}
	sort.Strings(out)
	return out, nil
}

// statsClearVerdict decides one statistic without its references (D-259):
// "" when the run may clear it, otherwise why it is kept.
func statsClearVerdict(id string, world *statsWorld, bulk bool) string {
	if _, known := world.meta[id]; !known && (!bulk || !world.orphanCandidate(id)) {
		return "no such statistic: HA has no metadata for it (hactl stats ls lists every statistic)"
	}
	return world.ownerVerdict(id)
}

func statsClearDecide(selected []string, world *statsWorld, bulk bool) ([]statsClearRow, error) {
	rows := make([]statsClearRow, 0, len(selected))
	for _, id := range selected {
		rows = append(rows, statsClearRow{ID: id, Reason: statsClearVerdict(id, world, bulk)})
	}
	if !bulk {
		if err := statsClearRefuseNamed(rows, ""); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// statsClearRefuseNamed is the all-or-nothing rule for named statistics (D-259,
// as D-249).
func statsClearRefuseNamed(rows []statsClearRow, hint string) error {
	var refused []string
	for _, r := range rows {
		if !r.clears() {
			refused = append(refused, r.ID+": "+r.Reason)
		}
	}
	if len(refused) == 0 {
		return nil
	}
	msg := "nothing was cleared — " + strings.Join(refused, "; ")
	if hint != "" {
		msg += " (" + hint + ")"
	}
	return errors.New(msg)
}

// statsClearPlan is `delete entity:<id>/stats` per statistic (D-262). An
// external statistic has no address in the policy grammar, so under a profile
// it is refused, never mapped onto something it is not (D-257).
func statsClearPlan(ids []string) *writePlan {
	plan := newWritePlan("clear statistics")
	for _, id := range ids {
		if isExternalStatistic(id) {
			plan.failClosed = append(plan.failClosed, enforce.Denial{
				Resource: "statistic:" + id, Verb: policy.Delete.String(),
				Rule: "fail-closed: no address — an external statistic (" + id + ") has none in the policy grammar, " +
					"so no profile can allow clearing it",
			})
			continue
		}
		plan.add(policy.Delete, policy.KindEntity, id, "stats")
	}
	return plan
}

// statsClearApplyReferences searches what would be cleared, refuses a partial
// search unless --allow-partial, and keeps every referenced statistic unless
// --force-refs — which, for named ids, refuses the run.
func statsClearApplyReferences(ctx context.Context, s *statsSession, rows []statsClearRow, bulk bool) (statsRefs, error) {
	refs := searchStatisticReferences(ctx, s, statsClearing(rows))
	if refs.partial() && !flagStatsClearPartial {
		return refs, fmt.Errorf("%s could not be read, so this run cannot say that nothing references what it "+
			"clears; nothing was cleared. Re-run with --allow-partial to clear over what could be read: %s",
			strings.Join(refs.unread(), " and "), refs.detail())
	}
	if flagStatsClearForceRefs {
		return refs, nil
	}
	for i := range rows {
		if where := refs.hits[rows[i].ID]; rows[i].clears() && len(where) > 0 {
			rows[i].Reason = fmt.Sprintf("referenced in %d place(s) (%s) — clearing it empties what names it; "+
				"pass --force-refs to clear anyway", len(where), entDeleteFirst(where, 3))
		}
	}
	if !bulk {
		return refs, statsClearRefuseNamed(rows, "")
	}
	return refs, nil
}

func runStatsClear(ctx context.Context, w, progress io.Writer, args []string) error {
	if flagStatsClearWait <= 0 {
		return fmt.Errorf("--wait %s: the wait per chunk must be positive", flagStatsClearWait)
	}
	s, err := openStats(ctx, true)
	if err != nil {
		return err
	}
	defer s.close()

	world, err := s.read(ctx)
	if err != nil {
		return err
	}
	bulk := flagStatsClearOrphaned
	selected, err := statsClearSelect(args, world)
	if err != nil {
		return err
	}
	// Named statistics are all-or-nothing, so the policy is asked about the
	// names before any refusal of the command's own (as `ent delete`): a
	// profile that refuses the clear refuses it whatever the statistic turns
	// out to be. A bulk run knows its set only after the verdicts (D-262).
	var note *planPolicyNote
	if !bulk {
		if note, err = checkWritePlan(w, !flagStatsConfirm, statsClearPlan(selected)); err != nil {
			return err
		}
	}
	rows, err := statsClearDecide(selected, world, bulk)
	if err != nil {
		return err
	}
	refs, err := statsClearApplyReferences(ctx, s, rows, bulk)
	if err != nil {
		return err
	}
	clearing := statsClearing(rows)
	if flagStatsClearMax > 0 && len(clearing) > flagStatsClearMax {
		return fmt.Errorf("this run would clear %d statistics, more than --max %d; nothing was cleared — narrow "+
			"the selection with --pattern, or raise --max", len(clearing), flagStatsClearMax)
	}
	if bulk {
		if note, err = checkWritePlan(w, !flagStatsConfirm, statsClearPlan(clearing)); err != nil {
			return err
		}
	}
	if !flagStatsConfirm {
		return statsClearPreview(w, rows, refs, note)
	}
	return statsClearConfirm(ctx, w, progress, s, rows, bulk)
}

func statsClearPreview(w io.Writer, rows []statsClearRow, refs statsRefs, note *planPolicyNote) error {
	p := dryRun("clear statistics")
	clearing := 0
	for _, r := range rows {
		if r.clears() {
			clearing++
			p.with(r.ID, "clear")
		} else {
			p.with(r.ID, "keep: "+r.Reason)
		}
	}
	if !flagJSON {
		keepPastCap(fmt.Sprintf("clearing %d · keeping %d · chunks: %s", clearing, len(rows)-clearing, statsClearChunkPlan(clearing)))
	}
	return p.with("clearing", clearing).
		with("chunks", statsClearChunkPlan(clearing)).
		with("keeping", len(rows)-clearing).
		with("references", statsRefSummary(refs, clearing, "the statistics listed as clear lose what names them")).
		with("not_searched", refSearchNotSearched).
		with("undo", statsClearUndo).
		withPolicy(note).
		withHint("use --confirm to delete the statistics listed as clear").
		render(w)
}

// formatStatsWait prints --wait the way it was most likely typed: 10m, 1h, 2d.
func formatStatsWait(d time.Duration) string {
	for _, u := range []struct {
		d    time.Duration
		unit string
	}{{24 * time.Hour, "d"}, {time.Hour, "h"}, {time.Minute, "m"}} {
		if d >= u.d && d%u.d == 0 {
			return fmt.Sprintf("%d%s", d/u.d, u.unit)
		}
	}
	return d.String()
}

// statsClearChunkPlan is the preview's chunks line (D-273).
func statsClearChunkPlan(clearing int) string {
	if clearing == 0 {
		return "none"
	}
	n := (clearing + statsClearChunk - 1) / statsClearChunk
	return fmt.Sprintf("%d (at most %d statistics each), sent one at a time; each confirmed gone (up to --wait %s) "+
		"before the next", n, statsClearChunk, formatStatsWait(flagStatsClearWait))
}

// statsClearOutcome is what a confirmed run did, per statistic (D-261).
type statsClearOutcome struct {
	failed  map[string]string
	stopped string // why the run sent no further chunk; "" when it sent them all
	cleared []string
	queued  []string // HA accepted (or timed out on) the clear, the metadata is still there
	notSent []string // never sent: the run stopped before its chunk
}

// statsClearSummary is the line every confirmed run ends with (D-273).
func statsClearSummary(out statsClearOutcome, kept int) string {
	return fmt.Sprintf("summary: cleared %d · queued (unconfirmed) %d · failed %d · not sent %d · kept %d",
		len(out.cleared), len(out.queued), len(out.failed), len(out.notSent), kept)
}

// statsClearResume is the command that goes on where the run stopped, or ""
// when nothing is left to send (D-273). --orphaned repeats the selection,
// which picks up whatever is still there. Named ids name only what was not
// sent or failed: a queued id may be gone by then, and a named id HA no
// longer has refuses the whole run (D-259).
func statsClearResume(out statsClearOutcome, bulk bool) string {
	var flags []string
	if flagStatsClearForceRefs {
		flags = append(flags, "--force-refs")
	}
	if flagStatsClearPartial {
		flags = append(flags, "--allow-partial")
	}
	if flagStatsClearMax > 0 {
		flags = append(flags, fmt.Sprintf("--max %d", flagStatsClearMax))
	}
	if flagStatsClearWait != statsClearWaitDefault {
		flags = append(flags, "--wait "+formatStatsWait(flagStatsClearWait))
	}
	flags = append(flags, "--confirm")
	if bulk {
		if len(out.queued)+len(out.failed)+len(out.notSent) == 0 {
			return ""
		}
		sel := []string{"hactl stats clear --orphaned"}
		if flagStatsClearPattern != "" {
			sel = append(sel, "--pattern "+shellQuote(flagStatsClearPattern))
		}
		return strings.Join(append(sel, flags...), " ")
	}
	again := append(slices.Clone(out.notSent), slices.Sorted(maps.Keys(out.failed))...)
	if len(again) == 0 {
		return ""
	}
	words := []string{"hactl stats clear"}
	for _, id := range again {
		words = append(words, shellQuote(id))
	}
	return strings.Join(append(words, flags...), " ")
}

// statsClearConfirm reads the instance a second time right before the clears
// (D-249's rule), then clears chunk by chunk (D-261).
func statsClearConfirm(ctx context.Context, w, progress io.Writer, s *statsSession, rows []statsClearRow, bulk bool) error {
	again, err := s.read(ctx)
	if err != nil {
		return fmt.Errorf("reading the instance again before the clear (nothing was cleared): %w", err)
	}
	for i := range rows {
		if !rows[i].clears() {
			continue
		}
		if reason := statsClearVerdict(rows[i].ID, again, bulk); reason != "" {
			rows[i].Reason = "changed since the check: " + reason
		} else if bulk && !again.orphanCandidate(rows[i].ID) {
			rows[i].Reason = "changed since the check: HA no longer reports " + statsNoState + " for it"
		}
	}
	if !bulk {
		if refuseErr := statsClearRefuseNamed(rows, "read again right before the clear"); refuseErr != nil {
			return refuseErr
		}
	}

	out := statsClearChunks(ctx, s.ws, statsClearing(rows), progress)
	res := done("clear statistics")
	for _, id := range out.cleared {
		res.text("cleared %s", id)
	}
	for _, id := range out.queued {
		res.text("queued %s: HA took the clear, but its statistics were still there when the run stopped waiting "+
			"(not yet confirmed)", id)
	}
	for _, id := range slices.Sorted(maps.Keys(out.failed)) {
		res.text("failed %s: %s", id, out.failed[id])
	}
	for _, id := range out.notSent {
		res.text("not sent %s: the run stopped before its chunk", id)
	}
	kept := map[string]string{}
	for _, r := range rows {
		if !r.clears() {
			kept[r.ID] = r.Reason
			res.text("kept %s: %s", r.ID, r.Reason)
		}
	}
	if back := statsReappeared(ctx, s.ws, out.cleared); back != "" {
		res.warn("%s", back)
	}
	if out.stopped != "" {
		res.text("stopped: %s; no further chunk was sent", out.stopped)
	}
	resume := statsClearResume(out, bulk)
	closing := []string{statsClearSummary(out, len(kept))}
	if resume != "" {
		closing = append(closing, "resume: "+resume)
	}
	for _, line := range closing {
		res.text("%s", line)
	}
	if !flagJSON {
		keepPastCap(closing...)
	}
	res.with("cleared", nonNil(out.cleared)).
		with("queued", nonNil(out.queued)).
		with("failed", nonNilMap(out.failed)).
		with("not_sent", nonNil(out.notSent)).
		with("kept", kept).
		with("counts", map[string]int{
			"cleared": len(out.cleared), "queued": len(out.queued), "failed": len(out.failed),
			"not_sent": len(out.notSent), "kept": len(kept),
		}).
		withIf(out.stopped != "", "stopped", out.stopped).
		withIf(resume != "", "resume", resume).
		with("undo", statsClearUndo)
	if err := res.render(w); err != nil {
		return err
	}
	unsettled := len(out.queued) + len(out.failed) + len(out.notSent)
	if unsettled > 0 {
		next := "re-run the same command to see what is left"
		if resume != "" {
			next = "go on with: " + resume
		}
		return fmt.Errorf("%d of %d statistics are not confirmed cleared (queued %d, failed %d, not sent %d) — %s",
			unsettled, unsettled+len(out.cleared), len(out.queued), len(out.failed), len(out.notSent), next)
	}
	return nil
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// statsClearWS is the part of the WebSocket client a clear run uses.
type statsClearWS interface {
	ClearStatistics(ctx context.Context, ids []string) error
	StatisticsMetadata(ctx context.Context, ids []string) ([]haapi.StatisticMetadata, error)
}

// statsClearChunks clears ids chunk by chunk, one request at a time (D-261,
// D-272). A chunk counts as cleared only when its metadata is gone: HA's
// success answer means the job ran, its `timeout` answer that the job is still
// queued, and a lost answer means nothing — each is followed by the same
// read-back, for up to --wait. The run stops, sending no further chunk, when a
// chunk is still there after the wait, when the read-back keeps failing, or
// when HA answers an error: the next chunk would meet the same refusal, or
// queue behind a job that may still be running.
func statsClearChunks(ctx context.Context, ws statsClearWS, ids []string, progress io.Writer) statsClearOutcome {
	out := statsClearOutcome{failed: map[string]string{}}
	chunks := (len(ids) + statsClearChunk - 1) / statsClearChunk
	for start := 0; start < len(ids); start += statsClearChunk {
		end := min(start+statsClearChunk, len(ids))
		chunk := ids[start:end]
		n := start/statsClearChunk + 1
		err := ws.ClearStatistics(ctx, chunk)
		var apiErr *haapi.APIError
		if err != nil && errors.As(err, &apiErr) && !haapi.IsClearStatisticsTimeout(err) {
			for _, id := range chunk {
				out.failed[id] = err.Error()
			}
			out.notSent = slices.Clone(ids[end:])
			out.stopped = fmt.Sprintf("HA answered chunk %d of %d with an error", n, chunks)
			break
		}
		left, readErr := statsWaitGone(ctx, ws, chunk, statsWaitProgress{w: progress, chunk: n, chunks: chunks})
		for _, id := range chunk {
			if !slices.Contains(left, id) {
				out.cleared = append(out.cleared, id)
			}
		}
		if len(left) > 0 {
			out.queued = left
			out.notSent = slices.Clone(ids[end:])
			out.stopped = fmt.Sprintf("chunk %d of %d was still in HA's statistics after --wait %s",
				n, chunks, formatStatsWait(flagStatsClearWait))
			if readErr != nil {
				out.stopped = fmt.Sprintf("chunk %d of %d could not be confirmed: %v", n, chunks, readErr)
			}
			break
		}
	}
	return out
}

// statsWaitProgress says where a wait's progress line goes and which chunk
// it is about.
type statsWaitProgress struct {
	w             io.Writer
	chunk, chunks int
}

// statsWaitGone polls the metadata until none of ids is in it, or --wait
// passes; it returns the ids still there (all of them when the metadata could
// not be read at all), and why it gave up early when the read-back failed
// statsClearReadFailures times in a row. The interval doubles from
// statsClearPoll to statsClearPollMax; a progress line goes to p.w at most
// every statsClearProgressEvery.
func statsWaitGone(ctx context.Context, ws statsClearWS, ids []string, p statsWaitProgress) ([]string, error) {
	clk := statsClearClock
	begin := clk.Now()
	deadline := begin.Add(flagStatsClearWait)
	lastLine := begin
	interval := statsClearPoll
	left := slices.Clone(ids)
	fails := 0
	for {
		meta, err := ws.StatisticsMetadata(ctx, ids)
		if err == nil {
			fails = 0
			left = left[:0]
			for _, m := range meta {
				if slices.Contains(ids, m.StatisticID) {
					left = append(left, m.StatisticID)
				}
			}
			if len(left) == 0 {
				return nil, nil
			}
		} else if fails++; fails >= statsClearReadFailures {
			sort.Strings(left)
			return left, fmt.Errorf("reading the metadata back failed %d times in a row: %w", fails, err)
		}
		now := clk.Now()
		if ctx.Err() != nil {
			sort.Strings(left)
			return left, ctx.Err()
		}
		if !now.Before(deadline) {
			sort.Strings(left)
			return left, nil
		}
		if p.w != nil && now.Sub(lastLine) >= statsClearProgressEvery {
			lastLine = now
			_, _ = fmt.Fprintf(p.w, "stats clear: chunk %d of %d: %d of %d still in HA's statistics after %s "+
				"(waiting up to %s)\n", p.chunk, p.chunks, len(left), len(ids),
				now.Sub(begin).Round(time.Second), formatStatsWait(flagStatsClearWait))
		}
		clk.Sleep(ctx, min(interval, deadline.Sub(now)))
		interval = min(interval*2, statsClearPollMax)
	}
}

// statsReappeared reads the cleared statistics back once more at the end; one
// that is there again (an integration imported it anew, an entity came back)
// is a warning, never a silent success.
func statsReappeared(ctx context.Context, ws statsClearWS, cleared []string) string {
	if len(cleared) == 0 {
		return ""
	}
	meta, err := ws.StatisticsMetadata(ctx, cleared)
	if err != nil {
		return "the cleared statistics could not be read back at the end: " + err.Error()
	}
	var back []string
	for _, m := range meta {
		back = append(back, m.StatisticID)
	}
	if len(back) == 0 {
		return ""
	}
	sort.Strings(back)
	return "back in the metadata by the end of the run (something writes them again): " + strings.Join(back, ", ")
}
