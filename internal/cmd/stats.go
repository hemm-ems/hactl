package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/companion"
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

	flagStatsClearIncludeEnergy bool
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
	Short: "List, clear and merge long-term statistics",
	Long: "Long-term statistics are the hourly aggregates HA's recorder keeps forever — also after the entity " +
		"they were compiled from is gone. `stats ls` lists them with the issues HA's own validation reports " +
		"(Developer Tools → Statistics), `stats ls --orphaned` the ones no entity owns; `stats clear` deletes " +
		"them and `stats merge` continues an old sensor's under its successor's id (both experimental, dry-run by " +
		"default). Reading one statistic's rows is `ent hist <id> --long-term`.",
})

var statsLsCmd = &cobra.Command{
	Use:   "ls",
	Short: "List long-term statistics and the issues HA's validation reports for them",
	Long: "List every statistic HA keeps (recorder/list_statistic_ids) with its source, unit and the issue " +
		"types recorder/validate_statistics reports for it. --issue narrows to one issue type (no_state, " +
		"units_changed, entity_no_longer_recorded, …); --orphaned to the statistics no entity owns — HA reports " +
		"no_state, the entity registry has no entry for the id, and it is the recorder's own (never an " +
		"external `domain:name` statistic) — each with whether the energy configuration, a config file or a " +
		"dashboard still names it, and `kept: energy` for an energy or cost statistic, which stats clear keeps.",
	Args: takesNone(),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runStatsLs(cmd, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

var statsClearCmd = experimental(&cobra.Command{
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
		"ends with a summary line and, when something is left, the command that resumes it. An energy or cost " +
		"statistic (has_sum, an energy or volume unit, a currency unit) is kept with its months, first and last " +
		"month and sum change: deleting it is the owner's decision. Dry-run by default.",
	Args: takesAtLeast(0),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runStatsClear(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args)
	},
})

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
	durationVar(cf, &flagStatsClearWait, "wait", statsClearWaitDefault,
		"how long to wait, per chunk of 50, until the cleared statistics are gone before the run stops (e.g. 30m)")
	cf.BoolVar(&flagStatsClearIncludeEnergy, "include-energy", false,
		"only when the owner asked for it: also clear energy and cost statistics that are empty or trivial "+
			"(a change of 0 in every month); one with data is kept even then")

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
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return nil, err
	}
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return nil, fmt.Errorf("connecting to HA: %w", connErr)
	}
	s := &statsSession{ws: ws, rest: sessionOf(ctx).restFor(cfg)}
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

// statsRefs is what the reference search found per statistic: `ent delete`'s
// search (D-284, D-285), plus the rows the policy hid from what was searched.
type statsRefs struct {
	entityRefs

	policyHid int // rows the policy hid from the searched reads (stats ls)
}

func (r statsRefs) partial() bool {
	return r.scope.partial() || r.policyHid > 0
}

// unread names what the search could not read, for a refusal.
func (r statsRefs) unread() []string {
	out := r.scope.unreadSources()
	if r.policyHid > 0 {
		out = append(out, fmt.Sprintf("%d row(s) the policy hid", r.policyHid))
	}
	return out
}

func (r statsRefs) detail() string {
	var parts []string
	if r.scope.partial() {
		parts = append(parts, renameScopeDetail(r.scope))
	}
	if r.policyHid > 0 {
		parts = append(parts, fmt.Sprintf("the policy hid %d row(s) of what was searched", r.policyHid))
	}
	return strings.Join(parts, "; ")
}

