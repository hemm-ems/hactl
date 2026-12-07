package surfaceaudit

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/tools/go/packages"
	"gopkg.in/yaml.v3"

	"github.com/hemm-ems/hactl/internal/policy/reqmap"
	"github.com/hemm-ems/hactl/internal/policy/request"
)

// ---------------------------------------------------------------------------
// Policy surface (H-29)
// ---------------------------------------------------------------------------
//
// H-29: every request hactl sends carries a policy verdict, and every write
// command checks its whole plan before its first write. A policy is a
// guardrail only as wide as its coverage — a request the policy never sees is
// a request it allows — and hactl has no single choke point: websocket
// messages leave through sendCommand AND through direct conn.WriteJSON calls,
// REST through haapi.Client's request builders, companion calls through
// companion.Client's. A mapping written from "the requests the write commands
// send" would be the hand enumeration this package keeps finding one site
// short. So the surface is derived from the source, and it has two halves.
//
// The request half is every request the product's source can send, keyed the
// way dev/surfaces/policy.manifest and the classifier (internal/policy/reqmap)
// key it: `ws <type>`, `ws supervisor/api <METHOD> <endpoint>`, `rest <METHOD>
// <template>`, `companion <METHOD> <route>`. A path the source builds by
// concatenation is keyed by the classifier row of the same shape, so the
// source's names for the dynamic parts never matter. The product is the set of
// module packages the hactl binary imports — test rigs (internal/hatest, the
// fake Supervisor) are not product and are never sites.
//
// The command half is every write command, derived — never hand-listed (D-80,
// R-17): every `--confirm` command of the live cobra tree, plus every command
// whose Run reaches a write sink without one. [PolicyCommandSites] computes
// that reachability over the product's SSA call graph.

// The request builders: the only functions allowed to build an HTTP request.
// Any other http.NewRequest in the product is a request no site describes,
// which the extractor refuses to stay silent about.
var (
	haapiBuilders = map[string]string{
		"doGet": "GET", "doGetOnce": "GET", "doGetHeader": "GET", "doDelete": "DELETE", "doPost": "POST", "doPostOnce": "POST",
	}
	companionBuilders = map[string]string{
		"doGet": "GET", "doPostBody": "POST", "doDelete": "DELETE", "doPut": "PUT",
	}
)

const (
	haapiDir     = "internal/haapi"
	companionDir = "internal/companion"
	// wsSender is the generic websocket sender; its callers are the sites.
	wsSender = "(*WSClient).sendCommand"
	// wsProxy is the generic Supervisor proxy; its callers are the sites.
	wsProxy = "(*WSClient).SupervisorAPI"
	// wsGate is the gated connection's WriteJSON: every websocket message
	// passes it on its way out (H-29's one hook), so it forwards what its
	// callers built — they are the sites.
	wsGate = "(*wsConn).WriteJSON"
)

// requestSite is one derived request, with the function that sends it.
type requestSite struct {
	key  string
	file string
	line int
	fn   string // enclosingFunc spelling: "(*WSClient).EntityRegistryUpdate"
}

// buildTarget is one GOOS/GOARCH the release builds.
type buildTarget struct{ goos, goarch string }

func (b buildTarget) env() []string {
	if b.goos == "" {
		return nil // the host
	}
	return append(os.Environ(), "GOOS="+b.goos, "GOARCH="+b.goarch, "CGO_ENABLED=0")
}

