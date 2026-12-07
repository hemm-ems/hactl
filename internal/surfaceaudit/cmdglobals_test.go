package surfaceaudit_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/surfaceaudit"
)

// TestCmdGlobalsSurfaceIsClosed — D-391 (review 2026-12-06, lane A R17):
// every package variable of internal/cmd that something writes after init is
// a row of dev/surfaces/cmdglobals.manifest, and the ceiling is their count.
// They are the state two invocations in one process share — why the MCP
// server still serializes its tool calls — so the number only goes down: a
// new one is unclassified, one moved onto the Session leaves a stale row.
func TestCmdGlobalsSurfaceIsClosed(t *testing.T) {
	s, err := surfaceaudit.CmdGlobalsSurface(repoRoot(t))
	runGate(t, s, err)
}

// TestPackageGlobalsSurfaceSeesEveryWrite — each spelling of a write puts its
// variable on the surface, and only those: a table written in init, a
// variable nothing writes and a local are not on it; a flag variable bound in
// init (its address taken) is.
func TestPackageGlobalsSurfaceSeesEveryWrite(t *testing.T) {
	root := writeModule(t, map[string]string{
		"internal/cmd/cmd.go": `package cmd

import (
	"regexp"
	"sync"
)

var (
	table    = map[string]int{}
	pattern  = regexp.MustCompile("x")
	readOnly = 3
	assigned int
	counter  int
	field    struct{ n int }
	indexed  = map[string]bool{}
	deleted  = map[string]bool{}
	ptr      *struct{ n int }
	bound    string
	mu       sync.Mutex
	ranged   string
	closure  = func() { closed = true }
	closed   bool
)

func init() {
	table["a"] = 1 // building a table at init is not a write after it
	bind(&bound)   // a flag binding: cobra writes it on every parse
}

func bind(*string) {}

func run() {
	assigned = 1
	counter++
	field.n = 2
	indexed["k"] = true
	delete(deleted, "k")
	ptr.n = 3
	mu.Lock()
	defer mu.Unlock()
	for _, ranged = range []string{"a"} {
	}
	local := 1
	local++
	_ = pattern.MatchString("x")
	_ = readOnly + table["a"]
	closure()
}
`,
	})
	s, err := surfaceaudit.PackageGlobalsSurface(root, "internal/cmd", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(s.Sites))
	for _, site := range s.Sites {
		got = append(got, strings.TrimPrefix(site.Key, "internal/cmd/cmd.go:"))
		if site.RefuseProven == "" {
			t.Errorf("%s: a write site that accepts a proven: row", site.Key)
		}
	}
	want := []string{"assigned", "bound", "closed", "counter", "deleted", "field", "indexed", "mu", "ptr", "ranged"}
	if !slices.Equal(got, want) {
		t.Errorf("surface = %q\nwant      %q", got, want)
	}
}
