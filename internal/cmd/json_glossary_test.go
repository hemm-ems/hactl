package cmd

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hemm-ems/hactl/internal/manual"
)

// The --json key glossary and its gate (D-386, H-10 clause 8).
//
// The vocabulary a caller reads is the keys the commands print, so the gate
// reads those, not a list somebody keeps beside the code: every key of every
// object, at every depth, of every document the two H-10 sweeps print must
// have a row in the manual's `## JSON keys` carrying the type it was printed
// with. A null value is the absence of a value and fits any row; a key that is
// only ever null has the row type `null`.

// glossaryRow is one row of the key table.
type glossaryRow struct {
	key        string
	typ        string
	deprecated []string // the replacing key(s), for a retiring one: the object carries one of them
}

// glossaryContainer is one row of the second table: a container whose keys
// are not hactl's — Home Assistant's own document passed through, or a map
// keyed by data (hostnames, statistic ids) — and are not read.
type glossaryContainer struct {
	command string // the command path, e.g. "ent show"
	path    string // dotted from the document root, `[]` for an array's elements, "." for the whole document
}

type jsonGlossary struct {
	rows       []glossaryRow
	byKey      map[string][]glossaryRow
	patterns   []glossaryRow // keys with a <placeholder>, e.g. runs_<since>
	containers []glossaryContainer
	homonyms   int
}

var (
	glossaryOnce sync.Once
	glossary     *jsonGlossary
	errGlossary  error
)

var (
	glossaryKeyRow       = regexp.MustCompile("^\\| `([a-z0-9_<>]+)` \\| (string|number|bool|array|object|null) \\| (.*) \\|$")
	glossaryContainerRow = regexp.MustCompile("^\\| `([a-z -]+)` \\| `([a-z0-9_.\\[\\]]+|\\.)` \\| (.*) \\|$")
	glossaryHomonyms     = regexp.MustCompile("(?m)^homonyms: ([0-9]+)$")
	glossaryDeprecated   = regexp.MustCompile("deprecated → `[a-z0-9_]+`(?: or `[a-z0-9_]+`)*")
	glossaryCodeSpan     = regexp.MustCompile("`([a-z0-9_]+)`")
	glossaryPlaceholder  = regexp.MustCompile(`<[a-z]+>`)
)

// jsonKeyGlossary parses the manual's `## JSON keys` section.
func jsonKeyGlossary() (*jsonGlossary, error) {
	glossaryOnce.Do(func() {
		sec, ok := manual.Sections()["## JSON keys"]
		if !ok {
			errGlossary = errors.New("docs/manual.md has no `## JSON keys` section")
			return
		}
		g := &jsonGlossary{byKey: map[string][]glossaryRow{}}
		m := glossaryHomonyms.FindStringSubmatch(sec)
		if m == nil {
			errGlossary = errors.New("`## JSON keys` has no `homonyms: N` line")
			return
		}
		g.homonyms, _ = strconv.Atoi(m[1])
		for line := range strings.SplitSeq(sec, "\n") {
			line = strings.TrimSpace(line)
			if k := glossaryKeyRow.FindStringSubmatch(line); k != nil {
				row := glossaryRow{key: k[1], typ: k[2]}
				if d := glossaryDeprecated.FindString(k[3]); d != "" {
					for _, m := range glossaryCodeSpan.FindAllStringSubmatch(d, -1) {
						row.deprecated = append(row.deprecated, m[1])
					}
				}
				g.rows = append(g.rows, row)
				if glossaryPlaceholder.MatchString(row.key) {
					g.patterns = append(g.patterns, row)
				} else {
					g.byKey[row.key] = append(g.byKey[row.key], row)
				}
				continue
			}
			if c := glossaryContainerRow.FindStringSubmatch(line); c != nil {
				g.containers = append(g.containers, glossaryContainer{command: c[1], path: c[2]})
			}
		}
		if len(g.rows) == 0 {
			errGlossary = errors.New("`## JSON keys` has no key rows")
			return
		}
		glossary = g
	})
	return glossary, errGlossary
}

// rowsFor is the rows a printed key matches: its own, or a placeholder row's.
func (g *jsonGlossary) rowsFor(key string) []glossaryRow {
	if rows := g.byKey[key]; len(rows) > 0 {
		return rows
	}
	var out []glossaryRow
	for _, p := range g.patterns {
		re := "^" + glossaryPlaceholder.ReplaceAllString(regexp.QuoteMeta(p.key), "[a-z0-9]+") + "$"
		if regexp.MustCompile(re).MatchString(key) {
			out = append(out, p)
		}
	}
	return out
}

func (g *jsonGlossary) isContainer(command, path string) bool {
	for _, c := range g.containers {
		if c.command == command && c.path == path {
			return true
		}
	}
	return false
}

// jsonType is the glossary's name for a decoded JSON value's type.
func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case float64, int, int64:
		return "number"
	case bool:
		return "bool"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

