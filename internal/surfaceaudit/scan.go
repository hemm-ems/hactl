package surfaceaudit

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// skipDirs are directories no surface is derived from.
var skipDirs = map[string]bool{
	"vendor": true, "node_modules": true, "testdata": true, "_archive": true,
	"dist": true, "bin": true,
}

// srcFile is one parsed non-test source file.
type srcFile struct {
	rel  string
	fset *token.FileSet
	ast  *ast.File
}

// scanSources parses every non-test .go file under root, ignoring build tags.
//
// Tags are ignored on purpose. A rule about how the product renders a timestamp
// or resolves a target holds in every build configuration, and reading only
// what the untagged build compiles is the same narrowing that made the Docker
// tiers invisible to the linter for months.
func scanSources(root string) ([]srcFile, error) {
	var out []srcFile
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, parseErr := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if parseErr != nil {
			return fmt.Errorf("parsing %s: %w", path, parseErr)
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			rel = path
		}
		out = append(out, srcFile{rel: filepath.ToSlash(rel), fset: fset, ast: f})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out, nil
}

// enclosingFunc names the function a node sits in, receiver included.
func enclosingFunc(f *ast.File, pos token.Pos) string {
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || pos < fn.Pos() || pos > fn.End() {
			continue
		}
		if fn.Recv != nil && len(fn.Recv.List) > 0 {
			return "(" + typeName(fn.Recv.List[0].Type) + ")." + fn.Name.Name
		}
		return fn.Name.Name
	}
	return ""
}

// litString returns the value of an untyped string literal, or "".
func litString(e ast.Expr) string {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return ""
	}
	v, err := strconv.Unquote(lit.Value)
	if err != nil {
		return ""
	}
	return v
}

func typeName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.StarExpr:
		return "*" + typeName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		return typeName(t.X) + "." + t.Sel.Name
	}
	return "?"
}

// ---------------------------------------------------------------------------
// Clock surface
// ---------------------------------------------------------------------------

// clockLayoutTokens are the reference-time fragments that mean a string literal
// is a Go time layout carrying a wall clock. Only hour tokens count: a
// date-only layout has no clock to place in the wrong zone.
//
// Matching the layout rather than the function name is the point. The timezone
// fix reached `formatShortTime` and missed `shortTimestamp`, which renders a
// clock by slicing the ISO string and never mentions time at all. A rule keyed
// on names could not have seen it; a rule keyed on "this code produces an
// hour:minute a human will read" does.
var clockLayoutTokens = []string{"15:04", "3:04", "03:04"}

// isoClockCut recognises the other way to produce a wall clock: cutting the ISO
// timestamp apart. `strings.Cut(ts, "T")` on an RFC3339 string yields the clock
// in the source's own zone, which for Home Assistant is always UTC — and it
// never parses a time, so no fixture and no layout change can reach it. This is
// the spelling `analyze.shortTimestamp` uses, and the reason the timezone fix
// could not have found it by looking at time handling.
//
// The separator must be an argument to a string-splitting call. A bare "T" is
// otherwise just a letter, and matching it anywhere reports a `case "T":` in a
// type switch as a timestamp renderer.
const isoClockCut = "T"

// stringSplitters are the calls whose separator argument decides where a
// string is cut.
var stringSplitters = map[string]bool{
	"Cut": true, "Split": true, "SplitN": true, "Index": true,
	"LastIndex": true, "CutPrefix": true, "CutSuffix": true,
}

// ClockSurface is every place the product renders a wall clock a human reads.
//
// Rule: Home Assistant reports timestamps in UTC and hactl's reader is in their
// own zone, so every site that renders an hour must convert. There is no
// correct site that does not — which is what makes the surface closable.
func ClockSurface(root string) (Surface, error) {
	files, err := scanSources(root)
	if err != nil {
		return Surface{}, err
	}
	type hit struct {
		site Site
		why  []string
		at   map[token.Position]bool // each piece of evidence once (D-371)
	}
	byKey := map[string]*hit{}
	var order []string

	record := func(f srcFile, pos token.Pos, why string) {
		fn := enclosingFunc(f.ast, pos)
		if fn == "" {
			return // package-level layout constants are not renderers
		}
		key := f.rel + ":" + fn
		h, ok := byKey[key]
		if !ok {
			p := f.fset.Position(pos)
			h = &hit{site: Site{Key: key, File: f.rel, Line: p.Line}, at: map[token.Position]bool{}}
			byKey[key] = h
			order = append(order, key)
		}
		h.at[f.fset.Position(pos)] = true
		if slices.Contains(h.why, why) {
			return
		}
		h.why = append(h.why, why)
	}

	for _, f := range files {
		ast.Inspect(f.ast, func(n ast.Node) bool {
			if pos, why, ok := clockEvidence(n); ok {
				record(f, pos, why)
			}
			return true
		})
	}

	sort.Strings(order)
	s := Surface{
		Name: "clock",
		Rule: "every site that renders a wall clock converts Home Assistant's UTC to the reader's zone",
	}
	for _, key := range order {
		h := byKey[key]
		h.site.Note = strings.Join(h.why, "; ")
		h.site.Key = CountedKey(h.site.Key, len(h.at))
		s.Sites = append(s.Sites, h.site)
	}
	return s, nil
}

