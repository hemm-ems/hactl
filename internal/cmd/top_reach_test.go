package cmd

import (
	"go/ast"
	"go/types"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// TestEveryCommandReachingTopRowsDeclaresIt is the static half of the --top
// contract (D-385 (a), revised after the #285 review). The instrumented gates
// drive the commands the contract fixture can run, which are the read leaves;
// a write leaf that reads --top for its preview was outside them, and
// `config trash restore` shipped calling topRows (through rmShown/rmMore)
// while declaring no --top — so its own help, the manual and its preview's
// `more:` line told the caller to pass a flag it refused.
//
// Here every command of the package is covered, read or write: a command
// whose Run/RunE reaches topRows through the package's call graph must be in
// topCommands, and every command in topCommands must reach it. The graph is an
// resolved by go/types, so a method call edges to that method only.
func TestEveryCommandReachingTopRowsDeclaresIt(t *testing.T) {
	g := loadCmdCallGraph(t)
	var target types.Object
	for fn := range g.edges {
		if fn.Name() == "topRows" && fn.Parent() == g.scope {
			target = fn
		}
	}
	if target == nil {
		t.Fatal("topRows is not a function of this package — the graph has stopped matching")
	}
	reaches := g.reaching(target)

	declared := map[string]bool{}
	for _, name := range g.topCommandsList {
		declared[name] = true
	}
	var readers []string
	for v, run := range g.commandRuns {
		if !slices.ContainsFunc(run, func(o types.Object) bool { return reaches[o] }) {
			continue
		}
		readers = append(readers, v)
		if !declared[v] {
			t.Errorf("%s reaches topRows but is not in topCommands: it reads --top and refuses the flag", v)
		}
	}
	for name := range declared {
		if !slices.Contains(readers, name) {
			t.Errorf("%s is in topCommands but its Run never reaches topRows", name)
		}
	}
	if len(readers) < 25 {
		t.Fatalf("only %d commands reach topRows — the graph has stopped matching (%v)", len(readers), readers)
	}
}

// cmdCallGraph is this package's static call graph, resolved by go/types:
// an edge from a function or method to every function or concrete method its
// body (closures included) names. A call through an interface ends at the
// interface method, which has no body; no --top read sits behind one.
type cmdCallGraph struct {
	scope *types.Scope
	edges map[types.Object][]types.Object
	// commandRuns: a `var x = &cobra.Command{…}` → what its Run, RunE,
	// PreRun and PreRunE name.
	commandRuns map[string][]types.Object
	// topCommandsList: the identifiers topCommands returns.
	topCommandsList []string
}

// reaching is every function from which target is reachable, target included.
func (g *cmdCallGraph) reaching(target types.Object) map[types.Object]bool {
	in := map[types.Object]bool{target: true}
	for changed := true; changed; {
		changed = false
		for fn, out := range g.edges {
			if !in[fn] && slices.ContainsFunc(out, func(o types.Object) bool { return in[o] }) {
				in[fn], changed = true, true
			}
		}
	}
	return in
}

func loadCmdCallGraph(t *testing.T) *cmdCallGraph {
	t.Helper()
	cfg := &packages.Config{Mode: packages.NeedName | packages.NeedCompiledGoFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil || len(pkgs) != 1 || len(pkgs[0].Errors) > 0 {
		t.Fatalf("loading internal/cmd: %v %v", err, pkgs)
	}
	p := pkgs[0]
	g := &cmdCallGraph{scope: p.Types.Scope(), edges: map[types.Object][]types.Object{}, commandRuns: map[string][]types.Object{}}
	funcsIn := func(n ast.Node) []types.Object {
		var out []types.Object
		ast.Inspect(n, func(x ast.Node) bool {
			if id, ok := x.(*ast.Ident); ok {
				if fn, ok := p.TypesInfo.Uses[id].(*types.Func); ok && fn.Pkg() == p.Types {
					out = append(out, fn)
				}
			}
			return true
		})
		return out
	}
	for i, f := range p.Syntax {
		if strings.HasSuffix(p.CompiledGoFiles[i], "_test.go") {
			continue
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Body == nil {
					continue
				}
				g.edges[p.TypesInfo.Defs[d.Name]] = funcsIn(d.Body)
				if d.Recv == nil && d.Name.Name == "topCommands" {
					g.topCommandsList = topCommandIdents(d.Body)
				}
			case *ast.GenDecl:
				g.collectCommandVars(d, funcsIn)
			}
		}
	}
	if len(g.topCommandsList) == 0 || len(g.commandRuns) < 80 {
		t.Fatalf("parsed %d topCommands entries and %d command vars — the parse has stopped matching",
			len(g.topCommandsList), len(g.commandRuns))
	}
	return g
}

// collectCommandVars records, for each `var x = &cobra.Command{…}`, the
// functions its Run, RunE, PreRun and PreRunE fields name.
func (g *cmdCallGraph) collectCommandVars(d *ast.GenDecl, funcsIn func(ast.Node) []types.Object) {
	for _, s := range d.Specs {
		vs, ok := s.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 {
			continue
		}
		u, ok := vs.Values[0].(*ast.UnaryExpr)
		if !ok {
			continue
		}
		lit, ok := u.X.(*ast.CompositeLit)
		if !ok {
			continue
		}
		if sel, ok := lit.Type.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Command" {
			continue
		}
		var run []types.Object
		for _, el := range lit.Elts {
			kv, ok := el.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if k, ok := kv.Key.(*ast.Ident); ok && (k.Name == "Run" || k.Name == "RunE" || k.Name == "PreRun" || k.Name == "PreRunE") {
				run = append(run, funcsIn(kv.Value)...)
			}
		}
		g.commandRuns[vs.Names[0].Name] = run
	}
}

// topCommandIdents is the identifiers in topCommands' returned slice literal.
func topCommandIdents(body *ast.BlockStmt) []string {
	var names []string
	ast.Inspect(body, func(x ast.Node) bool {
		if lit, ok := x.(*ast.CompositeLit); ok {
			for _, el := range lit.Elts {
				if id, ok := el.(*ast.Ident); ok {
					names = append(names, id.Name)
				}
			}
			return false
		}
		return true
	})
	return names
}
