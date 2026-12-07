package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"time"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/statsmerge"
)

// ---------------------------------------------------------------------------
// stats merge --undo — restore the new id's statistics from the backup a merge
// wrote (D-353). HA has no request that deletes single hours and leaves the
// rest, so the statistic is cleared and imported again, whole.
// ---------------------------------------------------------------------------

const (
	// statsLiveWithin is how old the newest 5-minute row of a sensor HA still
	// records may be: two compiles and a late third.
	statsLiveWithin = 15 * time.Minute
	// statsFiveMinutesLost is what no undo brings back (F12).
	statsFiveMinutesLost = "all of this statistic's 5-minute rows are lost: Home Assistant deletes them with the " +
		"statistic and cannot import them. The hourly rows are complete"
)

// statsMergeUndoRun is one undo, read and planned.
type statsMergeUndoRun struct {
	backup  *statsBackup
	meta    haapi.StatisticMetadata // the backup's: what the import carries
	current []statsmerge.Row
	undo    *statsmerge.Undo
	kind    statsmerge.Kind
	newest  *statsmerge.Row // the newest 5-minute row of a sensor HA still records
	readAt  time.Time
}

func runStatsMergeUndo(ctx context.Context, w, progress io.Writer, path string) error {
	if path == "" {
		return errors.New("--undo takes the backup a merge wrote (backups/stats/*.json)")
	}
	b, err := readStatsBackup(path)
	if err != nil {
		return err
	}
	id := b.Target.Metadata.StatisticID
	s, err := openStats(ctx, false)
	if err != nil {
		return err
	}
	defer s.close()
	r := statsMergeRead{s: s}

	note, err := checkWritePlan(ctx, w, !flagStatsMergeConfirm, statsUndoPlan(id))
	if err != nil {
		return err
	}
	if extErr := statsMergeExternal(id); extErr != nil {
		return extErr
	}
	m, err := r.prepareUndo(ctx, b)
	if err != nil {
		return err
	}
	if m.undo.Nothing {
		return done("undo a statistics merge").asPreview(!flagStatsMergeConfirm).
			text("nothing to undo: %s is as the backup has it", id).
			with("statistic_id", id).with("changed", false).render(w)
	}
	if !flagStatsMergeConfirm {
		p := dryRun("undo a statistics merge")
		m.each(func(k string, v any) { p.with(k, v) })
		keepPastCapText("restores " + newStatsMergeSide(m.meta, m.backup.Target.Rows).String())
		return p.with("backup", "the statistic as it is now is saved first, to "+statsBackupDir(configDir())+string(os.PathSeparator)).
			withPolicy(note).
			withHint("use --confirm to restore the backup").
			render(w)
	}
	return r.undoConfirm(ctx, w, progress, m)
}

// each calls fn for every fact of the undo in reading order.
func (m *statsMergeUndoRun) each(fn func(key string, value any)) {
	fn("restores", newStatsMergeSide(m.meta, m.backup.Target.Rows))
	fn("removes", statsUndoCount(m.undo.Removed, "the merge filled"))
	if len(m.undo.Kept) > 0 {
		fn("keeps", statsUndoKept{statsMergeSpan: statsSpanOf(m.undo.Kept), Offset: m.undo.Offset, unit: statsStoredUnit(m.meta)})
	}
	if m.undo.Changed > 0 {
		fn("overwrites", statsUndoCount(m.undo.Changed, "changed since the merge"))
	}
	if len(m.undo.Lost) > 0 {
		fn("loses", statsUndoLost{statsSpanOf(m.undo.Lost)})
	}
	fn("five_minute_rows", statsFiveMinutesLost)
	if m.newest != nil {
		fn("live", "Home Assistant still records it and starts its sum at zero after a clear: the run waits for the next "+
			"5-minute row (up to 6 minutes) and puts the running total back")
	}
}

type statsMergeCount struct {
	Hours int `json:"hours"`
	what  string
}

func statsUndoCount(n int, what string) statsMergeCount { return statsMergeCount{Hours: n, what: what} }

func (c statsMergeCount) String() string { return countHours(c.Hours) + " " + c.what }

type statsUndoKept struct {
	statsMergeSpan

	Offset float64 `json:"sum_offset"`
	unit   string
}

