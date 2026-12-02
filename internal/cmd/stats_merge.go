package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/backupfile"
	"github.com/hemm-ems/hactl/internal/clock"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
	"github.com/hemm-ems/hactl/internal/statsmerge"
)

// ---------------------------------------------------------------------------
// stats merge — continue an old sensor's long-term statistics under the id of
// the sensor that replaced it (#255, D-348…D-355).
//
// What is planned is internal/statsmerge's, over rows this file reads; this
// file refuses the pairs that cannot be merged, saves both series, writes, and
// reads back. Undo is stats_merge_undo.go.
// ---------------------------------------------------------------------------

var (
	flagStatsMergeConfirm bool
	flagStatsMergeUndo    string
)

const (
	// statsMergeChunk is how many rows one import request carries (D-352).
	statsMergeChunk = 10_000
	// statsMergeMargin is how long after the top of the hour the hour that
	// just ended is still HA's to write (D-350).
	statsMergeMargin = 10 * time.Minute
	// statsMergeWait bounds how long a run waits for HA's recorder to have
	// worked off what it queued.
	statsMergeWait = 10 * time.Minute
	// statsMergeShown is how many entries of a list the text form prints.
	statsMergeShown = 3
)

var statsMergeCmd = experimental(&cobra.Command{
	Use:   "merge [<old_statistic_id> <new_statistic_id>]",
	Short: "Continue an old sensor's long-term statistics under its successor's id (dry-run by default)",
	Long: "Join the long-term statistics of a sensor that was replaced onto those of the sensor that replaced it: " +
		"the new id then holds the hours of both. The new series' sums move up by the old series' running total at " +
		"the handover, and the hours only the old series has are imported; in the one hour both may share, both " +
		"count. Nothing the new series holds is overwritten and the old series stays as it is. Refused, without an " +
		"override: external statistics (domain:name), a sum with a mean, different unit classes, series that ran in " +
		"parallel, an old series with nothing to add, a sum that drops at the handover without being a clean " +
		"restart, and any write into an hour Home Assistant has not finished. Both series are saved before the " +
		"first write; `stats merge --undo <backup>` restores the new one from that file. Dry-run by default.",
	Args: takesAtMost(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if flagStatsMergeUndo != "" || cmd.Flags().Changed("undo") {
			if len(args) > 0 {
				return &flagContractError{msg: "--undo takes the backup alone: it names the statistic to restore"}
			}
			return runStatsMergeUndo(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), flagStatsMergeUndo)
		}
		if len(args) != 2 {
			return fmt.Errorf("stats merge takes two statistic ids, the old one and its successor (got %d), "+
				"or --undo <backup>", len(args))
		}
		return runStatsMerge(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args[0], args[1])
	},
})

func init() {
	f := statsMergeCmd.Flags()
	f.BoolVar(&flagStatsMergeConfirm, "confirm", false, "actually write (default is dry-run)")
	f.StringVar(&flagStatsMergeUndo, "undo", "",
		"restore the new id's statistics from the `backup` a merge wrote (backups/stats/*.json), instead of merging")
	statsCmd.AddCommand(statsMergeCmd)
}

// --- reading -------------------------------------------------------------------

// statsMergeRead is the recorder and clock half of a session, the part the
// merge and its undo talk to.
type statsMergeRead struct {
	s *statsSession
}

// metadata returns the metadata of the given ids; an id without a statistic is
// absent.
func (r statsMergeRead) metadata(ctx context.Context, ids ...string) (map[string]haapi.StatisticMetadata, error) {
	list, err := r.s.ws.StatisticsMetadata(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("reading the statistics' metadata: %w", err)
	}
	out := make(map[string]haapi.StatisticMetadata, len(list))
	for _, m := range list {
		out[m.StatisticID] = m
	}
	return out, nil
}

// rows reads rows of id in m's unit.
func (r statsMergeRead) rows(ctx context.Context, id string, start, end time.Time, period string, m haapi.StatisticMetadata) ([]statsmerge.Row, error) {
	raw, err := r.s.ws.StatisticStoredRows(ctx, id, start, end, period, m.UnitClass, m.StatisticsUnit)
	if err != nil {
		return nil, fmt.Errorf("reading the statistics of %s: %w", id, err)
	}
	out := make([]statsmerge.Row, len(raw))
	for i := range raw {
		t, terr := raw[i].StartTime()
		if terr != nil {
			return nil, terr
		}
		out[i] = statsmerge.Row{
			Start: t.UTC(), LastReset: raw[i].LastResetTime(), Sum: raw[i].Sum, State: raw[i].State,
			Mean: raw[i].Mean, Min: raw[i].Min, Max: raw[i].Max,
		}
	}
	return out, nil
}

