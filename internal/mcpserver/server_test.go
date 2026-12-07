package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hemm-ems/hactl/docs"
	"github.com/hemm-ems/hactl/internal/manual"
)

// fakeResolver resolves the leading non-flag tokens against a static tree,
// mimicking cmd.ResolveMCP closely enough for handler tests.
// fakeClasses is the fake tree's MCP classes; the real ones are derived from
// the cobra tree by cmd.ResolveMCP (D-364).
var fakeClasses = map[string]Class{
	"hactl":          ClassGroup,
	"hactl ent":      ClassGroup,
	"hactl svc":      ClassGroup,
	"hactl ent ls":   ClassRead,
	"hactl ent show": ClassRead,
	"hactl svc call": ClassWrite,
	"hactl setup":    ClassNever,
	"hactl version":  ClassRead,
	"hactl rtfm":     ClassRead,
}

func fakeResolver(args []string) (Command, error) {
	known := map[string]bool{
		"hactl ent ls":   true,
		"hactl ent show": true,
		"hactl svc call": true,
		"hactl setup":    true,
		"hactl version":  true,
		"hactl rtfm":     true,
	}
	path := "hactl"
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if a == "--dir" {
			continue
		}
		if known[path+" "+a] || a == "ent" || a == "svc" {
			path += " " + a
		}
	}
	return Command{Path: path, Class: fakeClasses[path]}, nil
}

func callTool(t *testing.T, opts Options, command string) *mcp.CallToolResult {
	t.Helper()
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	srv := NewServer(opts)
	srvSession, err := srv.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = srvSession.Wait() }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "hactl",
		Arguments: map[string]any{"command": command},
	})
	if err != nil {
		t.Fatalf("CallTool(%q): %v", command, err)
	}
	return res
}

func textOf(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}

func TestToolHandlerRunsCommand(t *testing.T) {
	var gotArgs []string
	opts := Options{
		Runner: func(_ context.Context, args []string, w io.Writer) error {
			gotArgs = args
			_, _ = fmt.Fprint(w, "id state\nlight.x on\n")
			return nil
		},
		Resolve: fakeResolver,
	}
	res := callTool(t, opts, "ent ls --domain light")
	if res.IsError {
		t.Fatalf("unexpected error result: %s", textOf(t, res))
	}
	want := []string{"hactl", "ent", "ls", "--domain", "light"}
	if strings.Join(gotArgs, " ") != strings.Join(want, " ") {
		t.Errorf("runner args = %v, want %v", gotArgs, want)
	}
	if got := textOf(t, res); !strings.Contains(got, "light.x") {
		t.Errorf("result content = %q, want command output", got)
	}
}

func TestToolHandlerStripsLeadingHactl(t *testing.T) {
	var gotArgs []string
	opts := Options{
		Runner: func(_ context.Context, args []string, w io.Writer) error {
			gotArgs = args
			return nil
		},
		Resolve: fakeResolver,
	}
	_ = callTool(t, opts, "hactl ent ls")
	if strings.Join(gotArgs, " ") != "hactl ent ls" {
		t.Errorf("runner args = %v, want [hactl ent ls]", gotArgs)
	}
}

func TestToolHandlerPreservesQuotedArgs(t *testing.T) {
	var gotArgs []string
	opts := Options{
		Runner: func(_ context.Context, args []string, w io.Writer) error {
			gotArgs = args
			return nil
		},
		Resolve:     fakeResolver,
		AllowWrites: true,
	}
	_ = callTool(t, opts, `svc call light.turn_on --data '{"entity_id": "light.x"}'`)
	want := `{"entity_id": "light.x"}`
	if len(gotArgs) == 0 || gotArgs[len(gotArgs)-1] != want {
		t.Errorf("runner args = %#v, want last arg %q", gotArgs, want)
	}
}

