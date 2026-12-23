package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
	"github.com/hemm-ems/hactl/internal/resolve"
)

// configSplitCmd takes an overgrown config file apart, one top-level block at
// a time (D-407). The companion moves the block's own bytes and proves that
// Home Assistant loads the same config (companion C-25); hactl lists,
// previews, sends the split once and reads both files back.
var configSplitCmd = &cobra.Command{
	Use:   "split <file> [<key>]",
	Short: "Move a top-level block of a config file into its own file (dry-run by default)",
	Long: "Without <key>, list the file's top-level blocks: where each could go, or why it stays. Read-only.\n\n" +
		"With <key>, move that block into a file of its own and leave '<key>: !include <file>' in its place, " +
		"through the companion. The block's text is moved as it is, comments included, less its indentation. The " +
		"companion refuses a move after which Home Assistant would load anything else than before, a new file " +
		"that exists already, a block that is an !include, a single value or in flow style, and homeassistant:; " +
		"its reason is printed as it gave it. A file Home Assistant loads is checked with check_config before and " +
		"after, and a new error or warning line undoes both files.",
	Args: takesBetween(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		to, err := cmd.Flags().GetString("to")
		if err != nil {
			return err
		}
		if len(args) == 1 {
			if flagConfigConfirm || to != "" {
				return errors.New("config split: name the block to move: hactl config split <file> <key>")
			}
			return runConfigSplitList(cmd.Context(), cmd.OutOrStdout(), args[0])
		}
		return runConfigSplit(cmd, args, to)
	},
}

func init() {
	configSplitCmd.Flags().BoolVar(&flagConfigConfirm, "confirm", false, "actually move the block (default is dry-run)")
	configSplitCmd.Flags().String("to", "", "the new file, relative to the config directory (default: the one the listing names)")
	configCmd.AddCommand(configSplitCmd)
}

const (
	configSplitAction = "move a block into its own file"
	// configWriteSince is the first companion that serves split, backups and
	// base_sha256.
	configWriteSince = "v2026.12.4"
)

func runConfigSplitList(ctx context.Context, w io.Writer, file string) error {
	list, err := configSplitListing(ctx, file)
	if err != nil {
		return err
	}
	if flagJSON {
		return writeJSON(w, list)
	}
	if _, err := fmt.Fprintf(w, "%s: %s, %s\n", list.Path, plural(list.Lines, "line"), plural(len(list.Blocks), "block")); err != nil {
		return err
	}
	for _, key := range list.Duplicates {
		_, _ = fmt.Fprintf(w, "warning: %s: is there more than once; Home Assistant loads only the last one. Merge them before splitting\n", key)
	}
	tbl := &format.Table{Headers: []string{"key", "line", "lines", "split", "to", "reason"}}
	for _, b := range list.Blocks {
		tbl.Rows = append(tbl.Rows, []string{
			b.Key, strconv.Itoa(b.Line), strconv.Itoa(b.Lines), cellYesNo(&b.Recommended), cellString(b.Target), cellString(b.Reason),
		})
	}
	return tbl.Render(w, format.RenderOpts{Full: true, Compact: true})
}

func configSplitListing(ctx context.Context, file string) (*companion.ConfigSplitListing, error) {
	cc, err := connectCompanion(ctx)
	if err != nil {
		return nil, err
	}
	list, err := cc.ConfigSplitListing(ctx, file)
	if err != nil {
		return nil, configWriteError("config split "+file, err, "GET", "/v1/config/split", "")
	}
	return list, nil
}

// configSplitTarget is the file a split writes when --to names none: the one
// the listing gives, beside the source file.
func configSplitTarget(ctx context.Context, file, key string) (string, error) {
	list, err := configSplitListing(ctx, file)
	if err != nil {
		return "", err
	}
	for _, b := range list.Blocks {
		if b.Key != key {
			continue
		}
		if b.Target == nil {
			return "", fmt.Errorf("config split: %s in %s stays where it is: %s", key, list.Path, cellString(b.Reason))
		}
		if i := strings.LastIndex(list.Path, "/"); i >= 0 {
			return list.Path[:i+1] + *b.Target, nil
		}
		return *b.Target, nil
	}
	return "", fmt.Errorf("config split: %s is not a top-level key of %s; list them with: hactl config split %s: %w", key, list.Path, file, resolve.ErrNotFound)
}

func runConfigSplit(cmd *cobra.Command, args []string, to string) error {
	ctx, w, file, key := cmd.Context(), cmd.OutOrStdout(), args[0], args[1]
	if to == "" {
		var err error
		if to, err = configSplitTarget(ctx, file, key); err != nil {
			return err
		}
	}
	checks, cerr := reqmap.ConfigSplitChecks(file, to)
	note, err := checkWritePlan(ctx, w, !flagConfigConfirm, configFilePlan(configSplitAction, file, checks, cerr))
	if err != nil {
		return err
	}
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	fail := func(err error, check string) error {
		return configWriteError("config split "+file+" "+key, err, "POST", "/v1/config/split", check)
	}
	base := ""
	if flagConfigConfirm {
		base = previewBase(cmd, args)
	}
	if base == "" {
		dry, derr := cc.SplitConfig(ctx, file, key, to, "", true)
		if derr != nil {
			return fail(derr, "")
		}
		if !flagConfigConfirm {
			if err = configSplitPreview(w, dry, note); err != nil {
				return err
			}
			recordPreviewBase(cmd, args, dry.BaseSHA256)
			return nil
		}
		base = dry.BaseSHA256
	}
	got, err := cc.SplitConfig(ctx, file, key, to, base, false)
	if err != nil {
		return fail(err, file+" and "+to)
	}
	return configSplitResult(ctx, w, cc, got)
}

