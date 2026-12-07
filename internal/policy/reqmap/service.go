package reqmap

import (
	"errors"
	"slices"
	"sort"
	"strings"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/hemm-ems/hactl/internal/policy/request"
)

// targetKeys are the target selectors of a service call (D-59). They are read
// at the top level of the data — the form Home Assistant's REST API accepts —
// and, as a superset, under a `target` mapping too.
var targetKeys = []string{"entity_id", "device_id", "area_id", "floor_id", "label_id"}

// scriptStartServices are the services of the script domain that start the
// scripts in their target; every other script.<x> but turn_off and reload is
// the per-script service of the script whose config key is <x> (D-84).
var scriptStartServices = map[string]bool{"turn_on": true, "toggle": true}

var scriptNonRunServices = map[string]bool{"turn_off": true, "reload": true}

// homeassistantFanOut are the homeassistant services that call each domain's
// own service of the same name, so each domain in the reach needs it too
// (D-59 as refined, R-2).
var homeassistantFanOut = map[string]bool{"turn_on": true, "turn_off": true, "toggle": true}

// selectors collects the target selectors of service data. A selector given
// both at the top level and under `target` keeps both values.
func selectors(data map[string]any) map[string][]any {
	out := map[string][]any{}
	collect := func(m map[string]any) {
		for _, k := range targetKeys {
			v, ok := m[k]
			if !ok || v == nil {
				continue
			}
			switch t := v.(type) {
			case []any:
				out[k] = append(out[k], t...)
			default:
				out[k] = append(out[k], t)
			}
		}
	}
	collect(data)
	if t, ok := data["target"].(map[string]any); ok {
		collect(t)
	}
	return out
}

// isAll reports whether a value is Home Assistant's `all` (in any case).
func isAll(v any) bool {
	s, ok := v.(string)
	return ok && strings.EqualFold(strings.TrimSpace(s), "all")
}

// reachParams is the extract_from_target question for a set of selectors, or
// nil when only `all` (which is never sent, D-59) or nothing is selected.
func reachParams(sel map[string][]any) map[string]any {
	params := map[string]any{}
	for _, k := range targetKeys {
		var vals []any
		for _, v := range sel[k] {
			if k == "entity_id" && isAll(v) {
				continue
			}
			vals = append(vals, v)
		}
		if len(vals) > 0 {
			params[k] = vals
		}
	}
	if len(params) == 0 {
		return nil
	}
	params["expand_group"] = true
	return params
}

// ReachQuery returns the `extract_from_target` parameters the policy check
// asks Home Assistant for a service call (a REST POST /api/services/… request),
// with `expand_group: true` (D-59); nil when the call names no target, or only
// `entity_id: all`, which is never sent and is classified locally. A request
// that is not a service call, or whose body is not a JSON object, is an error.
func ReachQuery(req request.Request) (map[string]any, error) {
	if req.Transport != request.REST || upper(req.Method) != "POST" {
		return nil, errors.New("not a service call")
	}
	path, _, _ := strings.Cut(req.Path, "?")
	segs, err := checkWholePath(path)
	if err != nil {
		return nil, err
	}
	if len(segs) != 4 || segs[0] != "api" || segs[1] != "services" || segs[2] == "" || segs[3] == "" {
		return nil, errors.New("not a service call")
	}
	data, err := jsonObject(req.Body)
	if err != nil {
		return nil, err
	}
	return reachParams(selectors(data)), nil
}

// liveIndex is the live entity set, by lower-cased id.
type liveIndex struct {
	byLower  map[string]string
	byDomain map[string][]string
	all      []string
}

func newLiveIndex(ids []string) *liveIndex {
	li := &liveIndex{byLower: map[string]string{}, byDomain: map[string][]string{}}
	for _, id := range ids {
		li.byLower[strings.ToLower(id)] = id
		d, _, _ := strings.Cut(id, ".")
		li.byDomain[d] = append(li.byDomain[d], id)
		li.all = append(li.all, id)
	}
	return li
}

// names reports the live entity a string names, matching case-insensitively
// (Home Assistant lower-cases entity ids it validates). A comma-separated list
// names every entity in it.
func (li *liveIndex) names(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if id, ok := li.byLower[strings.ToLower(strings.TrimSpace(part))]; ok {
			out = append(out, id)
		}
	}
	return out
}

// walkData visits every mapping key and every string value of data, at any
// depth (D-73).
func walkData(v any, visit func(string)) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			visit(k)
			walkData(t[k], visit)
		}
	case []any:
		for _, e := range t {
			walkData(e, visit)
		}
	case string:
		visit(t)
	}
}

