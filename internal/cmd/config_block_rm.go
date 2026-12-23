package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
)

// configBlockRmCmd removes one YAML key or list item from a config file,
// byte for byte, through the companion (#201 PR 3, D-320..D-322). The
// companion decides what may go and proves the cut (companion D-11, C-14);
// hactl previews its dry run, checks the plan the arguments name, sends the
// removal once and reads the file back.
var configBlockRmCmd = &cobra.Command{
	Use:   "block-rm <file> <yaml_path>",
	Short: "Remove one YAML key or list item from a config file (dry-run by default)",
	Long: "Remove one YAML key, with its value, or one list item, at any depth, from a config file, through the " +
		"companion. No other byte of the file changes. The address is the one 'hactl ref scan' prints in its path " +
		"column (shell_command.old_backup, sensor[0], [3].sensor[0]), matched against the file's own keys. The " +
		"companion refuses typed config (automations, scripts, template entities, helpers: their own delete " +
		"command is named), a removal that would need the file re-written, the last entry of a mapping or list, " +
		"the only top-level entry, secrets.yaml, .storage, hactl/ and .hactl_backups; its reason is printed as it " +
		"gave it. A file Home Assistant loads is checked with check_config before and after the write, and a new " +
		"error or warning line restores the backup.\n\n" +
		"Without --confirm it prints exactly what would go: the lines, the comments above the node, the domain, " +
		"the files Home Assistant would stop loading, and when the removal takes effect.",
	Args: takes(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runConfigBlockRm(cmd.Context(), cmd.OutOrStdout(), args[0], args[1])
	},
}

func init() {
	configBlockRmCmd.Flags().BoolVar(&flagConfigConfirm, "confirm", false, "actually remove the node (default is dry-run)")
	configCmd.AddCommand(configBlockRmCmd)
}

const configBlockRmAction = "remove a YAML node from a config file"

func runConfigBlockRm(ctx context.Context, w io.Writer, file, key string) error {
	if strings.TrimSpace(file) == "" {
		return fmt.Errorf("config block-rm: %q names no file inside the config directory", file)
	}
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("config block-rm: %q names no YAML node; give the address ref scan prints", key)
	}
	// The plan is known from the arguments (D-321): checked before anything
	// is sent, the companion not even reached, so a denied file — hactl/
	// under every profile (D-268) — is refused here, with no request.
	note, err := checkWritePlan(ctx, w, !flagConfigConfirm, configBlockRmPlan(file))
	if err != nil {
		return err
	}
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	if !flagConfigConfirm {
		dry, derr := cc.RemoveConfigBlock(ctx, file, key, true)
		if derr != nil {
			return configBlockRmError(file, derr, false)
		}
		return configBlockRmPreview(w, dry, note)
	}
	// The confirmed run sends no dry run first: the companion plans again and
	// refuses with the dry run's answer (D-320). The raw read before is what
	// the read-back compares against.
	before, beforeErr := cc.ReadConfigFileRaw(ctx, file)
	got, err := cc.RemoveConfigBlock(ctx, file, key, false)
	if err != nil {
		return configBlockRmError(file, err, true)
	}
	return configBlockRmResult(ctx, w, cc, got, before, beforeErr)
}

// configBlockRmPlan is what the policy checks (D-321): edit file:<file> and a
// whole read of it. A path the grammar cannot address is refused fail-closed,
// never canonicalised.
func configBlockRmPlan(file string) *writePlan {
	p := newWritePlan(configBlockRmAction)
	checks, err := reqmap.ConfigBlockRmChecks(file)
	if err != nil {
		p.failClosed = append(p.failClosed, enforce.Denial{
			Resource: "file:" + file, Verb: "edit", Rule: "fail-closed: unmappable resource: " + err.Error(),
		})
		return p
	}
	return p.addChecks(checks)
}

