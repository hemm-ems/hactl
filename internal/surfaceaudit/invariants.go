package surfaceaudit

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// InvariantsFile is the law book this audit reads.
const InvariantsFile = "INVARIANTS.md"

// Invariant is one `## H-n — …` section.
type Invariant struct {
	ID    string // "H-17"
	Title string // the law, as stated
	Line  int
	// Cites are the test names the section names as its enforcement.
	Cites []string
	// Paths are the repository paths the enforcement names
	// (`internal/cmd/ent_test.go`, `dev/surfaces/policy.manifest`), each with
	// the line it is on.
	Paths []PathCite
}

// PathCite is one repository path an "Enforced by:" list names.
type PathCite struct {
	Path string
	Line int
}

var (
	invariantHeading = regexp.MustCompile(`^##\s+(H-\d+)\s+[—-]\s+(.*)$`)
	// lawHeading is any Markdown heading that names a law, in any spelling a
	// person might type: `## H-30: …`, `##H-30 …`, `### H-30 — …`. Every one
	// of them must be the canonical heading above, or the law it introduces
	// is invisible to the invariant surface — a review probe added
	// `## H-30: …` with no manifest row and every gate stayed green (lane D,
	// M8b). Case and emphasis do not change that (#283 review, P3):
	// `## h-30 — …`, `## **H-30** — …`, and a bold line standing in for a
	// heading, `**H-30 — …**`, are each a law nothing would gate.
	lawHeading = regexp.MustCompile(`(?i)^\s{0,3}(?:#{1,6}[\s*_]*|(?:\*\*|__)\s*)H\s*-?\s*\d`)
	// repoPath is a path an "Enforced by:" list names, rooted at one of the
	// repository's top-level directories. The roots are listed rather than
	// read from disk, so a citation whose first segment is itself a typo
	// (`interal/cmd/…`) is not silently taken for prose — it does not match
	// and the reviewer sees it; one that does match must exist.
	repoPath = regexp.MustCompile("(?:^|[\\s`(\\[,;])((?:cmd|dev|docs|integrations|internal|pkg|testdata)/[A-Za-z0-9_./*-]*[A-Za-z0-9_*])")
	// A citation is a Go test identifier: `Test` followed by an upper-case
	// letter. The bound matters — without it the plural "Tests" in prose parses
	// as a citation and the gate reports the document's own English as a defect.
	testIdent  = regexp.MustCompile(`\bTest[A-Z][A-Za-z0-9_]*`)
	enforcedBy = regexp.MustCompile(`^\s*[-*]\s*(Enforced|Quantified) by:`)
)

// ParseInvariants reads INVARIANTS.md.
//
// Citations are taken only from the "Enforced by:" bullet to the end of the
// section, never from the prose above it. The prose routinely names tests that
// were deliberately deleted or inverted — H-2's own history renamed
// TestDashDeleteDryRun out of existence and said so — and a gate that treated
// those as live citations would report the file's honesty as a defect.
func ParseInvariants(root string) ([]Invariant, error) {
	path := filepath.Join(root, InvariantsFile)
	f, err := os.Open(path) //nolint:gosec // fixed repository-relative path
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", InvariantsFile, err)
	}
	defer func() { _ = f.Close() }()

	var out []Invariant
	var cur *Invariant
	inCitations := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var malformed []string
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if lawHeading.MatchString(line) && !invariantHeading.MatchString(line) {
			malformed = append(malformed, fmt.Sprintf("%s:%d: %q", InvariantsFile, n, line))
			continue
		}
		if m := invariantHeading.FindStringSubmatch(line); m != nil {
			if cur != nil {
				out = append(out, *cur)
			}
			cur = &Invariant{ID: m[1], Title: strings.TrimSpace(m[2]), Line: n}
			inCitations = false
			continue
		}
		if cur == nil {
			continue
		}
		if enforcedBy.MatchString(line) {
			inCitations = true
		}
		if inCitations {
			cur.Cites = append(cur.Cites, testIdent.FindAllString(line, -1)...)
			for _, m := range repoPath.FindAllStringSubmatch(line, -1) {
				p := strings.TrimRight(m[1], ".")
				cur.Paths = append(cur.Paths, PathCite{Path: p, Line: n})
			}
		}
	}
	if cur != nil {
		out = append(out, *cur)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("reading %s: %w", InvariantsFile, err)
	}
	if len(malformed) > 0 {
		return nil, fmt.Errorf("a law heading that does not parse as `## H-<n> — <law>` would escape the invariant surface:\n  %s",
			strings.Join(malformed, "\n  "))
	}
	for i := range out {
		out[i].Cites = dedupe(out[i].Cites)
	}
	return out, nil
}

