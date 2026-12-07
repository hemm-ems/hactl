package surfaceaudit

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"io"
	"sort"
	"strings"
)

// ---------------------------------------------------------------------------
// Effective-area surface (H-8, D-392)
// ---------------------------------------------------------------------------

// RegistryPackage is the one package that may compute an entity's effective
// area: internal/registry, whose Index.EffectiveAreaID is H-8's single
// implementation.
const RegistryPackage = "internal/registry"

// EffectiveAreaSurface is every function in the module's non-test sources
// that touches the AreaID of an entity registry row and the AreaID of a device
// registry row.
//
// Rule (INVARIANTS.md H-8): an entity's effective area is its own area, else
// its device's, and it is computed in one place — registry.Index (D-392). The
// review of 2026-12-06 counted four hand-written copies of that rule (cmd's
// two registry contexts, the enforcement's where: answerer, policy lint's);
// building this surface found a fifth, the registry-reach check's
// containersOf. Each agreed with the others, and nothing tied them together:
// the next copy would have been written the way those were, by somebody
// reading an entity's area and then its device's.
//
// The extractor finds that shape rather than a name. A row is classified by
// its fields, not its package, so a redeclared row type — policy's own
// RegistryEntity/RegistryDevice, before this surface — is seen as what it is:
// an entity row has `AreaID` and `DeviceID`; a device row has `ID` and
// `AreaID` and no `DeviceID` (an area row has neither `ID` nor `DeviceID`).
// A function whose body, closures included, selects `AreaID` on both kinds is
// a site, keyed `<file>:<function>`.
//
// Inside RegistryPackage a site is the implementation and is proven by its
// table test. Anywhere else it cannot be proven (RefuseProven): the only
// disposition left is `exempt:`, whose reason must say why the function is
// not computing an effective area — an area delete clearing each row's own
// field, a deliberate superset of a registry function's answer. A new copy of
// the rule is therefore red the day it is written, and the way to green is to
// call the index.
//
// An exemption is a judgment of one function's code, so the key of a site
// outside RegistryPackage carries a digest of that code: `<file>:<function>@`
// and eight hex digits of the SHA-256 of its signature's and body's syntax
// tree (comments and layout do not count). A change to an exempt
// function's code makes its row stale and the function unclassified again, so
// a copy of the rule written INTO an exempt function is red too, and the
// exemption is re-read before it is renewed.
//
// Known limits (D-393): the shape is "one function selects AreaID on both
// kinds of typed row", so a copy is invisible when it is split across
// functions (the entity's area read in one, the device's in a helper — two
// half-sites, no site), or when it reads untyped data (map[string]any,
// gjson-style paths, raw JSON) instead of row structs.
func EffectiveAreaSurface(root string) (Surface, error) {
	files, _, err := loadTypedFiles(root)
	if err != nil {
		return Surface{}, err
	}
	type hit struct {
		site           Site
		decl           ast.Decl
		entity, device []string
	}
	byKey := map[string]*hit{}
	for _, tf := range files {
		ast.Inspect(tf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "AreaID" {
				return true
			}
			s := tf.pkg.TypesInfo.Selections[sel]
			if s == nil || s.Kind() != types.FieldVal {
				return true
			}
			kind := registryRowKind(fieldOwner(s))
			if kind == "" {
				return true
			}
			fn := enclosingFunc(tf.file, sel.Pos())
			if fn == "" {
				fn = "(var initializer)"
			}
			key := tf.rel + ":" + fn
			line := tf.pkg.Fset.Position(sel.Pos()).Line
			h := byKey[key]
			if h == nil {
				h = &hit{site: Site{Key: key, File: tf.rel, Line: line}, decl: enclosingDecl(tf.file, sel.Pos())}
				byKey[key] = h
			}
			what := fmt.Sprintf("%s.AreaID at line %d", shortTypeString(fieldOwner(s)), line)
			if kind == "entity" {
				h.entity = append(h.entity, what)
			} else {
				h.device = append(h.device, what)
			}
			return true
		})
	}

	s := Surface{
		Name: "effectivearea",
		Rule: "an entity's effective area — its own, else its device's — is computed only by registry.Index.EffectiveAreaID (H-8, D-392)",
	}
	keys := make([]string, 0, len(byKey))
	for k, h := range byKey {
		if len(h.entity) > 0 && len(h.device) > 0 {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		h := byKey[k]
		h.site.Note = "entity row " + strings.Join(h.entity, ", ") + "; device row " + strings.Join(h.device, ", ")
		if !strings.HasPrefix(h.site.File, RegistryPackage+"/") {
			h.site.Key += "@" + declDigest(h.decl)
			h.site.RefuseProven = "a function outside " + RegistryPackage + " reading both an entity's and a device's area is a second copy of H-8 — call registry.Index.EffectiveAreaID, or exempt it with why it computes something else"
		}
		s.Sites = append(s.Sites, h.site)
	}
	return s, nil
}

