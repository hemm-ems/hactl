// Package dashdiff compares two Lovelace dashboard configs structurally, so a
// `dash save` preview can say what the save removes, adds and changes — by
// view, card and entities row — instead of only how many bytes it sends
// (issue #219, D-301).
//
// The walk knows the Lovelace containers: top-level `views`, a view's `cards`,
// `sections` and `badges`, a card's nested `cards` (stacks, grids) and `card`
// (conditional), a section's `cards`, and every `entities` list. Any other key
// is a value, compared map key by map key and otherwise whole.
//
// List items are aligned in two steps. First a longest common subsequence over
// "the same item": deep-equal, or carrying the same identity (a view's path or
// title, a row's entity id, a card's type plus title or entity). Then, inside
// each gap between those anchors, the leftovers pair by identity and, failing
// that, in order with the first item of the same `type`; what stays unpaired is
// removed or added, and a removed item deep-equal to an added one is a move.
package dashdiff

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/hemm-ems/hactl/internal/format"
)

// Op is what happened to one item.
type Op string

// The four things that happen to an item.
const (
	Added   Op = "added"
	Removed Op = "removed"
	Changed Op = "changed"
	Moved   Op = "moved"
)

// Kind is what an item is; it decides which summary count it lands in.
type Kind string

// The kinds of item the walk tells apart.
const (
	KindView    Kind = "view"
	KindCard    Kind = "card"
	KindSection Kind = "section"
	KindRow     Kind = "entities_row"
	KindBadge   Kind = "badge"
	KindKey     Kind = "key"
)

// Change is one line of the diff. Where is the container path (empty for the
// dashboard's own top-level keys), Item the thing that changed inside it.
// From and To carry a changed value (KindKey: a scalar whole, a map or list
// described) or a changed entities row or badge whole; a removed card is
// named, not reprinted. Item is a label: the values in it are clipped for
// reading, and the whole ones are in From and To.
type Change struct {
	From  any    `json:"from,omitempty"`
	To    any    `json:"to,omitempty"`
	Where string `json:"where"`
	Op    Op     `json:"change"`
	Kind  Kind   `json:"kind"`
	Item  string `json:"item"`
}

// Counts is one summary category.
type Counts struct {
	Added   int `json:"added"`
	Removed int `json:"removed"`
	Changed int `json:"changed"`
	Moved   int `json:"moved"`
}

func (c *Counts) zero() bool { return *c == Counts{} }

func (c *Counts) add(op Op) {
	switch op {
	case Added:
		c.Added++
	case Removed:
		c.Removed++
	case Changed:
		c.Changed++
	case Moved:
		c.Moved++
	}
}

// Summary counts every change by category. Views count as changed when
// anything inside them changed; a card or section counts as changed when its
// own keys, rows or child list changed — not merely a card nested in it.
type Summary struct {
	Views    Counts `json:"views"`
	Cards    Counts `json:"cards"`
	Sections Counts `json:"sections"`
	Rows     Counts `json:"entities_rows"`
	Badges   Counts `json:"badges"`
	Keys     Counts `json:"other_keys"`
}

// Totals is how many views, cards and entities rows a config holds.
type Totals struct {
	Views int `json:"views"`
	Cards int `json:"cards"`
	Rows  int `json:"entities_rows"`
}

// Result is a whole comparison.
type Result struct {
	Changes []Change `json:"diff"`
	Summary Summary  `json:"summary"`
	Before  Totals   `json:"before"`
	After   Totals   `json:"after"`
}

// Options adjusts a comparison.
type Options struct {
	// Opaque reports whether a stored view may not be shown (a policy
	// profile may not read it). Such a view is named by index alone and its
	// changes are folded into one line, so a preview never prints content the
	// caller could not read. Nil means every view is shown.
	Opaque func(storedView map[string]any) bool
}

