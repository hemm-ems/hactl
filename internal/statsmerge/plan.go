// Package statsmerge plans joining the long-term statistics of one entity onto
// those of its successor (`stats merge`, #255, D-348…D-351).
//
// It is arithmetic over rows somebody else read: no request leaves this
// package, so what the dry run shows and what the confirmed run writes come
// from one function, and every rule about a sum is testable without a
// recorder.
package statsmerge

import (
	"math"
	"slices"
	"time"
)

// Row is one hour (or, in Series.Open, one 5-minute period) of a statistic, in
// the unit the plan works in. A nil value is a null in the recorder.
type Row struct {
	Start     time.Time  `json:"start"`
	LastReset *time.Time `json:"last_reset,omitempty"`
	Sum       *float64   `json:"sum,omitempty"`
	State     *float64   `json:"state,omitempty"`
	Mean      *float64   `json:"mean,omitempty"`
	Min       *float64   `json:"min,omitempty"`
	Max       *float64   `json:"max,omitempty"`
}

// Kind is what a statistic's rows carry.
type Kind string

// The kinds: a running total, or a mean with its extremes.
const (
	KindSum  Kind = "sum"
	KindMean Kind = "mean"
)

func (k Kind) value(r *Row) *float64 {
	if k == KindSum {
		return r.Sum
	}
	return r.Mean
}

// Input is what a plan is made from: both series in the target's unit.
type Input struct {
	Kind Kind
	Old  []Row // the predecessor's hourly rows, ascending
	New  []Row // the target's hourly rows, ascending
	// Open is the target's 5-minute rows after its last hourly row: hours HA
	// has not compiled yet. A live target's next hour continues from them
	// (F15), so they are shifted like an hour of the target, and never written.
	Open []Row
	// Cutoff is the first hour nothing may be written into (D-350).
	Cutoff time.Time
}

// Shift is one adjust_sum_statistics: every sum of the target from Hour on
// moves by Delta (F5).
type Shift struct {
	Hour  time.Time `json:"hour"`
	Delta float64   `json:"delta"`
}

// Restart is a decrease at a splice that the plan counts from zero (D-349).
type Restart struct {
	Hour   time.Time `json:"hour"`
	Series string    `json:"series"` // "old" or "new"
	From   float64   `json:"from"`
	To     float64   `json:"to"`
}

// Entry is what a series counts in the hour the merged timeline passes to it:
// its first sum, which HA counts from zero (F10), or — when it comes back after
// a gap the other series filled — its rise since its own last hour. Both are
// what HA shows for that series today and are kept; an unusual one is named.
type Entry struct {
	Hour        time.Time `json:"hour"`
	Series      string    `json:"series"`
	First       bool      `json:"first_sum"`
	Counts      float64   `json:"counts"`
	LargestHour float64   `json:"usual_largest_hour"`
	Unusual     bool      `json:"unusual"`
}

// Hour is one hour the target holds after the merge.
type Hour struct {
	Row

	Filled bool
}

// Plan is the whole merge.
type Plan struct {
	Kind      Kind
	Fill      []Row   // rows to import, in the target's unit
	Shifts    []Shift // to apply first, in this order
	After     []Hour  // every hourly row the target holds afterwards
	Handovers []time.Time
	Restarts  []Restart
	Entries   []Entry

	NewOnly     int // hours only the target holds
	OldNoValue  int // old rows without a value of this kind: left out
	LastShift   float64
	EndsWithNew bool // the target holds the timeline's last hour (or an open one)

	// Totals, each series' own consumption as its hours showed it; Total is
	// the merged statistic's last sum.
	OldTotal, NewTotal, Total             float64
	DecreasesOld, DecreasesNew, Decreases int
}

// Code names a refusal.
type Code string

// The refusals of D-349 to D-351.
const (
	NothingToFill Code = "nothing_to_fill"
	Parallel      Code = "parallel"
	SumDecrease   Code = "sum_decrease"
	CurrentHour   Code = "current_hour"
)

// RefusalError is a merge the plan will not make. Hours counts the hours that
// caused it and First is the first of them.
type RefusalError struct {
	Code   Code
	Hours  int
	First  time.Time
	Series string  // SumDecrease: "old" or "new"
	From   float64 // SumDecrease
	To     float64
	Usual  float64
}