func TestToolHandlerInjectsPinnedDir(t *testing.T) {
	var gotArgs []string
	runner := func(_ context.Context, args []string, w io.Writer) error {
		gotArgs = args
		return nil
	}

	opts := Options{Runner: runner, Resolve: fakeResolver, Dir: "/tmp/instance"}
	_ = callTool(t, opts, "ent ls")
	if strings.Join(gotArgs, " ") != "hactl --dir /tmp/instance ent ls" {
		t.Errorf("pinned dir not injected: %v", gotArgs)
	}

	// D-64: a --dir naming another directory is refused and nothing runs;
	// one naming the pinned directory itself runs as given.
	for _, cmd := range []string{"--dir /other ent ls", "ent ls --dir=/other", "ent ls --dir /tmp/instance --dir /other", "tpl eval -- --dir /other", "ent ls --dir"} {
		gotArgs = nil
		res := callTool(t, opts, cmd)
		if !res.IsError || gotArgs != nil || !strings.Contains(textOf(t, res), "pinned") {
			t.Errorf("%q: IsError=%v runner args %v — a pinned server must refuse another --dir", cmd, res.IsError, gotArgs)
		}
	}
	for _, cmd := range []string{"--dir /tmp/instance ent ls", "ent ls --dir=/tmp/instance/", "tpl eval -- --dir /tmp/instance"} {
		gotArgs = nil
		if res := callTool(t, opts, cmd); res.IsError || gotArgs == nil {
			t.Errorf("%q: IsError=%v args %v, want it to run", cmd, res.IsError, gotArgs)
		}
	}
}

func TestToolHandlerBlocksWritesReadOnly(t *testing.T) {
	called := false
	opts := Options{
		Runner: func(_ context.Context, args []string, w io.Writer) error {
			called = true
			return nil
		},
		Resolve: fakeResolver,
	}
	res := callTool(t, opts, "svc call light.turn_on")
	if !res.IsError {
		t.Fatal("expected IsError result for blocked write")
	}
	if called {
		t.Error("runner must not be called for a blocked command")
	}
	if got := textOf(t, res); !strings.Contains(got, "--allow-writes") {
		t.Errorf("block message should teach the fix, got %q", got)
	}
}

func TestToolHandlerSurfacesRunnerError(t *testing.T) {
	opts := Options{
		Runner: func(_ context.Context, args []string, w io.Writer) error {
			_, _ = fmt.Fprint(w, "partial output")
			return errors.New("no .env found")
		},
		Resolve: fakeResolver,
	}
	res := callTool(t, opts, "ent ls")
	if !res.IsError {
		t.Fatal("expected IsError result for runner error")
	}
	got := textOf(t, res)
	if !strings.Contains(got, "partial output") || !strings.Contains(got, "no .env found") {
		t.Errorf("result should keep partial output and the error, got %q", got)
	}
}

func TestToolHandlerRejectsBadQuoting(t *testing.T) {
	opts := Options{Runner: nil, Resolve: fakeResolver}
	res := callTool(t, opts, `ent ls --pattern 'unterminated`)
	if !res.IsError {
		t.Fatal("expected IsError result for unparseable command")
	}
}

func TestToolDescriptionReflectsMode(t *testing.T) {
	ro := toolDescription(Options{})
	if !strings.Contains(ro, "READ-ONLY") || !strings.Contains(ro, "--allow-writes") {
		t.Errorf("read-only description should state the mode and the flag, got %q", ro)
	}
	rw := toolDescription(Options{AllowWrites: true})
	if !strings.Contains(rw, "ENABLED") {
		t.Errorf("writes-enabled description should say so, got %q", rw)
	}
	pinned := toolDescription(Options{Dir: "/tmp/x"})
	if !strings.Contains(pinned, "/tmp/x") {
		t.Errorf("pinned description should name the instance dir, got %q", pinned)
	}
}

// newSession connects a client to a fresh server and returns a CallTool
// helper bound to that single session, for tests that need call sequencing.
func newSession(t *testing.T, opts Options) func(command string) *mcp.CallToolResult {
	t.Helper()
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	srv := NewServer(opts)
	srvSession, err := srv.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = srvSession.Wait() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return func(command string) *mcp.CallToolResult {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "hactl",
			Arguments: map[string]any{"command": command},
		})
		if err != nil {
			t.Fatalf("CallTool(%q): %v", command, err)
		}
		return res
	}
}