func (r statsMergeRead) allRows(ctx context.Context, id string, m haapi.StatisticMetadata) ([]statsmerge.Row, error) {
	return r.rows(ctx, id, time.Unix(0, 0), time.Time{}, "hour", m)
}

// withOwnLastReset gives converted rows the last_reset of the same hours read in
// their own unit: HA 2026.10 puts that time through the unit's factor as if it
// were a reading, and a merge would store it. An hour the own read lacks — it
// was compiled between the two — is in no backup and is left out.
func withOwnLastReset(converted, own []statsmerge.Row) []statsmerge.Row {
	reset := make(map[int64]*time.Time, len(own))
	for i := range own {
		reset[own[i].Start.Unix()] = own[i].LastReset
	}
	out := make([]statsmerge.Row, 0, len(converted))
	for _, row := range converted {
		at, ok := reset[row.Start.Unix()]
		if !ok {
			continue
		}
		row.LastReset = at
		out = append(out, row)
	}
	return out
}

// openRows are the 5-minute rows of id after its last hourly one: the hours HA
// has not compiled yet.
func (r statsMergeRead) openRows(ctx context.Context, id string, m haapi.StatisticMetadata, hourly []statsmerge.Row, now time.Time) ([]statsmerge.Row, error) {
	from := now.Add(-24 * time.Hour)
	if len(hourly) > 0 {
		from = hourly[len(hourly)-1].Start.Add(time.Hour)
	}
	return r.rows(ctx, id, from, time.Time{}, "5minute", m)
}

// now is the clock the current hour is decided by: the earlier of Home
// Assistant's own and this machine's (D-350).
func (r statsMergeRead) now(ctx context.Context) (time.Time, error) {
	server, err := r.s.rest.ServerTime(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("reading Home Assistant's clock: %w", err)
	}
	if local := statsClearClock.Now(); local.Before(server) {
		return local.UTC(), nil
	}
	return server.UTC(), nil
}

// statsMergeCutoff is the first hour nothing may be written into.
func statsMergeCutoff(now time.Time) time.Time {
	return now.UTC().Add(-statsMergeMargin).Truncate(time.Hour)
}

func statsMergeTooLate(hour time.Time) error {
	return fmt.Errorf("refused: the hour starting %s is one Home Assistant may still be writing, and hactl never "+
		"writes into it. Nothing was changed. Run it again from %s", statsHourText(hour),
		statsHourText(hour.Add(time.Hour+statsMergeMargin)))
}

// --- refusals ------------------------------------------------------------------

// statsMergeExternal refuses an external statistic (D-351).
func statsMergeExternal(ids ...string) error {
	for _, id := range ids {
		if isExternalStatistic(id) {
			return fmt.Errorf("refused: %s is an external statistic — the integration that owns it imports its recent "+
				"hours again and again and would write over what was merged. Nothing was changed", id)
		}
	}
	return nil
}

// statsMergePair refuses two statistics that cannot be one (D-351).
func statsMergePair(oldM, newM haapi.StatisticMetadata) (statsmerge.Kind, error) {
	if newM.MeanType == nil || oldM.MeanType == nil {
		return "", errors.New("refused: this Home Assistant does not report a statistic's mean_type, which an import has " +
			"to carry; update Home Assistant (2025.11 or newer)")
	}
	kind := func(m haapi.StatisticMetadata) string {
		switch {
		case m.HasSum:
			return "a sum"
		case *m.MeanType == 2:
			return "a circular mean"
		case *m.MeanType != 0:
			return "a mean"
		}
		return "neither a sum nor a mean"
	}
	if kind(oldM) != kind(newM) || *oldM.MeanType != *newM.MeanType {
		return "", fmt.Errorf("refused: %s is %s and %s is %s — they cannot be one statistic", oldM.StatisticID, kind(oldM),
			newM.StatisticID, kind(newM))
	}
	if !newM.HasSum && *newM.MeanType == 0 {
		return "", fmt.Errorf("refused: %s holds neither a sum nor a mean", newM.StatisticID)
	}
	class := func(m haapi.StatisticMetadata) string {
		if m.UnitClass == nil {
			return ""
		}
		return *m.UnitClass
	}
	oldU, newU := statsStoredUnit(oldM), statsStoredUnit(newM)
	if class(oldM) != class(newM) || (class(newM) == "" && oldU != newU) {
		return "", fmt.Errorf("refused: %s is in %s and %s in %s — Home Assistant has no conversion between them",
			oldM.StatisticID, statsUnitText(oldM), newM.StatisticID, statsUnitText(newM))
	}
	if newM.HasSum {
		return statsmerge.KindSum, nil
	}
	return statsmerge.KindMean, nil
}

