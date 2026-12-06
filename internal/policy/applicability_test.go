package policy

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestApplicableUnderPatterns — D-110: a verb applies at a pattern when the
// table lists it at an address the pattern covers, its own or one below it;
// `*` covers every kind, a system id glob picks its rows, a free or closed
// segment covers the row's `*`.
func TestApplicableUnderPatterns(t *testing.T) {
	all := []Verb{Control, Edit, Create, Delete}
	for pat, want := range map[string][]Verb{
		"*":                                 all,
		"entity:*":                          all,
		"entity:*/registry":                 {Edit},
		"entity:*/registry/entity_id":       {Edit},
		"entity:*/attr":                     {},
		"entity:*/attr/*":                   {},
		"entity:*/state":                    {},
		"device:*":                          {Edit, Delete},
		"automation:pg_*":                   all,
		"automation:pg_*/trace":             {},
		"script:*/run":                      {Control},
		"helper:*/*":                        {Control, Edit, Create, Delete},
		"helper:*/*/config":                 {Edit},
		"dashboard:*/views/*":               {Edit, Create, Delete},
		"dashboard:*/views":                 {Edit, Create, Delete},
		"dashboard:/resources":              {},
		"config_entry:*":                    {Edit, Create, Delete},
		"config_entry:*/flow":               {},
		"file:**":                           {Edit, Create, Delete},
		"file:x.yaml/block/*":               {},
		"service:light.*":                   {Control},
		"system:*":                          {Control, Edit},
		"system:w*":                         {Control, Edit},
		"system:cache":                      {}, // a read since D-360
		"system:logs":                       {},
		"system:reload/*":                   {},
		"area:*":                            {Edit, Create, Delete},
		"floor:*":                           {Create, Delete},
		"label:night":                       {Create, Delete},
		"template:*/config":                 {Edit},
		"entity:device_tracker.*/attr/lat*": {},
	} {
		a, err := parseAddress(pat, false)
		if err != nil {
			t.Fatalf("%s: %v", pat, err)
		}
		if got := applicableUnder(a); !slices.Equal(got, want) {
			t.Errorf("applicableUnder(%s) = %v, want %v", pat, got, want)
		}
	}
}

// TestApplicableAtOrBelowAResource — what `policy check … write` answers
// (D-120): the resource's own verbs plus every verb below it.
func TestApplicableAtOrBelowAResource(t *testing.T) {
	for res, want := range map[string][]Verb{
		"entity:light.x":                 {Control, Edit, Create, Delete},
		"entity:light.x/registry/labels": {Edit},
		"entity:light.x/attr/brightness": {},
		"script:s1":                      {Control, Edit, Create, Delete},
		"script:s1/run":                  {Control},
		"helper:input_boolean/h1":        {Control, Edit, Create, Delete},
		"system:reload":                  {},
		"system:wireguard":               {Control, Edit},
		"dashboard:":                     {Edit, Create, Delete},
	} {
		if got := ApplicableAtOrBelow(mustResource(t, res)); !slices.Equal(got, want) {
			t.Errorf("ApplicableAtOrBelow(%s) = %v, want %v", res, got, want)
		}
	}
}

