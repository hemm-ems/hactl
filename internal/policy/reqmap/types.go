package reqmap

import (
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/hemm-ems/hactl/internal/policy"
)

// Transport is the family a request belongs to. It decides which rows can name
// it: a companion request is matched by its logical route only, never as an HA
// REST path, even though under Ingress both ride the same HTTP transport
// (D-74).
type Transport string

// The three request families hactl sends.
const (
	// WS is a Home Assistant websocket message.
	WS Transport = "ws"
	// REST is a Home Assistant HTTP API request (haapi.Client).
	REST Transport = "rest"
	// Companion is a companion add-on request (companion.Client), by logical
	// route.
	Companion Transport = "companion"
)

// Request is one outgoing request, as it will be sent.
type Request struct {
	// Transport selects the row family.
	Transport Transport

	// Type is the websocket message type (WS only).
	Type string
	// Params is the websocket message without `type` and `id` (WS only).
	Params map[string]any

	// Method is the HTTP method (REST and Companion), in any case.
	Method string
	// Path is the request path. For REST it is the escaped path as it goes on
	// the wire (url.URL.EscapedPath); for Companion it is the logical route
	// (`/v1/config/automation`), never the transport prefix an Ingress URL
	// carries. A query string after `?` is allowed and is not part of the key.
	Path string
	// Query holds query parameters in addition to any in Path.
	Query url.Values
	// Body is the request body (REST JSON; companion JSON or YAML text).
	Body []byte
}

// Disposition is what the classifier concluded about a request.
type Disposition int

const (
	// Write means the request changes something; Checks is its plan.
	Write Disposition = iota + 1
	// Read means the request is a read (W-2, D-138): Checks are what the
	// request itself names — each must be allowed, or the request is refused
	// before it is sent — and Filter is how its answer is filtered before any
	// command decodes it (H-21).
	Read
	// Exempt means the request touches no policy resource, by an explicit row.
	Exempt
	// Unmapped means no row names the request.
	Unmapped
	// Unmappable means a row names it but the mapping cannot be computed.
	Unmappable
)

func (d Disposition) String() string {
	switch d {
	case Write:
		return "write"
	case Read:
		return "read"
	case Exempt:
		return "exempt"
	case Unmapped:
		return "unmapped"
	case Unmappable:
		return "unmappable"
	}
	return "disposition(?)"
}

// Check is one (resource, verb) a request needs.
type Check struct {
	Verb     policy.Verb
	Resource policy.Resource
	// KindWide marks a check on every id of Resource.Kind (D-75): Resource.ID
	// is empty and Resource.Sub, when set, is the sub-resource below each id.
	// It renders as `<kind>:*[/<sub>]` and is never a concrete resource.
	KindWide bool
	// DenyOnly marks a check only a deny decides (D-107): the typed address
	// (automation, script, helper, template entity) of an entity a service
	// call reaches. The call's grant is decided on the entity; the typed
	// address can only refuse it — the profile default and the allows do not
	// decide it. It renders like any check.
	DenyOnly bool
	// Whole marks a read of everything Resource holds as one value — the
	// state object a template reads (D-198): a deny on any part of it refuses
	// the read, which is never masked. It renders like any check.
	Whole bool
	// Via says how a run reaches the check (D-207): `run of script.x: action
	// at /sequence/1`. "" for a check the request makes itself. Not part of
	// the check's identity; it renders after a refusal's rule.
	Via string
}

// Target renders the checked resource: the address, or `<kind>:*[/<sub>]` for
// a kind-wide check.
func (c Check) Target() string {
	if !c.KindWide {
		return c.Resource.String()
	}
	s := string(c.Resource.Kind) + ":*"
	if c.Resource.Sub != "" {
		s += "/" + c.Resource.Sub
	}
	return s
}

// String renders `<verb> <target>`, the form tests and reports use.
func (c Check) String() string { return c.Verb.String() + " " + c.Target() }

