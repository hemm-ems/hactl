package surfaceaudit

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

// ---------------------------------------------------------------------------
// Package-global mutable state (D-391, review 2026-12-06 lane A R17)
// ---------------------------------------------------------------------------

// cobraCommandType is the type of a cobra command definition.
const cobraCommandType = "*github.com/spf13/cobra.Command"

// CmdGlobalsSurface is every package-level variable of internal/cmd that is
// written after initialisation — see PackageGlobalsSurface.
func CmdGlobalsSurface(root string) (Surface, error) {
	return PackageGlobalsSurface(root, "internal/cmd", "cmdglobals")
}

// PackageGlobalsSurface is every package-level variable of the package in
// pkgDir (module-relative) that something writes after the package is
// initialised.
//
// Rule (D-391): what an invocation changes lives on its Session, carried by
// the command's context, never in a package variable. Every such variable is
// state two invocations in one process share — the reason the MCP server
// serializes its tool calls (internal/mcpserver, runMu) — so each one is a row
// of debt here, and the manifest's ceiling is their count, exactly: a new one
// is unclassified the day it appears, and one moved onto the Session leaves a
// stale row whose deletion lowers the ceiling.
//
// "Written after initialisation" is decided from the source, per use:
//
//   - assigned (=, op=, ++/--, a `for … = range`), directly or through a
//     field, an index or a dereference — anywhere but in a func init();
//   - its address taken (&v, &v.f) anywhere, init included: that is how a
//     flag variable is handed to cobra, which writes it on every parse;
//   - a pointer-receiver method called on it while it is not itself a
//     pointer (v.Lock(), v.Reset()) — the implicit &v;
//   - passed to delete or clear.
//
// A variable nothing writes after init — a lookup table, a compiled regexp —
// is not on the surface. Cobra command definitions (*cobra.Command) are not
// counted either: they are the command tree, built once at init, and their
// per-parse state is the flag values each one binds, which are counted one by
// one. The tree as a whole stops being shared state only when it is built per
// invocation, which is one step, not a ratchet.
//
// What this cannot see: a pointer- or map-typed variable mutated through a
// copy, or by a function it was passed to. The census is of the spellings a
// reviewer reads as a write; it is a ratchet on the debt, not a proof that a
// variable it omits is immutable.
func PackageGlobalsSurface(root, pkgDir, name string) (Surface, error) {
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo,
		Dir: root,
	}
	pkgs, err := packages.Load(cfg, "./"+pkgDir)
	if err != nil {
		return Surface{Name: name}, fmt.Errorf("loading %s: %w", pkgDir, err)
	}
	if len(pkgs) != 1 {
		return Surface{Name: name}, fmt.Errorf("loading %s: %d packages, want 1", pkgDir, len(pkgs))
	}
	pkg := pkgs[0]
	if len(pkg.Errors) > 0 {
		return Surface{Name: name}, fmt.Errorf("loading %s: %w", pkgDir, pkg.Errors[0])
	}

	g := &globalsCollector{info: pkg.TypesInfo, vars: map[*types.Var]*globalVar{}}
	for _, f := range pkg.Syntax {
		g.declare(pkg, root, f)
	}
	for _, f := range pkg.Syntax {
		for _, decl := range f.Decls {
			inInit := false
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "init" {
				inInit = true
			}
			g.inInit = inInit
			ast.Inspect(decl, g.visit)
		}
	}

	s := Surface{
		Name: name,
		Rule: "what an invocation changes lives on its Session (the command's context), never in a package variable " +
			"of " + pkgDir + " — every one is state two invocations in one process share (D-391)",
	}
	for _, v := range g.vars {
		if len(v.writes) == 0 {
			continue
		}
		sort.Strings(v.writes)
		s.Sites = append(s.Sites, Site{
			Key:          v.key,
			File:         v.file,
			Line:         v.line,
			Note:         "written: " + strings.Join(uniqueStrings(v.writes), "; "),
			RefuseProven: "a package variable written after init is shared by every invocation in the process; no test proves that away — move it onto the Session",
		})
	}
	sort.Slice(s.Sites, func(i, j int) bool { return s.Sites[i].Key < s.Sites[j].Key })
	return s, nil
}