func statsStoredUnit(m haapi.StatisticMetadata) string {
	if m.StatisticsUnit == nil {
		return ""
	}
	return *m.StatisticsUnit
}

func statsUnitText(m haapi.StatisticMetadata) string {
	u := statsStoredUnit(m)
	if u == "" {
		u = "no unit"
	}
	if m.UnitClass != nil {
		u += " (" + *m.UnitClass + ")"
	}
	return u
}

// statsMergeRefusal says in words what the planner refused.
func statsMergeRefusal(err error, oldID, newID, unit string) error {
	var r *statsmerge.RefusalError
	if !errors.As(err, &r) {
		return err
	}
	switch r.Code {
	case statsmerge.NothingToFill:
		return fmt.Errorf("refused: nothing to fill — %s holds no hour that %s lacks. Nothing was changed", oldID, newID)
	case statsmerge.Parallel:
		return fmt.Errorf("refused: the two series ran in parallel — both hold %s beyond the one hour of a handover, the "+
			"first %s. Merged they would be counted twice; %s is no predecessor of %s but a second sensor. Nothing was "+
			"changed", countHours(r.Hours), statsHourText(r.First), oldID, newID)
	case statsmerge.CurrentHour:
		return statsMergeTooLate(r.First.Add(time.Duration(r.Hours-1) * time.Hour))
	case statsmerge.SumDecrease:
		id := oldID
		if r.Series == "new" {
			id = newID
		}
		return fmt.Errorf("refused: at the splice %s the sum of %s drops from %s to %s, and that is no clean restart — a "+
			"meter that began again at zero would stand at no more than one usual hour (%s). Nothing was changed; correct "+
			"the sum in Home Assistant (Developer Tools → Statistics) first", statsHourText(r.First), id,
			statsValue(r.From, unit), statsValue(r.To, unit), statsValue(r.Usual, unit))
	}
	return err
}

func countHours(n int) string {
	if n == 1 {
		return "1 hour"
	}
	return strconv.Itoa(n) + " hours"
}

// statsHourText renders an hour for a reader, in the reader's zone.
func statsHourText(t time.Time) string { return clock.Long(t.Format(time.RFC3339)) }

func statsValue(v float64, unit string) string {
	s := strconv.FormatFloat(math.Round(v*1000)/1000, 'f', -1, 64)
	if unit != "" {
		s += " " + unit
	}
	return s
}

// --- what the preview and the result show -------------------------------------

// statsMergeSide describes one series.
type statsMergeSide struct {
	ID    string     `json:"statistic_id"`
	Unit  string     `json:"unit"`
	First *time.Time `json:"first"`
	Last  *time.Time `json:"last"`
	Hours int        `json:"hours"`
}

func newStatsMergeSide(m haapi.StatisticMetadata, rows []statsmerge.Row) statsMergeSide {
	s := statsMergeSide{ID: m.StatisticID, Unit: statsStoredUnit(m), Hours: len(rows)}
	if len(rows) > 0 {
		s.First, s.Last = &rows[0].Start, &rows[len(rows)-1].Start
	}
	return s
}

func (s statsMergeSide) String() string {
	out := s.ID + " — " + countHours(s.Hours)
	if s.First != nil {
		out += ", " + statsHourText(*s.First) + " … " + statsHourText(*s.Last)
	}
	if s.Unit != "" {
		out += ", in " + s.Unit
	}
	return out
}

// statsMergeSpan is a set of hours.
type statsMergeSpan struct {
	Hours int        `json:"hours"`
	First *time.Time `json:"first,omitempty"`
	Last  *time.Time `json:"last,omitempty"`
}

