package manual

import (
	"strings"
	"testing"
)

// Guardrail: every heading the taxonomy maps must exist verbatim in
// docs/manual.md (Rule 11 in docs/llm-tuning.md). A renamed heading otherwise
// silently drops its section from delivery.
func TestMappedHeadingsExist(t *testing.T) {
	s := Sections()
	for _, h := range CoreHeadings {
		if _, ok := s[h]; !ok {
			t.Errorf("core heading not found in manual: %s", h)
		}
	}
	for family, headings := range FamilySections {
		for _, h := range headings {
			if _, ok := s[h]; !ok {
				t.Errorf("family %s: heading not found in manual: %s", family, h)
			}
		}
	}
}

// TestReferenceHeadingsExistAndAreNeverDelivered (D-121): every reference
// heading is in the manual, belongs to a known family, and is neither a core
// nor a family heading — a reference reaches a caller only on request.
func TestReferenceHeadingsExistAndAreNeverDelivered(t *testing.T) {
	s := Sections()
	delivered := map[string]bool{}
	for _, h := range CoreHeadings {
		delivered[h] = true
	}
	for _, f := range Families() {
		for _, h := range FamilySections[f] {
			delivered[h] = true
		}
	}
	for _, f := range Families() {
		for _, h := range ReferenceSections[f] {
			if _, ok := s[h]; !ok {
				t.Errorf("family %s: reference heading not found in manual: %s", f, h)
			}
			if delivered[h] {
				t.Errorf("family %s: reference heading %s is also delivered", f, h)
			}
		}
	}
	for f := range ReferenceSections {
		if _, ok := FamilySections[f]; !ok {
			t.Errorf("reference for unknown family %s", f)
		}
	}
	if text := ReferenceText("policy"); !strings.HasPrefix(text, "### Policy reference") {
		t.Errorf("ReferenceText(policy) starts %q", text[:min(len(text), 40)])
	}
	if ReferenceText("auto") != "" {
		t.Error("ReferenceText(auto) is not empty")
	}
}

func TestAliasTargetsExist(t *testing.T) {
	for alias, family := range Aliases {
		if _, ok := FamilySections[family]; !ok {
			t.Errorf("alias %s points to unknown family %s", alias, family)
		}
	}
}

func TestFamiliesListMatchesMap(t *testing.T) {
	list := Families()
	if len(list) != len(FamilySections) {
		t.Fatalf("Families() has %d entries, FamilySections has %d", len(list), len(FamilySections))
	}
	for _, f := range list {
		if _, ok := FamilySections[f]; !ok {
			t.Errorf("Families() lists unknown family %s", f)
		}
	}
}

// The core block is the per-session cold-start budget (~2.5k tokens). Fail if
// manual edits push it well outside that envelope.
//
// The upper bound moved from 8192 to 8704 when H-22's contract line was added
// (the core sat 4 bytes under the old bound, so any core edit at all would have
// tripped it). It is one sentence and it is in the core deliberately: it states
// the exit-code contract for a class of caller mistakes that used to exit 0
// with a plausible wrong answer, which is exactly what an agent scripts
// against. Raising this number is a decision with an author, the same way
// dev/surfaces ceilings are — not something to do to fit a paragraph.
//
// It moved again, 8704 to 9216, for H-25 — the same clause about the other kind
// of input, and for the same reason. Three facts an agent cannot get anywhere
// else went into the core: `--since` is no longer global and the row names the
// nine commands that take it (a call that used to exit 0 doing nothing is now
// exit 1); the enumerated commands `--json` does not reach, which the manual had
// wrong in both directions and which is now derived from the tree by
// TestManualNamesTheCommandsJSONDoesNotReach; and the bad-input bullet's two new
// members. The core sat 7 bytes under the old bound when this was written, so
// the alternative to raising it was deleting tuned prose to make room —
// dev/tuning measured that prose, and trading it for this would be a change
// nobody had measured.
//
// And 9216 to 9472 for `grep` (#115, D-48), by two lines: its quick-routing row
// and its name in the full command set. Both have to be in the core: the field
// report behind #115 was an agent that never learned a term search existed —
// it ran `dash grep balkony`, got "not referenced", and stopped, as the core's
// own stop-at-the-first-miss rule tells it to — and the command set ends "No
// other commands exist — never invent one", so a command missing from it is a
// command an agent is told not to run. The core sat 27 bytes under the old
// bound; everything else about `grep` lives in its family section.
//
// And 9472 to 9536 for the policy setup flow (W-4/W-5, D-148..D-152): the full
// command set names `policy review|activate` and `agent add|ls`, one line's
// worth, for the same reason as `grep` — "No other commands exist" would
// otherwise tell an agent the owner's flow does not exist. The core sat 18
// bytes over the old bound; everything else lives in the policy family.
//
// And 9536 to 9568 for `stats ls|clear` (#200, D-256): its name in the full
// command set, for the same reason again — a family missing from "No other
// commands exist" is one an agent is told not to run. Twenty bytes on an
// existing line; the core sat 9 bytes under the old bound, and everything
// else about statistics lives in its family section.
//
// And 9568 to 10240 for the generated command index (D-363, D-376, #271). The
// hand-kept "Full command set" had been squeezed to fit this bound and was
// missing ten real commands under a sentence telling every caller "No other
// commands exist" — the budget was what kept the list false. The index is now
// generated from the tree and held to it by TestCoreCommandIndexIsTheTree, so
// the two gates pull against each other on purpose: a new command costs its
// verb in the core, and when that crosses this bound, someone decides whether
// the core gives up prose or the bound moves. The index took 316 bytes; the
// `--top` row lost a stale clause and the closing line gained the
// `rtfm --family` pointer MCP callers now depend on (D-377). The core sat at
// 9870 bytes when this was written, and at 9789 once the index's two
// HTML-comment marker lines were left out of the delivered core (#280 review).
//
// The exit-code contract (D-383, D-385, #273) then fit inside this bound: one
// core line of codes and classes (a caller branches on them before it reads
// anything else; the full table is the non-core `## Exit codes`), and the list
// of commands that refuse --json, which grew because they now refuse it rather
// than ignore it. The core sat at 10230 bytes after that.
//
// And 10240 to 10272 for `tpl ls` and `trace ls` (#294, D-399, D-400): their
// verbs in the generated index alone crossed the bound by a byte, and the
// "List …" routing row names `tpl ls` beside `script ls` and `helper ls`,
// because "List template entities" is the question that row answers and an
// agent that does not find `tpl ls` there runs `ent ls --integration template`,
// which cannot say which entities `tpl` owns. Everything else about both
// commands lives in the automation and template family sections. The core sat
// at 10264 bytes.
//
// And 10272 to 10304 for `config restore|split|write` (D-407): their verbs in
// the generated index alone. The core sat at 10289 bytes.
func TestCoreTextSize(t *testing.T) {
	n := len(CoreText())
	t.Logf("CoreText() is %d bytes", n)
	if n < 4096 || n > 10304 {
		t.Errorf("CoreText() is %d bytes, want 4096..10304 (~2.5k tokens)", n)
	}
}

