package surfaceaudit

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"

	"github.com/hemm-ems/hactl/internal/httpretry"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
)

// ---------------------------------------------------------------------------
// Retry surface (H-1)
// ---------------------------------------------------------------------------
//
// H-1: a non-idempotent request is never re-sent to a server that may already
// have acted on it. The surface used to be a hand map of the two POST helpers
// in internal/haapi, both marked safe, with every helper not on the map
// skipped — so it was empty by construction and stayed green under the exact
// defect H-1 was written for: a three-attempt loop around CallService, used by
// `svc call` (mutation M18c, review 2026-12-06). It is now derived (D-367).
//
// The derivation has three parts, all over the typed source of the packages
// the release builds (the binary's import closure, per distinct build):
//
//  1. The non-idempotent sends: every request the policy surface derives
//     (productRequests) whose HTTP method httpretry.IsIdempotent refuses — POST
//     and PATCH, REST, companion and the Supervisor proxy alike — and every
//     websocket command the classifier maps as a write or does not map at all.
//     A sink is the function that sends one.
//  2. The repeaters: every loop in a product function that can execute such a
//     send again — its body reaches a sink over the SSA call graph (a loop
//     around a caller of the send), or the function is itself reachable from a
//     sink and its loop body reaches the wire (the retry helper a builder
//     routes through). No helper is named anywhere: a helper nobody has heard
//     of is found the way a known one is.
//  3. The gate: a repeater is safe only if its loop consults the shared
//     predicate (httpretry.IsIdempotent, ShouldRetry or NeverSent) through
//     code that sends nothing itself. A repeater that does not is a site
//     keyed `[repeats without httpretry]`: never proven (the gate reports a
//     proven row on it as misbound, D-370), and exempt only where the reason
//     shows each pass sends a different request.
//
// A loop that iterates the elements of a collection and reads the element in
// its body is a fan-out — one request per target — not a retry, and is not a
// repeater. Every other loop shape is: a three-clause `for`, a conditional or
// bare `for`, a range over an integer, and a range whose element the body
// never reads. Over-approximating there is the direction a closure gate errs
// in: a worklist loop is listed and dispositioned, never silently passed.

// retryPredicates are the httpretry functions whose answer is the only
// accepted reason to send a request again.
var retryPredicates = map[string]bool{"IsIdempotent": true, "ShouldRetry": true, "NeverSent": true}

// retryPredicatePkg is the module-relative path of the one shared predicate.
const retryPredicatePkg = "/internal/httpretry"

