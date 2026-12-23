package reqmap

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hemm-ems/hactl/internal/policy"
)

// templateEntityDomains are the entity domains a template block declares — the
// companion's _ENTITY_DOMAINS (templates.py). A mapping holding any of them is
// a full block; otherwise it is a bare entity item.
var templateEntityDomains = []string{
	"sensor", "binary_sensor", "number", "select", "button", "image", "weather",
	"light", "switch", "lock", "cover", "fan", "device_tracker", "event",
	"alarm_control_panel", "update", "vacuum",
}

// yamlMapping decodes a YAML (or JSON) body that must be a mapping.
func yamlMapping(body []byte) (map[string]any, error) {
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil, errors.New("body is empty")
	}
	var v any
	if err := yaml.Unmarshal(body, &v); err != nil {
		return nil, fmt.Errorf("body is not YAML: %w", err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("body is a %T, not a mapping", v)
	}
	return m, nil
}

// singleKey returns the one top-level key of a mapping body (a script or a
// helper is created as `<id>: {…}`).
func singleKey(m map[string]any) (string, error) {
	if len(m) != 1 {
		return "", fmt.Errorf("body has %d top-level keys, want exactly one", len(m))
	}
	for k := range m {
		return k, nil
	}
	return "", nil
}

// queryID maps a typed row addressed by ?id=.
func queryID(v policy.Verb, kind policy.Kind, sub string) mapper {
	return func(c *call) (mapping, error) {
		id, err := c.requiredQuery("id")
		if err != nil {
			return mapping{}, err
		}
		ch, err := check(v, kind, id, sub)
		return mapping{checks: []Check{ch}}, err
	}
}

func systemWrite(v policy.Verb, id string) mapper {
	return func(*call) (mapping, error) {
		ch, err := check(v, policy.KindSystem, id, "")
		return mapping{checks: []Check{ch}}, err
	}
}

// mapTemplateCreate: create template:<uid> for every unique_id the body
// declares, as a bare item or a full block. An entity without a unique_id has
// no address: refused while a profile is in effect (D-78).
func mapTemplateCreate(c *call) (mapping, error) {
	m, err := yamlMapping(c.req.Body)
	if err != nil {
		return mapping{}, err
	}
	var items []any
	block := false
	for _, d := range templateEntityDomains {
		v, ok := m[d]
		if !ok {
			continue
		}
		block = true
		list, isList := v.([]any)
		if !isList {
			return mapping{}, fmt.Errorf("block key %q is a %T, not a list", d, v)
		}
		items = append(items, list...)
	}
	if !block {
		items = []any{m}
	}
	var out []Check
	for _, it := range items {
		entity, ok := it.(map[string]any)
		if !ok {
			return mapping{}, refuse("template entity without unique_id", "a template entity item is a %T, not a mapping", it)
		}
		raw, has := entity["unique_id"]
		uid, isStr := raw.(string)
		if !has || !isStr || uid == "" {
			return mapping{}, refuse("template entity without unique_id", "a template entity has no string unique_id, so no template:<uid> rule can name it")
		}
		ch, cerr := check(policy.Create, policy.KindTemplate, uid, "")
		if cerr != nil {
			return mapping{}, cerr
		}
		out = append(out, ch)
	}
	return mapping{checks: out}, nil
}

func mapScriptCreate(c *call) (mapping, error) {
	m, err := yamlMapping(c.req.Body)
	if err != nil {
		return mapping{}, err
	}
	key, err := singleKey(m)
	if err != nil {
		return mapping{}, err
	}
	ch, err := check(policy.Create, policy.KindScript, key, "")
	return mapping{checks: []Check{ch}}, err
}

// automationBodyID is the `id:` of an automation body, which must be a
// non-empty string: an id-less body would leave an automation no deny on
// automation:<id> matches (D-78, R-6).
func automationBodyID(body []byte) (string, error) {
	m, err := yamlMapping(body)
	if err != nil {
		return "", err
	}
	id, ok := m["id"].(string)
	if !ok || id == "" {
		return "", refuse("automation without a config id", "the automation body has no string id:, so no automation:<id> rule can name it")
	}
	return id, nil
}

