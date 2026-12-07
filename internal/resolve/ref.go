// Package resolve is Home Assistant's identity semantics for the object
// families hactl addresses by reference — automations, scripts, template
// entities — and the one shape a reference that names nothing, or more than
// one thing, is reported in (H-17, D-295..D-298, D-389, D-395).
//
// The rules lived in the command package, behind three resolvers with three
// signatures: the automation resolver took a REST client; the script resolver
// took the configuration and fetched the session's REST client for it
// (restFor); the template resolver took the configuration and the companion
// and dialled a WebSocket client of its own from the configuration. They are
// one Resolver here, over the clients the invocation already has, with one
// method per family and one signature for all three:
// (ctx, verb, ref) → (Target, error).
package resolve

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// The one shape the `auto`, `script` and `tpl` families resolve a reference
// with (D-298). Each family builds its candidates — one Ref per object,
// carrying every identifier the family prints for it — and match answers which
// candidates the reference names, exactly. Every decision made after that is
// the same for all three: one match is the answer, two are a refusal that
// lists both (never the first in state order), none is a not-found that names
// what was compared and the close spellings, and a reference into another
// family names that family's command.
//
// The families used to differ in exactly the places this closes: `auto`
// accepted four forms and picked the first of several matches, `script cat`
// accepted one and `script show` another, and `tpl` accepted the unique_id as
// typed, so a reference that one command printed failed in the next (#208,
// #220, #227).

// Ref is one object of a family and every identifier it answers to.
type Ref struct {
	// Key is the canonical id: an automation's config id, a script's config
	// key, a template's unique_id in its file. The preview of a write prints it.
	Key string
	// EntityIDs are the live entity_ids (a template block entry may own one
	// per domain; an object HA did not load has none).
	EntityIDs []string
	// Names are the other accepted forms: object ids, names, aliases, the
	// registry's unique_id.
	Names []string
}