func (r *RefusalError) Error() string { return "stats merge refused: " + string(r.Code) }

// label says which series hold an hour.
type label uint8

const (
	none label = iota
	oldOnly
	newOnly
	both
)

type slot struct {
	hour     time.Time
	old, new *Row
	open     bool // new is an uncompiled hour, from 5-minute rows
	blocked  bool // the target holds a row without a value here
}

func (s *slot) label() label {
	switch {
	case s.old != nil && s.new != nil:
		return both
	case s.old != nil:
		return oldOnly
	default:
		return newOnly
	}
}

// timeline is the union of both series' hours, ascending. A target row
// without a value of the plan's kind blocks its hour: a merge fills only
// hours the target does not hold at all (AC1).
func timeline(in *Input) (slots []slot, oldNoValue int) {
	at := map[int64]*slot{}
	get := func(t time.Time) *slot {
		k := t.Unix()
		if at[k] == nil {
			at[k] = &slot{hour: t.UTC()}
		}
		return at[k]
	}
	for i := range in.Old {
		if in.Kind.value(&in.Old[i]) == nil {
			oldNoValue++
			continue
		}
		get(in.Old[i].Start).old = &in.Old[i]
	}
	for i := range in.New {
		s := get(in.New[i].Start)
		if in.Kind.value(&in.New[i]) == nil {
			s.blocked = true
			continue
		}
		s.new = &in.New[i]
	}
	if in.Kind == KindSum {
		for i := range in.Open {
			if in.Open[i].Sum == nil {
				continue
			}
			h := in.Open[i].Start.Truncate(time.Hour)
			s := get(h)
			if s.new != nil && !s.open {
				continue // compiled meanwhile
			}
			s.new, s.open = &in.Open[i], true // the hour's last 5-minute row wins
		}
	}
	slots = make([]slot, 0, len(at))
	for _, s := range at {
		if s.old == nil && s.new == nil {
			continue // a blocked hour nobody fills: no part of the walk
		}
		slots = append(slots, *s)
	}
	slices.SortFunc(slots, func(a, b slot) int { return a.hour.Compare(b.hour) })
	return slots, oldNoValue
}

// handover reports whether the shared hour i is the one hour in which one
// series ends and the other begins. Every other shared hour is the two of them
// running in parallel (D-351).
func handover(slots []slot, i int) bool {
	prev, next := none, none
	if i > 0 {
		prev = slots[i-1].label()
	}
	if i+1 < len(slots) {
		next = slots[i+1].label()
	}
	return (prev == oldOnly && (next == newOnly || next == none)) ||
		((prev == newOnly || prev == none) && next == oldOnly)
}

// Make plans the merge, or answers a *RefusalError.
func Make(in Input) (*Plan, error) {
	slots, oldNoValue := timeline(&in)
	p := &Plan{Kind: in.Kind, OldNoValue: oldNoValue}

	var parallel, late RefusalError
	for i := range slots {
		s := &slots[i]
		switch {
		case s.old != nil && s.blocked, s.label() == both && !handover(slots, i):
			note(&parallel, s.hour)
		case s.label() == both:
			p.Handovers = append(p.Handovers, s.hour)
		case s.label() == newOnly && !s.open:
			p.NewOnly++
		}
		if s.label() == oldOnly && !s.blocked {
			p.Fill = append(p.Fill, *s.old)
			if !s.hour.Before(in.Cutoff) {
				note(&late, s.hour)
			}
		}
	}
	switch {
	case len(p.Fill) == 0:
		return nil, &RefusalError{Code: NothingToFill}
	case parallel.Hours > 0:
		parallel.Code = Parallel
		return nil, &parallel
	case late.Hours > 0:
		late.Code = CurrentHour
		return nil, &late
	}
	if in.Kind == KindSum {
		w := walk{p: p, scale: [2]float64{usualLargestHour(in.Old), usualLargestHour(in.New)}}
		if err := w.run(slots); err != nil {
			return nil, err
		}
		p.DecreasesOld, p.DecreasesNew = decreases(in.Old), decreases(in.New)
	}
	if len(slots) > 0 {
		p.EndsWithNew = slots[len(slots)-1].label() != oldOnly
	}
	p.fillAfter(in.New)
	return p, nil
}