// TestWriteNarrowsPerRuleAndKeepsNamedVerbs — D-110 (1) and (2): `write`
// becomes the verbs that apply at the pattern — for a deny also those that
// change it from above (D-125); a verb written by name stays, applicable or
// not; read is untouched; a list without `write` is as parsed.
func TestWriteNarrowsPerRuleAndKeepsNamedVerbs(t *testing.T) {
	p := mustLoad(t, profileHead+
		"    allow:\n"+
		"      \"entity:*/attr/*\": [read, write]\n"+
		"      \"entity:*/state\": [control]\n"+
		"    deny:\n"+
		"      \"entity:*/registry/entity_id\": [write, control]\n"+
		"      \"entity:lock.*\": [write]\n"+
		"      \"entity:*/attr/brightness\": [write]\n"+
		"      \"file:x.yaml/block/*\": [write]\n"+
		"      \"system:reload/*\": [write]\n")
	want := map[string][]Verb{
		"entity:*/attr/*":             {Read},
		"entity:*/state":              {Control},
		"entity:*/registry/entity_id": {Control, Edit, Create, Delete},
		"entity:lock.*":               {Control, Edit, Create, Delete},
		"entity:*/attr/brightness":    {Control, Create, Delete},
		"file:x.yaml/block/*":         {Edit, Create, Delete},
		"system:reload/*":             {},
	}
	for _, r := range p.Rules() {
		if got := r.Verbs; !slices.Equal(got, want[r.Pattern]) || got == nil {
			t.Errorf("%s: Verbs %v, want %v (never nil)", r.Pattern, got, want[r.Pattern])
		}
	}
	// The named control on the registry field still decides a direct check
	// of exactly that address, and makes nothing partial; the attribute deny
	// does, for control changes an entity's attributes (D-125).
	if v := p.Decide(mustResource(t, "entity:light.x/registry/entity_id"), Control, nil); v.Allowed {
		t.Errorf("control on the registry field = %+v, want denied by the rule as written", v)
	}
	if v := p.DecideDenyOnly(mustResource(t, "entity:light.y"), Control); v.Allowed || !v.Partial ||
		len(v.PartialDenies) != 1 || v.PartialDenies[0].Rule != `deny "entity:*/attr/brightness" [write]` {
		t.Errorf("deny-only control on entity:light.y = %+v, want denied, partial, by the attribute deny alone", v)
	}
}

// TestDeniedUnderPatterns — D-125: a deny's pattern holds the table's verbs at
// or below it, plus create and delete of every owner above it and what
// changesBelow reaches; a top-level pattern gains nothing.
func TestDeniedUnderPatterns(t *testing.T) {
	all := []Verb{Control, Edit, Create, Delete}
	for pat, want := range map[string][]Verb{
		"*":                              all,
		"entity:*":                       all,
		"entity:*/registry/entity_id":    {Edit, Create, Delete},
		"entity:*/registry":              {Edit, Create, Delete},
		"entity:*/state":                 {Control, Create, Delete},
		"entity:*/attr":                  {Control, Create, Delete},
		"entity:*/attr/lat*":             {Control, Create, Delete},
		"entity:*/history":               {Create, Delete},
		"device:*/registry/area_id":      {Edit, Delete},
		"automation:x/config":            {Edit, Create, Delete},
		"automation:x/trace":             {Create, Delete},
		"script:*/run":                   {Control, Create, Delete},
		"helper:*/*/config":              {Edit, Create, Delete},
		"dashboard:*/views/*":            {Edit, Create, Delete},
		"dashboard:/resources":           {Create, Delete},
		"config_entry:*/options":         {Edit, Create, Delete},
		"config_entry:*/flow":            {Create, Delete},
		"file:x.yaml/block/b":            {Edit, Create, Delete},
		"file:**":                        {Edit, Create, Delete},
		"system:reload/*":                {},
		"system:cache":                   {}, // a read since D-360
		"area:*":                         {Edit, Create, Delete},
		"template:*/config":              {Edit, Create, Delete},
		"entity:device_tracker.*/attr/x": {Control, Create, Delete},
	} {
		a, err := parseAddress(pat, false)
		if err != nil {
			t.Fatalf("%s: %v", pat, err)
		}
		if got := deniedUnder(a); !slices.Equal(got, want) {
			t.Errorf("deniedUnder(%s) = %v, want %v", pat, got, want)
		}
	}
}