// mapAutomationPut: edit automation:<id>/config, plus create
// automation:<body id> when the body's id differs — the companion replaces the
// entry verbatim and never compares, so a differing id is a hidden rename
// (E-5, D-78).
func mapAutomationPut(c *call) (mapping, error) {
	id, err := c.requiredQuery("id")
	if err != nil {
		return mapping{}, err
	}
	edit, err := check(policy.Edit, policy.KindAutomation, id, "config")
	if err != nil {
		return mapping{}, err
	}
	bodyID, err := automationBodyID(c.req.Body)
	if err != nil {
		return mapping{}, err
	}
	out := []Check{edit}
	if bodyID != id {
		create, cerr := check(policy.Create, policy.KindAutomation, bodyID, "")
		if cerr != nil {
			return mapping{}, cerr
		}
		out = append(out, create)
	}
	return mapping{checks: out}, nil
}

func mapAutomationCreate(c *call) (mapping, error) {
	id, err := automationBodyID(c.req.Body)
	if err != nil {
		return mapping{}, err
	}
	ch, err := check(policy.Create, policy.KindAutomation, id, "")
	return mapping{checks: []Check{ch}}, err
}

// mapAutomationDelete maps the delete only for a config id a GET verified in
// this invocation (D-72): the companion falls back to the alias and then a
// live entity_id, so an unverified ?id= may name another automation (D-78).
func mapAutomationDelete(c *call) (mapping, error) {
	id, err := c.requiredQuery("id")
	if err != nil {
		return mapping{}, err
	}
	if !c.fact().VerifiedAutomationIDs[id] {
		return mapping{}, refuse("automation config id not verified",
			"no GET /v1/config/automation in this invocation verified %q as a config id; the companion would fall back to an alias or an entity id", id)
	}
	ch, err := check(policy.Delete, policy.KindAutomation, id, "")
	return mapping{checks: []Check{ch}}, err
}

func mapHelperCreate(c *call) (mapping, error) {
	domain, err := c.requiredQuery("domain")
	if err != nil {
		return mapping{}, err
	}
	m, err := yamlMapping(c.req.Body)
	if err != nil {
		return mapping{}, err
	}
	key, err := singleKey(m)
	if err != nil {
		return mapping{}, err
	}
	ch, err := check(policy.Create, policy.KindHelper, domain+"/"+key, "")
	return mapping{checks: []Check{ch}}, err
}

// mapHelperDelete needs the domain the command resolved: a domain-less
// helper delete is unmappable, hence refused. The id must be the bare key: the
// companion also resolves `<domain>.<key>` and a registry entity_id (D-14
// there), which may name another key than the text says, so a dotted id is
// unmappable too — `helper delete` sends the key its GET resolved (D-343). A
// preview (?preview=true) is mapped as the delete it previews: its answer
// says whether that delete would go through, which a profile denying the
// delete must not get to ask.
func mapHelperDelete(c *call) (mapping, error) {
	id, err := c.requiredQuery("id")
	if err != nil {
		return mapping{}, err
	}
	if strings.Contains(id, ".") {
		return mapping{}, fmt.Errorf("id %q is not a bare helper key: the companion resolves it through the entity registry", id)
	}
	domain, err := c.requiredQuery("domain")
	if err != nil {
		return mapping{}, err
	}
	if vs := c.query["preview"]; len(vs) > 1 {
		return mapping{}, fmt.Errorf("query parameter %q is given %d times", "preview", len(vs))
	}
	ch, err := check(policy.Delete, policy.KindHelper, domain+"/"+id, "")
	return mapping{checks: []Check{ch}}, err
}

