package resolve

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/haapi"
)

// State is one live state as a resolver compares it: the identifiers a state
// carries, and whether HA restored it without its config.
type State struct {
	EntityID string
	// ConfigID is attributes.id — an automation's config id. Scripts carry none.
	ConfigID string
	// Name is attributes.friendly_name.
	Name string
	// Restored is attributes.restored: a ghost HA restored from its state
	// store although no config defines it any more.
	Restored bool
}

// Live reads the live states of one domain ("automation", "script") for a
// resolver. The command layer implements it over the invocation's REST
// client, so the states are read and decoded exactly as its listings read them
// (H-21: filter to the domain, then decode), and a payload a listing refuses
// the resolver refuses with the same words.
type Live interface {
	States(ctx context.Context, domain string) ([]State, error)
}

// Resolver turns a reference into the object it names, for every family,
// over the clients one invocation already holds: the REST client (its
// WebSocket reads the entity registry), the companion (the template files),
// and the live states. It builds no client from the configuration; its one
// connection is the WebSocket the REST client opens for each registry read
// (rest.WSClient(), connected and closed per read, as every call site did).
type Resolver struct {
	rest *haapi.Client
	cc   *companion.Client
	live Live
}

// New is the resolver over an invocation's clients. cc may be nil for a
// caller that resolves no template reference.
func New(rest *haapi.Client, cc *companion.Client, live Live) *Resolver {
	return &Resolver{rest: rest, cc: cc, live: live}
}

// Target is a reference resolved, the same shape for every family.
type Target struct {
	// Key is the canonical id: the automation's config id, the script's config
	// key, the template's unique_id in its file.
	Key string
	// EntityIDs are the entities HA registered for it, the primary one first.
	EntityIDs []string
	// Matched is false for a reference no source names, passed on as typed —
	// an object in a YAML file HA did not load has no state and no registry
	// row, and the companion is the authority on it.
	Matched bool
	// Restored reports that the automation's state is a restored ghost.
	Restored bool
	// Registered reports whether the registry was read and holds the script's
	// entity_id — the row a confirmed delete cleans up afterwards.
	Registered bool
	// RegistryRead is false when the entity registry could not be read.
	RegistryRead bool

	res Resolution
}

// EntityID is the target's primary entity_id, "" when it has none.
func (t Target) EntityID() string {
	if len(t.EntityIDs) == 0 {
		return ""
	}
	return t.EntityIDs[0]
}

// NotFound is the miss for a reference that did not resolve, cause being the
// companion's or HA's own answer.
func (t Target) NotFound(cause error) error { return t.res.NotFound(cause) }

// ---------------------------------------------------------------------------
// Automations
// ---------------------------------------------------------------------------

// AutomationRef resolves a config id, entity object id, full entity_id, or
// alias reference to the live automation (D-1, D-297, D-298). HA derives
// entity_id from alias (not the config id), so a caller working from `hactl
// auto` output may only have the display identifier — which could be the alias
// itself (HA exposes it as attributes.friendly_name verbatim), the config id
// (`cat`/`diff`/`apply`), or the entity object id (`ls`).
//
// The answer is three-valued, and that is load-bearing (INVARIANT H-7, SPEC
// §2a). "No live automation matches" is a Target that is not Matched and a nil
// error; "hactl could not read the instance" is a non-nil error, never a bare
// miss. The resolver once discarded the fetch error and answered a miss for
// both, so on an instance whose /api/states could not be read EVERY automation
// reference resolved as unknown with no error shown anywhere. An unavailable
// source rendering as a confident negative answer is precisely what H-7
// forbids, so every caller must let this error out.
//
// verb is the command a reference into another family is pointed at.
func (r *Resolver) AutomationRef(ctx context.Context, verb, ref string) (Target, error) {
	// A blank reference matches nothing, and saying so here is not redundant
	// with the H-22 argument contract: a restored ghost legitimately carries
	// an empty config id and an empty friendly_name, and `"" == ""` made the
	// first such ghost the answer to every empty reference. `auto delete ''`
	// planned the deletion of a real automation nobody had named. The contract
	// refuses the empty string at the CLI boundary; this refuses it at the
	// site where the wrong match was made.
	if strings.TrimSpace(ref) == "" {
		return Target{}, nil
	}
	autos, err := r.live.States(ctx, "automation")
	if err != nil {
		return Target{}, err
	}
	res := Resolution{Kind: AutomationKind, Ref: ref, Cands: automationCandidates(autos)}
	switch m := match(res.Cands, ref); len(m) {
	case 1:
		return automationTarget(autos, m[0]), nil
	case 0:
	default:
		// Two automations answer to this reference (one's alias is the
		// other's object id, say). The first in state order used to win, so
		// `auto delete` could plan the deletion of the one nobody meant
		// (D-298).
		return Target{}, res.Ambiguous(m)
	}

	// The config alias after a rename in the UI (D-297, #208): the state shows
	// only the new name, but the registry keeps the alias as the entity's
	// original_name. Read only on a miss, so a hit costs what it always did.
	// An unreadable registry leaves the miss a miss; the callers that report
	// one say so through AutomationNotFound.
	var row *haapi.EntityRegistryEntry
	if rows, regErr := r.readRegistry(ctx); regErr == nil {
		res.Cands = automationRegistryCandidates(rows)
		switch m := match(res.Cands, ref); len(m) {
		case 0:
		case 1:
			return automationTarget(autos, m[0]), nil
		default:
			return Target{}, res.Ambiguous(m)
		}
		if e, ok := registryRow(rows, ref); ok {
			row = &e
		}
	}
	return Target{}, foreignRefError(AutomationKind, "automation", verb, ref, row)
}