// clockEvidence reports whether a node produces a wall clock, and how.
//
// The two spellings are separated because only one of them is discoverable by
// looking at time handling. A layout literal says "this is a timestamp" out
// loud; cutting the ISO string on "T" does not, and that is the spelling the
// timezone fix walked past.
func clockEvidence(n ast.Node) (pos token.Pos, why string, ok bool) {
	if call, isCall := n.(*ast.CallExpr); isCall {
		sel, isSel := call.Fun.(*ast.SelectorExpr)
		if !isSel || !stringSplitters[sel.Sel.Name] {
			return 0, "", false
		}
		for _, arg := range call.Args {
			if litString(arg) == isoClockCut {
				return call.Pos(), `cuts an ISO timestamp on "T" without parsing it`, true
			}
		}
		return 0, "", false
	}
	lit, isLit := n.(*ast.BasicLit)
	if !isLit || lit.Kind != token.STRING {
		return 0, "", false
	}
	val, err := strconv.Unquote(lit.Value)
	if err != nil {
		return 0, "", false
	}
	for _, tok := range clockLayoutTokens {
		if strings.Contains(val, tok) {
			return lit.Pos(), "clock layout " + strconv.Quote(val), true
		}
	}
	return 0, "", false
}

// ---------------------------------------------------------------------------
// Target-resolution surface
// ---------------------------------------------------------------------------

// runFuncTarget reports the target and writer parameters of a
// `run<Family><Verb>` command entrypoint, or ("", "") when the function takes
// no caller-supplied target.
//
// The convention across internal/cmd is exact and machine-readable:
//
//	func runAutoApply(ctx context.Context, w io.Writer, autoID string) error
//
// A string parameter after (ctx, w) is an identifier the caller typed, which
// means it is an identifier that has to resolve.
func runFuncTarget(fn *ast.FuncDecl) (target, writer string) {
	if fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "run") || fn.Type.Params == nil {
		return "", ""
	}
	var flat []struct{ name, typ string }
	for _, p := range fn.Type.Params.List {
		t := typeName(p.Type)
		if len(p.Names) == 0 {
			flat = append(flat, struct{ name, typ string }{"", t})
			continue
		}
		for _, n := range p.Names {
			flat = append(flat, struct{ name, typ string }{n.Name, t})
		}
	}
	if len(flat) < 3 || flat[0].typ != "context.Context" || flat[1].typ != "io.Writer" {
		return "", ""
	}
	if flat[2].typ != "string" {
		return "", ""
	}
	return flat[2].name, flat[1].name
}

// referencesIdent reports whether an expression mentions a given identifier.
func referencesIdent(e ast.Expr, name string) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// returnGuards collects the variables whose failure branch leaves the function.
//
// Both ways this repository reports a lookup that found nothing count, because
// both are real resolution:
//
//	if err != nil { return err }               // error-returning fetch
//	switch { case defErr != nil: return … }
//	if !ok { return fmt.Errorf("not found") }  // bool-returning resolver
//
// and none of these does, which is the distinction the whole rule rests on:
//
//	if err != nil { slog.Warn("could not …", "error", err) }
//	switch { case diffErr != nil: slog.Warn(…) }   // and then carries on
//	if !ok { entityID = "automation." + autoID }   // guesses instead
func returnGuards(fn *ast.FuncDecl) map[string]bool {
	out := map[string]bool{}
	consider := func(cond ast.Expr, body ast.Node) {
		var name string
		switch c := cond.(type) {
		case *ast.BinaryExpr:
			// `err != nil`
			if c.Op != token.NEQ || !isNilIdent(c.Y) {
				return
			}
			id, ok := c.X.(*ast.Ident)
			if !ok {
				return
			}
			name = id.Name
		case *ast.UnaryExpr:
			// `!ok`
			if c.Op != token.NOT {
				return
			}
			id, ok := c.X.(*ast.Ident)
			if !ok {
				return
			}
			name = id.Name
		default:
			return
		}
		returns := false
		ast.Inspect(body, func(n ast.Node) bool {
			if _, isRet := n.(*ast.ReturnStmt); isRet {
				returns = true
			}
			return !returns
		})
		if returns {
			out[name] = true
		}
	}
	ast.Inspect(fn, func(n ast.Node) bool {
		switch st := n.(type) {
		case *ast.IfStmt:
			consider(st.Cond, st.Body)
		case *ast.CaseClause:
			for _, c := range st.List {
				consider(c, &ast.BlockStmt{List: st.Body})
			}
		}
		return true
	})
	return out
}

func isNilIdent(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "nil"
}

// targetAliases follows the identifier the caller typed through the plain
// renames a command does before using it — `configID := automationID`,
// `entityID := autoID`. Without this the analysis loses the target at the first
// assignment and calls a command unresolved that resolves one line later.
//
// A PLAIN RENAME, and nothing else. The docstring said that from the start; the
// code said "any assignment whose right-hand side mentions an alias", which is
// a different and much wider claim — `entries = FilterByComponent(entries, name)`
// made `entries` an alias of the target, so the next err-binding call that
// touched `entries` read as resolution and `cc logs` never appeared on this
// surface (recorded in WP3 as known, unfixed, because tightening it changes
// membership tree-wide).
//
// It bit for real in WP7: `hits, scope := scanDashboards(…, target)` aliased
// BOTH results, `scope` flowed into a partial-sweep gate whose error escapes,
// and `dash grep` — the anchor this surface's own machinery test names as
// structural, "nothing that would remove it" — silently left the surface. A
// value derived FROM the target is not the target: only `x := target` is.
func targetAliases(fn *ast.FuncDecl, target string) map[string]bool {
	aliases := map[string]bool{target: true}
	for range 4 { // a fixpoint; command bodies never chain renames deeper
		grew := false
		ast.Inspect(fn, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
				return true
			}
			rhs, isID := as.Rhs[0].(*ast.Ident)
			if !isID || !aliases[rhs.Name] {
				return true
			}
			if lhs, lhsIsID := as.Lhs[0].(*ast.Ident); lhsIsID && lhs.Name != "_" && !aliases[lhs.Name] {
				aliases[lhs.Name] = true
				grew = true
			}
			return true
		})
		if !grew {
			break
		}
	}
	return aliases
}

