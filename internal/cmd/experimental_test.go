package cmd

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/docs"
	"github.com/hemm-ems/hactl/internal/mcpserver"
)

// experimentalRuns drives each annotated command once per form it has. A
// command annotated without an entry here fails the test below (D-355).
var experimentalRuns = map[string]func(t *testing.T) (dir string, forms [][]string){
	"hactl stats merge": func(t *testing.T) (string, [][]string) {
		t.Helper()
		r, backup := mergedRig(t, func(r *mergeRig) {
			r.sums("sensor.a_old", "kWh", -20, 1, 2).sums("sensor.a_new", "kWh", -10, 1, 2)
		})
		return r.ts.dir, [][]string{
			{"stats", "merge", "sensor.a_old", "sensor.a_new"},
			{"stats", "merge", "sensor.a_old", "sensor.a_new", "--confirm"},
			{"stats", "merge", "--undo", backup},
			{"stats", "merge", "--undo", backup, "--confirm"},
			{"stats", "merge", "--undo", backup, "--confirm"}, // nothing left to undo
		}
	},
	"hactl stats clear": func(t *testing.T) (string, [][]string) {
		t.Helper()
		r := newStatsRig(t, true).gone("sensor.gone")
		return r.ts.dir, [][]string{
			{"stats", "clear", "sensor.gone"},
			{"stats", "clear", "sensor.gone", "--confirm"},
		}
	},
}

// TestExperimentalCommandsSayItEverywhere — D-355: an annotated command says so
// in its help, on one stderr line per run, in its JSON, in the MCP tool
// description and in the manual of its family; no other command carries the
// mark.
func TestExperimentalCommandsSayItEverywhere(t *testing.T) {
	paths := experimentalCommands(rootCmd)
	slices.Sort(paths)
	if got := strings.Join(paths, ", "); got != "hactl stats clear, hactl stats merge" {
		t.Errorf("annotated commands: %s", got)
	}
	tools := mcpToolDescription(t)
	for _, path := range paths {
		cmd, _, err := rootCmd.Find(strings.Fields(path)[1:])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(cmd.Short, "[experimental] ") || !strings.HasPrefix(cmd.Long, "[experimental] ") ||
			!strings.Contains(cmd.Long, experimentalMeans) {
			t.Errorf("%s: its help does not say it:\n%s\n%s", path, cmd.Short, cmd.Long)
		}
		name := strings.TrimPrefix(path, "hactl ")
		if !strings.Contains(tools, "EXPERIMENTAL") || !strings.Contains(tools, name) {
			t.Errorf("%s: the MCP tool description does not say it:\n%s", path, tools)
		}
		if !manualCallsExperimental(name) {
			t.Errorf("%s: no manual paragraph calls it experimental and says what that asks", path)
		}
		forms, ok := experimentalRuns[path]
		if !ok {
			t.Errorf("%s is annotated and has no entry in experimentalRuns", path)
			continue
		}
		for _, asJSON := range []bool{false, true} {
			dir, runs := forms(t)
			for _, args := range runs {
				if asJSON {
					args = append(slices.Clone(args), "--json")
				}
				assertExperimentalRun(t, dir, path, args, asJSON)
			}
		}
	}
}

// mcpToolDescription is the description `hactl mcp` serves its tool with.
func mcpToolDescription(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	srvSession, err := mcpserver.NewServer(mcpOptions()).Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srvSession.Wait() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	res, err := session.ListTools(ctx, nil)
	if err != nil || len(res.Tools) != 1 {
		t.Fatalf("tools: %v, %v", res, err)
	}
	return res.Tools[0].Description
}

func assertExperimentalRun(t *testing.T, dir, path string, args []string, asJSON bool) {
	t.Helper()
	out, errOut, err := runReads(t, dir, args...)
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	if n := strings.Count(errOut, "experimental: "+path+" — "); n != 1 {
		t.Errorf("%v: %d notes on stderr, want one:\n%s", args, n, errOut)
	}
	if strings.Contains(out, "experimental: "+path) {
		t.Errorf("%v: the note is on stdout", args)
	}
	if asJSON && decodeObject(t, out)["experimental"] != true {
		t.Errorf("%v: the JSON lacks \"experimental\": true\n%s", args, out)
	}
}

// manualCallsExperimental reports whether one paragraph of the manual names
// the command, calls it experimental and says what that asks of the caller.
func manualCallsExperimental(name string) bool {
	for p := range strings.SplitSeq(docs.Manual, "\n\n") {
		flat := strings.Join(strings.Fields(p), " ")
		if strings.Contains(flat, "`"+name+"`") && strings.Contains(flat, "experimental") &&
			strings.Contains(flat, "may change between releases") && strings.Contains(flat, "always dry-run first") &&
			strings.Contains(flat, "keep the backup path") {
			return true
		}
	}
	return false
}

// TestExperimentalMarksNothingElse — the reads of the same family stay
// unmarked, also right after a marked run in the same process.
func TestExperimentalMarksNothingElse(t *testing.T) {
	r := newStatsRig(t, true).gone("sensor.gone")
	if _, _, err := runReads(t, r.ts.dir, "stats", "clear", "sensor.gone", "--json"); err != nil {
		t.Fatal(err)
	}
	out, errOut, err := runReads(t, r.ts.dir, "stats", "ls", "--json")
	if err != nil || strings.Contains(errOut, "experimental") || strings.Contains(out, "experimental") || !json.Valid([]byte(out)) {
		t.Errorf("stats ls: %v\n%s\n%s", err, out, errOut)
	}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if strings.Contains(c.Short, "[experimental]") != isExperimental(c) {
			t.Errorf("%s: help and annotation disagree", c.CommandPath())
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd)
}

// TestExperimentalRefusalKeepsItsEnvelope — a policy refusal has the same keys
// for every command (D-70); the note is on stderr there as on any run.
func TestExperimentalRefusalKeepsItsEnvelope(t *testing.T) {
	r := newMergeRig(t).swap()
	writePolicyFile(t, r.ts.dir, agentPolicy("    deny:\n      \"entity:*/stats\": [edit]\n"))
	out, errOut, err := runReads(t, r.ts.dir, "stats", "merge", "sensor.old_meter", "sensor.new_meter", "--json")
	doc := decodeObject(t, out)
	if _, has := doc["experimental"]; err == nil || has || doc["error"] != "policy_denied" {
		t.Errorf("err = %v\n%s", err, out)
	}
	if strings.Count(errOut, "experimental: hactl stats merge — ") != 1 {
		t.Errorf("no note on stderr:\n%s", errOut)
	}
}