// RetrySurface is every loop in the product that can send a non-idempotent
// request more than once, each consulting the shared retry predicate.
func RetrySurface(root string) (Surface, error) {
	reqs, builds, err := productRequestsAndBuilds(root)
	if err != nil {
		return Surface{}, err
	}
	sinks := nonIdempotentSinks(reqs)
	if len(sinks) == 0 {
		return Surface{}, errors.New("the product sends no non-idempotent request — the request extractor has stopped matching the clients")
	}
	s := Surface{
		Name: "retry",
		Rule: "a non-idempotent request is never retried against a server that may already have acted on it (H-1)",
	}
	sites := map[string]*Site{}
	notes := map[string]map[string]bool{}
	loops := map[string]map[int]bool{} // each loop once across builds (D-371)
	found := map[string]bool{}
	for _, b := range builds {
		g, pkgs, lerr := loadProductGraph(root, b)
		if lerr != nil {
			return Surface{}, lerr
		}
		a := newRetryAnalysis(g, pkgs, sinks)
		for k := range a.sinkKeys {
			found[k] = true
		}
		for _, r := range a.repeaters() {
			key := r.file + ":" + r.fn + " " + gateVerdict(r.gated)
			if sites[key] == nil {
				sites[key] = &Site{Key: key, File: r.file, Line: r.line}
				notes[key] = map[string]bool{}
				loops[key] = map[int]bool{}
				if !r.gated {
					sites[key].RefuseProven = "the loop repeats a non-idempotent send without asking httpretry; " +
						"exempt it only where each pass provably sends a different request"
				}
			}
			notes[key][r.shape+" repeating "+r.reaches] = true
			loops[key][r.line] = true
		}
	}
	var missing []string
	for k := range sinks {
		if !found[k] {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return Surface{}, fmt.Errorf("non-idempotent senders the call graph has no function for: %s", strings.Join(missing, ", "))
	}
	for k, site := range sites {
		ns := make([]string, 0, len(notes[k]))
		for n := range notes[k] {
			ns = append(ns, n)
		}
		sort.Strings(ns)
		site.Note = strings.Join(ns, "; ")
		// A second loop in a function that already has a row is a new key:
		// the `statsClearChunks` exemption is a statement about its one chunk
		// loop, never about a retry somebody adds beside it (D-371). The site
		// names every loop's line, so whoever re-justifies the row reads each
		// loop it now covers, not only the first one found.
		lines := slices.Sorted(maps.Keys(loops[k]))
		site.Line = lines[0]
		if len(lines) > 1 {
			at := make([]string, len(lines))
			for i, l := range lines {
				at[i] = strconv.Itoa(l)
			}
			site.Note += "; loops at lines " + strings.Join(at, ", ")
		}
		site.Key = CountedKey(k, len(lines))
		s.Sites = append(s.Sites, *site)
	}
	sort.Slice(s.Sites, func(i, j int) bool { return s.Sites[i].Key < s.Sites[j].Key })
	return s, nil
}

// gateVerdict is the part of a site's key that says whether its loop consults
// the shared predicate. It is in the key, not the note, so a repeater that
// stops consulting it is a different site: its proven row goes stale and the
// new key is unclassified, both red.
func gateVerdict(gated bool) string {
	if gated {
		return "[gated by httpretry]"
	}
	return "[repeats without httpretry]"
}

// nonIdempotentSinks maps `<file>|<function>` to the non-idempotent requests
// the function sends.
func nonIdempotentSinks(reqs []requestSite) map[string][]string {
	rows := map[string]reqmap.Disposition{}
	for _, r := range reqmap.Rows() {
		rows[r.Key] = r.Disposition
	}
	out := map[string][]string{}
	for _, r := range reqs {
		if !nonIdempotentRequest(r.key, rows) {
			continue
		}
		k := r.file + "|" + r.fn
		out[k] = append(out[k], r.key)
	}
	for k, v := range out {
		out[k] = uniqueSorted(v)
	}
	return out
}

// nonIdempotentRequest reports whether a request key names a request a server
// may act on twice: an HTTP method httpretry refuses to repeat, or a websocket
// command the classifier maps as a write or does not map at all (an unmapped
// request is mutating until it is mapped, as for the policy).
func nonIdempotentRequest(key string, rows map[string]reqmap.Disposition) bool {
	f := strings.Fields(key)
	switch {
	case len(f) >= 3 && (f[0] == "rest" || f[0] == "companion"):
		return !httpretry.IsIdempotent(f[1])
	case len(f) >= 4 && f[0] == "ws" && f[1] == "supervisor/api":
		return !httpretry.IsIdempotent(f[2])
	case len(f) >= 2 && f[0] == "ws":
		d, ok := rows[key]
		return !ok || d == reqmap.Write
	}
	return true // a key no transport spells: assume the worst
}

// loadProductGraph type-checks one distinct release build's module packages
// and builds their SSA call graph.
func loadProductGraph(root string, b productBuild) (*callGraph, []*packages.Package, error) {
	t := b.targets[0]
	cfg := &packages.Config{Mode: packages.LoadSyntax, Dir: root, Env: t.env()}
	pkgs, err := packages.Load(cfg, b.pkgPaths...)
	if err != nil {
		return nil, nil, fmt.Errorf("loading the hactl binary's packages for %s/%s: %w", t.goos, t.goarch, err)
	}
	g, err := newCallGraph(root, pkgs)
	if err != nil {
		return nil, nil, err
	}
	return g, pkgs, nil
}

// retryAnalysis answers, for one build, which loops repeat a non-idempotent
// send and whether they consult the predicate.
type retryAnalysis struct {
	g        *callGraph
	info     map[*types.Package]*types.Info
	sinks    map[*ssa.Function][]string
	sinkKeys map[string]bool
	// reachesSink: the function is a sink or can call one.
	reachesSink map[*ssa.Function]bool
	// reachesWire: the function puts a request on the wire or can call one that does.
	reachesWire map[*ssa.Function]bool
	// below: the function is reachable from a sink (a builder, a retry helper).
	below map[*ssa.Function]bool
	// predicate: the function consults the shared predicate without sending.
	predicate map[*ssa.Function]bool
	callees   map[*ssa.Function][]*ssa.Function
	// flow resolves a call through a function value (D-372).
	flow *funcFlow
}

func newRetryAnalysis(g *callGraph, pkgs []*packages.Package, sinks map[string][]string) *retryAnalysis {
	a := &retryAnalysis{
		g: g, info: map[*types.Package]*types.Info{},
		sinks: map[*ssa.Function][]string{}, sinkKeys: map[string]bool{},
		reachesSink: map[*ssa.Function]bool{}, reachesWire: map[*ssa.Function]bool{},
		below: map[*ssa.Function]bool{}, predicate: map[*ssa.Function]bool{},
		callees: map[*ssa.Function][]*ssa.Function{},
	}
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		if p.Types != nil && p.TypesInfo != nil {
			a.info[p.Types] = p.TypesInfo
		}
	})
	for k, reqs := range sinks {
		if fn, ok := g.byKey[k]; ok {
			a.sinks[fn] = reqs
			a.sinkKeys[k] = true
		}
	}
	fns := g.moduleFuncs()
	a.flow = newFuncFlow(fns)
	callers := map[*ssa.Function][]*ssa.Function{}
	for _, fn := range fns {
		cs := append(g.callees(fn), a.dynamicCallees(fn)...)
		a.callees[fn] = cs
		for _, c := range cs {
			callers[c] = append(callers[c], fn)
		}
		if a.sinks[fn] != nil {
			a.reachesSink[fn] = true
		}
		if wireCalls(fn) {
			a.reachesWire[fn] = true
		}
	}
	propagateUp(a.reachesSink, callers)
	propagateUp(a.reachesWire, callers)
	a.markBelow()
	a.markPredicate(fns)
	return a
}