// writerCalls are the ways a command emits its answer to the caller.
var writerCalls = map[string]bool{
	"Fprint": true, "Fprintf": true, "Fprintln": true, "Fwrite": true,
}

// firstOutput returns the position of the first write to the command's writer,
// or token.NoPos when the function prints nothing.
func firstOutput(fn *ast.FuncDecl, writer string) token.Pos {
	pos := token.NoPos
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !writerCalls[sel.Sel.Name] || len(call.Args) == 0 {
			return true
		}
		if !referencesIdent(call.Args[0], writer) {
			return true
		}
		if pos == token.NoPos || call.Pos() < pos {
			pos = call.Pos()
		}
		return true
	})
	return pos
}

// firstEscapingTargetCall returns the position of the earliest call that both
// takes the caller-supplied identifier and has its error returned.
func firstEscapingTargetCall(fn *ast.FuncDecl, target string) token.Pos {
	guards := returnGuards(fn)
	if len(guards) == 0 {
		return token.NoPos
	}
	aliases := targetAliases(fn, target)
	pos := token.NoPos
	check := func(as *ast.AssignStmt) {
		if !callArgsMention(as.Rhs, aliases) || !assignsAnyGuard(as.Lhs, guards) {
			return
		}
		if pos == token.NoPos || as.Pos() < pos {
			pos = as.Pos()
		}
	}
	ast.Inspect(fn, func(n ast.Node) bool {
		switch st := n.(type) {
		case *ast.AssignStmt:
			check(st)
		case *ast.IfStmt:
			// `if _, err := f(target); err != nil { return … }`
			if as, ok := st.Init.(*ast.AssignStmt); ok {
				check(as)
			}
		}
		return true
	})
	return pos
}

// callArgsMention reports whether any call on the right-hand side passes one of
// the target's aliases as an argument.
func callArgsMention(rhs []ast.Expr, aliases map[string]bool) bool {
	for _, r := range rhs {
		call, ok := r.(*ast.CallExpr)
		if !ok {
			continue
		}
		for _, arg := range call.Args {
			for a := range aliases {
				if referencesIdent(arg, a) {
					return true
				}
			}
		}
	}
	return false
}

// assignsAnyGuard reports whether the left-hand side binds a variable whose
// failure branch leaves the function.
func assignsAnyGuard(lhs []ast.Expr, guards map[string]bool) bool {
	for _, l := range lhs {
		if id, ok := l.(*ast.Ident); ok && guards[id.Name] {
			return true
		}
	}
	return false
}

// targetResolvedBeforeOutput is the structural form of the manual's promise:
// "Dry runs resolve their target before printing a plan … a preview fails
// exactly where --confirm would."
//
// Ordering is the whole rule, and it is why a weaker phrasing does not work.
// Asking only "does the target's failure escape somewhere?" passes
// `runAutoApply`: it hands autoID to writer.Apply, whose error is returned. But
// on the dry-run path Apply never fetches, so that return is unreachable for a
// bad id — while the *earlier* fetch that would have caught it, writer.Diff,
// has its 404 demoted to slog.Warn. By the time any error could escape, the
// command has already printed "validation: ok" and invited --confirm.
//
// Asking instead "can the target's failure escape before the first byte of the
// answer?" separates it from its sibling exactly. `script apply` fetches the
// remote definition, returns the fetch error, and only then prints. Same
// operation, same family, opposite order.
func targetResolvedBeforeOutput(fn *ast.FuncDecl, target, writer string) bool {
	resolve := firstEscapingTargetCall(fn, target)
	if resolve == token.NoPos {
		return false
	}
	out := firstOutput(fn, writer)
	if out == token.NoPos {
		return true // resolves and prints nothing: nothing can be a false plan
	}
	return resolve < out
}

// TargetSurface is every command entrypoint that accepts an identifier from the
// caller and can finish successfully even when that identifier names nothing.
//
// Rule: a command resolves the identifier it was handed before acting on it, so
// that a target which cannot be resolved is an error rather than a plan, and
// every command in a family accepts every identifier the family prints.
//
// `auto apply` is the case this exists for. It fetches the remote config with
// the id it was given, logs the 404 as a WARN, prints "validation: ok" and
// "dry-run: … use --confirm to apply", and exits 0 — a success-shaped plan for
// an automation that does not exist, against an endpoint whose POST is
// create-or-update. Its sibling `script apply` returns the identical error.
func TargetSurface(root string) (Surface, error) {
	files, err := scanSources(root)
	if err != nil {
		return Surface{}, err
	}
	s := Surface{
		Name: "target",
		Rule: "an identifier that resolves to nothing ends the command, rather than becoming a plan",
	}
	for _, f := range files {
		if !strings.HasPrefix(f.rel, "internal/cmd/") {
			continue
		}
		for _, decl := range f.ast.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			target, writer := runFuncTarget(fn)
			if target == "" || target == "_" {
				continue
			}
			if targetResolvedBeforeOutput(fn, target, writer) {
				continue
			}
			s.Sites = append(s.Sites, Site{
				Key:  f.rel + ":" + fn.Name.Name,
				File: f.rel,
				Line: f.fset.Position(fn.Pos()).Line,
				Note: "prints before an unresolvable " + target + " can fail it",
			})
		}
	}
	sort.Slice(s.Sites, func(i, j int) bool { return s.Sites[i].Key < s.Sites[j].Key })
	return s, nil
}

