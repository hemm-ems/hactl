package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
)

// configWriteCmd writes one whole YAML config file (D-407, reopening D-81 and
// D-264 for PUT /v1/config/file).
var configWriteCmd = &cobra.Command{
	Use:   "write <file> -f <local.yaml>",
	Short: "Write a whole YAML config file (dry-run by default)",
	Long: "Write <file> in the config directory, new or existing, with the content of a local file, through the " +
		"companion. Without --confirm it prints the diff. The --confirm run is refused when the file changed " +
		"since that preview. The old file is backed up, check_config runs before and after, and a new error or " +
		"warning line undoes the write. secrets.yaml, .storage, hactl/ and .hactl_backups are refused, and so is " +
		"a file that is not *.yaml or *.yml.",
	Args: takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		local, err := cmd.Flags().GetString("file")
		if err != nil {
			return err
		}
		if local == "" {
			return errors.New("config write: -f <local.yaml> is required")
		}
		content, err := os.ReadFile(filepath.Clean(local))
		if err != nil {
			return fmt.Errorf("config write: %w", err)
		}
		return runConfigFileWrite(cmd, args, configFileWrite{
			action: "write a config file", command: "config write " + args[0], file: args[0], method: "PUT", route: "/v1/config/file",
			send: func(ctx context.Context, cc *companion.Client, base string, dry bool) (*configFileAnswer, error) {
				got, err := cc.WriteConfigFile(ctx, args[0], string(content), base, dry)
				if err != nil {
					return nil, err
				}
				return &configFileAnswer{diff: got.Diff, base: got.BaseSHA256, validated: got.Validated, backup: got.Backup}, nil
			},
		})
	},
}

// configRestoreCmd lists a config file's backups and writes one back (D-407).
var configRestoreCmd = &cobra.Command{
	Use:   "restore <file>",
	Short: "List a config file's backups, or write one back (dry-run by default)",
	Long: "Without --backup, list the backups the companion keeps of <file>, newest first. Read-only.\n\n" +
		"With --backup <name>, write that one back over the file. Without --confirm it prints the diff. The file " +
		"as it is now is backed up first, so a restore can itself be undone; check_config runs before and after, " +
		"and a new error or warning line undoes it.",
	Args: takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name, err := cmd.Flags().GetString("backup")
		if err != nil {
			return err
		}
		if name == "" {
			if flagConfigConfirm {
				return fmt.Errorf("config restore: name the backup with --backup; list them with: hactl config restore %s", args[0])
			}
			return runConfigBackups(cmd.Context(), cmd.OutOrStdout(), args[0])
		}
		return runConfigFileWrite(cmd, args, configFileWrite{
			action: "restore a config file", command: "config restore " + args[0], file: args[0], method: "POST",
			route: "/v1/config/backups/restore", from: name,
			send: func(ctx context.Context, cc *companion.Client, base string, dry bool) (*configFileAnswer, error) {
				got, err := cc.RestoreConfigBackup(ctx, args[0], name, base, dry)
				if err != nil {
					return nil, err
				}
				a := &configFileAnswer{diff: got.Diff, base: got.BaseSHA256, validated: got.Validated}
				if got.Replaced != nil {
					a.backup = *got.Replaced
				}
				return a, nil
			},
		})
	},
}

func init() {
	configWriteCmd.Flags().BoolVar(&flagConfigConfirm, "confirm", false, "actually write the file (default is dry-run)")
	configWriteCmd.Flags().StringP("file", "f", "", "local YAML file with the new content")
	configRestoreCmd.Flags().BoolVar(&flagConfigConfirm, "confirm", false, "actually write the backup back (default is dry-run)")
	configRestoreCmd.Flags().String("backup", "", "the backup to write back, as the listing names it")
	configCmd.AddCommand(configWriteCmd, configRestoreCmd)
}

func runConfigBackups(ctx context.Context, w io.Writer, file string) error {
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	list, err := cc.ListConfigBackups(ctx, file)
	if err != nil {
		return configWriteError("config restore "+file, err, "GET", "/v1/config/backups", "")
	}
	if len(list.Backups) == 0 {
		return emitEmptyList(w, list.Path+" has no backup")
	}
	if flagJSON {
		return writeJSON(w, list.Backups)
	}
	tbl := &format.Table{Headers: []string{"name", "bytes"}}
	for _, b := range list.Backups {
		tbl.Rows = append(tbl.Rows, []string{b.Name, strconv.FormatInt(b.Bytes, 10)})
	}
	return tbl.Render(w, format.RenderOpts{Full: true, Compact: true})
}