// TestChangesBelowReachesOnlyWhatTheParentChanges — each changesBelow row
// names a verb the table lists at the parent address itself, and a sub word
// of the kind at which the table lists no verb of its own: it adds what the
// table cannot say, never re-states it.
func TestChangesBelowReachesOnlyWhatTheParentChanges(t *testing.T) {
	for _, c := range changesBelow {
		parent := address{kind: c.kind, id: []string{"x"}}
		if !slices.Contains(ApplicableVerbs(Resource{Kind: c.kind, ID: "x"}), c.verb) {
			t.Errorf("changesBelow %s %s/%s: %s does not apply at %s:<id> itself", c.kind, c.verb, c.word, c.verb, c.kind)
		}
		part := parent
		part.sub = []string{c.word}
		if got := applicableUnder(part); len(got) != 0 {
			t.Errorf("changesBelow %s %s/%s: the table already lists %v there", c.kind, c.verb, c.word, got)
		}
	}
}

// TestVerbNotApplicableFindings — D-110 (2): one finding per rule and named
// write verb that applies nowhere the pattern reaches, one per `write` that
// applies to nothing; read and `*` are never flagged; a kind on which the verb
// is checked nowhere says so.
func TestVerbNotApplicableFindings(t *testing.T) {
	p := mustLoad(t, profileHead+
		"    allow:\n"+
		"      \"*\": [read, control]\n"+ // 7: `*` covers every kind
		"      \"area:*\": [control, edit]\n"+ // 8: control on area applies nowhere
		"      \"entity:*/registry/labels\": [delete]\n"+ // 9: an allow on a part grants no delete of the whole
		"      \"entity:*/state\": [control]\n"+ // 10: … nor the control asked on the entity
		"    deny:\n"+
		"      \"entity:*/state\": [read, control, edit]\n"+ // 12: edit only — control changes the state (D-125)
		"      \"file:x.yaml/block/b\": [write]\n"+ // 13: fine — an edit of the file rewrites its blocks
		"      \"system:reload/*\": [write]\n"+ // 14: write applies to nothing
		"      \"entity:*/registry/labels\": [write]\n"+ // 15: fine
		"  q:\n"+
		"    allow:\n"+
		"      \"area:*\": [control]\n") // 18: every profile is linted
	got := verbNotApplicable(p)
	want := []Finding{
		{CodeVerbNotApplicable, "p", `allow "area:*" [control edit]`, 8,
			`"control" does not apply at area:* — no command asks for it there, so the rule decides nothing for it (no command asks for control on any area)`},
		{CodeVerbNotApplicable, "p", `allow "entity:*/registry/labels" [delete]`, 9,
			`"delete" does not apply at entity:*/registry/labels — no command asks for it there, so the rule decides nothing for it (delete on entity is checked at: entity:<id>, entity:<id>/stats)`},
		{CodeVerbNotApplicable, "p", `allow "entity:*/state" [control]`, 10,
			`"control" does not apply at entity:*/state — no command asks for it there, so the rule decides nothing for it (control on entity is checked at: entity:<id>)`},
		{CodeVerbNotApplicable, "p", `deny "entity:*/state" [read control edit]`, 12,
			`"edit" does not apply at entity:*/state — no command asks for it there, so the rule decides nothing for it (edit on entity is checked at: entity:<id>/registry/<field>, entity:<id>/stats)`},
		{CodeVerbNotApplicable, "p", `deny "system:reload/*" [write]`, 14,
			`"write" applies to nothing at system:reload/* — no command asks for a write there, so the rule decides nothing for writes`},
		{CodeVerbNotApplicable, "q", `allow "area:*" [control]`, 18,
			`"control" does not apply at area:* — no command asks for it there, so the rule decides nothing for it (no command asks for control on any area)`},
	}
	sortFindings(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("findings =\n%+v\nwant\n%+v", got, want)
	}
	// Lint reports them with a nil inventory too: the check needs no instance.
	rep := Lint(p, nil)
	n := 0
	for _, f := range rep.Findings {
		if f.Code == CodeVerbNotApplicable {
			n++
		}
	}
	if n != len(want) {
		t.Errorf("Lint reported %d verb-not-applicable findings, want %d: %+v", n, len(want), rep.Findings)
	}
}

