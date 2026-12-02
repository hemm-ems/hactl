package statsmerge

import (
	"errors"
	"math"
	"testing"
	"time"
)

var t0 = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

func hr(n int) time.Time { return t0.Add(time.Duration(n) * time.Hour) }

// sums builds hourly rows from hour first on, one per value.
func sums(first int, values ...float64) []Row {
	out := make([]Row, len(values))
	for i, v := range values {
		out[i] = Row{Start: hr(first + i), Sum: new(v), State: new(100 + v)}
	}
	return out
}

func means(first int, values ...float64) []Row {
	out := make([]Row, len(values))
	for i, v := range values {
		out[i] = Row{Start: hr(first + i), Mean: new(v), Min: new(v - 1), Max: new(v + 1)}
	}
	return out
}

func in(kind Kind, old, target []Row) Input {
	return Input{Kind: kind, Old: old, New: target, Cutoff: hr(1000)}
}

// after is the merged sums (or means) by hour.
func after(p *Plan) map[int]float64 {
	out := map[int]float64{}
	for _, h := range p.After {
		v := p.Kind.value(&h.Row)
		if v != nil {
			out[int(h.Start.Sub(t0)/time.Hour)] = *v
		}
	}
	return out
}

func wantAfter(t *testing.T, p *Plan, want map[int]float64) {
	t.Helper()
	got := after(p)
	if len(got) != len(want) {
		t.Errorf("after the merge: %v, want %v", got, want)
		return
	}
	for h, v := range want {
		if math.Abs(got[h]-v) > 1e-9 {
			t.Errorf("hour %d = %v, want %v (all: %v)", h, got[h], v, got)
		}
	}
}

func refusal(t *testing.T, err error, code Code) *RefusalError {
	t.Helper()
	var r *RefusalError
	if !errors.As(err, &r) || r.Code != code {
		t.Fatalf("err = %v, want refusal %s", err, code)
	}
	return r
}

// The handover of D-348: the successor moves up by the old total, the
// shared hour counts both series' own change, nothing else changes.
func TestSumHandoverCountsBothSeriesInTheSharedHour(t *testing.T) {
	p, err := Make(in(KindSum, sums(0, 10, 11, 12), sums(2, 0.5, 1.5, 2.5)))
	if err != nil {
		t.Fatal(err)
	}
	wantAfter(t, p, map[int]float64{0: 10, 1: 11, 2: 12.5, 3: 13.5, 4: 14.5})
	if len(p.Shifts) != 1 || !p.Shifts[0].Hour.Equal(hr(2)) || p.Shifts[0].Delta != 12 {
		t.Errorf("shifts = %+v, want +12 from hour 2", p.Shifts)
	}
	if len(p.Fill) != 2 || len(p.Handovers) != 1 || p.NewOnly != 2 || !p.EndsWithNew {
		t.Errorf("fill %d, handovers %d, new only %d, ends with new %v", len(p.Fill), len(p.Handovers), p.NewOnly, p.EndsWithNew)
	}
	if p.OldTotal != 12 || p.NewTotal != 2.5 || p.Total != 14.5 || p.Decreases != 0 {
		t.Errorf("totals %v + %v = %v, %d decreases", p.OldTotal, p.NewTotal, p.Total, p.Decreases)
	}
	if len(p.Entries) != 1 || p.Entries[0].Counts != 0.5 || p.Entries[0].Unusual {
		t.Errorf("entries = %+v, want the new series' first sum 0.5, usual", p.Entries)
	}
}

// No shared hour at all, also across a hole: the same shift at the first hour
// of the successor.
func TestSumHandoverAcrossAHole(t *testing.T) {
	p, err := Make(in(KindSum, sums(0, 10, 11), sums(50, 0, 1)))
	if err != nil {
		t.Fatal(err)
	}
	wantAfter(t, p, map[int]float64{0: 10, 1: 11, 50: 11, 51: 12})
}