// Compare diffs the stored config against the proposed one. stored may be nil
// (Home Assistant holds no config: every view is added).
func Compare(stored, proposed any, opts Options) Result {
	d := &differ{opts: opts}
	prev, _ := stored.(map[string]any)
	if stored == nil {
		prev = map[string]any{}
	}
	next, _ := proposed.(map[string]any)
	res := Result{Before: totals(stored), After: totals(proposed)}
	if prev == nil || next == nil {
		// Not a dashboard on one side: one honest line, no walk.
		d.emit(Change{Op: Changed, Kind: KindKey, Item: "(whole config)", From: shortValue(stored), To: shortValue(proposed)})
		res.Changes, res.Summary = d.changes, d.sum
		return res
	}
	d.mapDiff(nil, prev, next, map[string]bool{"views": true}, "")
	pv, okP := listOf(prev["views"])
	nv, okN := listOf(next["views"])
	if okP && okN {
		d.list(nil, "views", KindView, pv, nv)
	} else if !reflect.DeepEqual(prev["views"], next["views"]) {
		d.emit(Change{Op: Changed, Kind: KindKey, Item: "views", From: shortValue(prev["views"]), To: shortValue(next["views"])})
	}
	res.Changes, res.Summary = d.changes, d.sum
	return res
}

type differ struct {
	opts    Options
	changes []Change
	sum     Summary
}

// segment is one step of a container path, rendered as `cards[4] "Lights" (entities)`.
type segment string

func where(path []segment) string {
	parts := make([]string, len(path))
	for i, s := range path {
		parts[i] = string(s)
	}
	return strings.Join(parts, " › ")
}

func (d *differ) emit(c Change) {
	d.changes = append(d.changes, c)
	switch c.Kind {
	case KindView:
		d.sum.Views.add(c.Op)
	case KindCard:
		d.sum.Cards.add(c.Op)
	case KindSection:
		d.sum.Sections.add(c.Op)
	case KindRow:
		d.sum.Rows.add(c.Op)
	case KindBadge:
		d.sum.Badges.add(c.Op)
	case KindKey:
		d.sum.Keys.add(c.Op)
	}
}

// containerKeys are the keys walked as lists of Lovelace items, by the kind of
// item they hold.
var containerKeys = map[string]Kind{
	"cards":    KindCard,
	"sections": KindSection,
	"badges":   KindBadge,
	"entities": KindRow,
}

// walkedKeys are the keys item walks itself rather than compares as values.
var walkedKeys = map[string]bool{"cards": true, "sections": true, "badges": true, "entities": true, "card": true}

// item diffs one matched pair of containers (a view, card or section) and
// reports whether anything in it changed directly — its own keys, its rows,
// its lists' membership. path already names the item.
func (d *differ) item(path []segment, prev, next map[string]any) (direct bool) {
	before := len(d.changes)
	d.mapDiff(path, prev, next, walkedKeys, "")
	direct = len(d.changes) > before
	for _, k := range sortedKeys(prev, next) {
		kind, isList := containerKeys[k]
		switch {
		case isList:
			pl, okP := listOf(prev[k])
			nl, okN := listOf(next[k])
			if !okP || !okN {
				if !reflect.DeepEqual(prev[k], next[k]) {
					d.emit(Change{Where: where(path), Op: Changed, Kind: KindKey, Item: k, From: shortValue(prev[k]), To: shortValue(next[k])})
					direct = true
				}
				continue
			}
			if d.list(path, k, kind, pl, nl) {
				direct = true
			}
		case k == "card":
			pc, okP := prev[k].(map[string]any)
			nc, okN := next[k].(map[string]any)
			switch {
			case reflect.DeepEqual(prev[k], next[k]):
			case okP && okN:
				// The nested card's own changes are counted on it, not on
				// the card holding it.
				seg := append(slices.Clip(path), segment("card"+cardSuffix(nc)))
				if d.item(seg, pc, nc) {
					d.sum.Cards.Changed++
				}
			default:
				d.emit(Change{Where: where(path), Op: Changed, Kind: KindKey, Item: "card", From: shortValue(prev[k]), To: shortValue(next[k])})
				direct = true
			}
		}
	}
	return direct
}

// mapDiff compares two maps key by key, recursing into nested maps with a
// dotted key, and skipping the keys the caller walks itself.
func (d *differ) mapDiff(path []segment, prev, next map[string]any, skip map[string]bool, prefix string) {
	for _, k := range sortedKeys(prev, next) {
		if prefix == "" && skip[k] {
			continue
		}
		pv, inP := prev[k]
		nv, inN := next[k]
		name := prefix + k
		switch {
		case !inP:
			d.emit(Change{Where: where(path), Op: Added, Kind: KindKey, Item: name, To: shortValue(nv)})
		case !inN:
			d.emit(Change{Where: where(path), Op: Removed, Kind: KindKey, Item: name, From: shortValue(pv)})
		case reflect.DeepEqual(pv, nv):
		default:
			pm, okP := pv.(map[string]any)
			nm, okN := nv.(map[string]any)
			if okP && okN {
				d.mapDiff(path, pm, nm, nil, name+".")
				continue
			}
			d.emit(Change{Where: where(path), Op: Changed, Kind: KindKey, Item: name, From: shortValue(pv), To: shortValue(nv)})
		}
	}
}

