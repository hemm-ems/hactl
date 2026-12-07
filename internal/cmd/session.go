package cmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/instancelock"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
)

// Session is one invocation's state: the instance configuration, read once;
// the REST client built from it, once; the policy session and everything the
// entry points need from it after the command returned; and the instance write
// lock a confirmed write holds (D-391).
//
// It lives on the cobra command's context, never in a package variable. An
// entry point (Execute, RunWithOutputContext) creates it and hands it to cobra
// on the context it executes with, so that the same object is in reach of the
// root's pre-run, every run function (cmd.Context()), the root's post-run and
// the entry point's own epilogue — the scopes the package variables it
// replaces bridged. A command run some other way (the unit tier calling
// rootCmd.Execute directly) gets one from the pre-run instead.
//
// What it does NOT hold yet: the flag values (cobra binds them to package
// variables), the output pipeline's marks (helpRendered and its siblings), the
// WebSocket and companion connections (still opened per call site). The
// mutable package variables that remain are counted, one row each, by the
// cmdglobals surface (dev/surfaces/cmdglobals.manifest); they are why the MCP
// server still serializes its tool calls (internal/mcpserver, runMu).
type Session struct {
	// started is set by the root's pre-run when it adopts the session for an
	// invocation. A session already started belongs to an earlier invocation
	// (cobra keeps a command's context between in-process runs), so the
	// pre-run never adopts one twice.
	started bool
	// dir is the --dir this invocation resolves its instance from, as parsed.
	dir string
	// orphan marks the stand-in sessionOf returns, in the binary, for a
	// context that carries no session: a call site that lost its
	// invocation's context. It reads configuration as any session does, but
	// a policy check on it refuses (checkWritePlan, checkProbePlan) — whether
	// a profile is in effect is the one thing it cannot know, and guessing
	// "none" would preview and write without the policy (#290 review).
	orphan bool

	cfgLoaded bool
	cfg       *config.Config
	cfgErr    error
	rest      *haapi.Client

	policy   policyState
	recorder enforce.Recorder

	// lock is the instance write lock a confirmed write holds, lockDir the
	// lock directory it was taken in (H-26).
	lock    *instancelock.Lock
	lockDir string
}

// policyState is the invocation's permission-policy state (H-29): the running
// enforce session and what the entry points read after it ended.
type policyState struct {
	// sess is the running policy session, nil while no profile is in effect.
	sess *enforce.Session
	// uninstall removes the session's request gate.
	uninstall func()
	// invocation is what the running invocation is, for the witness lookup a
	// refused --confirm makes (D-80).
	invocation policyInvocation
	// witnessID is the policy the invocation is checked under — its active
	// profile and the file's content hash — or "" when no profile is in
	// effect. It outlives the session so the preview witness recorded after
	// the command can name it (D-215).
	witnessID string
	// trailer is what the ended invocation's reads hid and masked, for its
	// `hidden by policy` line (D-139); the zero value when no profile was in
	// effect or the invocation was refused.
	trailer trailerState
}

// policyInvocation is the running invocation as the witness lookup reads it.
type policyInvocation struct {
	cmdPath string
	args    []string
	// confirmable: the command has --confirm, so a refused run that is no
	// preview says whether its preview passed (D-215).
	confirmable bool
}

type sessionKey struct{}

type recorderKey struct{}

type sessionObserverKey struct{}

// newSession is an entry point's session for the invocation it is about to
// execute. The pre-run adopts it.
func newSession(ctx context.Context) *Session {
	s := &Session{}
	if rec, ok := ctx.Value(recorderKey{}).(enforce.Recorder); ok {
		s.recorder = rec
	}
	if observe, ok := ctx.Value(sessionObserverKey{}).(func(*Session)); ok {
		observe(s)
	}
	return s
}

// withSessionObserver returns ctx handing every session an entry point makes
// under it to observe — how a test asks an invocation's own session what it
// held once the invocation ended. Production code never sets one.
func withSessionObserver(ctx context.Context, observe func(*Session)) context.Context {
	return context.WithValue(ctx, sessionObserverKey{}, observe)
}

// withSession returns ctx carrying s.
func withSession(ctx context.Context, s *Session) context.Context {
	return context.WithValue(ctx, sessionKey{}, s)
}

