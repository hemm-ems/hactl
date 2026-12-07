package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/degeneracy"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/spf13/cobra"
)

// ---------------------------------------------------------------------------
// ent delete — remove the registry entry of a restored ghost (#196).
//
// A ghost is an entity Home Assistant reports `unavailable` with
// `restored: true`: no platform provides it any more, and its registry entry is
// all that is left (D-245). `ent delete` removes that entry and nothing else.
// A live entity is refused, never forced: removing a live entry does not stick
// (HA registers it again on the next reload of its integration), and every
// owner has its own delete. A restored entity whose integration is only down
// is refused too (D-247). A reference to a ghost blocks its delete, and a
// search that could not read everything refuses the run (D-248). Bulk takes
// `--restored` plus a narrowing (D-249).
// ---------------------------------------------------------------------------

var (
	flagEntDeleteRestored     bool
	flagEntDeleteDomain       string
	flagEntDeletePattern      string
	flagEntDeleteMax          int
	flagEntDeleteForceRefs    bool
	flagEntDeleteAllowPartial bool
)

// entDeleteReadback bounds how long a confirmed run waits for the deleted
// entries to leave the registry and their states to go (as helper delete's
// helperStorageReadback does).
var entDeleteReadback = 10 * time.Second

// entDeleteGrepChunk is the most pattern text one companion search carries.
// The term travels in the query string and aiohttp refuses a request line over
// 8 KiB. The chunk's ids travel beside it as `ids` (D-347), so 2,000 pattern
// characters: for an entity_id of length L the pattern spends L+2 characters
// (`\.` and `|`), and the request line about 2L+9 once both are encoded —
// at most three times the pattern, 6,000, for the shortest valid id (D-248).
const entDeleteGrepChunk = 2000

// entDeleteUndo is what the preview and the result say about undoing.
const entDeleteUndo = "none through hactl. HA keeps a tombstone: if an integration provides the same " +
	"unique_id again, the entity comes back with its entity_id, area, labels and name (a tombstone " +
	"without a config entry is purged after 30 days); the recorder history stays"

var entDeleteCmd = &cobra.Command{
	Use:   "delete [entity_id...]",
	Short: "Remove the registry entry of a restored ghost entity (dry-run by default)",
	Long: "Remove the entity registry entry of a restored 'ghost' (state unavailable, restored: true — " +
		"no integration, automation, script, template or helper provides it any more). Live entities " +
		"are refused and the refusal names their owner's delete; a ghost whose config entry is not " +
		"loaded (setup_retry, setup_error, …) is refused because its integration is down, not gone. " +
		"Before it deletes, it searches the config files (companion) and every dashboard for the " +
		"entity_id: a reference blocks the delete unless --force-refs, and a search that could not " +
		"read everything refuses unless --allow-partial. Name the entities, or select ghosts in bulk " +
		"with --restored plus --domain, --pattern or --max. Dry-run by default.",
	Args: takesAtLeast(0),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runEntDelete(cmd.Context(), cmd.OutOrStdout(), args)
	},
}

func init() {
	f := entDeleteCmd.Flags()
	f.BoolVar(&flagEntConfirm, "confirm", false, "actually remove the registry entries (default is dry-run)")
	f.BoolVar(&flagEntDeleteRestored, "restored", false,
		"select every restored ghost that --domain, --pattern or --max narrows down (instead of naming entities)")
	f.StringVar(&flagEntDeleteDomain, "domain", "", "with --restored: only ghosts of this domain (e.g. automation)")
	f.StringVar(&flagEntDeletePattern, "pattern", "",
		"with --restored: only ghosts whose entity_id matches — for automations also config id or alias (substring or glob)")
	f.IntVar(&flagEntDeleteMax, "max", 0, "refuse a run that would delete more than this many entities (0: no bound)")
	f.BoolVar(&flagEntDeleteForceRefs, "force-refs", false,
		"delete a ghost even though config files or dashboards still reference it (the references then dangle)")
	f.BoolVar(&flagEntDeleteAllowPartial, "allow-partial", false,
		"delete even when the reference search could not read every config file and dashboard")
	entCmd.AddCommand(entDeleteCmd)
}