func (k statsUndoKept) String() string {
	out := k.statsMergeSpan.String() + ", compiled since"
	if math.Abs(k.Offset) > 1e-9 {
		out += ", their sums moved by " + statsValue(-k.Offset, k.unit)
	}
	return out
}

type statsUndoLost struct{ statsMergeSpan }

func (l statsUndoLost) String() string {
	return l.statsMergeSpan.String() + " that neither the backup nor the merge knows"
}

func (r statsMergeRead) prepareUndo(ctx context.Context, b *statsBackup) (*statsMergeUndoRun, error) {
	id := b.Target.Metadata.StatisticID
	m := &statsMergeUndoRun{backup: b, meta: b.Target.Metadata, kind: statsmerge.KindMean}
	if m.meta.HasSum {
		m.kind = statsmerge.KindSum
	}
	now, err := r.now(ctx)
	if err != nil {
		return nil, err
	}
	m.readAt = now
	// A statistic that is gone altogether — an undo that stopped between its
	// clear and its import — is restored like any other.
	live, err := r.metadata(ctx, id)
	if err != nil {
		return nil, err
	}
	if cur, ok := live[id]; ok {
		if _, pairErr := statsMergePair(m.meta, cur); pairErr != nil {
			return nil, fmt.Errorf("the statistic is not the one the backup has: %w", pairErr)
		}
	}
	if m.current, err = r.allRows(ctx, id, m.meta); err != nil {
		return nil, err
	}
	m.undo = statsmerge.PlanUndo(m.kind, b.Target.Rows, b.Fill, b.Shifts, m.current)
	if n := len(m.undo.Restore); n > 0 && !m.undo.Nothing {
		if last := m.undo.Restore[n-1].Start; !last.Before(statsMergeCutoff(now)) {
			return nil, statsMergeTooLate(last)
		}
	}
	if m.kind == statsmerge.KindSum {
		if m.newest, err = r.newestOpenRow(ctx, &m.meta, now.Add(-statsLiveWithin)); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// newestOpenRow is the newest 5-minute row with a sum since from; nil when HA
// recorded none.
func (r statsMergeRead) newestOpenRow(ctx context.Context, meta *haapi.StatisticMetadata, from time.Time) (*statsmerge.Row, error) {
	rows, err := r.rows(ctx, meta.StatisticID, from, time.Time{}, "5minute", *meta)
	if err != nil {
		return nil, err
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Sum != nil {
			return &rows[i], nil
		}
	}
	return nil, nil //nolint:nilnil // no row is an answer: HA does not record the sensor
}

func (r statsMergeRead) undoConfirm(ctx context.Context, w, progress io.Writer, m *statsMergeUndoRun) error {
	id := m.meta.StatisticID
	// Writing the statistic down again takes what it holds now as given, so a
	// compile between the reading and the clear would be lost with it.
	now, err := r.now(ctx)
	if err != nil {
		return err
	}
	if !now.Truncate(time.Hour).Equal(m.readAt.Truncate(time.Hour)) {
		return fmt.Errorf("refused: a new hour began while the statistics were read. Nothing was changed. Run it again "+
			"from %s", statsHourText(now.Truncate(time.Hour).Add(statsMergeMargin)))
	}
	backup, err := writeStatsBackup(configDir(), "undo", &statsBackup{
		Target: statsBackupSeries{Metadata: m.meta, Rows: m.current},
	})
	if err != nil {
		return fmt.Errorf("saving the statistic before the undo (nothing was changed): %w", err)
	}
	if err := r.s.ws.ImportStatistics(ctx, &m.meta, []haapi.StatisticImportRow{}); err != nil {
		return fmt.Errorf("importing into %s is refused by Home Assistant (nothing was changed): %w", id, err)
	}
	if err := r.applyUndo(ctx, progress, m); err != nil {
		return fmt.Errorf("%w. %s may be incomplete; what it held before this run is in %s — run `%s` to see what is "+
			"missing", err, id, backup, statsUndoCommand(backup))
	}
	res := done("undo a statistics merge").
		text("restored %s", newStatsMergeSide(m.meta, m.backup.Target.Rows))
	m.each(func(k string, v any) {
		res.with(k, v)
		if k != "restores" && k != "live" {
			res.text("  %s: %v", k, v)
		}
	})
	if m.newest != nil {
		total, rerr := r.reconnect(ctx, progress, m)
		if rerr != nil {
			res.warn("%s", rerr)
		} else {
			res.with("running_total", total).text("  running total: %s", statsValue(total, statsStoredUnit(m.meta)))
		}
	}
	closing := []string{
		fmt.Sprintf("read back: all %s as planned", countHours(len(m.undo.Restore))),
		"backup: " + backup,
		"undo: " + statsUndoCommand(backup),
	}
	for _, line := range closing {
		res.text("%s", line)
	}
	keepPastCapText(closing...)
	return res.with("read_back_hours", len(m.undo.Restore)).
		with("backup", backup).
		with("undo", statsUndoCommand(backup)).
		with("changed", true).
		render(w)
}

// applyUndo clears the statistic, imports what it should hold and reads it
// back.
func (r statsMergeRead) applyUndo(ctx context.Context, progress io.Writer, m *statsMergeUndoRun) error {
	id := m.meta.StatisticID
	if err := r.s.ws.ClearStatistics(ctx, []string{id}); err != nil && !haapi.IsClearStatisticsTimeout(err) {
		return fmt.Errorf("clearing %s: %w", id, err)
	}
	if n := len(m.current); n > 0 {
		// The metadata is no proof of a clear here: HA goes on listing a
		// sensor it records, rows or not. The rows are.
		last := m.current[n-1].Start
		err := statsPoll(ctx, progress, "Home Assistant's recorder is still clearing "+id, func() (bool, error) {
			rows, err := r.rows(ctx, id, last, last.Add(time.Hour), "hour", m.meta)
			return len(rows) == 0, err
		})
		if err != nil {
			return fmt.Errorf("waiting for the clear of %s: %w", id, err)
		}
	}
	n := len(m.undo.Restore)
	if n == 0 {
		return nil
	}
	rows := make([]statsmerge.Row, n)
	for i := range m.undo.Restore {
		rows[i] = m.undo.Restore[i].Row
	}
	if err := r.importRows(ctx, &m.meta, rows); err != nil {
		return err
	}
	return r.readBack(ctx, progress, &m.meta, rows[n-1].Start, m.undo.Restore)
}

// reconnect puts the running total of a sensor HA still records back: after a
// clear HA continues a sum from zero, so the next hour would drop by all of
// it. The total is what the newest 5-minute row stood at before the clear, and
// what the sensor counted until the first one after it.
func (r statsMergeRead) reconnect(ctx context.Context, progress io.Writer, m *statsMergeUndoRun) (float64, error) {
	id, unit := m.meta.StatisticID, statsStoredUnit(m.meta)
	total := *m.newest.Sum - m.undo.Offset
	byHand := func(err error) error {
		return fmt.Errorf("the running total of %s was not put back (%w): its next hour starts at zero. Add %s to its sum "+
			"from the first hour after the restored ones on (Home Assistant: Developer Tools → Statistics)", id, err,
			statsValue(total, unit))
	}
	var first *statsmerge.Row
	since := m.newest.Start.Add(time.Minute)
	err := statsPoll(ctx, progress, "waiting for the next 5-minute row of "+id, func() (bool, error) {
		rows, readErr := r.rows(ctx, id, since, time.Time{}, "5minute", m.meta)
		for i := range rows {
			if rows[i].Sum != nil {
				first = &rows[i]
				return true, nil
			}
		}
		return false, readErr
	})
	if err != nil {
		return 0, byHand(err)
	}
	if first.State != nil && m.newest.State != nil && *first.State >= *m.newest.State {
		total += *first.State - *m.newest.State
	}
	delta := total - *first.Sum
	if math.Abs(delta) < 1e-9 {
		return total, nil
	}
	if err = r.s.ws.AdjustSumStatistics(ctx, id, first.Start.Truncate(time.Hour), delta, m.meta.StatisticsUnit); err != nil {
		return 0, byHand(err)
	}
	err = statsPoll(ctx, progress, "waiting for the running total of "+id, func() (bool, error) {
		rows, readErr := r.rows(ctx, id, first.Start, first.Start.Add(5*time.Minute), "5minute", m.meta)
		return len(rows) > 0 && statsmerge.Equal(rows[0].Sum, &total), readErr
	})
	if err != nil {
		return 0, fmt.Errorf("the running total of %s was sent but does not read back (%w): look at its next hour", id, err)
	}
	return total, nil
}