// configFileWrite is what differs between config write and config restore:
// both replace one whole file.
type configFileWrite struct {
	action, command, file, method, route string
	from                                 string // the backup written back, "" for config write
	send                                 func(ctx context.Context, cc *companion.Client, base string, dry bool) (*configFileAnswer, error)
}

type configFileAnswer struct {
	diff, base, backup string
	validated          bool
}

func runConfigFileWrite(cmd *cobra.Command, args []string, c configFileWrite) error {
	ctx, w := cmd.Context(), cmd.OutOrStdout()
	base := ""
	if flagConfigConfirm {
		base = previewBase(cmd, args)
	}
	// Whether the file exists is known only from a dry run, which is itself
	// checked as the edit; the plan is checked again as a create after it.
	note, err := configWritePlanCheck(ctx, w, c, base)
	if err != nil {
		return err
	}
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	if base == "" {
		dry, derr := c.send(ctx, cc, "", true)
		if derr != nil {
			return configWriteError(c.command, derr, c.method, c.route, "")
		}
		if dry.base == "" {
			return fmt.Errorf("%s: this companion cannot tell whether a file changed since its preview: it needs hactl-companion %s or later; update the add-on",
				c.command, configWriteSince)
		}
		if dry.base == companion.NoConfigFile {
			if note, err = configWritePlanCheck(ctx, w, c, dry.base); err != nil {
				return err
			}
		}
		if !flagConfigConfirm {
			if err = configFilePreview(w, c, dry, note); err != nil {
				return err
			}
			recordPreviewBase(cmd, args, dry.base)
			return nil
		}
		base = dry.base
	}
	got, err := c.send(ctx, cc, base, false)
	if err != nil {
		return configWriteError(c.command, err, c.method, c.route, c.file)
	}
	return configFileResult(ctx, w, cc, c, got, base == companion.NoConfigFile)
}

func configWritePlanCheck(ctx context.Context, w io.Writer, c configFileWrite, base string) (*planPolicyNote, error) {
	checks, err := reqmap.ConfigWriteChecks(c.file, base == companion.NoConfigFile)
	return checkWritePlan(ctx, w, !flagConfigConfirm, configFilePlan(c.action, c.file, checks, err))
}

func configFilePreview(w io.Writer, c configFileWrite, dry *configFileAnswer, note *planPolicyNote) error {
	p := dryRun(c.action).
		with("path", c.file).
		withIf(c.from != "", "from_backup", c.from).
		with("new_file", dry.base == companion.NoConfigFile).
		withJSONOnly("diff_text", dry.diff)
	if dry.diff == "" {
		p.withBody([]string{"no change: the file holds this text already"})
	} else {
		p.withBody(strings.Split(strings.TrimSuffix(dry.diff, "\n"), "\n"))
	}
	return p.withPolicy(note).withHint("nothing was written; use --confirm to write it").render(w)
}

// configFileResult reports the write and reads it back (H-12): a second dry
// run of the same content must find nothing left to change.
func configFileResult(ctx context.Context, w io.Writer, cc *companion.Client, c configFileWrite, got *configFileAnswer, isNew bool) error {
	r := done(c.action).
		with("path", c.file).
		withIf(c.from != "", "from_backup", c.from).
		with("new_file", isNew).
		with("validated", got.validated)
	if c.from != "" {
		r.text("restored %s from %s", c.file, c.from)
	} else {
		r.text("wrote %s", c.file)
	}
	r.text("%s", validatedLine(got.validated, true))
	if got.backup != "" {
		backup := blockRmBackupDir(c.file) + got.backup
		r.with("backup", backup).text("backup: %s", backup)
	}
	r.text("takes effect: after a restart of Home Assistant or a reload of what changed")

	readBack := readBackOK
	after, err := c.send(ctx, cc, "", true)
	switch {
	case err != nil:
		readBack = readBackFailed
		r.warn("reading %s back failed (%v)", c.file, err)
	case after.diff != "" || after.base == companion.NoConfigFile:
		readBack = readBackDiffers
		r.warn("%s does not hold what was written", c.file)
	default:
		r.text("read back: %s holds what was written", c.file)
	}
	return finishReadBack(w, r.with("read_back", readBack), c.command, readBack)
}
