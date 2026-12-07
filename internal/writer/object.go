package writer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/hemm-ems/hactl/internal/backupfile"
	"github.com/hemm-ems/hactl/internal/companion"
)

// Kind is a family of config objects the Writer writes: one entry of
// automations.yaml or scripts.yaml, through the companion's single-entry
// route for it.
//
// Every write of every kind runs the same steps, in the same order, and the
// order lives here rather than in each command (D-397): validate the
// candidate; then either rehearse the write (the preview, H-2) or back the
// stored entry up, refusing to write without the backup (H-5), write, and
// activate it. What differs between kinds is data — the route, how a
// candidate is validated, where the backup is named, who reloads — and a
// Kind carries exactly that.
type Kind struct {
	// noun names the kind in messages: "dry-run <noun> write check".
	noun string
	// writeNoun names what a failed write was writing: "writing <writeNoun>".
	writeNoun string
	// write is the companion's PUT for one entry of this kind.
	write func(ctx context.Context, cc *companion.Client, id, text string, dryRun bool) (*companion.ConfigDeleteResponse, error)
	// validate checks a parsed candidate against HA's schema: whether the
	// check ran, and an error when HA rejected the candidate.
	validate func(ctx context.Context, w *Writer, cfg map[string]any) (bool, error)
	// requireValidation refuses a confirmed write the check could not run on.
	requireValidation bool
	// stored is the entry as it stands before the write — what the backup
	// holds.
	stored func(ctx context.Context, w *Writer, o Object) (string, error)
	// backupName is the backup's file name for a stamp (backupfile, H-26).
	backupName func(stamp, id string) string
	// reloadService, when set, is the service the Writer calls after the
	// write to activate it (D-73: the script route does not reload). Empty
	// when the companion's write reloads the domain itself and reports it.
	reloadDomain, reloadService string
}

// Automation is an entry of automations.yaml, keyed by its config id.
var Automation = Kind{
	noun:      "automation",
	writeNoun: "automation config",
	write: func(ctx context.Context, cc *companion.Client, id, text string, dryRun bool) (*companion.ConfigDeleteResponse, error) {
		return cc.WriteAutomationDef(ctx, id, text, dryRun)
	},
	validate: func(ctx context.Context, w *Writer, cfg map[string]any) (bool, error) {
		return w.validateCandidate(ctx, cfg)
	},
	// The entry is read again for the backup, as the companion renders it
	// at the moment of the write, never as the diff read it earlier.
	stored: func(ctx context.Context, w *Writer, o Object) (string, error) {
		text, err := w.remoteEntry(ctx, o.ID)
		if err != nil {
			return "", fmt.Errorf("fetching current config for backup: %w", err)
		}
		return text, nil
	},
	backupName: func(stamp, id string) string { return fmt.Sprintf("%s_%s.yaml", stamp, id) },
}

// Script is an entry of scripts.yaml, keyed by its config key.
var Script = Kind{
	noun:      "script",
	writeNoun: "script",
	write: func(ctx context.Context, cc *companion.Client, id, text string, dryRun bool) (*companion.ConfigDeleteResponse, error) {
		return cc.WriteScriptDef(ctx, id, text, dryRun)
	},
	validate: func(ctx context.Context, w *Writer, cfg map[string]any) (bool, error) {
		return w.validateScript(ctx, cfg)
	},
	// A script apply refuses to write what HA could not check: a script's
	// sequence is the whole script, and the route has no schema of its own.
	requireValidation: true,
	// The text the command diffed against: `script apply` reads the stored
	// entry once, and the backup is that text, byte for byte.
	stored: func(_ context.Context, _ *Writer, o Object) (string, error) { return o.Stored, nil },
	backupName: func(stamp, id string) string {
		return fmt.Sprintf("%s_%s%s.yaml", stamp, scriptBackupPrefix, strings.ReplaceAll(id, string(os.PathSeparator), "_"))
	},
	reloadDomain:  "script",
	reloadService: "reload",
}

// scriptBackupPrefix marks a script's backup name, `<stamp>_script_<key>.yaml`;
// an automation rollback skips it (isOtherKindBackup, D-398).
const scriptBackupPrefix = "script_"

// Object is one candidate entry to write.
type Object struct {
	Kind Kind
	// ID is the entry's canonical id: the automation's config id, the
	// script's config key.
	ID string
	// Text is what is written, exactly.
	Text string
	// Config is Text parsed: what is validated.
	Config map[string]any
	// Stored is the entry as the caller read it before the write, for the
	// kinds whose backup is that read (Script).
	Stored string
}

// Checked is an Object Check passed, for the mode it was checked in. Only
// Check produces one, and Commit writes nothing else: the order "check, then
// write" is the writer's, not each caller's, and a confirmed write of a kind
// that requires the check cannot be handed to Commit without one.
type Checked struct {
	o         Object
	confirm   bool
	validated bool
	ok        bool
}

// Validated reports whether HA's schema check ran on the candidate (false
// when it could not; HA still validates on write).
func (c Checked) Validated() bool { return c.validated }

// errNoKind is a write of an Object no Kind was given to: a zero Kind has no
// route to write through.
var errNoKind = errors.New("writer: the object has no kind (writer.Automation, writer.Script)")

// valid reports whether k is one of the kinds this package defines.
func (k Kind) valid() bool {
	return k.write != nil && k.validate != nil && k.stored != nil && k.backupName != nil
}