// pair is one aligned position: an index into the stored list, the proposed
// list, or both.
type pair struct{ o, n int }

// list diffs one list of Lovelace items under key and reports whether its
// membership or any item's direct content changed.
func (d *differ) list(path []segment, key string, kind Kind, prev, next []any) bool {
	pairs := align(prev, next, kind)
	// A removed item deep-equal to an added one is the same item moved; it
	// is reported once, where it was.
	movedTo := map[int]int{}
	movedFrom := map[int]bool{}
	for _, r := range pairs {
		if r.n >= 0 {
			continue
		}
		for _, a := range pairs {
			if a.o < 0 && !movedFrom[a.n] && reflect.DeepEqual(prev[r.o], next[a.n]) {
				movedTo[r.o] = a.n
				movedFrom[a.n] = true
				break
			}
		}
	}
	changed := false
	for _, p := range pairs {
		switch {
		case p.n < 0:
			idx := fmt.Sprintf("[%d]", p.o)
			if to, ok := movedTo[p.o]; ok {
				d.emit(Change{Where: where(path), Op: Moved, Kind: kind,
					Item: fmt.Sprintf("%s moved to %s[%d]", d.label(key, kind, prev[p.o], idx), key, to)})
			} else {
				d.emit(Change{Where: where(path), Op: Removed, Kind: kind, Item: d.label(key, kind, prev[p.o], idx)})
			}
			changed = true
		case p.o < 0:
			if movedFrom[p.n] {
				continue
			}
			d.emit(Change{Where: where(path), Op: Added, Kind: kind, Item: itemLabel(key, kind, next[p.n], fmt.Sprintf("[%d]", p.n))})
			changed = true
		default:
			if d.matched(path, key, kind, p, prev[p.o], next[p.n]) {
				changed = true
			}
		}
	}
	return changed
}

// label names a stored item; an opaque view is named by index alone.
func (d *differ) label(key string, kind Kind, v any, idx string) string {
	if kind == KindView && d.opaque(v) {
		return key + idx + " (not readable under this profile)"
	}
	return itemLabel(key, kind, v, idx)
}

func (d *differ) opaque(v any) bool {
	m, ok := v.(map[string]any)
	return ok && d.opts.Opaque != nil && d.opts.Opaque(m)
}

// matched diffs one aligned pair and reports whether it counts as a direct
// change of the list it sits in.
func (d *differ) matched(path []segment, key string, kind Kind, p pair, ov, nv any) bool {
	if reflect.DeepEqual(ov, nv) {
		return false
	}
	idx := fmt.Sprintf("[%d]", p.o)
	if p.o != p.n {
		idx = fmt.Sprintf("[%d→%d]", p.o, p.n)
	}
	om, okO := ov.(map[string]any)
	nm, okN := nv.(map[string]any)
	switch {
	case kind == KindView && d.opaque(ov):
		d.emit(Change{Where: where(path), Op: Changed, Kind: KindView, Item: key + idx + " (not readable under this profile)"})
		return true
	case kind == KindRow || kind == KindBadge:
		// A row is a leaf: its own changes ride on one line.
		// The label's values are clipped for reading; From and To carry the
		// whole rows for the machine.
		d.emit(Change{Where: where(path), Op: Changed, Kind: kind, Item: rowLabel(key, nv) + rowDetail(ov, nv), From: ov, To: nv})
		return true
	case okO && okN:
		seg := append(slices.Clip(path), segment(itemLabel(key, kind, nv, idx)))
		direct := d.item(seg, om, nm)
		switch kind {
		case KindView:
			d.sum.Views.Changed++
		case KindCard:
			if direct {
				d.sum.Cards.Changed++
			}
		case KindSection:
			if direct {
				d.sum.Sections.Changed++
			}
		}
		// A container item's changes are its own: the list holding it
		// changed membership only if items came, went or moved.
		return false
	default:
		d.emit(Change{Where: where(path), Op: Changed, Kind: kind, Item: itemLabel(key, kind, nv, idx), From: shortValue(ov), To: shortValue(nv)})
		return true
	}
}

