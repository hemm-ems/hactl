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
// Transport surface
// ---------------------------------------------------------------------------
//
// H-23: every connection hactl opens is bounded by the caller's `--timeout`.
//
// hactl opens three kinds of connection — REST to Home Assistant, a WebSocket to
// Home Assistant, HTTP to the companion — and they were built independently, in
// three files, by three changes. Two of them read the flag. The third, the
// WebSocket, was a 5-second constant dial attempted twice behind a 10-second
// constant handshake, so `companion status --timeout 1s` against a host that
// never answers returned after 10.02s and `--timeout 3s` and `--timeout 20s`
// landed on the same 10.02s, while `health --timeout 1s` and `ent ls --timeout
// 1s` against the identical host aborted at 1.01s (#73).
//
// Nothing about that was findable from the outside. The flag was documented, two
// of three transports honoured it, and the third was in a different package from
// either. So the surface is the set of TRANSPORT CONSTRUCTIONS in the typed
// source — every place a connection's bounds are decided — and a fourth transport
// cannot be added without saying what bounds it.

// transportTypes are the types whose values ARE the bounds of a connection. A
// site is one construction of one of them: a composite literal, a `var x T`, a
// `new(T)`, or a struct field of the type (a zero value made wherever the
// struct is). Keys spell them `<package name>.<type>`.
//
// http.Transport is on the list although it carries no timeout of its own in
// this tree: it is where DialContext is installed, which is where a dial bound
// either comes from the flag or does not.
var transportTypes = map[string]string{
	"net/http.Client":                     "an HTTP client: Timeout bounds the whole request",
	"net/http.Transport":                  "an HTTP transport: DialContext bounds connection establishment",
	"net.Dialer":                          "a dialer: Timeout bounds connection establishment",
	"crypto/tls.Dialer":                   "a TLS dialer: its NetDialer's Timeout bounds connection establishment",
	"github.com/gorilla/websocket.Dialer": "a websocket dialer: NetDialContext and HandshakeTimeout bound the upgrade",
}

// transportDefaults are the package-level transports a caller uses without
// constructing anything. Each already has its bound decided — none for
// http.DefaultClient, 45s of handshake for websocket.DefaultDialer — so a use is
// a site exactly as a construction is.
var transportDefaults = map[string]string{
	"net/http.DefaultClient":                     "http.DefaultClient has no timeout at all",
	"net/http.DefaultTransport":                  "http.DefaultTransport dials with a 30s constant, never the flag",
	"github.com/gorilla/websocket.DefaultDialer": "websocket.DefaultDialer handshakes for a 45s constant, never the flag",
}

// transportCalls are the package functions that open a connection or send a
// request through a default transport.
var transportCalls = map[string]string{
	"net/http.Get":              "issues a request through http.DefaultClient, which has no timeout",
	"net/http.Post":             "issues a request through http.DefaultClient, which has no timeout",
	"net/http.PostForm":         "issues a request through http.DefaultClient, which has no timeout",
	"net/http.Head":             "issues a request through http.DefaultClient, which has no timeout",
	"net.Dial":                  "dials with no bound at all",
	"net.DialTimeout":           "dials with the bound its caller passes",
	"net.DialTCP":               "dials with no bound at all",
	"net.DialUDP":               "dials with no bound at all",
	"net.DialIP":                "dials with no bound at all",
	"net.DialUnix":              "dials with no bound at all",
	"crypto/tls.Dial":           "dials with no bound at all",
	"crypto/tls.DialWithDialer": "dials with the bound of the dialer it is handed",
}