// markBelow marks every function a sink can call, transitively.
func (a *retryAnalysis) markBelow() {
	var queue []*ssa.Function
	for fn := range a.sinks {
		a.below[fn] = true
		queue = append(queue, fn)
	}
	for len(queue) > 0 {
		fn := queue[0]
		queue = queue[1:]
		for _, c := range a.callees[fn] {
			if !a.below[c] {
				a.below[c] = true
				queue = append(queue, c)
			}
		}
	}
}

// markPredicate marks a non-sending function that calls the predicate, or
// calls a non-sending function that does.
func (a *retryAnalysis) markPredicate(fns []*ssa.Function) {
	for _, fn := range fns {
		if a.sends(fn) {
			continue
		}
		for _, c := range a.callees[fn] {
			if isRetryPredicate(c) {
				a.predicate[fn] = true
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, fn := range fns {
			if a.predicate[fn] || a.sends(fn) {
				continue
			}
			for _, c := range a.callees[fn] {
				if a.predicate[c] {
					a.predicate[fn], changed = true, true
					break
				}
			}
		}
	}
}

func (a *retryAnalysis) sends(fn *ssa.Function) bool { return a.reachesSink[fn] || a.reachesWire[fn] }

// propagateUp marks every caller of a marked function, transitively.
func propagateUp(marked map[*ssa.Function]bool, callers map[*ssa.Function][]*ssa.Function) {
	var queue []*ssa.Function
	for fn := range marked {
		queue = append(queue, fn)
	}
	for len(queue) > 0 {
		fn := queue[0]
		queue = queue[1:]
		for _, c := range callers[fn] {
			if !marked[c] {
				marked[c] = true
				queue = append(queue, c)
			}
		}
	}
}

// isRetryPredicate reports whether fn is one of the shared predicates.
func isRetryPredicate(fn *ssa.Function) bool {
	return fn.Pkg != nil && strings.HasSuffix(fn.Pkg.Pkg.Path(), retryPredicatePkg) &&
		fn.Signature.Recv() == nil && retryPredicates[fn.Name()]
}

// wireCalls reports whether fn puts a request on the wire itself: a
// net/http client or transport send, or a websocket write.
func wireCalls(fn *ssa.Function) bool {
	for _, b := range fn.Blocks {
		for _, instr := range b.Instrs {
			if c, ok := instr.(ssa.CallInstruction); ok && isWireCall(c.Common()) {
				return true
			}
		}
	}
	return false
}

// isWireCall reports whether a call sends bytes to a server: net/http's
// (*Client).Do/Get/Post/PostForm/Head and the package functions of the same
// names, any RoundTrip, and any WriteJSON/WriteMessage/NextWriter (the
// websocket writes, on the raw connection or the gated one).
func isWireCall(c *ssa.CallCommon) bool {
	var obj *types.Func
	if c.IsInvoke() {
		obj = c.Method
	} else if callee := c.StaticCallee(); callee != nil {
		obj, _ = callee.Object().(*types.Func)
	}
	if obj == nil {
		return false
	}
	switch obj.Name() {
	case "RoundTrip", "WriteJSON", "WriteMessage", "NextWriter", "WritePreparedMessage":
		return true
	}
	if obj.Pkg() != nil && obj.Pkg().Path() == "net/http" {
		switch obj.Name() {
		case "Do", "Get", "Post", "PostForm", "Head":
			return true
		}
	}
	return false
}

// repeater is one loop that can send a non-idempotent request again.
type repeater struct {
	file, fn string
	line     int
	shape    string
	reaches  string
	gated    bool
}

// repeaters is every loop of every module function of the build that can
// repeat a non-idempotent send.
func (a *retryAnalysis) repeaters() []repeater {
	var out []repeater
	for _, fn := range a.g.moduleFuncs() {
		body := funcBody(fn)
		if body == nil {
			continue
		}
		info := a.info[fn.Pkg.Pkg]
		if info == nil {
			continue
		}
		for _, l := range loopsIn(body, info) {
			if r, isRange := l.node.(*ast.RangeStmt); isRange && !l.repeats && !a.elementFeedsSend(fn, r, info) {
				// The body reads the element, but not into the send: it paces
				// or counts the passes, and every pass sends the same request.
				l.repeats, l.shape = true, "range whose element never reaches the send"
			}
			if !l.repeats {
				continue
			}
			callees, wire := a.loopCallees(fn, l)
			reaches := a.loopReaches(fn, callees, wire)
			if reaches == "" {
				continue
			}
			pos := a.g.prog.Fset.Position(l.node.Pos())
			out = append(out, repeater{
				file: a.g.rel(pos.Filename), fn: a.funcSpelling(fn), line: pos.Line,
				shape: l.shape, reaches: reaches, gated: a.loopGated(callees),
			})
		}
	}
	return out
}

// funcSpelling names a function the way enclosingFunc does, a closure by the
// function it is declared in plus its SSA suffix (`runSvcCall$1`).
func (a *retryAnalysis) funcSpelling(fn *ssa.Function) string {
	top := fn
	for top.Parent() != nil {
		top = top.Parent()
	}
	name := ssaName(top)
	if top != fn {
		name += strings.TrimPrefix(fn.Name(), top.Name())
	}
	return name
}

// loopCallees is everything a loop's repeated part can call, and whether it
// calls the wire directly.
func (a *retryAnalysis) loopCallees(fn *ssa.Function, l loop) ([]*ssa.Function, bool) {
	var out []*ssa.Function
	wire := false
	var ops []*ssa.Value
	for _, b := range fn.Blocks {
		for _, instr := range b.Instrs {
			if !l.contains(instr.Pos()) {
				continue
			}
			if call, ok := instr.(ssa.CallInstruction); ok {
				var w bool
				out, w = a.callTargets(call.Common(), out)
				wire = wire || w
			}
			ops = instr.Operands(ops[:0])
			out = a.operandFuncs(ops, out)
		}
	}
	return out, wire
}

// dynamicCallees is what fn's calls through function values can reach.
func (a *retryAnalysis) dynamicCallees(fn *ssa.Function) []*ssa.Function {
	var out []*ssa.Function
	for _, b := range fn.Blocks {
		for _, instr := range b.Instrs {
			if c, ok := instr.(ssa.CallInstruction); ok {
				out = append(out, a.flow.dynamicTargets(c.Common())...)
			}
		}
	}
	return out
}

// callTargets appends what one call can reach, and whether it is a wire call.
func (a *retryAnalysis) callTargets(common *ssa.CallCommon, out []*ssa.Function) ([]*ssa.Function, bool) {
	if callee := common.StaticCallee(); callee != nil {
		out = append(out, callee)
	}
	out = append(out, a.flow.dynamicTargets(common)...)
	if common.IsInvoke() {
		out = append(out, a.g.implementations(common.Value.Type(), common.Method)...)
	}
	return out, isWireCall(common)
}

// operandFuncs appends the functions an instruction's operands name: a
// function value, or whatever was stored in a global.
func (a *retryAnalysis) operandFuncs(ops []*ssa.Value, out []*ssa.Function) []*ssa.Function {
	for _, op := range ops {
		if op == nil || *op == nil {
			continue
		}
		switch v := (*op).(type) {
		case *ssa.Function:
			out = append(out, v)
		case *ssa.Global:
			out = append(out, a.g.stored[v]...)
		}
	}
	return out
}

// loopReaches describes the non-idempotent send a loop can repeat, or "".
func (a *retryAnalysis) loopReaches(fn *ssa.Function, callees []*ssa.Function, wire bool) string {
	var hits []string
	for _, c := range callees {
		if reqs := a.sinks[c]; reqs != nil {
			hits = append(hits, reqs...)
		} else if a.reachesSink[c] {
			hits = append(hits, a.sinksBelow(c)...)
		}
	}
	var parts []string
	if len(hits) > 0 {
		hits = uniqueSorted(hits)
		if len(hits) > 3 {
			hits = append(hits[:3], fmt.Sprintf("%d more", len(hits)-3))
		}
		parts = append(parts, strings.Join(hits, ", "))
	}
	if a.below[fn] && (wire || anyOf(callees, a.reachesWire)) {
		parts = append(parts, "whatever request reaches it from "+strings.Join(a.sinksAbove(fn), ", "))
	}
	return strings.Join(parts, "; and ")
}

// sinksBelow names the non-idempotent requests a function can reach.
func (a *retryAnalysis) sinksBelow(fn *ssa.Function) []string {
	seen := map[*ssa.Function]bool{fn: true}
	queue := []*ssa.Function{fn}
	var out []string
	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]
		out = append(out, a.sinks[f]...)
		for _, c := range a.callees[f] {
			if !seen[c] && a.reachesSink[c] {
				seen[c] = true
				queue = append(queue, c)
			}
		}
	}
	return out
}