// entDeleteSession is the connections one run uses. The companion is optional:
// without it the config half of the reference search is unread, which the run
// treats as a partial search (D-248) rather than as a reason not to run at all.
type entDeleteSession struct {
	cfg   *config.Config
	ws    *haapi.WSClient
	rest  *haapi.Client
	cc    *companion.Client
	ccErr error
}

func openEntDelete(ctx context.Context) (*entDeleteSession, error) {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return nil, err
	}
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return nil, fmt.Errorf("connecting to HA: %w", connErr)
	}
	s := &entDeleteSession{cfg: cfg, ws: ws, rest: sessionOf(ctx).restFor(cfg)}
	s.cc, s.ccErr = discoverOptionalCompanion(ctx, cfg, ws)
	return s, nil
}

// discoverOptionalCompanion finds the companion for a command that can run
// without it: the error is returned for the caller to state (a reference
// search turns it into a partial search, D-248), never ended on.
func discoverOptionalCompanion(ctx context.Context, cfg *config.Config, ws *haapi.WSClient) (*companion.Client, error) {
	companionURL, err := companion.Discover(ctx, cfg, ws)
	if err != nil {
		return nil, fmt.Errorf("companion discovery: %w", err)
	}
	return companion.New(companionURL, cfg.CompanionToken).WithIngressAuth(ws), nil
}

// entityRefSources is what a reference search reads: the dashboards over HA's
// websocket, and the config files through the companion — nil when it could
// not be found, with the reason in ccErr.
type entityRefSources struct {
	ws    *haapi.WSClient
	cc    *companion.Client
	ccErr error
}

func (s *entDeleteSession) refSources() entityRefSources {
	return entityRefSources{ws: s.ws, cc: s.cc, ccErr: s.ccErr}
}

func (s *entDeleteSession) close() { _ = s.ws.Close() }

// entDeleteWorld is one reading of what the verdicts depend on: the states,
// the entity registry and the config entries. The confirmed run takes it twice
// — once to plan, once right before the removes (D-249).
type entDeleteWorld struct {
	states     map[string]entityState
	stateList  []entityState
	registry   map[string]haapi.EntityRegistryEntry
	entries    map[string]configEntry
	entriesErr error
}

func (s *entDeleteSession) read(ctx context.Context) (*entDeleteWorld, error) {
	data, err := s.rest.GetStates(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching states: %w", err)
	}
	var states []entityState
	if jsonErr := json.Unmarshal(data, &states); jsonErr != nil {
		return nil, fmt.Errorf("parsing states: %w", jsonErr)
	}
	if degErr := degeneracy.Check("/api/states", &states); degErr != nil {
		return nil, degErr
	}
	reg, err := s.ws.EntityRegistryList(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching entity registry: %w", err)
	}
	world := &entDeleteWorld{
		states:    make(map[string]entityState, len(states)),
		stateList: states,
		registry:  make(map[string]haapi.EntityRegistryEntry, len(reg)),
	}
	for _, st := range states {
		world.states[st.EntityID] = st
	}
	for _, e := range reg {
		world.registry[e.EntityID] = e
	}
	world.entries, world.entriesErr = readConfigEntries(ctx, s.rest)
	return world, nil
}

// readConfigEntries reads the config entries by id. A failure is returned, not
// ended on: only a ghost that names an entry needs them, and that ghost is then
// refused (H-7 — no answer is not "no such entry").
func readConfigEntries(ctx context.Context, client *haapi.Client) (map[string]configEntry, error) {
	data, err := client.GetConfigEntries(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching config entries: %w", err)
	}
	var list []configEntry
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("parsing config entries: %w", err)
	}
	if err := degeneracy.Check("/api/config/config_entries/entry", &list); err != nil {
		return nil, err
	}
	out := make(map[string]configEntry, len(list))
	for _, e := range list {
		out[e.EntryID] = e
	}
	return out, nil
}

// entDeleteRow is one selected entity and what the run does with it.
type entDeleteRow struct {
	EntityID string
	Reason   string // why it is kept; "" when it is deleted
}

func (r entDeleteRow) deletes() bool { return r.Reason == "" }