func note(r *RefusalError, h time.Time) {
	if r.Hours == 0 {
		r.First = h
	}
	r.Hours++
}

// side indexes the two series in a walk.
const (
	sideOld = 0
	sideNew = 1
)

var sideName = [2]string{"old", "new"}

// walk carries the merged running total along the timeline (D-348, D-349).
type walk struct {
	p       *Plan
	scale   [2]float64
	prev    [2]*float64 // each series' previous sum
	adj     [2]float64  // merged − own, constant while a series runs on
	total   [2]float64
	merged  *float64
	emitted float64 // the sum of the shifts so far
	fill    int
}

// shiftNoise is the largest difference between two shifts that is rounding,
// not consumption.
const shiftNoise = 1e-9

func (w *walk) run(slots []slot) error {
	last := none
	for i := range slots {
		s := &slots[i]
		l := s.label()
		rows := [2]*Row{s.old, s.new}
		own, err := w.changes(rows, s.hour, l != both && (last == l || last == both))
		if err != nil {
			return err
		}
		if l == both || (last != l && last != both) {
			w.splice(rows, own, s.hour)
		}
		w.emit(rows, s.open)
		last = l
	}
	w.p.LastShift = w.emitted
	w.p.OldTotal, w.p.NewTotal = w.total[sideOld], w.total[sideNew]
	if w.merged != nil {
		w.p.Total = *w.merged
	}
	return nil
}

// changes is what each series that holds the hour consumed in it.
func (w *walk) changes(rows [2]*Row, hour time.Time, runsOn bool) ([2]float64, error) {
	var own [2]float64
	for side, r := range rows {
		if r == nil {
			continue
		}
		change, err := w.change(side, *r.Sum, hour, runsOn)
		if err != nil {
			return own, err
		}
		own[side] = change
		w.total[side] += change
	}
	return own, nil
}

// splice places both series anew: the hour's merged sum is the one before it
// plus what either series consumed.
func (w *walk) splice(rows [2]*Row, own [2]float64, hour time.Time) {
	merged := own[sideOld] + own[sideNew]
	if w.merged != nil {
		merged += *w.merged
	}
	for side, r := range rows {
		if r != nil {
			w.adj[side] = merged - *r.Sum
		}
	}
	if rows[sideNew] != nil {
		w.shift(hour)
	}
}

// emit gives the hour its merged sum, in the row to import when only the old
// series holds it.
func (w *walk) emit(rows [2]*Row, open bool) {
	side := sideNew
	if rows[sideNew] == nil {
		side = sideOld
	}
	m := *rows[side].Sum + w.adj[side]
	if w.merged != nil && m < *w.merged && !open {
		w.p.Decreases++
	}
	w.merged = &m
	if side == sideOld {
		w.p.Fill[w.fill].Sum = &m
		w.fill++
	}
	for i, r := range rows {
		if r != nil {
			w.prev[i] = r.Sum
		}
	}
}

// shift records the adjust the target needs from hour on.
func (w *walk) shift(hour time.Time) {
	delta := w.adj[sideNew] - w.emitted
	if math.Abs(delta) <= shiftNoise {
		w.adj[sideNew] = w.emitted
		return
	}
	w.p.Shifts = append(w.p.Shifts, Shift{Hour: hour, Delta: delta})
	w.emitted += delta
	w.adj[sideNew] = w.emitted
}