// releaseTargets reads every GOOS/GOARCH pair `.goreleaser.yaml` builds (A-9):
// the product is what the release ships, not what the host that runs the gate
// compiles. A tree without the file (a fixture module) is read for the host
// alone; a file that does not parse, or lists no target, is an error — a gate
// that silently fell back to the host would prove one target of several.
func releaseTargets(root string) ([]buildTarget, error) {
	raw, err := os.ReadFile(filepath.Join(root, ".goreleaser.yaml")) //nolint:gosec // the module's own release config
	if errors.Is(err, os.ErrNotExist) {
		return []buildTarget{{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading .goreleaser.yaml: %w", err)
	}
	var cfg struct {
		Builds []struct {
			Goos   []string `yaml:"goos"`
			Goarch []string `yaml:"goarch"`
		} `yaml:"builds"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parsing .goreleaser.yaml: %w", err)
	}
	seen := map[buildTarget]bool{}
	var out []buildTarget
	for _, b := range cfg.Builds {
		for _, goos := range b.Goos {
			for _, goarch := range b.Goarch {
				t := buildTarget{goos: goos, goarch: goarch}
				if !seen[t] {
					seen[t] = true
					out = append(out, t)
				}
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New(".goreleaser.yaml lists no goos/goarch build target")
	}
	return out, nil
}

// productBuild is the binary's module packages as one or more release targets
// compile them alike.
type productBuild struct {
	targets  []buildTarget
	pkgPaths []string
}

// productFiles parses the non-test files of every module package the hactl
// binary imports on ANY release target (A-9) — every file, whatever its build
// constraints: the build that runs the gate is one GOOS/GOARCH, the release is
// several, and a send in a file or a package only another target compiles is a
// send all the same. It also returns the distinct builds — targets whose
// module packages and files are the same compile alike and are type-checked
// once.
func productFiles(root string) ([]srcFile, []productBuild, error) {
	targets, err := releaseTargets(root)
	if err != nil {
		return nil, nil, err
	}
	pathSet := map[string]bool{}
	builds := map[string]*productBuild{}
	var order []string
	for _, target := range targets {
		pkgPaths, sig, err := loadTarget(root, target, pathSet)
		if err != nil {
			return nil, nil, err
		}
		key := strings.Join(sig, "\n")
		if b, ok := builds[key]; ok {
			b.targets = append(b.targets, target)
			continue
		}
		builds[key] = &productBuild{targets: []buildTarget{target}, pkgPaths: pkgPaths}
		order = append(order, key)
	}
	paths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]srcFile, 0, len(paths))
	for _, path := range paths {
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if perr != nil {
			return nil, nil, fmt.Errorf("parsing %s: %w", path, perr)
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = path
		}
		out = append(out, srcFile{rel: filepath.ToSlash(rel), fset: fset, ast: f})
	}
	distinct := make([]productBuild, 0, len(order))
	for _, k := range order {
		distinct = append(distinct, *builds[k])
	}
	return out, distinct, nil
}

// loadTarget loads the binary's import closure for one release target, adds
// every non-test file of its module packages to pathSet (constraint-ignored
// ones included) and returns the package paths and a signature of what the
// target compiles, both sorted.
func loadTarget(root string, target buildTarget, pathSet map[string]bool) (pkgPaths, sig []string, err error) {
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedImports | packages.NeedDeps | packages.NeedModule,
		Dir:  root,
		Env:  target.env(),
	}
	pkgs, err := packages.Load(cfg, "./cmd/hactl")
	if err != nil {
		return nil, nil, fmt.Errorf("loading the hactl binary's packages for %s/%s: %w", target.goos, target.goarch, err)
	}
	if len(pkgs) != 1 || pkgs[0].Module == nil {
		return nil, nil, errors.New("./cmd/hactl did not load as one package of a module")
	}
	mod := pkgs[0].Module.Path
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		if p.PkgPath != mod && !strings.HasPrefix(p.PkgPath, mod+"/") {
			return
		}
		pkgPaths = append(pkgPaths, p.PkgPath)
		sig = append(sig, p.PkgPath+":"+strings.Join(p.GoFiles, ","))
		for _, f := range p.GoFiles {
			pathSet[f] = true
		}
		for _, ig := range p.IgnoredFiles {
			if strings.HasSuffix(ig, ".go") && !strings.HasSuffix(ig, "_test.go") {
				pathSet[ig] = true
			}
		}
	})
	sort.Strings(pkgPaths)
	sort.Strings(sig)
	return pkgPaths, sig, nil
}

// productRequests is every request the product's source can send: the
// syntactic derivation over every product file, then the typed check over the
// packages each distinct release build compiles — which resolves what
// spelling cannot (a *http.Client's Do, a RoundTrip, a type that aliases
// http.Request).
func productRequests(root string) ([]requestSite, error) {
	reqs, _, err := productRequestsAndBuilds(root)
	return reqs, err
}

// productRequestsAndBuilds is productRequests, plus the distinct release builds
// it type-checked, for a surface that goes on to read their SSA.
func productRequestsAndBuilds(root string) ([]requestSite, []productBuild, error) {
	files, builds, err := productFiles(root)
	if err != nil {
		return nil, nil, err
	}
	// Both halves report: a send the syntactic half refuses is often a dial the
	// typed half refuses too, and the reader should see both.
	reqs, errs := policyRequestsAndErrors(files)
	helpers := builderHelpers(files)
	seen := map[string]bool{}
	for _, e := range errs {
		seen[e] = true
	}
	typed := map[string]bool{}
	for _, b := range builds {
		berrs, terr := typedSendErrors(root, b, helpers, typed)
		if terr != nil {
			return nil, nil, terr
		}
		for _, e := range berrs {
			if !seen[e] {
				seen[e] = true
				errs = append(errs, e)
			}
		}
	}
	// A product file no release build compiles was read by the syntactic half
	// only; its connections are checked by spelling, since no type says what
	// they are (D-368).
	for _, f := range files {
		if !typed[filepath.Join(root, filepath.FromSlash(f.rel))] {
			for _, e := range untypedConnErrors(f) {
				if !seen[e] {
					seen[e] = true
					errs = append(errs, e)
				}
			}
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return nil, nil, fmt.Errorf("requests no site can name:\n  %s", strings.Join(errs, "\n  "))
	}
	return reqs, builds, nil
}

// typedSendErrors resolves every identifier of one release build's packages by
// type and reports each use of a net/http function or method that builds or
// sends a request — NewRequest*, the package and *Client Get/Post/PostForm/Head,
// (*Client).Do, any RoundTrip — and each http.Request literal, outside the
// request builders and their helpers. A RoundTrip inside a RoundTrip method is
// a transport forwarding a request built elsewhere, not a new one.
func typedSendErrors(root string, b productBuild, helpers map[string]bool, typed map[string]bool) ([]string, error) {
	t := b.targets[0]
	cfg := &packages.Config{Mode: packages.LoadSyntax, Dir: root, Env: t.env()}
	pkgs, err := packages.Load(cfg, b.pkgPaths...)
	if err != nil {
		return nil, fmt.Errorf("type-checking the hactl binary's packages: %w", err)
	}
	var errs []string
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			return nil, fmt.Errorf("package %s does not type-check (target %s/%s): %w", p.PkgPath, t.goos, t.goarch, p.Errors[0])
		}
		for _, file := range p.Syntax {
			abs := p.Fset.Position(file.Pos()).Filename
			rel, rerr := filepath.Rel(root, abs)
			if rerr != nil {
				rel = abs
			}
			rel = filepath.ToSlash(rel)
			dir := filepath.ToSlash(filepath.Dir(rel))
			typed[abs] = true
			for _, decl := range file.Decls {
				for _, fn := range sendUnits(decl) {
					name := funcName(fn)
					builds := helpers[dir+"|"+name] || isBuilder(dir, name)
					errs = append(errs, typedUnitErrors(p, rel, name, fn, builds)...)
					errs = append(errs, typedConnErrors(p, rel, dir, name, fn)...)
				}
			}
		}
	}
	sort.Strings(errs)
	return errs, nil
}

// typedUnitErrors is typedSendErrors for one function or initialiser.
func typedUnitErrors(p *packages.Package, rel, name string, fn *ast.FuncDecl, builds bool) []string {
	if builds {
		return nil
	}
	forwarding := strings.HasSuffix(name, ").RoundTrip")
	var errs []string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		var what string
		switch x := n.(type) {
		case *ast.Ident:
			if f, ok := p.TypesInfo.Uses[x].(*types.Func); ok && httpSend(f) && (f.Name() != "RoundTrip" || !forwarding) {
				what = "net/http " + f.FullName() + " builds or sends a request"
			}
		case *ast.CompositeLit:
			if isNetHTTPRequest(p.TypesInfo.TypeOf(x)) {
				what = "an http.Request literal builds a request"
			}
		}
		if what != "" {
			errs = append(errs, fmt.Sprintf("%s:%d (%s): %s outside the request builders, which no policy site names",
				rel, p.Fset.Position(n.Pos()).Line, name, what))
		}
		return true
	})
	return errs
}

// The connection rule of the policy surface (D-368). Every websocket message
// leaves through haapi's gated connection — (*wsConn).WriteJSON asks reqgate
// before it writes — and every connection hactl opens is opened by
// internal/haapi, where it is bounded by --timeout (H-23) and wired to the gate.
// The syntactic half keys a WriteJSON by the literal type of its message
// whatever it is called on, so a raw *websocket.Conn dialled anywhere else and
// writing a type the manifest already lists used to pass as an existing, proven
// site while bypassing the gate entirely (lane A, probe E). Resolved by type:
//
//   - a websocket write (WriteJSON, WriteMessage, WriteControl, NextWriter,
//     WritePreparedMessage) and the raw-connection accessors (UnderlyingConn,
//     NetConn) are accepted only with haapi's wsConn as the receiver, and the
//     raw connection only inside wsConn's own methods — the gate forwarding
//     what it decided;
//   - a dial — gorilla's (*Dialer).Dial/DialContext (DefaultDialer included),
//     net.Dial*, (*net.Dialer).Dial/DialContext, tls.Dial*,
//     (*tls.Dialer).Dial/DialContext — anywhere but internal/haapi is an
//     extractor error.
//
// Test rigs (internal/hatest, the fake Supervisor, livefire) dial freely: the
// binary does not import them, so they are not in the build this reads — by
// the definition of the product, not by a path list. A product file no release
// build compiles is checked by spelling instead (untypedConnErrors).
const (
	gatedConnType = "wsConn"
	wsModule      = "github.com/gorilla/websocket"
)

// wsWriteMethods are the websocket.Conn methods that put a frame on the wire or
// hand out what does.
var wsWriteMethods = map[string]bool{
	"WriteJSON": true, "WriteMessage": true, "WriteControl": true, "NextWriter": true,
	"WritePreparedMessage": true, "UnderlyingConn": true, "NetConn": true,
}

// typedConnErrors is the connection rule for one function or initialiser.
func typedConnErrors(p *packages.Package, rel, dir, name string, fn *ast.FuncDecl) []string {
	inGate := dir == haapiDir && strings.HasPrefix(name, "(*"+gatedConnType+").")
	var errs []string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		f, ok := p.TypesInfo.Uses[id].(*types.Func)
		if !ok {
			return true
		}
		where := fmt.Sprintf("%s:%d (%s)", rel, p.Fset.Position(id.Pos()).Line, name)
		if what := dialFunc(f); what != "" && dir != haapiDir {
			errs = append(errs, where+": "+what+" opens a connection outside "+haapiDir+
				", the one package whose connections are bounded by --timeout (H-23) and pass the policy gate (H-29)")
		}
		if wsWriteMethods[f.Name()] && isMethod(f) {
			recv := recvNamed(f)
			switch {
			case recv != nil && recv.Obj().Name() == gatedConnType && recv.Obj().Pkg() != nil &&
				strings.HasSuffix(recv.Obj().Pkg().Path(), "/"+haapiDir):
				// the gated connection: every message it writes is decided first
			case inGate && recv != nil && recv.Obj().Pkg() != nil && recv.Obj().Pkg().Path() == wsModule:
				// the gate forwarding what it decided to the raw connection
			default:
				errs = append(errs, where+": "+f.FullName()+" is a websocket write that does not go through haapi's gated "+
					gatedConnType+" — the policy gate never sees it; send through sendCommand or the gated connection")
			}
		}
		return true
	})
	return errs
}

// dialFunc names a function or method that opens a network connection, or "".
func dialFunc(f *types.Func) string {
	if f.Pkg() == nil {
		return ""
	}
	path := f.Pkg().Path()
	recv := recvNamed(f)
	switch {
	case path == "net" && recv == nil && strings.HasPrefix(f.Name(), "Dial"):
		return "net." + f.Name()
	case path == "crypto/tls" && recv == nil && strings.HasPrefix(f.Name(), "Dial"):
		return "tls." + f.Name()
	case (path == "net" || path == "crypto/tls" || path == wsModule) && recv != nil &&
		recv.Obj().Name() == "Dialer" && strings.HasPrefix(f.Name(), "Dial"):
		return f.FullName()
	}
	return ""
}

func isMethod(f *types.Func) bool {
	sig, _ := f.Type().(*types.Signature)
	return sig != nil && sig.Recv() != nil
}

// recvNamed is a method's receiver as a named type, through a pointer, or nil.
func recvNamed(f *types.Func) *types.Named {
	sig, _ := f.Type().(*types.Signature)
	if sig == nil || sig.Recv() == nil {
		return nil
	}
	t := sig.Recv().Type()
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, _ := types.Unalias(t).(*types.Named)
	return named
}

// untypedConnErrors is the connection rule, by spelling, for a product file no
// release build compiles: any dial or dialer of net, crypto/tls or the
// websocket package under the name the file imports it by, and any websocket
// write, outside internal/haapi. Nothing can be resolved there, so everything
// that could be one is refused.
func untypedConnErrors(f srcFile) []string {
	dir := filepath.ToSlash(filepath.Dir(f.rel))
	if dir == haapiDir {
		return nil
	}
	names := map[string]string{}
	for _, imp := range f.ast.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		base := map[string]string{"net": "net", "crypto/tls": "tls", wsModule: "websocket"}[path]
		if base == "" {
			continue
		}
		name := base
		if imp.Name != nil {
			name = imp.Name.Name
		}
		names[name] = path
	}
	var errs []string
	ast.Inspect(f.ast, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		where := fmt.Sprintf("%s:%d", f.rel, f.fset.Position(sel.Pos()).Line)
		if pkg, isID := sel.X.(*ast.Ident); isID && names[pkg.Name] != "" &&
			(strings.HasPrefix(sel.Sel.Name, "Dial") || sel.Sel.Name == "DefaultDialer") {
			errs = append(errs, where+": "+pkg.Name+"."+sel.Sel.Name+" in a file no release build compiles opens a connection outside "+haapiDir)
		}
		if wsWriteMethods[sel.Sel.Name] {
			errs = append(errs, where+": ."+sel.Sel.Name+" in a file no release build compiles cannot be shown to go through haapi's gated "+gatedConnType)
		}
		return true
	})
	return errs
}

// httpSend reports whether a net/http function or method builds or sends a
// request.
func httpSend(f *types.Func) bool {
	if f.Pkg() == nil || f.Pkg().Path() != "net/http" {
		return false
	}
	sig, _ := f.Type().(*types.Signature)
	if sig == nil || sig.Recv() == nil {
		switch f.Name() {
		case "NewRequest", "NewRequestWithContext", "Get", "Post", "PostForm", "Head":
			return true
		}
		return false
	}
	if f.Name() == "RoundTrip" {
		return true
	}
	recv := sig.Recv().Type()
	if ptr, ok := recv.(*types.Pointer); ok {
		recv = ptr.Elem()
	}
	if named, ok := recv.(*types.Named); ok && named.Obj().Name() == "Client" {
		switch f.Name() {
		case "Do", "Get", "Post", "PostForm", "Head":
			return true
		}
	}
	return false
}

// isNetHTTPRequest reports whether t is net/http.Request or a pointer to it.
func isNetHTTPRequest(t types.Type) bool {
	if t == nil {
		return false
	}
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "net/http" && named.Obj().Name() == "Request"
}

// PolicyRequestSites is the request half of the policy surface: every request
// the product's source can send.
func PolicyRequestSites(root string) ([]Site, error) {
	reqs, err := productRequests(root)
	if err != nil {
		return nil, err
	}
	return requestSitesOf(reqs), nil
}

// testInfraDirs are the trees a source walk leaves out: test infrastructure,
// never product, and imported by no non-test file (policy.manifest header).
// Only [PolicySurface]'s fallback walk needs them; the binary's import closure
// leaves them out by construction.
var testInfraDirs = []string{"internal/hatest/", "internal/companiontest_discovery/"}

// PolicySurface is H-29's whole site set over root: the request half derived
// from the source and the command half handed in, one Site per write command
// keyed by its cobra command path (`hactl area create`, the `cmd ` prefix
// added when absent) — the census [PolicyCommandSites] derives. An empty census
// is an error: it means the cobra walk or the call graph stopped matching, and
// a surface built on it would pass forever proving nothing.
//
// The request half is [PolicyRequestSites] — the hactl binary's own import
// closure — whenever root holds the binary (./cmd/hactl). A tree without it (a
// fixture) is read by a walk of its non-test sources minus [testInfraDirs].
func PolicySurface(root string, commands []Site) (Surface, error) {
	if len(commands) == 0 {
		return Surface{}, errors.New("the write-command census is empty — the cobra walk or the call graph has stopped matching")
	}
	var reqs []Site
	if fi, err := os.Stat(filepath.Join(root, "cmd", "hactl")); err == nil && fi.IsDir() {
		if reqs, err = PolicyRequestSites(root); err != nil {
			return Surface{}, err
		}
	} else {
		files, werr := scanSources(root)
		if werr != nil {
			return Surface{}, werr
		}
		files = slices.DeleteFunc(files, func(f srcFile) bool {
			return slices.ContainsFunc(testInfraDirs, func(d string) bool { return strings.HasPrefix(f.rel, d) })
		})
		derived, derr := policyRequests(files)
		if derr != nil {
			return Surface{}, derr
		}
		reqs = requestSitesOf(derived)
	}
	if len(reqs) == 0 {
		return Surface{}, errors.New("the request half is empty — the extractor has stopped matching the clients")
	}
	sites := slices.Clone(reqs)
	for _, c := range commands {
		if !strings.HasPrefix(c.Key, "cmd ") {
			c.Key = "cmd " + c.Key
		}
		sites = append(sites, c)
	}
	return Surface{
		Name:  "policy",
		Rule:  "every request hactl sends carries a policy verdict, and every write command checks its whole plan before its first write (H-29)",
		Sites: sites,
	}, nil
}

// requestSitesOf collapses derived requests into one site per key, the note
// naming every function that sends it.
func requestSitesOf(reqs []requestSite) []Site {
	byKey := map[string]*Site{}
	fns := map[string][]string{}
	var keys []string
	for _, r := range reqs {
		if _, ok := byKey[r.key]; !ok {
			byKey[r.key] = &Site{Key: r.key, File: r.file, Line: r.line}
			keys = append(keys, r.key)
		}
		fns[r.key] = append(fns[r.key], r.fn)
	}
	sort.Strings(keys)
	out := make([]Site, 0, len(keys))
	for _, k := range keys {
		s := byKey[k]
		names := uniqueSorted(fns[k])
		s.Note = "sent by " + strings.Join(names, ", ")
		out = append(out, *s)
	}
	return out
}

func uniqueSorted(ss []string) []string {
	sort.Strings(ss)
	out := ss[:0]
	for i, s := range ss {
		if i == 0 || s != ss[i-1] {
			out = append(out, s)
		}
	}
	return out
}

// policyRequests derives the requests in a set of parsed files. An unresolvable
// send — a websocket type, a Supervisor endpoint or an HTTP request built where
// no site can be named — is an error, never a silent omission.
//
// Every function body is read, and so is every package-level initialiser (a
// `var send = func(…) { … }` is a send like any method). net/http is
// recognised by the name each file imports it under, not by the spelling
// `http`; a dot import of it is refused, since it hides every call it makes.
func policyRequests(files []srcFile) ([]requestSite, error) {
	out, errs := policyRequestsAndErrors(files)
	if len(errs) > 0 {
		return nil, fmt.Errorf("requests no site can name:\n  %s", strings.Join(errs, "\n  "))
	}
	return out, nil
}

// policyRequestsAndErrors is policyRequests with its refusals as a sorted list,
// so a caller can report them beside the typed half's.
func policyRequestsAndErrors(files []srcFile) ([]requestSite, []string) {
	helpers := builderHelpers(files)
	var out []requestSite
	var errs []string
	for _, f := range files {
		dir := filepath.ToSlash(filepath.Dir(f.rel))
		httpIDs, err := httpNames(f.ast)
		if err != nil {
			errs = append(errs, f.rel+": "+err.Error())
			continue
		}
		for _, decl := range f.ast.Decls {
			for _, fn := range sendUnits(decl) {
				name := funcName(fn)
				reqs, unitErrs := unitRequests(f, dir, fn, name, httpIDs, helpers[dir+"|"+name] || isBuilder(dir, name))
				errs = append(errs, unitErrs...)
				out = append(out, reqs...)
			}
		}
	}
	sort.Strings(errs)
	return out, errs
}

// sendUnits returns the bodies a declaration can send from: a function with a
// body, or each value of a package-level var/const spec, wrapped as a function
// named after the variable so a site and its sink key can name it.
func sendUnits(decl ast.Decl) []*ast.FuncDecl {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if d.Body != nil {
			return []*ast.FuncDecl{d}
		}
	case *ast.GenDecl:
		var out []*ast.FuncDecl
		for _, spec := range d.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, v := range vs.Values {
				name := "_"
				if i < len(vs.Names) {
					name = vs.Names[i].Name
				}
				out = append(out, &ast.FuncDecl{
					Name: ast.NewIdent(name),
					Type: &ast.FuncType{Params: &ast.FieldList{}},
					Body: &ast.BlockStmt{List: []ast.Stmt{&ast.ExprStmt{X: v}}},
				})
			}
		}
		return out
	}
	return nil
}

// unitRequests derives the requests one function (or initialiser) sends.
// builds reports whether it is a request builder or a builder's helper, the
// only places an HTTP request may be constructed.
func unitRequests(f srcFile, dir string, fn *ast.FuncDecl, name string, httpIDs map[string]bool, builds bool) ([]requestSite, []string) {
	var out []requestSite
	var errs []string
	called := map[ast.Expr]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			called[call.Fun] = true
		}
		return true
	})
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		line := f.fset.Position(n.Pos()).Line
		where := fmt.Sprintf("%s:%d (%s)", f.rel, line, name)
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if !called[x] && isSendName(x.Sel.Name, dir) {
				errs = append(errs, where+": "+x.Sel.Name+" is taken as a value, not called — a send the extractor cannot key; call it directly")
			}
		case *ast.CompositeLit:
			if isHTTPRequestType(x.Type, httpIDs) && !builds {
				errs = append(errs, where+": an http.Request literal outside the request builders builds a request no policy site names")
			}
		case *ast.CallExpr:
			if builds && (isHTTPConstructor(x, httpIDs) || isNewHTTPRequest(x, httpIDs)) {
				return true // a builder's own request: the builder's callers are the sites
			}
			reqs, err := requestsOfCall(x, fn, name, dir, httpIDs)
			if err != nil {
				errs = append(errs, where+": "+err.Error())
				return true
			}
			for _, k := range reqs {
				out = append(out, requestSite{key: k, file: f.rel, line: line, fn: name})
			}
		}
		return true
	})
	return out, errs
}

// httpNames returns the names a file can call net/http by: the name it imports
// the package under, and `http` always (a fixture without imports, and the
// over-approximation otherwise). A dot import is an error.
func httpNames(f *ast.File) (map[string]bool, error) {
	names := map[string]bool{"http": true}
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || path != "net/http" || imp.Name == nil {
			continue
		}
		switch imp.Name.Name {
		case ".":
			return nil, errors.New("a dot import of net/http hides every request built with it")
		case "_":
		default:
			names[imp.Name.Name] = true
		}
	}
	return names, nil
}

// rawWSSends are the websocket.Conn methods that put bytes on the wire without
// the one keyable shape (WriteJSON of a message with a literal type), and the
// accessor that hands out the raw connection.
var rawWSSends = map[string]bool{
	"WriteMessage": true, "WriteControl": true, "NextWriter": true, "WritePreparedMessage": true,
	"UnderlyingConn": true,
}

// isSendName reports whether a selector names a send: the generic senders, the
// websocket writes, and — in their own directory — the request builders.
func isSendName(sel, dir string) bool {
	switch sel {
	case "sendCommand", "SupervisorAPI", "WriteJSON":
		return true
	}
	if rawWSSends[sel] {
		return true
	}
	switch dir {
	case haapiDir:
		_, ok := haapiBuilders[sel]
		return ok
	case companionDir:
		_, ok := companionBuilders[sel]
		return ok
	}
	return false
}

// isHTTPRequestType reports whether a type expression is net/http's Request.
func isHTTPRequestType(e ast.Expr, httpIDs map[string]bool) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Request" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && httpIDs[pkg.Name]
}

// isNewHTTPRequest reports whether a call is `new(http.Request)`.
func isNewHTTPRequest(call *ast.CallExpr, httpIDs map[string]bool) bool {
	id, ok := call.Fun.(*ast.Ident)
	return ok && id.Name == "new" && len(call.Args) == 1 && isHTTPRequestType(call.Args[0], httpIDs)
}

// funcName spells a declaration the way enclosingFunc does.
func funcName(fn *ast.FuncDecl) string {
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		return "(" + typeName(fn.Recv.List[0].Type) + ")." + fn.Name.Name
	}
	return fn.Name.Name
}

// requestsOfCall returns the keys of the requests one call sends, if any.
func requestsOfCall(call *ast.CallExpr, fn *ast.FuncDecl, name, dir string, httpIDs map[string]bool) ([]string, error) {
	if isNewHTTPRequest(call, httpIDs) {
		return nil, errors.New("new(http.Request) outside the request builders builds a request no policy site names")
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil, nil
	}
	method := sel.Sel.Name
	if isHTTPConstructor(call, httpIDs) {
		return nil, fmt.Errorf("http.%s outside the request builders (%s doGet/doGetOnce/doGetHeader/doDelete/doPost/doPostOnce, %s doGet/doPostBody/doDelete/doPut) builds a request no policy site names", method, haapiDir, companionDir)
	}
	if rawWSSends[method] {
		return nil, fmt.Errorf("conn.%s puts a websocket message on the wire that no `ws <type>` site can name; send through sendCommand or a WriteJSON of a literal type", method)
	}
	switch method {
	case "sendCommand":
		return wsSendKeys(call, name)
	case "SupervisorAPI":
		return supervisorKeys(call, fn)
	case "WriteJSON":
		return writeJSONKeys(call, fn, name)
	}
	if dir == haapiDir && !isBuilder(dir, name) {
		if m, isB := haapiBuilders[method]; isB {
			return httpKeys(request.REST, m, call, fn)
		}
	}
	if dir == companionDir && !isBuilder(dir, name) {
		if m, isB := companionBuilders[method]; isB {
			return httpKeys(request.Companion, m, call, fn)
		}
	}
	return nil, nil
}

// isHTTPConstructor reports whether a call is one of the net/http calls that
// build or send a request, under any name the file imports net/http by.
func isHTTPConstructor(call *ast.CallExpr, httpIDs map[string]bool) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || !httpIDs[pkg.Name] {
		return false
	}
	switch sel.Sel.Name {
	case "NewRequest", "NewRequestWithContext", "Get", "Post", "PostForm", "Head":
		return true
	}
	return false
}

// builderHelpers returns the functions of the two client directories that a
// request builder delegates to (`doGet` → `send` → http.NewRequest): every
// function there whose callers — at least one — are all builders or such
// helpers. A request built in one is sent only through a builder, whose callers
// are the sites, so it names nothing new. A helper with any other caller is no
// helper: a request it builds is refused like any other unnamed send. Keys are
// `<dir>|<funcName>`; callers are matched by the called name within the same
// directory.
func builderHelpers(files []srcFile) map[string]bool {
	declared := clientFuncs(files)
	callers := clientCallers(files, declared)
	allowed := map[string]bool{}
	for dir, names := range declared {
		for _, full := range names {
			if isBuilder(dir, full) {
				allowed[dir+"|"+full] = true
			}
		}
	}
	helpers := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for k, cs := range callers {
			if !allowed[k] && onlyCalledBy(k, cs, allowed) {
				allowed[k], helpers[k], changed = true, true, true
			}
		}
	}
	return helpers
}

// clientDirFuncs yields each function declaration with a body in the two
// client directories, with its directory.
func clientDirFuncs(files []srcFile, visit func(dir string, fn *ast.FuncDecl)) {
	for _, f := range files {
		dir := filepath.ToSlash(filepath.Dir(f.rel))
		if dir != haapiDir && dir != companionDir {
			continue
		}
		for _, decl := range f.ast.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				visit(dir, fn)
			}
		}
	}
}

// clientFuncs maps each client directory's bare function names to their
// enclosingFunc spelling.
func clientFuncs(files []srcFile) map[string]map[string]string {
	declared := map[string]map[string]string{}
	clientDirFuncs(files, func(dir string, fn *ast.FuncDecl) {
		if declared[dir] == nil {
			declared[dir] = map[string]string{}
		}
		declared[dir][fn.Name.Name] = funcName(fn)
	})
	return declared
}

// clientCallers maps `<dir>|<funcName>` to the functions of the same directory
// that call it by name.
func clientCallers(files []srcFile, declared map[string]map[string]string) map[string]map[string]bool {
	callers := map[string]map[string]bool{}
	clientDirFuncs(files, func(dir string, fn *ast.FuncDecl) {
		caller := funcName(fn)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, isCall := n.(*ast.CallExpr)
			if !isCall {
				return true
			}
			callee, ok := declared[dir][calledName(call)]
			if !ok || callee == caller {
				return true
			}
			k := dir + "|" + callee
			if callers[k] == nil {
				callers[k] = map[string]bool{}
			}
			callers[k][caller] = true
			return true
		})
	})
	return callers
}

// calledName is the bare name a call names: `f(…)` or `x.f(…)`.
func calledName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name
	case *ast.SelectorExpr:
		return fun.Sel.Name
	}
	return ""
}

// onlyCalledBy reports whether a function has callers and every one of them is
// allowed.
func onlyCalledBy(key string, callers, allowed map[string]bool) bool {
	if len(callers) == 0 {
		return false
	}
	dir, _, _ := strings.Cut(key, "|")
	for c := range callers {
		if !allowed[dir+"|"+c] {
			return false
		}
	}
	return true
}

// isBuilder reports whether a function is one of the request builders.
func isBuilder(dir, name string) bool {
	switch dir {
	case haapiDir:
		_, ok := haapiBuilders[strings.TrimPrefix(name, "(*Client).")]
		return ok && strings.HasPrefix(name, "(*Client).")
	case companionDir:
		_, ok := companionBuilders[strings.TrimPrefix(name, "(*Client).")]
		return ok && strings.HasPrefix(name, "(*Client).")
	}
	return false
}

func wsSendKeys(call *ast.CallExpr, name string) ([]string, error) {
	if len(call.Args) < 2 {
		return nil, fmt.Errorf("sendCommand called with %d arguments", len(call.Args))
	}
	if name == wsProxy {
		// The generic Supervisor proxy: its callers are keyed on (method,
		// endpoint), below, never on the type alone.
		return nil, nil
	}
	if t := litString(call.Args[1]); t != "" {
		return []string{"ws " + t}, nil
	}
	return nil, errors.New("sendCommand's type is not a string literal, so no `ws <type>` site can name it")
}

func supervisorKeys(call *ast.CallExpr, fn *ast.FuncDecl) ([]string, error) {
	if len(call.Args) < 3 {
		return nil, fmt.Errorf("SupervisorAPI called with %d arguments", len(call.Args))
	}
	m := strings.ToUpper(litString(call.Args[2]))
	if m == "" {
		return nil, errors.New("SupervisorAPI's method is not a string literal")
	}
	var keys []string
	for _, tmpl := range exprTemplates(call.Args[1], fn, 0) {
		key, ok := reqmap.MatchTemplate(request.WS, m, tmpl)
		if !ok {
			key = "ws supervisor/api " + m + " " + tmpl
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// writeJSONKeys keys a direct conn.WriteJSON by the `"type": "<lit>"` of the
// message its function builds. The generic sender is the one function whose
// type is not a literal: its callers are the sites. A direct sender must build
// its message with exactly one literal type and never set the message's
// "type" — or a key it does not spell, or copy a map in — afterwards: the
// wire would carry a type the literal does not name.
func writeJSONKeys(call *ast.CallExpr, fn *ast.FuncDecl, name string) ([]string, error) {
	if name == wsSender || name == wsGate {
		return nil, nil
	}
	msgVar := ""
	if len(call.Args) == 1 {
		if id, ok := call.Args[0].(*ast.Ident); ok {
			msgVar = id.Name
		}
	}
	lits, dynamic, rewritten := scanMessage(fn, msgVar)
	if rewritten {
		return nil, errors.New("conn.WriteJSON of a message whose \"type\" — or a key the source does not spell, or a copied-in map — is set after the message is built; the type sent must be the literal it is built with")
	}
	if len(lits) != 1 || dynamic {
		return nil, fmt.Errorf("conn.WriteJSON in a function building %d literal message types (and a dynamic one: %v); a direct send must build exactly one", len(lits), dynamic)
	}
	return []string{"ws " + lits[0]}, nil
}

// scanMessage reads a direct sender's body: the literal `"type"` values it
// builds, whether one is not a literal, and whether the message variable sent
// has its type — or a key the source does not spell — set afterwards, or a
// map copied in with maps.Copy.
func scanMessage(fn *ast.FuncDecl, msgVar string) (lits []string, dynamic, rewritten bool) {
	isMsg := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && msgVar != "" && id.Name == msgVar
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.KeyValueExpr:
			if litString(x.Key) != "type" {
				return true
			}
			if v := litString(x.Value); v != "" {
				lits = append(lits, v)
			} else {
				dynamic = true
			}
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				if ix, ok := l.(*ast.IndexExpr); ok && isMsg(ix.X) && (litString(ix.Index) == "type" || !isStringLit(ix.Index)) {
					rewritten = true
				}
			}
		case *ast.CallExpr:
			if isMapsCopy(x) && isMsg(x.Args[0]) {
				rewritten = true
			}
		}
		return true
	})
	return lits, dynamic, rewritten
}

// isMapsCopy reports whether a call is maps.Copy with arguments.
func isMapsCopy(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Copy" || len(call.Args) == 0 {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "maps"
}

// isStringLit reports whether e is a string literal.
func isStringLit(e ast.Expr) bool {
	b, ok := e.(*ast.BasicLit)
	return ok && b.Kind == token.STRING
}

func httpKeys(tr request.Transport, method string, call *ast.CallExpr, fn *ast.FuncDecl) ([]string, error) {
	if len(call.Args) < 2 {
		return nil, fmt.Errorf("request builder called with %d arguments", len(call.Args))
	}
	var keys []string
	for _, tmpl := range exprTemplates(call.Args[1], fn, 0) {
		tmpl, _, _ = strings.Cut(tmpl, "?")
		key, ok := reqmap.MatchTemplate(tr, method, tmpl)
		if !ok {
			key = string(tr) + " " + method + " " + snakePlaceholders(tmpl)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// snakePlaceholders spells every `{name}` of a template the way the manifest's
// key grammar does — snake_case (`{thingID}` → `{thing_id}`) — so a site no row
// names yet is reported in the grammar its new line has to use.
func snakePlaceholders(tmpl string) string {
	var b strings.Builder
	inside := false
	runes := []rune(tmpl)
	for i, r := range runes {
		switch {
		case r == '{':
			inside = true
		case r == '}':
			inside = false
		case inside && unicode.IsUpper(r):
			prevLower := i > 0 && (unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1]))
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			prevUpper := i > 0 && unicode.IsUpper(runes[i-1])
			if prevLower || (prevUpper && nextLower) {
				b.WriteByte('_')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// exprTemplates renders a path expression as the templates it can take: a
// literal is itself, a concatenation is the product of its parts, a local
// variable is every value assigned to it in the function (a `+=` appends), and
// anything else is one `{name}` placeholder.
func exprTemplates(e ast.Expr, fn *ast.FuncDecl, depth int) []string {
	if depth > 8 {
		return []string{"{expr}"}
	}
	switch x := e.(type) {
	case *ast.BasicLit:
		if s := litString(x); s != "" || x.Kind == token.STRING {
			return []string{s}
		}
	case *ast.ParenExpr:
		return exprTemplates(x.X, fn, depth+1)
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			var out []string
			for _, l := range exprTemplates(x.X, fn, depth+1) {
				for _, r := range exprTemplates(x.Y, fn, depth+1) {
					out = append(out, l+r)
				}
			}
			return out
		}
	case *ast.Ident:
		if vals := localValues(x.Name, fn, depth); len(vals) > 0 {
			return vals
		}
		return []string{"{" + x.Name + "}"}
	case *ast.SelectorExpr:
		return []string{"{" + x.Sel.Name + "}"}
	case *ast.CallExpr:
		if len(x.Args) > 0 {
			if id, ok := x.Args[0].(*ast.Ident); ok {
				return []string{"{" + id.Name + "}"}
			}
		}
		return []string{"{" + callName(x) + "}"}
	}
	return []string{"{expr}"}
}

func callName(c *ast.CallExpr) string {
	switch f := c.Fun.(type) {
	case *ast.SelectorExpr:
		return f.Sel.Name
	case *ast.Ident:
		return f.Name
	}
	return "call"
}

// localValues returns every template a local variable is given in fn: each
// `:=`/`=`/`var` value, plus each of those with every `+=` suffix appended.
func localValues(name string, fn *ast.FuncDecl, depth int) []string {
	var bases, suffixes []string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch st := n.(type) {
		case *ast.AssignStmt:
			if len(st.Lhs) != len(st.Rhs) {
				return true
			}
			for i, l := range st.Lhs {
				id, ok := l.(*ast.Ident)
				if !ok || id.Name != name {
					continue
				}
				vals := exprTemplates(st.Rhs[i], fn, depth+1)
				if st.Tok == token.ADD_ASSIGN {
					suffixes = append(suffixes, vals...)
				} else {
					bases = append(bases, vals...)
				}
			}
		case *ast.ValueSpec:
			for i, id := range st.Names {
				if id.Name == name && i < len(st.Values) {
					bases = append(bases, exprTemplates(st.Values[i], fn, depth+1)...)
				}
			}
		}
		return true
	})
	out := append([]string(nil), bases...)
	for _, b := range bases {
		for _, s := range suffixes {
			out = append(out, b+s)
		}
	}
	return uniqueSorted(out)
}
