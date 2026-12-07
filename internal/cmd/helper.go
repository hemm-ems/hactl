package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/degeneracy"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
)

// helperDomains lists every HA domain a helper entity can live in — the
// superset used to discover storage-backed (UI-created) helpers via
// /api/states. This is wider than the companion's YAML-managed domain set
// (see hactl-companion routes/helpers.py ALLOWED_DOMAINS): input_button has
// no YAML equivalent, so it only ever shows up here, sourced from storage.
var helperDomains = []string{
	"input_boolean", "input_number", "input_select", "input_text",
	"input_datetime", "input_button", "counter", "timer", "schedule",
}

// helperCreateDomains is the narrower set `helper create` can write: the
// companion's own ALLOWED_DOMAINS, which is helperDomains minus input_button —
// input_button exists only as a UI collection and has no YAML schema at all.
//
// Two sets rather than one, because read and write have different reach and a
// single list would have to be wrong for one of them. The companion says the
// same thing in the same words (`STORAGE_DOMAINS > ALLOWED_DOMAINS`), and
// TestE2EHelperCreateDomainSetMatchesTheCompanionCLI holds this copy to the
// companion's by asking it, so the mirror cannot drift into folklore.
//
// The set is checked locally because the companion's is not the only gate a
// create passes, and the other one answers a DIFFERENT question. C-10's wiring
// probe asks whether Home Assistant reads `<domain>` config from a file this
// route can extend — true of `script`, `automation` and `template`, none of
// which `helper create` may write. So `helper create script -f x.yaml` printed
// "dry-run: would create helper" at exit 0 while --confirm answers 400
// "Invalid helper domain" (H-2). One predicate was standing in for two
// questions, which is the same shape as live-fire #24 and D-24.
var helperCreateDomains = []string{
	"counter", "input_boolean", "input_datetime", "input_number",
	"input_select", "input_text", "schedule", "timer",
}

// helperRow is one row in the merged helper listing: either a YAML helper
// (companion-managed, editable via `helper create`/`set`/`delete`) or a
// storage-backed helper entity discovered live in HA's .storage — not
// editable through hactl's helper CRUD. See issue #71.
type helperRow struct {
	ID     string
	Name   string
	Domain string
	Icon   string
	// Source is what Home Assistant says the helper is, never which of the two
	// reads above produced the row. Empty means HA did not say — see
	// helperSourceOf and H-28.
	Source string
}

var flagHelperDomain string
var flagHelperPattern string
var flagHelperName string
var flagHelperFile string
var flagHelperConfirm bool
var flagHelperSource string

var helperCmd = family(&cobra.Command{
	Use:        "helper",
	SuggestFor: []string{"helpers", "input_boolean", "input_number"},
	Short:      "Manage HA helpers (input_boolean, counter, timer, etc.)",
	Long: "List, create, and delete Home Assistant helper entities: YAML helpers via the companion, " +
		"storage (UI) helpers over Home Assistant's WebSocket.",
})

var helperLsCmd = &cobra.Command{
	Use:   "ls",
	Args:  takesNone(),
	Short: "List helpers",
	Long: "List all helpers, optionally filtered by domain. Unions YAML helpers (companion-managed) " +
		"with helper entities discovered live via the entity states, distinguished by a source " +
		"column: yaml (defined in a file), storage (created in the HA UI), or blank when Home " +
		"Assistant does not say — which is what a restored ghost looks like. A yaml or storage " +
		"helper is deleted with 'helper delete'; a blank row has no definition left to delete.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runHelperLs(cmd, cmd.OutOrStdout())
	},
}

