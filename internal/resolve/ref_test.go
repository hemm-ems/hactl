package resolve

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The shared shape (D-298): exact forms, refusal on two, near matches on none.

func TestMatchMatchesEveryFormExactly(t *testing.T) {
	cands := []Ref{
		{Key: "k1", EntityIDs: []string{"script.one"}, Names: []string{"one", "First One"}},
		{Key: "k2", EntityIDs: []string{"script.two"}, Names: []string{"two"}},
	}
	for _, ref := range []string{"k1", "script.one", "one", "First One"} {
		if m := match(cands, ref); len(m) != 1 || m[0].Key != "k1" {
			t.Errorf("%q → %v, want k1", ref, m)
		}
	}
	for _, ref := range []string{"", "  ", "first one", "K1", "script.k1"} {
		if m := match(cands, ref); len(m) != 0 {
			t.Errorf("%q → %v, want nothing (exact, case-sensitive, blank names nothing)", ref, m)
		}
	}
}

func TestMatchBlankFieldsMatchNoBlankRef(t *testing.T) {
	// A restored ghost: empty config id, empty name.
	cands := []Ref{{Key: "", EntityIDs: []string{"automation.ghost"}, Names: []string{""}}}
	if m := match(cands, ""); len(m) != 0 {
		t.Errorf("a blank reference matched %v", m)
	}
}

func TestResolutionAmbiguousListsEveryMatch(t *testing.T) {
	res := Resolution{Kind: AutomationKind, Ref: "kitchen"}
	err := res.Ambiguous([]Ref{
		{Key: "111", EntityIDs: []string{"automation.kitchen"}},
		{Key: "222", EntityIDs: []string{"automation.kitchen_lights"}, Names: []string{"kitchen"}},
	})
	for _, want := range []string{`"kitchen" names 2 automations`, "111 (automation.kitchen)", "222 (automation.kitchen_lights)", "none was picked"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("ambiguity error %q lacks %q", err, want)
		}
	}
}

func TestResolutionNotFoundNamesNearMatches(t *testing.T) {
	res := Resolution{Kind: ScriptKind, Ref: "mornng", Cands: []Ref{
		{Key: "morning", EntityIDs: []string{"script.morning"}},
		{Key: "evening", EntityIDs: []string{"script.evening"}},
		{Key: "far_away_name", EntityIDs: []string{"script.far_away_name"}},
	}}
	err := res.NotFound(nil)
	msg := err.Error()
	for _, want := range []string{`no script matches "mornng"`, "compared with: config keys", "did you mean morning?", "hactl script ls"} {
		if !strings.Contains(msg, want) {
			t.Errorf("not-found %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "far_away") || strings.Contains(msg, "evening") {
		t.Errorf("not-found suggested a distant name: %q", msg)
	}
	if !errors.Is(err, ErrNotFound) {
		t.Error("not-found is not errors.Is ErrNotFound")
	}
}

func TestNearRefsShowsTheCloseFormAndCapsAtThree(t *testing.T) {
	cands := make([]Ref, 0, 5)
	for i := range 5 {
		cands = append(cands, Ref{Key: fmt.Sprintf("17000%d", i), Names: []string{fmt.Sprintf("Light Hall %d", i)}})
	}
	got := nearRefs(cands, "light hall")
	if len(got) != 3 {
		t.Fatalf("got %d suggestions %v, want 3", len(got), got)
	}
	if got[0] != `"Light Hall 0" (170000)` {
		t.Errorf("first suggestion %q, want the close form with its canonical id", got[0])
	}
}

func TestNotFoundSaysWhatWasNotRead(t *testing.T) {
	res := Resolution{Kind: AutomationKind, Ref: "x", Unread: []string{"the entity registry (boom)"}}
	if msg := res.NotFound(nil).Error(); !strings.Contains(msg, "not read") || !strings.Contains(msg, "the entity registry (boom)") {
		t.Errorf("not-found hides an unread source: %q", msg)
	}
}

// TestEditDistance pins the measure the suggestions are built on, including the
// two shapes the reported typos take: a transposition (`tpo`) and a truncation
// (`jso`).
func TestEditDistance(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"top", "top", 0},
		{"tpo", "top", 2},
		{"jso", "json", 1},
		{"", "json", 4},
		{"json", "", 4},
		{"pattern", "patern", 1},
		{"füll", "full", 1}, // runes, not bytes
	} {
		if got := EditDistance(tc.a, tc.b); got != tc.want {
			t.Errorf("EditDistance(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

// TestTemplateRefWithoutACompanionIsAnError — New documents cc as optional; a
// template reference without it is an error, not a nil dereference.
func TestTemplateRefWithoutACompanionIsAnError(t *testing.T) {
	_, err := New(nil, nil, nil).TemplateRef(context.Background(), "cat", "x")
	if !errors.Is(err, errNoCompanion) {
		t.Errorf("err = %v, want errNoCompanion", err)
	}
}
