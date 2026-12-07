package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/clock"
	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
	"github.com/hemm-ems/hactl/internal/resolve"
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
		"Without --confirm it prints what would move: kind, files, bytes, a row per first-level subfolder " +
		"(files, bytes, newest mtime) and the first --top paths; --full or --top 0 lists every path and row, " +
		"and --json always carries every one. The result names the trash id; 'hactl config trash restore " +
		"<trash_id>' moves it back.",
	Args: takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runConfigRm(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

func init() {
	configRmCmd.Flags().BoolVar(&flagConfigConfirm, "confirm", false, "actually move the path into the trash (default is dry-run)")
	configCmd.AddCommand(configRmCmd)
}

// rmShown is how many of a preview's n paths the text lists: the first --top,
// or all of them under --full or --top 0 (D-17, D-344). It caps the text only;
// the JSON form always carries every path (H-10). It used to be a fixed 20
// that cut the JSON as well, so a 329-path directory could not be seen whole
// before it went to the trash (#246).
func rmShown(n int) int {
	top := topRows()
	if flagFull || top <= 0 || top >= n {
		return n
	}
	return top
}

// rmMore is the text-only `more` line of a preview listing shown of total
// paths; under --json there is none, because the list is whole.
func rmMore(p *dryRunPlan, shown, total int) *dryRunPlan {
	return p.withIf(!flagJSON && shown < total, "more",
		fmt.Sprintf("and %d more — --full or --top 0 lists every path", total-shown))
}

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
	note, err := checkWritePlan(ctx, w, !flagConfigConfirm, configRmPlan(path, plan))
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
// companion client has already taken the message out of the companion's error
// envelope (D-330), so the error's own text is what the caller reads. A
// confirmed move that failed on a 5xx or in transit may have happened: it is
// never retried (D-269), and the error says where to look.
func configRmError(path string, err error, confirmed bool) error {
	var denied *enforce.DeniedError
	if errors.As(err, &denied) {
		return err
	}
	out := companionFailure("config rm "+path, err)
	switch validationRefusalOf(err) {
	case validationUnavailable:
		out.text += " — nothing changed: " + path + " is where it was and nothing is in the trash"
		return out
	case validationAddedProblems:
		// Kept when the cut moved from 500 bytes to 8 KiB (D-330): the
		// companion's own "Moved back" now arrives in all but a runaway list,
		// and this sentence is the one that still names the path when it
		// does not — the same words every time, for a caller to read.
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
// companion's message, which survives the client's cap on the message (8 KiB,
// D-330) even when the undo note at its end does not.
func validationRefusalOf(err error) validationRefusal {
	var se *haapi.HTTPStatusError
	if !errors.As(err, &se) {
		return notAValidationRefusal
	}
	msg := se.Body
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
	// miss: the companion's route answered 404 for the path, key or trash
	// id the caller named. The text stays the companion's own (D-266); the
	// class is not_found, as every other reference miss's is (D-389).
	miss bool
}

func (f *configRmFailedError) Error() string { return f.text }
func (f *configRmFailedError) Unwrap() []error {
	if f.miss {
		return []error{f.err, resolve.ErrNotFound}
	}
	return []error{f.err}
}

// pathList is a directory's paths in the preview: the text form is a count
// and the first `shown` paths, one indented per line; the JSON form is every
// path (D-344).
type pathList struct {
	all   []string
	shown int
}

func (l pathList) String() string {
	var b strings.Builder
	switch {
	case len(l.all) == 0:
		return "none (an empty directory)"
	case l.shown < len(l.all):
		fmt.Fprintf(&b, "the first %d of %d", l.shown, len(l.all))
	default:
		fmt.Fprintf(&b, "all %d", len(l.all))
	}
	for _, p := range l.all[:min(l.shown, len(l.all))] {
		b.WriteString("\n    " + p)
	}
	return b.String()
}

func (l pathList) MarshalJSON() ([]byte, error) {
	return json.Marshal(nonNilStrings(l.all))
}

// rmSummary is companion D-15's summary of a directory (D-344). The text form
// is a heading and a table: a "<path> (directly)" row for the files that sit
// in the path itself, when there are any, then one row per first-level
// subfolder, capped by --top like any table and with `newest` rendered as a
// column. The JSON form is the companion's {top_level, subdirs} with
// `newest` in full ISO 8601 in the reader's zone, or null.
type rmSummary struct{ s *companion.ConfigRmSummary }

func (r rmSummary) String() string {
	top := r.s.TopLevel
	head := "no subfolders"
	if n := len(r.s.Subdirs); n > 0 {
		head = plural(n, "subfolder")
	}
	if top.Files > 0 {
		head += ", and " + plural(top.Files, "file") + " directly in " + top.Path
	} else {
		head += ", nothing directly in " + top.Path
	}
	tbl := &format.Table{Headers: []string{"path", "files", "bytes", "newest"}}
	tbl.SetTimeColumn("newest")
	row := func(label string, c companion.ConfigRmSummaryRow) {
		newest := "-"
		if c.Newest != nil {
			newest = *c.Newest
		}
		tbl.Rows = append(tbl.Rows, []string{label, strconv.Itoa(c.Files), strconv.FormatInt(c.Bytes, 10), newest})
	}
	if top.Files > 0 {
		row(top.Path+" (directly)", top)
	}
	for _, c := range r.s.Subdirs {
		row(c.Path, c)
	}
	if len(tbl.Rows) == 0 {
		return head
	}
	var b strings.Builder
	_ = tbl.Render(&b, format.RenderOpts{Top: topRows(), Full: flagFull, MoreHint: "--full or --top 0 lists every row"})
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	for i, l := range lines {
		lines[i] = "\n    " + strings.TrimRight(l, " ")
	}
	return head + strings.Join(lines, "")
}

func (r rmSummary) MarshalJSON() ([]byte, error) {
	row := func(c companion.ConfigRmSummaryRow) map[string]any {
		var newest any
		if c.Newest != nil {
			newest = clock.ISO(*c.Newest)
		}
		return map[string]any{"path": c.Path, "files": c.Files, "bytes": c.Bytes, "newest": newest}
	}
	subdirs := make([]map[string]any, 0, len(r.s.Subdirs))
	for _, c := range r.s.Subdirs {
		subdirs = append(subdirs, row(c))
	}
	return json.Marshal(map[string]any{"top_level": row(r.s.TopLevel), "subdirs": subdirs})
}

func configRmPreview(w io.Writer, dry *companion.ConfigRmResponse, note *planPolicyNote) error {
	p := dryRun("move a config path to the trash").
		with("path", dry.Path).
		with("kind", dry.Kind).
		with("files", dry.Files).
		with("bytes", dry.Bytes)
	if dry.Kind == "dir" {
		p.withIf(dry.Summary != nil, "summary", rmSummary{dry.Summary})
		shown := rmShown(len(dry.Moved))
		p.with("paths", pathList{all: dry.Moved, shown: shown})
		rmMore(p, shown, len(dry.Moved))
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
		with("moved", nonNilStrings(moved.Moved))
	if moved.Kind == "dir" && moved.Summary != nil {
		r.with("summary", rmSummary{moved.Summary})
	}
	r.with("loaded", moved.Loaded).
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