// Result is the classifier's answer for one request.
type Result struct {
	Disposition Disposition
	// Row is the manifest key of the row that named the request; "" when
	// Unmapped.
	Row string
	// Checks is the plan of a Write, or what a Read names itself — the one
	// thing a single read reads, refused when denied (D-138). A listing names
	// nothing here: its rows are decided one by one by Filter. Sorted by verb,
	// then target; no duplicates.
	Checks []Check
	// Filter is how the answer to a Read is filtered before a command decodes
	// it: rows dropped, parts masked, a single read refused on what only the
	// answer names (D-138..D-142). The zero value passes the answer as it is.
	Filter ReadFilter
	// Whole marks a Read whose answer is one opaque body (a config entry's
	// diagnostics: data and options together): a partial verdict cannot be
	// masked there, so it refuses the request.
	Whole bool
	// Mutating says whether the request can change anything. It is the row's
	// own answer when a row named the request, and otherwise true for every
	// websocket type and every HTTP method other than GET (E-9).
	Mutating bool
	// Rule names the fail-closed reason of an Unmapped or Unmappable result,
	// `fail-closed: …`, the way a refusal names a policy rule.
	Rule string
	// Detail is the human-readable why behind Rule or behind an exemption.
	Detail string
	// Runs are the stored scripts and automations a service call starts
	// (D-207): what each one's config does is checked like a candidate's.
	// Sorted, each once.
	Runs []Run
	// PlanFromResponse marks a companion ref/replace dry run: the request
	// writes nothing, and its plan is the response, mapped by
	// [RefReplaceChecks] before any confirmed write relies on it (D-77).
	PlanFromResponse bool
}

// Run is one stored config a service call starts (D-207): a script by its
// config key (the entity registry unique_id, D-84), an automation by its
// config id, else its entity id (D-78). ID is "" for a script entity whose
// config key the registries do not hold: its config cannot be read.
type Run struct {
	Kind     string // "script" or "automation"
	ID       string
	EntityID string
}

// Name is how a refusal names the run: its entity id, else <kind>.<id>.
func (r Run) Name() string {
	if r.EntityID != "" {
		return r.EntityID
	}
	return r.Kind + "." + r.ID
}

// Refused reports whether the request must be refused whatever the policy says
// (while a profile is in effect): it is unmapped or unmappable. From W-2 on an
// unmapped or unmappable read is refused too, fail-closed like a write (D-145;
// D-74 allowed an unmapped GET in phase 2). A Write, a Read and an exempt
// request are decided by the policy, or not at all.
func (r Result) Refused() bool {
	return r.Disposition == Unmapped || r.Disposition == Unmappable
}

// Strings renders Checks as `<verb> <target>` lines, in order; a deny-only
// check (D-107) as `<verb> <target> (deny only)`.
func (r Result) Strings() []string {
	out := make([]string, len(r.Checks))
	for i, c := range r.Checks {
		out[i] = c.String()
		if c.DenyOnly {
			out[i] += DenyOnlySuffix
		}
	}
	return out
}

// DenyOnlySuffix marks a deny-only check in [Result.Strings].
const DenyOnlySuffix = " (deny only)"