// ---------------------------------------------------------------------------
// Preview surface
// ---------------------------------------------------------------------------

// PreviewSurface is every command entrypoint that has a --confirm gate but does
// not build its preview with the shared dryRun() plan.
//
// Rule (H-2, second half): a preview is machine-readable. dryRunPlan.render is
// the only thing in the package that consults --json, so a preview assembled
// with Fprintf is prose no matter what the caller asked for.
//
// Nine previews were in exactly that state — `svc call` and `script run` among
// them, the two an MCP caller reaches for most — while the cited enforcement,
// TestPreviewJSONIsMachineReadable, exercised `helper create` and nothing else.
// A tenth, `auto create`, did build a plan but printed a prose validation line
// to the same writer first, so its stdout did not parse either. That one is not
// visible here; it is why the gate has an executable half as well.
func PreviewSurface(root string) (Surface, error) {
	files, err := scanSources(root)
	if err != nil {
		return Surface{}, err
	}
	s := Surface{
		Name:       "preview",
		Rule:       "a preview is built with dryRun(), which is the only renderer that honours --json",
		AllowEmpty: true,
	}
	cmdFuncs := packageFuncs(files, "internal/cmd/")
	for _, f := range files {
		if !strings.HasPrefix(f.rel, "internal/cmd/") {
			continue
		}
		for _, decl := range f.ast.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "run") {
				continue
			}
			if !gatesOnConfirm(fn) || buildsAPreview(fn, cmdFuncs) {
				continue
			}
			s.Sites = append(s.Sites, Site{
				Key:  f.rel + ":" + fn.Name.Name,
				File: f.rel,
				Line: f.fset.Position(fn.Pos()).Line,
				Note: "has a --confirm gate and no dryRun() plan",
			})
		}
	}
	sort.Slice(s.Sites, func(i, j int) bool { return s.Sites[i].Key < s.Sites[j].Key })
	return s, nil
}

// gatesOnConfirm reports whether a function branches on a --confirm flag.
func gatesOnConfirm(fn *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if ok && strings.HasPrefix(id.Name, "flag") && strings.HasSuffix(id.Name, "Confirm") {
			found = true
		}
		return !found
	})
	return found
}

// packageFuncs indexes every package-level function under a directory prefix,
// so a call can be followed one level.
func packageFuncs(files []srcFile, prefix string) map[string]*ast.FuncDecl {
	out := map[string]*ast.FuncDecl{}
	for _, f := range files {
		if !strings.HasPrefix(f.rel, prefix) {
			continue
		}
		for _, decl := range f.ast.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
				out[fn.Name.Name] = fn
			}
		}
	}
	return out
}

// buildsAPreview reports whether a function reaches dryRun(), directly or
// through one same-package helper.
//
// The indirection is real and correct code: `ent set-label`, `ent set-area` and
// `label create` each assemble their plan in a named `dryRun…Summary` helper so
// the confirmed and preview paths cannot describe different things. A gate that
// only matched the direct call would have reported all three as defects, and a
// gate that cries wolf is one people learn to override.
func buildsAPreview(fn *ast.FuncDecl, pkg map[string]*ast.FuncDecl) bool {
	return reachesFunc(fn, "dryRun", pkg)
}

// reachesFunc reports whether fn calls the named same-package function,
// directly or through one same-package helper hop.
func reachesFunc(fn *ast.FuncDecl, name string, pkg map[string]*ast.FuncDecl) bool {
	if callsNamedFunc(fn, name) {
		return true
	}
	reached := false
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || reached {
			return !reached
		}
		id, isID := call.Fun.(*ast.Ident)
		if !isID {
			return true
		}
		if helper, known := pkg[id.Name]; known && callsNamedFunc(helper, name) {
			reached = true
		}
		return !reached
	})
	return reached
}

// callsNamedFunc reports whether a function directly calls the named
// package-level function.
func callsNamedFunc(fn *ast.FuncDecl, name string) bool {
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, isID := call.Fun.(*ast.Ident); isID && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// reachesMethod is reachesFunc for a method: fn calls a method of that name
// (x.Name(…)), directly or through one package function that does.
func reachesMethod(fn *ast.FuncDecl, name string, pkg map[string]*ast.FuncDecl) bool {
	if callsNamedMethod(fn, name) {
		return true
	}
	reached := false
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || reached {
			return !reached
		}
		if id, isID := call.Fun.(*ast.Ident); isID {
			if helper, known := pkg[id.Name]; known && callsNamedMethod(helper, name) {
				reached = true
			}
		}
		return !reached
	})
	return reached
}

