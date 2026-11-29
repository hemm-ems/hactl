package dashdiff

import (
	"encoding/json"
	"strings"
	"testing"
)

func decode(t *testing.T, s string) any {
	t.Helper()
	v, err := Decode([]byte(s))
	if err != nil {
		t.Fatalf("decoding %s: %v", s, err)
	}
	return v
}

func lines(r Result) string { return strings.Join(r.Lines(), "\n") }

// The issue's case: rows removed from an entities card nested in a stack in a
// view are named by entity id under the full container path, and the summary
// counts the rows, the one card that changed and the view.
func TestEntitiesRowsRemovedInANestedStackAreNamedByEntityID(t *testing.T) {
	stored := decode(t, `{"views":[
		{"title":"Home","path":"home","cards":[{"type":"markdown","content":"hi"}]},
		{"title":"Kitchen","path":"kitchen","cards":[
			{"type":"markdown","content":"x"},
			{"type":"vertical-stack","cards":[
				{"type":"entities","title":"Lights","entities":["light.a",{"entity":"light.old_lamp","name":"Old"},"light.b"]}
			]}
		]}]}`)
	proposed := decode(t, `{"views":[
		{"title":"Home","path":"home","cards":[{"type":"markdown","content":"hi"}]},
		{"title":"Kitchen","path":"kitchen","cards":[
			{"type":"markdown","content":"x"},
			{"type":"vertical-stack","cards":[
				{"type":"entities","title":"Lights","entities":["light.a","light.b"]}
			]}
		]}]}`)
	r := Compare(stored, proposed, Options{})
	want := `views[1] "Kitchen" › cards[1] (vertical-stack) › cards[0] "Lights" (entities)
  - entities: light.old_lamp`
	if got := lines(r); got != want {
		t.Fatalf("diff:\n%s\nwant:\n%s", got, want)
	}
	if got := r.SummaryLine(); got != "views: 1 changed; cards: 1 changed; entities rows: 1 removed" {
		t.Errorf("summary %q", got)
	}
	if got := r.TotalsLine(); got != "views 2 → 2, cards 4 → 4, entities rows 3 → 2" {
		t.Errorf("totals %q", got)
	}
}

// A sections view walks sections → cards, views match by path when one moves,
// and a card removed from the middle does not make the cards after it read as
// changed.
func TestSectionsAndShiftedIndexes(t *testing.T) {
	stored := decode(t, `{"views":[
		{"title":"A","path":"a"},
		{"title":"Garden","path":"garden","type":"sections","sections":[
			{"type":"grid","cards":[
				{"type":"heading","heading":"Pool"},
				{"type":"tile","entity":"switch.pump"},
				{"type":"tile","entity":"sensor.temp"}
			]}
		]}]}`)
	proposed := decode(t, `{"views":[
		{"title":"Garden","path":"garden","type":"sections","sections":[
			{"type":"grid","cards":[
				{"type":"heading","heading":"Pool"},
				{"type":"tile","entity":"sensor.temp"},
				{"type":"tile","entity":"light.porch"}
			]}
		]}]}`)
	r := Compare(stored, proposed, Options{})
	want := `(dashboard)
  - views[0] "A"
views[1→0] "Garden" › sections[0] (grid)
  - cards[1] (tile switch.pump)
  + cards[2] (tile light.porch)`
	if got := lines(r); got != want {
		t.Fatalf("diff:\n%s\nwant:\n%s", got, want)
	}
	if got := r.SummaryLine(); got != "views: 1 removed, 1 changed; sections: 1 changed; cards: 1 added, 1 removed" {
		t.Errorf("summary %q", got)
	}
}

// Key changes inside a card are named, maps key by key; a changed row carries
// its own change inline; a moved card is a move, not a remove plus an add.
func TestKeyChangesRowDetailAndMoves(t *testing.T) {
	stored := decode(t, `{"title":"Home","views":[{"path":"v","cards":[
		{"type":"vertical-stack","cards":[{"type":"markdown","content":"m"}]},
		{"type":"entities","title":"Lights","tap_action":{"action":"toggle"},"entities":[{"entity":"light.desk","name":"Desk"}]},
		{"type":"markdown","content":"end"}
	]}]}`)
	proposed := decode(t, `{"title":"Zuhause","views":[{"path":"v","cards":[
		{"type":"entities","title":"Lights","tap_action":{"action":"more-info"},"entities":[{"entity":"light.desk","name":"Desk lamp"}]},
		{"type":"markdown","content":"end"},
		{"type":"vertical-stack","cards":[{"type":"markdown","content":"m"}]}
	]}]}`)
	r := Compare(stored, proposed, Options{})
	got := lines(r)
	for _, w := range []string{
		"(dashboard)\n  ~ title: \"Home\" → \"Zuhause\"",
		`views[0] (path v) › cards[1→0] "Lights" (entities)`,
		`  ~ tap_action.action: "toggle" → "more-info"`,
		`  ~ entities: light.desk (name: "Desk" → "Desk lamp")`,
		`  > cards[0] (vertical-stack) moved to cards[2]`,
	} {
		if !strings.Contains(got, w) {
			t.Errorf("diff lacks %q:\n%s", w, got)
		}
	}
	if strings.Contains(got, "markdown") && strings.Contains(got, `"end"`) {
		t.Errorf("an unchanged card was reported:\n%s", got)
	}
	if s := r.SummaryLine(); s != "views: 1 changed; cards: 1 changed, 1 moved; entities rows: 1 changed; other keys: 2 changed" {
		t.Errorf("summary %q", s)
	}
}

