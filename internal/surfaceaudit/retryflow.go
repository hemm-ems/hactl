package surfaceaudit

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// The two halves of H-1's derivation the review of D-367 found missing
// (review 2026-12-06, P2-a and P2-b; D-372):
//
//   - a send handed to a retry helper as a function value. The helper's loop
//     calls a parameter, which has no static callee, so the loop reached
//     nothing. funcFlow resolves such a call to the functions its call sites
//     pass for the parameter, through forwarding wrappers and captured
//     variables.
//   - a range read for something other than the send. A backoff ranged over
//     its delays reads the element in time.Sleep and was taken for a fan-out.
//     elementFeedsSend asks whether the element, or a value computed from it,
//     reaches a call that can send.

// funcFlow is where function values travel in one build: for each parameter
// and captured variable of function type, the values its callers bind to it.
type funcFlow struct {
	params map[*ssa.Parameter][]ssa.Value
	frees  map[*ssa.FreeVar][]ssa.Value
	memo   map[ssa.Value][]*ssa.Function
}

func newFuncFlow(fns []*ssa.Function) *funcFlow {
	f := &funcFlow{
		params: map[*ssa.Parameter][]ssa.Value{},
		frees:  map[*ssa.FreeVar][]ssa.Value{},
		memo:   map[ssa.Value][]*ssa.Function{},
	}
	for _, fn := range fns {
		for _, b := range fn.Blocks {
			for _, instr := range b.Instrs {
				switch x := instr.(type) {
				case ssa.CallInstruction:
					f.bindArgs(x.Common())
				case *ssa.MakeClosure:
					f.bindCaptures(x)
				}
			}
		}
	}
	return f
}

// bindArgs records the function values a static call passes for its callee's
// parameters.
func (f *funcFlow) bindArgs(common *ssa.CallCommon) {
	callee := common.StaticCallee()
	if callee == nil {
		return
	}
	for i, arg := range common.Args {
		if i < len(callee.Params) && isFuncValued(arg) {
			f.params[callee.Params[i]] = append(f.params[callee.Params[i]], arg)
		}
	}
}

// bindCaptures records the function values a closure captures.
func (f *funcFlow) bindCaptures(mc *ssa.MakeClosure) {
	inner, ok := mc.Fn.(*ssa.Function)
	if !ok {
		return
	}
	for i, bound := range mc.Bindings {
		if i < len(inner.FreeVars) && isFuncValued(bound) {
			f.frees[inner.FreeVars[i]] = append(f.frees[inner.FreeVars[i]], bound)
		}
	}
}

func isFuncValued(v ssa.Value) bool {
	_, ok := v.Type().Underlying().(*types.Signature)
	return ok
}

// targets is every function a function-typed value can be at run time, as far
// as the module's own call sites say: a declared function, a closure, a method
// value (through its bound wrapper), or a parameter or captured variable bound
// to any of those.
func (f *funcFlow) targets(v ssa.Value) []*ssa.Function {
	if out, done := f.memo[v]; done {
		return out
	}
	f.memo[v] = nil // a cycle (a recursive forwarder) adds nothing new
	var out []*ssa.Function
	switch x := v.(type) {
	case *ssa.Function:
		out = append(out, x)
		if x.Synthetic != "" { // a bound-method or interface thunk: what it calls
			for _, b := range x.Blocks {
				for _, instr := range b.Instrs {
					if c, ok := instr.(ssa.CallInstruction); ok {
						if callee := c.Common().StaticCallee(); callee != nil {
							out = append(out, callee)
						}
					}
				}
			}
		}
	case *ssa.MakeClosure:
		out = f.targets(x.Fn)
	case *ssa.Parameter:
		for _, arg := range f.params[x] {
			out = append(out, f.targets(arg)...)
		}
	case *ssa.FreeVar:
		for _, bound := range f.frees[x] {
			out = append(out, f.targets(bound)...)
		}
	case *ssa.Phi:
		for _, e := range x.Edges {
			out = append(out, f.targets(e)...)
		}
	case *ssa.ChangeType:
		out = f.targets(x.X)
	}
	f.memo[v] = out
	return out
}

// dynamicTargets is what a call through a function value can reach; nil for a
// static call or an interface invoke, which callTargets already resolves.
func (f *funcFlow) dynamicTargets(common *ssa.CallCommon) []*ssa.Function {
	if common.IsInvoke() || common.StaticCallee() != nil {
		return nil
	}
	return f.targets(common.Value)
}

