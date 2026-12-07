package cmd

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// TestTopIsDeclaredOnlyOnTheCommandsThatReadIt is the structural half of
// D-385 (a): the tree's `--top` declarations and topCommands are one set, and
// the flag is not a root persistent flag again. Written over the live tree, so
// a command that grows the flag by hand fails here.
func TestTopIsDeclaredOnlyOnTheCommandsThatReadIt(t *testing.T) {
	want := map[string]bool{}
	for _, c := range topCommands() {
		want[c.CommandPath()] = true
	}
	if len(want) != len(topCommands()) {
		t.Fatal("topCommands lists a command twice")
	}

	var declared []string
	walkCommandTree(rootCmd, func(c *cobra.Command) {
		if declaresFlag(c, "top", "") {
			declared = append(declared, c.CommandPath())
		}
	})
	sort.Strings(declared)
	if len(declared) == 0 {
		t.Fatal("no command declares --top — the walk has stopped matching")
	}
	for _, path := range declared {
		if !want[path] {
			t.Errorf("%s declares --top but is not in topCommands, so nothing proves it reads the cap", path)
		}
		delete(want, path)
	}
	for path := range want {
		t.Errorf("topCommands names %s, which does not declare --top", path)
	}

	if rootCmd.PersistentFlags().Lookup("top") != nil {
		t.Error("--top is a root persistent flag again: every command would offer it, and the eighty-odd " +
			"without a table would accept and ignore it (H-25, D-385)")
	}
}

// topReaderRigs is how to drive the two readers the shared contract fixture
// cannot: `ent anomalies` renders its table only when there is an anomaly to
// list (the fixture's light has none), and `config rm` and `config trash
// restore` are writes whose previews list the paths they would move.
func topReaderRigs(t *testing.T) map[string]func() []string {
	t.Helper()
	return map[string]func() []string{
		"ent anomalies": func() []string {
			now := time.Now()
			hist := fmt.Sprintf(`[[{"entity_id":"sensor.power","state":"100.0","last_changed":%q},`+
				`{"entity_id":"sensor.power","state":"101.0","last_changed":%q},`+
				`{"entity_id":"sensor.power","state":"102.0","last_changed":%q}]]`,
				now.Add(-10*time.Hour).Format(time.RFC3339), now.Add(-9*time.Hour).Format(time.RFC3339),
				now.Add(-1*time.Hour).Format(time.RFC3339))
			ts := startCmdServer(t, map[string]any{}, map[string]http.HandlerFunc{
				"/api/history/period/": func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, hist)
				},
			})
			return []string{"hactl", "--dir", ts.dir, "ent", "anomalies", "sensor.power", "--since", "24h"}
		},
		"config rm": func() []string {
			r := newRmRig(t, map[string]rmAnswer{"notebooks": {kind: "dir", moved: nestedPaths(), bytes: 1592118}})
			return []string{"hactl", "--dir", r.ts.dir, "config", "rm", "notebooks"}
		},
		"config trash restore": func() []string {
			r := newTrashRig(t, map[string]trashAnswer{
				trashA: {path: "appdaemon", kind: "dir", restored: appdaemonFiles(23), bytes: 4096},
			})
			return []string{"hactl", "--dir", r.ts.dir, "config", "trash", "restore", trashA}
		},
	}
}

// TestEveryCommandDeclaringTopReadsIt is the behavioural half: each declarer
// is driven with `--top 1` and has to have consulted topRows, so the
// declaration list is PROVEN to be the consumption list.
func TestEveryCommandDeclaringTopReadsIt(t *testing.T) {
	fixture := buildContractFixture(t)
	posArgs := contractPosArgs(fixture)
	rigs := topReaderRigs(t)

	for _, c := range topCommands() {
		path := strings.Join(cmdArgsOf(c), " ")
		var args []string
		if rig, ok := rigs[path]; ok {
			args = rig()
		} else {
			extra, ok := posArgs[path]
			if !ok {
				t.Errorf("%s declares --top and has neither a fixture in contractPosArgs nor a rig — nothing can drive it", path)
				continue
			}
			args = append([]string{"hactl", "--dir", fixture.dir}, cmdArgsOf(c)...)
			args = append(args, extra...)
		}
		args = append(args, "--top", "1", "--tokensmax", "0")

		out, err := runArgs(t, args)
		if !topWasRead {
			t.Errorf("%s declares --top and never read it (err %v, out %.80q) — "+
				"a flag a command does not act on is not a flag that command may declare", path, err, out)
		}
	}
}

// TestNoCommandReadsTopWithoutDeclaringIt is the other direction, and the
// control the instrumented gate above needs: every command the contract
// fixture can drive that does NOT declare --top is run and must not have
// consulted topRows — a read there would be a cap the caller cannot change.
func TestNoCommandReadsTopWithoutDeclaringIt(t *testing.T) {
	fixture := buildContractFixture(t)
	declares := map[string]bool{}
	for _, c := range topCommands() {
		declares[strings.Join(cmdArgsOf(c), " ")] = true
	}

	var checked int
	for path, extra := range contractPosArgs(fixture) {
		if declares[path] {
			continue
		}
		checked++
		args := append([]string{"hactl", "--dir", fixture.dir}, strings.Fields(path)...)
		args = append(args, extra...)
		_, _ = runArgs(t, args)
		if topWasRead {
			t.Errorf("%s consulted --top without declaring it — the caller cannot change a cap it cannot name", path)
		}
	}
	if checked < 15 {
		t.Fatalf("only %d non-declaring commands were driven — the sweep has stopped matching", checked)
	}
}

// TestACommandThatCannotActOnTopRefusesItAndSaysWhereItLives: `version --top
// 5` used to exit 0 with the answer it gives without the flag. Every command
// outside topCommands now refuses it through the flag contract, naming the
// commands that take it.
func TestACommandThatCannotActOnTopRefusesItAndSaysWhereItLives(t *testing.T) {
	assertFlagRefusedOutsideItsReaders(t, topCommands(), "--top", "1")
}

// TestTopIsReadThroughOneAccessor holds topRows' doc comment to the source.
// flagcontract.go is the domain check, which reads the parsed value before any
// command runs (D-385 keeps `--top -1` refused on every declarer).
func TestTopIsReadThroughOneAccessor(t *testing.T) {
	assertVariableReadOnlyIn(t, "flagTop", "topRows()", "top.go", "flagcontract.go")
}
