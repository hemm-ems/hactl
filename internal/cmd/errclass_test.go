package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
	"github.com/hemm-ems/hactl/internal/resolve"
)

// manualExitSection is the `## Exit codes` section of docs/manual.md.
func manualExitSection(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(surfaceRepoRoot(t), "docs", "manual.md"))
	if err != nil {
		t.Fatalf("reading the manual: %v", err)
	}
	s := string(raw)
	i := strings.Index(s, "\n## Exit codes\n")
	if i < 0 {
		t.Fatal("docs/manual.md has no `## Exit codes` section — the table this gate holds to the code is gone")
	}
	s = s[i+1:]
	if j := strings.Index(s[1:], "\n## "); j >= 0 {
		s = s[:j+1]
	}
	return s
}

// manualTableKeys returns the first-column backticked keys of the table whose
// header's first cell is header.
func manualTableKeys(t *testing.T, section, header string) []string {
	t.Helper()
	row := regexp.MustCompile("^\\| `([^`]+)` \\|")
	var keys []string
	in := false
	for line := range strings.SplitSeq(section, "\n") {
		switch {
		case strings.HasPrefix(line, "| "+header+" |"):
			in = true
		case in && strings.HasPrefix(line, "|"):
			if m := row.FindStringSubmatch(line); m != nil {
				keys = append(keys, m[1])
			}
		case in:
			return keys
		}
	}
	if len(keys) == 0 {
		t.Fatalf("no rows read from the manual's %q table — the parse has stopped matching", header)
	}
	return keys
}

// TestExitCodeTableMatchesTheCode is D-383's "one table, held to the code".
//
// hactl's exit codes are what main makes of an error: 0 for none, the error's
// ExitCode() when it has one, otherwise 1. So the set of codes the binary can
// exit with is {0, 1} plus every literal any ExitCode method in the module
// returns — read here from the source, not from a list. The manual's table and
// that set are one set: a new code without a row fails, and a row without a
// code is a promise nothing keeps.
func TestExitCodeTableMatchesTheCode(t *testing.T) {
	root := surfaceRepoRoot(t)

	mainSrc, err := os.ReadFile(filepath.Join(root, "cmd", "hactl", "main.go")) //nolint:gosec // the repository's own entry point
	if err != nil {
		t.Fatalf("reading main.go: %v", err)
	}
	if !strings.Contains(string(mainSrc), "code := 1") || !strings.Contains(string(mainSrc), "ec.ExitCode()") {
		t.Fatal("cmd/hactl/main.go no longer maps an error to 1 or to its ExitCode() — this gate's model of the exit code is stale")
	}
	code := map[string][]string{"0": {"main: no error"}, "1": {"main: an error without ExitCode()"}}

	exitCodeLiterals(t, root, code)

	documented := map[string]bool{}
	for _, k := range manualTableKeys(t, manualExitSection(t), "Code") {
		documented[k] = true
		if _, ok := code[k]; !ok {
			t.Errorf("the manual's exit-code table has a row for %s, which nothing returns", k)
		}
	}
	codes := make([]string, 0, len(code))
	for k := range code {
		codes = append(codes, k)
	}
	sort.Strings(codes)
	for _, k := range codes {
		if !documented[k] {
			t.Errorf("exit code %s is returned (%s) and the manual's table has no row for it", k, strings.Join(code[k], ", "))
		}
	}
}

// exitCodeLiterals adds, for every ExitCode method in the module's non-test
// sources, each literal it returns and where.
func exitCodeLiterals(t *testing.T, root string, code map[string][]string) {
	t.Helper()
	fset := token.NewFileSet()
	var methods int
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "testdata", "vendor", "node_modules", "_wt":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return perr
		}
		rel := strings.TrimPrefix(path, root+"/")
		if f.Name.Name != "main" {
			assertNoProcessExit(t, fset, rel, f)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Name.Name != "ExitCode" || fn.Body == nil {
				continue
			}
			methods++
			exitCodeReturns(t, fmt.Sprintf("%s:%d", rel, fset.Position(fn.Pos()).Line), fn.Body, code)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walking the module: %v", walkErr)
	}
	if methods < 5 {
		t.Fatalf("only %d ExitCode methods found — the walk has stopped matching", methods)
	}
}

