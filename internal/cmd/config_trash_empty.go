package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
)

// flagTrashOlder is `config trash empty --older`, as typed.
var flagTrashOlder string

var configTrashEmptyCmd = &cobra.Command{
	Use:   "empty --older <dur>",
	Short: "Delete trash batches and restore records at least <dur> old, for good (dry-run by default)",
	Long: "Delete every trash batch and restore record at least --older old, through the companion. It is the one " +
		"command that deletes for good: nothing in the trash expires by itself, and what this removes cannot be " +
		"restored. --older is required and takes --since's spelling (90m, 12h, 30d); 0 means everything. A " +
		"batch is aged by the time config rm moved it, a damaged one by its directory's modification time.\n\n" +
		"Without --confirm it lists exactly what would go, oldest first: each batch's id, original path, age, " +
		"files and bytes, each restore record, the totals, and how many younger items stay. The confirmed run " +
		"never deletes more than its dry run listed.",
	Args: takesNone(),
	RunE: func(cmd *cobra.Command, _ []string) error {
		if !cmd.Flags().Changed("older") {
			return errors.New("config trash empty: --older is required: how old a batch must be to go for good " +
				"(90m, 12h, 30d; 0 for everything)")
		}
		return runConfigTrashEmpty(cmd.Context(), cmd.OutOrStdout(), flagTrashOlder)
	},
}

func init() {
	durationStringVar(configTrashEmptyCmd.Flags(), &flagTrashOlder, "older", "", "delete what is at least this old: 90m, 12h, 30d; 0 for everything (required)")
	configTrashEmptyCmd.Flags().BoolVar(&flagConfigConfirm, "confirm", false, "actually delete them for good (default is dry-run)")
	configTrashCmd.AddCommand(configTrashEmptyCmd)
}

// trashEmptyRaise is what the confirmed run adds to its threshold on top of
// the whole seconds since its dry run was sent (D-323): one more than the
// request layer's headroom (reqmap.TrashEmptyHeadroom), so a run the CLI
// sends is never refused for a rounding the two sides make differently.
const trashEmptyRaise = reqmap.TrashEmptyHeadroom + 1

