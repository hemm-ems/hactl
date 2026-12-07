package surfaceaudit

import (
	"bufio"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------------
// Import layers (D-373)
// ---------------------------------------------------------------------------
//
// The module's layering held by discipline alone: depguard is disabled, and
// nothing stopped a transport package importing a domain package or the
// product importing an untagged test-support package — `realdata`,
// `surfaceaudit`, `testaudit` compile into any build that names them (review
// 2026-12-06, lane A, R2/R3). Go forbids only cycles, and a cycle is the last
// symptom of a wrong edge, not the first.
//
// The rule is a small declared table. Every package directory of the module
// sits in exactly one layer; a product layer has a rank, and a product
// package imports only module packages whose rank is at or below its own; a
// test-support package (rank TestSupport) is never imported by product code,
// and may import anything. A new package is unclassified until somebody
// places it — the same closure every surface has.

// TestSupport is the rank of a package that exists for tests and gates only.
const TestSupport = -1

// Layer is one rank of the module's import order.
type Layer struct {
	Name     string
	Rank     int
	Why      string
	Packages []string // module-relative directories
}

// ImportLayers is the declared table, lowest rank first.
//
// The transports carry a request value (internal/policy/request) through the
// reqgate seam, so the seam ranks below them; the policy model that decides
// the value ranks above them and reads their registry rows directly (D-390),
// through the registry index every layer above the transport shares (D-392).
// LinkBans adds what one edge at a time cannot say: the transport links no
// part of the policy model, primitives included.
var ImportLayers = []Layer{
	{"primitive", 0, "leaves and near-leaves: rendering, retry predicate, config, caches, the embedded manual", []string{
		"docs", "internal/backupfile", "internal/cache", "internal/clock", "internal/config",
		"internal/degeneracy", "internal/format", "internal/glob", "internal/httpretry",
		"internal/instancelock", "internal/jsonwalk", "internal/manual", "internal/statsmerge", "pkg/ids",
	}},
	{"request seam", 1, "the request value the transports build and the gate seam they ask", []string{
		"internal/policy/request", "internal/policy/reqgate",
	}},
	{"transport", 2, "every byte to Home Assistant and the companion", []string{
		"internal/haapi", "internal/companion",
	}},
	{"registry index", 3, "haapi's registry rows keyed for lookup, and the HA rules over them (H-8's effective area, D-392)", []string{
		"internal/registry",
	}},
	{"policy model", 4, "the policy file and the request classifier, over haapi's registry rows", []string{
		"internal/policy", "internal/policy/reqmap",
	}},
	{"domain", 5, "what the commands share above the wire", []string{
		"internal/analyze", "internal/dashdiff", "internal/mcpserver", "internal/policy/enforce", "internal/resolve",
		"internal/writer",
	}},
	{"command", 6, "the cobra tree", []string{"internal/cmd"}},
	{"entry", 7, "main", []string{"cmd/hactl"}},
	{"test support", TestSupport, "rigs, fixtures and gates; never in the binary", []string{
		"dev/checkmarkers", "internal/companiontest", "internal/companiontest_discovery",
		"internal/companiontestutil", "internal/hatest", "internal/integration", "internal/livefire",
		"internal/policy/applicabilitygate", "internal/realdata", "internal/surfaceaudit", "internal/testaudit",
	}},
}

// ImportLayerViolations checks root's module against a layer table and returns
// every unclassified package, every table entry that names no package, and
// every import edge the table forbids.
func ImportLayerViolations(root string, layers []Layer) ([]string, error) {
	module, err := modulePath(root)
	if err != nil {
		return nil, err
	}
	layerOf := map[string]Layer{}
	for _, l := range layers {
		for _, p := range l.Packages {
			if prev, dup := layerOf[p]; dup {
				return nil, fmt.Errorf("%s is in two layers, %q and %q", p, prev.Name, l.Name)
			}
			layerOf[p] = l
		}
	}
	out, err := unplacedPackages(root, layerOf)
	if err != nil {
		return nil, err
	}
	edges, err := moduleImports(root, module)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, e := range edges {
		if v := forbiddenEdge(e, layerOf); v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out, nil
}

// unplacedPackages reports every package directory the table does not place
// and every table entry that names no package.
func unplacedPackages(root string, layerOf map[string]Layer) ([]string, error) {
	dirs, err := packageDirs(root)
	if err != nil {
		return nil, err
	}
	var out []string
	present := map[string]bool{}
	for _, d := range dirs {
		present[d] = true
		if _, ok := layerOf[d]; !ok {
			out = append(out, fmt.Sprintf("unclassified: %s is in no layer — place it in the table (internal/surfaceaudit/layers.go)", d))
		}
	}
	for p := range layerOf {
		if !present[p] {
			out = append(out, fmt.Sprintf("stale: the table places %s, which is no longer a package — delete it from the table", p))
		}
	}
	return out, nil
}

// edge is one import of a module package by a non-test file of another.
type edge struct {
	from, to string
	file     string // module-relative, for the report
}

// moduleImports lists every import of a module package by a non-test .go file
// of the module, read from the file itself with its build constraint ignored
// (D-373, revised 2026-12-07). Loading the module per build configuration
// checked only the configurations somebody listed: a file under a new tag, or
// one constrained to an OS the gate does not run on, compiled into some build
// and was never seen. An import is in the product the moment any build can
// compile the file, so every file counts, whatever its constraint says.
func moduleImports(root, module string) ([]edge, error) {
	dirs, err := goFilesByDir(root)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	var out []edge
	for dir, files := range dirs {
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue // a test may link a rig
			}
			rel := dir + "/" + name
			if dir == "." {
				rel = name
			}
			f, parseErr := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, parser.ImportsOnly)
			if parseErr != nil {
				return nil, fmt.Errorf("reading the imports of %s: %w", rel, parseErr)
			}
			for _, spec := range f.Imports {
				imp, unquoteErr := strconv.Unquote(spec.Path.Value)
				if unquoteErr != nil {
					return nil, fmt.Errorf("%s: import %s: %w", rel, spec.Path.Value, unquoteErr)
				}
				if to, inModule := strings.CutPrefix(imp, module+"/"); inModule {
					out = append(out, edge{from: dir, to: to, file: rel})
				}
			}
		}
	}
	return out, nil
}

