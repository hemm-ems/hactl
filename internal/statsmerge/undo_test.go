package statsmerge

import (
	"math"
	"testing"
)

func rows(p *Plan) []Row {
	out := make([]Row, 0, len(p.After))
	for _, h := range p.After {
		out = append(out, h.Row)
	}
	return out
}

func wantRestore(t *testing.T, u *Undo, want map[int]float64) {
	t.Helper()
	if len(u.Restore) != len(want) {
		t.Fatalf("restores %d hours, want %d", len(u.Restore), len(want))
	}
	for _, h := range u.Restore {
		n := int(h.Start.Sub(t0).Hours())
		if math.Abs(*h.Sum-want[n]) > 1e-9 {
			t.Errorf("hour %d = %v, want %v", n, *h.Sum, want[n])
		}
	}
}

// The round trip, and D-353's two promises about it: the filled hours go, the
// hours compiled since the merge stay and go on from the restored sums.
func TestUndoRestoresTheTargetAndKeepsLaterHours(t *testing.T) {
	target := sums(2, 0.5, 1.5)
	p, err := Make(in(KindSum, sums(0, 10, 11, 12), target))
	if err != nil {
		t.Fatal(err)
	}
	current := append(rows(p), sums(4, 14.5, 15.5)...)
	u := PlanUndo(KindSum, target, p.Fill, p.Shifts, current)
	wantRestore(t, u, map[int]float64{2: 0.5, 3: 1.5, 4: 2.5, 5: 3.5})
	if u.Removed != 2 || len(u.Kept) != 2 || u.Changed != 0 || len(u.Lost) != 0 || u.Offset != 12 || u.Nothing {
		t.Errorf("undo = %+v", u)
	}
	// What the undo of the undo restores: the merged series, later hours with it.
	back := PlanUndo(KindSum, rows(p), nil, nil, append(append([]Row{}, target...), sums(4, 2.5, 3.5)...))
	wantRestore(t, back, map[int]float64{0: 10, 1: 11, 2: 12.5, 3: 13.5, 4: 14.5, 5: 15.5})
}

func TestUndoNamesWhatItOverwritesAndLoses(t *testing.T) {
	target := append(sums(4, 5), sums(9, 6)...)
	fill := sums(0, 1, 2)
	current := append(append([]Row{}, fill...), sums(4, 5.5)...) // edited since
	current = append(current, sums(6, 5.7)...)                   // nobody's hour
	current = append(current, sums(9, 6)...)
	u := PlanUndo(KindSum, target, fill, nil, current)
	if u.Changed != 1 || len(u.Lost) != 1 || u.Removed != 2 {
		t.Errorf("undo = %+v", u)
	}
}

func TestUndoOfAnUnchangedStatisticIsNothing(t *testing.T) {
	target := sums(4, 5, 6)
	if u := PlanUndo(KindSum, target, sums(0, 1, 2), []Shift{{Hour: hr(4), Delta: 2}}, append(append([]Row{}, target...), sums(6, 7)...)); !u.Nothing {
		t.Errorf("undo = %+v, want nothing to do", u)
	}
}

// After a clear that was never followed by its import, HA counts from zero.
func TestUndoAfterAnInterruptedOneContinuesFromTheLastRestoredSum(t *testing.T) {
	u := PlanUndo(KindSum, sums(0, 10, 11), nil, nil, sums(2, 0.5, 1))
	wantRestore(t, u, map[int]float64{0: 10, 1: 11, 2: 11.5, 3: 12})
	if u.Offset != -11 || u.Changed != 2 {
		t.Errorf("undo = %+v", u)
	}
	if u = PlanUndo(KindSum, sums(0, 10, 11), nil, nil, nil); len(u.Restore) != 2 || u.Nothing {
		t.Errorf("a statistic that is gone: %+v", u)
	}
}

// A sensor that had ended before the old series did and came back later: the
// merge's shift only reached it if HA still had its last 5-minute row.
func TestUndoOfASensorThatCameBack(t *testing.T) {
	target, fill := sums(0, 5, 6), sums(2, 7, 8)
	shifts := []Shift{{Hour: hr(0), Delta: 100}}
	current := append(append(sums(0, 105, 106), fill...), sums(9, 0.5)...)
	if u := PlanUndo(KindSum, target, fill, shifts, current); u.Offset != 0 {
		t.Errorf("came back from zero: offset %v", u.Offset)
	}
	current = append(append(sums(0, 105, 106), fill...), sums(9, 107)...)
	if u := PlanUndo(KindSum, target, fill, shifts, current); u.Offset != 100 {
		t.Errorf("went on: offset %v", u.Offset)
	}
	// Only the open hour was moved: there is no hour to read the shift off.
	u := PlanUndo(KindSum, nil, fill, []Shift{{Hour: hr(4), Delta: 8}}, append(append([]Row{}, fill...), sums(4, 8.5)...))
	wantRestore(t, u, map[int]float64{4: 0.5})
}

func TestUndoOfAMeanKeepsLaterHours(t *testing.T) {
	target := means(2, 30)
	u := PlanUndo(KindMean, target, means(0, 20, 21), nil, means(0, 20, 21, 30, 31))
	if len(u.Restore) != 2 || *u.Restore[1].Mean != 31 || u.Offset != 0 {
		t.Errorf("undo = %+v", u)
	}
}