// sinksAbove names the sink functions a function is reachable from.
func (a *retryAnalysis) sinksAbove(fn *ssa.Function) []string {
	var out []string
	for s := range a.sinks {
		seen := map[*ssa.Function]bool{s: true}
		queue := []*ssa.Function{s}
		for len(queue) > 0 && !seen[fn] {
			f := queue[0]
			queue = queue[1:]
			for _, c := range a.callees[f] {
				if !seen[c] {
					seen[c] = true
					queue = append(queue, c)
				}
			}
		}
		if seen[fn] {
			out = append(out, a.funcSpelling(s))
		}
	}
	out = uniqueSorted(out)
	if len(out) > 3 {
		return append(out[:3], fmt.Sprintf("%d more", len(out)-3))
	}
	return out
}

func anyOf(fns []*ssa.Function, set map[*ssa.Function]bool) bool {
	for _, f := range fns {
		if set[f] {
			return true
		}
	}
	return false
}

// loopGated reports whether a loop consults the shared predicate through code
// that sends nothing itself. A predicate reached only through the send — the
// retry helper below CallService consulting it for its own loop — gates that
// helper, never a loop around CallService.
func (a *retryAnalysis) loopGated(callees []*ssa.Function) bool {
	for _, c := range callees {
		if isRetryPredicate(c) || a.predicate[c] {
			return true
		}
	}
	return false
}