// forbiddenEdge says why the table forbids from importing to, or "".
func forbiddenEdge(e edge, layerOf map[string]Layer) string {
	from, to := e.from, e.to
	fl, fromKnown := layerOf[from]
	tl, toKnown := layerOf[to]
	if !fromKnown || !toKnown || fl.Rank == TestSupport {
		return "" // unplaced packages are reported on their own; test support imports anything
	}
	switch {
	case tl.Rank == TestSupport:
		return fmt.Sprintf("%s (%s) imports %s, a test-support package — the product may not link a rig or a gate (%s)", from, fl.Name, to, e.file)
	case tl.Rank > fl.Rank:
		return fmt.Sprintf("%s (%s, rank %d) imports %s (%s, rank %d), a layer above it (%s)", from, fl.Name, fl.Rank, to, tl.Name, tl.Rank, e.file)
	}
	return ""
}

// LinkBan forbids a set of product packages to link others — by a direct
// import or through any chain of module imports. The rank rule checks one
// edge at a time and lets a package import every primitive; a ban says what a
// layer must not carry into the binary at all, whatever the chain (D-390).
type LinkBan struct {
	From   []string // module-relative directories
	Banned []string // module-relative directories
	Why    string
}

// LinkBans is the declared set.
//
// Of the transport's ban, the internal/policy and internal/policy/reqmap
// entries say again what the rank rule already says one edge at a time — the
// policy model (rank 4) is above the transport (rank 2), so neither can be
// imported directly or through a product package between them. Only
// internal/glob, a rank-0 primitive the rank rule lets any package import,
// gets its force from the ban; the other two are kept so the ban reads as the
// whole statement and still holds if the ranks are ever renumbered (#289
// review, P3).
var LinkBans = []LinkBan{{
	From:   []string{"internal/haapi", "internal/companion"},
	Banned: []string{"internal/policy", "internal/policy/reqmap", "internal/glob"},
	Why: "the transport carries a request value (internal/policy/request) through the reqgate seam; " +
		"the classifier and the policy model decide it from above",
}}

// ModuleLeaf is a package that may import nothing from the module at all.
type ModuleLeaf struct {
	Package string // module-relative directory
	Why     string
}