func configSplitPreview(w io.Writer, dry *companion.ConfigSplitResponse, note *planPolicyNote) error {
	return dryRun(configSplitAction).
		with("path", dry.Path).
		with("key", dry.Key).
		with("target", dry.Target).
		with("lines", lineSpan(dry.Lines)).
		with("include", dry.Include).
		with("lines_before", dry.LinesBefore).
		with("lines_after", dry.LinesAfter).
		with("loaded", dry.Loaded).
		with("content", addedText(dry.Moved)).
		with("validation", configFileValidation(dry.Path, dry.Loaded)).
		withPolicy(note).
		withHint("nothing was written; use --confirm to move it").
		render(w)
}

// configSplitResult reports the split and reads both files back (H-12).
func configSplitResult(ctx context.Context, w io.Writer, cc *companion.Client, got *companion.ConfigSplitResponse) error {
	backup := blockRmBackupDir(got.Path) + got.Backup
	r := done(configSplitAction).
		with("path", got.Path).
		with("key", got.Key).
		with("target", got.Target).
		with("lines", lineSpan(got.Lines)).
		with("include", got.Include).
		with("lines_before", got.LinesBefore).
		with("lines_after", got.LinesAfter).
		with("loaded", got.Loaded).
		with("validated", got.Validated).
		with("backup", backup)
	r.text("moved %s from %s (lines %s) to %s", got.Key, got.Path, lineSpan(got.Lines), got.Target)
	r.text("%s: %d lines, was %d", got.Path, got.LinesAfter, got.LinesBefore)
	r.text("%s", validatedLine(got.Validated, got.Loaded))
	r.text("backup: %s", backup)

	readBack := readBackOK
	target, terr := cc.ReadConfigFileRaw(ctx, got.Target)
	source, serr := cc.ReadConfigFileRaw(ctx, got.Path)
	switch {
	case terr != nil || serr != nil:
		readBack = readBackFailed
		r.warn("reading the two files back failed (%v)", errors.Join(terr, serr))
	case target.Content != got.Moved || !hasLine(source.Content, got.Include):
		readBack = readBackDiffers
		r.warn("%s or %s does not hold what the split answered", got.Path, got.Target)
	default:
		r.text("read back: both files hold what the split answered")
	}
	return finishReadBack(w, r.with("read_back", readBack), "config split "+got.Path, readBack)
}

func hasLine(text, line string) bool {
	for l := range strings.Lines(text) {
		if strings.TrimRight(l, "\r\n") == line {
			return true
		}
	}
	return false
}

// addedText is a new file's text: each line after a `+` in the text form, the
// companion's string in JSON.
type addedText string

func (a addedText) String() string {
	return strings.ReplaceAll(removedText(a).String(), "\n    -", "\n    +")
}

// configFilePlan is a config file write's plan from its checks; a path the
// grammar cannot address is refused fail-closed.
func configFilePlan(action, file string, checks []reqmap.Check, err error) *writePlan {
	p := newWritePlan(action)
	if err != nil {
		p.failClosed = append(p.failClosed, enforce.Denial{
			Resource: "file:" + file, Verb: "edit", Rule: "fail-closed: unmappable resource: " + err.Error(),
		})
		return p
	}
	return p.addChecks(checks)
}

func configFileValidation(file string, loaded bool) string {
	if loaded {
		return "check_config before and after the write — a new error or warning line undoes it"
	}
	return "none — Home Assistant does not load " + file + ", so it is written without check_config"
}

func validatedLine(validated, loaded bool) string {
	switch {
	case validated:
		return "validated: yes — check_config found no new error or warning line"
	case loaded:
		return "validated: no — this deployment has no config validator"
	default:
		return "validated: no — Home Assistant does not load it"
	}
}

// configWriteError passes the companion's refusal through verbatim (D-266),
// names the update an old companion needs, and, when check names files, says
// a confirmed write that failed on a 5xx or in transit may have happened.
func configWriteError(action string, err error, method, route, check string) error {
	var denied *enforce.DeniedError
	if errors.As(err, &denied) {
		return err
	}
	if old := companionLacksRoute(err, method, route, configWriteSince); old != nil {
		return old
	}
	out := companionFailure(action, err)
	if status, ok := haapi.HTTPStatus(err); check != "" && (!ok || status >= 500) {
		out.text += " — the write may have happened: check " + check + " before running it again"
	}
	return out
}

func finishReadBack(w io.Writer, r *writeResult, action, readBack string) error {
	if err := r.render(w); err != nil {
		return err
	}
	if readBack != readBackOK {
		return fmt.Errorf("%s: the write answered, and the read-back is %s (see the warning)", action, readBack)
	}
	return nil
}