// exitCodeReturns adds each integer literal an ExitCode body returns, and
// fails for any return that is not one (a computed code, a bare return).
func exitCodeReturns(t *testing.T, where string, body *ast.BlockStmt, code map[string][]string) {
	t.Helper()
	ast.Inspect(body, func(n ast.Node) bool {
		ret, ok := n.(*ast.ReturnStmt)
		if !ok {
			return true
		}
		var lit *ast.BasicLit
		if len(ret.Results) == 1 {
			lit, _ = ret.Results[0].(*ast.BasicLit)
		}
		if lit == nil || lit.Kind != token.INT {
			t.Errorf("%s: ExitCode returns something other than an integer literal — "+
				"the exit-code table cannot be held to a computed code", where)
			return true
		}
		code[lit.Value] = append(code[lit.Value], where)
		return true
	})
}

// assertNoProcessExit fails for a call that ends the process from a library
// package — os.Exit, or log.Fatal*, which calls it. The exit-code table is
// held to the ExitCode literals and to main's one os.Exit; a package that
// exits on its own would bypass both (#285 review).
func assertNoProcessExit(t *testing.T, fset *token.FileSet, rel string, f *ast.File) {
	t.Helper()
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		if (pkg.Name == "os" && sel.Sel.Name == "Exit") || (pkg.Name == "log" && strings.HasPrefix(sel.Sel.Name, "Fatal")) {
			t.Errorf("%s:%d: %s.%s outside a main package — only cmd/hactl's main sets the exit code (from ExitCode)",
				rel, fset.Position(call.Pos()).Line, pkg.Name, sel.Sel.Name)
		}
		return true
	})
}

// TestErrorClassTableMatchesTheCode holds the manual's class table and
// errorClasses to one set, in both directions.
func TestErrorClassTableMatchesTheCode(t *testing.T) {
	documented := manualTableKeys(t, manualExitSection(t), "`error`")
	if strings.Join(documented, ",") != strings.Join(errorClasses, ",") {
		t.Errorf("the manual's class table lists %v; errorClasses is %v — one set, in one order", documented, errorClasses)
	}
}

// TestErrorClassOfEachKind pins errorClass on a representative of each kind
// of failure, and requires every class to have one — so a class nothing can
// produce, or a kind that silently falls through to `failed`, is red.
func TestErrorClassOfEachKind(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&flagContractError{"unknown flag: --bogus"}, classUsage},
		{&positionalError{msg: "ent ls takes no arguments"}, classUsage},
		{errors.New(`unknown command "ento" for "hactl"`), classUsage},
		{errors.New(`required flag(s) "file" not set`), classUsage},
		{&config.ConfigNotFoundError{}, classConfigMissing},
		{fmt.Errorf("auto show: %w", resolve.Resolution{Kind: resolve.AutomationKind, Ref: "x"}.NotFound(nil)), classNotFound},
		{fmt.Errorf("device show: %w", ambiguousRef("device", "lamp", []string{"Lamp A (d1)", "Lamp B (d2)"})), classAmbiguous},
		{&haapi.AuthError{Message: "invalid token"}, classAuth},
		{fmt.Errorf("fetching: %w", &haapi.HTTPStatusError{Method: "GET", Path: "/api/config", Status: http.StatusUnauthorized}), classAuth},
		{&companion.DiscoveryError{Reason: companion.ReasonAddonMissing}, classCompanionMissing},
		{fmt.Errorf("fetching: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}), classUnreachable},
		{fmt.Errorf("fetching: %w", context.DeadlineExceeded), classUnreachable},
		{&haapi.RedirectError{Configured: "http://a", Redirect: "http://b"}, classUnreachable},
		{fmt.Errorf("fetching: %w", &haapi.HTTPStatusError{Method: "GET", Path: "/api/x", Status: http.StatusInternalServerError}), classFailed},
		{errors.New("anything else"), classFailed},
		{&enforce.DeniedError{}, enforce.ClassDenied},
		{fmt.Errorf("policy: %w", &enforce.BrokenError{}), enforce.ClassBroken},
		{&enforce.MissingError{File: "policy.yaml", Why: "absent"}, enforce.ClassMissing},
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		if got := errorClass(tc.err); got != tc.want {
			t.Errorf("errorClass(%T %q) = %q, want %q", tc.err, tc.err, got, tc.want)
		}
		seen[tc.want] = true
	}
	for _, c := range errorClasses {
		if !seen[c] {
			t.Errorf("class %q has no representative here — a class nothing is shown to produce is not a class", c)
		}
	}
}