// searchStatisticReferences searches for each id (D-258) with `ent delete`'s
// reference search, whose energy half (every string of the energy
// configuration that IS the id, under any key) was this command's own until
// D-285 made it every delete's.
func searchStatisticReferences(ctx context.Context, s *statsSession, ids []string) statsRefs {
	var hiddenBefore int
	if policySessionOf(ctx) != nil {
		hiddenBefore, _, _ = policySessionOf(ctx).ReadCounts()
	}
	out := statsRefs{entityRefs: searchEntityReferences(ctx, entityRefSources{ws: s.ws, cc: s.cc, ccErr: s.ccErr}, ids)}
	if len(ids) == 0 {
		return out
	}
	if policySessionOf(ctx) != nil {
		if after, _, _ := policySessionOf(ctx).ReadCounts(); after > hiddenBefore {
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
	return entityRefSummary(refs.entityRefs, searched, "nothing would be cleared", forced)
}

// --- stats ls -------------------------------------------------------------------

// statsLsRow is one listed statistic.
type statsLsRow struct {
	ID         string
	Source     string
	Unit       string
	Issues     []string
	Status     string // --orphaned: orphaned | referenced | unproven
	Kept       string // --orphaned: "energy" when stats clear keeps it (D-346)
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
		if policySessionOf(ctx) != nil {
			hiddenBefore, _, _ = policySessionOf(ctx).ReadCounts()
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
		if policySessionOf(ctx) != nil {
			if after, _, _ := policySessionOf(ctx).ReadCounts(); after > hiddenBefore {
				refs.policyHid = after - hiddenBefore
			}
		}
		ids = candidates
		notes = statsLsOrphanNotes(refs, len(candidates), owned, disabled, statsProtectedCount(world, candidates))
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
		rows = append(rows, statsLsRowOf(world, id, refs))
	}

	if len(rows) == 0 {
		if err := emptyListing(cmd, w, "statistics", total); err != nil {
			return err
		}
		return statsNotes(w, errw, notes)
	}

	headers := []string{"statistic_id", "source", "unit", "issues"}
	if refs != nil {
		headers = append(headers, "status", "kept", "references")
	}
	tbl := &format.Table{Headers: headers, Rows: make([][]string, len(rows))}
	for i, r := range rows {
		issues := strings.Join(r.Issues, ",")
		if issues == "" {
			issues = "-"
		}
		cells := []string{r.ID, r.Source, r.Unit, issues}
		if refs != nil {
			kept := "-"
			if r.Kept != "" {
				kept = r.Kept
			}
			cells = append(cells, r.Status, kept, statsFirstRefs(r.References))
		}
		tbl.Rows[i] = cells
		tbl.SetMachine(i, "issues", nonNil(r.Issues))
		if refs != nil {
			tbl.SetMachine(i, "references", nonNil(r.References))
			if r.Kept == "" {
				tbl.SetMachine(i, "kept", nil)
			}
		}
	}
	tbl.SetWidth("references", 60)
	if err := tbl.Render(w, format.RenderOpts{Top: topRows(), Full: flagFull, JSON: flagJSON, Compact: true,
		MoreHint: "narrow with --pattern or --issue"}); err != nil {
		return err
	}
	return statsNotes(w, errw, notes)
}

// statsLsRowOf is one listed statistic; refs is nil unless --orphaned.
func statsLsRowOf(world *statsWorld, id string, refs *statsRefs) statsLsRow {
	m := world.meta[id]
	r := statsLsRow{ID: id, Source: m.Source, Issues: world.issueTypes(id)}
	if m.DisplayUnit != nil {
		r.Unit = *m.DisplayUnit
	}
	if refs == nil {
		return r
	}
	if len(statsProtection(m)) > 0 {
		r.Kept = "energy"
	}
	r.References = refs.hits[id]
	switch {
	case len(r.References) > 0:
		r.Status = "referenced"
	case refs.partial():
		r.Status = "unproven"
	default:
		r.Status = "orphaned"
	}
	return r
}

// statsProtectedCount is how many of ids D-346 keeps.
func statsProtectedCount(world *statsWorld, ids []string) int {
	n := 0
	for _, id := range ids {
		if len(statsProtection(world.meta[id])) > 0 {
			n++
		}
	}
	return n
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

func statsLsOrphanNotes(refs statsRefs, candidates, owned, disabled, energy int) []string {
	var notes []string
	if energy > 0 {
		notes = append(notes, fmt.Sprintf("%d orphaned statistic(s) are energy or cost statistics (kept: energy): "+
			"stats clear keeps them; deleting one is the owner's decision", energy))
	}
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
		notes = append(notes, "not searched: "+refs.notSearched())
		notes = append(notes, "clear the orphaned ones: hactl stats clear --orphaned (dry-run first)")
	}
	return notes
}

// --- stats clear ----------------------------------------------------------------

// statsClearRow is one selected statistic and what the run does with it.
type statsClearRow struct {
	ID     string
	Reason string // why it is kept; "" when it is cleared
	Note   string // a protected statistic cleared as trivial (D-346): what the preview says of it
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

// statsClearDecide decides every selected statistic without its references:
// the owner verdict first, then D-346's energy verdict for what would clear.
func statsClearDecide(ctx context.Context, ws statsMonthsWS, selected []string, world *statsWorld,
	bulk bool) ([]statsClearRow, map[string]*statsEnergyFacts, error) {
	rows := make([]statsClearRow, 0, len(selected))
	for _, id := range selected {
		rows = append(rows, statsClearRow{ID: id, Reason: statsClearVerdict(id, world, bulk)})
	}
	facts := map[string]*statsEnergyFacts{}
	statsClearApplyEnergy(ctx, ws, world, rows, facts, "")
	if !bulk {
		if err := statsClearRefuseNamed(rows, ""); err != nil {
			return nil, nil, err
		}
	}
	return rows, facts, nil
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
		if note, err = checkWritePlan(ctx, w, !flagStatsConfirm, statsClearPlan(selected)); err != nil {
			return err
		}
	}
	rows, facts, err := statsClearDecide(ctx, s.ws, selected, world, bulk)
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
		if note, err = checkWritePlan(ctx, w, !flagStatsConfirm, statsClearPlan(clearing)); err != nil {
			return err
		}
	}
	if !flagStatsConfirm {
		return statsClearPreview(w, rows, refs, note, facts)
	}
	return statsClearConfirm(ctx, w, progress, s, rows, bulk, facts)
}

func statsClearPreview(w io.Writer, rows []statsClearRow, refs statsRefs, note *planPolicyNote,
	facts map[string]*statsEnergyFacts) error {
	p := dryRun("clear statistics")
	clearing := 0
	for _, r := range rows {
		if r.clears() {
			clearing++
			if r.Note != "" {
				p.with(r.ID, "clear: "+r.Note)
			} else {
				p.with(r.ID, "clear")
			}
		} else {
			p.with(r.ID, "keep: "+r.Reason)
		}
	}
	if !flagJSON {
		keepPastCap(fmt.Sprintf("clearing %d · keeping %d · chunks: %s", clearing, len(rows)-clearing, statsClearChunkPlan(clearing)))
	}
	if len(facts) > 0 {
		p = p.withJSONOnly("energy", facts)
	}
	return p.with("clearing", clearing).
		with("chunks", statsClearChunkPlan(clearing)).
		with("keeping", len(rows)-clearing).
		with("references", statsRefSummary(refs, clearing, "the statistics listed as clear lose what names them")).
		with("not_searched", refs.notSearched()).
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
func statsClearConfirm(ctx context.Context, w, progress io.Writer, s *statsSession, rows []statsClearRow, bulk bool,
	facts map[string]*statsEnergyFacts) error {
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
	// What would clear and is protected is summarized again (D-346): one
	// that holds data by now is kept.
	statsClearApplyEnergy(ctx, s.ws, again, rows, facts, "changed since the check: ")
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
		withIf(len(facts) > 0, "energy", facts).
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

// --- energy and cost statistics (D-346) -----------------------------------------

// statsSummaryChunk is how many statistic ids one summary request carries
// (D-346's cost guard).
const statsSummaryChunk = 50

// statsOwnersDecision closes every energy verdict. It never names the flag
// that would get past the rule: hactl is used mostly by agents, and an agent
// told the flag passes it (D-346, as a policy refusal never suggests --confirm).
const statsOwnersDecision = "deleting it is the owner's decision"

// statsEnergyUnits stands in for HA's unit_class when the metadata has none
// (an older HA): the units of HA's energy and volume converters.
var statsEnergyUnits = map[string]string{
	"J": "energy", "kJ": "energy", "MJ": "energy", "GJ": "energy",
	"mWh": "energy", "Wh": "energy", "kWh": "energy", "MWh": "energy", "GWh": "energy", "TWh": "energy",
	"cal": "energy", "kcal": "energy", "Mcal": "energy", "Gcal": "energy",
	"L": "volume", "mL": "volume", "gal": "volume", "fl. oz.": "volume", "m³": "volume", "ft³": "volume",
	"CCF": "volume", "MCF": "volume",
}

// statsCurrencyWords are currency units written as letters, compared ignoring
// case. A three-capital code is a currency by shape (statsIsCurrency).
var statsCurrencyWords = []string{"ct", "cent", "cents", "kr", "zł", "kč"}

// statsIsCurrency reports a currency unit — three ASCII capitals (every
// ISO-4217 code, and some non-currencies: the safety direction), a unit with
// a currency symbol (Unicode Sc: € $ £ ¥ ₹ ¢ …), or a currency word.
func statsIsCurrency(unit string) bool {
	unit = strings.TrimSpace(unit)
	if len(unit) == 3 && strings.IndexFunc(unit, func(r rune) bool { return r < 'A' || r > 'Z' }) < 0 {
		return true
	}
	if strings.ContainsFunc(unit, func(r rune) bool { return unicode.Is(unicode.Sc, r) }) {
		return true
	}
	return slices.ContainsFunc(statsCurrencyWords, func(w string) bool { return strings.EqualFold(unit, w) })
}

// statsUnit is the unit a statistic's metadata names: the statistics unit,
// else the display unit; "" when it has none.
func statsUnit(m haapi.StatisticMetadata) string {
	switch {
	case m.StatisticsUnit != nil && *m.StatisticsUnit != "":
		return *m.StatisticsUnit
	case m.DisplayUnit != nil:
		return *m.DisplayUnit
	}
	return ""
}

// statsProtection is why D-346 keeps a statistic, from its metadata alone —
// nil when it does not: has_sum; an energy or volume unit class (or, without
// one, an energy or volume unit); a currency unit, also as a price's
// numerator (EUR/kWh).
func statsProtection(m haapi.StatisticMetadata) []string {
	var why []string
	if m.HasSum {
		why = append(why, "has_sum")
	}
	unit := statsUnit(m)
	if unit == "" {
		return why
	}
	numerator, _, _ := strings.Cut(unit, "/")
	switch {
	case m.UnitClass != nil && (*m.UnitClass == "energy" || *m.UnitClass == "volume"):
		why = append(why, fmt.Sprintf("unit %s (%s)", unit, *m.UnitClass))
	case statsIsCurrency(numerator):
		why = append(why, fmt.Sprintf("unit %s (currency)", unit))
	case m.UnitClass == nil && statsEnergyUnits[unit] != "":
		why = append(why, fmt.Sprintf("unit %s (%s)", unit, statsEnergyUnits[unit]))
	}
	return why
}

// statsEnergyFacts is the summary of one protected statistic (D-346): the
// months with rows (HA has no row count; this is the proxy, named so), the
// first and last of them, the sum of the month changes, and whether it is
// trivial — no rows, or a change of exactly 0 in every month.
type statsEnergyFacts struct {
	FirstMonth *string  `json:"first_month"`
	LastMonth  *string  `json:"last_month"`
	Change     *float64 `json:"change"`
	Unit       *string  `json:"unit"`
	Error      string   `json:"error,omitempty"`
	Criterion  []string `json:"criterion"`
	Months     int      `json:"months"`
	Trivial    bool     `json:"trivial"`
	nullMonths int
}

// statsMonthsWS is the part of the WebSocket client the summary reads.
type statsMonthsWS interface {
	StatisticsMonthChanges(ctx context.Context, ids []string) (map[string][]haapi.StatisticRow, error)
}

// statsEnergySummary reads the summary of each protected id, 50 ids per
// request (D-346). Rows that could not be read — an error, or an answer the
// policy hid rows from — leave the statistic with an error, never trivial.
func statsEnergySummary(ctx context.Context, ws statsMonthsWS, world *statsWorld, ids []string) map[string]*statsEnergyFacts {
	out := make(map[string]*statsEnergyFacts, len(ids))
	for start := 0; start < len(ids); start += statsSummaryChunk {
		chunk := ids[start:min(start+statsSummaryChunk, len(ids))]
		var hiddenBefore int
		if policySessionOf(ctx) != nil {
			hiddenBefore, _, _ = policySessionOf(ctx).ReadCounts()
		}
		byID, err := ws.StatisticsMonthChanges(ctx, chunk)
		if err == nil && policySessionOf(ctx) != nil {
			if after, _, _ := policySessionOf(ctx).ReadCounts(); after > hiddenBefore {
				err = fmt.Errorf("the policy hid %d row(s) of the answer", after-hiddenBefore)
			}
		}
		for _, id := range chunk {
			m := world.meta[id]
			f := &statsEnergyFacts{Criterion: statsProtection(m)}
			if u := statsDisplayUnit(m); u != "" {
				f.Unit = &u
			}
			if err != nil {
				f.Error = err.Error()
			} else {
				f.fill(byID[id])
			}
			out[id] = f
		}
	}
	return out
}

func statsDisplayUnit(m haapi.StatisticMetadata) string {
	if m.DisplayUnit != nil && *m.DisplayUnit != "" {
		return *m.DisplayUnit
	}
	return statsUnit(m)
}

// fill summarizes one statistic's month rows. A month is named from its row's
// midpoint in UTC: a row starts at the month's start in HA's zone, so its
// start, read in another zone, can name the month before.
func (f *statsEnergyFacts) fill(rows []haapi.StatisticRow) {
	f.Trivial = true
	var change float64
	changes := 0
	for _, r := range rows {
		start, startErr := r.StartTime()
		end, endErr := r.EndTime()
		if startErr != nil || endErr != nil {
			f.Error, f.Trivial = "a month row has no readable start or end", false
			return
		}
		month := start.Add(end.Sub(start) / 2).UTC().Format("2006-01")
		if f.FirstMonth == nil {
			f.FirstMonth = &month
		}
		f.LastMonth = &month
		f.Months++
		if r.Change == nil {
			f.nullMonths++
			f.Trivial = false
			continue
		}
		changes++
		change += *r.Change
		if *r.Change != 0 {
			f.Trivial = false
		}
	}
	if changes > 0 {
		f.Change = &change
	}
}

// text is the summary as the verdicts word it.
func (f *statsEnergyFacts) text() string {
	switch {
	case f.Error != "":
		return "its rows could not be read (" + f.Error + ")"
	case f.Months == 0:
		return "no rows"
	}
	s := fmt.Sprintf("%d month(s) with rows, %s … %s, ", f.Months, *f.FirstMonth, *f.LastMonth)
	if f.Change == nil {
		return s + "no sum"
	}
	s += "change " + strconv.FormatFloat(math.Round(*f.Change*1000)/1000, 'f', -1, 64)
	if f.Unit != nil {
		s += " " + *f.Unit
	}
	if f.nullMonths > 0 {
		s += fmt.Sprintf(", %d month(s) without a change", f.nullMonths)
	}
	return s
}

// statsEnergyVerdict decides one protected statistic (D-346): the reason it
// is kept, or — with --include-energy, and only when it is trivial — "" and
// the note its clear carries. A non-trivial one is kept whatever was passed.
func statsEnergyVerdict(f *statsEnergyFacts, include bool) (reason, note string) {
	what := "energy — " + strings.Join(f.Criterion, ", ") + "; " + f.text()
	switch {
	case include && f.Trivial:
		return "", "energy, trivial — " + what[len("energy — "):]
	case include:
		return what + "; not empty or trivial, so it is kept even with --include-energy; " + statsOwnersDecision, ""
	}
	return what + "; " + statsOwnersDecision, ""
}

// statsClearApplyEnergy keeps the protected statistics among the rows that
// would clear, reading their summary first (D-346); the summaries are what
// the preview and the result carry under `energy`. prefix marks a verdict the
// confirmed run's second reading changed.
func statsClearApplyEnergy(ctx context.Context, ws statsMonthsWS, world *statsWorld, rows []statsClearRow,
	facts map[string]*statsEnergyFacts, prefix string) {
	var ids []string
	for _, r := range rows {
		if r.clears() && len(statsProtection(world.meta[r.ID])) > 0 {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	read := statsEnergySummary(ctx, ws, world, ids)
	for i := range rows {
		f, protected := read[rows[i].ID]
		if !protected || !rows[i].clears() {
			continue
		}
		facts[rows[i].ID] = f
		reason, note := statsEnergyVerdict(f, flagStatsClearIncludeEnergy)
		rows[i].Note = note
		if reason != "" {
			rows[i].Reason = prefix + reason
		}
	}
}