// AutomationNotFound is the not-found for a reference AutomationRef did not
// match (D-297, D-298): what was compared, the close spellings, and the
// registry when it could not be read. It re-reads both sources — a miss is the
// rare path, and the resolver's three-valued answer stays what every caller
// already handles.
func (r *Resolver) AutomationNotFound(ctx context.Context, ref string, cause error) error {
	res := Resolution{Kind: AutomationKind, Ref: ref}
	if autos, err := r.live.States(ctx, "automation"); err != nil {
		res.Unread = append(res.Unread, "the automation states ("+err.Error()+")")
	} else {
		res.Cands = automationCandidates(autos)
	}
	if rows, err := r.readRegistry(ctx); err != nil {
		res.Unread = append(res.Unread, "the entity registry, which holds the config alias after a rename ("+err.Error()+")")
	} else {
		res.Cands = append(res.Cands, automationRegistryCandidates(rows)...)
	}
	return res.NotFound(cause)
}

// automationCandidates is one Ref per automation state: the config id, the
// entity_id, its object id and the name (friendly_name).
func automationCandidates(autos []State) []Ref {
	out := make([]Ref, 0, len(autos))
	for _, a := range autos {
		out = append(out, Ref{
			Key:       a.ConfigID,
			EntityIDs: []string{a.EntityID},
			Names:     nonEmpty(strings.TrimPrefix(a.EntityID, "automation."), a.Name),
		})
	}
	return out
}

// automationRegistryCandidates is one Ref per automation registry row,
// carrying the names a state does not show: the original_name (the config
// alias, also after a rename in the UI) and the registry name.
func automationRegistryCandidates(rows []haapi.EntityRegistryEntry) []Ref {
	var out []Ref
	for _, r := range rows {
		if r.Platform != "automation" {
			continue
		}
		out = append(out, Ref{Key: r.UniqueID, EntityIDs: []string{r.EntityID}, Names: nonEmpty(r.OrigName, r.Name)})
	}
	return out
}

// automationTarget is the target m names: its state, or — when HA holds no
// state for it — what the registry row says.
func automationTarget(autos []State, m Ref) Target {
	for _, a := range autos {
		if a.EntityID == m.EntityIDs[0] {
			return Target{Key: a.ConfigID, EntityIDs: []string{a.EntityID}, Matched: true, Restored: a.Restored}
		}
	}
	return Target{Key: m.Key, EntityIDs: []string{m.EntityIDs[0]}, Matched: true}
}

// ---------------------------------------------------------------------------
// Scripts
// ---------------------------------------------------------------------------

// ScriptKey is a script reference with the `script.` prefix and surrounding
// space taken off: the config key a key-form reference names.
func ScriptKey(ref string) string {
	return strings.TrimPrefix(strings.TrimSpace(ref), "script.")
}