// withPolicyRecorder returns ctx carrying a recorder every check of the
// policy session started under it reports to — R-12's coverage harness.
// Production code never sets one.
func withPolicyRecorder(ctx context.Context, rec enforce.Recorder) context.Context {
	return context.WithValue(ctx, recorderKey{}, rec)
}

func sessionIn(ctx context.Context) *Session {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(sessionKey{}).(*Session)
	return s
}

// sessionOf is the session of the invocation ctx belongs to.
//
// Every command the binary runs gets its session in the root's pre-run, on
// the context its run function is handed, so a context without one is a call
// site that lost it — a fresh context.Background() somewhere below a run
// function. In the binary that context gets an orphan session: configuration
// of the current --dir, and every policy check refused (D-394). The unit tier
// is the one caller that legitimately has no invocation: it calls run
// functions directly, and there (detachedSessionsAllowed) the context gets a
// detached session over the flags as they stand — no policy in effect and the
// configuration of the current --dir, what such a call read from the package
// variables before the session existed.
func sessionOf(ctx context.Context) *Session {
	if s := sessionIn(ctx); s != nil {
		return s
	}
	return &Session{dir: flagDir, orphan: !detachedSessionsAllowed}
}

// detachedSessionsAllowed is set by the unit tier's own init (session_test.go)
// and nowhere else: false in the binary, so a lost session fails closed.
var detachedSessionsAllowed bool

// errOrphan is the refusal of what an orphan session is asked to decide or
// load (D-394): a policy check, a policy-dependent read, the configuration.
func errOrphan(action string) error {
	return fmt.Errorf("refusing to %s: it ran outside a command invocation "+
		"(the context carries no session), so whether a policy profile applies cannot be told — "+
		"nothing was sent or written; this is a hactl defect, please report it", action)
}

// beginSession adopts the invocation's session in the root's pre-run: the
// entry point's (on the root's context, where ExecuteContextC put it), or a
// fresh one when the command was executed without an entry point. The
// command's own context is made to carry it, so every run function reaches it
// through cmd.Context().
func beginSession(cmd *cobra.Command) *Session {
	var s *Session
	for _, c := range []*cobra.Command{cmd.Root(), cmd} {
		if cand := sessionIn(c.Context()); cand != nil && !cand.started {
			s = cand
			break
		}
	}
	if s == nil {
		s = newSession(invocationContext(cmd))
	}
	s.started = true
	s.dir = flagDir
	if sessionIn(cmd.Context()) != s {
		cmd.SetContext(withSession(invocationContext(cmd), s))
	}
	return s
}

// Config is the instance configuration of this invocation's --dir, read on
// the first call and returned — or its error — on every later one. The files
// it reads are not written while a command runs (`setup` and `agent add`
// load the directories they write themselves), so reading them once answers
// what reading them at every site answered.
func (s *Session) Config() (*config.Config, error) {
	// An orphan has no configuration to give (D-394): it installed no
	// request gate, so a client built from it would reach Home Assistant
	// unchecked whatever the policy file says.
	if s.orphan && !s.cfgLoaded {
		return nil, errOrphan("load the instance configuration")
	}
	if !s.cfgLoaded {
		s.cfg, s.cfgErr = config.Load(s.dir)
		s.cfgLoaded = true
	}
	return s.cfg, s.cfgErr
}

// restFor is the Home Assistant REST client for cfg: when cfg is this
// session's own configuration, the invocation's one client, built on the
// first call; for any other configuration, a client of its own, as before the
// session existed. A client holds no state between requests but its
// connection pool, so one per invocation sends exactly the requests one per
// call site sent (D-391).
func (s *Session) restFor(cfg *config.Config) *haapi.Client {
	if !s.cfgLoaded || cfg != s.cfg {
		return haapi.New(cfg.URL, cfg.Token)
	}
	if s.rest == nil {
		s.rest = haapi.New(cfg.URL, cfg.Token)
	}
	return s.rest
}

// end releases what the invocation holds: the policy session if it is still
// running (an invocation the post-run did not reach), then the write lock.
// Safe on a session that took nothing.
func (s *Session) end() {
	s.endPolicy()
	s.releaseWriteLock()
}
