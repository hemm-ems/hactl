package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// m spells a fixture with `@` between the words, so this file is not itself
// full of the markers it tests; the `@` is removed before the fixture is read.
func m(s string) string { return strings.ReplaceAll(s, "@", "") }

// TestEverySpellingOfAMarkerIsFound — review 2026-12-06, lane D, M21b–d: the
// lint was a case-sensitive grep for the upper-case words joined by one space,
// so a lower-case marker, a hyphenated one and one wrapped across two comment
// lines all passed it. Each is the same
// unverified assumption, and each must block.
func TestEverySpellingOfAMarkerIsFound(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		line      int // 0: no marker
	}{
		{"canonical", "// [NEEDS@ ORACLE: does HA return 404 here?]", 1},
		{"lower case", "// [needs@ oracle: does HA return 404 here?]", 1},
		{"hyphen", "x := 1\n// [NEEDS@-ORACLE: does HA return 404 here?]", 2},
		{"underscore", "// [NEEDS@_ORACLE: does HA return 404 here?]", 1},
		{"no separator", "// [NeedsOr@acle: does HA return 404 here?]", 1},
		{"wrapped across comment lines", "// [NEEDS@\n// ORACLE: does HA return 404 here?]", 1},
		{"wrapped in a yaml comment", "# [needs@\n#   oracle: is the add-on's /config one filesystem?]", 1},
		{"no question", "// [NEEDS@  ORACLE]", 1},
		{"unbracketed with a question", "NEEDS@ ORACLE: is current integral?", 1},
		{"a lower-case mention of the syntax", "markers are written as `[needs@ oracle: …]` text", 0},
		{"a lower-case mention with three dots", "# [needs@ oracle: ...] marker", 0},
		{"struck through, resolved", "- ~~`[NEEDS@ ORACLE: which entity emits it?]`~~ ANSWERED", 0},
		{"lower-case running prose", "// the oracles behind the two needs@-oracle markers in SPEC-x.md", 0},
		{"ordinary English", "this needs an oracle before it merges", 0},
		// #283 review, P2-2: the old grep caught every upper-case use, and the
		// shape rule alone let these through. The upper-case spelling is a
		// marker wherever it stands; other casings count in a widened shape.
		{"bold inside brackets", "[**NEEDS@ ORACLE**: does HA return 404 here?]", 1},
		{"bold, no brackets", "**NEEDS@ ORACLE**: does HA return 404 here?", 1},
		{"in parentheses", "(NEEDS@ ORACLE) does HA return 404 here?", 1},
		{"em dash", "NEEDS@ ORACLE — does HA return 404 here?", 1},
		{"a TODO tag, lower case", "// TODO(needs@-oracle): does HA return 404 here?", 1},
		{"bare upper case", "NEEDS@ ORACLE does HA return 404 here?", 1},
		{"singular", "[NEED@ ORACLE: does HA return 404 here?]", 1},
		{"in backticks", "`NEEDS@ ORACLE`: does HA return 404 here?", 1},
		{"upper-case running prose", "// the two NEEDS@-ORACLE markers in SPEC-x.md", 1},
		{"an upper-case mention of the syntax", "markers are written as `[NEEDS@ ORACLE: …]`", 1},
		{"lower case before an em dash", "needs@ oracle — does HA return 404 here?", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := find("f", []byte(m(tc.src)))
			switch {
			case tc.line == 0 && len(hits) != 0:
				t.Errorf("%q is not a marker, found %+v", m(tc.src), hits)
			case tc.line != 0 && (len(hits) != 1 || hits[0].line != tc.line):
				t.Errorf("%q: want one marker on line %d, found %+v", m(tc.src), tc.line, hits)
			}
		})
	}
}

// TestAStruckMarkerDoesNotHideALiveOne — strikethrough resolves only what it
// spans.
func TestAStruckMarkerDoesNotHideALiveOne(t *testing.T) {
	hits := find("f", []byte(m("~~[NEEDS@ ORACLE: a?]~~ and [NEEDS@ ORACLE: b?]")))
	if len(hits) != 1 {
		t.Errorf("want the one live marker, found %+v", hits)
	}
}

func writeSpecs(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(m(body)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestWorkspaceSpecsAreChecked — D-375: the workspace's mini-specs are where
// AGENTS.md puts a feature's markers before its branch exists, and neither
// repository's lint could see them. `make lint-workspace` reads every
// SPEC-*.md beside the checkout; nothing else there is a spec.
func TestWorkspaceSpecsAreChecked(t *testing.T) {
	dir := writeSpecs(t, map[string]string{
		"SPEC-config-rm.md": "## Markers\n\n- `[NEEDS@ ORACLE: is /config one filesystem?]`\n",
		"SPEC-done.md":      "- ~~`[NEEDS@ ORACLE: answered?]`~~ yes\n",
		"NOTES.md":          "[NEEDS@ ORACLE: not a spec]\n",
	})
	var out strings.Builder
	err := run([]string{"-specs", dir}, &out)
	if err == nil {
		t.Fatalf("a live marker in a workspace spec passed:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "SPEC-config-rm.md:3:") {
		t.Errorf("the report does not name the marker's file and line:\n%s", out.String())
	}
	if strings.Contains(out.String(), "SPEC-done.md") || strings.Contains(out.String(), "NOTES.md") {
		t.Errorf("a resolved marker or a file that is no spec was reported:\n%s", out.String())
	}
}

// TestNoWorkspaceIsNothingToCheck — D-375: CI and a standalone clone have no
// workspace beside the checkout, and that is not a failure.
func TestNoWorkspaceIsNothingToCheck(t *testing.T) {
	for _, dir := range []string{filepath.Join(t.TempDir(), "absent"), writeSpecs(t, map[string]string{"README.md": "x"})} {
		var out strings.Builder
		if err := run([]string{"-specs", dir}, &out); err != nil {
			t.Errorf("%s: no workspace failed the lint: %v", dir, err)
		}
		if !strings.Contains(out.String(), "nothing to check") {
			t.Errorf("%s: the lint did not say it checked nothing:\n%s", dir, out.String())
		}
	}
}