func (s statsMergeSpan) String() string {
	out := countHours(s.Hours)
	if s.First != nil {
		out += ", " + statsHourText(*s.First) + " … " + statsHourText(*s.Last)
	}
	return out
}

func statsSpanOf(rows []statsmerge.Row) statsMergeSpan {
	s := statsMergeSpan{Hours: len(rows)}
	if len(rows) > 0 {
		s.First, s.Last = &rows[0].Start, &rows[len(rows)-1].Start
	}
	return s
}

// statsMergeList prints the first few entries of a list; JSON has them all.
type statsMergeList[T fmt.Stringer] []T

func (l statsMergeList[T]) String() string {
	parts := make([]string, 0, statsMergeShown+1)
	for i, e := range l {
		if i == statsMergeShown {
			parts = append(parts, fmt.Sprintf("and %d more (--json)", len(l)-i))
			break
		}
		parts = append(parts, e.String())
	}
	return strings.Join(parts, "; ")
}

type statsMergeShift struct {
	Hour  time.Time `json:"hour"`
	Delta float64   `json:"delta"`
	unit  string
}

func (s statsMergeShift) String() string {
	sign := "+"
	if s.Delta < 0 {
		sign = ""
	}
	return sign + statsValue(s.Delta, s.unit) + " from " + statsHourText(s.Hour) + " on"
}

type statsMergeHour time.Time

func (h statsMergeHour) String() string { return statsHourText(time.Time(h)) }

func (h statsMergeHour) MarshalJSON() ([]byte, error) { return json.Marshal(time.Time(h)) }

type statsMergeRestart struct {
	statsmerge.Restart

	unit string
}

func (r statsMergeRestart) String() string {
	return fmt.Sprintf("%s: the %s series starts again (%s → %s), counted from zero", statsHourText(r.Hour), r.Series,
		statsValue(r.From, r.unit), statsValue(r.To, r.unit))
}

type statsMergeEntry struct {
	statsmerge.Entry

	unit string
}

func (e statsMergeEntry) String() string {
	what := "first sum"
	if !e.First {
		what = "rise over its gap"
	}
	out := fmt.Sprintf("%s: the %s series' %s counts %s", statsHourText(e.Hour), e.Series, what, statsValue(e.Counts, e.unit))
	if e.Unusual {
		out += fmt.Sprintf(" — UNUSUAL, its largest usual hour is %s; HA shows the same spike today",
			statsValue(e.LargestHour, e.unit))
	}
	return out
}

// statsMergeTotals is what each series consumed and what the merged one holds.
type statsMergeTotals struct {
	Old    float64 `json:"old"`
	New    float64 `json:"new"`
	Merged float64 `json:"merged"`
	Unit   string  `json:"unit"`
}

func (t statsMergeTotals) String() string {
	return fmt.Sprintf("old %s + new %s = %s", statsValue(t.Old, ""), statsValue(t.New, ""), statsValue(t.Merged, t.Unit))
}

type statsMergeDecreases struct {
	Old    int `json:"old"`
	New    int `json:"new"`
	Merged int `json:"merged"`
}

func (d statsMergeDecreases) String() string {
	return fmt.Sprintf("%d (old %d, new %d) — the series' own, kept as they are", d.Merged, d.Old, d.New)
}

// statsMergeFacts is everything the dry run and the result say about a merge,
// in one order for both.
type statsMergeFacts struct {
	old, target statsMergeSide
	plan        *statsmerge.Plan
	unit        string
	energy      []string
	energyErr   string
	stillRuns   bool // the old series recorded in HA's last compiled hour
}