// Facts is what the same command invocation already read, under the same
// loaded policy (D-72), that a mapping may rely on. Every field is optional;
// a nil field means "not read in this invocation", never "empty".
type Facts struct {
	// PolicyHash is the content hash of the policy loaded for this
	// invocation. A fact that carries its own hash (a checked ref/replace
	// plan) authorises nothing under another hash (D-72, R-7).
	PolicyHash string
	// Live is the live entity set (GET /api/states). It classifies a service
	// as one domain's entity service, expands `entity_id: all`, and decides
	// which strings of a service call's data name an entity.
	Live *LiveStates
	// Reach is Home Assistant's `extract_from_target` answer for this very
	// request (D-59). Asked with [ReachQuery].
	Reach *Reach
	// Registries are the entity, device and area registries, for a delete's
	// cascade (D-76) and a script entity's config id (D-84).
	Registries *Registries
	// Dashboards maps a canonical url_path ("" = default) to the stored
	// config read for it. A url_path that is absent was not read.
	Dashboards map[string]StoredDashboard
	// DashboardIDs maps a dashboard's storage id to its url_path, from
	// lovelace/dashboards/list. Nil = not read.
	DashboardIDs map[string]string
	// VerifiedAutomationIDs holds the config ids a GET /v1/config/automation
	// verified in this invocation.
	VerifiedAutomationIDs map[string]bool
	// OptionsFlowHandlers maps an options flow id to its handler — the config
	// entry's entry_id (D-83) — from a start response this invocation holds.
	OptionsFlowHandlers map[string]string
	// RefReplacePlans are the checked ref/replace dry runs of this
	// invocation.
	RefReplacePlans []RefReplacePlan
	// ConfigRmPlans are the config rm dry runs (DELETE /v1/config/file
	// without dry_run=false) this invocation received (D-267).
	ConfigRmPlans []ConfigRmPlan
	// TrashRestorePlans are the config trash restore dry runs (POST
	// /v1/config/trash/restore without dry_run false) this invocation
	// received (D-282).
	TrashRestorePlans []TrashRestorePlan
	// TrashEmptyPlans are the config trash empty dry runs (POST
	// /v1/config/trash/empty without dry_run false) this invocation received
	// (D-324).
	TrashEmptyPlans []TrashEmptyPlan
	// Now is the session's clock when the request is mapped: how long ago a
	// trash empty plan arrived (D-324). The zero value is no clock, and a
	// confirmed empty is then refused.
	Now time.Time
	// Services is Home Assistant's service list (GET /api/services), domain
	// → service names: which domains a homeassistant.turn_on|turn_off|toggle
	// fans out to (D-211). Nil = not read: the reach is not narrowed.
	Services map[string]map[string]bool
	// IndirectUnchecked is the profile's `indirect: unchecked` (D-135): what
	// a write makes automations, scripts and templates do is not checked.
	IndirectUnchecked bool
}

// LiveStates is the live entity set, with what each live state says about the
// entities a call on it is forwarded to and about its typed address.
type LiveStates struct {
	EntityIDs []string
	// Members maps a live entity to the entity ids its state's `entity_id`
	// attribute lists — the members a group, a light (switch, cover, fan,
	// media_player, lock) group or a scene forwards a call on it to (D-106).
	// Absent = the state lists none.
	Members map[string][]string
	// AutomationIDs maps a live automation entity to its config id, the
	// state's `id` attribute (D-107). Absent = the automation has none.
	AutomationIDs map[string]string
	// Attributes maps every live entity to its attribute names, sorted —
	// the parts a whole read of its state object reads besides `state`
	// (D-209). nil = not known: a whole read counts every denied part.
	Attributes map[string][]string
}

// Reach is an `extract_from_target` answer: the entity ids the target
// references, or the error Home Assistant answered with (or the transport
// failure). An error is `fail-closed: reach unknown` (D-73).
type Reach struct {
	EntityIDs []string
	Err       error
}

// Registries are the registry rows a cascade or a script lookup needs.
type Registries struct {
	Entities []RegistryEntity
	Devices  []RegistryDevice
	Areas    []RegistryArea
}

// RegistryEntity is one entity registry row.
type RegistryEntity struct {
	// ID is the registry entry's own id (a uuid). A device action names its
	// target entity by it (D-137).
	ID       string
	EntityID string
	// DeviceID is the device the entity belongs to; "" for none.
	DeviceID string
	// Platform is the integration that provides the entity (`template`,
	// `input_boolean`, `script`, …): it tells a helper or a template entity
	// apart from other entities of its domain (D-107).
	Platform      string
	UniqueID      string
	ConfigEntryID string
	// ConfigSubentryID is the subentry of ConfigEntryID, "" for none: a
	// device remove takes the entities of its own entry and subentry (D-252).
	ConfigSubentryID string
	AreaID           string
	Labels           []string
}

