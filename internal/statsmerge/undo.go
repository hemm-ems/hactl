package statsmerge

import (
	"slices"
	"time"
)

// Undo is what restoring a statistic from a backup does (D-353).
type Undo struct {
	Restore []Hour // every hourly row the target holds afterwards; Filled marks a kept later hour
	Kept    []Row  // compiled since the backup, re-based onto the restored sums
	Removed int    // hours the merge filled, gone again
	Changed int    // other hours whose values the restore puts back over something else
	Lost    []Row  // hours in between that neither the backup nor the merge knows: not restored
	// Offset is what the kept hours' sums (and the running total of a live
	// sensor) come down by.
	Offset float64
	// Nothing is true when the target already is what the backup says.
	Nothing bool
}

// PlanUndo plans restoring target, the rows a backup saved, over current, the
// rows the statistic holds now. fill and shifts are what the merge of that
// backup wrote.
//
// Hours HA compiled after the merge are kept: they are measurements no backup
// has. Their sums continue from the restored ones — down by as much as the
// merge moved the target, read off the last hour both have rather than off the
// plan, so a sum corrected in between is accounted for.
func PlanUndo(kind Kind, target, fill []Row, shifts []Shift, current []Row) *Undo {
	u := &Undo{}
	was := map[int64]*Row{}
	for i := range target {
		was[target[i].Start.Unix()] = &target[i]
	}
	filled := map[int64]*Row{}
	var end time.Time // the last hour the merge knew
	for i := range fill {
		filled[fill[i].Start.Unix()] = &fill[i]
	}
	if n := len(target); n > 0 {
		end = target[n-1].Start
	}
	endsWithFill := len(fill) > 0 && fill[len(fill)-1].Start.After(end)
	if endsWithFill {
		end = fill[len(fill)-1].Start
	}
	now := make(map[int64]*Row, len(current))
	shared := 0
	var later []Row
	for i := range current {
		r := &current[i]
		k := r.Start.Unix()
		now[k] = r
		switch {
		case was[k] != nil:
			shared++
			if !SameRow(r, shifted(was[k], shifts)) {
				u.Changed++
			}
		case filled[k] != nil:
			u.Removed++
		case r.Start.After(end):
			later = append(later, *r)
		default:
			u.Lost = append(u.Lost, *r)
		}
	}
	u.Changed += len(target) - shared // hours the statistic lacks now and gets back
	u.Nothing = u.Removed == 0 && len(u.Lost) == 0 && shared == len(target)
	for i := range target {
		if g := now[target[i].Start.Unix()]; g == nil || !SameRow(g, &target[i]) {
			u.Nothing = false
		}
		u.Restore = append(u.Restore, Hour{Row: target[i]})
	}
	if kind == KindSum {
		u.Offset = undoOffset(target, shifts, now, later, shared, endsWithFill)
	}
	for _, r := range later {
		if r.Sum != nil {
			v := *r.Sum - u.Offset
			r.Sum = &v
		}
		u.Kept = append(u.Kept, r)
		u.Restore = append(u.Restore, Hour{Row: r, Filled: true})
	}
	slices.SortFunc(u.Restore, func(a, b Hour) int { return a.Start.Compare(b.Start) })
	return u
}

func shifted(r *Row, shifts []Shift) *Row {
	out := *r
	if r.Sum != nil {
		v := *r.Sum + ShiftAt(shifts, r.Start)
		out.Sum = &v
	}
	return &out
}

func undoOffset(target []Row, shifts []Shift, now map[int64]*Row, later []Row, shared int, endsWithFill bool) float64 {
	var last *Row
	for i := range target {
		if target[i].Sum != nil {
			last = &target[i]
		}
	}
	if last == nil { // the target had no hour yet: only the open one was moved
		var total float64
		for _, s := range shifts {
			total += s.Delta
		}
		return total
	}
	ref := now[last.Start.Unix()]
	switch {
	case shared == 0:
		// The statistic was cleared since, and HA counts from zero: what it
		// holds now goes on from the last restored sum.
		return -*last.Sum
	case ref == nil || ref.Sum == nil:
		return 0
	case endsWithFill && len(later) > 0 && later[0].Sum != nil && *later[0].Sum < *ref.Sum:
		// The sensor had ended before the merge and came back from zero: the
		// shift never reached what it records now.
		return 0
	}
	return *ref.Sum - *last.Sum
}