// align pairs the items of two lists (see the package comment).
func align(prev, next []any, kind Kind) []pair {
	same := func(a, b any) bool {
		if reflect.DeepEqual(a, b) {
			return true
		}
		ia, ib := identity(kind, a), identity(kind, b)
		return ia != "" && ia == ib
	}
	// LCS table.
	n, m := len(prev), len(next)
	t := make([][]int, n+1)
	for i := range t {
		t[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if same(prev[i], next[j]) {
				t[i][j] = t[i+1][j+1] + 1
			} else {
				t[i][j] = max(t[i+1][j], t[i][j+1])
			}
		}
	}
	var out []pair
	var gapO, gapN []int
	flush := func() {
		out = append(out, pairGap(prev, next, gapO, gapN, kind)...)
		gapO, gapN = nil, nil
	}
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case same(prev[i], next[j]) && t[i][j] == t[i+1][j+1]+1:
			flush()
			out = append(out, pair{i, j})
			i++
			j++
		case t[i+1][j] >= t[i][j+1]:
			gapO = append(gapO, i)
			i++
		default:
			gapN = append(gapN, j)
			j++
		}
	}
	for ; i < n; i++ {
		gapO = append(gapO, i)
	}
	for ; j < m; j++ {
		gapN = append(gapN, j)
	}
	flush()
	return out
}

// pairGap pairs the leftovers between two anchors: in order, with the first
// unpaired proposed item of the same type; a row (an entity) never pairs by
// position, since a different entity is a different row.
func pairGap(prev, next []any, gapO, gapN []int, kind Kind) []pair {
	var out []pair
	taken := make([]bool, len(gapN))
	last := -1
	// An item with an identity pairs by position only when the gap is
	// one-for-one (a card retitled in place); otherwise a different title
	// is a different card.
	oneForOne := len(gapO) == len(gapN)
	for _, o := range gapO {
		match := -1
		if kind != KindRow && kind != KindBadge {
			for k := last + 1; k < len(gapN); k++ {
				anon := identity(kind, prev[o]) == "" && identity(kind, next[gapN[k]]) == ""
				if !taken[k] && typeOf(prev[o]) == typeOf(next[gapN[k]]) && (anon || (oneForOne && kind != KindView)) {
					match = k
					break
				}
			}
		}
		if match < 0 {
			out = append(out, pair{o, -1})
			continue
		}
		taken[match] = true
		last = match
		out = append(out, pair{o, gapN[match]})
	}
	for k, n := range gapN {
		if !taken[k] {
			out = append(out, pair{-1, n})
		}
	}
	return out
}

// identity is an item's stable key within its list, or "" when it has none.
func identity(kind Kind, v any) string {
	switch kind {
	case KindRow, KindBadge:
		return entityOf(v)
	case KindView:
		m, _ := v.(map[string]any)
		if p, ok := m["path"].(string); ok && p != "" {
			return "path:" + p
		}
		if t, ok := m["title"].(string); ok && t != "" {
			return "title:" + t
		}
	default:
		m, _ := v.(map[string]any)
		if m == nil {
			return ""
		}
		t, _ := m["type"].(string)
		for _, k := range []string{"title", "heading", "entity", "name"} {
			if s, ok := m[k].(string); ok && s != "" {
				return t + "|" + k + ":" + s
			}
		}
	}
	return ""
}

