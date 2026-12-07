package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
)

// tplEntityDomains are the entity-domain keys a modern `template:` block can
// declare. Their presence marks the input as a full block rather than a bare
// entity item. Mirrors the companion's _ENTITY_DOMAINS.
var tplEntityDomains = []string{
	"sensor", "binary_sensor", "number", "select", "button", "image", "weather",
	"light", "switch", "lock", "cover", "fan", "device_tracker", "event",
	"alarm_control_panel", "update", "vacuum",
}

// tplBlockKeys are block-level keys (modern plural + legacy singular) that make
// a block trigger-based; they must never appear inside an entity item.
var tplBlockKeys = []string{
	"trigger", "triggers", "action", "actions", "condition", "conditions",
}

// tplKind classifies a create input as either a full block or a bare entity item.
type tplKind struct {
	isBlock      bool
	triggerBased bool
	domains      []string
	strayKey     string // a block-level key found inside a bare item (a corruption trap)
}

// classifyTemplate inspects create input to decide whether it is a full block
// (has an entity-domain key) or a bare entity item, and flags a bare item that
// carries a block-level trigger/action/condition key.
func classifyTemplate(content string) (tplKind, error) {
	var m map[string]any
	if err := yaml.Unmarshal([]byte(content), &m); err != nil {
		return tplKind{}, fmt.Errorf("parsing template YAML (expected a single entity item or block mapping): %w", err)
	}
	if m == nil {
		return tplKind{}, errors.New("template file is empty")
	}
	var k tplKind
	for _, d := range tplEntityDomains {
		if _, ok := m[d]; ok {
			k.isBlock = true
			k.domains = append(k.domains, d)
		}
	}
	for _, t := range tplBlockKeys {
		if _, ok := m[t]; ok {
			k.triggerBased = true
			if !k.isBlock && k.strayKey == "" {
				k.strayKey = t
			}
		}
	}
	return k, nil
}

var flagTplFile string
var flagTplConfirm bool
var flagTplDomain string

var tplCmd = family(&cobra.Command{
	Use:        "tpl",
	SuggestFor: []string{"template", "templates"},
	Short:      "Evaluate Jinja templates; create, print and delete template entities",
	Long:       "Evaluate Jinja2 templates and manage template sensor definitions.",
})

var tplEvalCmd = &cobra.Command{
	Use:   "eval [template]",
	Short: "Evaluate a template",
	Long:  "Evaluate an inline template string or a template from a file (-f).",
	Args:  takesAtMost(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runTplEval(cmd.Context(), cmd.OutOrStdout(), args)
	},
}

