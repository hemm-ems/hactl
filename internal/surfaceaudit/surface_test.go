package surfaceaudit_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/surfaceaudit"
	"github.com/hemm-ems/hactl/internal/testaudit"
)

// repoRoot walks up until it finds go.mod, so the gates run from any package.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the working directory")
		}
		dir = parent
	}
}

// proofIndex reports whether a test function of a given name is defined
// anywhere in the repository, in any tier.
//
// It spans the build-tag-gated tiers deliberately. The proofs that matter most
// for these surfaces are exactly the ones that talk to a real Home Assistant,
// and a lookup that only saw the untagged build would call every `TestE2E…`
// citation a phantom.
func proofIndex(t *testing.T, root string) func(string) bool {
	t.Helper()
	tests, err := testaudit.ScanRepo(root)
	if err != nil {
		t.Fatalf("indexing the test corpus: %v", err)
	}
	byName := make(map[string]bool, len(tests))
	for _, tc := range tests {
		byName[tc.Name] = true
	}
	return func(name string) bool { return byName[name] }
}

// runGate is the body every surface gate shares.
func runGate(t *testing.T, s surfaceaudit.Surface, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("deriving the %s surface: %v", s.Name, err)
	}
	if len(s.Sites) == 0 && !s.AllowEmpty {
		// An extractor that finds nothing is the failure mode that makes a
		// closure gate worthless: it passes, forever, proving nothing. A census
		// surface is non-empty in any tree that still contains the product, so
		// an empty one means the extractor stopped matching. A violation
		// surface may legitimately be empty and is guarded by a fixture test
		// instead.
		t.Fatalf("the %s surface is empty — the extractor has stopped matching the code it audits", s.Name)
	}
	root := repoRoot(t)
	m, err := surfaceaudit.LoadManifest(root, s.Name)
	if err != nil {
		t.Fatalf("loading the %s manifest: %v", s.Name, err)
	}
	res := surfaceaudit.Check(s, m, proofIndex(t, root))
	if res.Failed() {
		t.Error(res.Report())
		return
	}
	t.Log(res.Report())
}

// TestClockSurfaceIsClosed — every site that renders a wall clock a human reads
// is dispositioned.
//
// The timezone fix of 2026-07-26 converted `formatShortTime` and shipped. Four
// other renderers produce an hour: two more in internal/analyze, two inline in
// internal/cmd. `trace show` was reported as still displaying UTC the same day.
func TestClockSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.ClockSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestTargetSurfaceIsClosed — every command entrypoint that takes an identifier
// from the caller either resolves it or is dispositioned for not resolving it.
//
// H-17 says an identifier hactl prints is an identifier hactl accepts, and
// resolve_target.go says a command must not refuse an identifier its siblings
// display and accept. Neither statement was ever checked against the set of
// commands that take an identifier.
func TestTargetSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.TargetSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestTransportSurfaceIsClosed — every place a connection's bounds are decided
// declares what decides them.
//
// The flag was documented and two of three transports honoured it. The third —
// the WebSocket, in a package neither of the others is in — was a 5s constant
// dial attempted twice behind a 10s constant handshake, so `companion status
// --timeout 1s` came back after 10.02s (#73). Nothing enumerated the set of
// transports, so a transport that ignored the flag looked exactly like one that
// did not exist.
func TestTransportSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.TransportSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestPartialScopeSurfaceIsClosed — every command body that reads a source
// which can come back incomplete says what it does about a short read.
//
// D-7 is the law, and it has been written twice over a set that was prose in
// one command's doc comment. Both times the set was one source short: first the
// entity registry beneath the dashboards, then the whole config half of
// `ref scan`, which returned three of twenty-four references at exit 0 with the
// failure at slog.Warn (#34).
func TestPartialScopeSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.PartialScopeSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestInvariantSurfaceIsClosed — every law in INVARIANTS.md declares whether a
// gate quantifies over its set or whether it is enforced by an enumeration.
func TestInvariantSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.InvariantSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestInvariantCitationsResolve — every test named in an "Enforced by:" list
// exists.
//
// Unlike the surfaces above this is not ratcheted and has no manifest. A
// citation that does not resolve is not debt to be scheduled; it is a claim of
// proof that is false right now, and the document is the only place a reader
// goes to find out whether a rule is enforced.
func TestInvariantCitationsResolve(t *testing.T) {
	root := repoRoot(t)
	invs, err := surfaceaudit.ParseInvariants(root)
	if err != nil {
		t.Fatalf("parsing %s: %v", surfaceaudit.InvariantsFile, err)
	}
	if len(invs) == 0 {
		t.Fatalf("%s parsed to zero invariants — the heading format has changed", surfaceaudit.InvariantsFile)
	}
	var cited int
	for _, inv := range invs {
		cited += len(inv.Cites)
	}
	if cited == 0 {
		t.Fatalf("%s cites no tests at all — the citation format has changed", surfaceaudit.InvariantsFile)
	}
	var paths int
	for _, inv := range invs {
		paths += len(inv.Paths)
	}
	if paths == 0 {
		t.Fatalf("%s cites no repository path at all — the path pattern has stopped matching", surfaceaudit.InvariantsFile)
	}
	phantoms := surfaceaudit.PhantomCitations(invs, proofIndex(t, root))
	phantoms = append(phantoms, surfaceaudit.UnresolvedPaths(root, invs)...)
	for _, p := range phantoms {
		t.Errorf("%s", p)
	}
	if len(phantoms) == 0 {
		t.Logf("%d invariants, %d test citations and %d path citations, all resolving", len(invs), cited, paths)
	}
}