// change is what a series' hour consumed, as HA showed it for that series
// alone: the difference to its previous sum, the first sum counted from zero
// (F10). A decrease inside a run is the series' own and is kept. A decrease at
// a splice is a restart when the new sum is no more than one of the series'
// usual largest hours, and otherwise ambiguous: refused (D-349).
func (w *walk) change(side int, sum float64, hour time.Time, runsOn bool) (float64, error) {
	prev := w.prev[side]
	enters := func(first bool, counts float64) {
		unusual := w.scale[side] > 0 && counts > w.scale[side]
		if w.merged != nil && (first || unusual) {
			w.p.Entries = append(w.p.Entries, Entry{Hour: hour, Series: sideName[side], First: first, Counts: counts,
				LargestHour: w.scale[side], Unusual: unusual})
		}
	}
	if prev == nil {
		enters(true, sum)
		return sum, nil
	}
	if runsOn {
		return sum - *prev, nil
	}
	if sum >= *prev {
		enters(false, sum-*prev)
		return sum - *prev, nil
	}
	if sum >= 0 && sum <= w.scale[side] {
		w.p.Restarts = append(w.p.Restarts, Restart{Hour: hour, Series: sideName[side], From: *prev, To: sum})
		return sum, nil
	}
	return 0, &RefusalError{Code: SumDecrease, Hours: 1, First: hour, Series: sideName[side], From: *prev, To: sum,
		Usual: w.scale[side]}
}

// usualLargestHour is the first-hour scale of D-349: the 99th percentile
// (nearest rank) of the increases between two rows exactly an hour apart, so a
// single spike — a meter swap counted as consumption — does not make every
// decrease look like a restart. 0 when the series has no such increase.
func usualLargestHour(rows []Row) float64 {
	var up []float64
	var prev *Row
	for i := range rows {
		r := &rows[i]
		if r.Sum == nil {
			continue
		}
		if prev != nil && r.Start.Sub(prev.Start) == time.Hour && *r.Sum > *prev.Sum {
			up = append(up, *r.Sum-*prev.Sum)
		}
		prev = r
	}
	if len(up) == 0 {
		return 0
	}
	slices.Sort(up)
	return up[int(math.Ceil(0.99*float64(len(up))))-1]
}

func decreases(rows []Row) int {
	n := 0
	var prev *float64
	for i := range rows {
		if rows[i].Sum == nil {
			continue
		}
		if prev != nil && *rows[i].Sum < *prev {
			n++
		}
		prev = rows[i].Sum
	}
	return n
}

// fillAfter builds the target as it reads back after the merge: its own rows,
// their sums moved by the shifts in force at their hour, and the filled ones.
func (p *Plan) fillAfter(target []Row) {
	p.After = make([]Hour, 0, len(target)+len(p.Fill))
	for i := range target {
		r := target[i]
		if r.Sum != nil {
			v := *r.Sum + ShiftAt(p.Shifts, r.Start)
			r.Sum = &v
		}
		p.After = append(p.After, Hour{Row: r})
	}
	for _, r := range p.Fill {
		p.After = append(p.After, Hour{Row: r, Filled: true})
	}
	slices.SortFunc(p.After, func(a, b Hour) int { return a.Start.Compare(b.Start) })
}

// ShiftAt is the sum of the shifts that reach hour t.
func ShiftAt(shifts []Shift, t time.Time) float64 {
	var s float64
	for _, sh := range shifts {
		if !t.Before(sh.Hour) {
			s += sh.Delta
		}
	}
	return s
}

// Equal compares two values as they read back from a recorder: both null, or
// within rounding of each other.
func Equal(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return math.Abs(*a-*b) <= 1e-6+1e-9*math.Abs(*b)
}

// SameRow compares what a read-back returned with what was meant to be there.
func SameRow(got, want *Row) bool {
	return Equal(got.Sum, want.Sum) && Equal(got.State, want.State) && Equal(got.Mean, want.Mean) &&
		Equal(got.Min, want.Min) && Equal(got.Max, want.Max) && sameReset(got.LastReset, want.LastReset)
}

func sameReset(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Sub(*b).Abs() < time.Second
}

// Diff counts the hours of want that got does not hold as planned, and names
// the first. Hours only got holds are not a difference: a live target's hours
// go on.
func Diff(got []Row, want []Hour) (n int, first time.Time) {
	at := make(map[int64]*Row, len(got))
	for i := range got {
		at[got[i].Start.Unix()] = &got[i]
	}
	for i := range want {
		g := at[want[i].Start.Unix()]
		if g != nil && SameRow(g, &want[i].Row) {
			continue
		}
		if n == 0 {
			first = want[i].Start
		}
		n++
	}
	return n, first
}