// TransportSurface is every place in the product where a connection's bounds are
// set.
//
// Rule: the bound comes from the caller's --timeout (haapi.DefaultTimeout, which
// the root command writes from the flag), directly or through the shared
// haapi.HTTPClient. A constant is a bound the caller cannot ask to be smaller.
//
// The set is derived from the typed source of the packages the release builds
// (the hactl binary's import closure, per distinct release build — D-369): a
// construction of a transport type however it is spelled, a use of a default
// transport, a dial or default-client call. It used to be composite literals
// alone, so `var d net.Dialer`, `net.Dial` and `websocket.DefaultDialer` — with
// its 45s constant handshake — were invisible (lane A, probes A, B, B2, E).
// Test rigs are not in the binary and so not on the surface; a product file no
// release build compiles is read by spelling, since no type can be resolved in
// it.
func TransportSurface(root string) (Surface, error) {
	files, builds, err := productFiles(root)
	if err != nil {
		return Surface{}, err
	}
	s := Surface{
		Name: "transport",
		Rule: "every connection hactl opens takes its bound from the caller's --timeout, never from a constant alone",
	}
	seen := map[string]bool{}
	add := func(site Site) {
		if !seen[site.Key] {
			seen[site.Key] = true
			s.Sites = append(s.Sites, site)
		}
	}
	typed := map[string]bool{}
	for _, b := range builds {
		t := b.targets[0]
		cfg := &packages.Config{Mode: packages.LoadSyntax, Dir: root, Env: t.env()}
		pkgs, lerr := packages.Load(cfg, b.pkgPaths...)
		if lerr != nil {
			return Surface{}, fmt.Errorf("loading the hactl binary's packages for %s/%s: %w", t.goos, t.goarch, lerr)
		}
		for _, p := range pkgs {
			if len(p.Errors) > 0 {
				return Surface{}, fmt.Errorf("package %s does not type-check (target %s/%s): %w", p.PkgPath, t.goos, t.goarch, p.Errors[0])
			}
			for _, file := range p.Syntax {
				abs := p.Fset.Position(file.Pos()).Filename
				typed[abs] = true
				rel, rerr := filepath.Rel(root, abs)
				if rerr != nil {
					rel = abs
				}
				for _, site := range typedTransportSites(p, filepath.ToSlash(rel), file) {
					add(site)
				}
			}
		}
	}
	for _, f := range files {
		if typed[filepath.Join(root, filepath.FromSlash(f.rel))] {
			continue
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			if key, note, ok := transportEvidence(f, n); ok {
				add(Site{Key: key, File: f.rel, Line: f.fset.Position(n.Pos()).Line, Note: note + " (in a file no release build compiles)"})
			}
			return true
		})
	}
	sort.Slice(s.Sites, func(i, j int) bool { return s.Sites[i].Key < s.Sites[j].Key })
	return s, nil
}

// typedTransportSites is every transport decision in one type-checked file.
func typedTransportSites(p *packages.Package, rel string, file *ast.File) []Site {
	var out []Site
	for _, decl := range file.Decls {
		where := "(package level)"
		switch d := decl.(type) {
		case *ast.FuncDecl:
			where = funcName(d)
		case *ast.GenDecl:
			if d.Tok == token.TYPE && len(d.Specs) == 1 {
				if ts, ok := d.Specs[0].(*ast.TypeSpec); ok {
					where = "(type " + ts.Name.Name + ")"
				}
			}
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			what, note := typedTransportUse(p.TypesInfo, n)
			if what != "" {
				out = append(out, Site{
					Key:  rel + ":" + where + ":" + what,
					File: rel,
					Line: p.Fset.Position(n.Pos()).Line,
					Note: note,
				})
			}
			return true
		})
	}
	return out
}

// typedTransportUse reports whether a node decides the bounds of a connection,
// as the key's last segment and a note.
func typedTransportUse(info *types.Info, n ast.Node) (what, note string) {
	switch x := n.(type) {
	case *ast.CompositeLit:
		return transportType(info.TypeOf(x))
	case *ast.ValueSpec:
		// `var d net.Dialer` — the zero value is a construction; a value
		// assigned in the spec is reported where it is built.
		if len(x.Values) == 0 && x.Type != nil {
			return transportType(info.TypeOf(x.Type))
		}
	case *ast.Field:
		// A struct field of the type is a zero value wherever the struct is.
		if x.Type != nil {
			if _, isFunc := info.TypeOf(x.Type).(*types.Signature); !isFunc {
				return transportType(info.TypeOf(x.Type))
			}
		}
	case *ast.CallExpr:
		if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "new" && len(x.Args) == 1 {
			if _, isBuiltin := info.Uses[id].(*types.Builtin); isBuiltin {
				return transportType(info.TypeOf(x.Args[0]))
			}
		}
	case *ast.Ident:
		return transportIdent(info.Uses[x])
	}
	return "", ""
}