// each calls fn for every fact in reading order.
func (f *statsMergeFacts) each(fn func(key string, value any)) {
	p := f.plan
	fn("old", f.old)
	fn("new", f.target)
	fn("fill", statsSpanOf(p.Fill))
	if p.Kind == statsmerge.KindSum {
		shifts := make(statsMergeList[statsMergeShift], 0, len(p.Shifts))
		for _, s := range p.Shifts {
			shifts = append(shifts, statsMergeShift{Hour: s.Hour, Delta: s.Delta, unit: f.unit})
		}
		if len(shifts) > 0 {
			fn("shift_new", shifts)
		}
		fn("total", statsMergeTotals{Old: p.OldTotal, New: p.NewTotal, Merged: p.Total, Unit: f.unit})
	}
	if len(p.Handovers) > 0 {
		hours := make(statsMergeList[statsMergeHour], 0, len(p.Handovers))
		for _, h := range p.Handovers {
			hours = append(hours, statsMergeHour(h))
		}
		fn("handover_hour", hours)
	}
	if len(p.Entries) > 0 {
		list := make(statsMergeList[statsMergeEntry], 0, len(p.Entries))
		for _, e := range p.Entries {
			list = append(list, statsMergeEntry{Entry: e, unit: f.unit})
		}
		// the unusual ones first: the text form prints only a few
		slices.SortStableFunc(list, func(a, b statsMergeEntry) int { return -cmpBool(a.Unusual, b.Unusual) })
		fn("enters", list)
	}
	if len(p.Restarts) > 0 {
		list := make(statsMergeList[statsMergeRestart], 0, len(p.Restarts))
		for _, r := range p.Restarts {
			list = append(list, statsMergeRestart{Restart: r, unit: f.unit})
		}
		fn("restarts", list)
	}
	if p.DecreasesOld+p.DecreasesNew+p.Decreases > 0 {
		fn("decreases", statsMergeDecreases{Old: p.DecreasesOld, New: p.DecreasesNew, Merged: p.Decreases})
	}
	if p.OldNoValue > 0 {
		fn("old_without_value", p.OldNoValue)
	}
	if f.stillRuns {
		fn("old_still_records", f.old.ID+" recorded in the last hour: what it records from here on is not in this merge")
	}
	switch {
	case f.energyErr != "":
		fn("energy", "could not be read ("+f.energyErr+"); look whether the Energy dashboard names "+f.old.ID)
	case len(f.energy) > 0:
		fn("energy", statsMergeEnergyNote(f.old.ID, f.target.ID, f.energy))
	}
}

func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// statsMergeEnergyNote names the step hactl does not take (D-352).
func statsMergeEnergyNote(oldID, newID string, where []string) string {
	return fmt.Sprintf("the Energy dashboard names %s (%s); hactl does not edit it. Separate step: replace it with %s in "+
		"Settings → Dashboards → Energy (energy/save_prefs), or the merged hours count twice where it names both",
		oldID, strings.Join(where, ", "), newID)
}

// --- the command ----------------------------------------------------------------

// statsMergePlan is what the policy is asked for a merge (D-354): edit on the
// new id's statistics, and read on the old id's — a write command's own reads
// are exempt (D-82), but this one copies what it reads to where the new id's
// readers see it.
func statsMergePlan(oldID, newID string) *writePlan {
	plan := newWritePlan("merge statistics")
	planStatistic(plan, newID, policy.Edit)
	planStatistic(plan, oldID, policy.Read)
	return plan
}

// statsUndoPlan is what the policy is asked for an undo: it clears the
// statistic before it writes it back.
func statsUndoPlan(id string) *writePlan {
	plan := newWritePlan("undo a statistics merge")
	planStatistic(plan, id, policy.Edit)
	planStatistic(plan, id, policy.Delete)
	return plan
}

func planStatistic(plan *writePlan, id string, v policy.Verb) {
	if !isExternalStatistic(id) {
		plan.add(v, policy.KindEntity, id, "stats")
		return
	}
	plan.failClosed = append(plan.failClosed, enforce.Denial{
		Resource: "statistic:" + id, Verb: v.String(),
		Rule: "fail-closed: no address — an external statistic (" + id + ") has none in the policy grammar, " +
			"so no profile can allow it",
	})
}

func runStatsMerge(ctx context.Context, w, progress io.Writer, oldID, newID string) error {
	if oldID == newID {
		return fmt.Errorf("refused: %s is named as both the old and the new statistic", oldID)
	}
	s, err := openStats(ctx, false)
	if err != nil {
		return err
	}
	defer s.close()
	r := statsMergeRead{s: s}

	note, err := checkWritePlan(w, !flagStatsMergeConfirm, statsMergePlan(oldID, newID))
	if err != nil {
		return err
	}
	if extErr := statsMergeExternal(oldID, newID); extErr != nil {
		return extErr
	}
	m, err := r.prepare(ctx, oldID, newID)
	if err != nil {
		return err
	}
	if !flagStatsMergeConfirm {
		p := dryRun("merge statistics")
		m.facts.each(func(k string, v any) { p.with(k, v) })
		keepPastCapText("total: " + m.facts.summary())
		return p.with("backup", "both series are saved first, to "+statsBackupDir(m.dir)+string(os.PathSeparator)).
			with("undo", "hactl stats merge --undo <backup> --confirm").
			with("old_series", statsMergeOldStays(oldID)).
			withPolicy(note).
			withHint("use --confirm to merge").
			render(w)
	}
	return r.mergeConfirm(ctx, w, progress, m)
}