// entDeleteVerdict decides one entity (D-247): "" when it is a ghost the run
// may delete, otherwise why it is kept. It reads only the world it is given,
// so the preview, the confirmed run and its second reading answer alike.
func entDeleteVerdict(entityID string, world *entDeleteWorld) string {
	reg, registered := world.registry[entityID]
	st, hasState := world.states[entityID]
	switch {
	case !registered && !hasState:
		return "no such entity: it has no state and no registry entry (use 'hactl ent ls' to see entities)"
	case !registered:
		return "not in the entity registry: a state-only entity has no registry entry to delete — " +
			"whatever sets its state owns it"
	case reg.DisabledBy != "":
		return fmt.Sprintf("disabled (by %s): HA writes no state for a disabled entity, so nothing shows "+
			"whether it is a ghost — enable it first to see", reg.DisabledBy)
	case !hasState:
		return "registered, but HA has no state for it, so nothing shows whether it is a ghost " +
			"(its integration may still be starting)"
	case !isRestoredAttr(st.Attributes):
		return fmt.Sprintf("live (state %q): it has an owner, and HA would register it again on the next "+
			"reload — %s", st.State, entDeleteOwnerHint(reg))
	}
	if reg.ConfigEntryID == "" {
		return ""
	}
	if world.entriesErr != nil {
		return fmt.Sprintf("its config entry %s could not be read, so whether its integration is only down "+
			"is unknown: %v", reg.ConfigEntryID, world.entriesErr)
	}
	entry, exists := world.entries[reg.ConfigEntryID]
	if !exists || entry.State == "loaded" {
		return ""
	}
	return fmt.Sprintf("its integration is down, not gone: config entry %s (%s %q) is %s, and the entity comes "+
		"back when the integration does — fix the integration, or remove it with 'hactl config delete %s'",
		entry.EntryID, entry.Domain, entry.Title, entry.State, entry.EntryID)
}

// entDeleteOwnerHint names the delete that owns a live entity.
func entDeleteOwnerHint(reg haapi.EntityRegistryEntry) string {
	domain := haapi.EntityIDDomain(reg.EntityID)
	switch {
	case domain == "automation" && reg.ConfigEntryID == "":
		return "delete the automation with 'hactl auto delete " + reg.EntityID + "'"
	case domain == "script" && reg.ConfigEntryID == "":
		// The entity_id, which `script delete` resolves to the config key
		// also after a rename in the UI (D-295); the object id was the key
		// only until then.
		return "delete the script with 'hactl script delete " + reg.EntityID + "'"
	case reg.Platform == "template" && reg.ConfigEntryID == "":
		// The entity_id, which `tpl delete` resolves (D-296); the registry
		// unique_id is not the file's for an entity of a block with one.
		return "delete the template entity with 'hactl tpl delete " + reg.EntityID + "'"
	case reg.Platform == domain && slices.Contains(helperDomains, domain):
		return "delete the helper with 'hactl helper delete " + reg.EntityID + "'"
	case reg.ConfigEntryID != "":
		return "it belongs to config entry " + reg.ConfigEntryID + " ('hactl config show " + reg.ConfigEntryID +
			"'; 'hactl config delete " + reg.ConfigEntryID + "' removes the integration)"
	default:
		return "it belongs to the " + reg.Platform + " integration; remove it there"
	}
}