// funcBody is the syntax of fn's own body (a declaration's or a literal's).
func funcBody(fn *ssa.Function) *ast.BlockStmt {
	switch s := fn.Syntax().(type) {
	case *ast.FuncDecl:
		return s.Body
	case *ast.FuncLit:
		return s.Body
	}
	return nil
}

// loop is one for/range statement and the spans of it that run per iteration.
type loop struct {
	node    ast.Node
	spans   [][2]token.Pos
	repeats bool
	shape   string
}

func (l loop) contains(p token.Pos) bool {
	if !p.IsValid() {
		return false
	}
	for _, s := range l.spans {
		if p >= s[0] && p < s[1] {
			return true
		}
	}
	return false
}

// loopsIn lists the loops of one function body, closures excluded (each is a
// function of its own), classified: a range that reads the element it binds is
// a fan-out; every other loop can repeat its body unchanged.
func loopsIn(body *ast.BlockStmt, info *types.Info) []loop {
	var out []loop
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ForStmt:
			l := loop{node: x, repeats: true, shape: "for loop"}
			for _, part := range []ast.Node{x.Cond, x.Post, x.Body} {
				if part != nil && !isNilNode(part) {
					l.spans = append(l.spans, [2]token.Pos{part.Pos(), part.End()})
				}
			}
			out = append(out, l)
		case *ast.RangeStmt:
			l := loop{node: x, spans: [][2]token.Pos{{x.Body.Pos(), x.Body.End()}}}
			switch {
			case isIntegerRange(x, info):
				l.repeats, l.shape = true, "range over an integer"
			case !rangeElementRead(x, info):
				l.repeats, l.shape = true, "range whose element the body never reads"
			}
			out = append(out, l)
		}
		return true
	})
	return out
}

// isNilNode reports whether an interface-typed node holds a nil pointer.
func isNilNode(n ast.Node) bool {
	switch v := n.(type) {
	case ast.Expr:
		return v == nil
	case ast.Stmt:
		return v == nil
	}
	return false
}

func isIntegerRange(r *ast.RangeStmt, info *types.Info) bool {
	t := info.TypeOf(r.X)
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0
}

// rangeElementRead reports whether the body reads the key or value a range
// binds.
func rangeElementRead(r *ast.RangeStmt, info *types.Info) bool {
	objs := map[types.Object]bool{}
	for _, e := range []ast.Expr{r.Key, r.Value} {
		id, ok := e.(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		if o := info.Defs[id]; o != nil {
			objs[o] = true
		} else if o := info.Uses[id]; o != nil {
			objs[o] = true
		}
	}
	if len(objs) == 0 {
		return false
	}
	read := false
	ast.Inspect(r.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && objs[info.Uses[id]] {
			read = true
		}
		return !read
	})
	return read
}