// writeInvariants lays out a throwaway repo root holding one INVARIANTS.md
// and the files named.
func writeInvariants(t *testing.T, body string, files ...string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, surfaceaudit.InvariantsFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("package x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// TestInvariantCitationsResolveThePathsTheyName — review 2026-12-06, lane D,
// M9b: H-27's `internal/cmd/ent_unmake_test.go` renamed to a file that does
// not exist stayed green, because only test names were resolved. A path the
// law names as its enforcement has to be there, and a path in the prose above
// "Enforced by:" is history, not a claim.
func TestInvariantCitationsResolveThePathsTheyName(t *testing.T) {
	const doc = `# Invariants

## H-1 — A law

The prose may name internal/cmd/deleted_long_ago_test.go freely.

- Enforced by: ` + "`internal/cmd/ent_unmake_test.go`" + ` (TestX), and
  ` + "`internal/cmd/ent_unmake_gone_test.go`" + `, over dev/surfaces/x.manifest and
  the ` + "`internal/surfaceaudit`" + ` package.
`
	root := writeInvariants(t, doc, "internal/cmd/ent_unmake_test.go", "dev/surfaces/x.manifest", "internal/surfaceaudit/a.go")
	invs, err := surfaceaudit.ParseInvariants(root)
	if err != nil {
		t.Fatal(err)
	}
	got := surfaceaudit.UnresolvedPaths(root, invs)
	if len(got) != 1 || !strings.Contains(got[0], "internal/cmd/ent_unmake_gone_test.go") || !strings.Contains(got[0], "H-1") {
		t.Errorf("want exactly the missing test file reported against H-1, got %q", got)
	}
	paths := make([]string, 0, len(invs[0].Paths))
	for _, c := range invs[0].Paths {
		paths = append(paths, c.Path)
	}
	for _, want := range []string{"internal/cmd/ent_unmake_test.go", "dev/surfaces/x.manifest", "internal/surfaceaudit"} {
		if !slices.Contains(paths, want) {
			t.Errorf("the citation %s was not read; read %q", want, paths)
		}
	}
	if slices.Contains(paths, "internal/cmd/deleted_long_ago_test.go") {
		t.Error("a path in the prose above \"Enforced by:\" was taken as a citation")
	}
}

// TestALawUnderAHeadingThatDoesNotParseIsAnError — review 2026-12-06, lane D,
// M8b: `## H-30: …` (a colon where the dash goes) was not a heading to the
// parser, so the law under it had no site on the invariant surface and needed
// no manifest row; every gate stayed green. Any heading that names a law must
// be the canonical one.
func TestALawUnderAHeadingThatDoesNotParseIsAnError(t *testing.T) {
	for _, heading := range []string{
		"## H-30: Every widget is frobnicated",
		"##H-30 — Every widget is frobnicated",
		"### H-30 — Every widget is frobnicated",
		"## H30 — Every widget is frobnicated",
		// #283 review, P3: case and emphasis.
		"## h-30 — Every widget is frobnicated",
		"## **H-30** — Every widget is frobnicated",
		"**H-30 — Every widget is frobnicated**",
		"__H-30 — Every widget is frobnicated__",
	} {
		root := writeInvariants(t, "# Invariants\n\n## H-1 — A law\n\n"+heading+"\n\n- Enforced by: nothing yet\n")
		if _, err := surfaceaudit.ParseInvariants(root); err == nil || !strings.Contains(err.Error(), "frobnicated") {
			t.Errorf("%q: want a parse error naming the heading, got %v", heading, err)
		}
	}
	root := writeInvariants(t, "# Invariants\n\n## H-30 — Every widget is frobnicated\n\n## H-31 - A plain hyphen is canonical too\n")
	invs, err := surfaceaudit.ParseInvariants(root)
	if err != nil || len(invs) != 2 {
		t.Errorf("canonical headings must parse: %v, %+v", err, invs)
	}
}

// TestDecodeSurfaceIsClosed — every decode site the H-14 sweep cannot see is
// dispositioned.
//
// H-7 states the law as a universal — a decode that yields nothing never
// renders as success — and enforced it with three named tests on the trace
// renderer. TestSweep_EveryDecodeSiteIsChecked derives every json.Unmarshal in
// degeneracy.WirePackages; this gate derives everything that sweep cannot see
// (yaml, decoder constructions, websocket ReadJSON, json decodes outside the
// wire packages or in shapes the sweep cannot record). internal/writer sat in
// the gap: it decoded the live automation config from HA for years, and an
// empty decode rendered as a fictitious full-file diff and as a backup of
// nothing standing in for the user's only undo.
func TestDecodeSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.DecodeSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestDomainDecodeSurfaceIsClosed — every place a domain-specific attribute
// schema can meet a Home Assistant states payload is dispositioned.
//
// H-21 states the law as a universal: the set of entities whose attributes a
// command decodes into a domain-specific schema is a subset of the set it
// renders. `auto ls` and `script ls` decoded all of /api/states into their own
// attribute struct and filtered afterwards, and both died on a live instance
// over an entity neither of them lists. Neither H-7 nor the H-14 sweep governs
// that: both are about decodes that silently yield nothing, and this one fails
// loudly on data it should never have read.
//
// The rule is a conjunction — a domain schema applied to an unfiltered payload
// — so the gate derives all three legs: the attribute schemas, the functions
// that read the whole document, and the functions where a schema meets a
// record. The spec's own census said "exactly two sites — not a guess, a
// derived count"; it was neither, which is what this derives instead.
func TestDomainDecodeSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.DomainDecodeSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestRetrySurfaceIsClosed — every non-idempotent request site declares whether
// its retry policy can duplicate the request.
//
// H-1 states the rule as a universal and cites one test file, which exercises
// the companion client. The HA client is the other half and was never in the
// sentence.
func TestRetrySurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.RetrySurface(repoRoot(t))
	runGate(t, s, err)
}

// TestPreviewSurfaceIsClosed — every --confirm-gated command declares whether
// its preview is machine-readable.
func TestPreviewSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.PreviewSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestMapRangeSurfaceIsClosed — every range over a Go map in the module's
// non-test sources declares whether its iteration order can reach rendered
// output, and how that is prevented.
//
// H-16 states the rule as a universal and cited three commands. The other
// map walks were swept by hand once (2026-07-26), the sweep found the
// `companion wireguard status` defect, and nothing ever re-ran it — so the
// 29th map-range would have arrived carrying the same risk with no gate in
// its way. This is that re-run, standing.
func TestMapRangeSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.MapRangeSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestEffectiveAreaSurfaceIsClosed — H-8's effective area (an entity's own
// area, else its device's) has one implementation, registry.Index
// (D-392). Every function that reads both an entity row's and a device row's
// area is a site; outside internal/registry a site cannot be proven, only
// exempted with why it computes something other than the effective area.
//
// The review of 2026-12-06 found four copies of the rule (C1) and nothing
// tying them together; this surface found the fifth.
func TestEffectiveAreaSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.EffectiveAreaSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestSharedStateSurfaceIsClosed — every function in the module's non-test
// sources that can destroy a file says whether the file was somebody else's.
//
// H-26 states the rule as a universal, and the live-fire run found it broken
// in three places at once: the automation backup, the script backup and the
// dashboard snapshot each named their file from a clock at one-second
// resolution and wrote it with a call that truncates. Three sites, one defect,
// and each would have been fixed alone in the place it was reported — the
// exact shape of the four defects this package's doc comment opens with.
//
// The census is every destroyer rather than every destroyer under an instance
// directory, because deciding which paths are "inside" one is a heuristic over
// string building, and a heuristic that misses is silent.
func TestSharedStateSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.SharedStateSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestAutomationRefSurfaceIsClosed — every command entrypoint that takes an
// automation reference hands it to the one shared resolver, or is
// dispositioned for not doing so.
//
// D-1 (docs/decisions.md): an automation is addressed by its config `id:`, its
// alias, or its entity_id, everywhere; the config id is the canonical printed
// form. The resolver that makes all forms equivalent is resolve.Resolver.AutomationRef, and
// a command that looks its target up some narrower way is the mechanism behind
// both prior half-fixes: `auto diff`/`auto apply` refusing the id `auto ls`
// prints (issue #94), and `auto rollback` matching the raw reference against
// backup filenames keyed by config id (R2's sibling, found by this gate —
// watched red on internal/cmd/rollback.go:runRollback before the fix).
func TestAutomationRefSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.AutomationRefSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestScriptRefSurfaceIsClosed — every command entrypoint that takes a script
// reference hands it to resolve.Resolver.ScriptRef (D-295, D-298). `script cat` and
// `script delete` took only the bare config key, `script show` and `script
// run` only script.<key>, so the entity_id a UI rename leaves and the form
// `ref scan` prints each failed somewhere (#227).
func TestScriptRefSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.ScriptRefSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestTemplateRefSurfaceIsClosed — every command entrypoint that takes a
// template reference hands it to resolve.Resolver.TemplateRef (D-296, D-298): `tpl
// delete <entity_id>` used to 404 on the companion as an unknown unique_id
// (#220).
func TestTemplateRefSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.TemplateRefSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestResultSurfaceIsClosed — every --confirm-gated command declares whether
// its confirmed OUTCOME is machine-readable.
//
// TestPreviewSurfaceIsClosed above is the same law one branch over, and the two
// being separate tests is the point: the preview half was closed by a fix whose
// scope was the word "preview", and the identical omission on the confirmed
// path survived it in fourteen commands, including the flagship write. The
// dry-run/confirm pair is one surface with two branches; a gate on one of them
// is a gate on half a law.
func TestResultSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.ResultSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestAttributedSurfaceIsClosed — every listing-row field filled from a Go
// constant declares why that constant is not a claim about the object.
//
// Finding #104: `helper ls` reported a `source` column that described its own
// control flow. Every row the companion's YAML read had not produced was
// labelled `storage`, so on an instance configuring helpers inline in
// configuration.yaml — where that read returns nothing — all 222 helpers were
// announced as created in the Home Assistant UI. The wire had carried the
// answer (`editable`) the whole time, in the same payload.
//
// Like TestResultSurfaceIsClosed this is a violation surface: zero sites is the
// goal, so runGate's emptiness alarm is off and
// TestAttributedExtractorFlagsAnInventedField guards the derivation instead.
func TestAttributedSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.AttributedSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestTruncationSurfaceIsClosed — every place that shortens a string for a
// reader is dispositioned.
//
// Finding #14 named one of six such sites. The other five did the same thing in
// the same shape, and two of them put the result straight into `--json`:
// `ent ls` reported `"state": "2026-07-31T03:13:..."` for 76 of the reference
// instance's 4486 entities, and `trace show`'s condensed step carried the last
// forty characters of a failure. Nothing could have said how many there were.
func TestTruncationSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.TruncationSurface(repoRoot(t))
	runGate(t, s, err)
}
