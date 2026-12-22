package cmd

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

// TestCacheRefreshCountsRotatedRunsInsteadOfWarning is #297. HA keeps a
// bounded number of runs per automation, so a run listed by trace/list can be
// gone by the time trace/get asks for it; HA answers `not_found` ("The trace
// could not be found" — oracle: the live house, 2026-12-08). That run was
// logged as `level=WARN msg="could not fetch trace detail" … error=…`, which
// over MCP is a second text item an agent reads as a failure. A rotated run
// is expected: the answer counts it in its own words. Any other failure of
// trace/get still warns.
func TestCacheRefreshCountsRotatedRunsInsteadOfWarning(t *testing.T) {
	run := func(id, item string) map[string]any {
		return map[string]any{
			"run_id": id, "domain": "automation", "item_id": item,
			"last_step": "action/0", "state": "stopped", "script_execution": "finished",
			"timestamp": map[string]any{"start": "2026-01-01T08:00:00+00:00", "finish": "2026-01-01T08:00:01+00:00"},
		}
	}
	ts := startCmdServer(t, map[string]any{
		"trace/list": wsAnswer(func(cmd map[string]any) any {
			if cmd["domain"] == "script" {
				return []any{}
			}
			return []any{run("kept", "a1"), run("gone", "a1"), run("broken", "a2")}
		}),
		"trace/get": wsAnswer(func(cmd map[string]any) any {
			switch cmd["run_id"] {
			case "gone":
				return wsErrorResponse{Code: "not_found", Message: "The trace could not be found"}
			case "broken":
				return wsErrorResponse{Code: "unknown_error", Message: "boom"}
			}
			return map[string]any{"run_id": cmd["run_id"], "trace": map[string]any{}}
		}),
	}, nil)
	withFlagDir(t, ts.dir)

	var logs bytes.Buffer
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))

	var out bytes.Buffer
	if err := runCacheRefresh(context.Background(), &out, "traces"); err != nil {
		t.Fatalf("cache refresh traces: %v", err)
	}
	if want := "traces refreshed (1 run had rotated out of Home Assistant before it could be read, skipped)"; !strings.Contains(out.String(), want) {
		t.Errorf("answer = %q, want it to say %q", out.String(), want)
	}
	if strings.Contains(logs.String(), "gone") {
		t.Errorf("the rotated run was logged as a warning:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "broken") {
		t.Errorf("a trace/get that failed for another reason no longer warns:\n%s", logs.String())
	}
}