// TestJSONFailureCarriesAMachineClass drives the real entry point: a --json
// caller whose command fails before answering gets one object on stdout,
// with the class, the stderr message and the unchanged exit code (D-383).
func TestJSONFailureCarriesAMachineClass(t *testing.T) {
	fixture := buildContractFixture(t)

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	deadDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(deadDir, ".env"), []byte("HA_URL="+deadURL+"\nHA_TOKEN=tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := t.TempDir()

	for _, tc := range []struct {
		name  string
		args  []string
		class string
		exit  int
	}{
		{"unknown flag", []string{"--dir", fixture.dir, "--json", "ent", "ls", "--bogus"}, classUsage, 1},
		{"flag value pflag cannot parse", []string{"--dir", fixture.dir, "ent", "ls", "--top", "x", "--json"}, classUsage, 1},
		// pflag stops at the unknown flag before it parses --json: the word on
		// the command line is what says the caller asked for structure.
		{"unknown flag ahead of --json", []string{"--dir", fixture.dir, "ent", "ls", "--bogus", "--json"}, classUsage, 1},
		{"unknown command", []string{"--json", "ento", "ls"}, classUsage, 1},
		{"--top where there is no table", []string{"--dir", fixture.dir, "version", "--top", "5", "--json"}, classUsage, 1},
		// A flag value the command itself refuses is the same mistake as one
		// pflag refuses (#285 review): usage, not failed.
		{"a --since the command cannot read", []string{"--dir", fixture.dir, "ent", "hist", "light.kitchen", "--since", "bogus", "--json"}, classUsage, 1},
		{"two output formats", []string{"--dir", fixture.dir, "dash", "show", "lovelace", "--raw", "--yaml", "--json"}, classUsage, 1},
		{"no instance", []string{"--dir", empty, "ent", "ls", "--json"}, classConfigMissing, 2},
		{"a reference that names nothing", []string{"--dir", fixture.dir, "auto", "show", "zz_no_such_automation", "--json"}, classNotFound, 1},
		{"nothing answers", []string{"--dir", deadDir, "--timeout", "2s", "health", "--json"}, classUnreachable, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runArgs(t, append([]string{"hactl"}, tc.args...))
			if err == nil {
				t.Fatalf("hactl %v succeeded; the case needs a failure", tc.args)
			}
			if got := cliExitCode(err); got != tc.exit {
				t.Errorf("exit %d, want %d (the class is additive; the code is unchanged)", got, tc.exit)
			}
			var obj errorObject
			if jerr := json.Unmarshal([]byte(out), &obj); jerr != nil {
				t.Fatalf("stdout is not one JSON object: %v\n%q", jerr, out)
			}
			if obj.OK || obj.Error != tc.class || obj.Message != err.Error() {
				t.Errorf("object = %+v, want ok=false error=%q message=%q", obj, tc.class, err.Error())
			}
		})
	}

	// The controls. A text-mode failure keeps stdout empty, as the manual's
	// "bad input is refused" has always said; and --json=false asks for
	// nothing, wherever it sits on the line.
	for _, args := range [][]string{
		{"--dir", fixture.dir, "ent", "ls", "--bogus"},
		{"--dir", fixture.dir, "ent", "ls", "--bogus", "--json=false"},
		{"--dir", empty, "ent", "ls"},
		// --json swallowed as --pattern's value is no request for JSON: the
		// parsed flag is what decides, not the word (#285 review).
		{"--dir", deadDir, "--timeout", "2s", "ent", "ls", "--pattern", "--json"},
	} {
		out, err := runArgs(t, append([]string{"hactl"}, args...))
		if err == nil || out != "" {
			t.Errorf("hactl %v: err %v, stdout %q — want a failure with nothing on stdout", args, err, out)
		}
	}
}

// TestJSONRequestedReadsTheCommandLineAsPflagWould covers the raw scan that
// answers a refusal pflag issued before it reached --json.
func TestJSONRequestedReadsTheCommandLineAsPflagWould(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"ent", "ls", "--json"}, true},
		{[]string{"--json", "ent", "ls"}, true},
		{[]string{"ent", "ls", "--json=true"}, true},
		{[]string{"ent", "ls", "--json=false"}, false},
		{[]string{"ent", "ls", "--json", "--json=false"}, false},
		{[]string{"ent", "ls", "--json=false", "--json"}, true},
		{[]string{"tpl", "eval", "--", "--json"}, false},
		{[]string{"ent", "ls"}, false},
	} {
		if got := jsonRequested(tc.args); got != tc.want {
			t.Errorf("jsonRequested(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// isRefusalStdout reports whether out is what a refusal may print: nothing in
// text mode, and under --json only the machine class (D-383) — one object of
// exactly ok/error/message, never a verdict or data.
func isRefusalStdout(out string, args []string) bool {
	if !slices.Contains(args, "--json") {
		return out == ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(out), &m) != nil || len(m) != 3 {
		return false
	}
	ok, isBool := m["ok"].(bool)
	_, hasErr := m["error"].(string)
	_, hasMsg := m["message"].(string)
	return isBool && !ok && hasErr && hasMsg
}