// elementFeedsSend reports whether a range's element — or anything the body
// computes from it — reaches the arguments or the receiver of a call that can
// send, or that puts anything on the wire. That is what makes a range a fan-out: one different request per
// element. A range whose element only paces or counts the passes sends the
// same request again.
func (a *retryAnalysis) elementFeedsSend(fn *ssa.Function, r *ast.RangeStmt, info *types.Info) bool {
	tainted := rangeObjects(r, info)
	if len(tainted) == 0 {
		return false
	}
	taintAssignments(r.Body, tainted, info)

	calls := map[token.Pos][]*ssa.CallCommon{}
	collectCalls(fn, calls)

	feeds := false
	ast.Inspect(r.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || feeds {
			return !feeds
		}
		uses := mentionsAny(tainted, info, call.Args...)
		if sel, isSel := call.Fun.(*ast.SelectorExpr); isSel && mentionsAny(tainted, info, sel.X) {
			uses = true
		}
		if !uses {
			return true
		}
		for _, c := range calls[call.Lparen] {
			targets, wire := a.callTargets(c, nil)
			// reachesWire as well as reachesSink: below a sink, a loop
			// repeats whatever request reached it, and its element feeding a
			// call that goes on the wire is what makes each pass different.
			if wire || anyOf(targets, a.reachesSink) || anyOf(targets, a.reachesWire) {
				feeds = true
				break
			}
		}
		return !feeds
	})
	return feeds
}

// rangeObjects is the key and value a range binds.
func rangeObjects(r *ast.RangeStmt, info *types.Info) map[types.Object]bool {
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
	return objs
}

// taintAssignments marks every variable the body assigns from a marked one,
// until nothing changes.
func taintAssignments(body *ast.BlockStmt, tainted map[types.Object]bool, info *types.Info) {
	for changed := true; changed; {
		changed = false
		ast.Inspect(body, func(n ast.Node) bool {
			for _, lhs := range assignedFromTainted(n, tainted, info) {
				changed = markRoot(lhs, tainted, info) || changed
			}
			return true
		})
	}
}

// assignedFromTainted is what a statement assigns when its right-hand side
// reads a marked variable: the targets of an assignment or declaration, the key
// and value of a range over a marked collection.
func assignedFromTainted(n ast.Node, tainted map[types.Object]bool, info *types.Info) []ast.Expr {
	switch s := n.(type) {
	case *ast.AssignStmt:
		if mentionsAny(tainted, info, s.Rhs...) {
			return s.Lhs
		}
	case *ast.ValueSpec:
		if mentionsAny(tainted, info, s.Values...) {
			out := make([]ast.Expr, 0, len(s.Names))
			for _, name := range s.Names {
				out = append(out, name)
			}
			return out
		}
	case *ast.RangeStmt:
		if mentionsAny(tainted, info, s.X) {
			var out []ast.Expr
			for _, e := range []ast.Expr{s.Key, s.Value} {
				if e != nil {
					out = append(out, e)
				}
			}
			return out
		}
	}
	return nil
}

// markRoot marks the variable an assignment target writes; it reports whether
// that is new.
func markRoot(lhs ast.Expr, tainted map[types.Object]bool, info *types.Info) bool {
	id := rootIdent(lhs)
	if id == nil {
		return false
	}
	o := info.Defs[id]
	if o == nil {
		o = info.Uses[id]
	}
	if o == nil || tainted[o] {
		return false
	}
	tainted[o] = true
	return true
}

// rootIdent is the variable an assignment target writes: x for x, x.f, x[i], *x.
func rootIdent(e ast.Expr) *ast.Ident {
	for {
		switch x := e.(type) {
		case *ast.Ident:
			if x.Name == "_" {
				return nil
			}
			return x
		case *ast.SelectorExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		default:
			return nil
		}
	}
}

// mentionsAny reports whether any expression reads a marked variable.
func mentionsAny(objs map[types.Object]bool, info *types.Info, exprs ...ast.Expr) bool {
	found := false
	for _, e := range exprs {
		if e == nil {
			continue
		}
		ast.Inspect(e, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && objs[info.Uses[id]] {
				found = true
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
}

// collectCalls indexes a function's calls, and its closures' calls, by the
// position of the call's opening parenthesis — the position go/ssa gives a
// call, which is how a call expression in the syntax finds its instruction.
func collectCalls(fn *ssa.Function, out map[token.Pos][]*ssa.CallCommon) {
	for _, b := range fn.Blocks {
		for _, instr := range b.Instrs {
			if c, ok := instr.(ssa.CallInstruction); ok {
				out[c.Common().Pos()] = append(out[c.Common().Pos()], c.Common())
			}
		}
	}
	for _, anon := range fn.AnonFuncs {
		collectCalls(anon, out)
	}
}
