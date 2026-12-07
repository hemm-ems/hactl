package surfaceaudit

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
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
// Transport sits above the policy model because haapi and companion carry
// `reqmap.Request` through the `reqgate` seam today; moving that value type
// into a leaf (plan W6a) lets the policy model move above transport, and the
// table changes in the same PR.
var ImportLayers = []Layer{
	{"primitive", 0, "leaves and near-leaves: rendering, retry predicate, config, caches, the embedded manual", []string{
		"docs", "internal/backupfile", "internal/cache", "internal/clock", "internal/config",
		"internal/degeneracy", "internal/format", "internal/glob", "internal/httpretry",
		"internal/instancelock", "internal/jsonwalk", "internal/manual", "internal/statsmerge", "pkg/ids",
	}},
	{"policy model", 1, "the policy file, the request classifier and the gate seam the transports call", []string{
		"internal/policy", "internal/policy/reqmap", "internal/policy/reqgate",
	}},
	{"transport", 2, "every byte to Home Assistant and the companion", []string{
		"internal/haapi", "internal/companion",
	}},
	{"domain", 3, "what the commands share above the wire", []string{
		"internal/analyze", "internal/dashdiff", "internal/mcpserver", "internal/policy/enforce", "internal/writer",
	}},
	{"command", 4, "the cobra tree", []string{"internal/cmd"}},
	{"entry", 5, "main", []string{"cmd/hactl"}},
	{"test support", TestSupport, "rigs, fixtures and gates; never in the binary", []string{
		"dev/checkmarkers", "internal/companiontest", "internal/companiontest_discovery",
		"internal/companiontestutil", "internal/hatest", "internal/integration", "internal/livefire",
		"internal/policy/applicabilitygate", "internal/realdata", "internal/surfaceaudit", "internal/testaudit",
	}},
}

// layerBuilds are the build configurations whose import edges are checked:
// the untagged build on the host and on Windows (a release target with its
// own files), and every tag a test tier compiles with.
var layerBuilds = []struct{ goos, tags string }{
	{"", ""}, {"windows", ""}, {"", "integration"}, {"", "companion"}, {"", "companion_discovery"}, {"", "livefire"},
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
	seen := map[string]bool{}
	for _, b := range layerBuilds {
		edges, loadErr := moduleImports(root, module, b.goos, b.tags)
		if loadErr != nil {
			return nil, loadErr
		}
		for _, e := range edges {
			if v := forbiddenEdge(e[0], e[1], layerOf); v != "" && !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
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

// moduleImports lists every non-test import edge between two packages of the
// module in one build configuration, module-relative.
func moduleImports(root, module, goos, tags string) ([][2]string, error) {
	cfg := &packages.Config{Mode: packages.NeedName | packages.NeedImports, Dir: root, Env: os.Environ()}
	if goos != "" {
		cfg.Env = append(cfg.Env, "GOOS="+goos)
	}
	if tags != "" {
		cfg.BuildFlags = []string{"-tags=" + tags}
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		return nil, fmt.Errorf("listing the module's packages (GOOS=%q tags=%q): %w", goos, tags, err)
	}
	var out [][2]string
	for _, p := range pkgs {
		from, ok := strings.CutPrefix(p.PkgPath, module+"/")
		if !ok {
			continue
		}
		for imp := range p.Imports {
			if to, inModule := strings.CutPrefix(imp, module+"/"); inModule {
				out = append(out, [2]string{from, to})
			}
		}
	}
	return out, nil
}

// forbiddenEdge says why the table forbids from importing to, or "".
func forbiddenEdge(from, to string, layerOf map[string]Layer) string {
	fl, fromKnown := layerOf[from]
	tl, toKnown := layerOf[to]
	if !fromKnown || !toKnown || fl.Rank == TestSupport {
		return "" // unplaced packages are reported on their own; test support imports anything
	}
	switch {
	case tl.Rank == TestSupport:
		return fmt.Sprintf("%s (%s) imports %s, a test-support package — the product may not link a rig or a gate", from, fl.Name, to)
	case tl.Rank > fl.Rank:
		return fmt.Sprintf("%s (%s, rank %d) imports %s (%s, rank %d), a layer above it", from, fl.Name, fl.Rank, to, tl.Name, tl.Rank)
	}
	return ""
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

// packageDirs is every module-relative directory holding a .go file, test
// files and build-tagged files included: the set the table must cover is
// every package anybody can write, not the ones one build compiles.
func packageDirs(root string) ([]string, error) {
	set := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".") || strings.HasPrefix(d.Name(), "_")) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".go") {
			rel, relErr := filepath.Rel(root, filepath.Dir(path))
			if relErr != nil {
				return relErr
			}
			set[filepath.ToSlash(rel)] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(set))
	for d := range set {
		out = append(out, d)
	}
	sort.Strings(out)
	return out, nil
}