// configDir is the instance directory the backups go under.
func configDir() string { return config.BestEffortDir(flagDir) }

// keepPastCapText is keepPastCap for a text answer; a JSON one is never cut.
func keepPastCapText(lines ...string) {
	if !flagJSON {
		keepPastCap(lines...)
	}
}

func (f *statsMergeFacts) summary() string {
	if f.plan.Kind == statsmerge.KindSum {
		return statsMergeTotals{Old: f.plan.OldTotal, New: f.plan.NewTotal, Merged: f.plan.Total, Unit: f.unit}.String()
	}
	return statsSpanOf(f.plan.Fill).String() + " added to " + f.target.ID
}

// statsMergeOldStays is what becomes of the old series (D-352, D-346).
func statsMergeOldStays(oldID string) string {
	return fmt.Sprintf("stays as it is; `hactl stats clear %s` is the command for it, and it keeps an energy or cost "+
		"series with data — deleting that is the owner's decision", shellQuote(oldID))
}

// statsMergeRun is one merge, read and planned.
type statsMergeRun struct {
	oldMeta, newMeta haapi.StatisticMetadata
	oldOwn           []statsmerge.Row // in the old series' stored unit, for the backup
	target           []statsmerge.Row
	facts            statsMergeFacts
	dir              string
}

// prepare reads both series and plans the merge; nothing is written.
func (r statsMergeRead) prepare(ctx context.Context, oldID, newID string) (*statsMergeRun, error) {
	meta, err := r.metadata(ctx, oldID, newID)
	if err != nil {
		return nil, err
	}
	for _, id := range []string{oldID, newID} {
		if _, ok := meta[id]; !ok {
			return nil, fmt.Errorf("no such statistic: %s (`hactl stats ls --pattern …` lists them)", id)
		}
	}
	run := &statsMergeRun{oldMeta: meta[oldID], newMeta: meta[newID], dir: configDir()}
	kind, err := statsMergePair(run.oldMeta, run.newMeta)
	if err != nil {
		return nil, err
	}
	now, err := r.now(ctx)
	if err != nil {
		return nil, err
	}
	if run.oldOwn, err = r.allRows(ctx, oldID, run.oldMeta); err != nil {
		return nil, err
	}
	old := run.oldOwn
	if statsStoredUnit(run.oldMeta) != statsStoredUnit(run.newMeta) {
		// HA converts (D-351): the same read, rendered in the target's unit.
		conv := run.oldMeta
		conv.StatisticsUnit = run.newMeta.StatisticsUnit
		if old, err = r.allRows(ctx, oldID, conv); err != nil {
			return nil, err
		}
		old = withOwnLastReset(old, run.oldOwn)
	}
	if run.target, err = r.allRows(ctx, newID, run.newMeta); err != nil {
		return nil, err
	}
	in := statsmerge.Input{Kind: kind, Old: old, New: run.target, Cutoff: statsMergeCutoff(now)}
	if kind == statsmerge.KindSum {
		if in.Open, err = r.openRows(ctx, newID, run.newMeta, run.target, now); err != nil {
			return nil, err
		}
	}
	unit := statsStoredUnit(run.newMeta)
	plan, err := statsmerge.Make(in)
	if err != nil {
		return nil, statsMergeRefusal(err, oldID, newID, unit)
	}
	run.facts = statsMergeFacts{
		old: newStatsMergeSide(run.oldMeta, run.oldOwn), target: newStatsMergeSide(run.newMeta, run.target),
		plan: plan, unit: unit,
		stillRuns: !old[len(old)-1].Start.Before(in.Cutoff.Add(-time.Hour)),
	}
	refs := entityRefs{hits: map[string][]string{}}
	searchEnergyReferences(ctx, entityRefSources{ws: r.s.ws}, []string{oldID}, &refs)
	run.facts.energy = nonNil(refs.hits[oldID])
	slices.Sort(run.facts.energy)
	for i, e := range run.facts.energy {
		run.facts.energy[i] = strings.TrimPrefix(e, "energy: ")
	}
	if refs.scope.energyErr != nil {
		run.facts.energyErr = refs.scope.energyErr.Error()
	}
	return run, nil
}