var tplCatCmd = &cobra.Command{
	Use:   "cat <unique_id>",
	Short: "Print a template entity's remote config as YAML",
	Long:  "Fetch and print the current remote YAML definition of a template sensor (via the companion).",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runTplCat(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

func init() {
	tplEvalCmd.Flags().StringVarP(&flagTplFile, "file", "f", "", "read template from file")
	tplCreateCmd.Flags().StringVarP(&flagTplFile, "file", "f", "", "YAML file for the new template (an entity item or a full block)")
	tplCreateCmd.Flags().StringVar(&flagTplDomain, "domain", "sensor", "domain for a bare entity item (default sensor); ignored for a full block")
	tplCreateCmd.Flags().BoolVar(&flagTplConfirm, "confirm", false, "actually create (default is dry-run)")
	tplDeleteCmd.Flags().BoolVar(&flagTplConfirm, "confirm", false, "actually delete (default is dry-run)")
	tplCmd.AddCommand(tplEvalCmd, tplCatCmd, tplCreateCmd, tplDeleteCmd)
	rootCmd.AddCommand(tplCmd)
}

// runTplCat prints a template sensor's remote YAML config verbatim. The
// companion returns the definition as YAML text in resp.Content.
func runTplCat(ctx context.Context, w io.Writer, tplRef string) error {
	markStructuredOutput()
	cfg, err := config.Load(flagDir)
	if err != nil {
		return err
	}
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	target, err := resolveTemplateRef(ctx, cfg, cc, "cat", tplRef)
	if err != nil {
		return err
	}
	resp, err := cc.GetTemplate(ctx, target.UniqueID)
	if err != nil {
		if isNotFound(err) {
			return target.notFound(err)
		}
		return fmt.Errorf("fetching template: %w", err)
	}
	_, _ = fmt.Fprint(w, resp.Content)
	return nil
}

var tplCreateCmd = &cobra.Command{
	Use:   "create",
	Args:  takesNone(),
	Short: "Create a new template entry (dry-run by default)",
	Long: `Create a new template entry from a YAML file via the companion. Use --confirm to apply.

The file may be either:

  * a bare entity item (state-based), placed into a block for --domain:

      unique_id: room_temp
      name: Room Temp
      state: "{{ states('sensor.x') | float }}"

  * a full block, used for trigger-based or multi-domain entries — the
    trigger/action/condition lives at the block level, never inside the entity:

      triggers:
        - trigger: state
          entity_id: sensor.source
      sensor:
        - name: Sampled
          unique_id: sampled
          state: "{{ trigger.to_state.state }}"

A full block may declare any template entity domain (sensor, binary_sensor,
number, select, button, weather, light, switch, cover, fan, lock, vacuum,
alarm_control_panel, event, image, device_tracker, update).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runTplCreate(cmd.Context(), cmd.OutOrStdout())
	},
}

var tplDeleteCmd = &cobra.Command{
	Use:   "delete <unique_id>",
	Short: "Delete a template entity (dry-run by default)",
	Long:  "Delete a template entity from HA via the companion. Use --confirm to apply.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runTplDelete(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

func runTplEval(ctx context.Context, w io.Writer, args []string) error {
	tpl, err := resolveTemplate(args)
	if err != nil {
		return err
	}

	cfg, err := config.Load(flagDir)
	if err != nil {
		return err
	}

	client := haapi.New(cfg.URL, cfg.Token)
	result, err := client.RenderTemplate(ctx, tpl)
	if err != nil {
		return fmt.Errorf("rendering template: %w", err)
	}

	// H-10: HA renders a template to a STRING, and for non-scalars that string
	// is Python's repr — `['a', 'b']`, `None`, `True`. Echoing it under --json
	// produced output that was not JSON at all. hactl cannot faithfully reparse
	// Python repr (`'` vs `"`, None/True, tuples), and guessing would silently
	// corrupt values, so the rendered text is returned verbatim inside a JSON
	// envelope: always parseable, never lossy.
	if flagJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			Template string `json:"template"`
			Result   string `json:"result"`
		}{Template: tpl, Result: strings.TrimRight(result, "\n")})
	}

	_, _ = fmt.Fprintln(w, result)
	return nil
}

// resolveTemplate picks the template to render from the two places a caller may
// put one.
//
// Both at once is refused. `tpl eval "{{ 1+1 }}" -f file.jinja` used to evaluate
// the file and discard the argument, printing nothing on either stream about
// the input it had thrown away (H-25, #6) — the same defect `dash show --raw
// --yaml` had one flag over, and refused for the same reason (D-26): a
// precedence nobody documented is a rule every caller has to learn, and naming
// the winner in the output is not available under `--json`. This is the only
// place in the tree where a positional and a flag name the same input; every
// other `-f` sits beside a positional that names the OBJECT being written.
func resolveTemplate(args []string) (string, error) {
	if flagTplFile != "" && len(args) > 0 {
		return "", &flagContractError{fmt.Sprintf(
			"the template argument %q and -f %s each name a template to evaluate and only one can be honoured; pass one",
			args[0], flagTplFile)}
	}
	if flagTplFile != "" {
		data, err := os.ReadFile(flagTplFile) //nolint:gosec // file path provided by user via CLI flag
		if err != nil {
			return "", fmt.Errorf("reading template file: %w", err)
		}
		return string(data), nil
	}
	if len(args) == 0 {
		return "", errors.New("provide a template string or use -f <file>")
	}
	return args[0], nil
}