// Check validates o's candidate against HA's schema, for a preview (confirm
// false) or a confirmed write. It fails when HA rejects the candidate or —
// for a kind that requires the check — when a confirmed write could not be
// checked.
func (w *Writer) Check(ctx context.Context, o Object, confirm bool) (Checked, error) {
	if !o.Kind.valid() {
		return Checked{}, errNoKind
	}
	validated, err := o.Kind.validate(ctx, w, o.Config)
	if err != nil {
		return Checked{}, err
	}
	if !validated && confirm && o.Kind.requireValidation {
		return Checked{}, fmt.Errorf("%s validation unavailable; refusing confirmed apply", o.Kind.noun)
	}
	return Checked{o: o, confirm: confirm, validated: validated, ok: true}, nil
}

// Commit writes what Check passed through the companion — or, for a preview,
// asks the companion to rehearse the same write, so a preview fails exactly
// where --confirm would (H-2).
//
// A confirmed write backs the stored entry up first and does not write
// without the backup (H-5); a write that landed but was not activated is
// reported in the result (Reloaded, ReloadError), never raised, because the
// config is already on disk.
func (w *Writer) Commit(ctx context.Context, c Checked) (*ApplyResult, error) {
	if !c.ok || !c.o.Kind.valid() {
		return nil, errors.New("writer: refusing to write a candidate Check did not pass")
	}
	o := c.o
	if !c.validated && c.confirm && o.Kind.requireValidation {
		// Check refuses this already; Commit holds the rule too, so it does
		// not live only in the step a caller might skip.
		return nil, fmt.Errorf("%s validation unavailable; refusing confirmed apply", o.Kind.noun)
	}
	if w.cc == nil {
		return nil, ErrNoCompanion
	}
	if c.confirm && o.Kind.reloadService != "" && w.client == nil {
		// Refused before the write: a write this writer could not then
		// activate would leave the config on disk and HA running the old one.
		return nil, fmt.Errorf("writer: a %s write reloads through Home Assistant, and this writer has no Home Assistant client", o.Kind.noun)
	}
	result := &ApplyResult{ID: o.ID, DryRun: !c.confirm, Validated: c.validated}

	if !c.confirm {
		// The same route, rehearsed: the companion resolves the entry and
		// parses the body exactly as it would on the real write.
		resp, err := o.Kind.write(ctx, w.cc, o.ID, o.Text, true)
		if err != nil {
			return nil, fmt.Errorf("dry-run %s write check: %w", o.Kind.noun, err)
		}
		result.WriterChangedLines = unifiedDiffChangedLines(resp.Diff)
		return result, nil
	}

	// A failed backup is fatal: without it the previous config is
	// unrecoverable, so a rollback would have nothing to restore. Warning and
	// writing anyway silently traded the caller's only undo for a log line.
	backupPath, err := w.backup(ctx, o)
	if err != nil {
		return nil, fmt.Errorf("refusing to write without a backup: %w", err)
	}
	result.BackupPath = backupPath

	resp, err := o.Kind.write(ctx, w.cc, o.ID, o.Text, false)
	if err != nil {
		return nil, fmt.Errorf("writing %s: %w", o.Kind.writeNoun, err)
	}

	if o.Kind.reloadService == "" {
		// The companion reloads the domain itself and reports what happened,
		// so there is no second reload call to disagree with it.
		result.Reloaded = resp.Reloaded
		result.ReloadError = resp.ReloadError
		result.Reformatted = resp.Reformatted
		if !resp.Reloaded {
			slog.Warn("the entry was written but Home Assistant did not confirm the reload",
				o.Kind.noun, o.ID, "reason", resp.ReloadError)
		}
		return result, nil
	}
	if _, reloadErr := w.client.CallService(ctx, o.Kind.reloadDomain, o.Kind.reloadService, nil); reloadErr != nil {
		slog.Warn(o.Kind.noun+" reload failed, config was written but not activated", "error", reloadErr)
		result.ReloadError = reloadErr.Error()
		return result, nil
	}
	result.Reloaded = true
	return result, nil
}

// backup saves the entry as it stands before the write, as the bytes that are
// stored rather than as a re-serialization of them: a backup that normalizes
// what it saves cannot restore what it took.
//
// The name comes from backupfile, which will not write over a name that is
// taken (H-26). It used to be `<second>_<id>.yaml` written with os.WriteFile,
// so two confirmed writes inside one second destroyed one of the two recovery
// points and told both callers theirs was safe (#101).
func (w *Writer) backup(ctx context.Context, o Object) (string, error) {
	text, err := o.Kind.stored(ctx, w, o)
	if err != nil {
		return "", err
	}
	backupPath, err := backupfile.Write(w.backupDir, 0o600, []byte(text),
		func(stamp string) string { return o.Kind.backupName(stamp, o.ID) })
	if err != nil {
		return "", err
	}
	// Debug, not Info: the caller's result names the backup (`backup: <path>`),
	// so at the default level this line only repeated the result on the
	// stream callers read for refusals (N-14).
	slog.Debug("backup created", "path", backupPath)
	return backupPath, nil
}

// validateScript checks a script's sequence against HA's action schema via WS
// validate_config. Returns whether the check ran (it does not without a
// WebSocket, or when HA cannot answer) and an error when HA rejects the
// sequence.
func (w *Writer) validateScript(ctx context.Context, cfg map[string]any) (bool, error) {
	if w.wsClient == nil {
		return false, nil
	}
	results, err := w.wsClient.ValidateConfig(ctx, nil, nil, cfg["sequence"])
	if err != nil {
		slog.Warn("script validation unavailable", "error", err)
		return false, nil
	}
	if r, ok := results["actions"]; ok && !r.Valid {
		return false, fmt.Errorf("HA rejected the script sequence: %s", r.Error)
	}
	return true, nil
}
