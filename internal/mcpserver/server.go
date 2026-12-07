package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/google/shlex"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hemm-ems/hactl/docs"
	"github.com/hemm-ems/hactl/internal/manual"
)

// Options wires the MCP server to the CLI without importing internal/cmd.
type Options struct {
	// Runner executes a hactl command line; args include the leading
	// binary name (cmd.RunWithOutputContext). The context comes from the
	// MCP request, so client cancellation reaches the command.
	Runner func(ctx context.Context, args []string, w io.Writer) error
	// Resolve maps raw args (without binary name) to the canonical command
	// path, like "hactl ent set-label", and the line's MCP class, derived
	// from the command tree (cmd.ResolveMCP, D-364).
	Resolve func(args []string) (Command, error)
	// AllowWrites permits mutating commands.
	AllowWrites bool
	// NoManualInject disables appending the manual's core to the first tool
	// result of the session (the default self-teaching mechanism; clients
	// that inject hactl://manual themselves can turn it off).
	NoManualInject bool
	// Dir pins the server to one instance directory; empty means normal
	// discovery (CWD walk, HACTL_DIR, ~/.hactl/default).
	Dir     string
	Version string
	// Experimental lists the command paths that are experimental (D-355); the
	// tool description names them.
	Experimental []string
}

// runMu serializes tool calls. Each call is one invocation of the CLI runner,
// and invocations in one process still share state (D-391): its Session holds
// the configuration, REST client, policy session and write lock, but not yet
//
//   - the flag values cobra parses into internal/cmd package variables, and the
//     command tree's own per-parse state (Changed bits, the leaf's context);
//   - the output marks the entry points read after a run (helpRendered,
//     structuredOutput, passthroughOutput, capTrailer, experimentalRun,
//     sinceWasRead, topWasRead, flagParseFailed, runWarn, cliEntry);
//   - rootCmd's writer and arguments (SetOut/SetArgs), haapi.DefaultTimeout,
//     the process-wide reqgate gate, config's resolved directory;
//   - manualDelivered below.
//
// The internal/cmd half is counted, row by row, in
// dev/surfaces/cmdglobals.manifest. The lock can go when that ledger holds no
// debt and the rest of this list is per invocation too;
// TestMCPParallelToolCallsMatchSerial (internal/cmd) is the proof it has to
// pass without it.
var runMu sync.Mutex

// Run serves the MCP protocol on stdio until the client disconnects or ctx
// is cancelled. Nothing here may write to stdout except the transport.
func Run(ctx context.Context, opts Options) error {
	return NewServer(opts).Run(ctx, &resilientTransport{in: os.Stdin, out: os.Stdout})
}

// NewServer builds the MCP server with the hactl tool and manual resource.
// Exposed separately from Run so tests can connect over in-memory transports.
func NewServer(opts Options) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "hactl", Version: opts.Version}, nil)
	server.AddReceivingMiddleware(recoverMiddleware)

	mcp.AddTool(server, &mcp.Tool{Name: "hactl", Description: toolDescription(opts)}, toolHandler(opts))

	server.AddResource(&mcp.Resource{
		URI:         "hactl://manual",
		Name:        "hactl-manual",
		Title:       "hactl manual",
		Description: "Full hactl CLI manual (same content as 'hactl rtfm')",
		MIMEType:    "text/markdown",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
			URI:      req.Params.URI,
			MIMEType: "text/markdown",
			Text:     docs.Manual,
		}}}, nil
	})

	return server
}

// recoverMiddleware turns a panic in any receiving handler into an answer.
//
// Nothing in the SDK recovers: a panic in a tool handler unwinds the
// goroutine jsonrpc2 dispatched it on and takes the process down, so one bug
// in one command would end the whole agent session — the same failure mode as
// a malformed message, from the other side of the connection. A tool call
// answers with an error *result* (the caller is a model, and an isError
// result is the channel it reads); anything else answers with a JSON-RPC
// error; a notification has no answer, so it only gets the stderr note.
func recoverMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (result mcp.Result, err error) {
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			fmt.Fprintf(os.Stderr, "hactl mcp: recovered panic in %s: %v\n%s\n", method, r, debug.Stack())
			switch {
			case method == "tools/call":
				result, err = &mcp.CallToolResult{
					IsError: true,
					Content: []mcp.Content{&mcp.TextContent{
						Text: fmt.Sprintf("internal error: hactl panicked handling this call: %v", r),
					}},
				}, nil
			case strings.HasPrefix(method, "notifications/"):
				result, err = nil, nil
			default:
				result, err = nil, fmt.Errorf("internal error: hactl panicked handling %s: %v", method, r)
			}
		}()
		return next(ctx, method, req)
	}
}

type toolInput struct {
	Command string `json:"command" jsonschema:"hactl command line without the binary name, e.g. 'ent ls --domain light'"`
}