// parseTrashOlder is --older in whole seconds, rounded up (D-323): --since's
// spelling, 0 allowed, a negative value refused.
func parseTrashOlder(s string) (int64, error) {
	d, err := parseDuration(strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("config trash empty: --older %q: %w (use 90m, 12h, 30d; 0 for everything)", s, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("config trash empty: --older %q is negative: give how old a batch must be, 0 for everything", s)
	}
	return int64((d + time.Second - 1) / time.Second), nil
}

func runConfigTrashEmpty(ctx context.Context, w io.Writer, older string) error {
	seconds, err := parseTrashOlder(older)
	if err != nil {
		return err
	}
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	sent := time.Now()
	dry, err := cc.EmptyTrash(ctx, seconds, true)
	if err != nil {
		return trashEmptyError(err, false)
	}
	note, err := checkWritePlan(ctx, w, !flagConfigConfirm, trashEmptyPlan(dry))
	if err != nil {
		return err
	}
	nothing := len(dry.Batches) == 0 && len(dry.Records) == 0
	if !flagConfigConfirm {
		return trashEmptyPreview(w, older, dry, note, nothing)
	}
	if nothing {
		return done("empty the trash").
			with("older_than_seconds", seconds).
			with("batches", []companion.TrashEmptyBatch{}).
			with("records", []companion.TrashEmptyRecord{}).
			with("files", 0).
			with("bytes", 0).
			with("kept", dry.Kept).
			text("nothing in the trash is at least %s old", older).
			render(w)
	}
	// Raised by the seconds since the dry run was sent, so nothing that aged
	// into the threshold since, and nothing config rm added since, goes.
	elapsed := int64((time.Since(sent) + time.Second - 1) / time.Second)
	got, err := cc.EmptyTrash(ctx, seconds+elapsed+trashEmptyRaise, false)
	if err != nil {
		return trashEmptyError(err, true)
	}
	return trashEmptyResult(ctx, w, cc, dry, got)
}

// trashEmptyPlan is what the policy checks (D-324): delete on every batch
// directory, its manifest and its original path, and every record the dry run
// lists, plus the read of every file its answer is. It is reqmap's own
// mapping of the answer, so the plan and the request layer agree.
func trashEmptyPlan(dry *companion.TrashEmptyResponse) *writePlan {
	p := newWritePlan("empty the trash")
	batches := make([]reqmap.TrashEmptyBatch, 0, len(dry.Batches))
	for _, b := range dry.Batches {
		batches = append(batches, reqmap.TrashEmptyBatch{Trash: b.Trash, Path: derefString(b.Path)})
	}
	records := make([]string, 0, len(dry.Records))
	for _, r := range dry.Records {
		records = append(records, r.Record)
	}
	checks, err := reqmap.TrashEmptyChecks(batches, records)
	if err != nil {
		p.failClosed = append(p.failClosed, enforce.Denial{
			Resource: "file:.hactl_backups/trash", Verb: "delete", Rule: "fail-closed: unmappable resource: " + err.Error(),
		})
		return p
	}
	return p.addChecks(checks)
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// trashEmptyError passes the companion's refusal through verbatim (D-323, as
// D-266) and names the update an old companion needs (D-322). A confirmed
// deletion that failed on a 5xx or in transit may have deleted part: it is
// never retried, and the error says where to look.
func trashEmptyError(err error, confirmed bool) error {
	var denied *enforce.DeniedError
	if errors.As(err, &denied) {
		return err
	}
	if old := companionLacksRoute(err, "POST", "/v1/config/trash/empty", "v2026.11.5"); old != nil {
		return old
	}
	out := companionFailure("config trash empty", err)
	if status, ok := haapi.HTTPStatus(err); confirmed && (!ok || status >= 500) {
		out.text += " — part of it may have happened: check hactl config trash ls before running it again"
	}
	return out
}

// trashAge is an age in its largest whole unit: 32d, 5h, 12m, 30s.
func trashAge(seconds int64) string {
	switch {
	case seconds >= 86400:
		return fmt.Sprintf("%dd", seconds/86400)
	case seconds >= 3600:
		return fmt.Sprintf("%dh", seconds/3600)
	case seconds >= 60:
		return fmt.Sprintf("%dm", seconds/60)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}

// trashEmptyBatches is the dry run's batches: in the text a count, then one
// aligned line per batch; in JSON the companion's rows as it gave them.
type trashEmptyBatches []companion.TrashEmptyBatch

func (l trashEmptyBatches) String() string {
	rows := make([][]string, 0, len(l))
	for _, b := range l {
		rows = append(rows, []string{b.TrashID, trashBatchWhat(b), trashAge(b.AgeSeconds), plural(b.Files, "file"), fmt.Sprintf("%d bytes", b.Bytes)})
	}
	return strconv.Itoa(len(l)) + alignedRows(rows)
}

func (l trashEmptyBatches) MarshalJSON() ([]byte, error) {
	if l == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]companion.TrashEmptyBatch(l))
}

// trashEmptyRecords is trashEmptyBatches for restore records.
type trashEmptyRecords []companion.TrashEmptyRecord

func (l trashEmptyRecords) String() string {
	rows := make([][]string, 0, len(l))
	for _, r := range l {
		rows = append(rows, []string{r.TrashID, r.Record, trashAge(r.AgeSeconds), fmt.Sprintf("%d bytes", r.Bytes)})
	}
	return strconv.Itoa(len(l)) + alignedRows(rows)
}

func (l trashEmptyRecords) MarshalJSON() ([]byte, error) {
	if l == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]companion.TrashEmptyRecord(l))
}

// trashBatchWhat is a batch's original path, or its problem when damaged.
func trashBatchWhat(b companion.TrashEmptyBatch) string {
	switch {
	case b.Path != nil:
		return *b.Path
	case b.Problem != nil:
		return "problem: " + *b.Problem
	default:
		return "-"
	}
}

// alignedRows is one indented line per row, columns padded to their widest
// cell and separated by two spaces; the last column is never padded.
func alignedRows(rows [][]string) string {
	var widths []int
	for _, row := range rows {
		for i, cell := range row {
			if i >= len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], len([]rune(cell)))
		}
	}
	var b strings.Builder
	for _, row := range rows {
		b.WriteString("\n   ")
		for i, cell := range row {
			b.WriteString(" ")
			b.WriteString(cell)
			if i < len(row)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-len([]rune(cell))+1))
			}
		}
	}
	return b.String()
}

