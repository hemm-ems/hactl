package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/cache"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/haapi"
)

var cacheCmd = family(&cobra.Command{
	Use:   "cache",
	Short: "Manage local cache",
	Long:  "View status, refresh, or clear the local trace, log, and entity-history cache.",
})

var cacheStatusCmd = &cobra.Command{
	Use:   "status",
	Args:  takesNone(),
	Short: "Show cache status",
	Long:  "Display cache age, size, and item counts.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runCacheStatus(cmd.Context(), cmd.OutOrStdout())
	},
}

var cacheRefreshCmd = &cobra.Command{
	Use:   "refresh [traces|logs]",
	Short: "Refresh cache data",
	Long:  "Fetch fresh data from HA and update the cache. Optionally specify which category.",
	Args:  takesAtMost(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		category := ""
		if len(args) > 0 {
			category = args[0]
		}
		return runCacheRefresh(cmd.Context(), cmd.OutOrStdout(), category)
	},
}

var cacheClearCmd = &cobra.Command{
	Use:   "clear",
	Args:  takesNone(),
	Short: "Clear all cached data",
	Long:  "Remove all cached traces, logs, and entity history samples.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runCacheClear(cmd.Context(), cmd.OutOrStdout())
	},
}

func init() {
	cacheCmd.AddCommand(cacheStatusCmd, cacheRefreshCmd, cacheClearCmd)
	rootCmd.AddCommand(cacheCmd)
}

func runCacheStatus(ctx context.Context, w io.Writer) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	store, err := cache.Open(ctx, cfg.Dir)
	if err != nil {
		return fmt.Errorf("opening cache: %w", err)
	}
	defer func() { _ = store.Close() }()

	status, err := store.GetStatus(ctx)
	if err != nil {
		return fmt.Errorf("getting cache status: %w", err)
	}

	// timeseries.db is a separate file (written by `ent hist`) and the only
	// cache that grows during normal use — report it alongside traces/logs.
	if tsErr := withTimeseriesStore(ctx, cfg.Dir, func(ts *cache.TSStore) error {
		tsStatus, statusErr := ts.GetStatus(ctx)
		if statusErr != nil {
			return statusErr
		}
		status.TimeseriesSampleCount = tsStatus.SampleCount
		status.TimeseriesDBSize = tsStatus.DBSize
		return nil
	}); tsErr != nil {
		return fmt.Errorf("getting timeseries cache status: %w", tsErr)
	}

	if flagJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(status)
	}

	_, _ = fmt.Fprintf(w, "traces:      %d entries  %s\n", status.TraceCount, formatByteSize(status.TracesDBSize))
	_, _ = fmt.Fprintf(w, "logs:        %s\n", formatByteSize(status.LogSize))
	_, _ = fmt.Fprintf(w, "timeseries:  %d samples  %s\n", status.TimeseriesSampleCount, formatByteSize(status.TimeseriesDBSize))
	_, _ = fmt.Fprintf(w, "synced:      traces=%s  logs=%s\n",
		formatSyncAge(status.TracesSync),
		formatSyncAge(status.LogsSync))
	_, _ = fmt.Fprintf(w, "dir:         %s\n", store.Dir())
	return nil
}

// withTimeseriesStore opens the timeseries cache that sits next to traces.db in
// the same cache directory, runs fn against it, and closes it again. It has its
// own database handle, so every whole-cache operation has to reach it this way.
func withTimeseriesStore(ctx context.Context, instanceDir string, fn func(*cache.TSStore) error) error {
	ts, err := cache.OpenTS(ctx, instanceDir)
	if err != nil {
		return fmt.Errorf("opening timeseries cache: %w", err)
	}
	defer func() { _ = ts.Close() }()
	return fn(ts)
}

func runCacheRefresh(ctx context.Context, w io.Writer, category string) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	// The cache is derived, rebuildable local state: refreshing it destroys no
	// truth, so it is a read — no write verb, no --confirm, allowed on a
	// read-only MCP server (D-360). Its requests to Home Assistant are reads
	// and follow the read rules: what a profile hides is not cached.
	store, err := cache.Open(ctx, cfg.Dir)
	if err != nil {
		return fmt.Errorf("opening cache: %w", err)
	}
	defer func() { _ = store.Close() }()

	// An unrecognised category used to leave both of these false, so the
	// function skipped both blocks and returned nil having written zero bytes.
	// `hactl cache refresh trace` (singular) reported success, refreshed
	// nothing, and every later `trace show` answered from stale data while the
	// operator believed it was current. Args is MaximumNArgs(1), so cobra
	// accepts any string; the check has to be here.
	switch category {
	case "", "traces", "logs":
	default:
		return fmt.Errorf("unknown cache category %q: expected \"traces\", \"logs\", or no argument to refresh both", category)
	}

	refreshTraces := category == "" || category == "traces"
	refreshLogs := category == "" || category == "logs"

	if refreshTraces {
		rotated, err := refreshTracesFromHA(ctx, cfg, store)
		if err != nil {
			return fmt.Errorf("refreshing traces: %w", err)
		}
		switch rotated {
		case 0:
			_, _ = fmt.Fprintln(w, "traces refreshed")
		case 1:
			_, _ = fmt.Fprintln(w, "traces refreshed (1 run had rotated out of Home Assistant before it could be read, skipped)")
		default:
			_, _ = fmt.Fprintf(w, "traces refreshed (%d runs had rotated out of Home Assistant before they could be read, skipped)\n", rotated)
		}
	}

	if refreshLogs {
		if err := refreshLogsFromHA(ctx, cfg, store); err != nil {
			return fmt.Errorf("refreshing logs: %w", err)
		}
		_, _ = fmt.Fprintln(w, "logs refreshed")
	}

	return nil
}