// ScriptRef turns any identifier hactl prints for a script into its config
// key and entity_id (D-84, D-295): the config key, script.<key>, the entity_id
// — also one renamed in the UI — its object id, or its name. After a rename in
// the UI the key and the entity_id are different strings; the companion and
// the traces are keyed by the first, the states and services by the second.
//
// The map is the entity registry, where HA files a YAML script under its
// config key (unique_id) whatever its entity_id became, joined with the
// script states for the friendly_name. A source that cannot be read is
// recorded, not fatal: the key forms still resolve without either, and a
// not-found then says what was not read.
//
// A reference no source names is passed on as typed (Matched false): a script
// in scripts.yaml that HA did not load has neither a row nor a state.
func (r *Resolver) ScriptRef(ctx context.Context, verb, ref string) (Target, error) {
	res := Resolution{Kind: ScriptKind, Ref: ref}
	states, stErr := r.live.States(ctx, "script")
	if stErr != nil {
		res.Unread = append(res.Unread, "the script states ("+stErr.Error()+")")
	}
	rows, regErr := r.readRegistry(ctx)
	if regErr != nil {
		res.Unread = append(res.Unread, "the entity registry ("+regErr.Error()+")")
	}
	res.Cands = scriptCandidates(rows, states)

	key := ScriptKey(ref)
	if key == "" {
		return Target{res: res}, res.NotFound(nil)
	}
	target := Target{Key: key, EntityIDs: []string{"script." + key}, RegistryRead: regErr == nil, res: res}
	switch m := match(res.Cands, strings.TrimSpace(ref)); len(m) {
	case 1:
		target.Key, target.EntityIDs, target.Matched = m[0].Key, []string{m[0].EntityIDs[0]}, true
	case 0:
		var row *haapi.EntityRegistryEntry
		if e, ok := registryRow(rows, ref); ok {
			row = &e
		}
		if err := foreignRefError(ScriptKind, "script", verb, ref, row); err != nil {
			return Target{}, err
		}
	default:
		return Target{}, res.Ambiguous(m)
	}
	_, target.Registered = registryRow(rows, target.EntityID())
	return target, nil
}

// ScriptKeys maps each script's entity_id to its config key — the key HA files
// its traces under (script.<key>) — through the same registry join ScriptRef
// resolves with. A script the registry does not hold, or every script when the
// registry was not read, keeps its object id: the two agree until the
// entity_id is renamed in the UI.
func ScriptKeys(rows []haapi.EntityRegistryEntry, states []State) map[string]string {
	cands := scriptCandidates(rows, states)
	keys := make(map[string]string, len(cands))
	for _, c := range cands {
		keys[c.EntityIDs[0]] = c.Key
	}
	return keys
}