// callsNamedMethod reports whether a function calls a method of that name.
func callsNamedMethod(fn *ast.FuncDecl, name string) bool {
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, isSel := call.Fun.(*ast.SelectorExpr); isSel && sel.Sel.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// ---------------------------------------------------------------------------
// Result surface
// ---------------------------------------------------------------------------

// ResultSurface is every write to a command's own output writer, inside a
// --confirm-gated entrypoint, that is neither guarded by --json nor rendered
// through a renderer that consults it.
//
// Rule (H-10, applied to the confirmed branch): `--json` is a machine contract
// on the path that WROTE, not only on the path that planned. PreviewSurface
// closed the preview half — no --confirm-gated command may assemble a plan
// outside dryRun(). Nothing closed the other half, and the result was the
// symmetric defect one branch over: `svc call --confirm --json` printed
// `called script.turn_on` in prose, exit 0, immediately after really firing the
// script, and the same omission sat unnoticed on area/label/floor create and
// delete, tpl create and delete, ent set-area/set-label, device set-area,
// script/auto/helper create/delete/apply, dash create/save/delete and rollback
// — every write command in the tree except the four whose result already went
// through renderFlowResult or a format.Table.
//
// The two halves are one law and were fixed a release apart precisely because
// the first fix's scope was "the preview", which is the enumeration this
// package exists to replace. The extractor is deliberately the mirror image of
// PreviewSurface's: same set of entrypoints, other branch.
//
// A site is flagged when ALL of the following hold, which is exactly the shape
// the defect takes:
//
//   - the enclosing function is a `run…` entrypoint that branches on a
//     `flag…Confirm` variable, so it is a write command (H-2 makes --confirm
//     the definition of one);
//   - it calls fmt.Fprint/Fprintf/Fprintln on the function's io.Writer
//     parameter, i.e. on the caller's stdout rather than on a buffer or on
//     stderr;
//   - no enclosing `if`/`switch` in the same function mentions flagJSON, so the
//     line is printed whatever the caller asked for.
//
// Text a command prints under `if !flagJSON` is not a violation: that is the
// human branch of a command whose machine branch is elsewhere. Neither is
// `done(…).text(…).render(w)`, which is a method call and honours --json
// itself. Both spellings are in the tree and both are correct.
func ResultSurface(root string) (Surface, error) {
	files, err := scanSources(root)
	if err != nil {
		return Surface{}, err
	}
	s := Surface{
		Name:       "result",
		Rule:       "a confirmed write reports its outcome through a renderer that honours --json, never as unconditional prose",
		AllowEmpty: true,
	}
	c := &resultCollector{helpers: cmdHelperDecls(files), byKey: map[string]*Site{}}
	for _, f := range files {
		if !strings.HasPrefix(f.rel, "internal/cmd/") {
			continue
		}
		for _, decl := range f.ast.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "run") && gatesOnConfirm(fn) {
				c.entrypoint(f, fn)
			}
		}
	}
	for _, site := range c.byKey {
		s.Sites = append(s.Sites, *site)
	}
	sort.Slice(s.Sites, func(i, j int) bool { return s.Sites[i].Key < s.Sites[j].Key })
	return s, nil
}

// resultCollector gathers ResultSurface's sites, one per print line, merging
// the notes of a helper several entrypoints reach.
type resultCollector struct {
	helpers map[string]cmdHelper
	byKey   map[string]*Site
}

// entrypoint records a --confirm-gated run function's unguarded prints, and
// those of the helpers it hands its writer to.
func (c *resultCollector) entrypoint(f srcFile, fn *ast.FuncDecl) {
	writer := writerParamName(fn)
	if writer == "" {
		return
	}
	scan := &writerPrintScan{writer: writer}
	scan.stmts(fn.Body.List, false)
	for _, hit := range scan.out {
		c.add(f, fn.Name.Name, hit, "fmt."+hit.fn+" to "+writer+" with no --json branch above it")
	}
	// One helper hop (D-372): the writer handed, unguarded, to a same-package
	// function is the command's stdout there too. The result of three
	// `companion wireguard` writes is rendered by writeWireguardAction, and a
	// prose line above its --json branch passed every gate (review 2026-12-06,
	// M1d).
	for _, hop := range scan.hops {
		h, known := c.helpers[hop.name]
		if !known || h.decl == fn {
			continue
		}
		param := writerParamAt(h.decl, hop.arg)
		if param == "" {
			continue
		}
		for _, hit := range unguardedWriterPrints(h.decl, param) {
			c.add(h.file, h.decl.Name.Name, hit, "fmt."+hit.fn+" to the "+fn.Name.Name+" writer with no --json branch above it")
		}
	}
}

func (c *resultCollector) add(f srcFile, fn string, hit writerPrint, note string) {
	line := f.fset.Position(hit.pos).Line
	key := fmt.Sprintf("%s:%s:%d", f.rel, fn, line)
	if prev := c.byKey[key]; prev != nil {
		if !strings.Contains(prev.Note, note) {
			prev.Note += "; " + note
		}
		return
	}
	c.byKey[key] = &Site{Key: key, File: f.rel, Line: line, Note: note}
}

// cmdHelper is one package-level function of internal/cmd and its file.
type cmdHelper struct {
	file srcFile
	decl *ast.FuncDecl
}

// cmdHelperDecls indexes internal/cmd's package-level functions by name, so a
// writer handed to one can be followed one hop.
func cmdHelperDecls(files []srcFile) map[string]cmdHelper {
	out := map[string]cmdHelper{}
	for _, f := range files {
		if !strings.HasPrefix(f.rel, "internal/cmd/") {
			continue
		}
		for _, decl := range f.ast.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Body != nil {
				out[fn.Name.Name] = cmdHelper{file: f, decl: fn}
			}
		}
	}
	return out
}

// writerParamAt names the parameter at position i when it is an io.Writer,
// or "" when it is not.
func writerParamAt(fn *ast.FuncDecl, i int) string {
	if fn.Type.Params == nil {
		return ""
	}
	n := 0
	for _, field := range fn.Type.Params.List {
		names := len(field.Names)
		if names == 0 {
			names = 1
		}
		if i < n+names {
			sel, ok := field.Type.(*ast.SelectorExpr)
			if !ok || len(field.Names) == 0 {
				return ""
			}
			pkg, isID := sel.X.(*ast.Ident)
			if !isID || pkg.Name != "io" || sel.Sel.Name != "Writer" {
				return ""
			}
			return field.Names[i-n].Name
		}
		n += names
	}
	return ""
}