// forms returns every non-empty identifier of o, canonical first.
func (o Ref) forms() []string {
	out := make([]string, 0, 1+len(o.EntityIDs)+len(o.Names))
	for _, f := range append(append([]string{o.Key}, o.EntityIDs...), o.Names...) {
		if f != "" && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// label is how a refusal names o: the canonical id, with the entity_ids when
// they are not the same string.
func (o Ref) label() string {
	var eids []string
	for _, e := range o.EntityIDs {
		if e != "" && e != o.Key {
			eids = append(eids, e)
		}
	}
	key := o.Key
	if key == "" {
		key = "(no id)"
	}
	if len(eids) == 0 {
		return key
	}
	return key + " (" + strings.Join(eids, ", ") + ")"
}

// match returns the candidates ref names exactly, in candidate order. A blank
// reference names nothing: a restored ghost carries empty fields, and
// `"" == ""` once made the first ghost the answer to every empty reference.
//
// It is unexported on purpose: a reference is matched by one of the
// Resolver's methods, never by a caller assembling candidates of its own
// (TestObjectResolutionLivesInResolve).
func match(cands []Ref, ref string) []Ref {
	if strings.TrimSpace(ref) == "" {
		return nil
	}
	var out []Ref
	for _, c := range cands {
		if slices.Contains(c.forms(), ref) {
			out = append(out, c)
		}
	}
	return out
}

// Kind is what a family's messages say about it.
type Kind struct {
	Noun     string // "automation"
	Compared string // the forms a not-found says it compared
	ListHint string // the command that lists the family, "" for none
}

var (
	// AutomationKind is the automation family.
	AutomationKind = Kind{
		Noun:     "automation",
		Compared: "config ids, names, config aliases, entity_ids and object ids",
		ListHint: "hactl auto ls",
	}
	// ScriptKind is the script family.
	ScriptKind = Kind{
		Noun:     "script",
		Compared: "config keys, script.<key>, entity_ids, object ids and names",
		ListHint: "hactl script ls",
	}
	// TemplateKind is the family of template entities defined in YAML files.
	TemplateKind = Kind{
		Noun:     "template",
		Compared: "unique_ids in the template files, registry unique_ids and entity_ids",
		ListHint: "hactl config file template.yaml",
	}
)

// Resolution is what a reference was compared against, kept so a miss — found
// by a resolver or by the companion's 404 afterwards — is reported with the
// candidates and the sources that could not be read.
type Resolution struct {
	Kind  Kind
	Ref   string
	Cands []Ref
	// Unread names each source that could not be read, with its error: a
	// not-found made without it is not the confident negative it reads as (H-7).
	Unread []string
	// Said is the companion's own text for its 404, when it says more than
	// "not found" — where it looked, the valid range of an index (D-330).
	Said string
	// Route is the companion route that refused, "GET /v1/config/file":
	// a companion failure names the route it failed on (finding #23).
	Route string
}

// ErrNotFound is what errors.Is matches a not-found with.
var ErrNotFound = errors.New("no such object")

// notFoundError is a reference that matched nothing.
type notFoundError struct {
	msg   string
	cause error
}

func (e *notFoundError) Error() string { return e.msg }

func (e *notFoundError) Unwrap() []error {
	if e.cause == nil {
		return []error{ErrNotFound}
	}
	return []error{ErrNotFound, e.cause}
}

// NotFound is the miss: what was compared, the close spellings, what was not
// read, and where the family is listed. cause (a companion 404, say) is
// wrapped, not printed: its text is the address hactl tried, which reads as a
// statement about the caller's reference. A companion miss keeps the route it
// was refused on beside the companion's message (Route, Said).
func (r Resolution) NotFound(cause error) error {
	var b strings.Builder
	fmt.Fprintf(&b, "no %s matches %q", r.Kind.Noun, r.Ref)
	if r.Kind.Compared != "" {
		fmt.Fprintf(&b, " (compared with: %s)", r.Kind.Compared)
	}
	if near := nearRefs(r.Cands, r.Ref); len(near) > 0 {
		fmt.Fprintf(&b, "; did you mean %s?", strings.Join(near, ", "))
	}
	if len(r.Unread) > 0 {
		fmt.Fprintf(&b, "; not read, so an identifier only it holds was not checked: %s", strings.Join(r.Unread, "; "))
	}
	switch {
	case r.Said != "" && r.Route != "":
		fmt.Fprintf(&b, "; the companion said (%s): %s", r.Route, r.Said)
	case r.Said != "":
		fmt.Fprintf(&b, "; the companion said: %s", r.Said)
	}
	if r.Kind.ListHint != "" {
		fmt.Fprintf(&b, "; list them with: %s", r.Kind.ListHint)
	}
	return &notFoundError{msg: b.String(), cause: cause}
}

// Ambiguous is the refusal for a reference that names more than one object.
func (r Resolution) Ambiguous(matches []Ref) error {
	labels := make([]string, len(matches))
	for i, m := range matches {
		labels[i] = m.label()
	}
	return AmbiguousRef(r.Kind.Noun, r.Ref, labels)
}

// ErrAmbiguous is what errors.Is matches an ambiguous reference with.
var ErrAmbiguous = errors.New("ambiguous reference")

// ambiguousError is a reference that names more than one object.
type ambiguousError struct{ msg string }

func (e *ambiguousError) Error() string { return e.msg }

func (e *ambiguousError) Unwrap() error { return ErrAmbiguous }

// AmbiguousRef is the refusal for a reference that names every one of labels.
func AmbiguousRef(noun, ref string, labels []string) error {
	return &ambiguousError{msg: fmt.Sprintf("%q names %d %ss: %s — none was picked; pass the canonical id of the one you mean",
		ref, len(labels), noun, strings.Join(labels, "; "))}
}

// nearRefs returns up to three close spellings of ref among the candidates'
// forms, nearest first: an edit distance within max(2, len/4), case-folded, or
// a form that contains the reference. Each is shown as the form that was
// close, with the canonical id beside it when that differs.
func nearRefs(cands []Ref, ref string) []string {
	r := strings.ToLower(strings.TrimSpace(ref))
	if r == "" {
		return nil
	}
	limit := max(2, len([]rune(r))/4)
	type scored struct {
		label string
		dist  int
	}
	var found []scored
	for _, c := range cands {
		best, bestForm := -1, ""
		for _, f := range c.forms() {
			lf := strings.ToLower(f)
			d := EditDistance(r, lf)
			if d > limit {
				if len([]rune(r)) < 3 || !strings.Contains(lf, r) {
					continue
				}
				d = limit + 1
			}
			if best < 0 || d < best {
				best, bestForm = d, f
			}
		}
		if best < 0 {
			continue
		}
		label := quoteIfSpaced(bestForm)
		if bestForm != c.Key && c.Key != "" {
			label += " (" + c.Key + ")"
		}
		found = append(found, scored{label: label, dist: best})
	}
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].dist != found[j].dist {
			return found[i].dist < found[j].dist
		}
		return found[i].label < found[j].label
	})
	var out []string
	for _, f := range found {
		if !slices.Contains(out, f.label) {
			out = append(out, f.label)
		}
		if len(out) == 3 {
			break
		}
	}
	return out
}

// EditDistance is Levenshtein distance, the measure of a near spelling — of
// an identifier here, and of a mistyped flag in the command layer, the measure
// cobra uses for command names. It is implemented here because cobra's is
// unexported and pflag has none — and the alternative, leaving flag typos
// without the help command typos get, is the asymmetry #48 reported.
func EditDistance(a, b string) int {
	ar, br := []rune(a), []rune(b)
	prev := make([]int, len(br)+1)
	cur := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		cur[0] = i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			cur[j] = min(min(cur[j-1]+1, prev[j]+1), prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(br)]
}

func quoteIfSpaced(s string) string {
	if strings.ContainsAny(s, " \t") {
		return fmt.Sprintf("%q", s)
	}
	return s
}