// mapRefReplace: the body is decoded, and dry_run defaults to true when absent
// (the companion's own default). A dry run writes nothing: its plan is its
// response, which [RefReplaceChecks] maps before the confirmed write relies on
// it (preview parity by construction, D-74). A confirmed run is mapped only
// through a dry run of the same {old, new} checked in this invocation (D-77).
func mapRefReplace(c *call) (mapping, error) {
	var body struct {
		Old    *string `json:"old"`
		New    *string `json:"new"`
		DryRun *bool   `json:"dry_run"`
	}
	if err := json.Unmarshal(c.req.Body, &body); err != nil {
		return mapping{}, fmt.Errorf("body: %w", err)
	}
	if body.Old == nil || body.New == nil {
		return mapping{}, errors.New("body needs both old and new")
	}
	plan := findPlan(c.fact().RefReplacePlans, c.fact().PolicyHash, *body.Old, *body.New)
	if body.DryRun == nil || *body.DryRun {
		m := mapping{fromResponse: true}
		if plan != nil {
			checks, err := RefReplaceChecks(plan.Changes)
			if err != nil {
				return mapping{}, err
			}
			if !c.fact().IndirectUnchecked {
				checks = MergeChecks(checks, RefReplaceIndirectChecks(plan.Changes, *body.New))
			}
			m.checks = checks
		}
		return m, nil
	}
	if plan == nil {
		return mapping{}, refuse("ref/replace without a checked dry run",
			"no dry run of {old %q, new %q} was checked in this invocation", *body.Old, *body.New)
	}
	checks, err := RefReplaceChecks(plan.Changes)
	if err == nil && !c.fact().IndirectUnchecked {
		checks = MergeChecks(checks, RefReplaceIndirectChecks(plan.Changes, *body.New))
	}
	return mapping{checks: checks}, err
}

// mapConfigRm maps DELETE /v1/config/file, config rm's move into the trash
// (D-267). Only the companion knows what a path holds, so the request is
// mapped like ref/replace (D-77): a dry run writes nothing and its answer is
// the plan, and a confirmed move is mapped only through the plan of a dry run
// of the same ?path in this invocation, under the same policy.
func mapConfigRm(c *call) (mapping, error) {
	path, err := c.requiredQuery("path")
	if err != nil {
		return mapping{}, err
	}
	dry := true
	switch vs := c.query["dry_run"]; len(vs) {
	case 0:
	case 1:
		dry = !falseParam(vs[0])
	default:
		return mapping{}, fmt.Errorf("query parameter %q is given %d times", "dry_run", len(vs))
	}
	plan := findConfigRmPlan(c.fact().ConfigRmPlans, c.fact().PolicyHash, path)
	if dry {
		m := mapping{fromResponse: true}
		if plan != nil {
			checks, cerr := ConfigRmChecks(path, plan.Answered, plan.Moved)
			if cerr != nil {
				return mapping{}, cerr
			}
			m.checks = checks
		}
		return m, nil
	}
	if plan == nil {
		return mapping{}, refuse("config rm without a checked dry run",
			"no dry run of path %q was received in this invocation", path)
	}
	checks, err := ConfigRmChecks(path, plan.Answered, plan.Moved)
	return mapping{checks: checks}, err
}

