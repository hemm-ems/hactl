package cmd

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// missWording is how a miss or an ambiguous reference used to be worded
// before D-389 gave them one shape: "area %q not found", "unknown log ID",
// "unknown config entry", "no such statistic", "device %q is ambiguous".
var missWording = regexp.MustCompile(`(?i)not found|\bno such [a-z ]+(:|%)|\bunknown [a-z ]*\b(id|entry)\b|\bis ambiguous\b`)

// TestEveryIdentifierMissUsesTheSharedShape holds D-389 over the source: no
// error this package builds words a miss or an ambiguity itself — only the
// constructors in objref.go do. The words are matched in the format string of
// every fmt.Errorf and errors.New outside objref.go, so a family that grows a
// sixth shape is red the day it is written.
func TestEveryIdentifierMissUsesTheSharedShape(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	scanned, calls := 0, 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "objref.go" {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		scanned++
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, _ := sel.X.(*ast.Ident)
			isErrorf := pkg != nil && pkg.Name == "fmt" && sel.Sel.Name == "Errorf"
			isNew := pkg != nil && pkg.Name == "errors" && sel.Sel.Name == "New"
			if !isErrorf && !isNew {
				return true
			}
			calls++
			text := literalText(call.Args[0])
			if m := missWording.FindString(text); m != "" {
				t.Errorf("%s: an error worded %q — a miss is built by objectResolution.notFound/refMiss and an ambiguity by ambiguousRef (D-389), so it has the one shape and the not_found/ambiguous class",
					fset.Position(call.Pos()), m)
			}
			return true
		})
	}
	if scanned < 60 || calls < 300 {
		t.Fatalf("scanned %d files and %d error constructions; the walk has stopped finding the package", scanned, calls)
	}
}

// literalText concatenates the string literals of a format argument
// ("a " + "b" included).
func literalText(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.BasicLit:
		if v.Kind == token.STRING {
			s, err := strconv.Unquote(v.Value)
			if err == nil {
				return s
			}
		}
	case *ast.BinaryExpr:
		return literalText(v.X) + literalText(v.Y)
	case *ast.ParenExpr:
		return literalText(v.X)
	}
	return ""
}

// TestIdentifierMissesAreClassedNotFound drives one miss per family through
// the real entry point under --json: each prints the error object with class
// `not_found` and the shared wording (D-389). Before, only the four objref
// families carried the class; every other family answered `failed`.
func TestIdentifierMissesAreClassedNotFound(t *testing.T) {
	fixture := buildContractFixture(t)
	for _, tc := range []struct {
		args []string
		noun string
	}{
		{[]string{"auto", "show", "no_such_automation"}, "automation"},
		{[]string{"device", "show", "no_such_device"}, "device"},
		{[]string{"config", "show", "no_such_entry"}, "config entry"},
		{[]string{"cc", "show", "no_such_component"}, "custom component"},
		{[]string{"log", "show", "log:zz"}, "log id"},
		{[]string{"trace", "show", "trc:zz"}, "trace id"},
		{[]string{"dash", "show", "no-such-dash"}, "dashboard"},
		{[]string{"area", "delete", "no_such_area"}, "area"},
		{[]string{"floor", "delete", "no_such_floor"}, "floor"},
		{[]string{"label", "delete", "no_such_label"}, "label"},
		{[]string{"ent", "set-label", "no_such.entity", "energy"}, "entity"},
		{[]string{"ent", "set-area", "light.kitchen", "no_such_area"}, "area"},
	} {
		t.Run(strings.Join(tc.args, "_"), func(t *testing.T) {
			args := append(append([]string{"hactl"}, tc.args...), "--dir", fixture.dir, "--json")
			var buf bytes.Buffer
			err := RunWithOutput(args, &buf)
			if err == nil {
				t.Fatalf("%v: a reference that names nothing succeeded:\n%s", tc.args, buf.String())
			}
			var obj errorObject
			if jerr := json.Unmarshal(buf.Bytes(), &obj); jerr != nil {
				t.Fatalf("%v: stdout is not the error object: %v\n%s", tc.args, jerr, buf.String())
			}
			if obj.Error != classNotFound {
				t.Errorf("%v: class %q, want %q — message: %s", tc.args, obj.Error, classNotFound, obj.Message)
			}
			if want := "no " + tc.noun + " matches "; !strings.Contains(obj.Message, want) {
				t.Errorf("%v: message %q does not have the shared shape %q", tc.args, obj.Message, want+`"<ref>"`)
			}
		})
	}
}

// TestRegistryMissOffersTheNearSpelling: a registry family's miss names the
// close candidates, as the objref families' always did (D-389).
func TestRegistryMissOffersTheNearSpelling(t *testing.T) {
	err := registryResolution("area", "area", "wohnzimer", 2, func(i int) (string, string) {
		return []string{"wohnzimmer", "kueche"}[i], []string{"Wohnzimmer", "Küche"}[i]
	}).notFound(nil)
	if errorClass(err) != classNotFound {
		t.Errorf("class %q, want %q", errorClass(err), classNotFound)
	}
	for _, want := range []string{`no area matches "wohnzimer"`, "did you mean wohnzimmer", "list them with: hactl area ls"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("miss %q lacks %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "kueche") {
		t.Errorf("miss %q offers a candidate that is not close", err)
	}
}

// TestAmbiguousReferenceIsClassedAmbiguous: a device reference that matches two
// devices is refused with the shared ambiguity shape and the `ambiguous` class,
// not `failed` (D-389).
func TestAmbiguousReferenceIsClassedAmbiguous(t *testing.T) {
	_, err := resolveDevice([]haapi.DeviceRegistryEntry{
		{ID: "d1", Name: "Lamp Left"}, {ID: "d2", Name: "Lamp Right"},
	}, "lamp")
	if err == nil {
		t.Fatal("a reference naming two devices resolved")
	}
	if errorClass(err) != classAmbiguous {
		t.Errorf("class %q, want %q — %v", errorClass(err), classAmbiguous, err)
	}
	if !strings.Contains(err.Error(), `"lamp" names 2 devices:`) || !strings.Contains(err.Error(), "none was picked") {
		t.Errorf("ambiguity %q lacks the shared shape", err)
	}
}