// RegistryDevice is one device registry row.
type RegistryDevice struct {
	ID            string
	AreaID        string
	Labels        []string
	ConfigEntries []string
	// ConfigEntryID and ConfigSubentryID are the one entry (and subentry) the
	// device belongs to, ParentDeviceID the device a child device belongs to
	// — what a device remove takes with it (D-252).
	ConfigEntryID    string
	ConfigSubentryID string
	ParentDeviceID   string
	// Identifiers are the device's [domain, id] pairs: a ZHA device's IEEE
	// address is one, the address zha.remove names it by (D-291).
	Identifiers [][]string
}

// RegistryArea is one area registry row.
type RegistryArea struct {
	ID      string
	FloorID string
	Labels  []string
}

// StoredDashboard is a dashboard config as read in this invocation. A nil
// Config means Home Assistant holds no stored config for the dashboard
// (`config_not_found`): a save is diffed against EmptyDashboard (D-126).
type StoredDashboard struct {
	Config json.RawMessage
}

// RefReplacePlan is one checked ref/replace dry run: the {old, new} it was
// asked for and the changes it answered with.
type RefReplacePlan struct {
	Old, New string
	// PolicyHash is the content hash of the policy the plan was checked
	// under; a plan checked under another hash than [Facts.PolicyHash]
	// authorises nothing (D-72, R-7).
	PolicyHash string
	Changes    []PlanChange
}

// ConfigRmPlan is one config rm dry run: the ?path it was asked for, the path
// the companion answered with, and every path the move would take (D-267).
type ConfigRmPlan struct {
	// Path is the request's ?path, as sent.
	Path string
	// Answered is the answer's path: the companion's config-relative
	// spelling of Path.
	Answered string
	// Moved is the answer's moved[]: every file and symlink the move takes.
	Moved []string
	// PolicyHash is the content hash of the policy the plan was received
	// under; a plan from another hash authorises nothing (D-72).
	PolicyHash string
}

// TrashEmptyPlan is one config trash empty dry run: its threshold, what the
// companion answered it would delete, and when that answer arrived (D-324).
type TrashEmptyPlan struct {
	// OlderThan is the request body's older_than_seconds, as sent.
	OlderThan int64
	// Batches are the answer's batches: the batch directory and, when the
	// manifest could be read, the original path.
	Batches []TrashEmptyBatch
	// Records are the answer's records: each restore record's path.
	Records []string
	// At is when the answer arrived, by the session's clock.
	At time.Time
	// PolicyHash is the content hash of the policy the plan was received
	// under; a plan from another hash authorises nothing (D-72).
	PolicyHash string
}

// TrashEmptyBatch is one batch of a trash empty plan.
type TrashEmptyBatch struct {
	// Trash is the config-relative batch directory.
	Trash string
	// Path is the batch's original path, "" for a damaged batch.
	Path string
}

// TrashRestorePlan is one config trash restore dry run: the trash id it was
// asked for, the path the batch goes back to, and every path the restore
// writes (D-282).
type TrashRestorePlan struct {
	// TrashID is the request body's trash_id, as sent.
	TrashID string
	// Path is the answer's path: the batch's original, config-relative path.
	Path string
	// Restored is the answer's restored[]: every file and symlink that comes
	// back.
	Restored []string
	// Recreated is the answer's recreated[]: every missing parent directory
	// the restore creates again.
	Recreated []string
	// PolicyHash is the content hash of the policy the plan was received
	// under; a plan from another hash authorises nothing (D-72).
	PolicyHash string
}

// PlanChange is one change of a ref/replace plan.
type PlanChange struct {
	// Location is the companion-relative file the change lies in.
	Location string
	// Path is the change's path inside that file (`[3].actions[0].entity_id`).
	Path string
	// Owner is the typed entry the change lies in, when the caller resolved
	// it from the file (the automation entry, script key or template entity
	// containing Path). Nil = the path names no typed owner.
	Owner *TypedOwner
}