// Case B: the original stops, a second id covers the hole, the original comes
// back and starts again from zero. One shift, one restart, both totals kept.
func TestSumPendulumCountsACleanRestartFromZero(t *testing.T) {
	orig := append(sums(0, 5, 6, 7, 8), sums(8, 0, 0.5, 1.5)...)
	p, err := Make(in(KindSum, sums(4, 1, 2, 3, 4, 4.5), orig))
	if err != nil {
		t.Fatal(err)
	}
	wantAfter(t, p, map[int]float64{0: 5, 1: 6, 2: 7, 3: 8, 4: 9, 5: 10, 6: 11, 7: 12, 8: 12.5, 9: 13, 10: 14})
	if len(p.Restarts) != 1 || p.Restarts[0].From != 8 || p.Restarts[0].To != 0 || p.Restarts[0].Series != "new" {
		t.Errorf("restarts = %+v", p.Restarts)
	}
	if p.DecreasesNew != 1 || p.Decreases != 0 || p.Total != 14 || p.OldTotal != 4.5 || p.NewTotal != 9.5 {
		t.Errorf("decreases new %d merged %d, totals %v + %v = %v", p.DecreasesNew, p.Decreases, p.OldTotal, p.NewTotal, p.Total)
	}
	// and the other way round: the original onto the second id.
	p, err = Make(in(KindSum, orig, sums(4, 1, 2, 3, 4, 4.5)))
	if err != nil {
		t.Fatal(err)
	}
	if p.Total != 14 || p.EndsWithNew {
		t.Errorf("the other way: total %v, ends with new %v", p.Total, p.EndsWithNew)
	}
}

// D-349: a decrease at the splice that is no clean restart is refused, and a
// spike in the series does not widen what counts as clean.
func TestSumDecreaseAtTheSpliceIsRefused(t *testing.T) {
	target := append(sums(0, 5, 6, 7, 8), sums(8, 6, 7)...)
	r := refusal(t, func() error { _, err := Make(in(KindSum, sums(4, 1, 2, 3, 4), target)); return err }(), SumDecrease)
	if !r.First.Equal(hr(8)) || r.From != 8 || r.To != 6 || r.Usual != 1 || r.Series != "new" {
		t.Errorf("refusal = %+v", r)
	}
	// 300 ordinary hours and one spike of 1000: the scale stays 1.
	long := make([]float64, 0, 301)
	v := 0.0
	for i := range 301 {
		v++
		if i == 150 {
			v += 1000
		}
		long = append(long, v)
	}
	target = append(sums(0, long...), sums(400, 500, 501)...)
	_ = refusal(t, func() error { _, err := Make(in(KindSum, sums(350, 1, 2), target)); return err }(), SumDecrease)
	// the old series' own decrease in the shared hour is at the splice too.
	_ = refusal(t, func() error { _, err := Make(in(KindSum, sums(0, 50, 51, 40), sums(2, 0, 1))); return err }(), SumDecrease)
}

// Decreases inside either series are the series' own and are never repaired.
func TestSumKeepsDecreasesInsideASeries(t *testing.T) {
	p, err := Make(in(KindSum, sums(0, 10, 4, 5), sums(3, 1, 3, 2)))
	if err != nil {
		t.Fatal(err)
	}
	wantAfter(t, p, map[int]float64{0: 10, 1: 4, 2: 5, 3: 6, 4: 8, 5: 7})
	if p.DecreasesOld != 1 || p.DecreasesNew != 1 || p.Decreases != 2 {
		t.Errorf("decreases %d + %d = %d, want 1 + 1 = 2", p.DecreasesOld, p.DecreasesNew, p.Decreases)
	}
}

// D-351: a second shared hour in a row is two meters, not a successor.
func TestParallelSeriesAreRefused(t *testing.T) {
	for name, c := range map[string][2][]Row{
		"two shared hours":                  {sums(0, 1, 2, 3, 4), sums(2, 0, 1, 2)},
		"a shared hour inside the target":   {append(sums(0, 1), sums(4, 9)...), sums(2, 0, 1, 2, 3, 4)},
		"a shared hour inside the old":      {sums(0, 1, 2, 3, 4, 5), sums(2, 1)},
		"the target holds an empty row":     {sums(0, 1, 2), append([]Row{{Start: hr(1)}}, sums(2, 1)...)},
		"parallel after a correct handover": {append(sums(0, 1, 2), sums(4, 9, 10)...), sums(1, 0, 1, 2, 3, 4, 5)},
	} {
		_, err := Make(in(KindSum, c[0], c[1]))
		if r := refusal(t, err, Parallel); r.Hours == 0 || r.First.IsZero() {
			t.Errorf("%s: %+v names no hour", name, r)
		}
	}
	_, err := Make(in(KindMean, means(0, 1, 2, 3, 4), means(2, 5, 6, 7)))
	_ = refusal(t, err, Parallel)
}

func TestNothingToFillIsRefused(t *testing.T) {
	plan, err := Make(in(KindSum, sums(2, 1, 2), sums(0, 1, 2, 3, 4, 5)))
	if r := refusal(t, err, NothingToFill); plan != nil || r.Hours != 0 {
		t.Errorf("a refusal came with a plan %+v or hours: %+v", plan, r)
	}
	_, err = Make(in(KindMean, nil, means(0, 1)))
	_ = refusal(t, err, NothingToFill)
	// rows of the other kind are nothing a merge can place
	_, err = Make(in(KindSum, means(0, 1, 2), sums(4, 1)))
	_ = refusal(t, err, NothingToFill)
}