type globalVar struct {
	key, file string
	line      int
	writes    []string
}

type globalsCollector struct {
	info   *types.Info
	vars   map[*types.Var]*globalVar
	inInit bool
}

// declare records the package-level variables f declares, but for the blank
// one and cobra command definitions.
func (g *globalsCollector) declare(pkg *packages.Package, root string, f *ast.File) {
	file := pkg.Fset.Position(f.Pos()).Filename
	rel, relErr := filepath.Rel(root, file)
	if relErr != nil {
		rel = file
	}
	rel = filepath.ToSlash(rel)
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, isValue := spec.(*ast.ValueSpec)
			if !isValue {
				continue
			}
			for _, id := range vs.Names {
				v, isVar := pkg.TypesInfo.Defs[id].(*types.Var)
				if id.Name == "_" || !isVar || types.TypeString(v.Type(), nil) == cobraCommandType {
					continue
				}
				g.vars[v] = &globalVar{
					key:  rel + ":" + id.Name,
					file: rel,
					line: pkg.Fset.Position(id.Pos()).Line,
				}
			}
		}
	}
}

// root is the package variable an lvalue-ish expression writes through, or nil.
func (g *globalsCollector) root(e ast.Expr) *globalVar {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.SelectorExpr:
			if _, isPkg := g.info.Uses[identOf(x.X)].(*types.PkgName); isPkg {
				e = x.Sel // pkg.Var: never this package's, kept for completeness
				continue
			}
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.Ident:
			if v, ok := g.info.Uses[x].(*types.Var); ok {
				return g.vars[v]
			}
			return nil
		default:
			return nil
		}
	}
}

func identOf(e ast.Expr) *ast.Ident {
	id, _ := e.(*ast.Ident)
	return id
}

func (g *globalsCollector) note(e ast.Expr, how string, initToo bool) {
	if g.inInit && !initToo {
		return
	}
	if v := g.root(e); v != nil {
		v.writes = append(v.writes, how)
	}
}

func (g *globalsCollector) visit(n ast.Node) bool {
	switch x := n.(type) {
	case *ast.AssignStmt:
		if x.Tok != token.DEFINE {
			for _, lhs := range x.Lhs {
				g.note(lhs, "assigned", false)
			}
		}
	case *ast.IncDecStmt:
		g.note(x.X, "assigned", false)
	case *ast.RangeStmt:
		if x.Tok == token.ASSIGN {
			if x.Key != nil {
				g.note(x.Key, "assigned", false)
			}
			if x.Value != nil {
				g.note(x.Value, "assigned", false)
			}
		}
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			g.note(x.X, "address taken", true)
		}
	case *ast.CallExpr:
		if id := identOf(x.Fun); id != nil && len(x.Args) > 0 {
			if b, ok := g.info.Uses[id].(*types.Builtin); ok && (b.Name() == "delete" || b.Name() == "clear") {
				g.note(x.Args[0], b.Name()+"d", false)
			}
		}
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
			g.notePointerMethod(sel)
		}
	}
	return true
}

// notePointerMethod records v.M() where M has a pointer receiver and v is not
// a pointer: Go takes &v implicitly.
func (g *globalsCollector) notePointerMethod(sel *ast.SelectorExpr) {
	selection, ok := g.info.Selections[sel]
	if !ok || selection.Kind() != types.MethodVal {
		return
	}
	fn, ok := selection.Obj().(*types.Func)
	if !ok {
		return
	}
	recv := fn.Signature().Recv()
	if recv == nil {
		return
	}
	if _, ptrRecv := recv.Type().(*types.Pointer); !ptrRecv {
		return
	}
	if _, ptrVal := g.info.TypeOf(sel.X).Underlying().(*types.Pointer); ptrVal {
		return
	}
	g.note(sel.X, "pointer method "+fn.Name(), false)
}

func uniqueStrings(in []string) []string {
	var out []string
	for i, s := range in {
		if i == 0 || s != in[i-1] {
			out = append(out, s)
		}
	}
	return out
}