// A view the profile may not read is named by index alone, whatever changed in it.
func TestOpaqueViewIsNamedByIndexOnly(t *testing.T) {
	stored := decode(t, `{"views":[{"title":"Secret","path":"s","cards":[{"type":"markdown","content":"pin 1234"}]}]}`)
	proposed := decode(t, `{"views":[{"title":"Secret","path":"s","cards":[]}]}`)
	r := Compare(stored, proposed, Options{Opaque: func(v map[string]any) bool { return v["path"] == "s" }})
	got := lines(r)
	if got != "(dashboard)\n  ~ views[0] (not readable under this profile)" {
		t.Fatalf("diff:\n%s", got)
	}
	if strings.Contains(got, "1234") || strings.Contains(got, "Secret") {
		t.Fatalf("the diff printed an unreadable view's content:\n%s", got)
	}
}

// No stored config: every view the save brings is added.
func TestNothingStoredMeansEveryViewIsAdded(t *testing.T) {
	r := Compare(nil, decode(t, `{"views":[{"title":"One","cards":[{"type":"markdown"}]}]}`), Options{})
	if got := lines(r); got != "(dashboard)\n  + views[0] \"One\"" {
		t.Fatalf("diff:\n%s", got)
	}
	if r.Before != (Totals{}) || r.After != (Totals{Views: 1, Cards: 1}) {
		t.Errorf("totals %+v → %+v", r.Before, r.After)
	}
}

func TestIdenticalConfigsHaveNoChange(t *testing.T) {
	cfg := decode(t, `{"views":[{"title":"A","cards":[{"type":"entities","entities":["light.a"]}]}]}`)
	r := Compare(cfg, cfg, Options{})
	if len(r.Changes) != 0 {
		t.Fatalf("changes %+v", r.Changes)
	}
	if !strings.HasPrefix(r.SummaryLine(), "no change") {
		t.Errorf("summary %q", r.SummaryLine())
	}
}

// The machine form names every change with its container and values.
func TestChangesMarshalForTheMachine(t *testing.T) {
	r := Compare(decode(t, `{"title":"A","views":[]}`), decode(t, `{"title":"B","views":[]}`), Options{})
	b, err := json.Marshal(r.Changes)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != `[{"from":"A","to":"B","where":"","change":"changed","kind":"key","item":"title"}]` {
		t.Errorf("json %s", got)
	}
}

func TestHashIsCanonical(t *testing.T) {
	a, err := Hash([]byte(`{"b":1,"a":{"y":"<x>","x":[1,2]}}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Hash([]byte("{\n  \"a\": {\"x\": [1, 2], \"y\": \"<x>\"},\n  \"b\": 1.0\n}"))
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Errorf("one document, two hashes: %s vs %s", a, b)
	}
	if !strings.HasPrefix(a, "sha256:") || len(a) != len("sha256:")+64 {
		t.Errorf("hash %q", a)
	}
	c, _ := Hash([]byte(`{"b":2,"a":{"y":"<x>","x":[1,2]}}`))
	if c == a {
		t.Error("a different document hashed the same")
	}
}

func TestParseBase(t *testing.T) {
	h, _ := Hash([]byte(`{}`))
	bare := strings.TrimPrefix(h, "sha256:")
	for _, in := range []string{h, bare, strings.ToUpper(bare), " " + h + " "} {
		got, err := ParseBase(in)
		if err != nil || got != h {
			t.Errorf("ParseBase(%q) = %q, %v; want %q", in, got, err, h)
		}
	}
	for _, in := range []string{"", "sha256:", "sha256:abc", "md5:" + bare, "sha256:" + strings.Repeat("z", 64)} {
		if _, err := ParseBase(in); err == nil {
			t.Errorf("ParseBase(%q) accepted a malformed base", in)
		}
	}
}

func TestEqual(t *testing.T) {
	if !Equal([]byte(`{"a":1,"b":[1]}`), []byte(`{"b":[1.0],"a":1}`)) {
		t.Error("one document compared unequal")
	}
	if Equal([]byte(`{"a":1}`), []byte(`{"a":2}`)) {
		t.Error("two documents compared equal")
	}
}

// A long value is clipped in the text and whole in the machine form.
func TestLongValuesAreClippedForReadingOnly(t *testing.T) {
	long := strings.Repeat("x", 200)
	r := Compare(decode(t, `{"views":[{"path":"a","cards":[{"type":"markdown","content":"short"}]}]}`),
		decode(t, `{"views":[{"path":"a","cards":[{"type":"markdown","content":"`+long+`"}]}]}`), Options{})
	if len(r.Changes) != 1 || r.Changes[0].To != long {
		t.Fatalf("changes %+v", r.Changes)
	}
	text := lines(r)
	if strings.Contains(text, long) || !strings.Contains(text, "…") {
		t.Errorf("text not clipped:\n%s", text)
	}
}
