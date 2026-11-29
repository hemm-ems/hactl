package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
)

// configTrashCmd groups what reads and restores the trash config rm fills
// (#201, D-280..D-283).
var configTrashCmd = family(&cobra.Command{
	Use:   "trash",
	Short: "List and restore what config rm moved into the trash",
	Long: "List the batches config rm moved into the companion's trash, .hactl_backups/trash/, and move one " +
		"back to where it was.",
})

var configTrashLsCmd = &cobra.Command{
	Use:   "ls",
	Short: "List the trash, newest first",
	Long: "List every batch config rm left in the trash and no restore has closed, newest first: its id, when it " +
		"was moved, the original path, kind, files, bytes, whether the removal was validated, and whether a " +
		"restore can go ahead (ok, occupied, or problem: <reason> for a damaged batch). Read-only.",
	Args: takesNone(),
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runConfigTrashLs(cmd.Context(), cmd.OutOrStdout())
	},
}

var configTrashRestoreCmd = &cobra.Command{
	Use:   "restore <trash_id>",
	Short: "Move a trash batch back to its original path (dry-run by default)",
	Long: "Move a batch from the trash back to its original path with one rename, through the companion. It " +
		"never overwrites: something at the original path again, a damaged batch, bytes that no longer match " +
		"the manifest, or a batch restored already are refused, and the companion's reason is printed as it gave " +
		"it. A batch whose removal was validated, or a path Home Assistant would load now, is checked with " +
		"check_config before and after; a new error or warning line puts it back into the trash.\n\n" +
		"Without --confirm it prints what would come back: path, kind, files, bytes, the first 20 restored " +
		"paths, the directories recreated, and whether check_config runs.",
	Args: takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runConfigTrashRestore(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

func init() {
	configTrashRestoreCmd.Flags().BoolVar(&flagConfigConfirm, "confirm", false, "actually restore the batch (default is dry-run)")
	configTrashCmd.AddCommand(configTrashLsCmd, configTrashRestoreCmd)
	configCmd.AddCommand(configTrashCmd)
}

func runConfigTrashLs(ctx context.Context, w io.Writer) error {
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	list, err := cc.ListTrash(ctx)
	if err != nil {
		return configTrashError("config trash ls", err, "")
	}
	if len(list.Batches) == 0 {
		return emitEmptyList(w, "the trash is empty")
	}
	// --json is the companion's rows as it gave them (D-280): a field it did
	// not send stays absent, never a placeholder.
	if flagJSON {
		return writeJSON(w, list.Batches)
	}
	tbl := &format.Table{Headers: []string{"trash_id", "moved_at", "path", "kind", "files", "bytes", "validated", "status"}}
	for _, b := range list.Batches {
		tbl.Rows = append(tbl.Rows, []string{
			b.TrashID, cellString(b.MovedAt), cellString(b.Path), cellString(b.Kind),
			cellInt(b.Files), cellInt64(b.Bytes), cellYesNo(b.Validated), trashStatus(b),
		})
	}
	return tbl.Render(w, format.RenderOpts{Top: flagTop, Full: flagFull, Compact: true})
}

// trashStatus is whether a restore can go ahead, as far as the listing sees:
// a damaged batch's problem wins over an occupied path, since both refuse.
func trashStatus(b companion.TrashBatch) string {
	switch {
	case b.Problem != nil:
		return "problem: " + *b.Problem
	case b.Occupied != nil && *b.Occupied:
		return "occupied"
	default:
		return "ok"
	}
}

func cellString(s *string) string {
	if s == nil {
		return "-"
	}
	return *s
}

func cellInt(n *int) string {
	if n == nil {
		return "-"
	}
	return strconv.Itoa(*n)
}

func cellInt64(n *int64) string {
	if n == nil {
		return "-"
	}
	return strconv.FormatInt(*n, 10)
}

func cellYesNo(b *bool) string {
	switch {
	case b == nil:
		return "-"
	case *b:
		return "yes"
	default:
		return "no"
	}
}

func runConfigTrashRestore(ctx context.Context, w io.Writer, trashID string) error {
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	action := "config trash restore " + trashID
	dry, err := cc.RestoreTrash(ctx, trashID, true)
	if err != nil {
		return configTrashError(action, err, "")
	}
	note, err := checkWritePlan(w, !flagConfigConfirm, trashRestorePlan(dry))
	if err != nil {
		return err
	}
	if !flagConfigConfirm {
		return trashRestorePreview(w, dry, note)
	}
	restored, err := cc.RestoreTrash(ctx, trashID, false)
	if err != nil {
		return configTrashError(action, err, dry.Path)
	}
	return trashRestoreResult(ctx, w, cc, dry, restored)
}

// trashRestorePlan is what the policy checks (D-282): create file:<p> for the
// path the batch goes back to, every restored path and every recreated
// directory. It is reqmap's own mapping of the dry run's answer, so the
// preview and the request layer agree; a path the grammar cannot address is
// refused fail-closed, never canonicalised.
func trashRestorePlan(dry *companion.TrashRestoreResponse) *writePlan {
	p := newWritePlan("restore a config path from the trash")
	checks, err := reqmap.TrashRestoreChecks(dry.Path, dry.Restored, dry.Recreated)
	if err != nil {
		p.failClosed = append(p.failClosed, enforce.Denial{
			Resource: "file:" + dry.Path, Verb: "create", Rule: "fail-closed: unmappable resource: " + err.Error(),
		})
		return p
	}
	return p.addChecks(checks)
}

// configTrashError passes the companion's refusal through verbatim (D-280,
// D-266's mechanism), unwrapped from its error envelope. path is set for the
// confirmed restore only: a 400 there is the validation after the move (the
// dry run of the same body passed), which puts the batch back; a 5xx or a
// lost answer may have restored it, and it is never retried (D-283).
func configTrashError(action string, err error, path string) error {
	var denied *enforce.DeniedError
	if errors.As(err, &denied) {
		return err
	}
	out := &configRmFailedError{err: err, text: fmt.Sprintf("%s: %v", action, err)}
	var se *haapi.HTTPStatusError
	if errors.As(err, &se) {
		out.text = fmt.Sprintf("%s: %s %s: %d %s", action, se.Method, se.Path, se.Status, http.StatusText(se.Status))
		if msg := companionErrorMessage(se.Body); msg != "" {
			out.text += ": " + msg
		}
	}
	if path == "" {
		return out
	}
	switch status, ok := haapi.HTTPStatus(err); {
	case validationRefusalOf(err) == validationUnavailable:
		out.text += " — nothing changed: the batch is still in the trash (config trash ls lists it) and nothing was restored"
	case !ok || status >= 500:
		out.text += " — the restore may have happened: check hactl config trash ls and " + path + " before running it again"
	case status == http.StatusBadRequest:
		out.text += " — the batch is back in the trash (config trash ls lists it)"
	}
	return out
}

func trashRestorePreview(w io.Writer, dry *companion.TrashRestoreResponse, note *planPolicyNote) error {
	shown := dry.Restored
	if len(shown) > configRmShown {
		shown = shown[:configRmShown]
	}
	return dryRun("restore a config path from the trash").
		with("trash_id", dry.TrashID).
		with("path", dry.Path).
		with("kind", dry.Kind).
		with("files", dry.Files).
		with("bytes", dry.Bytes).
		with("restored", pathList{shown: shown, total: len(dry.Restored)}).
		withIf(len(dry.Restored) > len(shown), "more", fmt.Sprintf("and %d more", len(dry.Restored)-len(shown))).
		with("recreated", recreatedList(dry.Recreated)).
		with("loaded", dry.Loaded).
		with("validation", trashRestoreValidation(dry)).
		with("from", dry.Trash+"/"+dry.Path).
		withPolicy(note).
		withHint("use --confirm to restore it").
		render(w)
}

// recreatedList is the directories a restore creates again: "none" in the
// text, the list itself in JSON.
type recreatedList []string

func (l recreatedList) String() string {
	if len(l) == 0 {
		return "none"
	}
	return strings.Join(l, ", ")
}

func (l recreatedList) MarshalJSON() ([]byte, error) {
	return pathList{shown: l, total: len(l)}.MarshalJSON()
}

func trashRestoreValidation(dry *companion.TrashRestoreResponse) string {
	if dry.Loaded {
		return "check_config before and after the restore — the removal was validated or Home Assistant would " +
			"load " + dry.Path + " now; a new error or warning line puts it back into the trash"
	}
	return "none — the removal was not validated and Home Assistant does not load " + dry.Path +
		" now, so it is restored without check_config"
}

// trashRestoreResult reports the restore and reads it back through the
// companion (H-12, D-280): the path must hold what the restore answered, and
// the trash must no longer list the batch.
func trashRestoreResult(ctx context.Context, w io.Writer, cc *companion.Client, dry, got *companion.TrashRestoreResponse) error {
	record := got.Trash + ".restored.json"
	r := done("restore a config path from the trash").
		with("trash_id", got.TrashID).
		with("trash", got.Trash).
		with("path", got.Path).
		with("kind", got.Kind).
		with("files", got.Files).
		with("bytes", got.Bytes).
		with("restored", nonNilStrings(got.Restored)).
		with("recreated", nonNilStrings(got.Recreated)).
		with("loaded", got.Loaded).
		with("validated", got.Validated).
		with("record", record).
		text("restored %s (%s, %d files, %d bytes) from %s", got.Path, got.Kind, got.Files, got.Bytes, got.Trash)
	switch {
	case got.Validated:
		r.text("validated: yes — %s", validatedMeaning("restore"))
	case got.Loaded:
		r.text("validated: no — this deployment has no config validator")
	default:
		r.text("validated: no — check_config did not run (the removal was not validated and Home Assistant does not load it now)")
	}
	if len(got.Recreated) > 0 {
		r.text("recreated: %s", strings.Join(got.Recreated, ", "))
	}
	if got.Path != dry.Path || !slices.Equal(got.Restored, dry.Restored) || !slices.Equal(got.Recreated, dry.Recreated) {
		r.warn("the restore put back %s (%d paths); its dry run, which the policy checked, named %s (%d paths)",
			got.Path, len(got.Restored), dry.Path, len(dry.Restored))
	}
	tree, err := cc.ConfigTree(ctx, got.Path)
	switch {
	case err != nil:
		r.warn("reading %s back failed (%v)", got.Path, err)
	case tree.Kind != got.Kind || tree.Files != got.Files || tree.Bytes != got.Bytes:
		r.with("in_place", map[string]any{"files": tree.Files, "bytes": tree.Bytes})
		r.warn("%s holds a %s of %d files, %d bytes; the restore answered a %s of %d files, %d bytes",
			got.Path, tree.Kind, tree.Files, tree.Bytes, got.Kind, got.Files, got.Bytes)
	default:
		r.with("in_place", map[string]any{"files": tree.Files, "bytes": tree.Bytes})
		r.text("in place: %d files, %d bytes", tree.Files, tree.Bytes)
	}
	list, err := cc.ListTrash(ctx)
	switch {
	case err != nil:
		r.warn("reading the trash back failed (%v)", err)
	case slices.ContainsFunc(list.Batches, func(b companion.TrashBatch) bool { return b.TrashID == got.TrashID }):
		r.warn("the trash still lists %s after the restore", got.TrashID)
	}
	r.text("record: %s", record)
	return r.render(w)
}