// D-350: no hour from the cutoff on is ever written; the last one before is.
func TestNothingIsWrittenFromTheCutoffOn(t *testing.T) {
	i := in(KindSum, sums(3, 1, 2, 3), sums(0, 1, 2, 3))
	i.Cutoff = hr(5)
	r := refusal(t, func() error { _, err := Make(i); return err }(), CurrentHour)
	if r.Hours != 1 || !r.First.Equal(hr(5)) {
		t.Errorf("refusal = %+v, want hour 5 alone", r)
	}
	i.Cutoff = hr(6)
	if _, err := Make(i); err != nil {
		t.Errorf("every hour lies before the cutoff: %v", err)
	}
}

// A live target whose hour HA has not compiled yet: its 5-minute rows are
// shifted, so the next hour continues from the merged total (F15), and the
// open hour is no row of the result.
func TestAnOpenHourIsShiftedAndNeverWritten(t *testing.T) {
	open := []Row{{Start: hr(3), Sum: new(0.0)}, {Start: hr(3).Add(5 * time.Minute), Sum: new(0.25)}}
	i := in(KindSum, sums(0, 10, 11, 12), nil)
	i.Open, i.Cutoff = open, hr(3)
	p, err := Make(i)
	if err != nil {
		t.Fatal(err)
	}
	wantAfter(t, p, map[int]float64{0: 10, 1: 11, 2: 12})
	if len(p.Shifts) != 1 || !p.Shifts[0].Hour.Equal(hr(3)) || p.Shifts[0].Delta != 12 || !p.EndsWithNew {
		t.Errorf("shifts = %+v, ends with new %v", p.Shifts, p.EndsWithNew)
	}
	// Old and target share the open hour's predecessor: no second shift.
	i = in(KindSum, sums(0, 10, 11), sums(2, 1))
	i.Open, i.Cutoff = open, hr(3)
	i.Open[0].Sum, i.Open[1].Sum = new(1.0), new(1.25)
	if p, err = Make(i); err != nil || len(p.Shifts) != 1 {
		t.Errorf("shifts = %+v, err %v, want one", p.Shifts, err)
	}
}

// Mean statistics: only hours the target lacks, whole rows, nothing averaged.
func TestMeanCopiesOldOnlyHours(t *testing.T) {
	p, err := Make(in(KindMean, means(0, 20, 21, 22), means(2, 30, 31)))
	if err != nil {
		t.Fatal(err)
	}
	wantAfter(t, p, map[int]float64{0: 20, 1: 21, 2: 30, 3: 31})
	if len(p.Shifts) != 0 || *p.Fill[0].Min != 19 || *p.Fill[0].Max != 21 {
		t.Errorf("shifts %+v, first fill row %+v", p.Shifts, p.Fill[0])
	}
}

// A successor that starts on a meter reading, or comes back having counted on
// through the hole, keeps what HA shows today and is named.
func TestUnusualEntriesAreNamed(t *testing.T) {
	p, err := Make(in(KindSum, sums(0, 1, 2), sums(2, 4000, 4001, 4002)))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Entries) != 1 || !p.Entries[0].Unusual || !p.Entries[0].First || p.Entries[0].Counts != 4000 {
		t.Errorf("entries = %+v", p.Entries)
	}
	p, err = Make(in(KindSum, sums(3, 1, 2, 3), append(sums(0, 1, 2, 3), sums(6, 90, 91)...)))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Entries) != 2 || p.Entries[1].First || p.Entries[1].Counts != 87 || p.Entries[1].Series != "new" {
		t.Errorf("entries = %+v", p.Entries)
	}
}

func TestDiffCountsWhatDoesNotReadBack(t *testing.T) {
	want := []Hour{{Row: sums(0, 1)[0]}, {Row: sums(1, 2)[0]}, {Row: sums(2, 3)[0]}}
	got := append(sums(0, 1), sums(2, 3.5, 9)...)
	if n, first := Diff(got, want); n != 2 || !first.Equal(hr(1)) {
		t.Errorf("Diff = %d from %v, want 2 from hour 1", n, first)
	}
	if n, _ := Diff(sums(0, 1, 2, 3, 4), want); n != 0 {
		t.Errorf("an hour after the plan counted as a difference")
	}
}