// TestUnmetWhereNamesTheFirstFailingKey — D-112: each narrowed allow tried
// whose selector is false is one entry, in the order tried, with the first key
// that failed (area before label); a device's own area and labels are asked;
// an unevaluable selector is a note, not an entry; an allow that grants
// empties the list.
func TestUnmetWhereNamesTheFirstFailingKey(t *testing.T) {
	p := mustLoad(t, profileHead+
		"    allow:\n"+
		"      \"entity:light.*\": [control]\n"+ // 7
		"      \"entity:light.k*\": [control]\n"+ // 8
		"      \"device:*\": [delete]\n"+ // 9
		"    where:\n"+
		"      \"entity:light.*\": {area: [wohnzimmer, buero], label: agent_ok}\n"+
		"      \"entity:light.k*\": {label: [agent_ok, pg_*]}\n"+
		"      \"device:*\": {area: hall}\n")
	live := fakeLive{
		entityArea:   map[string]Ref{"light.kitchen": {ID: "kitchen_id", Name: "Kitchen"}, "light.kuehl": {ID: "buero", Name: "Büro"}},
		entityLabels: map[string][]Ref{"light.kuehl": {{ID: "energy", Name: "Energy"}}},
		deviceArea:   map[string]Ref{"dev_in_garage": {ID: "garage", Name: "Garage"}},
	}
	for _, c := range []struct {
		res  string
		verb Verb
		want []UnmetWhere
	}{
		{"entity:light.kitchen", Control, []UnmetWhere{
			{`allow "entity:light.*" [control] where area=wohnzimmer|buero label=agent_ok`, 7, "light.kitchen is in area kitchen_id, not wohnzimmer or buero"},
			{`allow "entity:light.k*" [control] where label=agent_ok|pg_*`, 8, "light.kitchen has no label agent_ok or pg_*"},
		}},
		// The area holds, so the label is the first key that fails.
		{"entity:light.kuehl", Control, []UnmetWhere{
			{`allow "entity:light.*" [control] where area=wohnzimmer|buero label=agent_ok`, 7, "light.kuehl has no label agent_ok"},
			{`allow "entity:light.k*" [control] where label=agent_ok|pg_*`, 8, "light.kuehl has no label agent_ok or pg_*"},
		}},
		{"entity:light.attic", Control, []UnmetWhere{
			{`allow "entity:light.*" [control] where area=wohnzimmer|buero label=agent_ok`, 7, "light.attic has no area"},
		}},
		{"device:dev_in_garage", Delete, []UnmetWhere{{`allow "device:*" [delete] where area=hall`, 9, "dev_in_garage is in area garage, not hall"}}},
		{"device:dev_nowhere", Delete, []UnmetWhere{{`allow "device:*" [delete] where area=hall`, 9, "dev_nowhere has no area"}}},
		{"entity:switch.x", Control, []UnmetWhere{}}, // no narrowed allow matched
	} {
		v := p.Decide(mustResource(t, c.res), c.verb, live)
		if v.Allowed || v.Rule != RuleDefaultDeny || !reflect.DeepEqual(v.UnmetWhere, c.want) {
			t.Errorf("%s %s = allowed %v rule %q unmet %+v, want denied by the default with %+v", c.res, c.verb, v.Allowed, v.Rule, v.UnmetWhere, c.want)
		}
	}

	// An earlier unmet selector, then a grant: the list is empty.
	q := mustLoad(t, profileHead+
		"    allow:\n"+
		"      \"entity:light.k*\": [control]\n"+
		"      \"entity:light.*\": [control]\n"+
		"    where:\n"+
		"      \"entity:light.k*\": {label: agent_ok}\n")
	if v := q.Decide(mustResource(t, "entity:light.kitchen"), Control, live); !v.Allowed || v.UnmetWhere == nil || len(v.UnmetWhere) != 0 {
		t.Errorf("granted after an unmet selector = %+v, want allowed with an empty unmet_where", v)
	}

	// Home Assistant unreachable: a note, never an entry.
	v := p.Decide(mustResource(t, "entity:light.kitchen"), Control, fakeLive{err: errors.New("HA unreachable")})
	if len(v.UnmetWhere) != 0 || len(v.Notes) != 2 || !strings.Contains(v.Notes[0], "HA unreachable") {
		t.Errorf("unevaluable selectors = notes %q unmet %+v, want two notes and no entry", v.Notes, v.UnmetWhere)
	}

	// Every evaluator returns an empty, never nil, list.
	for _, v := range []Verdict{
		p.DecideDenyOnly(mustResource(t, "automation:x"), Control),
		p.DecideKindWide(KindArea, "", Create),
		p.DecideKindWideDenyOnly(KindScript, "", Control),
	} {
		if v.UnmetWhere == nil {
			t.Errorf("verdict %+v has a nil UnmetWhere", v)
		}
	}
}