func TestSectionsShape(t *testing.T) {
	s := Sections()
	if !strings.HasPrefix(s[PreambleKey], "# hactl Manual") {
		t.Errorf("preamble does not start with the manual title: %.40q", s[PreambleKey])
	}
	sec, ok := s["## Quick routing"]
	if !ok {
		t.Fatal("no ## Quick routing section")
	}
	if !strings.HasPrefix(sec, "## Quick routing\n") {
		t.Errorf("section does not start with its heading line: %.40q", sec)
	}
	if strings.Contains(sec, "## Mental model") {
		t.Error("section leaks into the next heading")
	}
}

func TestFamilyText(t *testing.T) {
	full, headings := FamilyText("auto", nil)
	if len(headings) != len(FamilySections["auto"]) {
		t.Fatalf("auto: got %d headings, want %d", len(headings), len(FamilySections["auto"]))
	}
	if !strings.Contains(full, "### Write path (automations)") {
		t.Error("auto text missing reference section")
	}

	skip := map[string]bool{}
	for _, h := range headings[:len(headings)-1] {
		skip[h] = true
	}
	rest, restHeadings := FamilyText("auto", skip)
	if len(restHeadings) != 1 || restHeadings[0] != headings[len(headings)-1] {
		t.Errorf("skip did not reduce to the last heading: %v", restHeadings)
	}
	if strings.Contains(rest, headings[0]) {
		t.Error("skipped heading still present in text")
	}

	// Inverted 2026-07-23: this used to assert `ref` delivers nothing, pinning
	// the gap as if it were the design. It was a defect — `ref scan|replace|
	// validate` are real commands whose family how-to never reached a caller.
	if text, hs := FamilyText("ref", nil); text == "" || len(hs) == 0 {
		t.Error("ref delivers no manual section; its commands would arrive unexplained")
	}
	if text, hs := FamilyText("nosuch", nil); text != "" || len(hs) != 0 {
		t.Errorf("unknown family should be empty, got %q %v", text, hs)
	}
}

// Every family must carry at least one manual section, or its commands arrive
// with no how-to at all — the state `ref` was in until 2026-07-23. Delivery is
// silent when a family maps to nothing, so only a test makes it visible.
func TestEveryFamilyHasSections(t *testing.T) {
	for _, f := range Families() {
		if len(FamilySections[f]) == 0 {
			t.Errorf("family %q maps to no manual section: add one in docs/manual.md and map it here", f)
		}
	}
}

func TestFamilyFor(t *testing.T) {
	cases := map[string]struct {
		family string
		ok     bool
	}{
		"auto":     {"auto", true},
		"trace":    {"auto", true},
		"rollback": {"auto", true},
		"cc":       {"log", true},
		"issues":   {"health", true},
		"changes":  {"health", true},
		"area":     {"label", true},
		"floor":    {"label", true},
		"ref":      {"ref", true},
		"setup":    {"", false}, // exempt on the CLI, not aliased like tools.py
		"rtfm":     {"", false},
		"nosuch":   {"", false},
	}
	for top, want := range cases {
		got, ok := FamilyFor(top)
		if got != want.family || ok != want.ok {
			t.Errorf("FamilyFor(%s) = %q,%v; want %q,%v", top, got, ok, want.family, want.ok)
		}
	}
}

func TestNotesStartWithMarker(t *testing.T) {
	// dev/tuning/inject_tokens.py identifies injected blocks by this prefix.
	for name, note := range map[string]string{
		"CoreNote":    CoreNote,
		"FullNote":    FullNote,
		"MCPCoreNote": MCPCoreNote,
		"FamilyNote":  FamilyNote("auto"),
	} {
		if !strings.HasPrefix(note, "[hactl manual") {
			t.Errorf("%s must start with %q: %.30q", name, "[hactl manual", note)
		}
	}
}