// transportIdent reports a use of a package-level default (DefaultClient,
// DefaultTransport, DefaultDialer) or a package-level dial or request function.
func transportIdent(o types.Object) (what, note string) {
	if o == nil || o.Pkg() == nil {
		return "", ""
	}
	full := o.Pkg().Path() + "." + o.Name()
	switch obj := o.(type) {
	case *types.Var:
		if why, ok := transportDefaults[full]; ok && obj.Parent() == obj.Pkg().Scope() {
			return obj.Pkg().Name() + "." + obj.Name(), why
		}
	case *types.Func:
		if why, ok := transportCalls[full]; ok && !isMethod(obj) {
			return obj.Pkg().Name() + "." + obj.Name(), why
		}
	}
	return "", ""
}

// transportType spells t as a transport type's key segment, or "".
func transportType(t types.Type) (what, note string) {
	if t == nil {
		return "", ""
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return "", ""
	}
	full := named.Obj().Pkg().Path() + "." + named.Obj().Name()
	why, ok := transportTypes[full]
	if !ok {
		return "", ""
	}
	return named.Obj().Pkg().Name() + "." + named.Obj().Name(), why
}

// spelledTransportTypes are transportTypes as a file without types spells
// them, for transportEvidence.
var spelledTransportTypes = map[string]string{
	"http.Client":      transportTypes["net/http.Client"],
	"http.Transport":   transportTypes["net/http.Transport"],
	"net.Dialer":       transportTypes["net.Dialer"],
	"tls.Dialer":       transportTypes["crypto/tls.Dialer"],
	"websocket.Dialer": transportTypes["github.com/gorilla/websocket.Dialer"],
}

// spelledTransportUses are transportDefaults and transportCalls as a file
// without types spells them.
var spelledTransportUses = map[string]string{
	"http.DefaultClient":      transportDefaults["net/http.DefaultClient"],
	"http.DefaultTransport":   transportDefaults["net/http.DefaultTransport"],
	"websocket.DefaultDialer": transportDefaults["github.com/gorilla/websocket.DefaultDialer"],
	"http.Get":                transportCalls["net/http.Get"],
	"http.Post":               transportCalls["net/http.Post"],
	"http.PostForm":           transportCalls["net/http.PostForm"],
	"http.Head":               transportCalls["net/http.Head"],
	"net.Dial":                transportCalls["net.Dial"],
	"net.DialTimeout":         transportCalls["net.DialTimeout"],
	"net.DialTCP":             transportCalls["net.DialTCP"],
	"net.DialUDP":             transportCalls["net.DialUDP"],
	"net.DialIP":              transportCalls["net.DialIP"],
	"net.DialUnix":            transportCalls["net.DialUnix"],
	"tls.Dial":                transportCalls["crypto/tls.Dial"],
	"tls.DialWithDialer":      transportCalls["crypto/tls.DialWithDialer"],
}

// transportEvidence reports whether a node decides the bounds of a connection,
// by spelling — for a product file no release build type-checks.
//
// The key carries the enclosing function AND the type, because one function
// legitimately builds several: haapi.HTTPClient constructs the client, the
// transport and the dialer, and each of those is a separate decision about a
// separate bound.
func transportEvidence(f srcFile, n ast.Node) (key, note string, ok bool) {
	fn := enclosingFunc(f.ast, n.Pos())
	if fn == "" {
		fn = "(package level)"
	}
	var name, what string
	switch node := n.(type) {
	case *ast.CompositeLit:
		name = typeName(node.Type)
		what = spelledTransportTypes[name]
	case *ast.ValueSpec:
		if len(node.Values) == 0 && node.Type != nil {
			name = typeName(node.Type)
			what = spelledTransportTypes[name]
		}
	case *ast.SelectorExpr:
		pkg, isID := node.X.(*ast.Ident)
		if !isID {
			return "", "", false
		}
		name = pkg.Name + "." + node.Sel.Name
		what = spelledTransportUses[name]
	}
	if what == "" {
		return "", "", false
	}
	return f.rel + ":" + fn + ":" + name, what, true
}

// TransportBoundedByFlag reports whether an expression reads the per-request
// timeout the --timeout flag writes.
//
// It is exported for the gate's own use: the manifest records what each site
// does, and this answers the one question a manifest entry cannot check for
// itself — whether the value in the literal traces back to the flag at all.
func TransportBoundedByFlag(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		switch id := n.(type) {
		case *ast.Ident:
			if id.Name == "DefaultTimeout" || strings.HasSuffix(id.Name, "Bound") {
				found = true
			}
		case *ast.SelectorExpr:
			if id.Sel.Name == "DefaultTimeout" {
				found = true
			}
		}
		return !found
	})
	return found
}