// mapServiceCall maps POST /api/services/<domain>/<service> (E-1, E-2, D-59,
// D-73):
//
//   - control service:<domain>.<service>, always;
//   - control entity:<e> for the reach: a service is one domain's entity
//     service only if its domain is not `homeassistant` and has live
//     entities; then the reach is Home Assistant's extract_from_target
//     answer restricted to that domain, otherwise the whole answer.
//     `entity_id: all` (any case) is every live entity of the domain, or of
//     every domain. The availability restriction D-59 observed is not
//     applied: an unavailable entity is checked too — a superset;
//   - control entity:<e> for every mapping key and string value of the data,
//     at any depth, that names a live entity;
//   - homeassistant.turn_on|turn_off|toggle: the reach keeps only the
//     entities of a domain that has the service (D-211; Facts.Services, nil
//     = unread: all of them), the target's own ids are not counted again as
//     data, and control service:<d>.<service> is checked for every domain d
//     of the kept reach;
//   - a mapped service (D-184, servicefields.go): what its own fields address
//     by another name — group.set's object_id, recorder.purge_entities'
//     domains and globs, …;
//   - every service that can start a script: control script:<id>/run for
//     every script it starts — <x> itself for script.<x>, the entity
//     registry unique_id of each script entity in the reach otherwise (the
//     config key, D-84); a script entity whose unique_id this invocation did
//     not read is checked as every script's run (kind-wide, an over-deny);
//   - every script and automation the call starts is a Run (D-207): the
//     session checks what its stored config does.
//
// No answer, or an error answer, to the reach question, and a call naming a
// target or data without the live set, is `fail-closed: reach unknown`.
func mapServiceCall(c *call) (mapping, error) {
	domain, service := c.vars["domain"], c.vars["service"]
	svc, err := check(policy.Control, policy.KindService, domain+"."+service, "")
	if err != nil {
		return mapping{}, err
	}
	data, err := jsonObject(c.req.Body)
	if err != nil {
		return mapping{}, err
	}
	cs := &cascade{out: []Check{svc}}
	cs.out = append(cs.out, perScriptRun(domain, service)...)
	var runs []Run
	if domain == "script" && !scriptStartServices[service] && !scriptNonRunServices[service] {
		runs = append(runs, Run{Kind: "script", ID: service})
	}
	sel := selectors(data)
	fields, mapped := lookupService(mappedServices, domain+"."+service)
	if len(sel) == 0 && len(data) == 0 && !mapped {
		// No selector and no entity in the data: the service check alone.
		return mapping{checks: cs.out, runs: runs}, nil
	}

	f := c.fact()
	if f.Live == nil {
		return mapping{}, refuse("reach unknown", "the live entity set was not read in this invocation, so %s.%s's reach cannot be computed", domain, service)
	}
	live := newLiveIndex(f.Live.EntityIDs)
	ids, err := serviceReach(domain, service, sel, live, f.Reach)
	if err != nil {
		return mapping{}, err
	}
	fanOut := domain == "homeassistant" && homeassistantFanOut[service]
	walked := any(data)
	if fanOut {
		// Home Assistant calls <d>.<service> per domain of the target and
		// skips a domain without it (D-211): the target names nothing else.
		ids = affectedBy(ids, service, f.Services)
		walked = withoutTargets(data)
	}
	var named []string
	walkData(walked, func(s string) { named = append(named, live.names(s)...) })
	reached := forwardedTo(append(slices.Clone(ids), named...), f.Live.Members)
	for _, id := range reached {
		cs.add(policy.Control, policy.KindEntity, id, "")
	}
	if mapped {
		// Fields that address entities by another name (D-184).
		cs.service, cs.reached = domain+"."+service, reached
		fields(cs, data, live, f.Registries)
	}
	if fanOut {
		for _, d := range domainsOf(ids) {
			cs.add(policy.Control, policy.KindService, d+"."+service, "")
		}
	}
	if (domain == "script" || domain == "homeassistant") && scriptStartServices[service] {
		cs.addScriptRuns(ids, f.Registries)
	}
	runs = append(runs, startedRuns(domain, service, ids, f)...)
	cs.addTypedControl(reached, f.Live, f.Registries)
	return mapping{checks: cs.out, runs: runs}, cs.err
}

// startedRuns is every script and automation of the reached ids that
// domain.service starts (D-207): script.turn_on|toggle and
// homeassistant.turn_on|toggle start the scripts by their config key (the
// registry unique_id); automation.trigger runs an automation's actions — past
// the conditions unless skip_condition is false, and the conditions are reads
// checked anyway (TestOracleRunsStartWhatTheyName) — by its config id, else
// its entity id.
func startedRuns(domain, service string, ids []string, f *Facts) []Run {
	var runs []Run
	if (domain == "script" || domain == "homeassistant") && scriptStartServices[service] {
		for _, id := range ids {
			if strings.HasPrefix(id, "script.") {
				runs = append(runs, Run{Kind: "script", ID: scriptUniqueID(f.Registries, id), EntityID: id})
			}
		}
	}
	if domain == "automation" && service == "trigger" {
		for _, id := range ids {
			if strings.HasPrefix(id, "automation.") {
				cid := f.Live.AutomationIDs[id]
				if cid == "" {
					cid = id
				}
				runs = append(runs, Run{Kind: "automation", ID: cid, EntityID: id})
			}
		}
	}
	return runs
}