// writerParamName returns the name of the function's io.Writer parameter, or
// "" when it has none. The convention in internal/cmd is `w io.Writer`, but the
// name is read from the signature rather than assumed, so a renamed parameter
// does not make a whole entrypoint invisible to the sweep.
func writerParamName(fn *ast.FuncDecl) string {
	if fn.Type.Params == nil {
		return ""
	}
	for _, field := range fn.Type.Params.List {
		sel, ok := field.Type.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		pkg, isID := sel.X.(*ast.Ident)
		if !isID || pkg.Name != "io" || sel.Sel.Name != "Writer" {
			continue
		}
		if len(field.Names) > 0 {
			return field.Names[0].Name
		}
	}
	return ""
}

// writerPrint is one fmt.Fprint… call on a command's output writer.
type writerPrint struct {
	pos token.Pos
	fn  string
}

// unguardedWriterPrints returns every fmt.Fprint… onto writer inside fn that
// runs whatever the caller asked --json for.
//
// Two spellings of the guard are correct Go and both are in the tree, so the
// walk is block-aware rather than a plain ast.Inspect with an enclosing-node
// stack:
//
//	if !flagJSON { fmt.Fprintf(w, …) }     // lexically enclosed
//	if flagJSON { …; return }              // an early return; what follows is
//	fmt.Fprintf(w, …)                      // the text branch by elimination
//
// `config delete` is written the second way and is correct; a stack-only check
// reports it, and a gate that cries wolf is one people learn to override — the
// same reasoning buildsAPreview follows one helper hop for.
//
// The polarity is deliberately not read. `if flagJSON`, `if !flagJSON` and
// `switch { case flagJSON: … }` all count as a branch on the flag, because what
// the rule needs is that SOME branch answers the machine, not that a particular
// one does.
func unguardedWriterPrints(fn *ast.FuncDecl, writer string) []writerPrint {
	s := &writerPrintScan{writer: writer}
	s.stmts(fn.Body.List, false)
	return s.out
}

// writerPrintScan carries the walk's state so each statement kind is one small
// method rather than one branch of a single very large switch.
type writerPrintScan struct {
	writer string
	out    []writerPrint
	// hops are the unguarded calls of a package-level function that pass the
	// writer on — where ResultSurface looks one level further.
	hops []writerHop
}

// writerHop is one call that hands the command's writer to a named function,
// as its arg-th argument.
type writerHop struct {
	name string
	arg  int
}

// record collects every fmt.Fprint… onto the command's writer inside a node
// that no --json branch guards.
func (s *writerPrintScan) record(n ast.Node) {
	ast.Inspect(n, func(m ast.Node) bool {
		call, ok := m.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, isIdent := call.Fun.(*ast.Ident); isIdent {
			for i, arg := range call.Args {
				if a, isArg := arg.(*ast.Ident); isArg && a.Name == s.writer {
					s.hops = append(s.hops, writerHop{name: id.Name, arg: i})
				}
			}
			return true
		}
		sel, isSel := call.Fun.(*ast.SelectorExpr)
		if !isSel {
			return true
		}
		pkg, isID := sel.X.(*ast.Ident)
		if !isID || pkg.Name != "fmt" || !strings.HasPrefix(sel.Sel.Name, "Fprint") || len(call.Args) == 0 {
			return true
		}
		if dst, isDst := call.Args[0].(*ast.Ident); isDst && dst.Name == s.writer {
			s.out = append(s.out, writerPrint{pos: call.Pos(), fn: sel.Sel.Name})
		}
		return true
	})
}

// stmts walks a block, carrying the guard forward past an early return.
func (s *writerPrintScan) stmts(list []ast.Stmt, guarded bool) {
	for _, st := range list {
		s.stmt(st, guarded)
		if isJSONEarlyReturn(st) {
			guarded = true
		}
	}
}

func (s *writerPrintScan) stmt(st ast.Stmt, guarded bool) {
	switch t := st.(type) {
	case nil:
		return
	case *ast.BlockStmt:
		s.stmts(t.List, guarded)
	case *ast.IfStmt:
		inner := guarded || mentionsJSONFlag(t.Cond)
		s.stmt(t.Init, guarded)
		s.stmts(t.Body.List, inner)
		s.stmt(t.Else, inner)
	case *ast.SwitchStmt:
		s.switchStmt(t, guarded)
	case *ast.TypeSwitchStmt:
		s.clauses(t.Body.List, guarded)
	case *ast.ForStmt:
		s.stmts(t.Body.List, guarded)
	case *ast.RangeStmt:
		s.stmts(t.Body.List, guarded)
	case *ast.LabeledStmt:
		s.stmt(t.Stmt, guarded)
	case *ast.SelectStmt:
		s.clauses(t.Body.List, guarded)
	default:
		if !guarded {
			s.record(st)
		}
	}
}

func (s *writerPrintScan) switchStmt(t *ast.SwitchStmt, guarded bool) {
	tagGuards := t.Tag != nil && mentionsJSONFlag(t.Tag)
	for _, c := range t.Body.List {
		clause, ok := c.(*ast.CaseClause)
		if !ok {
			continue
		}
		inner := guarded || tagGuards
		for _, e := range clause.List {
			if mentionsJSONFlag(e) {
				inner = true
			}
		}
		s.stmts(clause.Body, inner)
	}
}

// clauses walks the bodies of a type-switch or select, which carry no condition
// this rule can read.
func (s *writerPrintScan) clauses(list []ast.Stmt, guarded bool) {
	for _, c := range list {
		switch clause := c.(type) {
		case *ast.CaseClause:
			s.stmts(clause.Body, guarded)
		case *ast.CommClause:
			s.stmts(clause.Body, guarded)
		}
	}
}