// configBlockRmError passes the companion's refusal through verbatim (D-320,
// as D-266), names the update an old companion needs (D-322), and says where
// to look when a confirmed removal failed on a 5xx or in transit: it is never
// retried, and the file may already be written.
func configBlockRmError(file string, err error, confirmed bool) error {
	var denied *enforce.DeniedError
	if errors.As(err, &denied) {
		return err
	}
	if old := companionLacksRoute(err, "DELETE", "/v1/config/block", "v2026.11.5"); old != nil {
		return old
	}
	out := companionFailure("config block-rm "+file, err)
	if status, ok := haapi.HTTPStatus(err); confirmed && (!ok || status >= 500) {
		out.text += " — the removal may have happened: check " + file + " and its backups in " +
			blockRmBackupDir(file) + " before running it again"
	}
	return out
}

// companionFailure is the companion's failure under the command's action: the
// request, its status, and the companion's own message, which the companion
// client took out of its error envelope (D-330) and left otherwise untouched
// (D-266).
func companionFailure(action string, err error) *configRmFailedError {
	return &configRmFailedError{
		err: err, text: fmt.Sprintf("%s: %v", action, err),
		// A route's own 404 names what the caller referred to; aiohttp's
		// bare one is a companion without the route (companionLacksRoute).
		miss: isNotFound(err) && !isBareRouteMiss(err),
	}
}

// isBareRouteMiss is aiohttp's own 404 — no route at that path — whose text no
// route of the companion writes.
func isBareRouteMiss(err error) bool {
	var se *haapi.HTTPStatusError
	return errors.As(err, &se) && se.Status == http.StatusNotFound && se.Body == "404: Not Found"
}

// companionLacksRoute is the error for a companion that does not serve the
// route at all (D-322): aiohttp's own 404 or 405, with aiohttp's own text,
// which no route of the companion writes. A route's own 404 ("<key> is not in
// <file>") carries its own text and is not this.
func companionLacksRoute(err error, method, route, since string) error {
	var se *haapi.HTTPStatusError
	if !errors.As(err, &se) {
		return nil
	}
	msg := se.Body
	if (se.Status == http.StatusNotFound && msg == "404: Not Found") ||
		(se.Status == http.StatusMethodNotAllowed && msg == "405: Method Not Allowed") {
		return &configRmFailedError{err: err, text: fmt.Sprintf(
			"this companion does not serve %s %s: it needs hactl-companion %s or later; update the add-on",
			method, route, since)}
	}
	return nil
}

// blockRmBackupDir is where the companion writes a file's backup: the
// .hactl_backups directory beside it (companion make_backup).
func blockRmBackupDir(file string) string {
	if dir := path.Dir(file); dir != "." {
		return dir + "/.hactl_backups/"
	}
	return ".hactl_backups/"
}