// affectedBy keeps of sorted ids those a homeassistant.<service> fan-out
// changes: an entity of a domain other than `homeassistant` that has
// <domain>.<service> in Home Assistant's service list (D-211, observed: a
// lock, a cover and an alarm panel keep their state under
// homeassistant.turn_off, in a group too). Without the list, every id — a
// superset.
func affectedBy(ids []string, service string, services map[string]map[string]bool) []string {
	if services == nil {
		return ids
	}
	var out []string
	for _, id := range ids {
		d, _, _ := strings.Cut(id, ".")
		if d != "homeassistant" && services[d][service] {
			out = append(out, id)
		}
	}
	return out
}

// withoutTargets is data without its target selectors, at the top level and
// under `target`.
func withoutTargets(data map[string]any) map[string]any {
	out := make(map[string]any, len(data))
	for k, v := range data {
		if slices.Contains(targetKeys, k) {
			continue
		}
		if k == "target" {
			if t, ok := v.(map[string]any); ok {
				v = withoutTargets(t)
			}
		}
		out[k] = v
	}
	return out
}

// forwardedTo is ids and, recursively, every entity a call on one of them is
// forwarded to: the members its live state lists in its `entity_id`
// attribute — a group, a light/switch/cover/fan/lock/media_player group, a
// scene (D-106). Home Assistant's extract_from_target expands only old-style
// `group.*` entities (observed: a light group's members are not in its
// answer, a scene's never are), and the group or scene then calls each
// member itself, so each member needs control as if it were named. In order,
// each id once.
func forwardedTo(ids []string, members map[string][]string) []string {
	seen := map[string]bool{}
	var out []string
	queue := slices.Clone(ids)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
		queue = append(queue, members[id]...)
	}
	return out
}

// helperPlatforms are the helper domains: an entity of one of them whose
// registry platform is the domain itself is that helper (D-107).
var helperPlatforms = map[string]bool{
	"input_boolean": true, "input_number": true, "input_select": true, "input_text": true,
	"input_datetime": true, "input_button": true, "counter": true, "timer": true, "schedule": true,
}

// addTypedControl adds, for every entity a call reaches, a deny-only `control`
// on the typed address the entity is (D-107) — so a deny the owner wrote on
// `automation:prod_*`, `helper:input_boolean/alarm_armed`,
// `template:front_door_lock` or `script:prod_*` also refuses switching it,
// while its grant stays the entity's:
//
//   - automation.<x>: automation:<config id>, the state's `id` attribute; an
//     automation without one has no address and is checked as its entity;
//   - script.<x>: script:<config key>, its registry unique_id (D-84);
//   - an entity of a helper domain whose registry platform is that domain:
//     helper:<domain>/<unique_id>, and helper:<domain>/<object id> too when the
//     two differ (a renamed entity) — the id `helper ls` prints, whichever it
//     is;
//   - an entity whose registry platform is `template`: template:<unique_id>,
//     and every suffix of it after a `-` (a block's own unique_id prefixes its
//     entities' ids in the registry).
//
// Without the registries, a script, helper or template address cannot be read:
// the check is kind-wide (`<kind>:*`, denied by any deny of the kind) — a
// superset, never less.
func (cs *cascade) addTypedControl(ids []string, live *LiveStates, reg *Registries) {
	byID := map[string]haapi.EntityRegistryEntry{}
	if reg != nil {
		for _, e := range reg.Entities {
			byID[e.EntityID] = e
		}
	}
	for _, id := range ids {
		domain, object, _ := strings.Cut(id, ".")
		if domain == "automation" && live != nil {
			if cid := live.AutomationIDs[id]; cid != "" {
				cs.addDenyOnly(policy.KindAutomation, cid)
			}
		}
		if reg == nil {
			cs.addTypedUnread(domain)
			continue
		}
		if row, ok := byID[id]; ok && row.UniqueID != "" {
			cs.addTypedRow(domain, object, row)
		}
	}
}

// addTypedUnread is addTypedControl's superset when the registries were not
// read: the kind of the entity's typed address, deny-only — every kind a
// registry row could have named (a template entity can be of any domain).
func (cs *cascade) addTypedUnread(domain string) {
	switch {
	case domain == "script":
		cs.addKindWideDenyOnly(policy.KindScript)
	case helperPlatforms[domain]:
		cs.addKindWideDenyOnly(policy.KindHelper)
	}
	cs.addKindWideDenyOnly(policy.KindTemplate)
}