func refreshTracesFromHA(ctx context.Context, cfg *config.Config, store *cache.Store) (int, error) {
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if err := ws.Connect(ctx); err != nil {
		return 0, fmt.Errorf("websocket connect: %w", err)
	}
	defer func() { _ = ws.Close() }()

	// Fetch automation traces
	autoTraces, err := ws.TraceList(ctx, "automation")
	if err != nil {
		return 0, fmt.Errorf("fetching automation trace list: %w", err)
	}
	records, rotated := fetchTraceRecords(ctx, ws, autoTraces, "could not fetch trace detail")

	// Fetch script traces
	scriptTraces, scriptErr := ws.TraceList(ctx, "script")
	if scriptErr != nil {
		slog.Warn("could not fetch script traces", "error", scriptErr)
	} else {
		scriptRecords, scriptRotated := fetchTraceRecords(ctx, ws, scriptTraces, "could not fetch script trace detail")
		records = append(records, scriptRecords...)
		rotated += scriptRotated
	}

	return rotated, store.RefreshTraces(ctx, records)
}

// fetchTraceRecords reads each listed run's detail. A run HA no longer has —
// it keeps a bounded number per automation, so one listed a moment ago can
// rotate out before trace/get asks (`not_found`) — is counted, not logged: it
// is expected, and a WARN line with `error=` reads to an agent as a failure
// (#297). Any other failure warns with warnMsg.
func fetchTraceRecords(ctx context.Context, ws *haapi.WSClient, byEntity haapi.TraceListResult, warnMsg string) ([]cache.TraceRecord, int) {
	var records []cache.TraceRecord
	rotated := 0
	for entityID, traces := range byEntity {
		for _, tr := range traces {
			rawJSON, getErr := ws.TraceGet(ctx, tr.Domain, tr.ItemID, tr.RunID)
			if getErr != nil {
				var apiErr *haapi.APIError
				if errors.As(getErr, &apiErr) && apiErr.Code == "not_found" {
					rotated++
					continue
				}
				slog.Warn(warnMsg, "entity", entityID, "run_id", tr.RunID, "error", getErr)
				continue
			}
			records = append(records, cache.TraceRecord{
				RunID:     tr.RunID,
				Domain:    tr.Domain,
				ItemID:    tr.ItemID,
				StartTime: tr.Timestamp.Start,
				Execution: tr.Execution,
				ErrorMsg:  tr.Error,
				LastStep:  tr.LastStep,
				Trigger:   tr.Trigger,
				RawJSON:   string(rawJSON),
			})
		}
	}
	return records, rotated
}

func refreshLogsFromHA(ctx context.Context, cfg *config.Config, store *cache.Store) error {
	entries, err := fetchLogEntries(ctx, cfg)
	if err != nil {
		return err
	}
	return store.RefreshLogs(ctx, formatLogAsText(entries))
}

func runCacheClear(ctx context.Context, w io.Writer) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	// The cache is derived, rebuildable local state: clearing it destroys no
	// truth, so it is a read — no write verb, no --confirm, allowed on a
	// read-only MCP server (D-360). hactl's own bookkeeping in cache/ — the
	// audit log among it — is not the cache, and survives the clear (D-71).
	if err := clearCacheDatabases(ctx, cfg.Dir); err != nil {
		if !cache.IsDamaged(err) {
			return err
		}
		// A database that is not one any more (a half-written file, a crash)
		// is what a clear repairs, not a reason to refuse (D-366c).
		slog.Warn("a cache database is damaged; removing its files", "error", err)
		if rerr := cache.RemoveFiles(cfg.Dir); rerr != nil {
			return fmt.Errorf("removing the damaged cache: %w", rerr)
		}
	}

	// The stable-ID registry is local cache too, and it indexes exactly the
	// records just deleted: keeping it means `trace show trc:a7` resolves to a
	// trace this command removed. Same reasoning as timeseries.db above — a
	// partial wipe reported as "cache cleared" is the failure mode.
	idsPath := filepath.Join(cfg.Dir, "cache", "ids.json")
	if err := os.Remove(idsPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clearing stable-ID registry: %w", err)
	}

	_, _ = fmt.Fprintln(w, "cache cleared")
	return nil
}

// clearCacheDatabases empties traces.db (traces, logs, meta) and
// timeseries.db.
func clearCacheDatabases(ctx context.Context, instanceDir string) error {
	store, err := cache.Open(ctx, instanceDir)
	if err != nil {
		return fmt.Errorf("opening cache: %w", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.Clear(ctx); err != nil {
		return fmt.Errorf("clearing cache: %w", err)
	}

	// Must run before the success line: leaving timeseries.db populated while
	// printing "cache cleared" is how half the cache survived unnoticed.
	if err := withTimeseriesStore(ctx, instanceDir, func(ts *cache.TSStore) error {
		return ts.Clear(ctx)
	}); err != nil {
		return fmt.Errorf("clearing timeseries cache: %w", err)
	}
	return nil
}

func formatByteSize(b int64) string {
	switch {
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func formatSyncAge(syncTime string) string {
	if syncTime == "" {
		return "never"
	}
	t, err := time.Parse(time.RFC3339, syncTime)
	if err != nil {
		return syncTime
	}
	age := time.Since(t)
	switch {
	case age < time.Minute:
		return "just now"
	case age < time.Hour:
		return fmt.Sprintf("%dm ago", int(age.Minutes()))
	case age < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(age.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(age.Hours()/24))
	}
}