// isJSONEarlyReturn reports the `if flagJSON { … return }` shape: the machine
// was answered and the function left, so everything below it in that block is
// the human branch.
func isJSONEarlyReturn(st ast.Stmt) bool {
	ifs, ok := st.(*ast.IfStmt)
	return ok && ifs.Else == nil && mentionsJSONFlag(ifs.Cond) && blockTerminates(ifs.Body)
}

// mentionsJSONFlag reports whether an expression reads the --json flag, in
// either polarity: what the rule needs is that SOME branch answers the machine,
// not that a particular one does.
func mentionsJSONFlag(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(m ast.Node) bool {
		if id, ok := m.(*ast.Ident); ok && id.Name == "flagJSON" {
			found = true
		}
		return !found
	})
	return found
}

// blockTerminates reports whether a block's last statement leaves it — the
// property that makes an `if flagJSON { … return }` guard everything below it.
func blockTerminates(b *ast.BlockStmt) bool {
	if b == nil || len(b.List) == 0 {
		return false
	}
	switch last := b.List[len(b.List)-1].(type) {
	case *ast.ReturnStmt, *ast.BranchStmt:
		return true
	case *ast.ExprStmt:
		call, ok := last.X.(*ast.CallExpr)
		if !ok {
			return false
		}
		if id, isID := call.Fun.(*ast.Ident); isID && id.Name == "panic" {
			return true
		}
		sel, isSel := call.Fun.(*ast.SelectorExpr)
		if !isSel {
			return false
		}
		pkg, isPkg := sel.X.(*ast.Ident)
		return isPkg && pkg.Name == "os" && sel.Sel.Name == "Exit"
	default:
		return false
	}
}

// ---------------------------------------------------------------------------
// Object-reference surfaces: automations, scripts, templates
// ---------------------------------------------------------------------------

// objectRefFamily describes one family whose commands take a reference to one
// of its objects, and the one resolver every such command must reach.
//
// Automations had this gate alone (autoref) while scripts and templates each
// looked their target up the narrowest way — the bare config key, the bare
// unique_id — so `script cat script.<key>` and `tpl delete <entity_id>`
// answered "not found" for objects that existed (#220, #227). The rule was
// never automation-specific; only its enforcement was (D-298).
type objectRefFamily struct {
	// surface is the manifest name under dev/surfaces.
	surface string
	// resolver is the one method that accepts every identifier form the
	// family prints: a method of internal/resolve's Resolver, matched by its
	// name at the call (r.AutomationRef(…)). Its home is held by
	// ObjectResolutionViolations, so a function of the same name declared
	// anywhere else is not the resolver.
	resolver string
	// claim is the bold lead-in of the docs/manual.md sentence that makes the
	// promise, e.g. "**Automation identifiers:**".
	claim string
	// param reports whether a run-entrypoint's target parameter is a reference
	// of this family, by the package's naming convention.
	param func(name string) bool
	rule  string
	noun  string
}

var (
	// automationRefFamily: Resolver.AutomationRef is the one method that turns any identifier hactl
	// prints for an automation — config `id:`, alias, entity_id, or the
	// entity's object id — into the live automation. Every wrapper
	// (resolveAutomationConfigID, automationConfigIDFor, automationEntityIDFor)
	// is a one-hop caller of it, which is what reachesMethod follows.
	automationRefFamily = objectRefFamily{
		surface:  "autoref",
		resolver: "AutomationRef",
		claim:    "**Automation identifiers:**",
		param:    automationTargetParam,
		rule:     "an automation reference reaches resolve.Resolver.AutomationRef, so every command accepts every identifier form the family prints",
		noun:     "automation",
	}
	// scriptRefFamily: config key, script.<key>, entity_id (renamed or not),
	// object id, name (D-295).
	scriptRefFamily = objectRefFamily{
		surface:  "scriptref",
		resolver: "ScriptRef",
		claim:    "**Script identifiers:**",
		param:    func(name string) bool { return strings.Contains(strings.ToLower(name), "script") },
		rule:     "a script reference reaches resolve.Resolver.ScriptRef, so every command accepts every identifier form the family prints",
		noun:     "script",
	}
	// templateRefFamily: unique_id (file or registry form), entity_id (D-296).
	templateRefFamily = objectRefFamily{
		surface:  "tplref",
		resolver: "TemplateRef",
		claim:    "**Template identifiers:**",
		param:    func(name string) bool { return strings.Contains(strings.ToLower(name), "tpl") },
		rule:     "a template reference reaches resolve.Resolver.TemplateRef, so every command accepts every identifier form the family prints",
		noun:     "template",
	}
)

// automationTargetParam reports whether a run-entrypoint's target parameter is
// an automation reference, by the package's own naming convention: the
// caller-supplied identifier is named autoID or automationID.
//
// It is ONE of the two derivations, and on its own it was wrong. `trace show`'s
// parameter is `traceID`, so the command the manual's D-1 paragraph names in the
// same breath as `auto show` was invisible to this surface — and refused all
// four identifier forms while H-17 asserted it accepted them (#66). A membership
// rule read off a local naming convention can only ever cover the sites that
// followed the convention.
func automationTargetParam(name string) bool {
	return strings.Contains(strings.ToLower(name), "auto")
}

