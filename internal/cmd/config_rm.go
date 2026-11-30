package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
)

// configRmCmd moves a file, a symlink or a directory of the config directory
// into the companion's trash (#201, D-264..D-269). The companion decides what
// may move and how (C-18: one rename, nothing unlinked); hactl previews its
// dry run, checks the plan the dry run names, sends the move once and reads
// the trash back.
var configRmCmd = &cobra.Command{
	Use:   "rm <path>",
	Short: "Move a config file or directory into the trash (dry-run by default)",
	Long: "Move a file, a symlink or a whole directory of the config directory into the companion's trash, " +
		".hactl_backups/trash/<trash_id>/<path>, with a manifest of every file's size and sha256. Nothing is " +
		"deleted and nothing expires. The companion refuses Home Assistant's own files, secrets.yaml, .storage, " +
		"deps/, custom_components/, www/, blueprints/, hactl/, anything in .hactl_backups, a file loaded through " +
		"a plain !include, and a directory over 5,000 files or 500 MB; its reason is printed as it gave it. A " +
		"path Home Assistant loads through !include_dir_* is checked with check_config before and after the " +
		"move and moved back when the move adds an error or warning line.\n\n" +
		"Without --confirm it prints what would move: kind, files, bytes and the first 20 paths. The result " +
		"names the trash id; 'hactl config trash restore <trash_id>' moves it back.",
	Args: takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runConfigRm(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

func init() {
	configRmCmd.Flags().BoolVar(&flagConfigConfirm, "confirm", false, "actually move the path into the trash (default is dry-run)")
	configCmd.AddCommand(configRmCmd)
}

// configRmShown is how many of a directory's paths the preview lists, the
// same number the companion's tree walk samples.
const configRmShown = 20

// configRmPath is the argument as sent: a trailing "/" (a shell's tab
// completion of a directory) is dropped, nothing else is rewritten (D-266).
func configRmPath(arg string) (string, error) {
	path := strings.TrimRight(arg, "/")
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("config rm: %q names no path inside the config directory", arg)
	}
	return path, nil
}

func runConfigRm(ctx context.Context, w io.Writer, arg string) error {
	path, err := configRmPath(arg)
	if err != nil {
		return err
	}
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	plan, err := cc.RemoveConfigPath(ctx, path, true)
	if err != nil {
		return configRmError(path, err, false)
	}
	note, err := checkWritePlan(w, !flagConfigConfirm, configRmPlan(path, plan))
	if err != nil {
		return err
	}
	if !flagConfigConfirm {
		return configRmPreview(w, plan, note)
	}
	moved, err := cc.RemoveConfigPath(ctx, path, false)
	if err != nil {
		return configRmError(path, err, true)
	}
	return configRmResult(ctx, w, cc, moved)
}

// configRmPlan is what the policy checks (D-267): delete file:<p> for the path
// as asked and as the companion named it, and for every path the move takes.
// It is reqmap's own mapping of the dry run's answer, so the preview and the
// request layer agree; a path the grammar cannot address is refused
// fail-closed, never canonicalised.
func configRmPlan(path string, dry *companion.ConfigRmResponse) *writePlan {
	p := newWritePlan("move a config path to the trash")
	checks, err := reqmap.ConfigRmChecks(path, dry.Path, dry.Moved)
	if err != nil {
		p.failClosed = append(p.failClosed, enforce.Denial{
			Resource: "file:" + path, Verb: "delete", Rule: "fail-closed: unmappable resource: " + err.Error(),
		})
		return p
	}
	return p.addChecks(checks)
}

// configRmError passes the companion's refusal through verbatim (D-266): the
// companion wraps every refusal in its error envelope, {"error": {"code",
// "message"}}, and the message is what the caller reads, unwrapped and
// otherwise untouched. A confirmed move that failed on a 5xx or in transit
// may have happened: it is never retried (D-269), and the error says where to
// look.
func configRmError(path string, err error, confirmed bool) error {
	var denied *enforce.DeniedError
	if errors.As(err, &denied) {
		return err
	}
	out := &configRmFailedError{err: err, text: fmt.Sprintf("config rm %s: %v", path, err)}
	var se *haapi.HTTPStatusError
	if errors.As(err, &se) {
		out.text = fmt.Sprintf("config rm %s: %s %s: %d %s", path, se.Method, se.Path, se.Status, http.StatusText(se.Status))
		if msg := companionErrorMessage(se.Body); msg != "" {
			out.text += ": " + msg
		}
	}
	switch validationRefusalOf(err) {
	case validationUnavailable:
		out.text += " — nothing changed: " + path + " is where it was and nothing is in the trash"
		return out
	case validationAddedProblems:
		out.text += " — moved back: " + path + " is where it was and nothing is in the trash"
		return out
	}
	if status, ok := haapi.HTTPStatus(err); confirmed && (!ok || status >= 500) {
		out.text += " — the move may have happened: look in .hactl_backups/trash/ before running it again"
	}
	return out
}

// validationRefusal is which of the companion's two validation refusals an
// error is (D-311): the change was undone or never made, and the companion
// says which. Every write the companion validates (PUT, DELETE of a config
// path, a trash restore) answers through the same check (its C-6, D-9).
type validationRefusal int

const (
	notAValidationRefusal validationRefusal = iota
	// validationAddedProblems is the 400 "Config validation failed: <change>
	// adds: <lines>. <undo>": check_config after the change has an error or
	// warning line it did not have before, and the change was undone.
	validationAddedProblems
	// validationUnavailable is the 503 "Config validation could not run:
	// <reason>. <note>": before the change, nothing was done; after it, the
	// change was undone. Either way nothing changed, so it is not one of the
	// 5xx that may have happened (D-269, D-283). An undo that fails is the
	// companion's 500, which keeps that hedge.
	validationUnavailable
)

// validationRefusalOf reads the refusal off the status and the start of the
// companion's message, which survives the client's 500-byte cap on the body
// even when the undo note at its end does not.
func validationRefusalOf(err error) validationRefusal {
	var se *haapi.HTTPStatusError
	if !errors.As(err, &se) {
		return notAValidationRefusal
	}
	msg := companionErrorMessage(se.Body)
	switch {
	case se.Status == http.StatusBadRequest && strings.HasPrefix(msg, "Config validation failed:"):
		return validationAddedProblems
	case se.Status == http.StatusServiceUnavailable && strings.HasPrefix(msg, "Config validation could not run:"):
		return validationUnavailable
	}
	return notAValidationRefusal
}

// configRmFailedError is the error config rm ends with: its own wording over the
// companion's failure, which errors.As still reaches.
type configRmFailedError struct {
	err  error
	text string
}

func (f *configRmFailedError) Error() string { return f.text }
func (f *configRmFailedError) Unwrap() error { return f.err }

// companionErrorMessage is the message of the companion's error envelope, or
// the body itself when it is not one (a proxy's page, plain text). A body cut
// at the client's cap (500 bytes, ending "…") no longer parses; its message is
// then what is left after the envelope's opening, still ending "…".
func companionErrorMessage(body string) string {
	var env struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &env) == nil && env.Error != nil {
		return env.Error.Message
	}
	if _, rest, ok := strings.Cut(body, `"message": "`); ok && strings.HasPrefix(body, `{"error": {`) {
		rest = strings.TrimSuffix(rest, "…")
		var msg string
		if json.Unmarshal([]byte(`"`+rest+`"`), &msg) == nil {
			return msg + "…"
		}
		return rest + "…"
	}
	return body
}