// enclosingDecl is the top-level declaration of f holding pos.
func enclosingDecl(f *ast.File, pos token.Pos) ast.Decl {
	for _, d := range f.Decls {
		if d.Pos() <= pos && pos <= d.End() {
			return d
		}
	}
	return nil
}

// declDigest is eight hex digits of the SHA-256 of a declaration's code: the
// syntax tree of a function's receiver, signature and body (its doc comment,
// the comments inside it and its layout are not part of the tree walked),
// any other declaration whole — every node's kind, every identifier, literal
// and operator, in order.
func declDigest(d ast.Decl) string {
	var parts []ast.Node
	switch d := d.(type) {
	case *ast.FuncDecl:
		if d.Recv != nil {
			parts = append(parts, d.Recv)
		}
		parts = append(parts, d.Type, d.Body)
	case nil:
		return "00000000"
	default:
		parts = append(parts, d)
	}
	h := sha256.New()
	for _, part := range parts {
		ast.Inspect(part, func(n ast.Node) bool {
			switch n := n.(type) {
			case nil:
				_, _ = io.WriteString(h, ")")
				return false
			case *ast.CommentGroup, *ast.Comment:
				return false
			case *ast.Ident:
				_, _ = fmt.Fprintf(h, "(id %s", n.Name)
			case *ast.BasicLit:
				_, _ = fmt.Fprintf(h, "(lit %s", n.Value)
			case *ast.BinaryExpr:
				_, _ = fmt.Fprintf(h, "(bin %s", n.Op)
			case *ast.UnaryExpr:
				_, _ = fmt.Fprintf(h, "(un %s", n.Op)
			case *ast.AssignStmt:
				_, _ = fmt.Fprintf(h, "(as %s", n.Tok)
			case *ast.IncDecStmt:
				_, _ = fmt.Fprintf(h, "(incdec %s", n.Tok)
			case *ast.BranchStmt:
				_, _ = fmt.Fprintf(h, "(br %s", n.Tok)
			case *ast.RangeStmt:
				_, _ = fmt.Fprintf(h, "(range %s", n.Tok)
			case *ast.GenDecl:
				_, _ = fmt.Fprintf(h, "(gen %s", n.Tok)
			default:
				_, _ = fmt.Fprintf(h, "(%T", n)
			}
			return true
		})
	}
	return hex.EncodeToString(h.Sum(nil))[:8]
}

// fieldOwner is the struct type that declares the field a selection reaches,
// through any embedded fields on the way.
func fieldOwner(s *types.Selection) types.Type {
	t := derefType(s.Recv())
	idx := s.Index()
	for _, i := range idx[:len(idx)-1] {
		st, ok := t.Underlying().(*types.Struct)
		if !ok {
			return t
		}
		t = derefType(st.Field(i).Type())
	}
	return t
}

func derefType(t types.Type) types.Type {
	for {
		p, ok := t.Underlying().(*types.Pointer)
		if !ok {
			return t
		}
		t = p.Elem()
	}
}

// registryRowKind classifies a struct by its fields: "entity" for one with
// AreaID and DeviceID, "device" for one with ID and AreaID and no DeviceID,
// "" for anything else (an area row has AreaID alone among the three).
func registryRowKind(t types.Type) string {
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return ""
	}
	has := map[string]bool{}
	for f := range st.Fields() {
		has[f.Name()] = true
	}
	switch {
	case has["AreaID"] && has["DeviceID"]:
		return "entity"
	case has["AreaID"] && has["ID"]:
		return "device"
	}
	return ""
}
