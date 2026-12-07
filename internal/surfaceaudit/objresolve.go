package surfaceaudit

import (
	"go/ast"
	"sort"
	"strings"
)

// ---------------------------------------------------------------------------
// Where object resolution lives (D-395)
// ---------------------------------------------------------------------------
//
// The autoref, scriptref and tplref surfaces hold that every command REACHES
// its family's resolver. They said nothing about how many resolvers there are:
// the rule "one implementation per HA rule" (review 2026-12-06, lane A, R15)
// was not enforced, and the three resolvers lived in internal/cmd with three
// signatures, beside a command layer free to grow a fourth. The resolvers live
// in internal/resolve now, behind one Resolver, with the matching core
// unexported; this holds them there.

// resolvePkg is the package the object resolvers live in.
const resolvePkg = "internal/resolve/"

// objectRefFamilies is every family the ref surfaces hold.
var objectRefFamilies = []objectRefFamily{automationRefFamily, scriptRefFamily, templateRefFamily}

// ObjectResolutionViolations returns what puts object resolution anywhere but
// internal/resolve:
//
//   - a family's resolver method that internal/resolve does not declare on
//     Resolver — the surfaces would then be matching a name nothing owns;
//   - a function or method of internal/cmd carrying a resolver's name, which
//     the surfaces would mistake for the resolver;
//   - a function of internal/cmd named resolve… for an object family that
//     never calls its family's resolver — a private resolver grown back.
//
// A wrapper that derives something from the resolver's answer
// (resolveAutomationConfigID) calls it, and is no violation.
func ObjectResolutionViolations(root string) ([]string, error) {
	files, err := scanSources(root)
	if err != nil {
		return nil, err
	}
	declared := map[string]bool{}
	var out []string
	for _, f := range files {
		switch {
		case strings.HasPrefix(f.rel, resolvePkg) && !strings.Contains(strings.TrimPrefix(f.rel, resolvePkg), "/"):
			for _, fn := range funcDecls(f) {
				if recvTypeName(fn) == "Resolver" {
					declared[fn.Name.Name] = true
				}
			}
		case strings.HasPrefix(f.rel, "internal/cmd/"):
			for _, fn := range funcDecls(f) {
				out = append(out, cmdResolverViolations(f.rel, fn)...)
			}
		}
	}
	for _, fam := range objectRefFamilies {
		if !declared[fam.resolver] {
			out = append(out, "internal/resolve declares no Resolver."+fam.resolver+", the method the "+fam.surface+
				" surface holds every command to")
		}
	}
	sort.Strings(out)
	return out, nil
}

// cmdResolverViolations is what one function of internal/cmd does to the rule:
// carry a resolver method's name, or resolve a family by name without it.
func cmdResolverViolations(rel string, fn *ast.FuncDecl) []string {
	var out []string
	name := fn.Name.Name
	for _, fam := range objectRefFamilies {
		if name == fam.resolver {
			out = append(out, rel+":"+name+" carries the name of resolve.Resolver."+fam.resolver+
				", which the "+fam.surface+" surface matches calls by — resolution lives in internal/resolve (D-395)")
		}
	}
	if fam, isResolver := resolverNamedFor(name); isResolver && !callsNamedMethod(fn, fam.resolver) {
		out = append(out, rel+":"+name+" resolves "+fam.noun+" references without resolve.Resolver."+fam.resolver+
			" — a private resolver; resolution lives in internal/resolve (D-395)")
	}
	return out
}

// funcDecls is every function and method a file declares.
func funcDecls(f srcFile) []*ast.FuncDecl {
	var out []*ast.FuncDecl
	for _, decl := range f.ast.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			out = append(out, fn)
		}
	}
	return out
}

// resolverNamedFor reports the family a function named resolve… resolves by
// its name: resolveAutomation…, resolveScript…, resolveTemplate…, resolveTpl….
func resolverNamedFor(name string) (objectRefFamily, bool) {
	rest, ok := strings.CutPrefix(name, "resolve")
	if !ok {
		return objectRefFamily{}, false
	}
	lower := strings.ToLower(rest)
	switch {
	case strings.HasPrefix(lower, "auto"):
		return automationRefFamily, true
	case strings.HasPrefix(lower, "script"):
		return scriptRefFamily, true
	case strings.HasPrefix(lower, "template"), strings.HasPrefix(lower, "tpl"):
		return templateRefFamily, true
	}
	return objectRefFamily{}, false
}

// recvTypeName is the name of a method's receiver type, "" for a function.
func recvTypeName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}
	t := fn.Recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}