// pathList is a directory's paths in the preview: the text form is a count
// and one indented path per line, the JSON form the list itself.
type pathList struct {
	shown []string
	total int
}

func (l pathList) String() string {
	var b strings.Builder
	switch {
	case l.total == 0:
		return "none (an empty directory)"
	case len(l.shown) < l.total:
		fmt.Fprintf(&b, "the first %d of %d", len(l.shown), l.total)
	default:
		fmt.Fprintf(&b, "all %d", l.total)
	}
	for _, p := range l.shown {
		b.WriteString("\n    " + p)
	}
	return b.String()
}

func (l pathList) MarshalJSON() ([]byte, error) {
	shown := l.shown
	if shown == nil {
		shown = []string{}
	}
	return json.Marshal(shown)
}

func configRmPreview(w io.Writer, dry *companion.ConfigRmResponse, note *planPolicyNote) error {
	p := dryRun("move a config path to the trash").
		with("path", dry.Path).
		with("kind", dry.Kind).
		with("files", dry.Files).
		with("bytes", dry.Bytes)
	if dry.Kind == "dir" {
		shown := dry.Moved
		if len(shown) > configRmShown {
			shown = shown[:configRmShown]
		}
		p.with("paths", pathList{shown: shown, total: len(dry.Moved)})
		p.withIf(len(dry.Moved) > len(shown), "more", fmt.Sprintf("and %d more", len(dry.Moved)-len(shown)))
	}
	return p.with("loaded", dry.Loaded).
		with("validation", configRmValidation(dry)).
		with("to", ".hactl_backups/trash/<trash_id>/"+dry.Path).
		withPolicy(note).
		withHint("use --confirm to move it to the trash").
		render(w)
}