// optString is a string the companion may send as null: nil stays nil, so
// the text says "(none)" and JSON keeps the null.
func optString(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// lineSpan is the removal's lines: `41–43` in the text, [41, 43] in JSON.
type lineSpan []int

func (l lineSpan) String() string {
	switch len(l) {
	case 2:
		if l[0] == l[1] {
			return strconv.Itoa(l[0])
		}
		return fmt.Sprintf("%d–%d", l[0], l[1])
	default:
		return fmt.Sprint([]int(l))
	}
}

// removedText is the removed bytes: in the text a line count, then each line
// after a `-` (the diff house style), the whole text and never cut; in JSON
// the companion's string as it gave it.
type removedText string

func (r removedText) String() string {
	lines := strings.Split(strings.TrimSuffix(string(r), "\n"), "\n")
	var b strings.Builder
	b.WriteString(plural(len(lines), "line"))
	for _, line := range lines {
		b.WriteString("\n    -" + strings.TrimSuffix(line, "\r"))
	}
	return b.String()
}

// plural is a count and its noun: "1 line", "3 lines", "2 batches".
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	if strings.HasSuffix(noun, "ch") {
		return fmt.Sprintf("%d %ses", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func configBlockRmValidation(dry *companion.ConfigBlockRmResponse) string {
	if dry.Loaded {
		return "check_config before and after the write — a new error or warning line restores the backup"
	}
	return "none — Home Assistant does not load " + dry.Path + ", so it is written without check_config"
}

func configBlockRmPreview(w io.Writer, dry *companion.ConfigBlockRmResponse, note *planPolicyNote) error {
	return dryRun(configBlockRmAction).
		with("path", dry.Path).
		with("key", dry.Key).
		with("domain", optString(dry.Domain)).
		with("loaded", dry.Loaded).
		with("lines", lineSpan(dry.Lines)).
		with("comments", dry.Comments).
		with("removed", removedText(dry.Removed)).
		// recreatedList is a path list that says "none" when empty.
		with("orphaned", recreatedList(nonNilStrings(dry.Orphaned))).
		with("validation", configBlockRmValidation(dry)).
		with("takes_effect", dry.TakesEffect).
		withPolicy(note).
		withHint("nothing was written; use --confirm to remove it").
		render(w)
}

// readBack values (the manual's `read_back`).
const (
	readBackOK            = "ok"
	readBackDiffers       = "differs"
	readBackChangedBefore = "changed_before"
	readBackFailed        = "failed"
)

// configBlockRmResult reports the removal and reads the file back (H-12,
// D-320): read raw again, it must be the text read before the removal with
// lines first..last cut out, and those lines must be the removed text. Any
// disagreement is a warning and exit 1.
func configBlockRmResult(ctx context.Context, w io.Writer, cc *companion.Client, got *companion.ConfigBlockRmResponse,
	before *companion.ConfigFileResponse, beforeErr error,
) error {
	backup := blockRmBackupDir(got.Path) + got.Backup
	span := lineSpan(got.Lines)
	r := done(configBlockRmAction).
		with("path", got.Path).
		with("key", got.Key).
		with("domain", optString(got.Domain)).
		with("loaded", got.Loaded).
		with("lines", span).
		with("comments", got.Comments).
		with("removed", got.Removed).
		with("orphaned", nonNilStrings(got.Orphaned)).
		with("validation", configBlockRmValidation(got)).
		with("takes_effect", got.TakesEffect).
		with("validated", got.Validated).
		with("backup", backup)
	comments := ""
	if got.Comments > 0 {
		comments = ", " + plural(got.Comments, "comment")
	}
	r.text("removed %s from %s (lines %s%s)", got.Key, got.Path, span, comments)
	switch {
	case got.Validated:
		r.text("validated: yes — check_config found no new error or warning line")
	case got.Loaded:
		r.text("validated: no — this deployment has no config validator")
	default:
		r.text("validated: no — Home Assistant does not load it")
	}
	r.text("backup: %s", backup)
	r.text("takes effect: %s", got.TakesEffect)
	for _, f := range got.Orphaned {
		r.text("orphaned: %s — Home Assistant no longer loads it; remove it with: hactl config rm %s", f, f)
	}

	readBack := readBackOK
	switch {
	case beforeErr != nil:
		readBack = readBackFailed
		r.warn("reading %s before the removal failed (%v), so nothing tells whether it holds what the removal answered", got.Path, beforeErr)
	default:
		expected, ok := withoutLines(before.Content, got.Lines, got.Removed)
		after, err := cc.ReadConfigFileRaw(ctx, got.Path)
		switch {
		case !ok:
			readBack = readBackChangedBefore
			r.warn("%s changed between hactl's read and the removal: lines %s of the text read before are not the removed text", got.Path, span)
		case err != nil:
			readBack = readBackFailed
			r.warn("reading %s back failed (%v)", got.Path, err)
		case after.Content != expected:
			readBack = readBackDiffers
			r.warn("%s does not hold its text before without the removed lines (%d bytes read back, %d expected)",
				got.Path, len(after.Content), len(expected))
		default:
			r.text("read back: %s holds its text before, without the removed lines", got.Path)
		}
	}
	r.with("read_back", readBack)
	if err := r.render(w); err != nil {
		return err
	}
	if readBack != readBackOK {
		return fmt.Errorf("config block-rm %s: the removal answered, and the read-back is %s (see the warning)", got.Path, readBack)
	}
	return nil
}

// withoutLines is text with its 1-based lines first..last cut out, and
// whether those lines were exactly removed.
func withoutLines(text string, span []int, removed string) (string, bool) {
	if len(span) != 2 || span[0] < 1 || span[1] < span[0] {
		return "", false
	}
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if span[1] > len(lines) {
		return "", false
	}
	if strings.Join(lines[span[0]-1:span[1]], "") != removed {
		return "", false
	}
	return strings.Join(lines[:span[0]-1], "") + strings.Join(lines[span[1]:], ""), true
}