func entityOf(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any:
		for _, k := range []string{"entity", "entity_id"} {
			if s, ok := x[k].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func typeOf(v any) string {
	if m, ok := v.(map[string]any); ok {
		if t, ok := m["type"].(string); ok {
			return t
		}
		return "(no type)"
	}
	return fmt.Sprintf("%T", v)
}

// itemLabel names an item: `views[2] "Kitchen"`, `cards[4] "Lights" (entities)`,
// `cards[5] (tile light.porch)`, `entities: light.old_lamp`.
func itemLabel(key string, kind Kind, v any, idx string) string {
	switch kind {
	case KindRow, KindBadge:
		return rowLabel(key, v)
	case KindView:
		m, _ := v.(map[string]any)
		if t, ok := m["title"].(string); ok && t != "" {
			return fmt.Sprintf("%s%s %q", key, idx, t)
		}
		if p, ok := m["path"].(string); ok && p != "" {
			return fmt.Sprintf("%s%s (path %s)", key, idx, p)
		}
		return key + idx
	default:
		m, ok := v.(map[string]any)
		if !ok {
			return key + idx + " " + shortString(v)
		}
		return key + idx + cardSuffix(m)
	}
}

// cardSuffix is ` "Title" (type)`, ` (type entity)` or ` (type)`.
func cardSuffix(m map[string]any) string {
	t, _ := m["type"].(string)
	if t == "" {
		t = "no type"
	}
	for _, k := range []string{"title", "heading", "name"} {
		if s, ok := m[k].(string); ok && s != "" {
			return fmt.Sprintf(" %q (%s)", s, t)
		}
	}
	if e, ok := m["entity"].(string); ok && e != "" {
		return fmt.Sprintf(" (%s %s)", t, e)
	}
	return " (" + t + ")"
}

func rowLabel(key string, v any) string {
	if e := entityOf(v); e != "" {
		return key + ": " + e
	}
	if m, ok := v.(map[string]any); ok {
		t, _ := m["type"].(string)
		for _, k := range []string{"label", "name", "title"} {
			if s, ok := m[k].(string); ok && s != "" {
				return fmt.Sprintf("%s: (%s %q)", key, t, s)
			}
		}
		if t != "" {
			return key + ": (" + t + ")"
		}
	}
	return key + ": " + shortString(v)
}

// rowDetail renders a changed row's own changes inline: ` (name: "A" → "B")`.
func rowDetail(ov, nv any) string {
	om, okO := ov.(map[string]any)
	nm, okN := nv.(map[string]any)
	if !okO || !okN {
		return fmt.Sprintf(" (%s → %s)", shortString(ov), shortString(nv))
	}
	var sub differ
	sub.mapDiff(nil, om, nm, nil, "")
	parts := make([]string, 0, len(sub.changes))
	for _, c := range sub.changes {
		parts = append(parts, valueChange(c))
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// valueChange renders one key change: `title: "A" → "B"`, `+icon: "mdi:x"`.
func valueChange(c Change) string {
	switch c.Op {
	case Added:
		return c.Item + ": added " + shortString(c.To)
	case Removed:
		return c.Item + ": removed (was " + shortString(c.From) + ")"
	default:
		return c.Item + ": " + shortString(c.From) + " → " + shortString(c.To)
	}
}

// shortValue keeps a scalar as it is and describes anything larger, so the
// machine form carries a changed value without reprinting a whole subtree.
func shortValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return fmt.Sprintf("{object, %d keys}", len(x))
	case []any:
		return fmt.Sprintf("[list, %d items]", len(x))
	default:
		return v
	}
}

const shortMax = 60

func shortString(v any) string {
	v = shortValue(v)
	var s string
	switch x := v.(type) {
	case nil:
		s = "null"
	case string:
		if strings.HasPrefix(x, "{object") || strings.HasPrefix(x, "[list") {
			s = x
		} else {
			b, _ := json.Marshal(x)
			s = string(b)
		}
	default:
		b, _ := json.Marshal(x)
		s = string(b)
	}
	return format.Clip(s, shortMax)
}

func listOf(v any) ([]any, bool) {
	if v == nil {
		return nil, true
	}
	l, ok := v.([]any)
	return l, ok
}

func sortedKeys(a, b map[string]any) []string {
	keys := slices.Collect(maps.Keys(a))
	keys = append(keys, slices.Collect(maps.Keys(b))...)
	slices.Sort(keys)
	return slices.Compact(keys)
}

// totals counts the views, cards (nested and in sections) and entities rows a
// config holds.
func totals(cfg any) Totals {
	var t Totals
	m, ok := cfg.(map[string]any)
	if !ok {
		return t
	}
	views, _ := m["views"].([]any)
	t.Views = len(views)
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for _, k := range sortedKeys(x, nil) {
				switch k {
				case "cards":
					l, _ := x[k].([]any)
					t.Cards += len(l)
					walk(x[k])
				case "card":
					if _, ok := x[k].(map[string]any); ok {
						t.Cards++
					}
					walk(x[k])
				case "entities":
					l, _ := x[k].([]any)
					t.Rows += len(l)
				case "sections":
					walk(x[k])
				}
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(views)
	return t
}

// SummaryLine is the one-line count: `views: 3 changed; cards: 1 removed,
// 9 changed; entities rows: 14 removed`.
func (r Result) SummaryLine() string {
	cats := []struct {
		name string
		c    Counts
	}{
		{"views", r.Summary.Views},
		{"sections", r.Summary.Sections},
		{"cards", r.Summary.Cards},
		{"entities rows", r.Summary.Rows},
		{"badges", r.Summary.Badges},
		{"other keys", r.Summary.Keys},
	}
	var parts []string
	for _, cat := range cats {
		if cat.c.zero() {
			continue
		}
		var ops []string
		for _, o := range []struct {
			n    int
			verb string
		}{{cat.c.Added, "added"}, {cat.c.Removed, "removed"}, {cat.c.Changed, "changed"}, {cat.c.Moved, "moved"}} {
			if o.n > 0 {
				ops = append(ops, fmt.Sprintf("%d %s", o.n, o.verb))
			}
		}
		parts = append(parts, cat.name+": "+strings.Join(ops, ", "))
	}
	if len(parts) == 0 {
		return "no change (the save sends the config Home Assistant already holds)"
	}
	return strings.Join(parts, "; ")
}

// TotalsLine is `views 12 → 12, cards 140 → 139, entities rows 600 → 586`.
func (r Result) TotalsLine() string {
	return fmt.Sprintf("views %d → %d, cards %d → %d, entities rows %d → %d",
		r.Before.Views, r.After.Views, r.Before.Cards, r.After.Cards, r.Before.Rows, r.After.Rows)
}

// Lines renders the diff grouped by container, one header per container and
// one line per change under it.
func (r Result) Lines() []string {
	var out []string
	current := "\x00"
	for _, c := range r.Changes {
		if c.Where != current {
			current = c.Where
			if c.Where == "" {
				out = append(out, "(dashboard)")
			} else {
				out = append(out, c.Where)
			}
		}
		out = append(out, "  "+marker(c.Op)+" "+lineBody(c))
	}
	return out
}

func marker(op Op) string {
	switch op {
	case Added:
		return "+"
	case Removed:
		return "-"
	case Moved:
		return ">"
	default:
		return "~"
	}
}

func lineBody(c Change) string {
	if c.Kind != KindKey {
		return c.Item
	}
	switch c.Op {
	case Added:
		return c.Item + ": " + shortString(c.To)
	case Removed:
		return c.Item + ": " + shortString(c.From)
	default:
		return c.Item + ": " + shortString(c.From) + " → " + shortString(c.To)
	}
}

// Decode parses a config for Compare.
func Decode(raw []byte) (any, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// Canonical is a config's canonical JSON: decoded and re-encoded with sorted
// keys, no insignificant whitespace and no HTML escaping. Two configs that
// decode to the same document have the same canonical form.
func Canonical(raw []byte) ([]byte, error) {
	v, err := Decode(raw)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// HashPrefix is the algorithm tag a base hash carries.
const HashPrefix = "sha256:"

// Hash is `sha256:<hex>` over a config's canonical JSON — the base `dash show`
// prints and `dash save --base` compares (D-300).
func Hash(raw []byte) (string, error) {
	c, err := Canonical(raw)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(c)
	return HashPrefix + hex.EncodeToString(sum[:]), nil
}

// ParseBase normalises a caller's --base: `sha256:<64 hex>` or the bare hex,
// either case.
func ParseBase(s string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(s))
	h = strings.TrimPrefix(h, HashPrefix)
	if len(h) != sha256.Size*2 {
		return "", fmt.Errorf("--base %q is not a base hash: it is %s followed by 64 hex digits, "+
			"as `hactl dash show <url_path> --raw` prints it on stderr", s, HashPrefix)
	}
	if _, err := hex.DecodeString(h); err != nil {
		return "", fmt.Errorf("--base %q is not a base hash: %s must be followed by 64 hex digits", s, HashPrefix)
	}
	return HashPrefix + h, nil
}

// Equal reports whether two configs decode to the same document.
func Equal(a, b []byte) bool {
	va, errA := Decode(a)
	vb, errB := Decode(b)
	return errA == nil && errB == nil && reflect.DeepEqual(va, vb)
}