var helperShowCmd = &cobra.Command{
	Use:   "show <id>",
	Short: "Show helper details",
	Long:  "Show the YAML definition of a helper entity, by its id or its entity_id.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runHelperShow(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var helperCatCmd = &cobra.Command{
	Use:   "cat <id>",
	Short: "Print a helper's remote config as YAML",
	Long:  "Fetch and print the current remote YAML definition of a helper, by its id or its entity_id, with no header (pipe-friendly).",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runHelperCat(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var helperCreateCmd = &cobra.Command{
	Use:   "create <domain>",
	Short: "Create a new helper (dry-run by default)",
	Long: `Create a new helper from a YAML file.
--source yaml (the default) appends it to the domain's helper file via the
companion; domains: input_boolean, input_number, input_select, input_text,
input_datetime, counter, timer, schedule.
--source storage creates it in Home Assistant's own store, as the UI does, with
no companion and whatever configuration.yaml looks like; it also takes
input_button.
Use --confirm to apply.`,
	Args: takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runHelperCreate(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var helperDeleteCmd = &cobra.Command{
	Use:   "delete <id>",
	Short: "Delete a helper (dry-run by default)",
	Long: "Delete a helper, by its id or its entity_id. A YAML helper is removed by the companion from " +
		"the file that defines it — its own file, configuration.yaml or a package — with the file " +
		"backed up and the config checked before and after; the preview makes the same checks. A " +
		"storage (UI) helper is backed up to backups/helpers/ first and deleted over Home Assistant's " +
		"WebSocket, by its entity_id also without a companion. Use --confirm to apply.",
	Args: takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runHelperDelete(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

func init() {
	helperLsCmd.Flags().StringVar(&flagHelperDomain, "domain", "", "filter by domain (e.g. input_boolean)")
	helperLsCmd.Flags().StringVar(&flagHelperPattern, "pattern", "", "filter by helper id (substring or glob)")
	helperLsCmd.Flags().StringVar(&flagHelperName, "name", "", "filter by display name substring")
	helperCreateCmd.Flags().StringVarP(&flagHelperFile, "file", "f", "", "YAML file for the new helper")
	helperCreateCmd.Flags().BoolVar(&flagHelperConfirm, "confirm", false, "actually create (default is dry-run)")
	helperCreateCmd.Flags().StringVar(&flagHelperSource, "source", helperSourceYAML,
		"where the helper lives: yaml (a file, via the companion) or storage (Home Assistant's store, as the UI creates it)")
	helperDeleteCmd.Flags().BoolVar(&flagHelperConfirm, "confirm", false, "actually delete (default is dry-run)")
	helperCmd.AddCommand(helperLsCmd, helperShowCmd, helperCatCmd, helperCreateCmd, helperDeleteCmd)
	rootCmd.AddCommand(helperCmd)
}

// runHelperCat prints a helper's remote YAML config verbatim, without the
// id/domain header that `helper show` prints — pipe-friendly and consistent
// with `auto cat` / `script cat` / `tpl cat`.
func runHelperCat(ctx context.Context, w io.Writer, helperID string) error {
	markStructuredOutput()
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	resp, err := cc.GetHelper(ctx, helperID)
	if err != nil {
		if refErr := helperRefError(helperID, err); refErr != nil {
			return refErr
		}
		return fmt.Errorf("fetching helper: %w", err)
	}
	_, _ = fmt.Fprint(w, resp.Content)
	return nil
}

// runHelperLs lists the union of YAML-sourced helpers (companion's per-domain
// files) and storage-backed helper entities (created in the HA UI, living in
// .storage — invisible to the companion, which only ever reads/writes YAML).
// Most real instances create helpers in the UI, so listing YAML alone reports
// "no helpers" while dozens exist live. See issue #71.
func runHelperLs(cmd *cobra.Command, w io.Writer) error {
	ctx := cmd.Context()
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}

	// Fetch unfiltered: --domain is applied below, after storage helpers are
	// merged in, so it also reaches storage-only domains (e.g. input_button)
	// the companion's YAML CRUD doesn't manage.
	resp, err := cc.ListHelpers(ctx, "")
	if err != nil {
		return fmt.Errorf("listing helpers: %w", err)
	}

	rows := make([]helperRow, 0, len(resp.Helpers))
	yamlEntityIDs := make(map[string]bool, len(resp.Helpers))
	for _, h := range resp.Helpers {
		// Not the invented value #104 was about, and the difference is the
		// reason it stays: GET /v1/config/helpers reads YAML files and nothing
		// else (companion routes/helpers.py get_helpers -> _load_helpers), so
		// "this came from a YAML file" is what the route answered, not what
		// hactl concluded because no other read had claimed the row.
		rows = append(rows, helperRow{ID: h.ID, Name: h.Name, Domain: h.Domain, Icon: h.Icon, Source: helperSourceYAML})
		yamlEntityIDs[h.Domain+"."+h.ID] = true
	}
	storage, err := fetchStorageHelpers(ctx, yamlEntityIDs)
	if err != nil {
		return err
	}
	rows = append(rows, storage...)
	// Before the filters run: the number that tells a caller whether their
	// filter missed or the instance is empty. See emptyListing.
	total := len(rows)

	if flagHelperDomain != "" {
		rows = filterHelperRowsByDomain(rows, flagHelperDomain)
	}
	if flagHelperPattern != "" {
		rows = filterHelperRowsByPattern(rows, flagHelperPattern)
	}
	if flagHelperName != "" {
		rows = filterHelperRowsByName(rows, flagHelperName)
	}

	if len(rows) == 0 {
		return emptyListing(cmd, w, "helpers", total)
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Domain != rows[j].Domain {
			return rows[i].Domain < rows[j].Domain
		}
		return rows[i].ID < rows[j].ID
	})

	tbl := &format.Table{
		Headers: []string{"id", "name", "domain", "icon", "source"},
		Rows:    make([][]string, len(rows)),
	}
	for i, r := range rows {
		tbl.Rows[i] = []string{r.ID, r.Name, r.Domain, r.Icon, r.Source}
	}

	return tbl.Render(w, format.RenderOpts{
		Top:     topRows(),
		Full:    flagFull,
		JSON:    flagJSON,
		Compact: true,
	})
}

// fetchStorageHelpers discovers UI-created helper entities by scanning
// /api/states for entities in a helper domain (helperDomains) that the
// companion's YAML listing didn't already report (skip, keyed by entity_id).
// The id shown is the full entity_id, not a bare slug: unlike YAML helpers,
// there is no `helper show`/`cat` lookup for these — use `ent show` instead.
// Failures here are logged and treated as "no storage helpers found" rather
// than failing the whole command: an unreachable HA shouldn't hide the
// YAML-sourced list that already answered above.
func fetchStorageHelpers(ctx context.Context, skip map[string]bool) ([]helperRow, error) {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		slog.Warn("could not load config for storage helper discovery", "error", err)
		return nil, nil
	}

	client := sessionOf(ctx).restFor(cfg)
	data, err := client.GetStates(ctx)
	if err != nil {
		slog.Warn("could not fetch states for storage helper discovery", "error", err)
		return nil, nil
	}

	var states []entityState
	if unmarshalErr := json.Unmarshal(data, &states); unmarshalErr != nil {
		slog.Warn("could not parse states for storage helper discovery", "error", unmarshalErr)
		return nil, nil
	}
	// An unreachable HA is best-effort; a states payload that decoded to
	// nothing is not — it would silently hide every storage helper.
	if degErr := degeneracy.Check("/api/states", &states); degErr != nil {
		return nil, degErr
	}

	domains := make(map[string]bool, len(helperDomains))
	for _, d := range helperDomains {
		domains[d] = true
	}

	var rows []helperRow
	for _, s := range states {
		domain := haapi.EntityIDDomain(s.EntityID)
		if !domains[domain] || skip[s.EntityID] {
			continue
		}
		name, _ := s.Attributes["friendly_name"].(string)
		if name == "" {
			name = s.EntityID
		}
		icon, _ := s.Attributes["icon"].(string)
		rows = append(rows, helperRow{
			ID: s.EntityID, Name: name, Domain: domain, Icon: icon,
			Source: helperSourceOf(s.Attributes),
		})
	}
	return rows, nil
}

// helperSourceOf reads Home Assistant's own verdict on where a helper is
// defined, and returns "" when it does not give one.
//
// This function is the whole of finding #104. The rows above used to be
// labelled `storage` unconditionally, which made the column report *which of
// hactl's two reads had produced the row* rather than anything about the
// helper: the companion's per-domain YAML files answered first, and everything
// else that turned up in a helper domain was declared UI-created by
// elimination. A domain written inline in `configuration.yaml` is in no
// `<domain>.yaml`, so five helpers on the reference instance were announced as
// created in the UI, refused by `helper set`/`delete` with a false reason, and
// 404'd by `helper show` under a message listing every file it had searched.
//
// HA settles it on the wire. `editable` is set by the helper collection itself
// — true for a storage collection, false for a YAML one — and it was in the
// same state payload the entity was being read out of.
//
// The third arm is the one that has to be written down rather than assumed.
// `editable` is ABSENT on a restored ghost: the integration no longer provides
// the entity, HA serves the registry entry with `restored: true` and almost no
// attributes, and 10 of the reference instance's 222 helper entities are in
// that state. Reading absent as false would call every one of them a YAML
// helper — WP12's Lesson 1 exactly, a zero value taken for evidence. So an
// unstated source stays unstated, which is the same choice `helper show`
// already makes for a companion that predates the field.
func helperSourceOf(attrs map[string]any) string {
	editable, stated := attrs["editable"].(bool)
	switch {
	case stated && editable:
		return helperSourceStorage
	case stated:
		return helperSourceYAML
	default:
		return ""
	}
}

// filterHelperRowsByDomain keeps rows in exactly one domain, matched without
// regard to case (D-2).
//
// It compared with `==` while --pattern and --name in the same command were
// explicitly case-insensitive, so `helper ls --domain INPUT_BOOLEAN` answered
// for 60 real input_boolean helpers — and answered it through the same "no
// helpers" line that claims the instance holds none. Domain names are always
// lowercase in HA, which is precisely why nothing here had a stake in the
// answer and why the pole had to be decided rather than harmonised toward the
// flag with nothing to lose.
func filterHelperRowsByDomain(rows []helperRow, domain string) []helperRow {
	out := make([]helperRow, 0, len(rows))
	for _, r := range rows {
		if strings.EqualFold(r.Domain, domain) {
			out = append(out, r)
		}
	}
	return out
}

// filterHelperRowsByPattern keeps rows whose id matches the glob/substring
// pattern, case-insensitively via the shared matchPattern (D-2). The id is
// the identifier hactl resolves for a helper — the YAML slug for
// companion-managed rows, the full entity_id for storage rows — and per D-1
// --pattern matches identifiers only; display names are --name's job.
func filterHelperRowsByPattern(rows []helperRow, pattern string) []helperRow {
	out := make([]helperRow, 0, len(rows))
	for _, r := range rows {
		if matchPattern(r.ID, pattern) {
			out = append(out, r)
		}
	}
	return out
}

// filterHelperRowsByName keeps rows whose display name contains the needle,
// case-insensitively like every sibling name filter (D-2, cf. device ls).
func filterHelperRowsByName(rows []helperRow, name string) []helperRow {
	out := make([]helperRow, 0, len(rows))
	for _, r := range rows {
		if containsFold(r.Name, name) {
			out = append(out, r)
		}
	}
	return out
}

func runHelperShow(ctx context.Context, w io.Writer, helperID string) error {
	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}

	resp, err := cc.GetHelper(ctx, helperID)
	if err != nil {
		if refErr := helperRefError(helperID, err); refErr != nil {
			return refErr
		}
		return fmt.Errorf("fetching helper: %w", err)
	}

	// --json used to be a byte-for-byte no-op here: the flag was never read and
	// the text form came back, exit 0, so a caller that standardised on --json
	// got a hard parse error from a command every one of whose siblings returns
	// an object. It survived because `helper show` sat on json_contract_test's
	// `companionRequired` list, which the sweep printed instead of asserting
	// on. That list is gone: the sweep's fixture now stands up a companion stub
	// (json_contract_companion_test.go), so TestJSONContract asserts this
	// branch. Its verbatim sibling is `helper cat`; this command is not
	// verbatim.
	if flagJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		out := map[string]any{
			"id":      resp.ID,
			"domain":  resp.Domain,
			"content": resp.Content,
		}
		if resp.Source != "" {
			out["source"] = resp.Source
		}
		return enc.Encode(out)
	}

	_, _ = fmt.Fprintf(w, "id:     %s\n", resp.ID)
	_, _ = fmt.Fprintf(w, "domain: %s\n", resp.Domain)
	// The same column `helper ls` shows, on the same helper. Omitted rather than
	// guessed when the companion predates the field: printing "yaml" for an
	// unknown source would be inventing the one fact this line exists to state.
	if resp.Source != "" {
		_, _ = fmt.Fprintf(w, "source: %s\n", resp.Source)
	}
	_, _ = fmt.Fprintf(w, "---\n%s", resp.Content)
	return nil
}

// helperSourceStorage is the companion's marker for a helper created in HA's
// UI: readable, never editable through this CLI.
const helperSourceStorage = "storage"

// helperSourceYAML is its counterpart: a helper defined in a YAML file. The
// companion says it for a file it manages; HA says it, for any file at all, by
// reporting the entity as not editable.
const helperSourceYAML = "yaml"

func runHelperCreate(ctx context.Context, w io.Writer, domain string) error {
	if flagHelperFile == "" {
		return errors.New("--file / -f is required for create")
	}

	// The route, then the domain, both locally: the route decides which domains
	// there are (D-239), the domain which file is written, and the remote probe
	// below cannot answer either (see helperCreateDomains).
	source := flagHelperSource
	if source == "" {
		source = helperSourceYAML
	}
	if srcErr := validHelperSource(source); srcErr != nil {
		return srcErr
	}
	domainCheck := validHelperCreateDomain
	if source == helperSourceStorage {
		domainCheck = validHelperStorageDomain
	}
	if domainErr := domainCheck(domain); domainErr != nil {
		return domainErr
	}

	data, err := os.ReadFile(flagHelperFile) //nolint:gosec // file path provided by user via CLI flag
	if err != nil {
		return fmt.Errorf("reading file: %w", err)
	}
	content := string(data)

	// Parse the input before planning. The companion requires a mapping keyed
	// by the helper id; a bare `name:`/`icon:` mapping is a 400 — and nothing
	// documented that, while the preview reported the file's size and happily
	// planned the write.
	helperID, body, err := helperCreateID(content)
	if err != nil {
		return err
	}

	// The id, still locally, and before the network: it is the object_id half
	// of the entity_id this create promises to mint, and Home Assistant's own
	// rule decides whether that is a usable one.
	if idErr := validHelperCreateID(domain, helperID); idErr != nil {
		return idErr
	}

	if source == helperSourceStorage {
		return runHelperCreateStorage(ctx, w, domain, helperID, body, len(data))
	}

	// The plan, before the wiring probe: create on helper:<domain>/<id>.
	note, err := checkWritePlan(ctx, w, !flagHelperConfirm, helperCreatePlan(domain, helperID))
	if err != nil {
		return err
	}

	if !flagHelperConfirm {
		cc, connErr := connectCompanion(ctx)
		if connErr != nil {
			return connErr
		}
		// H-2: the preview fails where --confirm would. Parsing the input is not
		// enough — on an instance whose `input_boolean:` is written inline in
		// configuration.yaml (rather than `!include`-ing a file), every create is
		// a structural 400 and every preview used to print "would create" anyway:
		// 8 domains, 8 confident plans, 8 deterministic failures. The layout is
		// knowable in advance, and only the companion can answer it without
		// hactl re-deriving its include-resolution rules in Go.
		if wiringErr := checkHelperDomainWired(ctx, cc, domain); wiringErr != nil {
			return wiringErr
		}
		return dryRun("create helper").
			with("id", helperID).
			with("domain", domain).
			with("file", flagHelperFile).
			with("bytes", len(data)).
			withPolicy(note).
			render(w)
	}

	cc, err := connectCompanion(ctx)
	if err != nil {
		return err
	}
	resp, err := cc.CreateHelper(ctx, content, domain)
	if err != nil {
		return fmt.Errorf("creating helper: %w", withStorageRouteHint(ctx, cc, domain, err))
	}

	res := done("create helper").
		with("id", resp.ID).
		with("domain", domain).
		with("reloaded", resp.Reloaded).
		withIf(resp.EntityCreated != nil, "entity_created", resp.EntityCreated).
		withIf(resp.EntityID != "", "entity_id", resp.EntityID).
		text("created helper %q (domain=%s)", resp.ID, domain)
	switch {
	case !resp.Reloaded:
		res = res.warn("helper written but HA did not confirm reload%s", reloadReasonSuffix(resp.ReloadError))
	case resp.EntityCreated != nil && !*resp.EntityCreated:
		res = res.warn("helper reloaded but entity %q was not found in HA's live state", resp.EntityID)
	default:
		res = res.text("entity_id: %s", resp.EntityID)
	}
	res = warnIfReformatted(res, resp.Reformatted)
	return res.render(w)
}

// validHelperCreateDomain refuses a domain `helper create` cannot write, in
// the companion's own words and before anything is planned or sent.
func validHelperCreateDomain(domain string) error {
	if slices.Contains(helperCreateDomains, domain) {
		return nil
	}
	return fmt.Errorf("invalid helper domain: %s. Allowed: %s",
		domain, strings.Join(helperCreateDomains, ", "))
}

// validHelperCreateID refuses an id Home Assistant cannot turn into an entity.
//
// The helper id is the object_id half of `<domain>.<id>` — the companion mints
// exactly that entity_id and hactl prints it on success — so the rule is
// haapi.ValidEntityID applied to the id this create will produce, which is HA's
// own VALID_ENTITY_ID mirrored clause by clause and pinned to the running
// container by TestOracleEntityIDRule.
//
// Nothing checked it anywhere: hactl echoed `id: pg w1 space`, `id:
// pg_w1_umlaut_öäü` and a 226-character id back as a plan at exit 0, and the
// companion writes whatever key it is handed. The harm is not the plan. HA
// validates a helper file with `cv.schema_with_slug_keys`, which fails the
// WHOLE mapping on one bad key — so a single unusable id written into a shared
// per-domain file takes every working helper in that file down with it, and
// `check_config` reports it as a config error nowhere near the write.
//
// HA's slug rule and this one differ on exactly one input, the empty string:
// `cv.slug("")` passes (slugify("") == "") while `input_boolean.` is not an
// entity_id anybody can address. Being stricter there is refusing something HA
// would accept into the file and then fail to build an entity from — and a
// blank identifier never resolves to anything in this CLI anyway (#45/#92).
func validHelperCreateID(domain, helperID string) error {
	if haapi.ValidEntityID(domain + "." + helperID) {
		return nil
	}
	return fmt.Errorf("helper id %q is not usable: Home Assistant would create %q, and an entity_id "+
		"is lowercase letters, digits and single underscores, not starting or ending with one "+
		"(no spaces, accents, capitals or dots)", helperID, domain+"."+helperID)
}

// helperCreateID validates a `helper create` input and returns the helper id
// it declares and the mapping under it: the file must be a mapping with
// exactly one top-level key, which is the id (`my_toggle: {name: …}`).
func helperCreateID(content string) (string, map[string]any, error) {
	var top map[string]any
	if err := yaml.Unmarshal([]byte(content), &top); err != nil {
		return "", nil, fmt.Errorf("parsing helper YAML: %w", err)
	}
	if len(top) != 1 {
		return "", nil, fmt.Errorf("helper YAML must be a mapping with exactly one top-level key (the helper id), "+
			"got %d — e.g. `my_toggle:` with `name:`/`icon:` nested under it", len(top))
	}
	for id, body := range top {
		m, ok := body.(map[string]any)
		if !ok {
			return "", nil, fmt.Errorf("helper %q must be a YAML mapping", id)
		}
		return id, m, nil
	}
	return "", nil, errors.New("helper YAML must not be empty")
}

func runHelperDelete(ctx context.Context, w io.Writer, helperID string) error {
	// Both address forms name both sources (D-343): the companion resolves a
	// YAML helper by its key, by <domain>.<key>, and by the entity_id the
	// registry holds, and a storage helper by its entity_id or id. Only an
	// entity_id is also deleted without it — as a storage helper (D-243), the
	// route that refuses it, naming what it is, when it is not one.
	byEntityID := isHelperEntityID(helperID)
	cc, err := connectCompanion(ctx)
	if err != nil {
		if byEntityID {
			slog.Debug("no companion: deleting the entity_id as a storage helper", "error", err)
			return runHelperDeleteByEntityID(ctx, w, helperID)
		}
		return err
	}

	// Resolve before planning, so the dry run fails exactly where the
	// confirmed run would rather than describing a delete that cannot happen.
	//
	// The same slug may exist in two domains: the companion's GET returns the
	// first match, and the confirmed DELETE names that match's domain, so it
	// removes exactly the helper the preview named rather than ending in the
	// 409 a domain-less DELETE gets for an ambiguous slug (D-123).
	remote, err := cc.GetHelper(ctx, helperID)
	if err != nil {
		var denied *enforce.DeniedError
		if byEntityID && !errors.As(err, &denied) {
			slog.Debug("the companion does not resolve the entity_id: deleting it as a storage helper", "error", err)
			return runHelperDeleteByEntityID(ctx, w, helperID)
		}
		if refErr := helperRefError(helperID, err); refErr != nil {
			return refErr
		}
		return fmt.Errorf("fetching helper %q: %w", helperID, err)
	}

	// The companion resolves a storage-backed helper too — that is what makes
	// `helper show`/`cat` work on a UI-managed instance — and answers with its
	// entity_id. Its delete is not the companion's (a 409 there): it goes
	// through Home Assistant's collection, the storage route (D-243).
	if remote.Source == helperSourceStorage {
		entityID := remote.ID
		if !strings.Contains(entityID, ".") {
			entityID = remote.Domain + "." + entityID
		}
		return runHelperDeleteByEntityID(ctx, w, entityID)
	}
	return runHelperDeleteYAML(ctx, w, cc, remote)
}

// runHelperDeleteYAML deletes a YAML helper the companion resolved. Every
// request names the key and domain the companion answered — never the address
// the caller typed, which may be an entity_id — so the plan, the preview and
// the delete are about helper:<domain>/<key> (D-123, D-343).
func runHelperDeleteYAML(ctx context.Context, w io.Writer, cc *companion.Client, remote *companion.HelperResponse) error {
	key, domain := remote.ID, remote.Domain
	entityID := remote.EntityID
	if entityID == "" {
		entityID = domain + "." + key
	}

	// Resolve while the entity is still real; afterwards a registry entry is
	// indistinguishable from an older ghost.
	//
	// This cleanup was the fourth family's share of a fix that reached three.
	// removeOrphanedEntity was extracted precisely so `auto`, `script` and
	// `tpl` would stop leaving different amounts of debris for the same
	// operation — and `helper delete` was not in the sentence, so it kept
	// leaving the `unavailable`/`restored: true` row that docs/manual.md
	// promises is removed, in a block that names `helper delete` explicitly.
	//
	// The cleanup is part of the policy plan (D-78), so while a profile is in
	// effect the preview resolves it too; without one it stays the confirmed
	// run's read (D-58).
	var cfg *config.Config
	orphan := ""
	if flagHelperConfirm || policyInEffect(ctx) {
		var cfgErr error
		if cfg, cfgErr = sessionOf(ctx).Config(); cfgErr == nil {
			orphan = registeredEntityID(ctx, cfg, entityID)
		}
	}
	note, err := checkWritePlan(ctx, w, !flagHelperConfirm,
		deletePlan("delete helper", policy.KindHelper, domain+"/"+key, orphan))
	if err != nil {
		return err
	}

	if !flagHelperConfirm {
		return previewHelperDeleteYAML(ctx, w, cc, remote, note)
	}

	// The delete always names the domain the preview resolved (and the plan
	// checked), with or without a policy, so the companion acts on exactly
	// helper:<domain>/<key> (D-123, superseding D-92's profile-only domain).
	resp, err := cc.DeleteHelper(ctx, key, domain)
	if err != nil {
		return helperDeleteError(remote, err, true)
	}

	// The domain reload removes the entity and its registry entry (D-343's
	// oracle); an entry still there — the reload failed — is removed here, so
	// no restart turns it into a restored ghost.
	if orphan != "" && registeredEntityID(ctx, cfg, orphan) != "" {
		removeOrphanedEntity(ctx, cfg, orphan)
	}
	res := done("delete helper").
		with("id", key).
		with("domain", domain).
		withIf(resp.Path != "", "file", resp.Path).
		withIf(len(resp.Lines) == 2, "lines", lineSpan(resp.Lines)).
		withIf(resp.Backup != "", "backup", resp.Backup).
		withIf(len(resp.Lines) == 2, "validated", resp.Validated).
		withIf(orphan != "", "entity_id", orphan).
		text("%s", helperDeletedText(key, resp))
	if !resp.Reloaded && resp.ReloadError != "" {
		res = res.warn("Home Assistant did not reload %s: %s", domain, resp.ReloadError)
	}
	return res.render(w)
}

// helperDeletedText says where the helper went from: `deleted helper "x"`,
// then the file, and for a cut under a key its lines and the backup.
func helperDeletedText(key string, resp *companion.HelperDeleteResponse) string {
	text := fmt.Sprintf("deleted helper %q", key)
	if resp.Path != "" {
		text += " from " + resp.Path
	}
	if len(resp.Lines) == 2 {
		text += fmt.Sprintf(" (lines %s)", lineSpan(resp.Lines))
	}
	if resp.Backup != "" {
		text += "\nbackup: " + blockRmBackupDir(resp.Path) + resp.Backup
	}
	return text
}

// previewHelperDeleteYAML is the delete's preview. A companion that previews
// (its GET answered a file, D-343) is asked to make every check the delete
// makes, so a delete it would refuse is refused here with the same message;
// an older companion ignores ?preview=true and would delete, so it is not
// asked, and the preview says it made no such check.
func previewHelperDeleteYAML(ctx context.Context, w io.Writer, cc *companion.Client, remote *companion.HelperResponse, note *planPolicyNote) error {
	p := dryRun("delete helper").
		with("id", remote.ID).
		with("domain", remote.Domain)
	if remote.Path == "" {
		return p.with("checked", "no: this companion predates the delete preview; update the add-on").
			withPolicy(note).
			render(w)
	}
	pv, err := cc.PreviewDeleteHelper(ctx, remote.ID, remote.Domain)
	if err != nil {
		return helperDeleteError(remote, err, false)
	}
	return p.with("file", remote.Path).
		withIf(len(pv.Lines) == 2, "lines", lineSpan(pv.Lines)).
		withIf(len(pv.Lines) == 2, "comments", pv.Comments).
		withPolicy(note).
		render(w)
}

// helperDeleteError passes the companion's refusal through as it gave it
// (D-266), under the command's action, and says where to look when a
// confirmed delete failed on a 5xx or in transit: the file may already be
// written.
func helperDeleteError(remote *companion.HelperResponse, err error, confirmed bool) error {
	var denied *enforce.DeniedError
	if errors.As(err, &denied) {
		return err
	}
	out := companionFailure("delete helper "+remote.Domain+"."+remote.ID, err)
	if status, ok := haapi.HTTPStatus(err); confirmed && remote.Path != "" && (!ok || status >= 500) {
		out.text += " — the delete may have happened: check " + remote.Path + " and its backups in " +
			blockRmBackupDir(remote.Path) + " before running it again"
	}
	return out
}