// TestLintTemplateReadsDenied — D-206: an allow of system:template in a
// profile that denies reading anything is named; the agent starter's shape
// (default: deny, "*": [read], system:template) is not.
func TestLintTemplateReadsDenied(t *testing.T) {
	const msg = "this allow lets a template read every state, also what this profile denies reading — allow system:template only where every read is allowed"
	cases := []struct {
		name, body string
		want       []Finding
	}{
		{"a deny of read", "version: 1\nactive: p\nprofiles:\n  p:\n    deny:\n      \"entity:lock.*\": [read]\n    allow:\n      \"system:template\": [read]\n",
			[]Finding{{CodeTemplateReadsDenied, "p", `allow "system:template" [read]`, 8, msg}}},
		{"default: deny without a read of everything", profileHead + "    allow:\n      \"entity:light.*\": [read]\n      \"system:template\": [read]\n",
			[]Finding{{CodeTemplateReadsDenied, "p", `allow "system:template" [read]`, 8, msg}}},
		{"a read of every entity is no read of everything", profileHead + "    allow:\n      \"entity:*\": [read]\n      \"system:template\": [read]\n",
			[]Finding{{CodeTemplateReadsDenied, "p", `allow "system:template" [read]`, 8, msg}}},
		{"the agent starter", profileHead + "    allow:\n      \"*\": [read]\n      \"system:template\": [read]\n", nil},
		{"a deny of control only", "version: 1\nactive: p\nprofiles:\n  p:\n    deny:\n      \"entity:lock.*\": [control]\n    allow:\n      \"system:template\": [read]\n", nil},
		{"no system:template allow", "version: 1\nactive: p\nprofiles:\n  p:\n    deny:\n      \"entity:lock.*\": [read]\n", nil},
		{"a wildcard is not the exact allow", "version: 1\nactive: p\nprofiles:\n  p:\n    deny:\n      \"entity:lock.*\": [read]\n    allow:\n      \"system:*\": [read]\n", nil},
	}
	for _, c := range cases {
		got := templateReadsDenied(mustLoad(t, c.body))
		if !reflect.DeepEqual(got, c.want) && (len(got) != 0 || len(c.want) != 0) {
			t.Errorf("%s: findings %+v, want %+v", c.name, got, c.want)
		}
	}
	// Lint reports it, also with no inventory.
	rep := Lint(mustLoad(t, cases[0].body), nil)
	if !slices.ContainsFunc(rep.Findings, func(f Finding) bool { return f.Code == CodeTemplateReadsDenied }) {
		t.Errorf("Lint findings %+v, want %s", rep.Findings, CodeTemplateReadsDenied)
	}
}

