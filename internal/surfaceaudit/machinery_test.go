package surfaceaudit_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/surfaceaudit"
)

// writeManifest lays out a throwaway repo root holding one manifest.
func writeManifest(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, surfaceaudit.ManifestDir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "demo.manifest"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func siteSurface(keys ...string) surfaceaudit.Surface {
	s := surfaceaudit.Surface{Name: "demo", Rule: "demo rule"}
	for _, k := range keys {
		s.Sites = append(s.Sites, surfaceaudit.Site{Key: k, File: "f.go", Line: 1, Note: "note"})
	}
	return s
}

func allProofsExist(string) bool { return true }
func noProofsExist(string) bool  { return false }
func longReason(kind string) string {
	return kind + ": this reason is deliberately long enough to satisfy the minimum"
}

// TestCheckFailsOnAnUndispositionedSite is the closure property itself: a site
// the manifest does not mention must fail, because that is the state every
// missed fix was in.
func TestCheckFailsOnAnUndispositionedSite(t *testing.T) {
	root := writeManifest(t, "#ceiling 0\nknown = "+longReason("exempt")+"\n")
	m, err := surfaceaudit.LoadManifest(root, "demo")
	if err != nil {
		t.Fatal(err)
	}
	res := surfaceaudit.Check(siteSurface("known", "forgotten"), m, allProofsExist)
	if !res.Failed() {
		t.Fatal("a site nobody dispositioned passed the gate")
	}
	if len(res.Unclassified) != 1 || res.Unclassified[0].Key != "forgotten" {
		t.Errorf("want the one unclassified site to be 'forgotten', got %+v", res.Unclassified)
	}
	if !strings.Contains(res.Report(), "forgotten = debt:") {
		t.Errorf("the report must print the manifest line to add:\n%s", res.Report())
	}
}

// TestCheckFailsOnAPhantomProof — a disposition naming a test that does not
// exist is the mechanism that turns an "Enforced by:" list into decoration.
func TestCheckFailsOnAPhantomProof(t *testing.T) {
	root := writeManifest(t, "#ceiling 0\nknown = proven: TestThatWasDeleted\n")
	m, err := surfaceaudit.LoadManifest(root, "demo")
	if err != nil {
		t.Fatal(err)
	}
	res := surfaceaudit.Check(siteSurface("known"), m, noProofsExist)
	if !res.Failed() || len(res.Phantom) != 1 {
		t.Fatalf("a proof that does not exist passed the gate: %+v", res)
	}
	if res.Proven != 0 {
		t.Errorf("a phantom must not be counted as proven, got %d", res.Proven)
	}
}

// TestCheckFailsOnAStaleEntry — a ledger that describes code which is gone has
// stopped describing the code, whatever the line's kind: a proven row whose
// site is gone is as stale as an exempt one, and its proof existing does not
// keep it alive.
func TestCheckFailsOnAStaleEntry(t *testing.T) {
	for _, line := range []string{
		"gone = proven: TestThatStillExists",
		"gone = " + longReason("exempt"),
		"gone = " + longReason("debt"),
	} {
		root := writeManifest(t, "#ceiling 1\n"+line+"\n")
		m, err := surfaceaudit.LoadManifest(root, "demo")
		if err != nil {
			t.Fatal(err)
		}
		res := surfaceaudit.Check(siteSurface(), m, allProofsExist)
		if !res.Failed() || len(res.Stale) != 1 {
			t.Errorf("%q: a stale disposition passed the gate: %+v", line, res)
		}
	}
}

// TestCheckRejectsAThinReason — `exempt: n/a` is the idiom this is here to stop
// from forming, in both the exempt and the debt directions.
func TestCheckRejectsAThinReason(t *testing.T) {
	for _, kind := range []string{"exempt", "debt"} {
		t.Run(kind, func(t *testing.T) {
			root := writeManifest(t, "#ceiling 9\nknown = "+kind+": n/a\n")
			m, err := surfaceaudit.LoadManifest(root, "demo")
			if err != nil {
				t.Fatal(err)
			}
			res := surfaceaudit.Check(siteSurface("known"), m, allProofsExist)
			if !res.Failed() || len(res.ThinReason) != 1 {
				t.Fatalf("%q with a two-character reason passed the gate: %+v", kind, res)
			}
		})
	}
}

// TestDebtIsLegalUpToTheCeiling — recorded debt passes at the ceiling, and one
// more does not.
//
// The asymmetry is the design. Writing a reason into the ledger and raising a
// number is a visible act with an author; forgetting a site is not an act at
// all, and that is the only difference between debt and the thing this package
// exists to prevent.
func TestDebtIsLegalUpToTheCeiling(t *testing.T) {
	body := "#ceiling 1\na = " + longReason("debt") + "\n"
	root := writeManifest(t, body)
	m, err := surfaceaudit.LoadManifest(root, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if res := surfaceaudit.Check(siteSurface("a"), m, allProofsExist); res.Failed() {
		t.Fatalf("debt within the ceiling failed the gate:\n%s", res.Report())
	}

	body += "b = " + longReason("debt") + "\n"
	root = writeManifest(t, body)
	m, err = surfaceaudit.LoadManifest(root, "demo")
	if err != nil {
		t.Fatal(err)
	}
	res := surfaceaudit.Check(siteSurface("a", "b"), m, allProofsExist)
	if !res.Failed() {
		t.Fatal("debt over the ceiling passed the gate")
	}
	if !strings.Contains(res.Report(), "exceeds the ceiling") {
		t.Errorf("the report must say the ceiling was exceeded:\n%s", res.Report())
	}
}

// TestCeilingAboveTheDebtIsRed — D-374: a ceiling is the live debt count,
// never headroom. confirm sat at 22 debt rows under `#ceiling 30` (review
// 2026-12-06, lane D), so eight more debt rows could land without the edit to
// the number that was meant to be the visible act; proving a site left the
// ceiling where it was, and the slack grew.
func TestCeilingAboveTheDebtIsRed(t *testing.T) {
	for _, tc := range []struct {
		body  string
		sites []string
	}{
		{"#ceiling 2\na = " + longReason("debt") + "\n", []string{"a"}},
		{"#ceiling 1\na = proven: TestA\n", []string{"a"}},
	} {
		root := writeManifest(t, tc.body)
		m, err := surfaceaudit.LoadManifest(root, "demo")
		if err != nil {
			t.Fatal(err)
		}
		res := surfaceaudit.Check(siteSurface(tc.sites...), m, allProofsExist)
		if !res.Failed() {
			t.Errorf("%q: a ceiling above the live debt passed the gate", tc.body)
			continue
		}
		want := fmt.Sprintf("lower it: '#ceiling %d'", len(res.Debt))
		if !strings.Contains(res.Report(), want) {
			t.Errorf("%q: the report must name the ceiling to write (%s):\n%s", tc.body, want, res.Report())
		}
	}
}

// TestCeilingAdviceWaitsForTheRowsAbove — #283 review, P3: a debt row whose
// count changed is stale until its key is renamed, so the live debt drops
// below the ceiling. "lower it" would then contradict "carry the row forward";
// the report says to settle the rows first, and stays red.
func TestCeilingAdviceWaitsForTheRowsAbove(t *testing.T) {
	root := writeManifest(t, "#ceiling 1\nf.go:run ×2 = "+longReason("debt")+"\n")
	m, err := surfaceaudit.LoadManifest(root, "demo")
	if err != nil {
		t.Fatal(err)
	}
	res := surfaceaudit.Check(siteSurface("f.go:run ×3"), m, allProofsExist)
	if !res.Failed() || len(res.Recounted) != 1 {
		t.Fatalf("want a red recount, got failed=%v recounted=%d", res.Failed(), len(res.Recounted))
	}
	report := res.Report()
	if strings.Contains(report, "lower it") {
		t.Errorf("the report asks to lower the ceiling while the debt row is being carried forward:\n%s", report)
	}
	if !strings.Contains(report, "settle") {
		t.Errorf("the report does not say the ceiling waits for the rows above:\n%s", report)
	}
}

// TestRecountedSiteAsksForAReasonNotADeletion — review 2026-12-06 of #281
// (P3): a function keyed `×2` that grows a third walk, or loses one to a
// helper, is one site whose count changed. The gate is red either way (D-371);
// what it asks for decides whether the reason gets re-read. "delete the line"
// plus "= debt: <why nothing proves this>" invites throwing away a considered
// exemption and filing debt; the report has to say the count changed and carry
// the old row forward for re-justification.
func TestRecountedSiteAsksForAReasonNotADeletion(t *testing.T) {
	const reason = "the walk feeds a sort before anything renders it"
	for _, tc := range []struct{ old, now string }{
		{"f.go:run ×2", "f.go:run ×3"}, // a third walk added
		{"f.go:run ×2", "f.go:run"},    // one walk moved into a helper
		{"f.go:run", "f.go:run ×2"},    // a second walk beside a row written for one
	} {
		root := writeManifest(t, "#ceiling 0\n"+tc.old+" = exempt: "+reason+"\n")
		m, err := surfaceaudit.LoadManifest(root, "demo")
		if err != nil {
			t.Fatal(err)
		}
		res := surfaceaudit.Check(siteSurface(tc.now), m, allProofsExist)
		if !res.Failed() || len(res.Stale) != 1 || len(res.Unclassified) != 1 {
			t.Errorf("%s → %s: a changed count must stay red as stale + unclassified: %+v", tc.old, tc.now, res)
			continue
		}
		if len(res.Recounted) != 1 || res.Recounted[0].OldKey != tc.old || res.Recounted[0].NewKey != tc.now {
			t.Errorf("%s → %s: not paired as a recount: %+v", tc.old, tc.now, res.Recounted)
		}
		_, o := surfaceaudit.SplitCountedKey(tc.old)
		_, n := surfaceaudit.SplitCountedKey(tc.now)
		rep := res.Report()
		for _, want := range []string{
			fmt.Sprintf("count changed %d→%d", o, n),
			"re-justify the reason",
			tc.now + " = exempt: " + reason,
		} {
			if !strings.Contains(rep, want) {
				t.Errorf("%s → %s: the report lacks %q:\n%s", tc.old, tc.now, want, rep)
			}
		}
		for _, banned := range []string{"delete the line", tc.now + " = debt:"} {
			if strings.Contains(rep, banned) {
				t.Errorf("%s → %s: the report still says %q for a recounted site:\n%s", tc.old, tc.now, banned, rep)
			}
		}
	}

	// A different site in the same file is no recount: the stale row is
	// gone and the new one is new.
	root := writeManifest(t, "#ceiling 0\nf.go:run ×2 = exempt: "+reason+"\n")
	m, err := surfaceaudit.LoadManifest(root, "demo")
	if err != nil {
		t.Fatal(err)
	}
	res := surfaceaudit.Check(siteSurface("f.go:walk"), m, allProofsExist)
	if len(res.Recounted) != 0 || !strings.Contains(res.Report(), "delete the line") {
		t.Errorf("two different sites were paired as a recount: %+v\n%s", res.Recounted, res.Report())
	}
}

// TestManifestWithoutACeilingIsAnError — a surface that never states how much
// debt it tolerates would accept any amount silently.
func TestManifestWithoutACeilingIsAnError(t *testing.T) {
	root := writeManifest(t, "known = "+longReason("exempt")+"\n")
	if _, err := surfaceaudit.LoadManifest(root, "demo"); err == nil {
		t.Fatal("a manifest with no ceiling line loaded without complaint")
	}
}

// TestManifestRejectsADuplicateKey — two dispositions for one site means one of
// them is not being read, and which one is an accident of file order.
func TestManifestRejectsADuplicateKey(t *testing.T) {
	root := writeManifest(t, "#ceiling 0\nk = "+longReason("exempt")+"\nk = proven: TestX\n")
	_, err := surfaceaudit.LoadManifest(root, "demo")
	if err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("want a duplicate-key error, got %v", err)
	}
}

// TestCheckRefusesAnotherSurfacesClosureGateAsProof — D-370: a `proven:` that
// names a `Test…SurfaceIsClosed` gate proves only that the gate's own surface
// has rows. Seven flagcontract rows cited one, and name existence accepted
// them (review 2026-12-06, M14). The invariant ledger is the exception: there
// the claim IS that a gate quantifies over the law's set.
func TestCheckRefusesAnotherSurfacesClosureGateAsProof(t *testing.T) {
	root := writeManifest(t, "#ceiling 0\nknown = proven: TestUnmakeSurfaceIsClosed\n")
	m, err := surfaceaudit.LoadManifest(root, "demo")
	if err != nil {
		t.Fatal(err)
	}
	res := surfaceaudit.Check(siteSurface("known"), m, allProofsExist)
	if !res.Failed() || len(res.Misbound) != 1 {
		t.Fatalf("a closure gate cited as a site's proof passed: misbound %v", res.Misbound)
	}
	if !strings.Contains(res.Report(), "misbound") {
		t.Errorf("the report does not name the misbound proof:\n%s", res.Report())
	}
	inv := siteSurface("known")
	inv.Name = "invariant"
	if res := surfaceaudit.Check(inv, m, allProofsExist); res.Failed() {
		t.Errorf("the invariant ledger may cite a closure gate:%s", res.Report())
	}
}

// TestCheckRefusesAProofTheExtractorRefutes — D-370: a site the extractor has
// already seen break the rule (a retry loop that never asks httpretry, a
// listing with no --pattern) carries RefuseProven, and no test can prove it.
func TestCheckRefusesAProofTheExtractorRefutes(t *testing.T) {
	root := writeManifest(t, "#ceiling 0\nknown = proven: TestSomethingReal\n")
	m, err := surfaceaudit.LoadManifest(root, "demo")
	if err != nil {
		t.Fatal(err)
	}
	s := siteSurface("known")
	s.Sites[0].RefuseProven = "the extractor saw the rule fail here"
	res := surfaceaudit.Check(s, m, allProofsExist)
	if !res.Failed() || len(res.Misbound) != 1 || !strings.Contains(res.Misbound[0], "saw the rule fail") {
		t.Fatalf("a proven row on a refuted site passed: misbound %v", res.Misbound)
	}
	root = writeManifest(t, "#ceiling 0\nknown = "+longReason("exempt")+"\n")
	if m, err = surfaceaudit.LoadManifest(root, "demo"); err != nil {
		t.Fatal(err)
	}
	if res := surfaceaudit.Check(s, m, allProofsExist); res.Failed() {
		t.Errorf("an exempt row on a refuted site is legal:%s", res.Report())
	}
}

// TestResultExtractorFollowsTheWriterOneHop — D-372. Three `companion
// wireguard` writes render their result through writeWireguardAction; the
// extractor stopped at the run function, so a prose line above that helper's
// --json branch passed every gate (review 2026-12-06, M1d). One hop is
// followed: the writer handed unguarded to a same-package function is the
// command's stdout there too. A helper called only under a --json guard, and
// a helper that guards itself, stay quiet.
func TestResultExtractorFollowsTheWriterOneHop(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "internal", "cmd")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	src := `package cmd

func runUp(ctx context.Context, w io.Writer) error {
	if !flagUpConfirm {
		return dryRun("up").render(w)
	}
	return writeAction(w, "up")
}

func runDown(ctx context.Context, w io.Writer) error {
	if !flagDownConfirm {
		return dryRun("down").render(w)
	}
	return writeAction(w, "down")
}

func writeAction(w io.Writer, what string) error {
	fmt.Fprintln(w, "done")
	if flagJSON {
		return writeJSON(w, what)
	}
	fmt.Fprintln(w, what)
	return nil
}

func runGuardedHelper(ctx context.Context, w io.Writer) error {
	if !flagGuardedConfirm {
		return dryRun("guarded").render(w)
	}
	return writeGuarded(w)
}

func writeGuarded(out io.Writer) error {
	if flagJSON {
		return writeJSON(out, "ok")
	}
	fmt.Fprintln(out, "ok")
	return nil
}

func runCallsHelperUnderJSON(ctx context.Context, w io.Writer) error {
	if !flagUnderConfirm {
		return dryRun("under").render(w)
	}
	if !flagJSON {
		return writeProse(w)
	}
	return writeJSON(w, "ok")
}

func writeProse(w io.Writer) error {
	fmt.Fprintln(w, "prose")
	return nil
}
`
	if err := os.WriteFile(filepath.Join(dir, "hop.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := surfaceaudit.ResultSurface(root)
	if err != nil {
		t.Fatalf("deriving: %v", err)
	}
	if len(s.Sites) != 1 || !strings.Contains(s.Sites[0].Key, ":writeAction:") {
		keys := make([]string, 0, len(s.Sites))
		for _, site := range s.Sites {
			keys = append(keys, site.Key)
		}
		t.Fatalf("want exactly the helper's unguarded prose flagged, once, got %v", keys)
	}
	for _, caller := range []string{"runUp", "runDown"} {
		if !strings.Contains(s.Sites[0].Note, caller) {
			t.Errorf("the helper's site does not name its caller %s: %q", caller, s.Sites[0].Note)
		}
	}
}

// TestCountedKeyNamesTheOccurrences — D-371: one occurrence keeps the bare
// key, so a manifest row written before counts existed still binds; a second
// occurrence is a different key.
func TestCountedKeyNamesTheOccurrences(t *testing.T) {
	if got := surfaceaudit.CountedKey("f.go:run", 1); got != "f.go:run" {
		t.Errorf("one occurrence: %q", got)
	}
	if got := surfaceaudit.CountedKey("f.go:run", 2); got != "f.go:run ×2" {
		t.Errorf("two occurrences: %q", got)
	}
}

// TestTruncationSiteCountsItsCuts — D-371 for the truncation surface: a
// function that makes two cuts is keyed `×2`, so an exempt row written for its
// one cut does not absorb a second added beside it. Without this fixture the
// count could be dropped from the key (`_ = count[fn]`) and every test stayed
// green (review 2026-12-06 of #281, P3).
func TestTruncationSiteCountsItsCuts(t *testing.T) {
	root := writeModule(t, map[string]string{"internal/x/x.go": `package x

func twice(a, b string) (string, string) {
	return a[:3] + "...", b[:3] + "…"
}

func once(a string) string { return a[:3] + "..." }

func none(a string) string { return a + "." }
`})
	s, err := surfaceaudit.TruncationSurface(root)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(s.Sites))
	for _, site := range s.Sites {
		keys = append(keys, site.Key)
	}
	if want := []string{"internal/x/x.go:once", "internal/x/x.go:twice ×2"}; !slices.Equal(keys, want) {
		t.Errorf("truncation sites %q, want %q", keys, want)
	}
}

// TestExtractorsFindTheirOwnPackage — every extractor is run against this
// repository and must return a non-empty surface.
//
// An extractor that has stopped matching passes its gate forever while proving
// nothing, which is the failure mode a closure gate is most exposed to: it
// looks green precisely because it sees nothing.
//
// An extractor whose surface has several independently derived legs names one
// site per leg. A single canonical key would leave the other legs free to stop
// matching in silence, which is the same blind spot one level up.
func TestExtractorsFindTheirOwnPackage(t *testing.T) {
	root := repoRoot(t)
	for _, tc := range []struct {
		name     string
		derive   func(string) (surfaceaudit.Surface, error)
		wantKeys []string
	}{
		{"clock", surfaceaudit.ClockSurface, []string{"internal/clock/render.go:Short"}},
		// runDashGrep, not runCCShow: `cc show` was the anchor until it grew a
		// real resolver (finding #18) and correctly left the surface. An anchor
		// has to be a site the surface holds for a durable reason, and
		// `dash grep`'s is structural — its argument is a search value, so there
		// is nothing for it to resolve and nothing that would remove it.
		{"target", surfaceaudit.TargetSurface, []string{"internal/cmd/dash.go:runDashGrep"}},
		// runRefScan reads BOTH partial-capable sources — the companion's config
		// walk and the dashboard walk — so it is the site that would survive
		// either derivation pass breaking on its own, and the one #34 was
		// reported against.
		{"partialscope", surfaceaudit.PartialScopeSurface, []string{"internal/cmd/ref.go:runRefScan"}},
		{"invariant", surfaceaudit.InvariantSurface, []string{"H-17"}},
		// format.Clip is the one shortening the product is supposed to have, so
		// an extractor that stopped matching would take the whole surface with
		// it and still look green (it would report "nothing shortens anything").
		{"truncation", surfaceaudit.TruncationSurface, []string{"internal/format/format.go:Clip"}},
		// The named site is the one the maprange surface exists for: the walk
		// that rendered one arbitrary entry of a map for a whole release.
		{"maprange", surfaceaudit.MapRangeSurface, []string{"internal/cmd/wireguard_cmd.go:writeWireguardMonitor"}},
		{"decode", surfaceaudit.DecodeSurface, []string{"internal/writer/writer.go:(*Writer).remoteEntry"}},
		// The three backup writers this surface was built for. Naming all three
		// is the point: each was a separate fix in a separate release before
		// H-26, and an extractor that found only one would look green while
		// proving a third of the rule.
		// backupfile.Write is the one writer the three backup sites were
		// collapsed into, so an extractor that stopped matching would take the
		// whole rule with it; the other two are independent packages, so a
		// derivation that silently narrowed to one of them is caught too.
		{"sharedstate", surfaceaudit.SharedStateSurface, []string{
			"internal/backupfile/backupfile.go:Write",
			"internal/manual/state.go:saveState",
			"pkg/ids/ids.go:writeFileAtomic",
		}},
		// One key per transport kind, because the two legs are derived
		// independently and the defect was in exactly one of them: the shared
		// HTTP client both REST callers now build, and the websocket dialer that
		// had its own constants and was the site of #73.
		{"transport", surfaceaudit.TransportSurface, []string{
			"internal/haapi/transport.go:HTTPClient:http.Client",
			"internal/haapi/websocket.go:(*WSClient).connect:websocket.Dialer",
		}},
		// The two retry helpers the REST clients route every request through,
		// each gated by the shared predicate. Naming both is the point: H-1 was
		// enforced against one client for months while the other retried every
		// POST, and a derivation that found one helper would look green while
		// proving half the rule.
		{"retry", surfaceaudit.RetrySurface, []string{
			"internal/haapi/client.go:(*Client).doWithRetry [gated by httpretry]",
			"internal/companion/client.go:(*Client).doWithRetry [gated by httpretry]",
		}},
		// The one implementation of H-8, and a site that touches both kinds
		// of area for another reason: an extractor that matched only one of
		// the two row shapes it classifies would lose both (D-392).
		{"effectivearea", surfaceaudit.EffectiveAreaSurface, []string{
			"internal/registry/registry.go:(*Index).EffectiveAreaID",
			"internal/policy/reqmap/tplreads.go:entitiesIn",
		}},
		// One key per leg: the schema, the whole-payload read, and the join.
		// fetchAutomations is the site H-21 was written for — the listing that
		// died on an entity it does not list.
		{"domaindecode", surfaceaudit.DomainDecodeSurface, []string{
			"internal/cmd/auto.go:automationEntity.attributes cmd.automationAttributes",
			"internal/cmd/ent.go:runEntLs",
			"internal/cmd/auto.go:fetchAutomations",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := tc.derive(root)
			if err != nil {
				t.Fatalf("deriving: %v", err)
			}
			keys := make([]string, 0, len(s.Sites))
			for _, site := range s.Sites {
				// A per-function key carries its occurrence count (D-371),
				// an effectivearea exemption the digest of its code (D-393);
				// what this test asks is whether the function is found.
				base, _, _ := strings.Cut(site.Key, " ×")
				base, _, _ = strings.Cut(base, "@")
				keys = append(keys, base)
			}
			for _, want := range tc.wantKeys {
				if !slices.Contains(keys, want) {
					t.Errorf("the %s extractor no longer finds %q — it has stopped matching the code it audits.\nfound: %v",
						tc.name, want, keys)
				}
			}
		})
	}
}

// TestAutomationRefExtractorFlagsAnUnresolvedTarget guards the autoref
// violation surface the way TestPreviewExtractorFlagsAHandRolledPlan guards
// the preview one: the surface is legitimately empty, so a non-empty check
// cannot tell a healthy gate from an extractor that stopped matching. Feed it
// a known-bad function and require exactly that one flagged — including the
// helper-hop case, so a wrapper like resolveAutomationConfigID keeps counting
// as resolution.
func TestAutomationRefExtractorFlagsAnUnresolvedTarget(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "internal", "cmd")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	src := `package cmd

func resolveAutomationConfigID(ctx context.Context, r *resolve.Resolver, ref string) string {
	if t, _ := r.AutomationRef(ctx, "show", ref); t.Matched {
		return t.Key
	}
	return ref
}

func runAutoDirect(ctx context.Context, w io.Writer, autoID string) error {
	_, _ = sessionOf(ctx).resolver(nil, nil).AutomationRef(ctx, "show", autoID)
	return nil
}

func runAutoLookalike(ctx context.Context, w io.Writer, autoID string) error {
	return resolveAutomation(autoID) // a function of the resolver's old name is not the resolver
}

func runAutoViaHelper(ctx context.Context, w io.Writer, automationID string) error {
	_ = resolveAutomationConfigID(ctx, nil, automationID)
	return nil
}

func runAutoBareLookup(ctx context.Context, w io.Writer, autoID string) error {
	return findBackup(autoID)
}

func runScriptShow(ctx context.Context, w io.Writer, scriptID string) error {
	return nil // not an automation reference; must not be swept in
}
`
	if err := os.WriteFile(filepath.Join(dir, "thing.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	// The surface now reads docs/manual.md as well — the sentence that MAKES the
	// promise is the second derivation, after the first (a parameter-name
	// convention) missed `trace show` for a release (#66). The fixture tree needs
	// the claim for the same reason it needs a thing.go: an extractor is being
	// exercised, so both of its inputs have to be there.
	docs := filepath.Join(root, "docs")
	if err := os.MkdirAll(docs, 0o750); err != nil {
		t.Fatal(err)
	}
	claim := "**Automation identifiers:** every command that takes an automation — " +
		"`auto show|cat` — accepts any of its interchangeable names.\n"
	if err := os.WriteFile(filepath.Join(docs, "manual.md"), []byte(claim), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := surfaceaudit.AutomationRefSurface(root)
	if err != nil {
		t.Fatalf("deriving: %v", err)
	}
	keys := make([]string, 0, len(s.Sites))
	for _, site := range s.Sites {
		keys = append(keys, site.Key)
	}
	if len(keys) != 2 || !strings.HasSuffix(keys[0], ":runAutoBareLookup") || !strings.HasSuffix(keys[1], ":runAutoLookalike") {
		t.Errorf("want exactly the unresolved automation targets flagged, got %v", keys)
	}
}

// TestScriptRefExtractorFlagsAnUnresolvedTarget and its template sibling guard
// the scriptref and tplref violation surfaces as the automation one is
// guarded: each is legitimately empty, so only a known-bad fixture can tell a
// healthy gate from an extractor that stopped matching. Each fixture has one
// entrypoint per derivation that resolves (directly, through a helper hop), one
// that does not, one promised only by the manual's wrapped span, and one of
// another family that must not be swept in.
func TestScriptRefExtractorFlagsAnUnresolvedTarget(t *testing.T) {
	src := `package cmd

func scriptKeyFor(ctx context.Context, r *resolve.Resolver, ref string) string {
	t, _ := r.ScriptRef(ctx, "show", ref)
	return t.Key
}

func runScriptDirect(ctx context.Context, w io.Writer, scriptID string) error {
	_, _ = newResolver(nil, nil).ScriptRef(ctx, "show", scriptID)
	return nil
}

func runScriptViaHelper(ctx context.Context, w io.Writer, scriptRef string) error {
	_ = scriptKeyFor(ctx, nil, scriptRef)
	return nil
}

func runScriptBare(ctx context.Context, w io.Writer, scriptID string) error {
	return getDef(scriptID)
}

func runScriptRun(ctx context.Context, w io.Writer, id string) error {
	return getDef(id) // promised by the manual only
}

func runAutoShow(ctx context.Context, w io.Writer, autoID string) error {
	return nil // not a script reference; must not be swept in
}
`
	claim := "**Script identifiers:** every command that takes a script — `script\nrun|show` — accepts any of its names.\n"
	assertRefExtractor(t, surfaceaudit.ScriptRefSurface, src, claim, ":runScriptBare", ":runScriptRun")
}

func TestTemplateRefExtractorFlagsAnUnresolvedTarget(t *testing.T) {
	src := `package cmd

func runTplCat(ctx context.Context, w io.Writer, tplRef string) error {
	_, _ = sessionOf(ctx).resolver(nil, cc).TemplateRef(ctx, "cat", tplRef)
	return nil
}

func runTplBare(ctx context.Context, w io.Writer, tplRef string) error {
	return getTemplate(tplRef)
}

func runTplDelete(ctx context.Context, w io.Writer, uniqueID string) error {
	return getTemplate(uniqueID) // promised by the manual only
}

func runScriptShow(ctx context.Context, w io.Writer, scriptID string) error {
	return nil // not a template reference; must not be swept in
}
`
	claim := "**Template identifiers:** every command that takes a template — `tpl\ncat|delete` — accepts any of its names.\n"
	assertRefExtractor(t, surfaceaudit.TemplateRefSurface, src, claim, ":runTplBare", ":runTplDelete")
}

// assertRefExtractor writes src and the manual claim into a fixture tree and
// requires exactly the want sites (key suffixes) flagged.
func assertRefExtractor(t *testing.T, derive func(string) (surfaceaudit.Surface, error), src, claim string, want ...string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "internal", "cmd")
	docs := filepath.Join(root, "docs")
	for _, d := range []string{dir, docs} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "thing.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docs, "manual.md"), []byte(claim), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := derive(root)
	if err != nil {
		t.Fatalf("deriving: %v", err)
	}
	keys := make([]string, 0, len(s.Sites))
	for _, site := range s.Sites {
		keys = append(keys, site.Key)
	}
	if len(keys) != len(want) {
		t.Fatalf("want exactly %v flagged, got %v", want, keys)
	}
	for i, suffix := range want {
		if !strings.HasSuffix(keys[i], suffix) {
			t.Errorf("site %d: want …%s, got %s (all: %v)", i, suffix, keys[i], keys)
		}
	}
}

// TestPreviewExtractorFlagsAHandRolledPlan guards the one violation surface,
// which is legitimately empty and therefore cannot be guarded by a non-empty
// check.
//
// Without this the extractor could stop matching — a renamed dryRun, a changed
// entrypoint convention — and the gate would pass forever while proving
// nothing, which is the failure mode a closure gate is most exposed to.
func TestPreviewExtractorFlagsAHandRolledPlan(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "internal", "cmd")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	src := `package cmd

func dryRun(string) *plan { return nil }

func runThingProperly(w int) error {
	if !flagThingConfirm {
		return dryRun("do the thing").render(w)
	}
	return nil
}

func runThingByHand(w int) error {
	if !flagThingConfirm {
		printf(w, "dry-run: would do the thing\n")
		return nil
	}
	return nil
}
`
	if err := os.WriteFile(filepath.Join(dir, "thing.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := surfaceaudit.PreviewSurface(root)
	if err != nil {
		t.Fatalf("deriving: %v", err)
	}
	keys := make([]string, 0, len(s.Sites))
	for _, site := range s.Sites {
		keys = append(keys, site.Key)
	}
	if len(keys) != 1 || !strings.HasSuffix(keys[0], ":runThingByHand") {
		t.Errorf("want exactly the hand-rolled preview flagged, got %v", keys)
	}
}

// TestDecodeExtractorSeesEveryForm pins the decode surface's detections and —
// just as load-bearing — its one exclusion, against a synthetic tree.
//
// Every form is a way a decode has entered this module or could enter it
// without ever spelling `json.Unmarshal`: an aliased encoding/json import, a
// yaml unmarshal, a decoder construction, gorilla's ReadJSON, and a dot import
// that strips the qualifier. The exclusion boundary matters in both
// directions: a plain `json.Unmarshal(b, &v)` inside a wire package belongs to
// the H-14 sweep and must NOT be double-flagged here, while the same call with
// a target the sweep cannot name (and no degeneracy.Check in the function) is
// invisible to the sweep and MUST land here instead of nowhere.
func TestDecodeExtractorSeesEveryForm(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("internal/format/x.go", `package format

import (
	ej "encoding/json"
	"gopkg.in/yaml.v3"
)

func aliased(b []byte) { var v map[string]any; _ = ej.Unmarshal(b, &v) }
func viaYAML(b []byte) { var v map[string]any; _ = yaml.Unmarshal(b, &v) }
func viaDecoder(r reader) { _ = ej.NewDecoder(r) }
func viaWS(c conn) { var v map[string]any; _ = c.ReadJSON(&v) }
`)
	write("internal/cmd/x.go", `package cmd

import (
	"encoding/json"

	"gopkg.in/yaml.v3"
)

func sweptJSON(b []byte) { var v map[string]any; _ = json.Unmarshal(b, &v) }
func unsweepableTarget(b []byte) { _ = json.Unmarshal(b, mk()) }
func yamlInWirePackage(b []byte) { var v map[string]any; _ = yaml.Unmarshal(b, &v) }
`)
	write("internal/other/dot.go", `package other

import . "encoding/json"

func viaDot(b []byte) { var v map[string]any; _ = Unmarshal(b, &v) }
`)

	s, err := surfaceaudit.DecodeSurface(root)
	if err != nil {
		t.Fatalf("deriving: %v", err)
	}
	got := map[string]bool{}
	for _, site := range s.Sites {
		got[site.Key] = true
	}
	for _, want := range []string{
		"internal/format/x.go:aliased",
		"internal/format/x.go:viaYAML",
		"internal/format/x.go:viaDecoder",
		"internal/format/x.go:viaWS",
		"internal/cmd/x.go:unsweepableTarget",
		"internal/cmd/x.go:yamlInWirePackage",
		"internal/other/dot.go:import encoding/json",
	} {
		if !got[want] {
			t.Errorf("the decode extractor no longer finds %q — that form can now enter the module unexamined.\nfound: %v", want, got)
		}
	}
	if got["internal/cmd/x.go:sweptJSON"] {
		t.Error("a sweep-governed json.Unmarshal in a wire package was flagged here too — the surface would demand a second ledger entry for every site the H-14 sweep already derives")
	}
}

// TestResultExtractorFlagsProseOnConfirm guards the result violation surface,
// which is empty by design and therefore cannot be guarded by a non-empty
// check.
//
// The fixture pins both directions, because both were live in the tree when the
// gate was written and getting either wrong makes the gate useless:
//
//   - the two GUARD SPELLINGS must both be accepted. `if !flagJSON { print }`
//     is lexical; `if flagJSON { …; return }` followed by prose is an early
//     return, which is how `config delete` is written and is correct. An
//     extractor that only understood the first would report a correct command
//     and teach people to override it.
//   - a rendered result (`done(…).text(…).render(w)`) must be accepted, and
//     an unconditional Fprintf on the confirmed branch must be flagged. That
//     Fprintf is the defect itself: `svc call --confirm --json` printing
//     `called script.turn_on` in prose right after really firing the script.
func TestResultExtractorFlagsProseOnConfirm(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "internal", "cmd")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	src := `package cmd

func runThingRendered(ctx context.Context, w io.Writer, id string) error {
	if !flagThingConfirm {
		return dryRun("do the thing").render(w)
	}
	return done("do the thing").text("did %s", id).render(w)
}

func runThingLexicallyGuarded(ctx context.Context, w io.Writer, id string) error {
	if !flagThingConfirm {
		return dryRun("do the thing").render(w)
	}
	if !flagJSON {
		fmt.Fprintf(w, "did %s\n", id)
	}
	return nil
}

func runThingEarlyReturnGuarded(ctx context.Context, w io.Writer, id string) error {
	if !flagThingConfirm {
		return dryRun("do the thing").render(w)
	}
	if flagJSON {
		fmt.Fprintln(w, "{}")
		return nil
	}
	fmt.Fprintf(w, "did %s\n", id)
	return nil
}

func runThingAsProse(ctx context.Context, w io.Writer, id string) error {
	if !flagThingConfirm {
		return dryRun("do the thing").render(w)
	}
	fmt.Fprintf(w, "did %s\n", id)
	return nil
}

func runReadOnlyThing(ctx context.Context, w io.Writer) error {
	fmt.Fprintln(w, "not a write command; no --confirm gate")
	return nil
}
`
	if err := os.WriteFile(filepath.Join(dir, "thing.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := surfaceaudit.ResultSurface(root)
	if err != nil {
		t.Fatalf("deriving: %v", err)
	}
	keys := make([]string, 0, len(s.Sites))
	for _, site := range s.Sites {
		keys = append(keys, site.Key)
	}
	if len(keys) != 1 || !strings.Contains(keys[0], ":runThingAsProse:") {
		t.Errorf("want exactly the prose-on-confirm result flagged, got %v", keys)
	}
}

// TestAttributedExtractorFlagsAnInventedField is the attributed surface's
// guard against silently matching nothing.
//
// A violation surface is empty when the rule holds, so emptiness cannot be the
// alarm — runGate lets it pass. What stands in for it is this: a tree
// containing one known-bad row literal, which the extractor must flag, and
// three shapes beside it that it must not. If a refactor breaks the derivation,
// this fails while the real surface goes on reporting zero.
func TestAttributedExtractorFlagsAnInventedField(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "internal", "cmd")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	src := `package cmd

func runInventedListing(w io.Writer) error {
	rows = append(rows, thingRow{ID: s.EntityID, Name: name, Source: "storage"})
	return nil
}

func runReadListing(w io.Writer) error {
	// Read from the payload: not a site, which is the whole point of the rule.
	rows = append(rows, thingRow{ID: s.EntityID, Name: name, Source: sourceOf(s.Attributes)})
	return nil
}

func runAbsentValue(w io.Writer) error {
	// An empty constant is the absence of a claim, not a claim.
	rows = append(rows, thingRow{ID: s.EntityID, Icon: ""})
	return nil
}

func runNotARow(w io.Writer) error {
	// Not a listing row, so its constants describe hactl's own request.
	req = append(req, filterSpec{Field: "entity_id", Op: "eq"})
	return nil
}
`
	if err := os.WriteFile(filepath.Join(dir, "listing.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := surfaceaudit.AttributedSurface(root)
	if err != nil {
		t.Fatalf("deriving: %v", err)
	}
	keys := make([]string, 0, len(s.Sites))
	for _, site := range s.Sites {
		keys = append(keys, site.Key)
	}
	if len(keys) != 1 || !strings.HasSuffix(keys[0], ":thingRow.Source") {
		t.Errorf("want exactly the invented Source flagged, got %v", keys)
	}
}