func (r statsMergeRead) mergeConfirm(ctx context.Context, w, progress io.Writer, m *statsMergeRun) error {
	plan := m.facts.plan
	newID := m.newMeta.StatisticID
	backup, err := writeStatsBackup(m.dir, "merge", &statsBackup{
		Old:    &statsBackupSeries{Metadata: m.oldMeta, Rows: m.oldOwn},
		Target: statsBackupSeries{Metadata: m.newMeta, Rows: m.target},
		Fill:   plan.Fill, Shifts: plan.Shifts,
	})
	if err != nil {
		return fmt.Errorf("saving both series before the merge (nothing was changed): %w", err)
	}
	// An import without rows changes nothing and is checked like one with
	// them: what HA would refuse is refused before a sum has moved (D-352).
	if err := r.s.ws.ImportStatistics(ctx, &m.newMeta, []haapi.StatisticImportRow{}); err != nil {
		return fmt.Errorf("importing into %s is refused by Home Assistant (nothing was changed): %w", newID, err)
	}
	if err := r.applyMerge(ctx, progress, m); err != nil {
		return fmt.Errorf("%w. %s may be part-merged: do not merge again — a sum moved twice is counted twice — but restore "+
			"it first with `%s`", err, newID, statsUndoCommand(backup))
	}

	res := done("merge statistics").
		text("merged %s into %s: %s", m.oldMeta.StatisticID, newID, m.facts.summary())
	m.facts.each(func(k string, v any) {
		res.with(k, v)
		if k != "old" && k != "new" && k != "total" {
			res.text("  %s: %v", k, v)
		}
	})
	closing := []string{
		fmt.Sprintf("read back: all %s as planned", countHours(len(plan.After))),
		"backup: " + backup,
		"undo: " + statsUndoCommand(backup),
		m.oldMeta.StatisticID + ": " + statsMergeOldStays(m.oldMeta.StatisticID),
	}
	for _, line := range closing {
		res.text("%s", line)
	}
	keepPastCapText(closing...)
	return res.with("read_back_hours", len(plan.After)).
		with("backup", backup).
		with("undo", statsUndoCommand(backup)).
		with("old_series", statsMergeOldStays(m.oldMeta.StatisticID)).
		render(w)
}

// applyMerge moves the target's sums, imports the old-only hours and reads the
// whole series back against the plan.
func (r statsMergeRead) applyMerge(ctx context.Context, progress io.Writer, m *statsMergeRun) error {
	plan := m.facts.plan
	id := m.newMeta.StatisticID
	for _, sh := range plan.Shifts {
		if err := r.s.ws.AdjustSumStatistics(ctx, id, sh.Hour, sh.Delta, m.newMeta.StatisticsUnit); err != nil {
			return fmt.Errorf("moving the sums of %s from %s on: %w", id, statsHourText(sh.Hour), err)
		}
	}
	if err := r.importRows(ctx, &m.newMeta, plan.Fill); err != nil {
		return err
	}
	return r.readBack(ctx, progress, &m.newMeta, plan.Fill[len(plan.Fill)-1].Start, plan.After)
}

func (r statsMergeRead) importRows(ctx context.Context, meta *haapi.StatisticMetadata, rows []statsmerge.Row) error {
	for chunk := range slices.Chunk(rows, statsMergeChunk) {
		out := make([]haapi.StatisticImportRow, len(chunk))
		for i := range chunk {
			row := &chunk[i]
			out[i] = haapi.StatisticImportRow{
				Start: row.Start.UTC().Format(time.RFC3339), Mean: row.Mean, Min: row.Min, Max: row.Max,
				State: row.State, Sum: row.Sum,
			}
			if row.LastReset != nil {
				at := row.LastReset.UTC().Format(time.RFC3339Nano)
				out[i].LastReset = &at
			}
		}
		if err := r.s.ws.ImportStatistics(ctx, meta, out); err != nil {
			return fmt.Errorf("importing %s into %s: %w", countHours(len(chunk)), meta.StatisticID, err)
		}
	}
	return nil
}