// addTypedRow adds the typed address a registry row names.
func (cs *cascade) addTypedRow(domain, object string, row haapi.EntityRegistryEntry) {
	switch {
	case domain == "script":
		cs.addDenyOnly(policy.KindScript, row.UniqueID)
	case helperPlatforms[domain] && row.Platform == domain:
		cs.addDenyOnly(policy.KindHelper, domain+"/"+row.UniqueID)
		if object != row.UniqueID {
			cs.addDenyOnly(policy.KindHelper, domain+"/"+object)
		}
	case row.Platform == "template":
		uid := row.UniqueID
		cs.addDenyOnly(policy.KindTemplate, uid)
		for i := strings.IndexByte(uid, '-'); i >= 0; i = strings.IndexByte(uid, '-') {
			if uid = uid[i+1:]; uid != "" {
				cs.addDenyOnly(policy.KindTemplate, uid)
			}
		}
	}
}

// addDenyOnly adds a deny-only control on <kind>:<id> (D-107).
func (cs *cascade) addDenyOnly(kind policy.Kind, id string) {
	if cs.err != nil {
		return
	}
	ch, err := check(policy.Control, kind, id, "")
	if err != nil {
		cs.err = err
		return
	}
	ch.DenyOnly = true
	cs.out = append(cs.out, ch)
}

// addKindWideDenyOnly adds a deny-only control on every id of kind.
func (cs *cascade) addKindWideDenyOnly(kind policy.Kind) {
	ch := kindWide(policy.Control, kind, "")
	ch.DenyOnly = true
	cs.out = append(cs.out, ch)
}

// serviceReach is the entity set a service call acts on, sorted: `all`
// expanded locally, every other selector from Home Assistant's answer,
// restricted to the service's domain when it is one domain's entity service
// (D-59 as refined, R-1).
func serviceReach(domain, service string, sel map[string][]any, live *liveIndex, answer *Reach) ([]string, error) {
	entityService := domain != "homeassistant" && len(live.byDomain[domain]) > 0
	reach := map[string]bool{}
	pool := live.all
	if entityService {
		pool = live.byDomain[domain]
	}
	if slices.ContainsFunc(sel["entity_id"], isAll) {
		for _, id := range pool {
			reach[id] = true
		}
	}
	if reachParams(sel) != nil {
		switch {
		case answer == nil:
			return nil, refuse("reach unknown", "extract_from_target was not asked for %s.%s's target", domain, service)
		case answer.Err != nil:
			return nil, refuse("reach unknown", "extract_from_target answered with an error: %v", answer.Err)
		}
		for _, id := range answer.EntityIDs {
			if !entityService || strings.HasPrefix(id, domain+".") {
				reach[id] = true
			}
		}
	}
	ids := make([]string, 0, len(reach))
	for id := range reach {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

// domainsOf returns the distinct domains of sorted entity ids, in order.
func domainsOf(ids []string) []string {
	var out []string
	for _, id := range ids {
		d, _, _ := strings.Cut(id, ".")
		if len(out) == 0 || out[len(out)-1] != d {
			out = append(out, d)
		}
	}
	return out
}

// addScriptRuns checks script:<unique_id>/run for every script entity in the
// reach; one whose unique_id this invocation did not read is checked as every
// script's run.
func (cs *cascade) addScriptRuns(ids []string, reg *Registries) {
	for _, id := range ids {
		if !strings.HasPrefix(id, "script.") {
			continue
		}
		uid := scriptUniqueID(reg, id)
		if uid == "" {
			cs.out = append(cs.out, kindWide(policy.Control, policy.KindScript, "run"))
			continue
		}
		cs.add(policy.Control, policy.KindScript, uid, "run")
	}
}

// perScriptRun is script.<x>'s own run check: the per-script service keeps
// the config key after a registry rename, so <x> is the address (D-84).
func perScriptRun(domain, service string) []Check {
	if domain != "script" || scriptStartServices[service] || scriptNonRunServices[service] {
		return nil
	}
	ch, err := check(policy.Control, policy.KindScript, service, "run")
	if err != nil {
		// service already parsed as part of service:<domain>.<service>,
		// whose charset is stricter than a script id's.
		return []Check{kindWide(policy.Control, policy.KindScript, "run")}
	}
	return []Check{ch}
}

// scriptUniqueID is a script entity's registry unique_id — its config key
// (D-84) — or "" when the registries were not read or do not hold it.
func scriptUniqueID(reg *Registries, entityID string) string {
	if reg == nil {
		return ""
	}
	for _, e := range reg.Entities {
		if e.EntityID == entityID {
			return e.UniqueID
		}
	}
	return ""
}