const injectMarker = "[hactl manual core"

// TestCoreInjectedAfterTheAnswerOnFirstResultOnly is D-363/D-377: the first
// result carries the manual's core — not the whole manual — and the answer
// comes first. The whole manual used to be prepended (311 KB measured, review
// G), so a client that caps tool output cut the answer, which came last.
func TestCoreInjectedAfterTheAnswerOnFirstResultOnly(t *testing.T) {
	const answer = "id state\nlight.x on\n"
	call := newSession(t, Options{
		Runner: func(_ context.Context, _ []string, w io.Writer) error {
			_, _ = fmt.Fprint(w, answer)
			return nil
		},
		Resolve: fakeResolver,
	})

	first := textOf(t, call("ent ls"))
	if !strings.HasPrefix(first, answer) {
		t.Errorf("the first result must begin with the command's answer, got %.200q", first)
	}
	if !strings.Contains(first, injectMarker) || !strings.Contains(first, manual.CoreText()) {
		t.Errorf("the first result must carry the manual's core after the answer, got %.200q", first)
	}
	if strings.Contains(first, "## MCP server") || len(first) > len(answer)+len(manual.MCPCoreNote)+len(manual.CoreText())+16 {
		t.Errorf("the first result carries more than the core (%d bytes)", len(first))
	}

	second := textOf(t, call("ent ls"))
	if second != answer {
		t.Errorf("the second result must be the answer alone, got %.200q", second)
	}
}

// rtfm prints manual text itself, so a first call that printed the core is
// the delivery — but only one that did: the proof is the core in its output,
// never the flags on its line (review of #280). An rtfm that failed, printed
// its help, was capped or printed only a family leaves the core to follow its
// answer, and every case counts as delivered afterwards.
func TestManualNotDoubledWhenRtfmIsFirst(t *testing.T) {
	familyText, _ := manual.FamilyText("auto", nil)
	answers := map[string]struct {
		out string
		err error
	}{
		"rtfm":                        {out: docs.Manual},
		"rtfm --core":                 {out: manual.CoreText()},
		"rtfm --core --family auto":   {out: manual.CoreText() + "\n\n" + familyText},
		"rtfm --help":                 {out: "Print the full hactl manual\n\nUsage:\n  hactl rtfm [flags]\n"},
		"rtfm --bogus":                {err: errors.New("unknown flag: --bogus")},
		"rtfm --core --family nosuch": {err: errors.New("unknown family \"nosuch\"")},
		"rtfm --tokensmax 50":         {out: docs.Manual[:200] + "\n…truncated"},
		"rtfm --core --tokensmax 100": {out: manual.CoreText()[:400] + "\n…truncated"},
		"rtfm --family auto":          {out: familyText},
		"rtfm --families":             {out: "auto cache companion …"},
		"rtfm --skill policy-setup":   {out: "# policy setup skill"},
	}
	newRtfmSession := func() func(string) *mcp.CallToolResult {
		return newSession(t, Options{
			Runner: func(_ context.Context, args []string, w io.Writer) error {
				a, ok := answers[strings.Join(args[1:], " ")]
				if !ok {
					_, _ = fmt.Fprint(w, "plain output")
					return nil
				}
				_, _ = fmt.Fprint(w, a.out)
				return a.err
			},
			Resolve: fakeResolver,
		})
	}
	for line, a := range answers {
		call := newRtfmSession()
		first := textOf(t, call(line))
		printedCore := a.err == nil && (strings.Contains(a.out, manual.CoreText()) || strings.Contains(a.out, docs.Manual))
		switch {
		case printedCore && first != a.out:
			t.Errorf("%s: its output already holds the core; got the core again", line)
		case !printedCore && !strings.Contains(first, injectMarker+" "):
			t.Errorf("%s printed no core: the core must follow its answer, got %.200q", line, first)
		case !printedCore && !strings.HasSuffix(first, manual.CoreText()):
			t.Errorf("%s: the whole core must follow its answer, got ...%q", line, first[max(0, len(first)-200):])
		}
		if second := textOf(t, call("ent ls")); second != "plain output" {
			t.Errorf("%s: the core reached the session; the next call must be the answer alone, got %.200q", line, second)
		}
	}
}