// falseParam is the companion's reading of a boolean query value as false
// (`parse_bool_param`): 0, false, no or off, whatever the case and the
// surrounding space. Anything else, unknown values included, keeps the
// default, which for dry_run is a dry run.
func falseParam(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// findConfigRmPlan returns the latest config rm dry run of path received
// under policyHash.
func findConfigRmPlan(plans []ConfigRmPlan, policyHash, path string) *ConfigRmPlan {
	for i := len(plans) - 1; i >= 0; i-- {
		if plans[i].Path == path && plans[i].PolicyHash == policyHash {
			return &plans[i]
		}
	}
	return nil
}

// ConfigRmChecks is config rm's plan (D-267): delete file:<p> for the path as
// requested, as the companion answered it, and every path in moved — a
// directory's every file and symlink. An empty directory is checked as
// itself. A path the grammar cannot address (a `.`, `..` or `block` segment,
// D-67) is an error, never canonicalised: the caller refuses fail-closed.
// The command plans with the same function over the same answer, so the
// preview and the request layer agree.
func ConfigRmChecks(requested, answered string, moved []string) ([]Check, error) {
	set := newCheckSet()
	for _, p := range append([]string{requested, answered}, moved...) {
		if p == "" {
			continue
		}
		ch, err := check(policy.Delete, policy.KindFile, p, "")
		if err != nil {
			return nil, err
		}
		set.add(ch)
	}
	return set.list(), nil
}

// mapTrashRestore maps POST /v1/config/trash/restore, config trash
// restore's move back out of the trash (D-282). The request names a trash id,
// never a path; only the companion knows what the batch holds. So it is
// mapped like config rm (D-267): a dry run (dry_run absent or true, the
// companion's default) writes nothing and its answer is the plan, and a
// confirmed restore is mapped only through the plan of a dry run of the same
// trash_id in this invocation, under the same policy.
func mapTrashRestore(c *call) (mapping, error) {
	var body struct {
		TrashID *string `json:"trash_id"`
		DryRun  *bool   `json:"dry_run"`
	}
	if err := json.Unmarshal(c.req.Body, &body); err != nil {
		return mapping{}, fmt.Errorf("body: %w", err)
	}
	if body.TrashID == nil {
		return mapping{}, errors.New("body needs a trash_id")
	}
	plan := findTrashRestorePlan(c.fact().TrashRestorePlans, c.fact().PolicyHash, *body.TrashID)
	if body.DryRun == nil || *body.DryRun {
		m := mapping{fromResponse: true}
		if plan != nil {
			checks, err := TrashRestoreChecks(plan.Path, plan.Restored, plan.Recreated)
			if err != nil {
				return mapping{}, err
			}
			m.checks = checks
		}
		return m, nil
	}
	if plan == nil {
		return mapping{}, refuse("config trash restore without a checked dry run",
			"no dry run of trash id %q was received in this invocation", *body.TrashID)
	}
	checks, err := TrashRestoreChecks(plan.Path, plan.Restored, plan.Recreated)
	return mapping{checks: checks}, err
}

// findTrashRestorePlan returns the latest config trash restore dry run of
// trashID received under policyHash.
func findTrashRestorePlan(plans []TrashRestorePlan, policyHash, trashID string) *TrashRestorePlan {
	for i := len(plans) - 1; i >= 0; i-- {
		if plans[i].TrashID == trashID && plans[i].PolicyHash == policyHash {
			return &plans[i]
		}
	}
	return nil
}

// TrashRestoreChecks is config trash restore's plan (D-282): create
// file:<p> for the path the batch goes back to, every path in restored and
// every directory in recreated. A restore writes only what is absent (C-20),
// so it creates, the inverse of config rm's delete. A path the grammar
// cannot address is an error, never canonicalised: the caller refuses
// fail-closed. The command plans with the same function over the same
// answer, so the preview and the request layer agree.
func TrashRestoreChecks(path string, restored, recreated []string) ([]Check, error) {
	set := newCheckSet()
	all := append(append([]string{path}, restored...), recreated...)
	for _, p := range all {
		if p == "" {
			continue
		}
		ch, err := check(policy.Create, policy.KindFile, p, "")
		if err != nil {
			return nil, err
		}
		set.add(ch)
	}
	if len(set.list()) == 0 {
		return nil, errors.New("the restore plan names no path")
	}
	return set.list(), nil
}

// mapConfigBlockRm maps DELETE /v1/config/block, config block-rm's removal of
// one YAML node (D-321). The request names its whole target, so the dry run
// and the confirmed removal map alike: edit file:<path>, and read
// file:<path> because the answer carries the removed bytes.
func mapConfigBlockRm(c *call) (mapping, error) {
	path, err := c.requiredQuery("path")
	if err != nil {
		return mapping{}, err
	}
	if _, err = c.requiredQuery("key"); err != nil {
		return mapping{}, err
	}
	if vs := c.query["dry_run"]; len(vs) > 1 {
		return mapping{}, fmt.Errorf("query parameter %q is given %d times", "dry_run", len(vs))
	}
	checks, err := ConfigBlockRmChecks(path)
	return mapping{checks: checks}, err
}

// ConfigBlockRmChecks is config block-rm's plan (D-321): edit file:<path> and
// a whole read of it. A deny on a block of the file holds the edit
// (changesBelow, D-66). A path the grammar cannot address is an error, never
// canonicalised: the caller refuses fail-closed. The command plans with the
// same function, so the preview and the request layer agree.
func ConfigBlockRmChecks(path string) ([]Check, error) {
	edit, err := check(policy.Edit, policy.KindFile, path, "")
	if err != nil {
		return nil, err
	}
	read, err := check(policy.Read, policy.KindFile, path, "")
	if err != nil {
		return nil, err
	}
	read.Whole = true
	return []Check{edit, read}, nil
}

// mapTrashEmpty maps POST /v1/config/trash/empty, config trash empty's
// deletion for good (D-324). The request names a threshold, never a path;
// only the companion knows what is that old. A dry run (dry_run absent or
// true) writes nothing: it reads every file kind-wide, as the trash listing
// does (D-281), and its answer is the plan. A confirmed deletion is mapped
// only through the latest plan received under the same policy, and only when
// that plan's threshold, raised by the whole seconds since it arrived plus
// one, is no more than the request's: every item that old now was in the plan.
func mapTrashEmpty(c *call) (mapping, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(c.req.Body, &body); err != nil {
		return mapping{}, fmt.Errorf("body: %w", err)
	}
	var unknown []string
	for k := range body {
		if k != "older_than_seconds" && k != "dry_run" {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return mapping{}, fmt.Errorf("body field(s) %s: not ones the companion takes", strings.Join(unknown, ", "))
	}
	raw, ok := body["older_than_seconds"]
	if !ok {
		return mapping{}, errors.New("body needs older_than_seconds")
	}
	older, err := strictNonNegativeInt(raw)
	if err != nil {
		return mapping{}, fmt.Errorf("older_than_seconds: %w", err)
	}
	dry := true
	if rawDry, ok := body["dry_run"]; ok {
		if strings.TrimSpace(string(rawDry)) == "null" {
			return mapping{}, errors.New("dry_run is not a JSON boolean")
		}
		if err = json.Unmarshal(rawDry, &dry); err != nil {
			return mapping{}, fmt.Errorf("dry_run is not a JSON boolean: %w", err)
		}
	}
	if dry {
		return mapping{checks: []Check{kindWide(policy.Read, policy.KindFile, "")}, fromResponse: true}, nil
	}
	f := c.fact()
	plan := findTrashEmptyPlan(f.TrashEmptyPlans, f.PolicyHash, older, f.Now)
	if plan == nil {
		return mapping{}, refuse("config trash empty without a checked dry run",
			"no dry run received in this invocation covers a deletion of what is %d seconds old", older)
	}
	checks, err := TrashEmptyChecks(plan.Batches, plan.Records)
	return mapping{checks: checks}, err
}

// strictNonNegativeInt reads a JSON integer >= 0 the way the companion does:
// a bool, a float, a string or a negative number is refused.
func strictNonNegativeInt(raw json.RawMessage) (int64, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || strings.ContainsAny(s, ".eE") {
		return 0, errors.New("not a JSON integer")
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, errors.New("not a JSON integer")
	}
	if n < 0 {
		return 0, errors.New("negative")
	}
	return n, nil
}

// TrashEmptyHeadroom is the seconds a confirmed empty's threshold must exceed
// its plan's beyond the whole seconds since the plan arrived (D-324): the
// companion ages in whole seconds, so one second absorbs its rounding.
const TrashEmptyHeadroom = 1

// findTrashEmptyPlan returns the latest config trash empty dry run received
// under policyHash when it covers a deletion at threshold older at now: its
// own threshold plus the whole seconds since it arrived, rounded up, plus
// TrashEmptyHeadroom, is no more than older. An earlier dry run is never
// reached past the latest, and a zero now covers nothing.
func findTrashEmptyPlan(plans []TrashEmptyPlan, policyHash string, older int64, now time.Time) *TrashEmptyPlan {
	if now.IsZero() {
		return nil
	}
	for i := len(plans) - 1; i >= 0; i-- {
		p := &plans[i]
		if p.PolicyHash != policyHash {
			continue
		}
		if p.At.IsZero() {
			return nil
		}
		elapsed := max(now.Sub(p.At), 0)
		secs := int64((elapsed + time.Second - 1) / time.Second)
		if p.OlderThan+secs+TrashEmptyHeadroom <= older {
			return p
		}
		return nil
	}
	return nil
}

// TrashEmptyChecks is config trash empty's plan (D-324): per batch, delete
// file:<trash> and file:<trash>.manifest.json, and file:<path> when the batch
// names its original path; per record, delete file:<record>; and, kind-wide,
// read file:*, as the dry run's answer names original paths (D-281). A path
// the grammar cannot address is an error, never canonicalised: the caller
// refuses fail-closed. The command plans with the same function over the same
// answer, so the preview and the request layer agree.
func TrashEmptyChecks(batches []TrashEmptyBatch, records []string) ([]Check, error) {
	set := newCheckSet()
	var paths []string
	for _, b := range batches {
		if b.Trash == "" {
			return nil, errors.New("a batch of the plan names no trash directory")
		}
		paths = append(paths, b.Trash, b.Trash+".manifest.json")
		if b.Path != "" {
			paths = append(paths, b.Path)
		}
	}
	paths = append(paths, records...)
	for _, p := range paths {
		ch, err := check(policy.Delete, policy.KindFile, p, "")
		if err != nil {
			return nil, err
		}
		set.add(ch)
	}
	set.add(kindWide(policy.Read, policy.KindFile, ""))
	return set.list(), nil
}

// findPlan returns the latest plan of {oldVal, newVal} checked under the
// loaded policy's hash; a plan checked under another policy is no plan
// (D-72, R-7).
func findPlan(plans []RefReplacePlan, policyHash, oldVal, newVal string) *RefReplacePlan {
	for i := len(plans) - 1; i >= 0; i-- {
		if plans[i].Old == oldVal && plans[i].New == newVal && plans[i].PolicyHash == policyHash {
			return &plans[i]
		}
	}
	return nil
}

// RefReplaceChecks maps a ref/replace plan: edit file:<location> for every
// distinct location (E-7), plus, for each change whose owner the caller
// resolved, edit <kind>:<id>/config — and when the change rewrites the
// owner's own id, a rename (E-5): edit the old address and create the new
// (D-77, R-3).
func RefReplaceChecks(changes []PlanChange) ([]Check, error) {
	set := newCheckSet()
	for _, ch := range changes {
		f, err := check(policy.Edit, policy.KindFile, ch.Location, "")
		if err != nil {
			return nil, err
		}
		set.add(f)
		if ch.Owner == nil {
			continue
		}
		switch ch.Owner.Kind {
		case policy.KindAutomation, policy.KindScript, policy.KindTemplate:
		default:
			return nil, fmt.Errorf("a change's typed owner is a %s, not an automation, script or template", ch.Owner.Kind)
		}
		edit, err := check(policy.Edit, ch.Owner.Kind, ch.Owner.ID, "config")
		if err != nil {
			return nil, err
		}
		set.add(edit)
		if ch.Owner.NewID != "" && ch.Owner.NewID != ch.Owner.ID {
			create, cerr := check(policy.Create, ch.Owner.Kind, ch.Owner.NewID, "")
			if cerr != nil {
				return nil, cerr
			}
			set.add(create)
		}
	}
	return set.list(), nil
}

// RefReplaceIndirectChecks is what a rewrite makes the automations, scripts and
// template entities it lies in do (W-1): when new names an entity and any
// change lies inside a typed entry, control on that entity — whether the
// change sits in an action or a trigger cannot be told from the plan, so the
// stricter verb is checked (an over-deny, never an under-deny).
func RefReplaceIndirectChecks(changes []PlanChange, newVal string) []Check {
	typed := false
	for _, ch := range changes {
		if ch.Owner != nil {
			typed = true
			break
		}
	}
	d, o, ok := strings.Cut(newVal, ".")
	if !typed || !ok || d == "" || o == "" {
		return nil
	}
	c, err := check(policy.Control, policy.KindEntity, newVal, "")
	if err != nil {
		return nil
	}
	return []Check{c}
}

// LocationsOutsidePlan returns the locations a confirmed ref/replace wrote that
// its checked dry run did not list, sorted and de-duplicated. A non-empty
// answer is reported after the fact (D-77): exit 1, rule `fail-closed: written
// outside the checked plan`.
func LocationsOutsidePlan(checked, written []PlanChange) []string {
	in := map[string]bool{}
	for _, c := range checked {
		in[c.Location] = true
	}
	seen := map[string]bool{}
	var out []string
	for _, w := range written {
		if !in[w.Location] && !seen[w.Location] {
			seen[w.Location] = true
			out = append(out, w.Location)
		}
	}
	sort.Strings(out)
	return out
}

// typedFileKinds are the resources a config file can define besides itself.
var typedFileKinds = []policy.Kind{policy.KindAutomation, policy.KindScript, policy.KindTemplate, policy.KindHelper}

// ConfigSplitChecks is config split's plan (D-408): edit file:<path> and a
// whole read of it, create file:<to>, and a kind-wide read of what the moved
// text, which the answer carries, may define. No typed write is checked: the
// companion proves that no loaded value changes (its C-25).
func ConfigSplitChecks(path, to string) ([]Check, error) {
	checks, err := ConfigBlockRmChecks(path)
	if err != nil {
		return nil, err
	}
	create, err := check(policy.Create, policy.KindFile, to, "")
	if err != nil {
		return nil, err
	}
	checks = append(checks, create)
	for _, k := range typedFileKinds {
		checks = append(checks, kindWide(policy.Read, k, ""))
	}
	return checks, nil
}

// ConfigWriteChecks is the plan of config write and config restore (D-408):
// edit file:<path>, or create when the file must not exist, and a whole read
// of it, since the preview is a diff. A whole-file write can change, add or
// remove any automation, script, template entity or helper, directly or by
// naming another file, so it needs every verb that applies on every one:
// a deny on a single automation refuses it, and the typed commands remain.
func ConfigWriteChecks(path string, isNew bool) ([]Check, error) {
	checks, err := ConfigBlockRmChecks(path)
	if err != nil {
		return nil, err
	}
	if isNew {
		checks[0].Verb = policy.Create
	}
	for _, k := range typedFileKinds {
		for _, v := range []policy.Verb{policy.Read, policy.Create, policy.Delete} {
			checks = append(checks, kindWide(v, k, ""))
		}
		if k != policy.KindHelper { // no policy rule edits a helper (applicability.go)
			checks = append(checks, kindWide(policy.Edit, k, "config"))
		}
	}
	return checks, nil
}

// noFileBase is the base_sha256 of a file that must not exist.
const noFileBase = "none"

// mapConfigWrite maps PUT /v1/config/file. The request names its whole
// target, so the dry run and the write map alike, but a write without
// base_sha256 is refused: nothing says which text was previewed.
func mapConfigWrite(c *call) (mapping, error) {
	path, err := c.requiredQuery("path")
	if err != nil {
		return mapping{}, err
	}
	for _, name := range []string{"dry_run", "base_sha256"} {
		if vs := c.query[name]; len(vs) > 1 {
			return mapping{}, fmt.Errorf("query parameter %q is given %d times", name, len(vs))
		}
	}
	base := c.query.Get("base_sha256")
	if falseParam(c.query.Get("dry_run")) && base == "" {
		return mapping{}, errors.New("a whole-file write needs the base_sha256 its dry run answered")
	}
	checks, err := ConfigWriteChecks(path, base == noFileBase)
	return mapping{checks: checks}, err
}

// configWriteBody is the JSON body of the split and the backup restore.
type configWriteBody struct {
	Path   string  `json:"path"`
	Key    *string `json:"key"`
	To     *string `json:"to"`
	Backup *string `json:"backup"`
	Base   string  `json:"base_sha256"`
	DryRun *bool   `json:"dry_run"`
}

func decodeConfigWrite(c *call) (configWriteBody, error) {
	var body configWriteBody
	dec := json.NewDecoder(bytes.NewReader(c.req.Body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return body, fmt.Errorf("body: %w", err)
	}
	if body.Path == "" {
		return body, errors.New("body needs a path")
	}
	if body.DryRun != nil && !*body.DryRun && body.Base == "" {
		return body, errors.New("a confirmed request needs the base_sha256 its dry run answered")
	}
	return body, nil
}

// mapConfigSplit maps POST /v1/config/split, dry run and split alike. The
// request must name the new file: the companion's default is not in it.
func mapConfigSplit(c *call) (mapping, error) {
	body, err := decodeConfigWrite(c)
	if err != nil {
		return mapping{}, err
	}
	if body.Key == nil || body.To == nil || body.Backup != nil {
		return mapping{}, errors.New("body needs path, key and to")
	}
	checks, err := ConfigSplitChecks(body.Path, *body.To)
	return mapping{checks: checks}, err
}

// mapConfigRestore maps POST /v1/config/backups/restore as the whole-file
// write it is.
func mapConfigRestore(c *call) (mapping, error) {
	body, err := decodeConfigWrite(c)
	if err != nil {
		return mapping{}, err
	}
	if body.Backup == nil || body.Key != nil || body.To != nil {
		return mapping{}, errors.New("body needs path and backup")
	}
	checks, err := ConfigWriteChecks(body.Path, body.Base == noFileBase)
	return mapping{checks: checks}, err
}