// assertKeysInGlossary is clause (8) of H-10 over one printed document: each
// key has a row of the type it was printed with, and a deprecated key never
// travels without its replacement in the same object.
func assertKeysInGlossary(t *testing.T, cmdArgs []string, doc any) {
	t.Helper()
	g, err := jsonKeyGlossary()
	if err != nil {
		t.Fatal(err)
	}
	command := strings.Join(cmdArgs, " ")
	if g.isContainer(command, ".") {
		return
	}
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch x := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				p := path + "." + k
				for _, problem := range g.checkKey(x, k, p) {
					t.Errorf("%s: %s", command, problem)
				}
				if g.isContainer(command, strings.TrimPrefix(p, ".")) {
					continue
				}
				walk(x[k], p)
			}
		case []any:
			for _, e := range x {
				walk(e, path+"[]")
			}
		}
	}
	walk(doc, "")
}

// checkKey is what is wrong with key k of obj, printed at path p: no row, a
// type its rows do not carry, or a deprecated key without its replacement.
func (g *jsonGlossary) checkKey(obj map[string]any, k, p string) []string {
	typ := jsonType(obj[k])
	rows := g.rowsFor(k)
	if len(rows) == 0 {
		return []string{fmt.Sprintf("`%s` (%s, at %s) has no row in the manual's `## JSON keys` — add one: | `%s` | %s | <meaning> |", k, typ, p, k, typ)}
	}
	var problems []string
	if typ != "null" && !slices.ContainsFunc(rows, func(r glossaryRow) bool { return r.typ == typ }) {
		problems = append(problems, fmt.Sprintf("`%s` printed as %s at %s, but its rows say %s — a key never changes type (D-386): give the new type a new key", k, typ, p, rowTypes(rows)))
	}
	for _, r := range rows {
		if len(r.deprecated) > 0 && (r.typ == typ || typ == "null") &&
			!slices.ContainsFunc(r.deprecated, func(repl string) bool { _, ok := obj[repl]; return ok }) {
			problems = append(problems, fmt.Sprintf("deprecated `%s` at %s travels without its replacement (%s) in the same object (D-386)", k, p, strings.Join(r.deprecated, " or ")))
		}
	}
	return problems
}

func rowTypes(rows []glossaryRow) string {
	ts := make([]string, 0, len(rows))
	for _, r := range rows {
		ts = append(ts, r.typ)
	}
	return strings.Join(ts, ", ")
}

// TestJSONGlossaryIsWellFormed: the glossary parses, every deprecated row
// names a key that has a row of its own, no key is listed twice with one type,
// and `homonyms: N` is the number of keys listed with more than one type — so
// a new homonym is a visible edit of that number (D-374's ceiling rule).
func TestJSONGlossaryIsWellFormed(t *testing.T) {
	g, err := jsonKeyGlossary()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	types := map[string]map[string]bool{}
	for _, r := range g.rows {
		id := r.key + "/" + r.typ
		if seen[id] {
			t.Errorf("`%s` is listed twice as %s", r.key, r.typ)
		}
		seen[id] = true
		if types[r.key] == nil {
			types[r.key] = map[string]bool{}
		}
		if r.typ != "null" {
			types[r.key][r.typ] = true
		}
		for _, repl := range r.deprecated {
			if len(g.byKey[repl]) == 0 {
				t.Errorf("`%s` is deprecated in favour of `%s`, which has no row", r.key, repl)
			}
			if repl == r.key {
				t.Errorf("`%s` is deprecated in favour of itself", r.key)
			}
		}
	}
	var homonyms []string
	for k, ts := range types {
		if len(ts) > 1 {
			homonyms = append(homonyms, k)
		}
	}
	sort.Strings(homonyms)
	if len(homonyms) != g.homonyms {
		t.Errorf("`## JSON keys` says homonyms: %d, but %d keys are listed with more than one type: %s — the number is a ceiling equal to the live count; a new homonym is a new key instead (D-386)",
			g.homonyms, len(homonyms), strings.Join(homonyms, ", "))
	}
	if len(g.rows) < 200 || len(g.containers) < 5 {
		t.Errorf("parsed %d key rows and %d containers — the parser has stopped reading the section", len(g.rows), len(g.containers))
	}
	// Commands in the container table are real commands.
	for _, c := range g.containers {
		if found, _, err := rootCmd.Find(strings.Fields(c.command)); err != nil || found == rootCmd {
			t.Errorf("container row names %q, which is not a command", c.command)
		}
	}
}

// TestDeprecatedJSONKeysTravelWithTheirReplacement holds the retirement rule
// over every deprecated row on its own, beside the per-document check the
// sweeps run: a deprecated key's replacement exists, is not itself deprecated
// (one hop, so the next release drops one set), and is a canonical key
// somewhere a sweep printed it.
func TestDeprecatedJSONKeysTravelWithTheirReplacement(t *testing.T) {
	g, err := jsonKeyGlossary()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range g.rows {
		if len(r.deprecated) == 0 {
			continue
		}
		n++
		for _, key := range r.deprecated {
			for _, repl := range g.byKey[key] {
				if len(repl.deprecated) > 0 {
					t.Errorf("`%s` → `%s` (%s) → %v: a replacement is itself deprecated", r.key, key, repl.typ, repl.deprecated)
				}
			}
		}
	}
	if n < 15 {
		t.Errorf("%d deprecated rows; D-386 retires more than that — the parser has stopped reading them", n)
	}
}