// A call refused before anything ran — the read-only gate, a foreign --dir —
// answers no command, so it is not the delivery: the core follows the first
// call that does run.
func TestRefusedFirstCallDoesNotCountAsDelivery(t *testing.T) {
	call := newSession(t, Options{
		Runner: func(_ context.Context, _ []string, w io.Writer) error {
			_, _ = fmt.Fprint(w, "plain output")
			return nil
		},
		Resolve: fakeResolver,
	})
	refused := call("svc call light.turn_on")
	if !refused.IsError || strings.Contains(textOf(t, refused), injectMarker) {
		t.Fatalf("a read-only server refuses svc call without running it, got %.200q", textOf(t, refused))
	}
	if got := textOf(t, call("ent ls")); !strings.HasPrefix(got, "plain output") || !strings.HasSuffix(got, manual.CoreText()) {
		t.Errorf("the first call that runs must carry the core, got %.200q", got)
	}
}

func TestManualInjectionDisabled(t *testing.T) {
	call := newSession(t, Options{
		Runner: func(_ context.Context, _ []string, w io.Writer) error {
			_, _ = fmt.Fprint(w, "plain output")
			return nil
		},
		Resolve:        fakeResolver,
		NoManualInject: true,
	})
	if got := textOf(t, call("ent ls")); got != "plain output" {
		t.Errorf("--no-manual-inject must suppress delivery, got %.200q", got)
	}
}

// TestFirstErrorResultLeadsWithTheError keeps D-345 (c) true by construction:
// the answer comes first, so a failing first call begins with its error — the
// whole error, not a one-line lead — and the core follows it. A failing first
// call is when the agent needs the core most, so it is injected on errors too.
func TestFirstErrorResultLeadsWithTheError(t *testing.T) {
	const msg = "unknown flag: --preview — this command previews by default\nsecond line"
	call := newSession(t, Options{
		Runner: func(_ context.Context, _ []string, w io.Writer) error {
			_, _ = fmt.Fprint(w, "partial")
			return errors.New(msg)
		},
		Resolve: fakeResolver,
	})
	res := call("ent ls --preview")
	if !res.IsError {
		t.Fatal("expected IsError result")
	}
	got := textOf(t, res)
	if !strings.HasPrefix(got, "partial\nerror: "+msg+"\n\n"+injectMarker) {
		t.Errorf("a failing first result must begin with its output and error, then the core, got %.300q", got)
	}
	if strings.Contains(got, "(manual follows)") {
		t.Errorf("nothing precedes the answer any more, so nothing needs a lead line, got %.200q", got)
	}
	second := textOf(t, call("ent ls --preview"))
	if second != "partial\nerror: "+msg {
		t.Errorf("the second failing result is the error alone, got %.200q", second)
	}
}

func TestToolDescriptionReflectsInjection(t *testing.T) {
	def := toolDescription(Options{})
	if !strings.Contains(def, "core is delivered once, after the answer of the first tool call that runs") {
		t.Errorf("default description should announce manual delivery, got %q", def)
	}
	for name, text := range map[string]string{"description": def, "MCPCoreNote": manual.MCPCoreNote} {
		if !strings.Contains(text, "'rtfm --core'") {
			t.Errorf("the %s must name 'rtfm --core' for re-reading the core after a compaction (not the ~79k-token 'rtfm'), got %q", name, text)
		}
	}
	off := toolDescription(Options{NoManualInject: true})
	if !strings.Contains(off, "Start by running 'rtfm --core' once") {
		t.Errorf("no-inject description should point at rtfm, got %q", off)
	}
}

func TestManualResource(t *testing.T) {
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	srv := NewServer(Options{Resolve: fakeResolver})
	if _, err := srv.Connect(ctx, serverT, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	res, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "hactl://manual"})
	if err != nil {
		t.Fatalf("ReadResource: %v", err)
	}
	if len(res.Contents) != 1 || len(res.Contents[0].Text) < 1000 {
		t.Errorf("manual resource looks empty: %+v", res.Contents)
	}
}