// keptCount is what stays: `3 (younger than 30d)` in the text, 3 in JSON.
type keptCount struct {
	n     int
	older string
}

func (k keptCount) String() string               { return fmt.Sprintf("%d (younger than %s)", k.n, k.older) }
func (k keptCount) MarshalJSON() ([]byte, error) { return json.Marshal(k.n) }

func trashEmptyPreview(w io.Writer, older string, dry *companion.TrashEmptyResponse, note *planPolicyNote, nothing bool) error {
	p := dryRun("empty the trash of what is at least "+older+" old").
		with("older", older).
		with("older_than_seconds", dry.OlderThanSeconds).
		with("batches", trashEmptyBatches(dry.Batches)).
		with("records", trashEmptyRecords(dry.Records)).
		with("files", dry.Files).
		with("bytes", dry.Bytes).
		with("kept", keptCount{n: dry.Kept, older: older}).
		withPolicy(note).
		withHint("use --confirm to delete them for good")
	if nothing {
		p.withHint("nothing in the trash is at least " + older + " old")
		if !flagJSON {
			_, err := fmt.Fprintln(w, "nothing in the trash is at least "+older+" old")
			return err
		}
	}
	return p.render(w)
}

// trashEmptyResult reports the deletion and reads the trash back (H-12,
// D-323): the answer must name nothing outside the dry run's plan, and the
// trash must no longer list a deleted batch. Either is a warning and exit 1.
func trashEmptyResult(ctx context.Context, w io.Writer, cc *companion.Client, dry, got *companion.TrashEmptyResponse) error {
	r := done("empty the trash").
		with("older_than_seconds", got.OlderThanSeconds).
		with("batches", trashEmptyBatches(got.Batches)).
		with("records", trashEmptyRecords(got.Records)).
		with("files", got.Files).
		with("bytes", got.Bytes).
		with("kept", got.Kept)
	r.text("deleted %s and %s from the trash (%s, %d bytes)",
		plural(len(got.Batches), "batch"), plural(len(got.Records), "record"), plural(got.Files, "file"), got.Bytes)
	planned := map[string]bool{}
	for _, b := range dry.Batches {
		planned["batch "+b.TrashID] = true
	}
	for _, rec := range dry.Records {
		planned["record "+rec.TrashID] = true
	}
	var outside []string
	for _, b := range got.Batches {
		r.text("  %s  %s", b.TrashID, trashBatchWhat(b))
		if !planned["batch "+b.TrashID] {
			outside = append(outside, "batch "+b.TrashID)
		}
	}
	for _, rec := range got.Records {
		r.text("  %s  %s", rec.TrashID, rec.Record)
		if !planned["record "+rec.TrashID] {
			outside = append(outside, "record "+rec.TrashID)
		}
	}
	r.text("kept: %d", got.Kept)
	if stayed := len(dry.Batches) + len(dry.Records) - (len(got.Batches) + len(got.Records) - len(outside)); stayed > 0 {
		// The raise keeps what aged into the threshold since the dry run; an
		// item just moved, with --older 0, is younger than the raise too.
		r.text("not deleted: %s the dry run listed, younger than the %d seconds the deletion was sent with "+
			"(--older raised by the seconds since the dry run); run it again", plural(stayed, "item"), got.OlderThanSeconds)
	}
	if len(outside) > 0 {
		r.warn("the deletion took %s, which its dry run, the plan the policy checked, did not list", strings.Join(outside, ", "))
	}
	list, err := cc.ListTrash(ctx)
	switch {
	case err != nil:
		r.warn("reading the trash back failed (%v)", err)
	default:
		r.with("in_trash", len(list.Batches))
		var still []string
		for _, b := range got.Batches {
			if slices.ContainsFunc(list.Batches, func(t companion.TrashBatch) bool { return t.TrashID == b.TrashID }) {
				still = append(still, b.TrashID)
			}
		}
		if len(still) > 0 {
			r.warn("the trash still lists %s after the deletion", strings.Join(still, ", "))
		}
		r.text("in the trash: %s", plural(len(list.Batches), "batch"))
	}
	if err := r.render(w); err != nil {
		return err
	}
	if len(r.warnings) > 0 {
		return errors.New("config trash empty: the deletion answered, with " + plural(len(r.warnings), "warning") + " (see above)")
	}
	return nil
}