// readBack waits until HA's recorder has worked off the import — its last hour
// reads back — and compares the series with what it should hold. HA answers an
// import when it is queued, so this is the only proof it ran.
func (r statsMergeRead) readBack(ctx context.Context, progress io.Writer, meta *haapi.StatisticMetadata, last time.Time, want []statsmerge.Hour) error {
	id := meta.StatisticID
	err := statsPoll(ctx, progress, "Home Assistant's recorder is still writing "+id, func() (bool, error) {
		rows, err := r.rows(ctx, id, last, last.Add(time.Hour), "hour", *meta)
		return len(rows) > 0, err
	})
	if err != nil {
		return fmt.Errorf("reading %s back: %w", id, err)
	}
	got, err := r.allRows(ctx, id, *meta)
	if err != nil {
		return err
	}
	if n, first := statsmerge.Diff(got, want); n > 0 {
		return fmt.Errorf("%s reads back different from the plan in %d of %d hours, the first %s", id, n, len(want), statsHourText(first))
	}
	return nil
}

// statsPoll calls ready until it holds, for at most statsMergeWait. Reads that
// fail are tolerated a few times in a row, as in `stats clear`.
func statsPoll(ctx context.Context, progress io.Writer, what string, ready func() (bool, error)) error {
	clk := statsClearClock
	begin := clk.Now()
	lastLine := begin
	interval := statsClearPoll
	fails := 0
	for {
		ok, err := ready()
		switch {
		case err == nil && ok:
			return nil
		case err == nil:
			fails = 0
		default:
			if fails++; fails >= statsClearReadFailures {
				return err
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		now := clk.Now()
		if now.Sub(begin) >= statsMergeWait {
			return fmt.Errorf("not done after %s", formatStatsWait(statsMergeWait))
		}
		if progress != nil && now.Sub(lastLine) >= statsClearProgressEvery {
			lastLine = now
			_, _ = fmt.Fprintf(progress, "stats merge: %s after %s (waiting up to %s)\n", what,
				now.Sub(begin).Round(time.Second), formatStatsWait(statsMergeWait))
		}
		clk.Sleep(ctx, interval)
		interval = min(interval*2, statsClearPollMax)
	}
}

// --- the backup -----------------------------------------------------------------

// statsBackupFormat marks a file `stats merge --undo` reads.
const statsBackupFormat = "hactl-stats-merge/1"

type statsBackupSeries struct {
	Metadata haapi.StatisticMetadata `json:"metadata"`
	Rows     []statsmerge.Row        `json:"rows"` // in the metadata's statistics unit
}

// statsBackup is what a merge or an undo saved before its first write.
type statsBackup struct {
	Format  string    `json:"format"`
	Created time.Time `json:"created"`
	// Old is the series that was merged from; an undo's own backup has none.
	Old *statsBackupSeries `json:"old,omitempty"`
	// Target is the series as it was: what --undo restores.
	Target statsBackupSeries `json:"target"`
	// Fill and Shifts are what the merge then wrote, in the target's unit:
	// how --undo tells the merge's hours from the ones compiled since.
	Fill   []statsmerge.Row   `json:"fill"`
	Shifts []statsmerge.Shift `json:"shifts"`
}

func statsBackupDir(dir string) string { return filepath.Join(dir, "backups", "stats") }

// writeStatsBackup saves b under <instance>/backups/stats (D-352).
func writeStatsBackup(dir, what string, b *statsBackup) (string, error) {
	if dir == "" {
		return "", errors.New("could not resolve hactl instance directory")
	}
	b.Format, b.Created = statsBackupFormat, time.Now().UTC()
	raw, err := json.MarshalIndent(b, "", " ")
	if err != nil {
		return "", fmt.Errorf("encoding the backup: %w", err)
	}
	name := sanitizeSnapshotName(b.Target.Metadata.StatisticID)
	return backupfile.Write(statsBackupDir(dir), 0o600, raw, func(stamp string) string {
		return stamp + "_" + what + "_" + name + ".json"
	})
}

func readStatsBackup(path string) (*statsBackup, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the backup the caller names
	if err != nil {
		return nil, fmt.Errorf("reading the backup: %w", err)
	}
	var b statsBackup
	if err := json.Unmarshal(raw, &b); err != nil || b.Format != statsBackupFormat || b.Target.Metadata.StatisticID == "" {
		return nil, fmt.Errorf("%s is no backup of `stats merge` (those are in backups/stats)", path)
	}
	return &b, nil
}

func statsUndoCommand(backup string) string {
	return "hactl stats merge --undo " + shellQuote(backup)
}