// scriptCandidates builds one Ref per script: a registry row of platform
// script (key = its unique_id), or a script state no row covers (key = its
// object id, the D-84 shape when the registry was not read).
func scriptCandidates(rows []haapi.EntityRegistryEntry, states []State) []Ref {
	byEntity := make(map[string]State, len(states))
	for _, st := range states {
		byEntity[st.EntityID] = st
	}
	seen := map[string]bool{}
	var out []Ref
	for _, r := range rows {
		if r.Platform != "script" || r.UniqueID == "" || !strings.HasPrefix(r.EntityID, "script.") {
			continue
		}
		seen[r.EntityID] = true
		out = append(out, Ref{
			Key:       r.UniqueID,
			EntityIDs: []string{r.EntityID},
			Names: nonEmpty("script."+r.UniqueID, strings.TrimPrefix(r.EntityID, "script."),
				byEntity[r.EntityID].Name, r.Name, r.OrigName),
		})
	}
	for _, st := range states {
		if seen[st.EntityID] {
			continue
		}
		obj := strings.TrimPrefix(st.EntityID, "script.")
		out = append(out, Ref{
			Key:       obj,
			EntityIDs: []string{st.EntityID},
			Names:     nonEmpty(st.Name),
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// Templates
// ---------------------------------------------------------------------------

// errNoCompanion is TemplateRef without the companion that holds the files.
// No command reaches it today (both tpl call sites connect the companion
// first); it stays so that New's "cc may be nil" is an error for a template
// reference rather than a nil dereference.
var errNoCompanion = errors.New("resolving a template reference needs the companion, and this resolver has none")

// TemplateRef turns any identifier hactl prints for a template entity into
// the unique_id its file holds (D-296): that unique_id, the registry's
// (prefixed with the block's own unique_id when the block has one), or the
// entity_id.
//
// A UI template helper is a config entry, not a file entry, and is refused
// with the commands that own it; an entity of another integration is refused
// with its integration's name.
func (r *Resolver) TemplateRef(ctx context.Context, verb, ref string) (Target, error) {
	if r.cc == nil {
		return Target{}, errNoCompanion
	}
	ref = strings.TrimSpace(ref)
	res := Resolution{Kind: TemplateKind, Ref: ref}
	var fileUIDs []string
	listed := false
	if list, err := r.cc.ListTemplates(ctx); err != nil {
		res.Unread = append(res.Unread, "the companion's template list ("+err.Error()+")")
	} else {
		listed = true
		for _, t := range list.Templates {
			if t.UniqueID != "" && !slices.Contains(fileUIDs, t.UniqueID) {
				fileUIDs = append(fileUIDs, t.UniqueID)
			}
		}
	}
	rows, regErr := r.readRegistry(ctx)
	if regErr != nil {
		res.Unread = append(res.Unread, "the entity registry ("+regErr.Error()+")")
	}
	res.Cands = templateCandidates(fileUIDs, rows)

	if ref == "" {
		return Target{res: res}, res.NotFound(nil)
	}
	switch m := match(res.Cands, ref); len(m) {
	case 1:
		return Target{Key: m[0].Key, EntityIDs: m[0].EntityIDs, Matched: true, res: res}, nil
	case 0:
	default:
		return Target{}, res.Ambiguous(m)
	}

	row, isEntity := registryRow(rows, ref)
	switch {
	case isEntity && row.Platform == "template" && row.ConfigEntryID != "":
		return Target{}, fmt.Errorf("%s is a template helper made in the UI (config entry %s), not an entry in a template file, so tpl does not own it: inspect it with 'hactl config show %s', remove it with 'hactl config delete %s'",
			ref, row.ConfigEntryID, row.ConfigEntryID, row.ConfigEntryID)
	case isEntity && row.Platform == "template":
		forms := templateUIDForms(row.UniqueID)
		if !listed {
			// Without the list, the companion is asked each form the
			// registry's unique_id can stand for, in order.
			for _, f := range forms {
				if _, err := r.cc.GetTemplate(ctx, f); err == nil {
					return Target{Key: f, EntityIDs: []string{row.EntityID}, Matched: true, res: res}, nil
				}
			}
		}
		also := ""
		if len(forms) > 1 {
			also = " or " + orList(forms[1:])
		}
		return Target{}, &notFoundError{msg: fmt.Sprintf(
			"no template file holds %s: the entity registry files it under template unique_id %q, and no template entry has the unique_id %q%s; it may be the ghost of a deleted entry (see: hactl ent show %s)",
			ref, row.UniqueID, row.UniqueID, also, ref)}
	case isEntity:
		if err := foreignRefError(TemplateKind, "template", verb, ref, &row); err != nil {
			return Target{}, err
		}
	default:
		if err := foreignRefError(TemplateKind, "template", verb, ref, nil); err != nil {
			return Target{}, err
		}
	}
	return Target{Key: ref, EntityIDs: templateRegistryEntities(rows, ref), res: res}, nil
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

// templateCandidates builds one Ref per unique_id in the template files,
// attaching the YAML template registry rows whose unique_id stands for it
// (templateUIDForms).
func templateCandidates(fileUIDs []string, rows []haapi.EntityRegistryEntry) []Ref {
	out := make([]Ref, 0, len(fileUIDs))
	for _, uid := range fileUIDs {
		c := Ref{Key: uid, EntityIDs: templateRegistryEntities(rows, uid)}
		for _, eid := range c.EntityIDs {
			if r, ok := registryRow(rows, eid); ok {
				c.Names = nonEmpty(append(c.Names, r.UniqueID)...)
			}
		}
		out = append(out, c)
	}
	return out
}

// TemplateFileKey is the unique_id in the template file a template registry
// row's unique_id stands for (templateUIDForms, D-107), the first form the file
// holds: what `tpl cat` resolves the row's entity to. ok is false when the file
// holds none of them — the entity is defined somewhere the companion's template
// file is not (D-399).
func TemplateFileKey(registryUID string, fileUIDs []string) (string, bool) {
	if registryUID == "" {
		return "", false
	}
	for _, f := range templateUIDForms(registryUID) {
		if slices.Contains(fileUIDs, f) {
			return f, true
		}
	}
	return "", false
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

// ---------------------------------------------------------------------------
// Another family's reference
// ---------------------------------------------------------------------------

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
func foreignRefError(own Kind, ownPlatform, verb, ref string, row *haapi.EntityRegistryEntry) error {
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
			ref, own.Noun, platform, ref)
	}
	v := verb
	if !slices.Contains(fam.verbs, v) {
		v = fam.verbs[0]
	}
	return fmt.Errorf("%s is not a %s but %s %s: use hactl %s %s %s",
		ref, own.Noun, article(platform), platform, fam.cmd, v, ref)
}

func article(noun string) string {
	if noun != "" && strings.ContainsRune("aeiou", rune(noun[0])) {
		return "an"
	}
	return "a"
}

// registryRow is the registry's row for entityID.
func registryRow(rows []haapi.EntityRegistryEntry, entityID string) (haapi.EntityRegistryEntry, bool) {
	for _, e := range rows {
		if e.EntityID == entityID {
			return e, true
		}
	}
	return haapi.EntityRegistryEntry{}, false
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

func orList(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = fmt.Sprintf("%q", s)
	}
	return strings.Join(q, " or ")
}

// readRegistry reads the entity registry once, over the REST client's
// WebSocket.
func (r *Resolver) readRegistry(ctx context.Context) ([]haapi.EntityRegistryEntry, error) {
	ws := r.rest.WSClient()
	if err := ws.Connect(ctx); err != nil {
		return nil, err
	}
	defer func() { _ = ws.Close() }()
	return ws.EntityRegistryList(ctx)
}
