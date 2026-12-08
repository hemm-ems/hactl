package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/resolve"
	"github.com/hemm-ems/hactl/pkg/ids"
)

// `trace ls <automation|script>` (#294, D-400): the stored runs of one
// automation or script, newest first, each by the id `trace show` takes.

var traceLsCmd = &cobra.Command{
	Use:   "ls <automation|script>",
	Args:  takes(1),
	Short: "List the stored runs of an automation or script, newest first",
	Long: "List the runs Home Assistant stores for one automation or script, newest first: the trc: id " +
		"`trace show` takes, when it started, its result, what triggered it (automations), its last step " +
		"and its error. The reference is any identifier `auto` or `script` prints; prefix automation. or " +
		"script. when an automation and a script share it.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runTraceLs(cmd, cmd.OutOrStdout(), args[0])
	},
}

func init() {
	traceCmd.AddCommand(traceLsCmd)
}

// tracedObject is the automation or script a `trace ls` reference names, as
// the domain and item id HA files its traces under (H-9) and the entity_id it
// is shown by.
type tracedObject struct {
	domain   string
	key      string // "<domain>.<item id>", the trace/list key
	entityID string
}

// tracedObjectOf resolves ref through the automation and script resolvers
// (D-400): an `automation.` or `script.` prefix picks the family; a bare
// reference is tried in both, and one that names an object in each is refused
// rather than guessed.
func tracedObjectOf(ctx context.Context, cfg *config.Config, ref string) (tracedObject, error) {
	res := sessionOf(ctx).resolver(cfg, nil)
	asAutomation := func() (tracedObject, bool, error) {
		t, err := res.AutomationRef(ctx, autoForeignVerb, ref)
		if err != nil || !t.Matched {
			return tracedObject{}, false, err
		}
		a := automationOf(t)
		return tracedObject{domain: "automation", key: automationTraceKey(a), entityID: a.EntityID}, true, nil
	}
	asScript := func() (tracedObject, bool, resolve.Target, error) {
		t, err := res.ScriptRef(ctx, "show", ref)
		if err != nil || !t.Matched {
			return tracedObject{}, false, t, err
		}
		return tracedObject{domain: "script", key: "script." + t.Key, entityID: t.EntityID()}, true, t, nil
	}

	switch {
	case strings.HasPrefix(ref, "automation."):
		o, ok, err := asAutomation()
		if err != nil {
			return tracedObject{}, err
		}
		if !ok {
			return tracedObject{}, res.AutomationNotFound(ctx, ref, nil)
		}
		return o, nil
	case strings.HasPrefix(ref, "script."):
		o, ok, t, err := asScript()
		if err != nil {
			return tracedObject{}, err
		}
		if !ok {
			return tracedObject{}, t.NotFound(nil)
		}
		return o, nil
	}

	a, aOK, aErr := asAutomation()
	if aErr != nil {
		return tracedObject{}, aErr
	}
	s, sOK, _, sErr := asScript()
	if sErr != nil && !aOK {
		return tracedObject{}, sErr
	}
	switch {
	case aOK && sOK:
		return tracedObject{}, resolve.AmbiguousRef("object", ref, []string{a.entityID, s.entityID})
	case aOK:
		return a, nil
	case sOK:
		return s, nil
	}
	return tracedObject{}, refMiss("automation or script", ref, "hactl auto ls, or hactl script ls")
}

func runTraceLs(cmd *cobra.Command, w io.Writer, ref string) error {
	ctx := cmd.Context()
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}
	obj, err := tracedObjectOf(ctx, cfg, ref)
	if err != nil {
		return err
	}

	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if err = ws.Connect(ctx); err != nil {
		return fmt.Errorf("websocket connect: %w", err)
	}
	traces, err := ws.TraceList(ctx, obj.domain)
	_ = ws.Close()
	if err != nil {
		return fmt.Errorf("fetching %s traces: %w", obj.domain, err)
	}
	runs := append([]haapi.TraceSummary(nil), traces[obj.key]...)
	if len(runs) == 0 {
		return emptyListing(cmd, w, "stored runs of "+obj.entityID, 0)
	}
	// Newest first by the wire's own start instant, never by position: HA's
	// list is oldest-first today, and that is an assumption about the wire.
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].Timestamp.Start > runs[j].Timestamp.Start })

	reg := ids.NewRegistry(filepath.Join(cfg.Dir, "cache", "ids.json"))
	if loadErr := reg.Load(); loadErr != nil {
		slog.Warn("could not load ids registry", "error", loadErr)
	}
	tbl := &format.Table{
		Headers: []string{"id", "started", "result", "trigger", "last_step", "error"},
		Rows:    make([][]string, len(runs)),
	}
	// The cell carries the instant; the column decides its shape (#71).
	tbl.SetTimeColumn("started")
	for i, tr := range runs {
		shortID := reg.GetOrCreate("trc", tr.Domain+"."+tr.ItemID+"/"+tr.RunID)
		trigger := ""
		if obj.domain == "automation" {
			trigger = tr.Trigger
		}
		tbl.Rows[i] = []string{shortID, tr.Timestamp.Start, traceResult(tr), trigger, tr.LastStep, tr.Error}
		tbl.SetMachine(i, "run_id", tr.RunID)
		tbl.SetMachine(i, "item_id", tr.ItemID)
	}
	if saveErr := reg.Save(); saveErr != nil {
		slog.Warn("could not save ids registry", "error", saveErr)
	}
	return tbl.Render(w, format.RenderOpts{
		Top:      topRows(),
		Full:     flagFull,
		JSON:     flagJSON,
		Compact:  true,
		MoreHint: "try --top N",
	})
}
