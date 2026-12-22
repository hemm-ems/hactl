package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/analyze"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/degeneracy"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
	"github.com/hemm-ems/hactl/pkg/ids"
)

var (
	flagLogErrors    bool
	flagLogWarnings  bool
	flagLogLevel     string
	flagLogUnique    bool
	flagLogComponent string
)

// logMessageWidth is how wide the message column renders for a reader. It is a
// display cap declared to format.Table, which is the only renderer that knows
// whether it is writing for a person, and `--full` lifts it — the flag's
// documented meaning. Every log-family view used to apply it while building the
// row instead, so no flag could recover the rest of the message (finding #14).
const logMessageWidth = 60

var logCmd = &cobra.Command{
	Use:   "log",
	Args:  takesNone(),
	Short: "View Home Assistant logs",
	Long:  "Display HA error log with deduplication and filtering.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runLog(cmd, cmd.OutOrStdout(), cmd.Flags().Changed("since"))
	},
}

var logShowCmd = &cobra.Command{
	Use:   "show <log_id>",
	Short: "Show log entry details",
	Long:  "Display full details for a specific log entry by stable ID.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runLogShow(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

func init() {
	logCmd.Flags().StringVar(&flagLogLevel, "level", "",
		"show only entries at or above this level ("+strings.Join(logLevels, ", ")+")")
	// The old pair said a minimum level two other ways (D-381); one release,
	// deprecated, filtering exactly as before (D-379).
	logCmd.Flags().BoolVar(&flagLogErrors, "errors", false, "")
	logCmd.Flags().BoolVar(&flagLogWarnings, "warnings", false, "")
	deprecateFlag(logCmd, "errors", "--level error", "it also shows higher levels")
	deprecateFlag(logCmd, "warnings", "--level warning", "it also shows higher levels")
	logCmd.Flags().BoolVar(&flagLogUnique, "unique", false, "deduplicate identical messages")
	logCmd.Flags().StringVar(&flagLogComponent, "component", "", "filter by component name")
	logCmd.AddCommand(logShowCmd)
	rootCmd.AddCommand(logCmd)
}

func runLog(cmd *cobra.Command, w io.Writer, sinceSet bool) error {
	ctx := cmd.Context()
	// A level that names nothing is refused before anything is fetched (H-25).
	levels, err := logLevelFilter()
	if err != nil {
		return err
	}
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	entries, err := fetchLogEntries(ctx, cfg)
	if err != nil {
		return err
	}

	if entries, err = applyLogSince(entries, sinceSet); err != nil {
		return err
	}
	// Before the level and component filters run — see emptyListing. --since
	// is deliberately outside the count: it bounds which log the caller is
	// asking about rather than narrowing an answer within it.
	total := len(entries)

	entries = analyze.FilterByLevels(entries, levels...)
	if flagLogComponent != "" {
		entries = analyze.FilterByComponent(entries, flagLogComponent)
	}

	if len(entries) == 0 {
		return emptyListing(cmd, w, "log entries", total)
	}

	if flagLogUnique {
		return renderDedupedLogs(w, cfg, entries)
	}

	return renderLogEntries(w, cfg, entries)
}

// logLevels are the levels --level takes, lowest first: Home Assistant's
// (Python's) logging levels, the same words `companion logs --level` takes.
var logLevels = []string{"debug", "info", "warning", "error", "critical"}

// logLevelFilter is the set of levels to keep. --level is a minimum (D-381):
// `--level warning` keeps WARNING, ERROR and CRITICAL. The deprecated
// --errors and --warnings keep exactly their own level, additively, as they
// always did; --level beside either is refused by noteDeprecated.
func logLevelFilter() ([]string, error) {
	if flagLogLevel != "" {
		i := slices.Index(logLevels, strings.ToLower(flagLogLevel))
		if i < 0 {
			return nil, &flagContractError{msg: fmt.Sprintf("invalid --level %q: use one of %s",
				flagLogLevel, strings.Join(logLevels, ", "))}
		}
		var levels []string
		for _, l := range logLevels[i:] {
			levels = append(levels, strings.ToUpper(l))
		}
		return levels, nil
	}
	var levels []string
	if flagLogErrors {
		levels = append(levels, "ERROR")
	}
	if flagLogWarnings {
		levels = append(levels, "WARNING")
	}
	return levels, nil
}

func renderDedupedLogs(w io.Writer, cfg *config.Config, entries []analyze.LogEntry) error {
	deduped := analyze.DeduplicateLogs(entries)

	// The deduped view mints the same log: ids the un-deduped one does.
	//
	// It emitted no id column at all, which broke the manual's first routing
	// entry end to end: it prescribes `log --errors --warnings --unique` as the
	// sweep and `log show <id>` as the drill-down, and the sweep produced
	// nothing to drill into. A caller had to know to re-run without --unique,
	// which the manual never says.
	//
	// The key is the first occurrence's, in the same "timestamp|component|
	// message" format runLogShow parses, so an id from either view resolves.
	keys := make([]string, len(deduped))
	for i, d := range deduped {
		keys[i] = d.FirstSeen + "|" + d.Component + "|" + d.Message
	}
	shortIDs := assignIDs(cfg, "log", keys)

	tbl := &format.Table{
		Headers: []string{"id", "count", "level", "component", "first_seen", "last_seen", "message"},
		Rows:    make([][]string, len(deduped)),
	}
	tbl.SetWidth("message", logMessageWidth)
	for i, d := range deduped {
		tbl.Rows[i] = []string{
			shortIDs[i],
			strconv.Itoa(d.Count),
			d.Level,
			shortComponent(d.Component),
			analyze.FormatShortTimestamp(d.FirstSeen),
			analyze.FormatShortTimestamp(d.LastSeen),
			d.Message,
		}
		// Both columns are the reader's short clock; a machine gets the full
		// instant with its offset (H-10).
		tbl.SetMachine(i, "first_seen", analyze.FormatMachineTimestamp(d.FirstSeen))
		tbl.SetMachine(i, "last_seen", analyze.FormatMachineTimestamp(d.LastSeen))
		tbl.SetMachine(i, "component", d.Component)
	}

	return tbl.Render(w, format.RenderOpts{
		Top:     topRows(),
		Full:    flagFull,
		JSON:    flagJSON,
		Compact: true,
	})
}

// assignIDs mints and persists the short IDs a listing prints. A registry that
// cannot be read or written costs the drill-down, not the listing.
func assignIDs(cfg *config.Config, prefix string, keys []string) []string {
	out, err := ids.NewRegistry(filepath.Join(cfg.Dir, "cache", "ids.json")).Assign(prefix, keys)
	if err != nil {
		slog.Warn("could not update ids registry", "error", err)
	}
	return out
}

func renderLogEntries(w io.Writer, cfg *config.Config, entries []analyze.LogEntry) error {
	keys := make([]string, len(entries))
	for i, e := range entries {
		keys[i] = e.Timestamp + "|" + e.Component + "|" + e.Message
	}
	shortIDs := assignIDs(cfg, "log", keys)

	tbl := &format.Table{
		Headers: []string{"id", "time", "level", "component", "message"},
		Rows:    make([][]string, len(entries)),
	}
	tbl.SetWidth("message", logMessageWidth)
	for i, e := range entries {
		tbl.Rows[i] = []string{
			shortIDs[i],
			analyze.FormatShortTimestamp(e.Timestamp),
			e.Level,
			shortComponent(e.Component),
			e.Message,
		}
		tbl.SetMachine(i, "time", analyze.FormatMachineTimestamp(e.Timestamp))
		tbl.SetMachine(i, "component", e.Component)
	}

	return tbl.Render(w, format.RenderOpts{
		Top:     topRows(),
		Full:    flagFull,
		JSON:    flagJSON,
		Compact: true,
	})
}

func runLogShow(ctx context.Context, w io.Writer, logID string) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	// pkg/ids.Registry stores every prefix's short IDs in one flat reverse
	// map (Resolve doesn't check which prefix minted an entry), so without
	// this check a foreign-namespace ID resolves cleanly here too: a live
	// "trc:" ID, or an "anom:" ID — no longer minted by anything (D-5 in
	// docs/decisions.md), but cache/ids.json persists across upgrades, so a
	// registry written by an older hactl can still hold them. Those
	// namespaces' keys happen to also be pipe-delimited 3-part strings (e.g.
	// anom: was "entity_id|type|start_time"), so the branch below would print
	// them as if they were a log entry's timestamp/component/message —
	// fabricated fields lifted from an unrelated record. Mirrors the same
	// prefix check trace.go's resolveTraceID does for "trc:".
	if !strings.HasPrefix(logID, "log:") {
		return fmt.Errorf("invalid log ID: %s (expected log:<hash>)", logID)
	}

	// The entry is printed from cache/ids.json, not asked of Home Assistant,
	// so no request filters it: an id an earlier run minted — the owner's, or
	// one under a wider profile — would print under a profile that may not
	// read the log. It is the log's text, so it needs `read system:logs`,
	// like `log` itself (D-142, D-182).
	if err := checkCachedLogRead(ctx); err != nil {
		return err
	}

	idsPath := filepath.Join(cfg.Dir, "cache", "ids.json")
	reg := ids.NewRegistry(idsPath)
	if loadErr := reg.Load(); loadErr != nil {
		return fmt.Errorf("loading ids registry: %w", loadErr)
	}

	key, ok := reg.Resolve(logID)
	if !ok {
		return refMiss("log id", logID, "hactl log (ids last until hactl cache clear)")
	}

	// key format: "timestamp|component|message"
	parts := strings.SplitN(key, "|", 3)

	if flagJSON {
		out := map[string]any{"id": logID}
		if len(parts) == 3 {
			// The id key holds the timestamp in the shape hactl's log pipeline
			// produced — a naive local stamp with no zone, which names no
			// instant. The machine form attaches the reader's offset; the text
			// form below stays the key's own value, so an id printed by `log`
			// and the entry `log show` resolves still read alike.
			out["timestamp"] = analyze.FormatMachineTimestamp(parts[0])
			out["component"] = parts[1]
			out["message"] = parts[2]
		} else {
			out["entry"] = key
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}

	_, _ = fmt.Fprintf(w, "id:        %s\n", logID)
	if len(parts) == 3 {
		_, _ = fmt.Fprintf(w, "timestamp: %s\n", parts[0])
		_, _ = fmt.Fprintf(w, "component: %s\n", parts[1])
		_, _ = fmt.Fprintf(w, "message:   %s\n", parts[2])
	} else {
		_, _ = fmt.Fprintf(w, "entry:     %s\n", key)
	}
	return nil
}

// fetchLogEntries tries WS system_log/list first, then falls back to REST /api/error_log.
func fetchLogEntries(ctx context.Context, cfg *config.Config) ([]analyze.LogEntry, error) {
	// Try WS system_log/list (available when system_log integration is loaded)
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if wsErr := ws.Connect(ctx); wsErr == nil {
		entries, err := ws.SystemLogList(ctx)
		_ = ws.Close()
		if err == nil {
			slog.Debug("fetched logs via system_log/list", "count", len(entries))
			return systemLogToEntries(entries), nil
		}
		// H-14: "system_log answered in a shape hactl cannot decode" is not the
		// same as "system_log is unavailable". Falling back here would quietly
		// serve the less structured /api/error_log instead and look like a
		// success — a wire drift rendered as a plausible answer, which is the
		// whole class this poison exists to stop. Only genuine unavailability
		// may fall back.
		if errors.Is(err, degeneracy.ErrDegenerate) {
			return nil, err
		}
		slog.Debug("system_log/list unavailable, trying REST", "error", err)
	}

	// Fall back to REST /api/error_log
	client := sessionOf(ctx).restFor(cfg)
	data, err := client.GetErrorLog(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching error log: %w", err)
	}
	return analyze.ParseLogLines(string(data)), nil
}

// systemLogToEntries converts WS system_log entries to analyze.LogEntry format.
//
// Component keeps the FULL logger name (e.g.
// "homeassistant.components.automation.oracle_missing_service"), not just its
// last dot-segment. analyze.FilterByComponent (--component, `cc logs <name>`)
// substring-matches this same field, so truncating it here made every filter
// value other than the logger's own last segment match nothing — e.g.
// `--component automation` returned zero rows even when automation errors
// existed, because "homeassistant.components.automation.x" had already been
// cut down to "x" before the filter ever ran. shortComponent() shortens it
// again, but only at render time, for the printed table column.
func systemLogToEntries(entries []haapi.SystemLogEntry) []analyze.LogEntry {
	result := make([]analyze.LogEntry, 0, len(entries))
	for _, e := range entries {
		sec := int64(e.Timestamp)
		nsec := int64((e.Timestamp - float64(sec)) * 1e9)
		ts := time.Unix(sec, nsec)
		msg := strings.Join(e.Message, "\n")
		if e.Exception != "" {
			msg += "\n" + e.Exception
		}

		// HA's system_log/list pre-aggregates identical messages into one
		// record with a count; carry it through rather than treating every
		// record as a single occurrence (defect #2). Default to 1 if HA ever
		// omits/zeroes it.
		count := e.Count
		if count <= 0 {
			count = 1
		}

		result = append(result, analyze.LogEntry{
			Timestamp: ts.Format("2006-01-02 15:04:05.000"),
			Level:     strings.ToUpper(e.Level),
			Component: e.Name,
			Message:   msg,
			Count:     count,
		})
	}
	return result
}

// shortComponent extracts the trailing dot-segment of a full logger name for
// display (e.g. "homeassistant.components.zha" -> "zha"). This is display-only
// — matching (--component, `cc logs <name>`) always operates on the full
// logger name held in analyze.LogEntry.Component/DedupedLog.Component.
//
// "Display-only" was already what this comment said and was not what the code
// did: the short form went into the table ROW, and format.Table renders one set
// of cells to both audiences, so it went into `--json` as well. `log
// --component template --json` answered rows whose component read "config",
// "state" and "trigger" — matched correctly against
// `homeassistant.components.template.config` and friends, and reported as three
// values none of which contains the filter term, so a caller could neither
// audit the match nor grep the answer for their own filter (finding #16).
// `log show --json` emitted the full name for the same field of the same
// entry, which is the two-commands-disagree shape H-10 is about.
//
// Every caller therefore pairs this with `SetMachine("component", full)`.
func shortComponent(full string) string {
	if idx := strings.LastIndex(full, "."); idx >= 0 {
		return full[idx+1:]
	}
	return full
}

// formatLogAsText formats log entries as HA error_log compatible text for caching.
func formatLogAsText(entries []analyze.LogEntry) string {
	var sb strings.Builder
	for _, e := range entries {
		fmt.Fprintf(&sb, "%s %s (MainThread) [%s] %s\n", e.Timestamp, e.Level, e.Component, e.Message)
	}
	return sb.String()
}

// applyLogSince narrows log entries to the --since window, but only when the
// caller actually passed the flag.
//
// HA's system log is a fixed-size in-memory buffer: there is no server-side
// time window to ask for, which is why --since was accepted and then ignored
// entirely — a flag that silently does nothing is indistinguishable, to the
// caller, from one that found nothing. Every entry does carry a timestamp, so
// the window is answerable here.
//
// Honouring the 24h default would be the wrong fix: the buffer routinely holds
// entries older than that, and hiding them by default would make `log --errors`
// go quiet on exactly the long-running instance whose errors matter most. So
// the default stays "the whole buffer", and an explicit --since means what it
// says.
func applyLogSince(entries []analyze.LogEntry, sinceSet bool) ([]analyze.LogEntry, error) {
	if !sinceSet {
		return entries, nil
	}
	d, err := parseSince(sinceWindow())
	if err != nil {
		return nil, err
	}
	return analyze.FilterSince(entries, time.Now().Add(-d)), nil
}

// checkCachedLogRead decides `read system:logs` for a log entry served from
// the local id cache; nil while no profile is in effect (D-58).
func checkCachedLogRead(ctx context.Context) error {
	if sessionOf(ctx).orphan {
		return errOrphan("print a cached log entry")
	}
	if policySessionOf(ctx) == nil {
		return nil
	}
	r, err := policy.ParseResource("system:logs")
	if err != nil {
		return err
	}
	return policySessionOf(ctx).CheckCachedRead([]reqmap.Check{{Verb: policy.Read, Resource: r}})
}
