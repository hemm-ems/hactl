package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
	"github.com/hemm-ems/hactl/internal/resolve"
)

// The machine class of a failure (D-383).
//
// Under --json only a policy refusal used to say what kind of failure it was
// (`"error": "policy_denied"`, D-70). Every other failure — a mistyped flag, a
// reference that names nothing, an instance that did not answer, a missing
// companion — was exit 1, prose on stderr and nothing on stdout, so a caller
// that asked for structure had to parse English to decide whether to retry,
// fix its command line or give up. The exit code cannot carry the difference
// without breaking the callers that already match on it (D-383), so the class
// travels in the one channel such a caller reads: one JSON object on stdout.
const (
	classUsage            = "usage"
	classConfigMissing    = "config_missing"
	classNotFound         = "not_found"
	classAmbiguous        = "ambiguous"
	classAuth             = "auth"
	classUnreachable      = "unreachable"
	classCompanionMissing = "companion_missing"
	classFailed           = "failed"
)

// The policy's own classes are its refusals' (D-70, D-60, D-136); they are
// listed here so the table holds every class a --json caller can read.
var policyClasses = []string{enforce.ClassDenied, enforce.ClassBroken, enforce.ClassMissing}

// errorClasses is every class errorClass can return, in the order the
// manual's table lists them. TestErrorClassTableMatchesTheCode holds the two
// to one set.
var errorClasses = append([]string{
	classUsage, classConfigMissing, classNotFound, classAmbiguous, classAuth,
	classUnreachable, classCompanionMissing, classFailed,
}, policyClasses...)

// errorClass names the kind of failure err is. The order is the order of the
// questions a caller asks, after the policy's own refusals, which name
// themselves: was the command line itself wrong, is there an
// instance at all, does the thing exist, could hactl get in, could it get
// there, is the companion there — and otherwise it failed for a reason the
// message names. Classification is by type, never by message text, with one
// exception named below.
func errorClass(err error) string {
	if c := policyErrorClass(err); c != "" {
		return c
	}
	var (
		nf     *config.ConfigNotFoundError
		disc   *companion.DiscoveryError
		auth   *haapi.AuthError
		redir  *haapi.RedirectError
		status *haapi.HTTPStatusError
		netErr net.Error
	)
	switch {
	case errors.Is(err, errFlagContract), errors.Is(err, errPositional), isCobraUsageError(err):
		return classUsage
	case errors.As(err, &nf):
		return classConfigMissing
	case errors.Is(err, resolve.ErrNotFound):
		return classNotFound
	case errors.Is(err, resolve.ErrAmbiguous):
		return classAmbiguous
	case errors.As(err, &auth),
		errors.As(err, &status) && status.Status == http.StatusUnauthorized:
		return classAuth
	case errors.As(err, &disc):
		return classCompanionMissing
	case errors.As(err, &redir), errors.As(err, &netErr), errors.Is(err, context.DeadlineExceeded):
		return classUnreachable
	default:
		return classFailed
	}
}

// isCobraUsageError recognises the two refusals cobra itself makes before a
// command runs and returns untyped: an unknown command at the root, and a
// required flag left out. The message is the only carrier (cobra exports no
// type for either); every other refusal of a command line is typed in this
// package (errFlagContract, errPositional).
func isCobraUsageError(err error) bool {
	msg := err.Error()
	return strings.HasPrefix(msg, "unknown command ") || strings.HasPrefix(msg, "required flag(s) ")
}

// errorObject is what a failing command prints on stdout under --json when it
// printed nothing else (D-383).
type errorObject struct {
	OK      bool   `json:"ok"`
	Error   string `json:"error"`
	Message string `json:"message"`
}

// writeErrorObject renders err's class for a --json caller, into the buffer
// the entry point is about to flush — but only when the command printed
// nothing: a command that rendered its answer and then returned its verdict
// (`ref validate --exit-code`, `companion status`, `health`) has already put
// one JSON document on stdout, and a second would make it unparseable. The
// same holds for a policy refusal that printed its envelope (D-70); one that
// printed nothing (a broken or missing policy) gets the object with its class.
func writeErrorObject(out interface {
	io.Writer
	Len() int
}, err error, args []string,
) {
	if err == nil || out.Len() > 0 || !jsonAskedFor(err, args) {
		return
	}
	markStructuredOutput()
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	_ = enc.Encode(errorObject{OK: false, Error: errorClass(err), Message: err.Error()})
}

// flagParseFailed records that pflag refused the command line (flagErrorHelp),
// so flagJSON may never have been reached. Reset per run.
var flagParseFailed bool

// jsonAskedFor reports whether the caller asked for --json. The parsed flag
// decides whenever the command line was parsed: `ent ls --pattern --json`
// hands "--json" to --pattern as its value and asks for no JSON (#285
// review). Only when parsing never finished — pflag refused a flag, or cobra
// found no command — is the word on the command line the evidence.
func jsonAskedFor(err error, args []string) bool {
	if flagJSON {
		return true
	}
	if !flagParseFailed && !strings.HasPrefix(err.Error(), "unknown command ") {
		return false
	}
	return jsonRequested(args)
}

// jsonRequested scans the command line for --json, up to a `--` terminator,
// as pflag would read it: `--json=false` asks for nothing, the last one wins.
func jsonRequested(args []string) bool {
	asked := false
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--json" {
			asked = true
		}
		if v, ok := strings.CutPrefix(a, "--json="); ok {
			b, err := strconv.ParseBool(v)
			asked = err == nil && b // pflag's rule: the last one wins
		}
	}
	return asked
}