func runTplCreate(ctx context.Context, w io.Writer) error {
	if flagTplFile == "" {
		return errors.New("--file / -f is required for create")
	}

	data, err := os.ReadFile(flagTplFile) //nolint:gosec // file path provided by user via CLI flag
	if err != nil {
		return fmt.Errorf("reading file: %w", err)
	}
	content := string(data)

	kind, err := classifyTemplate(content)
	if err != nil {
		return err
	}
	// Fail fast on the classic corruption trap: a trigger nested inside an
	// entity item. HA rejects it and the companion would too — catch it here
	// with actionable guidance before anything is written.
	if kind.strayKey != "" {
		return fmt.Errorf(
			"%q belongs at the block level, not inside an entity item; supply a full block "+
				"(e.g. `triggers: [...]` alongside `sensor: [ {...} ]`)", kind.strayKey)
	}

	// The plan: create on every unique_id the file declares; an entity
	// without one has no address, so the create is refused (D-78).
	note, err := checkWritePlan(w, !flagTplConfirm, tplCreatePlan(content).addCandidate(ctx, "template", []byte(content)))
	if err != nil {
		return err
	}

	if !flagTplConfirm {
		if _, connErr := connectCompanion(ctx); connErr != nil {
			return connErr
		}
		plan := dryRun("create template").
			with("file", flagTplFile).
			with("shape", templateShape(kind))
		if kind.isBlock {
			plan = plan.with("domains", strings.Join(kind.domains, ", "))
		} else {
			plan = plan.with("domain", flagTplDomain)
		}
		return plan.with("bytes", len(data)).withPolicy(note).render(w)
	}

	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}

	resp, err := cc.CreateTemplate(ctx, content, flagTplDomain)
	if err != nil {
		return fmt.Errorf("creating template: %w", err)
	}

	res := done("create template").
		with("unique_id", resp.UniqueID).
		with("shape", templateShape(kind)).
		with("reloaded", resp.Reloaded)
	switch {
	case kind.triggerBased:
		res = res.with("domains", strings.Join(kind.domains, ", ")).
			text("created trigger-based template %q", resp.UniqueID)
	case kind.isBlock:
		res = res.with("domains", strings.Join(kind.domains, ", ")).
			text("created template %q", resp.UniqueID)
	default:
		res = res.with("domain", flagTplDomain).
			text("created template %q (domain=%s)", resp.UniqueID, flagTplDomain)
	}
	// A template.yaml that no `template:` key !include's is written happily and
	// never read: HA reports no reload, and without this the command claimed
	// success for a definition that will never produce an entity.
	if !resp.Reloaded {
		// The reason, when the companion has one, replaces the rhetorical
		// question this line used to end on — an operator asked "is the include
		// there?" had no way to see HA's actual answer.
		if resp.ReloadError != "" {
			res = res.warn("template written but HA did not confirm reload: %s", resp.ReloadError)
		} else {
			res = res.warn("template written but HA did not confirm reload " +
				"(is `template: !include template.yaml` in configuration.yaml?)")
		}
	}
	res = warnTemplateEntities(res, resp.Entities)
	res = warnIfReformatted(res, resp.Reformatted)
	return res.render(w)
}

// templateShape names what `tpl create` just wrote, in the same vocabulary the
// preview uses, so the plan and the result describe one thing.
func templateShape(kind tplKind) string {
	switch {
	case kind.triggerBased:
		return "trigger-based block"
	case kind.isBlock:
		return "state-based block"
	default:
		return "entity item"
	}
}

func runTplDelete(ctx context.Context, w io.Writer, tplRef string) error {
	cfg, err := config.Load(flagDir)
	if err != nil {
		return err
	}

	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}

	// Resolve before planning, so the dry run fails exactly where the
	// confirmed run would rather than describing a delete that cannot happen.
	target, err := resolveTemplateRef(ctx, cfg, cc, "delete", tplRef)
	if err != nil {
		return err
	}
	uniqueID := target.UniqueID
	remote, err := cc.GetTemplate(ctx, uniqueID)
	if err != nil {
		if isNotFound(err) {
			return target.notFound(err)
		}
		return fmt.Errorf("fetching template %q: %w", uniqueID, err)
	}

	// Resolved while the entities are still real; afterwards a registry entry
	// is indistinguishable from an older ghost. The resolver joined the
	// registry by every form a registry unique_id stands for — the exact match
	// this used to make missed an entity of a block with a unique_id of its
	// own, whose registry unique_id is "<block>-<entity>" (D-107), and left
	// its row behind.
	orphans := target.EntityIDs

	// The plan: delete on the template + the registry cleanup that follows it.
	note, err := checkWritePlan(w, !flagTplConfirm, deletePlan("delete template", policy.KindTemplate, uniqueID, orphans...))
	if err != nil {
		return err
	}

	if !flagTplConfirm {
		return dryRun("delete template").
			with("unique_id", remote.UniqueID).
			with("entities", strings.Join(orphans, ", ")).
			withJSONOnly("entity_ids", nonNil(orphans)).
			withPolicy(note).
			render(w)
	}

	if _, err := cc.DeleteTemplate(ctx, uniqueID); err != nil {
		return fmt.Errorf("deleting template: %w", err)
	}

	for _, entityID := range orphans {
		removeOrphanedEntity(ctx, cfg, entityID)
	}
	return done("delete template").
		with("unique_id", uniqueID).
		with("entities", strings.Join(orphans, ", ")).
		with("entity_ids", nonNil(orphans)).
		text("deleted template %q", uniqueID).
		render(w)
}