// TypedOwner is the typed config entry a file change lies in (D-77, R-3).
type TypedOwner struct {
	// Kind is automation, script or template.
	Kind policy.Kind
	// ID is the owner's address before the change: the automation's config
	// id, the script's key, the template entity's unique_id.
	ID string
	// NewID is the owner's address after the change, when the change rewrites
	// that id (`id:` or `unique_id:`); "" or ID when it does not. A rewritten
	// id is a rename (E-5): edit the old address and create the new.
	NewID string
}

// checkSet accumulates checks and renders them sorted and de-duplicated.
type checkSet struct {
	m map[string]Check
}

func newCheckSet() *checkSet { return &checkSet{m: map[string]Check{}} }

// add keeps one check per (verb, target); of a deny-only and a full check of
// the same pair, the full check — the stricter one — stays, and so does a
// whole read over a part (D-198).
func (s *checkSet) add(c Check) {
	if have, ok := s.m[c.String()]; ok {
		if !have.DenyOnly && c.DenyOnly {
			return
		}
		c.Whole = c.Whole || have.Whole
		// The direct reason stays: a check the request makes itself, else
		// the first run that reached it.
		if have.Via == "" || c.Via != "" {
			c.Via = have.Via
		}
	}
	s.m[c.String()] = c
}

func (s *checkSet) addAll(cs []Check) {
	for _, c := range cs {
		s.add(c)
	}
}

func (s *checkSet) list() []Check {
	out := make([]Check, 0, len(s.m))
	for _, c := range s.m {
		out = append(out, c)
	}
	sortChecks(out)
	return out
}

// MergeChecks adds more to a result's checks, keeping the result's order
// (by verb, then target) and its no-duplicates guarantee.
func MergeChecks(base, more []Check) []Check {
	set := newCheckSet()
	set.addAll(base)
	set.addAll(more)
	return set.list()
}

// CandidateRows are the rows whose body is a candidate an automation, a
// script or a template entity is written from (W-1), each with the domain it
// writes — the blueprint folder a `use_blueprint` in it is read from (D-185):
// the request layer adds what the candidate would do to their checks.
var CandidateRows = map[string]string{
	"companion POST /v1/config/automation": "automation",
	"companion PUT /v1/config/automation":  "automation",
	"companion POST /v1/config/script":     "script",
	"companion PUT /v1/config/script":      "script",
	"companion POST /v1/config/template":   "template",
}

func sortChecks(cs []Check) {
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].Verb != cs[j].Verb {
			return cs[i].Verb < cs[j].Verb
		}
		return cs[i].Target() < cs[j].Target()
	})
}

// resource builds and validates an address with the policy grammar: an id the
// grammar refuses makes the request unmappable (D-67, D-68, D-69), never
// canonicalised.
func resource(kind policy.Kind, id, sub string) (policy.Resource, error) {
	s := string(kind) + ":" + id
	if sub != "" {
		s += "/" + sub
	}
	return policy.ParseResource(s)
}

// check builds a concrete check, validating the address.
func check(v policy.Verb, kind policy.Kind, id, sub string) (Check, error) {
	r, err := resource(kind, id, sub)
	if err != nil {
		return Check{}, err
	}
	return Check{Verb: v, Resource: r}, nil
}

// kindWide builds a check on every id of a kind.
func kindWide(v policy.Verb, kind policy.Kind, sub string) Check {
	return Check{Verb: v, Resource: policy.Resource{Kind: kind, Sub: sub}, KindWide: true}
}

// canonicalDashboard maps HA's spellings of the default dashboard to its
// address: an absent url_path, "" and "lovelace" are all `dashboard:` (D-66 as
// refined).
func canonicalDashboard(urlPath string) string {
	if urlPath == "lovelace" {
		return ""
	}
	return urlPath
}

// upper normalises an HTTP method.
func upper(m string) string { return strings.ToUpper(strings.TrimSpace(m)) }