// entDeleteSelect turns the arguments into the entities a run decides about
// (D-249): the named ones, or every restored ghost a narrowing selects.
func entDeleteSelect(args []string, world *entDeleteWorld) ([]string, error) {
	bulk := flagEntDeleteRestored
	narrowed := flagEntDeleteDomain != "" || flagEntDeletePattern != ""
	if flagEntDeleteMax < 0 {
		return nil, fmt.Errorf("--max %d: the bound is a count of entities, 0 or more", flagEntDeleteMax)
	}
	switch {
	case len(args) > 0 && (bulk || narrowed):
		return nil, errors.New("name the entities to delete, or select ghosts with --restored and " +
			"--domain/--pattern — not both")
	case narrowed && !bulk:
		return nil, errors.New("--domain and --pattern select restored ghosts only: add --restored " +
			"(ent delete never selects live entities)")
	case bulk && !narrowed && flagEntDeleteMax == 0:
		return nil, errors.New("--restored alone would select every ghost of the instance: narrow it with " +
			"--domain or --pattern, or bound it with --max (preview it first: hactl ent ls --restored)")
	case len(args) == 0 && !bulk:
		return nil, errors.New("name the entities to delete (hactl ent delete <entity_id>…), or select " +
			"ghosts with --restored and --domain, --pattern or --max")
	}

	if !bulk {
		var out []string
		for _, a := range args {
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
		return out, nil
	}

	states := filterEntitiesByRestored(world.stateList)
	if flagEntDeleteDomain != "" {
		states = filterEntitiesByDomain(states, flagEntDeleteDomain)
	}
	if flagEntDeletePattern != "" {
		states = filterEntitiesByPattern(states, flagEntDeletePattern)
	}
	if len(states) == 0 {
		return nil, fmt.Errorf("no restored ghost matches %s — nothing to delete (use 'hactl ent ls --restored' "+
			"to see the ghosts)", entDeleteSelectionName())
	}
	out := make([]string, 0, len(states))
	for _, st := range states {
		out = append(out, st.EntityID)
	}
	sort.Strings(out)
	return out, nil
}

func entDeleteSelectionName() string {
	parts := []string{"--restored"}
	if flagEntDeleteDomain != "" {
		parts = append(parts, "--domain "+flagEntDeleteDomain)
	}
	if flagEntDeletePattern != "" {
		parts = append(parts, "--pattern "+flagEntDeletePattern)
	}
	return strings.Join(parts, " ")
}

// entDeleteDecide applies the verdict to every selected entity, and in a run
// of named entities turns any refusal into the refusal of the run: the caller
// asked for each by name (D-249).
func entDeleteDecide(selected []string, world *entDeleteWorld, bulk bool) ([]entDeleteRow, error) {
	rows := make([]entDeleteRow, 0, len(selected))
	for _, id := range selected {
		rows = append(rows, entDeleteRow{EntityID: id, Reason: entDeleteVerdict(id, world)})
	}
	if !bulk {
		if err := entDeleteRefuseNamed(rows, ""); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// entDeleteRefuseNamed is the all-or-nothing rule for named entities.
func entDeleteRefuseNamed(rows []entDeleteRow, hint string) error {
	var refused []string
	for _, r := range rows {
		if !r.deletes() {
			refused = append(refused, r.EntityID+": "+r.Reason)
		}
	}
	if len(refused) == 0 {
		return nil
	}
	msg := "nothing was deleted — " + strings.Join(refused, "; ")
	if hint != "" {
		msg += " (" + hint + ")"
	}
	return errors.New(msg)
}

// entityRefs is what the reference search found per entity, and what it
// could not read.
type entityRefs struct {
	hits  map[string][]string // entity_id → "<location>: <path>"
	scope sweepScope
	// coverage is what the companion said it searched, merged over every
	// chunk; nil searched when it said nothing (an older companion, D-284).
	coverage searchCoverage
	// asked is whether the companion answered at all.
	asked bool
	// energyOff: the instance has no energy configuration (D-285) — nothing
	// there to search, which is not an unread source.
	energyOff bool
}

// refSearchKinds is every kind of place the reference search reads (D-284,
// D-285, D-288). TestEveryReferenceReaderCoversEverySource holds every command
// that searches for references to this list, with a fixture per kind: a kind
// added here and not to one reader fails that test, not a user's delete.
var refSearchKinds = []string{
	companion.RefSourceConfig, companion.RefSourceESPHome, companion.RefSourceEntries, "energy", "dashboard",
}

// notSearched names what the search cannot see, from what it searched: the
// companion's own blind spots and, against an older companion, the sources it
// does not read at all (D-284).
func (r entityRefs) notSearched() string {
	c := r.coverage
	if !r.asked {
		// The config half went unread; `references` says so. What a full
		// search would not see either is still worth naming.
		c = searchCoverage{searched: []companion.SearchedSource{
			{Source: companion.RefSourceConfig, Present: true},
			{Source: companion.RefSourceESPHome, Present: true},
			{Source: companion.RefSourceEntries, Present: true, Scope: companion.SearchedScopeHelpers},
		}}
	}
	return strings.TrimPrefix(c.notSearchedWords(), "not searched: ")
}

// searchEntityReferences is the reference search (D-248, D-284, D-285): one
// search for every command that must know whether anything still names the
// entities it removes — `ent delete`, `device delete` (D-255), `config delete`
// (D-286), `stats clear` (D-258). It searches, for all the ids at once:
//
//   - through the companion, one word-bounded alternation per chunk of ids
//     over the config files, the ESPHome node files and the helpers' options
//     (refSearchSources, D-284);
//   - the energy configuration, every string under any key that IS an id
//     (D-285);
//   - every dashboard, in one walk.
//
// It returns the scope to its caller, which refuses on it.
func searchEntityReferences(ctx context.Context, s entityRefSources, ids []string) entityRefs {
	out := entityRefs{hits: map[string][]string{}}
	if len(ids) == 0 {
		return out
	}
	matchers := make(map[string]*regexp.Regexp, len(ids))
	for _, id := range ids {
		matchers[id] = regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(id) + `\b`)
	}
	attribute := func(where string, texts ...string) {
		for _, id := range ids {
			if slices.ContainsFunc(texts, matchers[id].MatchString) {
				out.hits[id] = append(out.hits[id], where)
			}
		}
	}

	searchConfigReferences(ctx, s, ids, &out, attribute)
	searchEnergyReferences(ctx, s, ids, &out)

	// Dashboard half.
	dashboards, err := s.ws.DashboardList(ctx)
	if err != nil {
		out.scope.dash.unscanned = append(out.scope.dash.unscanned, "listing dashboards: "+err.Error())
		return out
	}
	anyID := regexp.MustCompile(`(?i)\b(?:` + entDeleteAlternation(ids) + `)\b`)
	matches, dashScope := matchDashboards(ctx, s.ws, dashboardScanTargets(dashboards), anyID.MatchString)
	out.scope.dash = dashScope
	out.coverage.dashboards = dashScope.scanned
	for _, m := range matches {
		attribute("dashboard "+m.dashboard+": "+m.path, m.value)
	}
	return out
}

// searchConfigReferences is the companion half: every source it has (D-284,
// amending D-263 (g)). A chunk answered without `searched` comes from a
// companion older than the parameter, which read the config files alone; the
// whole search then reports that reach (coverage nil), not a partial one.
func searchConfigReferences(ctx context.Context, s entityRefSources, ids []string, out *entityRefs,
	attribute func(where string, texts ...string)) {
	if s.cc == nil {
		out.scope.configErr = s.ccErr
		return
	}
	var truncated []string
	var searched []companion.SearchedSource
	older := false
	out.scope.askedIDs = ids
	for _, chunk := range entDeleteGrepChunks(ids) {
		r, err := s.cc.RefGrep(ctx, entDeleteGrepTerm(chunk), true, false, refSearchSources, chunk)
		if err != nil {
			out.scope.configErr = fmt.Errorf("companion ref grep: %w", err)
			return
		}
		if r.Searched == nil {
			older = true
		} else if searched == nil {
			searched = r.Searched
		}
		recordSkipped(&out.scope, r.Skipped)
		if r.Truncated {
			truncated = append(truncated, fmt.Sprintf("%d of %d hits", len(r.Hits), r.Total))
		}
		for _, h := range r.Hits {
			ref := companion.EntryRef{Source: h.Source, EntryID: h.EntryID, Domain: h.Domain, Title: h.Title}
			attribute(hitLocationText(h.Location, ref)+": "+h.Path, h.MatchedValue, h.Key, h.Path)
		}
	}
	if len(truncated) > 0 {
		out.scope.configErr = fmt.Errorf("the companion returned only %s", strings.Join(truncated, ", "))
		return
	}
	out.asked = true
	if !older {
		out.coverage.searched = searched
	}
}

// searchEnergyReferences is the energy half (D-285, moved here from `stats
// clear`, D-258): every string of the energy configuration that IS one of the
// ids — under any key, so `stat_rate`, `stat_soc`, `included_in_stat` and keys
// a later HA adds are covered alike. No configuration, or no energy
// integration at all, is nothing to search; any other failure is an unread
// source.
func searchEnergyReferences(ctx context.Context, s entityRefSources, ids []string, out *entityRefs) {
	doc, err := s.ws.EnergyPrefsDocument(ctx)
	switch {
	case isEnergyAbsent(err):
		out.energyOff = true
		return
	case err != nil:
		out.scope.energyErr = err
		return
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	walkEnergyStrings(doc, "", func(path, value string) {
		if want[value] {
			out.hits[value] = append(out.hits[value], "energy: "+path)
		}
	})
}

func entDeleteAlternation(ids []string) string {
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = regexp.QuoteMeta(id)
	}
	return strings.Join(quoted, "|")
}

// entDeleteGrepTerm is one chunk's word-bounded alternation.
func entDeleteGrepTerm(chunk []string) string {
	return `\b(?:` + entDeleteAlternation(chunk) + `)\b`
}

// entDeleteGrepChunks cuts the ids into the chunks one companion search each
// carries: as a word-bounded alternation of at most entDeleteGrepChunk
// characters, and as `ids` beside it (D-347).
func entDeleteGrepChunks(ids []string) [][]string {
	var chunks [][]string
	chunk := make([]string, 0, len(ids))
	size := 0
	flush := func() {
		if len(chunk) > 0 {
			chunks = append(chunks, chunk)
			chunk, size = make([]string, 0, len(ids)), 0
		}
	}
	for _, id := range ids {
		n := len(regexp.QuoteMeta(id)) + 1
		if size > 0 && size+n > entDeleteGrepChunk {
			flush()
		}
		chunk = append(chunk, id)
		size += n
	}
	flush()
	return chunks
}

func runEntDelete(ctx context.Context, w io.Writer, args []string) error {
	s, err := openEntDelete(ctx)
	if err != nil {
		return err
	}
	defer s.close()

	world, err := s.read(ctx)
	if err != nil {
		return err
	}
	bulk := flagEntDeleteRestored
	selected, err := entDeleteSelect(args, world)
	if err != nil {
		return err
	}
	// Named entities are all-or-nothing, so the run deletes exactly what was
	// named or nothing: the policy is asked about the names first, and a
	// profile that refuses a delete refuses it whatever the entity turns out
	// to be (as `device delete` does). A bulk run knows its set only after the
	// verdicts, and asks then.
	var note *planPolicyNote
	if !bulk {
		if note, err = checkWritePlan(ctx, w, !flagEntConfirm, entDeletePlan(selected)); err != nil {
			return err
		}
	}
	rows, err := entDeleteDecide(selected, world, bulk)
	if err != nil {
		return err
	}
	refs, err := entDeleteApplyReferences(ctx, s.refSources(), rows, bulk)
	if err != nil {
		return err
	}
	deleting := entDeleteDeleting(rows)
	if flagEntDeleteMax > 0 && len(deleting) > flagEntDeleteMax {
		return fmt.Errorf("this run would delete %d entities, more than --max %d; nothing was deleted — narrow "+
			"the selection with --domain/--pattern, or raise --max", len(deleting), flagEntDeleteMax)
	}

	if bulk {
		if note, err = checkWritePlan(ctx, w, !flagEntConfirm, entDeletePlan(deleting)); err != nil {
			return err
		}
	}
	if !flagEntConfirm {
		return entDeletePreview(w, rows, refs, note)
	}
	return entDeleteConfirm(ctx, w, s, rows, bulk)
}

// entDeletePlan is `delete entity:<id>` for each id (D-245).
func entDeletePlan(ids []string) *writePlan {
	plan := newWritePlan("delete entity")
	for _, id := range ids {
		plan.add(policy.Delete, policy.KindEntity, id, "")
	}
	return plan
}

// entDeleteDeleting is the ids of the rows the run deletes.
func entDeleteDeleting(rows []entDeleteRow) []string {
	var out []string
	for _, r := range rows {
		if r.deletes() {
			out = append(out, r.EntityID)
		}
	}
	return out
}

// entDeleteApplyReferences searches for the ghosts that would go (D-248),
// refuses a partial search unless --allow-partial, and keeps every referenced
// ghost unless --force-refs — which, for named entities, refuses the run.
func entDeleteApplyReferences(ctx context.Context, s entityRefSources, rows []entDeleteRow, bulk bool) (entityRefs, error) {
	refs := searchEntityReferences(ctx, s, entDeleteDeleting(rows))
	if refs.scope.partial() && !flagEntDeleteAllowPartial {
		return refs, fmt.Errorf("%s could not be read, so this run cannot say that nothing references what it "+
			"deletes; nothing was deleted. Re-run with --allow-partial to delete over what could be read: %s",
			strings.Join(refs.scope.unreadSources(), " and "), renameScopeDetail(refs.scope))
	}
	if flagEntDeleteForceRefs {
		return refs, nil
	}
	for i := range rows {
		if where := refs.hits[rows[i].EntityID]; rows[i].deletes() && len(where) > 0 {
			rows[i].Reason = fmt.Sprintf("still referenced in %d place(s) (%s) — deleting it leaves them "+
				"dangling; see 'hactl ref scan %s', or pass --force-refs", len(where),
				entDeleteFirst(where, 3), rows[i].EntityID)
		}
	}
	if !bulk {
		return refs, entDeleteRefuseNamed(rows, "")
	}
	return refs, nil
}

func entDeletePreview(w io.Writer, rows []entDeleteRow, refs entityRefs, note *planPolicyNote) error {
	p := dryRun("delete entity")
	deleting := 0
	for _, r := range rows {
		if r.deletes() {
			deleting++
			p.with(r.EntityID, "delete")
		} else {
			p.with(r.EntityID, "keep: "+r.Reason)
		}
	}
	return p.with("deleting", deleting).
		with("keeping", len(rows)-deleting).
		with("references", entityRefSummary(refs, deleting, "nothing would be deleted",
			"the entities listed as delete leave them dangling")).
		with("not_searched", refs.notSearched()).
		with("undo", entDeleteUndo).
		withPolicy(note).
		withHint("use --confirm to remove the registry entries listed as delete").
		render(w)
}

// entDeleteConfirm reads the instance a second time, right before the removes
// (D-249): a ghost that came back to life, or whose integration went down,
// since the plan was made is not deleted on the strength of the first reading.
func entDeleteConfirm(ctx context.Context, w io.Writer, s *entDeleteSession, rows []entDeleteRow, bulk bool) error {
	again, err := s.read(ctx)
	if err != nil {
		return fmt.Errorf("reading the instance again before the delete (nothing was deleted): %w", err)
	}
	for i := range rows {
		if !rows[i].deletes() {
			continue
		}
		if reason := entDeleteVerdict(rows[i].EntityID, again); reason != "" {
			rows[i].Reason = "changed since the check: " + reason
		}
	}
	if !bulk {
		if refuseErr := entDeleteRefuseNamed(rows, "read again right before the delete"); refuseErr != nil {
			return refuseErr
		}
	}

	var deleted, failures []string
	kept := map[string]string{}
	for _, r := range rows {
		if !r.deletes() {
			kept[r.EntityID] = r.Reason
			continue
		}
		if removeErr := s.ws.EntityRegistryRemove(ctx, r.EntityID); removeErr != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", r.EntityID, removeErr))
			continue
		}
		deleted = append(deleted, r.EntityID)
	}
	res := done("delete entity")
	for _, id := range deleted {
		res.text("deleted registry entry %s", id)
	}
	for _, r := range rows {
		if !r.deletes() {
			res.text("kept %s: %s", r.EntityID, r.Reason)
		}
	}
	res.with("deleted", nonNil(deleted)).with("kept", kept).with("undo", entDeleteUndo)
	if left := entDeleteLeftBehind(ctx, s, deleted); left != "" {
		res.warn("%s", left)
	}
	if err := res.render(w); err != nil {
		return err
	}
	if len(failures) > 0 {
		return fmt.Errorf("%d of %d removes failed in Home Assistant: %s", len(failures), len(failures)+len(deleted),
			strings.Join(failures, "; "))
	}
	return nil
}

func entDeleteFirst(where []string, n int) string {
	if len(where) <= n {
		return strings.Join(where, "; ")
	}
	return strings.Join(where[:n], "; ") + fmt.Sprintf("; and %d more", len(where)-n)
}

// entityRefSummary states what the search found and over what, in one line.
// searched is how many entities were searched; idle says why there were none,
// and forced what --force-refs leaves behind.
func entityRefSummary(refs entityRefs, searched int, idle, forced string) string {
	found := 0
	for _, w := range refs.hits {
		found += len(w)
	}
	if searched == 0 {
		return "none searched — " + idle
	}
	scope := entityRefScope(refs)
	if found == 0 {
		return "none found in " + scope
	}
	return fmt.Sprintf("%d found in %s (--force-refs: %s)", found, scope, forced)
}

// entityRefScope is what the search read, in words: "the config files,
// esphome/, the helpers' options, the energy configuration and 3 of 3
// dashboard(s)" — or "only …" with what went unread, or the older companion's
// reach (D-284).
//
// A file the companion skipped is an exception to the config files, not the
// config files unread (D-342): "the config files except esphome/bad.yaml
// (unparseable), esphome/, …" — every other file was searched and its hits
// count. "config files unread" is for a companion that could not be asked, or
// whose answer was capped (configErr): then nothing of that half is known.
func entityRefScope(refs entityRefs) string {
	var parts, unread, notes []string
	except := refs.scope.configExceptWords()
	switch {
	case refs.scope.configErr != nil:
		unread = append(unread, "config files unread: "+refs.scope.configErr.Error())
	case !refs.coverage.reported():
		parts = append(parts, "the config files"+except)
		notes = append(notes, "esphome/ and config-entry options not searched: "+olderCompanionNote)
	default:
		parts = append(parts, "the config files"+except)
		if _, ok := refs.coverage.has(companion.RefSourceESPHome); ok {
			parts = append(parts, "esphome/")
		}
		if e, ok := refs.coverage.has(companion.RefSourceEntries); ok {
			if e.Scope == companion.SearchedScopeHelpers {
				parts = append(parts, "the helpers' options")
			} else {
				parts = append(parts, "the config entries' options")
			}
		}
	}
	switch {
	case refs.scope.energyErr != nil:
		unread = append(unread, "energy configuration unread: "+refs.scope.energyErr.Error())
	case refs.energyOff:
		parts = append(parts, "the energy configuration (none set up)")
	default:
		parts = append(parts, "the energy configuration")
	}
	words := fmt.Sprintf("%d of %d dashboard(s)", refs.scope.dash.scanned, refs.scope.dash.total())
	if len(parts) > 0 {
		words = strings.Join(parts, ", ") + " and " + words
	}
	if len(unread) > 0 {
		words = "only " + words
		notes = append(unread, notes...)
	}
	// A file the companion could not read but whose text holds none of the ids
	// is no gap and no exception (D-347), and still went unread: it is named
	// last, in the closing parentheses.
	notes = append(notes, refs.scope.ruledOutClauses()...)
	if len(notes) > 0 {
		words += " (" + strings.Join(notes, "; ") + ")"
	}
	return words
}

// entDeleteLeftBehind reads the registry and the states back until every
// deleted entry and its restored state are gone, and names what is still there
// after entDeleteReadback.
func entDeleteLeftBehind(ctx context.Context, s *entDeleteSession, deleted []string) string {
	if len(deleted) == 0 {
		return ""
	}
	deadline := time.Now().Add(entDeleteReadback)
	for {
		var left []string
		if entries, err := s.ws.EntityRegistryList(ctx); err != nil {
			left = append(left, "the entity registry could not be read back: "+err.Error())
		} else {
			for _, id := range deleted {
				if _, ok := findEntityRegistryEntry(entries, id); ok {
					left = append(left, id+" is still in the registry")
				}
			}
		}
		if data, err := s.rest.GetStates(ctx); err != nil {
			left = append(left, "the states could not be read back: "+err.Error())
		} else {
			var states []statesEnvelope
			if jsonErr := json.Unmarshal(data, &states); jsonErr != nil {
				left = append(left, "the states could not be read back: "+jsonErr.Error())
			} else if degErr := degeneracy.Check("/api/states", &states); degErr != nil {
				left = append(left, "the states could not be read back: "+degErr.Error())
			} else {
				for _, st := range states {
					if slices.Contains(deleted, st.EntityID) {
						left = append(left, st.EntityID+" still has a state")
					}
				}
			}
		}
		if len(left) == 0 {
			return ""
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Sprintf("Home Assistant accepted the removes, but after %s: %s",
				entDeleteReadback, strings.Join(left, "; "))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// ghostRefusal is what `auto delete` and `script delete` answer for a restored
// ghost whose config is gone (D-246): there is nothing for them to delete, and
// `ent delete` removes what is left. It is returned in the preview and in the
// confirmed run alike, before any write.
func ghostRefusal(kind, entityID string) error {
	return fmt.Errorf("%s is a restored ghost: Home Assistant still has its registry entry, but there is no %s "+
		"config left to delete (nothing was deleted). Remove the registry entry with 'hactl ent delete %s'",
		entityID, kind, entityID)
}

// isNotFound reports whether err is an HTTP 404 from Home Assistant or the
// companion.
func isNotFound(err error) bool {
	status, ok := haapi.HTTPStatus(err)
	return ok && status == http.StatusNotFound
}
