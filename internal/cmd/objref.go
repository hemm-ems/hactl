package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/haapi"
)

// The one shape the `auto`, `script` and `tpl` families resolve a reference
// with (D-298). Each family builds its candidates — one objectRef per object,
// carrying every identifier the family prints for it — and matchObjectRef
// answers which candidates the reference names, exactly. Every decision made
// after that is the same for all three: one match is the answer, two are a
// refusal that lists both (never the first in state order), none is a
// not-found that names what was compared and the close spellings, and a
// reference into another family names that family's command.
//
// The families used to differ in exactly the places this closes: `auto`
// accepted four forms and picked the first of several matches, `script cat`
// accepted one and `script show` another, and `tpl` accepted the unique_id as
// typed, so a reference that one command printed failed in the next (#208,
// #220, #227).

// objectRef is one object of a family and every identifier it answers to.
type objectRef struct {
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
func (o objectRef) forms() []string {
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
func (o objectRef) label() string {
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

// matchObjectRef returns the candidates ref names exactly, in candidate order.
// A blank reference names nothing: a restored ghost carries empty fields, and
// `"" == ""` once made the first ghost the answer to every empty reference.
func matchObjectRef(cands []objectRef, ref string) []objectRef {
	if strings.TrimSpace(ref) == "" {
		return nil
	}
	var out []objectRef
	for _, c := range cands {
		if slices.Contains(c.forms(), ref) {
			out = append(out, c)
		}
	}
	return out
}

// refKind is what a family's messages say about it.
type refKind struct {
	noun     string // "automation"
	compared string // the forms a not-found says it compared
	listHint string // the command that lists the family, "" for none
}

var (
	automationRefKind = refKind{
		noun:     "automation",
		compared: "config ids, names, config aliases, entity_ids and object ids",
		listHint: "hactl auto ls",
	}
	scriptRefKind = refKind{
		noun:     "script",
		compared: "config keys, script.<key>, entity_ids, object ids and names",
		listHint: "hactl script ls",
	}
	templateRefKind = refKind{
		noun:     "template",
		compared: "unique_ids in the template files, registry unique_ids and entity_ids",
		listHint: "hactl config file template.yaml",
	}
)

// objectResolution is what a resolver compared a reference against, kept so
// a miss — found by the resolver or by the companion's 404 afterwards — is
// reported with the candidates and the sources that could not be read.
type objectResolution struct {
	kind  refKind
	ref   string
	cands []objectRef
	// unread names each source that could not be read, with its error: a
	// not-found made without it is not the confident negative it reads as (H-7).
	unread []string
	// said is the companion's own text for its 404, when it says more than
	// "not found" — where it looked, the valid range of an index (D-330).
	said string
	// route is the companion route that refused, "GET /v1/config/file":
	// a companion failure names the route it failed on (finding #23).
	route string
}

// errObjectRefNotFound is what errors.Is matches a resolver's not-found with.
var errObjectRefNotFound = errors.New("no such object")

// objectRefNotFoundError is a reference that matched nothing.
type objectRefNotFoundError struct {
	msg   string
	cause error
}

func (e *objectRefNotFoundError) Error() string { return e.msg }

func (e *objectRefNotFoundError) Unwrap() []error {
	if e.cause == nil {
		return []error{errObjectRefNotFound}
	}
	return []error{errObjectRefNotFound, e.cause}
}

// notFound is the miss: what was compared, the close spellings, what was not
// read, and where the family is listed. cause (a companion 404, say) is
// wrapped, not printed: its text is the address hactl tried, which reads as a
// statement about the caller's reference. A companion miss keeps the route it
// was refused on beside the companion's message (route, said).
func (r objectResolution) notFound(cause error) error {
	var b strings.Builder
	fmt.Fprintf(&b, "no %s matches %q", r.kind.noun, r.ref)
	if r.kind.compared != "" {
		fmt.Fprintf(&b, " (compared with: %s)", r.kind.compared)
	}
	if near := nearObjectRefs(r.cands, r.ref); len(near) > 0 {
		fmt.Fprintf(&b, "; did you mean %s?", strings.Join(near, ", "))
	}
	if len(r.unread) > 0 {
		fmt.Fprintf(&b, "; not read, so an identifier only it holds was not checked: %s", strings.Join(r.unread, "; "))
	}
	switch {
	case r.said != "" && r.route != "":
		fmt.Fprintf(&b, "; the companion said (%s): %s", r.route, r.said)
	case r.said != "":
		fmt.Fprintf(&b, "; the companion said: %s", r.said)
	}
	if r.kind.listHint != "" {
		fmt.Fprintf(&b, "; list them with: %s", r.kind.listHint)
	}
	return &objectRefNotFoundError{msg: b.String(), cause: cause}
}

// ambiguous is the refusal for a reference that names more than one object.
func (r objectResolution) ambiguous(matches []objectRef) error {
	labels := make([]string, len(matches))
	for i, m := range matches {
		labels[i] = m.label()
	}
	return ambiguousRef(r.kind.noun, r.ref, labels)
}

// The one shape of a miss and of an ambiguous reference (D-389).
//
// An identifier that named nothing used to be reported in five shapes —
// `area %q not found (use 'area ls' …)`, `unknown config entry %q`, `no such
// statistic: %s`, `unknown log ID: %s`, and the objectResolution shape above —
// and only the last carried the `not_found` class (D-383) or a near spelling.
// Every miss in this package is built here now: objectResolution.notFound for a
// family whose candidates are in hand (the near spellings come from them),
// refMiss for one whose are not. TestEveryIdentifierMissUsesTheSharedShape
// fails on a miss worded anywhere else.

// registryResolution is the objectResolution of a registry family — area,
// floor, label, device, entity — whose candidates are an id and a name each.
func registryResolution(noun, family, ref string, n int, idName func(i int) (id, name string)) objectResolution {
	cands := make([]objectRef, 0, n)
	for i := range n {
		id, name := idName(i)
		var names []string
		if name != "" && name != id {
			names = []string{name}
		}
		cands = append(cands, objectRef{Key: id, Names: names})
	}
	return objectResolution{
		kind:  refKind{noun: noun, compared: noun + " ids and names", listHint: "hactl " + family + " ls"},
		ref:   ref,
		cands: cands,
	}
}

// refMiss is a miss in a family whose candidates are not in hand: the shape of
// notFound without the near spellings.
func refMiss(noun, ref, listHint string) error {
	return objectResolution{kind: refKind{noun: noun, listHint: listHint}, ref: ref}.notFound(nil)
}

// errAmbiguousRef is what errors.Is matches an ambiguous reference with.
var errAmbiguousRef = errors.New("ambiguous reference")

// ambiguousRefError is a reference that names more than one object.
type ambiguousRefError struct{ msg string }

func (e *ambiguousRefError) Error() string { return e.msg }

func (e *ambiguousRefError) Unwrap() error { return errAmbiguousRef }

// ambiguousRef is the refusal for a reference that names every one of labels.
func ambiguousRef(noun, ref string, labels []string) error {
	return &ambiguousRefError{msg: fmt.Sprintf("%q names %d %ss: %s — none was picked; pass the canonical id of the one you mean",
		ref, len(labels), noun, strings.Join(labels, "; "))}
}

// nearObjectRefs returns up to three close spellings of ref among the
// candidates' forms, nearest first: an edit distance within max(2, len/4),
// case-folded, or a form that contains the reference. Each is shown as the
// form that was close, with the canonical id beside it when that differs.
func nearObjectRefs(cands []objectRef, ref string) []string {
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
			d := editDistance(r, lf)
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

func quoteIfSpaced(s string) string {
	if strings.ContainsAny(s, " \t") {
		return fmt.Sprintf("%q", s)
	}
	return s
}

// refFamilies maps an entity platform to the hactl family that owns its YAML
// definitions and the verbs that family has.
var refFamilies = map[string]struct {
	cmd   string
	verbs []string
}{
	"automation": {"auto", []string{"show", "cat", "diff", "apply", "delete", "rollback"}},
	"script":     {"script", []string{"show", "cat", "run", "diff", "apply", "delete"}},
	"template":   {"tpl", []string{"cat", "delete"}},
}

// foreignRefError is the refusal for a reference into another family: the
// domain prefix of ref (automation., script.), or the registry row's platform
// when the caller has it. It returns nil when ref is not foreign to own.
func foreignRefError(own refKind, ownPlatform, verb, ref string, row *haapi.EntityRegistryEntry) error {
	platform := ""
	switch {
	case row != nil:
		platform = row.Platform
	default:
		if dom, _, ok := strings.Cut(ref, "."); ok && (dom == "automation" || dom == "script") {
			platform = dom
		}
	}
	if platform == "" || platform == ownPlatform {
		return nil
	}
	fam, ok := refFamilies[platform]
	if !ok || (row != nil && row.ConfigEntryID != "") {
		return fmt.Errorf("%s is not a %s: the entity registry files it under the %s integration (see: hactl ent show %s)",
			ref, own.noun, platform, ref)
	}
	v := verb
	if !slices.Contains(fam.verbs, v) {
		v = fam.verbs[0]
	}
	return fmt.Errorf("%s is not a %s but %s %s: use hactl %s %s %s",
		ref, own.noun, article(platform), platform, fam.cmd, v, ref)
}

func article(noun string) string {
	if noun != "" && strings.ContainsRune("aeiou", rune(noun[0])) {
		return "an"
	}
	return "a"
}

// readRegistry reads the entity registry once.
func readRegistry(ctx context.Context, ws *haapi.WSClient) ([]haapi.EntityRegistryEntry, error) {
	if err := ws.Connect(ctx); err != nil {
		return nil, err
	}
	defer func() { _ = ws.Close() }()
	return ws.EntityRegistryList(ctx)
}

func nonEmpty(in ...string) []string {
	var out []string
	for _, s := range in {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Scripts
// ---------------------------------------------------------------------------

// scriptTarget is a script reference resolved: the config key the companion
// and the traces are keyed by, and the live entity_id the states and services
// are (D-84, D-295). After a rename in the UI the two are different strings.
type scriptTarget struct {
	Key      string
	EntityID string
	// matched is false for a reference no registry row or state names, passed
	// to the companion as typed — a script in scripts.yaml that HA did not
	// load has neither, and the companion is the authority on it.
	matched bool
	// registered reports whether the registry was read and holds EntityID —
	// the row a confirmed delete cleans up afterwards.
	registered bool
	// registryRead is false when the registry could not be read.
	registryRead bool
	res          objectResolution
}

// notFound is the miss for a reference that did not resolve, cause being the
// companion's or HA's own answer.
func (t scriptTarget) notFound(cause error) error { return t.res.notFound(cause) }

// resolveScriptRef turns any identifier hactl prints for a script into its
// config key and entity_id (D-295): the config key, script.<key>, the
// entity_id — also one renamed in the UI — its object id, or its name.
//
// The map is the entity registry, where HA files a YAML script under its
// config key (unique_id) whatever its entity_id became, joined with the
// script states for the friendly_name. A source that cannot be read is
// recorded, not fatal: the key forms still resolve without either, and a
// not-found then says what was not read.
func resolveScriptRef(ctx context.Context, cfg *config.Config, verb, ref string) (scriptTarget, error) {
	res := objectResolution{kind: scriptRefKind, ref: ref}
	client := haapi.New(cfg.URL, cfg.Token)
	states, stErr := fetchScripts(ctx, client)
	if stErr != nil {
		res.unread = append(res.unread, "the script states ("+stErr.Error()+")")
	}
	rows, regErr := readRegistry(ctx, client.WSClient())
	if regErr != nil {
		res.unread = append(res.unread, "the entity registry ("+regErr.Error()+")")
	}
	res.cands = scriptCandidates(rows, states)

	key := normalizeScriptID(ref)
	if key == "" {
		return scriptTarget{res: res}, res.notFound(nil)
	}
	target := scriptTarget{Key: key, EntityID: "script." + key, registryRead: regErr == nil, res: res}
	switch m := matchObjectRef(res.cands, strings.TrimSpace(ref)); len(m) {
	case 1:
		target.Key, target.EntityID, target.matched = m[0].Key, m[0].EntityIDs[0], true
	case 0:
		var row *haapi.EntityRegistryEntry
		if r, ok := findEntityRegistryEntry(rows, ref); ok {
			row = &r
		}
		if err := foreignRefError(scriptRefKind, "script", verb, ref, row); err != nil {
			return scriptTarget{}, err
		}
	default:
		return scriptTarget{}, res.ambiguous(m)
	}
	_, target.registered = findEntityRegistryEntry(rows, target.EntityID)
	return target, nil
}

// scriptCandidates builds one objectRef per script: a registry row of
// platform script (key = its unique_id), or a script state no row covers
// (key = its object id, the D-84 shape when the registry was not read).
func scriptCandidates(rows []haapi.EntityRegistryEntry, states []scriptEntity) []objectRef {
	byEntity := make(map[string]scriptEntity, len(states))
	for _, st := range states {
		byEntity[st.EntityID] = st
	}
	seen := map[string]bool{}
	var out []objectRef
	for _, r := range rows {
		if r.Platform != "script" || r.UniqueID == "" || !strings.HasPrefix(r.EntityID, "script.") {
			continue
		}
		seen[r.EntityID] = true
		out = append(out, objectRef{
			Key:       r.UniqueID,
			EntityIDs: []string{r.EntityID},
			Names: nonEmpty("script."+r.UniqueID, strings.TrimPrefix(r.EntityID, "script."),
				byEntity[r.EntityID].Attributes.FriendlyName, r.Name, r.OrigName),
		})
	}
	for _, st := range states {
		if seen[st.EntityID] {
			continue
		}
		obj := strings.TrimPrefix(st.EntityID, "script.")
		out = append(out, objectRef{
			Key:       obj,
			EntityIDs: []string{st.EntityID},
			Names:     nonEmpty(st.Attributes.FriendlyName),
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// Templates
// ---------------------------------------------------------------------------

// templateTarget is a template reference resolved: the unique_id the
// companion keys template file entries by, and the entities HA registered for
// it.
type templateTarget struct {
	UniqueID  string
	EntityIDs []string
	matched   bool
	res       objectResolution
}

func (t templateTarget) notFound(cause error) error { return t.res.notFound(cause) }

// resolveTemplateRef turns any identifier hactl prints for a template entity
// into the unique_id its file holds (D-296): that unique_id, the registry's
// (prefixed with the block's own unique_id when the block has one), or the
// entity_id.
//
// A UI template helper is a config entry, not a file entry, and is refused
// with the commands that own it; an entity of another integration is refused
// with its integration's name.
func resolveTemplateRef(ctx context.Context, cfg *config.Config, cc *companion.Client, verb, ref string) (templateTarget, error) {
	ref = strings.TrimSpace(ref)
	res := objectResolution{kind: templateRefKind, ref: ref}
	var fileUIDs []string
	listed := false
	if list, err := cc.ListTemplates(ctx); err != nil {
		res.unread = append(res.unread, "the companion's template list ("+err.Error()+")")
	} else {
		listed = true
		for _, t := range list.Templates {
			if t.UniqueID != "" && !slices.Contains(fileUIDs, t.UniqueID) {
				fileUIDs = append(fileUIDs, t.UniqueID)
			}
		}
	}
	rows, regErr := readRegistry(ctx, haapi.NewWSClient(cfg.URL, cfg.Token))
	if regErr != nil {
		res.unread = append(res.unread, "the entity registry ("+regErr.Error()+")")
	}
	res.cands = templateCandidates(fileUIDs, rows)

	if ref == "" {
		return templateTarget{res: res}, res.notFound(nil)
	}
	switch m := matchObjectRef(res.cands, ref); len(m) {
	case 1:
		return templateTarget{UniqueID: m[0].Key, EntityIDs: m[0].EntityIDs, matched: true, res: res}, nil
	case 0:
	default:
		return templateTarget{}, res.ambiguous(m)
	}

	row, isEntity := findEntityRegistryEntry(rows, ref)
	switch {
	case isEntity && row.Platform == "template" && row.ConfigEntryID != "":
		return templateTarget{}, fmt.Errorf("%s is a template helper made in the UI (config entry %s), not an entry in a template file, so tpl does not own it: inspect it with 'hactl config show %s', remove it with 'hactl config delete %s'",
			ref, row.ConfigEntryID, row.ConfigEntryID, row.ConfigEntryID)
	case isEntity && row.Platform == "template":
		forms := templateUIDForms(row.UniqueID)
		if !listed {
			// Without the list, the companion is asked each form the
			// registry's unique_id can stand for, in order.
			for _, f := range forms {
				if _, err := cc.GetTemplate(ctx, f); err == nil {
					return templateTarget{UniqueID: f, EntityIDs: []string{row.EntityID}, matched: true, res: res}, nil
				}
			}
		}
		also := ""
		if len(forms) > 1 {
			also = " or " + orList(forms[1:])
		}
		return templateTarget{}, &objectRefNotFoundError{msg: fmt.Sprintf(
			"no template file holds %s: the entity registry files it under template unique_id %q, and no template entry has the unique_id %q%s; it may be the ghost of a deleted entry (see: hactl ent show %s)",
			ref, row.UniqueID, row.UniqueID, also, ref)}
	case isEntity:
		if err := foreignRefError(templateRefKind, "template", verb, ref, &row); err != nil {
			return templateTarget{}, err
		}
	default:
		if err := foreignRefError(templateRefKind, "template", verb, ref, nil); err != nil {
			return templateTarget{}, err
		}
	}
	return templateTarget{UniqueID: ref, EntityIDs: templateRegistryEntities(rows, ref), res: res}, nil
}

// templateRegistryEntities is the YAML template entities the registry files
// under a unique_id in any of its forms.
func templateRegistryEntities(rows []haapi.EntityRegistryEntry, uid string) []string {
	var out []string
	for _, r := range rows {
		if r.Platform == "template" && r.ConfigEntryID == "" && r.UniqueID != "" && slices.Contains(templateUIDForms(r.UniqueID), uid) {
			out = append(out, r.EntityID)
		}
	}
	return out
}

// templateCandidates builds one objectRef per unique_id in the template
// files, attaching the YAML template registry rows whose unique_id stands for
// it (templateUIDForms).
func templateCandidates(fileUIDs []string, rows []haapi.EntityRegistryEntry) []objectRef {
	out := make([]objectRef, 0, len(fileUIDs))
	for _, uid := range fileUIDs {
		c := objectRef{Key: uid, EntityIDs: templateRegistryEntities(rows, uid)}
		for _, eid := range c.EntityIDs {
			if r, ok := findEntityRegistryEntry(rows, eid); ok {
				c.Names = nonEmpty(append(c.Names, r.UniqueID)...)
			}
		}
		out = append(out, c)
	}
	return out
}

// templateUIDForms returns the unique_ids a template registry row's unique_id
// can stand for in a template file: itself, and each suffix after a '-' — a
// block with a unique_id of its own registers its entities as
// "<block>-<entity>" (D-107; internal/policy matches rules the same way).
func templateUIDForms(uid string) []string {
	forms := []string{uid}
	for i := strings.IndexByte(uid, '-'); i >= 0; i = strings.IndexByte(uid, '-') {
		if uid = uid[i+1:]; uid != "" {
			forms = append(forms, uid)
		}
	}
	return forms
}

func orList(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = fmt.Sprintf("%q", s)
	}
	return strings.Join(q, " or ")
}

// areaMiss, labelMiss, entityRegistryMiss and configEntryMiss are the misses
// of the families more than one command resolves.
func areaMiss(areas []haapi.AreaEntry, ref string) error {
	return registryResolution("area", "area", ref, len(areas), func(i int) (string, string) {
		return areas[i].AreaID, areas[i].Name
	}).notFound(nil)
}

func labelMiss(labels []haapi.LabelEntry, ref string) error {
	return registryResolution("label", "label", ref, len(labels), func(i int) (string, string) {
		return labels[i].LabelID, labels[i].Name
	}).notFound(nil)
}

func entityRegistryMiss(entries []haapi.EntityRegistryEntry, ref string) error {
	r := registryResolution("entity", "ent", ref, len(entries), func(i int) (string, string) {
		return entries[i].EntityID, ""
	})
	r.kind.compared = "entity_ids in the entity registry"
	return r.notFound(nil)
}

func configEntryMiss(entries []configEntry, ref string) error {
	r := objectResolution{
		kind: refKind{noun: "config entry", compared: "entry ids and titles", listHint: "hactl config entries"},
		ref:  ref,
	}
	for _, e := range entries {
		var names []string
		if e.Title != "" {
			names = []string{e.Title}
		}
		r.cands = append(r.cands, objectRef{Key: e.EntryID, Names: names})
	}
	return r.notFound(nil)
}

// entityStateMiss is Home Assistant's 404 for /api/states/<entity_id>: no
// entity by that id has a live state. compared says what was asked — the live
// states, and whatever else the command looked in (history, statistics);
// widen is how the caller could look further, or "".
func entityStateMiss(entityID, compared, widen string, cause error) error {
	hint := fmt.Sprintf("hactl ent ls --pattern '*%s*'", lastIDSegment(entityID))
	if widen != "" {
		hint += ", or " + widen
	}
	return objectResolution{kind: refKind{noun: "entity", compared: compared, listHint: hint}, ref: entityID}.notFound(cause)
}

// companionMiss turns the companion's 404 for a reference into the shared
// miss, carrying the companion's own text, and returns nil for any other
// error: a 403, a 5xx, an unreachable companion, a companion without the route
// (aiohttp's bare 404) are not statements about the reference.
func companionMiss(noun, ref, listHint string, err error) error {
	var se *haapi.HTTPStatusError
	if !errors.As(err, &se) || se.Status != http.StatusNotFound || isBareRouteMiss(err) {
		return nil
	}
	path, _, _ := strings.Cut(se.Path, "?")
	return objectResolution{kind: refKind{noun: noun, listHint: listHint}, ref: ref, said: se.Body, route: strings.TrimSpace(se.Method + " " + path)}.notFound(err)
}

// helperRefError is the companion's refusal of a helper reference as the
// shared shape: its 404 is a miss, and its 409 for a bare id two storage
// domains share ("Helper id 'x' is ambiguous across storage-backed domains:
// a, b. Retry with the full entity_id …", routes/helpers.py) is an ambiguous
// reference naming each entity_id. nil for any other error.
func helperRefError(helperID string, err error) error {
	if miss := companionMiss("helper", helperID, "hactl helper ls", err); miss != nil {
		return miss
	}
	var se *haapi.HTTPStatusError
	if !errors.As(err, &se) || se.Status != http.StatusConflict || !strings.Contains(se.Body, "is ambiguous across") {
		return nil
	}
	_, rest, _ := strings.Cut(se.Body, "domains: ")
	list, _, _ := strings.Cut(rest, ". ")
	var labels []string
	for d := range strings.SplitSeq(list, ",") {
		if d = strings.TrimSpace(d); d != "" {
			labels = append(labels, d+"."+helperID)
		}
	}
	if len(labels) < 2 {
		labels = []string{se.Body}
	}
	return ambiguousRef("helper", helperID, labels)
}

// serviceMiss is a service Home Assistant does not register (GET /api/services
// lists no such domain.service). No hactl command lists services; Home
// Assistant's own UI does.
func serviceMiss(domain, service string) error {
	return objectResolution{
		kind: refKind{
			noun: "service", compared: "the services Home Assistant registers",
			listHint: "Developer Tools → Actions in Home Assistant",
		},
		ref: domain + "." + service,
	}.notFound(nil)
}