// ModuleLeaves is the declared set. internal/policy/request is the value both
// sides of the reqgate seam share: the transports build it and the policy
// model decides it (D-390). The rank table puts it at 1 and would let it
// import a primitive; one import from it — of glob, of config — and every
// transport links that package, the exact coupling D-390 removed (#289
// review, P3).
var ModuleLeaves = []ModuleLeaf{{
	Package: "internal/policy/request",
	Why:     "the request value the transports and the policy model share links nothing of the module (D-390)",
}}

// LeafViolations checks root's module against leaves and returns every module
// import a leaf's non-test files make, and every leaf that names no package.
func LeafViolations(root string, leaves []ModuleLeaf) ([]string, error) {
	module, err := modulePath(root)
	if err != nil {
		return nil, err
	}
	dirs, err := packageDirs(root)
	if err != nil {
		return nil, err
	}
	edges, err := moduleImports(root, module)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range leaves {
		if !slices.Contains(dirs, l.Package) {
			out = append(out, fmt.Sprintf("stale: a leaf names %s, which is no longer a package — delete it from ModuleLeaves", l.Package))
			continue
		}
		for _, e := range edges {
			if e.from == l.Package {
				out = append(out, fmt.Sprintf("%s imports %s (%s) — %s", l.Package, e.to, e.file, l.Why))
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// LinkBanViolations checks root's module against bans and returns every
// banned package a From package links, with the import chain that links it,
// and every ban entry that names no package.
func LinkBanViolations(root string, bans []LinkBan) ([]string, error) {
	module, err := modulePath(root)
	if err != nil {
		return nil, err
	}
	dirs, err := packageDirs(root)
	if err != nil {
		return nil, err
	}
	edges, err := moduleImports(root, module)
	if err != nil {
		return nil, err
	}
	imports := map[string][]string{}
	for _, e := range edges {
		if !slices.Contains(imports[e.from], e.to) {
			imports[e.from] = append(imports[e.from], e.to)
		}
	}
	for _, to := range imports {
		sort.Strings(to)
	}
	var out []string
	for _, b := range bans {
		for _, p := range slices.Concat(b.From, b.Banned) {
			if !slices.Contains(dirs, p) {
				out = append(out, fmt.Sprintf("stale: a link ban names %s, which is no longer a package — delete it from LinkBans", p))
			}
		}
		for _, from := range b.From {
			via := linkChains(from, imports)
			for _, banned := range b.Banned {
				if chain, links := via[banned]; links {
					out = append(out, fmt.Sprintf("%s links %s (%s) — %s", from, banned, strings.Join(chain, " → "), b.Why))
				}
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// linkChains maps every package from links to the shortest import chain that
// links it, from first.
func linkChains(from string, imports map[string][]string) map[string][]string {
	chains := map[string][]string{from: {from}}
	queue := []string{from}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, to := range imports[p] {
			if _, seen := chains[to]; !seen {
				chains[to] = append(slices.Clone(chains[p]), to)
				queue = append(queue, to)
			}
		}
	}
	delete(chains, from)
	return chains
}

// modulePath reads the module line of root's go.mod.
func modulePath(root string) (string, error) {
	f, err := os.Open(filepath.Join(root, "go.mod")) //nolint:gosec // fixed name under the caller's root
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if m, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "module "); ok {
			return strings.TrimSpace(m), nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", errors.New("go.mod has no module line")
}

// goFilesByDir maps every module-relative directory holding a .go file to the
// names of its .go files, test files and constrained files included — the
// files the go tool ignores (a leading "_" or ".") aside.
func goFilesByDir(root string) (map[string][]string, error) {
	out := map[string][]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (skipDirs[name] || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") {
			return nil
		}
		rel, relErr := filepath.Rel(root, filepath.Dir(path))
		if relErr != nil {
			return relErr
		}
		dir := filepath.ToSlash(rel)
		out[dir] = append(out[dir], name)
		return nil
	})
	return out, err
}

// packageDirs is every module-relative directory holding a .go file, test
// files and build-constrained files included: the set the table must cover is
// every package anybody can write, not the ones one build compiles.
func packageDirs(root string) ([]string, error) {
	dirs, err := goFilesByDir(root)
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(dirs)), nil
}
