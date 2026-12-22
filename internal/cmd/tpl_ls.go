package cmd

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/resolve"
)

// `tpl ls` (#294, D-399): every template entity, and which command owns it.

var tplLsCmd = &cobra.Command{
	Use:   "ls",
	Args:  takesNone(),
	Short: "List template entities and which command owns each (template YAML, UI helper, or none)",
	Long: "List every template entity Home Assistant registered, and in `source` which command owns it: " +
		"file (template YAML the companion reads and edits; tpl cat|delete take its id), ui (a template " +
		"helper, a config entry; config show|delete take its id) or yaml (no YAML the companion reads " +
		"holds it, such as a ghost; no hactl command edits it). Needs the companion.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runTplLs(cmd, cmd.OutOrStdout())
	},
}

func init() {
	// Read from the invocation's own flag set, not a package variable (D-391).
	tplLsCmd.Flags().String("pattern", "", "filter by entity_id or id (substring or glob, e.g. sensor.pv_*)")
	tplCmd.AddCommand(tplLsCmd)
}

// The three owners a template entity can have (D-399).
const (
	tplSourceFile = "file"
	tplSourceUI   = "ui"
	tplSourceYAML = "yaml"
)

// tplLsRow is one template entity, or one template YAML entry HA registered
// no entity for.
type tplLsRow struct {
	entityID      string
	state         string
	source        string
	id            string
	name          string
	configEntryID string
}

func runTplLs(cmd *cobra.Command, w io.Writer) error {
	ctx := cmd.Context()
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}
	// The companion first: without its list, a file entry and a package entry
	// look the same, and a guess would be the confident negative H-7 forbids.
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	var fileEntries []companion.TemplateDefinition
	switch list, lerr := cc.ListTemplates(ctx); {
	case lerr == nil:
		fileEntries = list.Templates
	case isNoTemplateFile(lerr):
		// 404 is the companion's answer that no file holding template entries
		// exists (an instance whose template entities are all UI helpers): an
		// empty list, not an unknown one. Any other failure leaves file and
		// yaml indistinguishable, so it is the answer (H-7).
	default:
		return fmt.Errorf("listing the template YAML: %w", lerr)
	}

	client := sessionOf(ctx).restFor(cfg)
	ws := client.WSClient()
	if err = ws.Connect(ctx); err != nil {
		return fmt.Errorf("websocket connect: %w", err)
	}
	reg, err := ws.EntityRegistryList(ctx)
	_ = ws.Close()
	if err != nil {
		return fmt.Errorf("fetching entity registry: %w", err)
	}
	states, err := fetchDomainStates(ctx, client, "")
	if err != nil {
		return err
	}

	rows, err := buildTplLsRows(fileEntries, reg, states)
	if err != nil {
		return err
	}
	total := len(rows)
	pattern, err := cmd.Flags().GetString("pattern")
	if err != nil {
		return err
	}
	rows = filterTplLsRows(rows, pattern)
	if len(rows) == 0 {
		return emptyListing(cmd, w, "template entities", total)
	}

	tbl := &format.Table{
		Headers: []string{"entity_id", "state", "source", "id", "name"},
		Rows:    make([][]string, len(rows)),
	}
	tbl.SetWidth("state", entStateWidth)
	for i, r := range rows {
		tbl.Rows[i] = []string{r.entityID, r.state, r.source, r.id, r.name}
		tbl.SetMachine(i, "config_entry_id", r.configEntryID)
	}
	return tbl.Render(w, format.RenderOpts{
		Top:      topRows(),
		Full:     flagFull,
		JSON:     flagJSON,
		Compact:  true,
		MoreHint: "try --pattern '<glob>' or --top N",
	})
}

// isNoTemplateFile reports the companion's 404 on GET /v1/config/templates:
// no file Home Assistant reads template entries from exists (companion
// wiring.load_domain, D-399).
func isNoTemplateFile(err error) bool {
	status, ok := haapi.HTTPStatus(err)
	return ok && status == http.StatusNotFound
}

// filterTplLsRows keeps the rows --pattern matches on an identifier the row
// prints, entity_id or id (D-1), whatever the case (D-2).
func filterTplLsRows(rows []tplLsRow, pattern string) []tplLsRow {
	if pattern == "" {
		return rows
	}
	return slices.DeleteFunc(rows, func(r tplLsRow) bool {
		return !matchPattern(r.entityID, pattern) && !matchPattern(r.id, pattern)
	})
}

// buildTplLsRows joins the registry's template entities to the companion's
// template list (D-399): a registry row whose unique_id stands for an entry of
// the list (resolve.TemplateFileKey, the forms `tpl cat` resolves) is `file`,
// one owned by a config entry is `ui`, any other is `yaml`. A file entry no
// registry row stands for is listed too, without an entity_id. The rows are
// ordered by entity_id, the file entries without one after them.
func buildTplLsRows(file []companion.TemplateDefinition, reg []haapi.EntityRegistryEntry, states []statesEnvelope) ([]tplLsRow, error) {
	var fileUIDs []string
	for _, t := range file {
		if t.UniqueID != "" && !slices.Contains(fileUIDs, t.UniqueID) {
			fileUIDs = append(fileUIDs, t.UniqueID)
		}
	}
	byEntity := make(map[string]statesEnvelope, len(states))
	for _, s := range states {
		byEntity[s.EntityID] = s
	}

	var rows []tplLsRow
	claimed := map[string]bool{}
	for _, e := range reg {
		if e.Platform != "template" {
			continue
		}
		r := tplLsRow{entityID: e.EntityID, name: e.Name}
		if r.name == "" {
			r.name = e.OrigName
		}
		if s, ok := byEntity[e.EntityID]; ok {
			// H-21: only the rows listed are decoded, into the one attribute
			// this listing reads.
			var attrs struct {
				FriendlyName string `json:"friendly_name"`
			}
			if err := decodeStateAttributes(s, &attrs); err != nil {
				return nil, fmt.Errorf("parsing states: %w", err)
			}
			r.state = s.State
			if attrs.FriendlyName != "" {
				r.name = attrs.FriendlyName
			}
		}
		switch key, inFile := resolve.TemplateFileKey(e.UniqueID, fileUIDs); {
		case e.ConfigEntryID != "":
			r.source, r.id, r.configEntryID = tplSourceUI, e.ConfigEntryID, e.ConfigEntryID
		case inFile:
			r.source, r.id = tplSourceFile, key
			claimed[key] = true
		default:
			r.source, r.id = tplSourceYAML, e.UniqueID
		}
		rows = append(rows, r)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].entityID < rows[j].entityID })

	for _, t := range file {
		if t.UniqueID != "" && claimed[t.UniqueID] {
			continue
		}
		if t.UniqueID != "" {
			claimed[t.UniqueID] = true
		}
		rows = append(rows, tplLsRow{source: tplSourceFile, id: t.UniqueID, name: t.Name})
	}
	return rows, nil
}