func toolDescription(opts Options) string {
	var b strings.Builder
	b.WriteString("Run a hactl command. hactl is a Home Assistant analysis and management CLI " +
		"tuned for LLM use: output is plain text capped at ~500 tokens by default. " +
		"Use --tokens to add a compact [~N tok] size header.\n\n" +
		"Pass the command line without the binary name, e.g. 'ent ls --domain light' or " +
		"'auto show <id>'. Useful global flags: --json (structured output; refused as a usage error by the " +
		"commands that print a document or prose instead — rtfm, auto|script|helper|tpl cat, auto|script diff, " +
		"config file|block, cache refresh|clear — and the refusal says where the fields are), --tokens " +
		"(compact token estimate), --tokensmax N " +
		"(raise/remove the output cap, 0 = uncapped), --full, --top N on the commands that print a table, and --since 7d on the commands that read a time window " +
		"(windows above 7d need --allow-heavy on changes, auto ls and script ls; " +
		"ent ls --dead and device ls --dead need it above 7d or 100 history requests).\n\n")
	if opts.NoManualInject {
		b.WriteString("Start by running 'rtfm --core' once: it prints the manual's core — every command, " +
			"the routing table and the conventions; run it again if your context lost it. A family's " +
			"how-to: 'rtfm --family <name>'; the full manual (~79k tokens): 'rtfm' or the MCP resource " +
			"hactl://manual.\n\n")
	} else {
		b.WriteString("The manual's core is delivered once, after the answer of the first tool call that runs " +
			"a command (a call refused before running is not it) — read it before your next call; it lists " +
			"every command and the conventions. If your context lost it, 'rtfm --core' prints it again. " +
			"A family's how-to: 'rtfm --family <name>'; the full manual (~79k tokens): 'rtfm' or the MCP " +
			"resource hactl://manual.\n\n")
	}
	if opts.AllowWrites {
		b.WriteString("Writes are ENABLED: mutating commands (svc call, auto apply/create/delete, script apply, ...) " +
			"are permitted. Every write is still dry-run unless --confirm is given; only pass --confirm " +
			"after the user explicitly confirmed the exact action — the original request is not that confirmation.")
	} else {
		b.WriteString("READ-ONLY: mutating commands (svc call, auto apply/create/delete, script apply/run, " +
			"helper/dash/area/floor/label create/delete, ...) are blocked; do not attempt them. " +
			"The server must be restarted with 'hactl mcp --allow-writes' to enable writes.")
	}
	if len(opts.Experimental) > 0 {
		fmt.Fprintf(&b, "\n\nEXPERIMENTAL commands: %s. Their output and behaviour may change between releases: "+
			"always dry-run first and read it, and keep the backup path they print.",
			strings.ReplaceAll(strings.Join(opts.Experimental, ", "), "hactl ", ""))
	}
	if opts.Dir != "" {
		fmt.Fprintf(&b, "\n\nThis server is pinned to the instance at %s and answers from it only: "+
			"a --dir naming another directory is refused.", opts.Dir)
	}
	return b.String()
}