// commandsPromisedTheIdentifierContract reads the manual's own statement of a
// family's identifier contract and returns the `run…` entrypoints it names.
//
// The manual is the SPEC — "every command that takes an automation — `auto
// show|cat|diff|apply|delete|rollback`, `trace show` — accepts any of its
// interchangeable names" — and the second derivation is simply to hold the code
// to the sentence the product ships. A command added to that list is on this
// surface the moment the sentence is written, which is the order the project's
// own "spec before code" ritual asks for.
//
// A span is split on any whitespace, not on a space: the manual wraps its
// lines, and "`auto\nshow|cat|…`" split on " " yielded nothing, so for a
// release every `auto` verb rode on the naming convention alone.
func commandsPromisedTheIdentifierContract(root, claimLead string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(root, "docs", "manual.md")) //nolint:gosec // a fixed path under the repository root
	if err != nil {
		return nil, fmt.Errorf("reading the manual: %w", err)
	}
	idx := strings.Index(string(raw), claimLead)
	if idx < 0 {
		return nil, fmt.Errorf("docs/manual.md no longer contains %q — the claim this surface enforces has moved or gone",
			claimLead)
	}
	claim := string(raw)[idx:]
	if end := strings.Index(claim, "accepts any of its"); end > 0 {
		claim = claim[:end]
	}
	var out []string
	for _, span := range backtickedSpans(claim) {
		// "auto show|cat|diff|apply|delete|rollback" and "trace show".
		fields := strings.Fields(span)
		if len(fields) != 2 {
			continue
		}
		for verb := range strings.SplitSeq(fields[1], "|") {
			out = append(out, "run"+title(fields[0])+title(verb))
		}
	}
	sort.Strings(out)
	return out, nil
}

// backtickedSpans returns the `…` spans of a fragment of markdown.
func backtickedSpans(s string) []string {
	var out []string
	for {
		start := strings.Index(s, "`")
		if start < 0 {
			return out
		}
		s = s[start+1:]
		end := strings.Index(s, "`")
		if end < 0 {
			return out
		}
		out = append(out, s[:end])
		s = s[end+1:]
	}
}

// title upper-cases the first rune, which is all the manual's command words need
// to become the Go identifiers internal/cmd uses.
func title(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// AutomationRefSurface is every command entrypoint that takes an automation
// reference from the caller but never hands it to the one shared resolver.
//
// Rule (docs/decisions.md D-1, INVARIANTS.md H-17): every command that takes an
// automation identifier accepts every form the family prints — config `id:`,
// alias, entity_id, object id — which in this codebase means exactly one thing:
// the reference passes through resolve.Resolver.AutomationRef. A parallel, narrower lookup
// is how the past half-fixes happened twice — `auto diff`/`auto apply` still
// refused the id `auto ls` prints after the resolver existed and its own doc
// comment named them as callers, and `auto rollback` matched the raw reference
// against backup filenames that are keyed by config id.
//
// This is a VIOLATION surface: empty is the goal. A new `auto` command whose
// entrypoint follows the run(ctx, w, autoID) convention is swept in
// automatically, and doing its own resolution fails the gate until it is
// dispositioned.
func AutomationRefSurface(root string) (Surface, error) {
	return objectRefSurface(root, automationRefFamily)
}

// ScriptRefSurface is AutomationRefSurface for the `script` family: every
// entrypoint taking a script reference reaches resolve.Resolver.ScriptRef (D-295).
// `script cat` and `script delete` handed the reference to the companion as
// typed, and `script show`/`run` prefixed "script." — so `script.<key>` failed
// in one half and a renamed entity_id in the other (#227).
func ScriptRefSurface(root string) (Surface, error) {
	return objectRefSurface(root, scriptRefFamily)
}

// TemplateRefSurface is the same for `tpl`: every entrypoint taking a template
// reference reaches resolve.Resolver.TemplateRef (D-296). `tpl delete <entity_id>` sent
// the entity_id to the companion as a unique_id and reported its 404 (#220).
func TemplateRefSurface(root string) (Surface, error) {
	return objectRefSurface(root, templateRefFamily)
}

func objectRefSurface(root string, fam objectRefFamily) (Surface, error) {
	files, err := scanSources(root)
	if err != nil {
		return Surface{}, err
	}
	s := Surface{
		Name:       fam.surface,
		Rule:       fam.rule,
		AllowEmpty: true,
	}
	promised, err := commandsPromisedTheIdentifierContract(root, fam.claim)
	if err != nil {
		return Surface{}, err
	}
	cmdFuncs := packageFuncs(files, "internal/cmd/")
	for _, f := range files {
		if !strings.HasPrefix(f.rel, "internal/cmd/") {
			continue
		}
		for _, decl := range f.ast.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			target, _ := runFuncTarget(fn)
			if target == "" {
				continue
			}
			// Two derivations, unioned: the package's naming convention, and
			// the manual's own list of the commands that make the promise. The
			// first alone missed `trace show` for a release (#66).
			byName := fam.param(target)
			byClaim := slices.Contains(promised, fn.Name.Name)
			if !byName && !byClaim {
				continue
			}
			if reachesMethod(fn, fam.resolver, cmdFuncs) {
				continue
			}
			why := "takes " + target + " and never passes it through resolve.Resolver." + fam.resolver
			if byClaim {
				why = "docs/manual.md promises this command accepts every " + fam.noun + " identifier, and it never reaches resolve.Resolver." + fam.resolver
			}
			s.Sites = append(s.Sites, Site{
				Key:  f.rel + ":" + fn.Name.Name,
				File: f.rel,
				Line: f.fset.Position(fn.Pos()).Line,
				Note: why,
			})
		}
	}
	sort.Slice(s.Sites, func(i, j int) bool { return s.Sites[i].Key < s.Sites[j].Key })
	return s, nil
}
