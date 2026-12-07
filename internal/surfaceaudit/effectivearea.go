package surfaceaudit

import (
	"fmt"
	"go/ast"
	"go/types"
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
// Known limit: a computation split across two functions — the entity's area
// read in one, the device's in a helper — is two half-sites and no site.
func EffectiveAreaSurface(root string) (Surface, error) {
	files, _, err := loadTypedFiles(root)
	if err != nil {
		return Surface{}, err
	}
	type hit struct {
		site           Site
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
				h = &hit{site: Site{Key: key, File: tf.rel, Line: line}}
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
			h.site.RefuseProven = "a function outside " + RegistryPackage + " reading both an entity's and a device's area is a second copy of H-8 — call registry.Index.EffectiveAreaID, or exempt it with why it computes something else"
		}
		s.Sites = append(s.Sites, h.site)
	}
	return s, nil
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