// TestLintControlWithoutService — D-213: under default: deny, an allow of
// control on a domain's entities with no allow of any service of that domain
// is named, with the service pattern to add; a service allow that can match
// one of the domain's services, a profile without default: deny, a
// wildcard domain and a non-control allow draw none.
func TestLintControlWithoutService(t *testing.T) {
	msg := func(d string) string {
		return "this allow lets the agent control " + d + " entities, but no allow grants a " + d +
			" service, so every service call on them is refused — add \"service:" + d + ".*\": [control]"
	}
	cases := []struct {
		name, body string
		want       []Finding
	}{
		{"P_lights", profileHead + "    allow:\n      \"*\": [read]\n      \"entity:light.*\": [control]\n      \"entity:cover.*\": [control]\n      \"service:automation.reload\": [control]\n",
			[]Finding{
				{CodeControlWithoutService, "p", `allow "entity:light.*" [control]`, 8, msg("light")},
				{CodeControlWithoutService, "p", `allow "entity:cover.*" [control]`, 9, msg("cover")},
			}},
		{"one entity", profileHead + "    allow:\n      \"entity:light.sofa\": [control]\n",
			[]Finding{{CodeControlWithoutService, "p", `allow "entity:light.sofa" [control]`, 7, msg("light")}}},
		{"a domain's service", profileHead + "    allow:\n      \"entity:light.*\": [control]\n      \"service:light.turn_on\": [control]\n", nil},
		{"every service", profileHead + "    allow:\n      \"entity:light.*\": [control]\n      \"service:*\": [control]\n", nil},
		{"a wildcard domain in the service", profileHead + "    allow:\n      \"entity:light.*\": [control]\n      \"service:*.turn_on\": [control]\n", nil},
		{"everything", profileHead + "    allow:\n      \"*\": [control]\n", nil},
		{"write", profileHead + "    allow:\n      \"entity:light.*\": [write]\n      \"service:light.*\": [write]\n", nil},
		{"another domain's service", profileHead + "    allow:\n      \"entity:light.*\": [control]\n      \"service:switch.*\": [control]\n",
			[]Finding{{CodeControlWithoutService, "p", `allow "entity:light.*" [control]`, 7, msg("light")}}},
		{"a service allow without control", profileHead + "    allow:\n      \"entity:light.*\": [control]\n      \"service:light.*\": [read]\n",
			[]Finding{{CodeControlWithoutService, "p", `allow "entity:light.*" [control]`, 7, msg("light")}}},
		{"no default: deny", "version: 1\nactive: p\nprofiles:\n  p:\n    allow:\n      \"entity:light.*\": [control]\n", nil},
		{"a wildcard entity domain", profileHead + "    allow:\n      \"entity:*\": [control]\n", nil},
		{"read only", profileHead + "    allow:\n      \"entity:light.*\": [read]\n", nil},
	}
	for _, c := range cases {
		got := controlWithoutService(mustLoad(t, c.body))
		if !reflect.DeepEqual(got, c.want) && (len(got) != 0 || len(c.want) != 0) {
			t.Errorf("%s: findings %+v, want %+v", c.name, got, c.want)
		}
	}
	rep := Lint(mustLoad(t, cases[0].body), nil)
	if !slices.ContainsFunc(rep.Findings, func(f Finding) bool { return f.Code == CodeControlWithoutService }) {
		t.Errorf("Lint findings %+v, want %s", rep.Findings, CodeControlWithoutService)
	}
}

// TestSystemCacheTakesNoWriteVerb (D-360): the local cache is no write target,
// so a rule naming a write verb on system:cache loads — the address is still
// valid — and lint says the verb decides nothing there.
func TestSystemCacheTakesNoWriteVerb(t *testing.T) {
	p := mustLoad(t, profileHead+
		"    deny:\n"+
		"      \"system:cache\": [delete, edit]\n")
	got := verbNotApplicable(p)
	if len(got) != 2 {
		t.Fatalf("findings = %+v, want delete and edit on system:cache not applicable", got)
	}
	for _, f := range got {
		if f.Code != CodeVerbNotApplicable || !strings.Contains(f.Message, "system:cache") {
			t.Errorf("finding %+v, want verb-not-applicable on system:cache", f)
		}
	}
}