// validatedMeaning is what `validated: yes` says (D-311): the change added no
// error or warning line to check_config's report, compared with the report
// before it with line and column numbers ignored and each line counted
// (companion D-9). It does not say the configuration is free of problems: a
// line that was already there stays, and never blocks the change.
func validatedMeaning(change string) string {
	return "the " + change + " added no error or warning line to check_config's report (problems already there may remain)"
}

func configRmValidation(dry *companion.ConfigRmResponse) string {
	if dry.Loaded {
		return "check_config before and after the move — a new error or warning line moves it back"
	}
	return "none — Home Assistant does not load " + dry.Path + ", so it is moved without check_config"
}

// configRmResult reports the move and reads it back through the companion's
// own walk of the trash (H-12): the counts the move answered must be what the
// trash holds, and the path must be gone from where it was.
func configRmResult(ctx context.Context, w io.Writer, cc *companion.Client, moved *companion.ConfigRmResponse) error {
	location := moved.Trash + "/" + moved.Path
	restore := "hactl config trash restore " + moved.TrashID
	r := done("move a config path to the trash").
		with("path", moved.Path).
		with("kind", moved.Kind).
		with("files", moved.Files).
		with("bytes", moved.Bytes).
		with("moved", nonNilStrings(moved.Moved)).
		with("loaded", moved.Loaded).
		with("validated", moved.Validated).
		with("trash_id", moved.TrashID).
		with("trash", moved.Trash).
		with("location", location).
		with("manifest", moved.Trash+".manifest.json").
		with("restore", restore).
		text("moved %s (%s, %d files, %d bytes) to %s", moved.Path, moved.Kind, moved.Files, moved.Bytes, location)
	switch {
	case moved.Validated:
		r.text("validated: yes — %s", validatedMeaning("move"))
	case moved.Loaded:
		r.text("validated: no — this deployment has no config validator")
	default:
		r.text("validated: no — Home Assistant does not load it")
	}
	tree, err := cc.ConfigTree(ctx, location)
	switch {
	case err != nil:
		r.warn("reading the trash back failed (%v); the move answered %s", err, location)
	case tree.Files != moved.Files || tree.Bytes != moved.Bytes:
		r.with("in_trash", map[string]any{"files": tree.Files, "bytes": tree.Bytes})
		r.warn("the trash holds %d files, %d bytes at %s; the move answered %d files, %d bytes",
			tree.Files, tree.Bytes, location, moved.Files, moved.Bytes)
	default:
		r.with("in_trash", map[string]any{"files": tree.Files, "bytes": tree.Bytes})
		r.text("in the trash: %d files, %d bytes", tree.Files, tree.Bytes)
	}
	if _, err := cc.ConfigTree(ctx, moved.Path); err == nil {
		r.warn("%s still answers in the config directory after the move", moved.Path)
	} else if status, ok := haapi.HTTPStatus(err); !ok || status != http.StatusNotFound {
		r.warn("reading %s back failed (%v)", moved.Path, err)
	}
	r.text("restore: %s", restore)
	return r.render(w)
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