func toolHandler(opts Options) mcp.ToolHandlerFor[toolInput, any] {
	// Per-server session state: the first tool result carries the manual's
	// core so the agent self-teaches without spending a round on rtfm
	// (measured best delivery mechanism, see docs/llm-tuning.md). Guarded by
	// runMu.
	manualDelivered := opts.NoManualInject
	return func(ctx context.Context, _ *mcp.CallToolRequest, in toolInput) (*mcp.CallToolResult, any, error) {
		tokens, err := shlex.Split(in.Command)
		if err != nil {
			return nil, nil, fmt.Errorf("cannot parse command %q: %w", in.Command, err)
		}
		if len(tokens) > 0 && tokens[0] == "hactl" {
			tokens = tokens[1:]
		}
		if len(tokens) == 0 {
			return nil, nil, errors.New("empty command; pass hactl CLI args, e.g. 'ent ls'")
		}
		// A pinned server answers from its own instance only (D-64, part of
		// D-62): choosing the instance directory per call would choose the
		// policy file, so a --dir naming another directory is refused and
		// nothing runs. Otherwise the pinned --dir goes first on every call —
		// the runner resets all global flags (including --dir) after each
		// invocation — which also keeps HACTL_DIR from re-pointing it. It is
		// put there even when the line carries a --dir naming the pinned
		// directory: a string flag may swallow that --dir as its value
		// (`--pattern --dir <pinned>`), leaving the command without one. Every
		// --dir the caller does pass names the pinned directory, so whichever
		// the flag parser keeps, it is the pinned instance.
		if opts.Dir != "" {
			if other, found := foreignDir(tokens, opts.Dir); found {
				return nil, nil, fmt.Errorf("this server is pinned to the instance at %s and answers from it only: "+
					"--dir %s names another instance, and with it another policy. "+
					"Drop --dir; to use another instance, start a server pinned to it", opts.Dir, other)
			}
			tokens = append([]string{"--dir", opts.Dir}, tokens...)
		}

		// Resolving walks the same cobra tree a running call mutates (cobra's
		// Find records the name a command was called as; ExecuteC adds and
		// removes its __complete command), so it runs under runMu too: taken
		// after it, two calls raced (D-391, TestMCPParallelToolCallsMatchSerial
		// under -race).
		runMu.Lock()
		defer runMu.Unlock()
		resolved, err := opts.Resolve(tokens)
		if err != nil {
			return nil, nil, fmt.Errorf("unknown command %q: %w", in.Command, err)
		}
		path := resolved.Path
		if d, reason := Gate(resolved, opts.AllowWrites); d != Allowed {
			return nil, nil, fmt.Errorf("%s", reason)
		}

		var buf, errBuf bytes.Buffer
		runErr := opts.Runner(WithStderr(ctx, &errBuf), append([]string{"hactl"}, tokens...), &buf)
		out := buf.String()
		// What the command wrote to stderr in-process — the `hidden by
		// policy` trailer of a --json answer (D-139) — is its own content
		// item, so the answer itself keeps its shape.
		var extra []mcp.Content
		if errBuf.Len() > 0 {
			extra = append(extra, &mcp.TextContent{Text: errBuf.String()})
		}
		out = answerText(out, runErr)
		if !manualDelivered {
			// First result of the session: the manual's core follows the
			// answer (D-363, D-377) — not the whole manual before it, which
			// was 311 KB and put the answer where a client capping tool
			// output cuts. Injected on errors too: that is when the agent
			// needs it most, and the error, being the answer, leads (D-345).
			// An rtfm whose answer holds the core already is the delivery —
			// judged by the answer, never by the flags on its line: an rtfm
			// that failed, printed its help, was capped or printed a family
			// only did not deliver it. A call refused before it ran (bad
			// input, the read-only gate, a foreign --dir) returned above and
			// is not the delivery either.
			manualDelivered = true
			if path != "hactl rtfm" || runErr != nil || !manual.HoldsCore(out) {
				out += "\n\n" + manual.MCPCoreNote + "\n\n" + manual.CoreText()
			}
		}
		if runErr != nil {
			return &mcp.CallToolResult{
				IsError: true,
				Content: append([]mcp.Content{&mcp.TextContent{Text: out}}, extra...),
			}, nil, nil
		}
		return &mcp.CallToolResult{
			Content: append([]mcp.Content{&mcp.TextContent{Text: out}}, extra...),
		}, nil, nil
	}
}

// answerText is a call's answer: what the command printed, then — the root
// command silences errors, so they surface here — `error: <full error>` when
// it failed, keeping any partial output.
//
// A --json failure that printed the machine-class object (D-383) already
// carries the error as its "message"; the line would say it twice.
func answerText(out string, runErr error) string {
	if runErr == nil || isErrorObjectFor(out, runErr) {
		return out
	}
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out + "error: " + runErr.Error()
}

// isErrorObjectFor reports whether out is exactly the machine-class object
// for runErr: {"ok": false, "error": <class>, "message": runErr's text}.
func isErrorObjectFor(out string, runErr error) bool {
	var obj struct {
		OK      *bool  `json:"ok"`
		Class   string `json:"error"`
		Message string `json:"message"`
	}
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if dec.Decode(&obj) != nil || dec.More() {
		return false
	}
	return obj.OK != nil && !*obj.OK && obj.Class != "" && obj.Message == runErr.Error()
}

// dirFlagValues returns the value of every `--dir X` and `--dir=X` anywhere
// on the command line. It does not stop at `--`: a string flag takes `--` as
// its value (`--pattern -- --dir X` sets pattern to "--" and parses --dir X as
// a flag), and only the command's own flag set could tell that apart from a
// terminator. Reading a positional literally named --dir as a flag costs the
// caller nothing but a refusal. A trailing `--dir` without a value yields "",
// which is not the pinned directory.
func dirFlagValues(tokens []string) []string {
	var out []string
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		switch {
		case t == "--dir":
			v := ""
			if i+1 < len(tokens) {
				v = tokens[i+1]
				i++
			}
			out = append(out, v)
		case strings.HasPrefix(t, "--dir="):
			out = append(out, strings.TrimPrefix(t, "--dir="))
		}
	}
	return out
}

// foreignDir returns the first --dir on the command line that does not name
// the pinned directory itself.
func foreignDir(tokens []string, pinned string) (string, bool) {
	for _, v := range dirFlagValues(tokens) {
		if !sameDir(v, pinned) {
			return v, true
		}
	}
	return "", false
}

// sameDir reports whether a and b name one directory: equal once made
// absolute and clean. Symlinks are not followed (manual, "MCP server"): a
// link to the pinned directory is another spelling, and refusing it costs a
// caller nothing but the --dir it did not need.
func sameDir(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	return errA == nil && errB == nil && absA == absB
}