// UnresolvedPaths returns the repository paths an "Enforced by:" list names
// that do not exist under root.
//
// Twenty-seven sections cite a test file by path, and the gate used to resolve
// only the test names: H-27's `internal/cmd/ent_unmake_test.go` renamed to a
// file that does not exist stayed green (review 2026-12-06, lane D, M9b). A
// path that does not resolve is the same false claim of proof as a test name
// that does not. A `*` in a path is a glob and must match at least one file.
func UnresolvedPaths(root string, invs []Invariant) []string {
	var out []string
	for _, inv := range invs {
		for _, c := range inv.Paths {
			if pathResolves(root, c.Path) {
				continue
			}
			out = append(out, fmt.Sprintf("%s:%d %s cites %s, which does not exist in this repository",
				InvariantsFile, c.Line, inv.ID, c.Path))
		}
	}
	sort.Strings(out)
	return out
}

func pathResolves(root, p string) bool {
	full := filepath.Join(root, filepath.FromSlash(p))
	if strings.Contains(p, "*") {
		matches, err := filepath.Glob(full)
		return err == nil && len(matches) > 0
	}
	_, err := os.Stat(full)
	return err == nil
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// PhantomCitations returns the citations that name no test in the repository.
//
// This is the check that keeps an "Enforced by:" list from decaying into
// decoration. A list is only evidence while every name on it resolves; the
// moment one does not, the list has stopped tracking the code and nobody found
// out, because reading a document is not a build step.
func PhantomCitations(invs []Invariant, proofExists func(string) bool) []string {
	var out []string
	for _, inv := range invs {
		for _, name := range inv.Cites {
			if !proofExists(name) {
				out = append(out, fmt.Sprintf(
					"%s:%d %s cites %s, which no test in any tier defines",
					InvariantsFile, inv.Line, inv.ID, name))
			}
		}
	}
	sort.Strings(out)
	return out
}

// InvariantSurface is every law in INVARIANTS.md.
//
// Rule: an invariant is enforced by a gate that quantifies over the set it
// speaks about, not by a list of the sites that were fixed when it was written.
//
// Every heading in the file states a universal — "an identifier hactl prints is
// an identifier hactl accepts", "a preview fails exactly where the confirmed run
// would", "every decoded field is documented". Each was then enforced by naming
// the handful of tests written alongside the fix. An enumeration cannot be
// incomplete, because the list *is* the scope; so the document reads as a proof
// and functions as a receipt. H-2 lists thirteen commands and thirty-one carry
// `--confirm`. H-17's own prose asserts that `auto diff`/`apply` resolve
// correctly, which was false when it was written.
//
// A site here is dispositioned `proven` only by a test that walks a surface. It
// is the one place in this package where "proven" means something stronger than
// "a test exists".
func InvariantSurface(root string) (Surface, error) {
	invs, err := ParseInvariants(root)
	if err != nil {
		return Surface{}, err
	}
	s := Surface{
		Name: "invariant",
		Rule: "a universal law is enforced by a gate that quantifies over its set, not by a list of fixed sites",
	}
	for _, inv := range invs {
		note := fmt.Sprintf("%d cited test(s)", len(inv.Cites))
		if len(inv.Cites) == 0 {
			note = "cites no test at all"
		}
		s.Sites = append(s.Sites, Site{
			Key:  inv.ID,
			File: InvariantsFile,
			Line: inv.Line,
			Note: note + ": " + truncate(inv.Title, 70),
		})
	}
	return s, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}
