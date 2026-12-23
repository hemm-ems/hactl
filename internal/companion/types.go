package companion

// HealthResponse is the response from GET /v1/health.
type HealthResponse struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

// StatusResponse is the response from GET /v1/status.
type StatusResponse struct {
	Version             string `json:"version"`
	SupervisorReachable bool   `json:"supervisor_reachable"`
	HasHACLI            bool   `json:"has_ha_cli"`
	ConfigWritable      bool   `json:"config_writable"`
	IngressActive       bool   `json:"ingress_active"`
	AuthMode            string `json:"auth_mode"`
}

// ConfigFilesResponse is the response from GET /v1/config/files.
type ConfigFilesResponse struct {
	Files []string `json:"files"`
}

// ConfigFileResponse is the response from GET /v1/config/file.
type ConfigFileResponse struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// ConfigTreeResponse is the response from GET /v1/config/tree.
type ConfigTreeResponse struct {
	Path      string   `json:"path"`
	Kind      string   `json:"kind"`
	Files     int      `json:"files"`
	Bytes     int64    `json:"bytes"`
	Paths     []string `json:"paths"`
	Truncated bool     `json:"truncated"`
	OverCap   bool     `json:"over_cap"`
}

// ConfigRmResponse is the response from DELETE /v1/config/file, the dry run
// (Status "dry_run") and the move (Status "moved") alike. Validated, TrashID
// and Trash are set on the move only.
type ConfigRmResponse struct {
	Status    string   `json:"status"`
	Path      string   `json:"path"`
	Kind      string   `json:"kind"`
	Files     int      `json:"files"`
	Bytes     int64    `json:"bytes"`
	Moved     []string `json:"moved"`
	Loaded    bool     `json:"loaded"`
	Validated bool     `json:"validated"`
	TrashID   string   `json:"trash_id"`
	Trash     string   `json:"trash"`
	// Summary is what the path holds one level down (companion D-15); nil
	// from a companion older than that field.
	Summary *ConfigRmSummary `json:"summary"`
}

// ConfigRmSummary is DELETE /v1/config/file's `summary`: the path's own
// entries, then one row per first-level subdirectory, sorted by name.
type ConfigRmSummary struct {
	TopLevel ConfigRmSummaryRow   `json:"top_level"`
	Subdirs  []ConfigRmSummaryRow `json:"subdirs"`
}

// ConfigRmSummaryRow is one summary row. Newest is the newest mtime of an
// entry it counts, ISO 8601 in UTC; nil for a row that counts nothing.
type ConfigRmSummaryRow struct {
	Path   string  `json:"path"`
	Files  int     `json:"files"`
	Bytes  int64   `json:"bytes"`
	Newest *string `json:"newest"`
}

// ConfigTrashResponse is the response from GET /v1/config/trash: every batch
// config rm left in the trash and no restore has closed, newest first.
type ConfigTrashResponse struct {
	Batches []TrashBatch `json:"batches"`
}

// TrashBatch is one batch in the trash. A batch whose manifest cannot be read
// carries only TrashID, Trash and Problem; the pointer fields stay nil then,
// so a field the companion did not send is never rendered as a zero.
type TrashBatch struct {
	TrashID   string  `json:"trash_id"`
	Trash     string  `json:"trash"`
	MovedAt   *string `json:"moved_at,omitempty"`
	Path      *string `json:"path,omitempty"`
	Kind      *string `json:"kind,omitempty"`
	Files     *int    `json:"files,omitempty"`
	Bytes     *int64  `json:"bytes,omitempty"`
	Loaded    *bool   `json:"loaded,omitempty"`
	Validated *bool   `json:"validated,omitempty"`
	Occupied  *bool   `json:"occupied,omitempty"`
	Problem   *string `json:"problem,omitempty"`
}

// TrashRestoreResponse is the response from POST /v1/config/trash/restore,
// the dry run (Status "dry_run") and the restore (Status "restored") alike.
// Validated is set on the restore only.
type TrashRestoreResponse struct {
	Status    string   `json:"status"`
	TrashID   string   `json:"trash_id"`
	Trash     string   `json:"trash"`
	Path      string   `json:"path"`
	Kind      string   `json:"kind"`
	Files     int      `json:"files"`
	Bytes     int64    `json:"bytes"`
	Restored  []string `json:"restored"`
	Recreated []string `json:"recreated"`
	Loaded    bool     `json:"loaded"`
	Validated bool     `json:"validated"`
}

// ConfigBlockRmResponse is the response from DELETE /v1/config/block, the
// dry run (Status "dry_run") and the removal (Status "removed") alike
// (companion D-11). Validated and Backup are set on the removal only; Domain
// is nil for a file Home Assistant does not load.
type ConfigBlockRmResponse struct {
	Status      string   `json:"status"`
	Path        string   `json:"path"`
	Key         string   `json:"key"`
	Domain      *string  `json:"domain"`
	Loaded      bool     `json:"loaded"`
	Removed     string   `json:"removed"`
	Lines       []int    `json:"lines"`
	Comments    int      `json:"comments"`
	Orphaned    []string `json:"orphaned"`
	TakesEffect string   `json:"takes_effect"`
	Validated   bool     `json:"validated"`
	Backup      string   `json:"backup"`
}

// NoConfigFile is the base_sha256 of a file that must not exist.
const NoConfigFile = "none"

// ConfigSplitListing is the response from GET /v1/config/split: the file's
// top-level blocks in file order, and the keys it holds more than once.
type ConfigSplitListing struct {
	Path       string             `json:"path"`
	Lines      int                `json:"lines"`
	Blocks     []ConfigSplitBlock `json:"blocks"`
	Duplicates []string           `json:"duplicates"`
}

// ConfigSplitBlock is one top-level block. Target is nil for one that cannot
// be split, and Reason then says why; a Reason beside a Target is advice.
type ConfigSplitBlock struct {
	Key         string  `json:"key"`
	Line        int     `json:"line"`
	Lines       int     `json:"lines"`
	Target      *string `json:"target"`
	Recommended bool    `json:"recommended"`
	Reason      *string `json:"reason"`
}

// ConfigSplitResponse is the response from POST /v1/config/split, the dry run
// (Status "dry_run") and the split (Status "split") alike. Moved is the new
// file's whole text. Validated and Backup are set on the split only.
type ConfigSplitResponse struct {
	Status      string `json:"status"`
	Path        string `json:"path"`
	Key         string `json:"key"`
	Target      string `json:"target"`
	Include     string `json:"include"`
	Lines       []int  `json:"lines"`
	Moved       string `json:"moved"`
	LinesBefore int    `json:"lines_before"`
	LinesAfter  int    `json:"lines_after"`
	Loaded      bool   `json:"loaded"`
	BaseSHA256  string `json:"base_sha256"`
	Validated   bool   `json:"validated"`
	Backup      string `json:"backup"`
}

// ConfigWriteResponse is the response from PUT /v1/config/file. The dry run
// (Status "dry_run") carries Diff and BaseSHA256; a companion that sends no
// BaseSHA256 cannot tell a changed file. The write (Status "applied") carries
// Validated, and Backup unless the file is new.
type ConfigWriteResponse struct {
	Status     string `json:"status"`
	Diff       string `json:"diff"`
	BaseSHA256 string `json:"base_sha256"`
	Validated  bool   `json:"validated"`
	Backup     string `json:"backup"`
}

// ConfigBackupsResponse is the response from GET /v1/config/backups.
type ConfigBackupsResponse struct {
	Path    string         `json:"path"`
	Backups []ConfigBackup `json:"backups"`
}

// ConfigBackup is one backup of a config file; the newest comes first.
type ConfigBackup struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

// ConfigRestoreResponse is the response from POST /v1/config/backups/restore.
// Backup is the one restored; Replaced is the backup made of the file as it
// was before, nil when there was none.
type ConfigRestoreResponse struct {
	Status     string  `json:"status"`
	Path       string  `json:"path"`
	Backup     string  `json:"backup"`
	Diff       string  `json:"diff"`
	BaseSHA256 string  `json:"base_sha256"`
	Replaced   *string `json:"replaced"`
	Validated  bool    `json:"validated"`
}

// TrashEmptyResponse is the response from POST /v1/config/trash/empty, the
// dry run (Status "dry_run") and the deletion (Status "emptied") alike
// (companion D-12): every batch and record at least OlderThanSeconds old,
// oldest first, and what stays.
type TrashEmptyResponse struct {
	Status           string             `json:"status"`
	OlderThanSeconds int64              `json:"older_than_seconds"`
	Batches          []TrashEmptyBatch  `json:"batches"`
	Records          []TrashEmptyRecord `json:"records"`
	Kept             int                `json:"kept"`
	Files            int                `json:"files"`
	Bytes            int64              `json:"bytes"`
}

// TrashEmptyBatch is one batch an empty deletes. Path and MovedAt are absent
// on a damaged batch, which carries Problem instead.
type TrashEmptyBatch struct {
	TrashID    string  `json:"trash_id"`
	Trash      string  `json:"trash"`
	Path       *string `json:"path,omitempty"`
	MovedAt    *string `json:"moved_at,omitempty"`
	AgeSeconds int64   `json:"age_seconds"`
	Files      int     `json:"files"`
	Bytes      int64   `json:"bytes"`
	Problem    *string `json:"problem,omitempty"`
}

// TrashEmptyRecord is one `<trash_id>.restored.json` record an empty deletes.
type TrashEmptyRecord struct {
	TrashID    string `json:"trash_id"`
	Record     string `json:"record"`
	AgeSeconds int64  `json:"age_seconds"`
	Bytes      int64  `json:"bytes"`
}

// ConfigBlockResponse is the response from GET /v1/config/block.
type ConfigBlockResponse struct {
	Path    string `json:"path"`
	ID      string `json:"id"`
	Content string `json:"content"`
}

// RelatedEntityResponse is the response from GET /v1/related/entity.
// Stale and StaleRefs are populated only when the request passes stale=true and
// the entity is absent from the on-disk registry snapshot.
type RelatedEntityResponse struct {
	EntityID  string               `json:"entity_id"`
	Stale     bool                 `json:"stale"`
	Related   []RelatedEntityEntry `json:"related"`
	StaleRefs []StaleRef           `json:"stale_refs"`
}

// StaleRef is one config location where a stale entity_id is still referenced.
type StaleRef struct {
	Location     string `json:"location"`      // config-relative file, e.g. "automations.yaml"
	Path         string `json:"path"`          // path within that file, e.g. "[3].trigger[0].entity_id"
	MatchedValue string `json:"matched_value"` // the literal entity_id found
}

// RelatedEntityEntry is one related entity edge returned by the companion graph.
type RelatedEntityEntry struct {
	EntityID     string `json:"entity_id"`
	Relationship string `json:"relationship"`
	Detail       string `json:"detail"`
}

// RefScanResponse is the response from GET /v1/ref/scan.
type RefScanResponse struct {
	Target  string        `json:"target"`
	Hits    []RefScanHit  `json:"hits"`
	Skipped []SkippedFile `json:"skipped,omitempty"`
	// Searched: as RefGrepResponse.Searched.
	Searched []SearchedSource `json:"searched,omitempty"`
}

// SkippedFile is one config file a companion walk could not read, so its result
// covers less than the config does — a renamed `!include` target, a file the
// path guard refuses, an `!include_dir_*` naming a directory that is not there.
//
// Decoded on every route that reports it, like Validated and Reloaded before it,
// so the field-level contract (H-13) stays whole rather than ignore-listed: a
// documented field no struct decodes is the D45 shape, and the ignore list is
// empty by design.
//
// It was decoded here and read by nothing for a release — the same shape one
// layer along, and D-7 recorded it in writing as a known limit. WP7 gave it its
// reporting (D-31): every consumer of the three routes now treats an entry that
// HidesReferences as a partial answer, whether it is searching (`ref scan`,
// which says so beside the hits), certifying (`ref validate`, which refuses),
// or renaming (`ref replace`, `ent rename`, which refuse before the write).
//
// Mentions answers a request that named `ids` (companion D-16, hactl D-347):
// whether the file's raw text contains one of them. nil — the request named no
// ids, the companion could not tell, or it is older than the field — is the
// skip as it always was; only an explicit false rules the file out.
type SkippedFile struct {
	Location string `json:"location"`
	Reason   string `json:"reason"`
	Mentions *bool  `json:"mentions,omitempty"`
}

// The reasons a companion walk records, verbatim from its SKIP_* constants.
const (
	// SkipMissing — the file or include directory is not there.
	SkipMissing = "missing"
	// SkipUnreadable — refused by the path guard, OS permissions, or outside
	// the config directory.
	SkipUnreadable = "unreadable"
	// SkipUnparseable — the file could not be turned into a tree.
	SkipUnparseable = "unparseable"
	// SkipCircular — an include cycle.
	SkipCircular = "circular"
)

// HidesReferences reports whether this skip leaves references UNKNOWN, which is
// the only thing that makes an answer partial.
//
// A target that is not there is not a target that went unread: Home Assistant's
// own loader globs an `!include_dir_*` directory and yields nothing when it does
// not exist (annotatedyaml `_find_files`, read out of the stable image
// 2026-07-31), so a `themes: !include_dir_merge_named themes/` with no themes
// directory is zero entries to HA and zero references here — a complete answer
// about a file that holds nothing, exactly as a dashboard HA stores no config
// for is a complete zero rather than an unscanned one (D-23).
//
// Treating it as partial is not the safe direction, it is the cry-wolf one: that
// include line is in stock configurations, and `ref validate --exit-code` would
// have refused to certify anything, forever, on every instance carrying it. The
// other three reasons name a file that EXISTS and was not read, and references
// in those are genuinely unknown.
func (f *SkippedFile) HidesReferences() bool { return f.Reason != SkipMissing }

// RuledOut reports whether the companion read this unread file's raw text and
// found none of the ids the request named (D-347): it cannot hold a reference
// to them, so it is reported as unread but does not make the answer partial.
// Only an explicit `mentions: false` rules a file out; an unknown never does.
func (f *SkippedFile) RuledOut() bool { return f.Mentions != nil && !*f.Mentions }

// RefScanHit is one literal reference found in a config file, reported against
// the file it actually lives in (mirrors the Go jsonwalk hit shape).
type RefScanHit struct {
	Location     string `json:"location"`
	Path         string `json:"path"`
	MatchedValue string `json:"matched_value"`
	// Source, EntryID, Domain, Title: see EntryRef (D-263). Spelled out, not
	// embedded, so the contract-conformance walk sees each tag.
	Source  string `json:"source,omitempty"`
	EntryID string `json:"entry_id,omitempty"`
	Domain  string `json:"domain,omitempty"`
	Title   string `json:"title,omitempty"`
}

// The sources a ref route searches (D-263, companion D-6/C-19): the include
// graph of configuration.yaml, ESPHome node files under esphome/, and the
// options of config entries (helpers made in the UI).
const (
	RefSourceConfig  = "config"
	RefSourceESPHome = "esphome"
	RefSourceEntries = "entries"
)

// RefSources names the sources a ref request asks for. Nil sends no
// `sources` at all, which keeps the route's default (config) AND its answer
// byte for byte as before the parameter existed — no `searched`, no per-hit
// `source`. That is what policyConfigGrep and the delete commands' reference
// checks rely on (D-186, D-248).
type RefSources []string

// RefSourcesAll is what the user-facing search and rename commands ask for
// (D-263): every source the companion can search.
var RefSourcesAll = RefSources{RefSourceConfig, RefSourceESPHome, RefSourceEntries}

// EntryRef is a hit's or an unwritable row's source, and its helper when it
// came from a config entry's options (all empty for any other source). It is
// hactl's view of the fields the wire types spell out, never decoded itself.
type EntryRef struct {
	// Source is the source the hit came from (RefSource*). Empty when the
	// request named no `sources` — an answer an old companion sends, or one
	// asked for with nil RefSources; read it as "config" then.
	Source  string
	EntryID string
	Domain  string
	Title   string
}

// Ref is the hit's source and helper.
func (h *RefScanHit) Ref() EntryRef {
	return EntryRef{Source: h.Source, EntryID: h.EntryID, Domain: h.Domain, Title: h.Title}
}

// Ref is the hit's source and helper.
func (h *RefGrepHit) Ref() EntryRef {
	return EntryRef{Source: h.Source, EntryID: h.EntryID, Domain: h.Domain, Title: h.Title}
}

// Ref is the row's source and helper.
func (h UnwritableHit) Ref() EntryRef {
	return EntryRef{Source: h.Source, EntryID: h.EntryID, Domain: h.Domain, Title: h.Title}
}

// SourceOrConfig is Source with the pre-sources default spelled out.
func (e EntryRef) SourceOrConfig() string {
	if e.Source == "" {
		return RefSourceConfig
	}
	return e.Source
}

// SearchedSource is one source an answer covered: its file or entry count and
// whether it exists on the instance at all (no esphome/ directory is
// present: false, a complete zero). Scope is set for entries only — "helpers"
// on grep (the helper domains alone), "all" on scan and replace.
type SearchedSource struct {
	Source  string `json:"source"`
	Files   int    `json:"files,omitempty"`
	Entries int    `json:"entries,omitempty"`
	Present bool   `json:"present"`
	Scope   string `json:"scope,omitempty"`
}

// Searched scope values.
const (
	SearchedScopeHelpers = "helpers"
	SearchedScopeAll     = "all"
)

// Count is the source's file or entry count, whichever its unit is.
func (s SearchedSource) Count() int { return s.Files + s.Entries }

// UnwritableHit is a reference `ref replace` found and does not write
// (companion C-19): an ESPHome node needs a reflash, a config entry's options
// change through its options flow.
type UnwritableHit struct {
	Location string `json:"location"`
	Path     string `json:"path"`
	Before   string `json:"before"`
	After    string `json:"after"`
	Reason   string `json:"reason"`
	// Source, EntryID, Domain, Title: see EntryRef (D-263). Spelled out, not
	// embedded, so the contract-conformance walk sees each tag.
	Source  string `json:"source,omitempty"`
	EntryID string `json:"entry_id,omitempty"`
	Domain  string `json:"domain,omitempty"`
	Title   string `json:"title,omitempty"`
}

// RefGrepResponse is the response from GET /v1/ref/grep: where a term appears
// in the config file !include graph.
//
// Hits is capped by the companion (1,000 rows); Total and Sources count every
// hit before the cap, so a truncated answer still says how much there was and
// where. Truncated is the companion's own statement of that, decoded rather
// than inferred from len(Hits) < Total so the two cannot be confused.
type RefGrepResponse struct {
	Term          string          `json:"term"`
	Regex         bool            `json:"regex"`
	CaseSensitive bool            `json:"case_sensitive"`
	Hits          []RefGrepHit    `json:"hits"`
	Total         int             `json:"total"`
	Truncated     bool            `json:"truncated"`
	Sources       []RefGrepSource `json:"sources"`
	Skipped       []SkippedFile   `json:"skipped,omitempty"`
	// Searched is nil when the companion predates `sources` (or the request
	// named none): the answer then does not say what it covered.
	Searched []SearchedSource `json:"searched,omitempty"`
}

// The two kinds of grep hit.
const (
	// GrepKindKey — a mapping key contains the term (a definition site).
	GrepKindKey = "key"
	// GrepKindValue — a string leaf contains the term.
	GrepKindValue = "value"
)

// RefGrepHit is one config-file key or string leaf containing the term.
type RefGrepHit struct {
	Location     string `json:"location"`      // config-relative file
	Path         string `json:"path"`          // ref scan form; a key hit ends at the key
	Key          string `json:"key"`           // nearest enclosing mapping key ("" under list indices only)
	Kind         string `json:"kind"`          // GrepKindKey | GrepKindValue
	MatchedValue string `json:"matched_value"` // the whole string that matched
	// Source, EntryID, Domain, Title: see EntryRef (D-263). Spelled out, not
	// embedded, so the contract-conformance walk sees each tag.
	Source  string `json:"source,omitempty"`
	EntryID string `json:"entry_id,omitempty"`
	Domain  string `json:"domain,omitempty"`
	Title   string `json:"title,omitempty"`
}

// RefGrepSource is one config file's hit counts, before the cap.
type RefGrepSource struct {
	Source    string `json:"source,omitempty"` // RefSource*; empty when no `sources` was named
	Location  string `json:"location"`
	KeyHits   int    `json:"key_hits"`
	ValueHits int    `json:"value_hits"`
}

// RefEntitiesResponse is the response from GET /v1/ref/entities: every
// entity_id-shaped token across the config !include graph, unfiltered — and,
// with sources, across the ESPHome node files and the helpers' options
// (companion #169, D-10: over entries the helper domains alone).
type RefEntitiesResponse struct {
	Entities []RefEntity   `json:"entities"`
	Skipped  []SkippedFile `json:"skipped,omitempty"`
	// Searched: as RefGrepResponse.Searched. Nil from a companion older than
	// the parameter on this route (before v2026.11.4), which walks the include
	// graph alone.
	Searched []SearchedSource `json:"searched,omitempty"`
}

// RefEntity is one entity_id-shaped value found in a config file. Unlike
// RefScanHit it carries Key — the nearest enclosing mapping key — so the caller
// can tell a true entity position (entity_id/entity) from a same-shaped service
// name (service: light.turn_on).
type RefEntity struct {
	Location     string `json:"location"`
	Path         string `json:"path"`
	Key          string `json:"key"`
	MatchedValue string `json:"matched_value"`
	// Source, EntryID, Domain, Title: see EntryRef (D-263). Spelled out, not
	// embedded, so the contract-conformance walk sees each tag.
	Source  string `json:"source,omitempty"`
	EntryID string `json:"entry_id,omitempty"`
	Domain  string `json:"domain,omitempty"`
	Title   string `json:"title,omitempty"`
}

// Ref is the row's source and helper.
func (e *RefEntity) Ref() EntryRef {
	return EntryRef{Source: e.Source, EntryID: e.EntryID, Domain: e.Domain, Title: e.Title}
}

// RefReplaceResponse is the response from POST /v1/ref/replace.
type RefReplaceResponse struct {
	Status  string        `json:"status"` // "dry_run" | "applied"
	Changes []RefChange   `json:"changes"`
	Skipped []SkippedFile `json:"skipped,omitempty"`
	// Searched: as RefGrepResponse.Searched.
	Searched []SearchedSource `json:"searched,omitempty"`
	// Unwritable is every hit outside the config source: found, not written.
	Unwritable []UnwritableHit `json:"unwritable,omitempty"`
}

// RefChange is one literal rewritten (or, in dry-run, that would be rewritten)
// in a config file.
type RefChange struct {
	Location string `json:"location"`
	Path     string `json:"path"`
	Before   string `json:"before"`
	After    string `json:"after"`
	// Reformatted: the companion could not verify an in-place splice of this
	// file and re-serialized it whole (hactl-companion#88). Absent — false — when
	// only the matching scalars' bytes changed. In a dry run, says whether
	// applying would.
	Reformatted bool `json:"reformatted,omitempty"`
}

// TemplateDefinition is one template entity in GET /v1/config/templates.
type TemplateDefinition struct {
	// UniqueID is "" for an entity without one: HA does not require it, and
	// the companion lists such an entity rather than skipping it.
	UniqueID          string `json:"unique_id"`
	Name              string `json:"name"`
	Domain            string `json:"domain"`
	State             string `json:"state"`
	UnitOfMeasurement string `json:"unit_of_measurement,omitempty"`
	DeviceClass       string `json:"device_class,omitempty"`
	// Trigger is true when the entity lives in a trigger-based `template:` block.
	Trigger bool `json:"trigger,omitempty"`
}

// TemplatesResponse is the response from GET /v1/config/templates.
type TemplatesResponse struct {
	Templates []TemplateDefinition `json:"templates"`
}

// TemplateResponse is the response from GET /v1/config/template.
type TemplateResponse struct {
	UniqueID string `json:"unique_id"`
	Content  string `json:"content"`
	// Trigger is true when the entry is trigger-based (Content is then the whole
	// block rather than the bare entity item).
	Trigger bool `json:"trigger,omitempty"`
}

// TemplateCreateResponse is the response from POST /v1/config/template.
type TemplateCreateResponse struct {
	Status   string `json:"status"`
	UniqueID string `json:"unique_id"`
	Reloaded bool   `json:"reloaded"` // false when HA never loaded the new definition
	// ReloadError carries HA's own reason when Reloaded is false — its HTTP
	// status plus a bounded excerpt of the body, or the transport error class.
	// Absent on success. Decoded because a bare `reloaded: false` sends an
	// operator hunting for a reason the companion already had.
	ReloadError string `json:"reload_error,omitempty"`
	// Reformatted is true when the companion could not splice this entry's
	// lines and re-serialized the whole file instead, so formatting of
	// *other* entries may have changed. Absent otherwise (companion C-14).
	// Decoded because a caller keeping its config in git needs the difference
	// between "your entry changed" and "the file was rewritten"; a whole-file
	// rewrite that reads as a surgical one is the defect this field exists to
	// make visible.
	Reformatted bool `json:"reformatted,omitempty"`
	// Entities reports what became of every entity this create declared — one
	// for a bare item, one or more for a full block.
	//
	// A reloaded template is not a created entity. Home Assistant validates a
	// template entry asynchronously during the reload, logs a per-entry schema
	// error and skips that entry, and still answers the reload service call
	// 200 — so `Reloaded` is true and `ReloadError` empty for a create that
	// produced nothing (finding #91). This array is the only field that can
	// tell those apart, which is why it is per entity rather than one boolean.
	Entities []TemplateEntityResult `json:"entities,omitempty"`
}

// TemplateEntityResult is one entity's outcome inside a template create.
type TemplateEntityResult struct {
	UniqueID string `json:"unique_id"`
	Domain   string `json:"domain"`
	// EntityID is null when no single live state matched — the entity is not
	// live, or its name is rendered from a template rather than a literal, or
	// two live states share that name.
	EntityID string `json:"entity_id"`
	Created  bool   `json:"created"`
}

// ScriptResponse is the response from GET /v1/config/script.
type ScriptResponse struct {
	ID      string `json:"id"`
	Content string `json:"content"`
}

// ScriptCreateResponse is the response from POST /v1/config/script.
type ScriptCreateResponse struct {
	Status string `json:"status"`
	ID     string `json:"id"`
	// EntityID is the script entity HA actually registered, and EntityCreated
	// whether it was found live after the reload. A script entry HA rejects is
	// logged and skipped while the reload still answers 200, so `Reloaded`
	// alone cannot tell a created script from a dropped one — the same shape
	// finding #91 reported against templates, one route over.
	//
	// EntityCreated is a POINTER because a companion older than v2026.7.10 does
	// not send the field at all, and `false` is the zero value a missing field
	// decodes to. Reading that as "HA dropped the script" made hactl warn about
	// a script it had just created successfully — a caller who updates the CLI
	// before the add-on sees it on every script create. Nil means the companion
	// did not answer the question; only an explicit false is a negative.
	//
	// This is finding #38's class arriving through a different field: a zero
	// value is not evidence, and the guard against it has to be structural.
	EntityID      string `json:"entity_id"`
	EntityCreated *bool  `json:"entity_created"`
	Reloaded      bool   `json:"reloaded"` // false when HA never loaded the new definition
	// ReloadError carries HA's own reason when Reloaded is false — its HTTP
	// status plus a bounded excerpt of the body, or the transport error class.
	// Absent on success. Decoded because a bare `reloaded: false` sends an
	// operator hunting for a reason the companion already had.
	ReloadError string `json:"reload_error,omitempty"`
	// Reformatted is true when the companion could not splice this entry's
	// lines and re-serialized the whole file instead, so formatting of
	// *other* entries may have changed. Absent otherwise (companion C-14).
	// Decoded because a caller keeping its config in git needs the difference
	// between "your entry changed" and "the file was rewritten"; a whole-file
	// rewrite that reads as a surgical one is the defect this field exists to
	// make visible.
	Reformatted bool `json:"reformatted,omitempty"`
}

// AutomationResponse is the response from GET /v1/config/automation.
type AutomationResponse struct {
	ID      string `json:"id"`
	Content string `json:"content"`
}

// AutomationCreateResponse is the response from POST /v1/config/automation.
type AutomationCreateResponse struct {
	Status   string `json:"status"`
	ID       string `json:"id"`
	EntityID string `json:"entity_id"` // live entity_id, empty if HA never confirmed it
	Reloaded bool   `json:"reloaded"`
	// ReloadError carries HA's own reason when Reloaded is false — its HTTP
	// status plus a bounded excerpt of the body, or the transport error class.
	// Absent on success. Decoded because a bare `reloaded: false` sends an
	// operator hunting for a reason the companion already had.
	ReloadError string `json:"reload_error,omitempty"`
	// Reformatted is true when the companion could not splice this entry's
	// lines and re-serialized the whole file instead, so formatting of
	// *other* entries may have changed. Absent otherwise (companion C-14).
	// Decoded because a caller keeping its config in git needs the difference
	// between "your entry changed" and "the file was rewritten"; a whole-file
	// rewrite that reads as a surgical one is the defect this field exists to
	// make visible.
	Reformatted bool `json:"reformatted,omitempty"`
}

// CheckConfigResponse is the response from POST /v1/ha/check-config. Valid is a
// pointer so a companion that omits it (<= 2026.6.7, which returns only
// {"status":"ok"}) is distinguishable from one that reports valid=false.
type CheckConfigResponse struct {
	Status string `json:"status"`
	Valid  *bool  `json:"valid"`
	Errors string `json:"errors"`
}

// ConfigDeleteResponse is the acknowledgement shape shared by the PUT (update)
// and DELETE endpoints for templates, scripts, automations and helpers. Callers
// today consult only the transport error (success/failure); Diff and Reloaded
// are decoded so the field-level contract (T3) stays whole and — critically —
// so the `reloaded` flag is never again silently dropped, which is exactly the
// defect (D45) that let a "written but HA never reloaded" write read as success.
// Diff is populated only by the PUT dry-run responses; Reloaded only by the
// endpoints HA reloads after mutating.
type ConfigDeleteResponse struct {
	Status   string `json:"status"`
	Diff     string `json:"diff,omitempty"`
	Reloaded bool   `json:"reloaded,omitempty"`
	// ReloadError carries HA's own reason when Reloaded is false — its HTTP
	// status plus a bounded excerpt of the body, or the transport error class.
	// Absent on success. Decoded because a bare `reloaded: false` sends an
	// operator hunting for a reason the companion already had.
	ReloadError string `json:"reload_error,omitempty"`
	// Reformatted is true when the companion could not splice this entry's
	// lines and re-serialized the whole file instead, so formatting of
	// *other* entries may have changed. Absent otherwise (companion C-14).
	// Decoded because a caller keeping its config in git needs the difference
	// between "your entry changed" and "the file was rewritten"; a whole-file
	// rewrite that reads as a surgical one is the defect this field exists to
	// make visible.
	Reformatted bool `json:"reformatted,omitempty"`
}

// HelperDefinition represents a helper entity definition.
type HelperDefinition struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Domain string `json:"domain"`
	Icon   string `json:"icon,omitempty"`
}

// HelpersResponse is the response from GET /v1/config/helpers.
type HelpersResponse struct {
	Helpers []HelperDefinition `json:"helpers"`
}

// HelperResponse is the response from GET /v1/config/helper.
type HelperResponse struct {
	ID      string `json:"id"`
	Domain  string `json:"domain"`
	Content string `json:"content"`
	// Source is "yaml" for a helper defined in a file the companion manages and
	// "storage" for one created in HA's UI. It is what makes `helper show`
	// honest about a definition nothing here can edit, and what lets
	// `helper delete`'s preview refuse a target its --confirm cannot delete.
	Source string `json:"source"`
	// Path is the config-relative file defining a YAML helper. Its presence is
	// also how a companion says it previews a delete (D-14 there, D-343 here):
	// one that predates it ignores ?preview=true and would delete, so hactl
	// sends the parameter only when this field came back.
	Path string `json:"path,omitempty"`
	// EntityID is the entity_id the registry holds for a YAML helper — a
	// renamed one's current id — else <domain>.<id>. The orphan cleanup after a
	// delete asks the registry about it.
	EntityID string `json:"entity_id,omitempty"`
}

// HelperDeleteResponse is the response from DELETE /v1/config/helper: a delete
// (status "deleted") or, with ?preview=true, every check the delete makes
// and nothing written (status "preview", D-343). Lines and Comments are set for
// an entry kept under a key (configuration.yaml, a package), which the
// companion cuts like `config block-rm`; Validated and Backup come with such a
// cut when it is written.
type HelperDeleteResponse struct {
	Status      string `json:"status"`
	ID          string `json:"id,omitempty"`
	Domain      string `json:"domain,omitempty"`
	Path        string `json:"path,omitempty"`
	Lines       []int  `json:"lines,omitempty"`
	Comments    int    `json:"comments,omitempty"`
	Validated   bool   `json:"validated,omitempty"`
	Backup      string `json:"backup,omitempty"`
	Reloaded    bool   `json:"reloaded,omitempty"`
	ReloadError string `json:"reload_error,omitempty"`
	Reformatted bool   `json:"reformatted,omitempty"`
}

// WiringResponse is the response from GET /v1/config/wiring: whether a create
// for a domain would reach a file Home Assistant reads. Reason is the companion's
// own refusal text, so a preview built on it explains a failure exactly as the
// confirmed run would.
type WiringResponse struct {
	Domain string `json:"domain"`
	Wired  bool   `json:"wired"`
	File   string `json:"file,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// HelperCreateResponse is the response from POST /v1/config/helper.
type HelperCreateResponse struct {
	Status   string `json:"status"`
	ID       string `json:"id"`
	EntityID string `json:"entity_id"`
	Reloaded bool   `json:"reloaded"`
	// EntityCreated is a POINTER for the reason ScriptCreateResponse's is: a
	// companion that does not send the field decodes to false, and reading
	// that as "HA dropped the helper" warns about a helper that exists. Nil is
	// "not answered"; only an explicit false is a negative.
	EntityCreated *bool `json:"entity_created"`
	// ReloadError carries HA's own reason when Reloaded is false — its HTTP
	// status plus a bounded excerpt of the body, or the transport error class.
	// Absent on success. Decoded because a bare `reloaded: false` sends an
	// operator hunting for a reason the companion already had.
	ReloadError string `json:"reload_error,omitempty"`
	// Reformatted is true when the companion could not splice this entry's
	// lines and re-serialized the whole file instead, so formatting of
	// *other* entries may have changed. Absent otherwise (companion C-14).
	// Decoded because a caller keeping its config in git needs the difference
	// between "your entry changed" and "the file was rewritten"; a whole-file
	// rewrite that reads as a surgical one is the defect this field exists to
	// make visible.
	Reformatted bool `json:"reformatted,omitempty"`
}

// --- WireGuard ---

// WireGuardStatusResponse is the response from GET /v1/wireguard/status.
// When the tunnel is inactive only Tunnel and State are populated.
type WireGuardStatusResponse struct {
	Tunnel    string            `json:"tunnel"`
	State     string            `json:"state"` // "active" | "inactive"
	Interface *WireGuardIface   `json:"interface,omitempty"`
	Peers     []WireGuardPeer   `json:"peers,omitempty"`
	Monitor   *WireGuardMonitor `json:"monitor,omitempty"`
	HAForward *WireGuardForward `json:"ha_forward,omitempty"`
	// StartupRetry is sent for an inactive tunnel only.
	StartupRetry *WireGuardStartupRetry `json:"startup_retry,omitempty"`
}

// WireGuardStartupRetry says whether the add-on is still trying to start the
// tunnel by itself. Only Running is present when it is not.
type WireGuardStartupRetry struct {
	Running       bool   `json:"running"`
	Attempt       int    `json:"attempt,omitempty"`         // attempts made, the one at add-on start included
	NextRetrySecs *int   `json:"next_retry_secs,omitempty"` // nil while an attempt runs
	LastError     string `json:"last_error,omitempty"`
}

// WireGuardForward is Home Assistant's port carried into the tunnel, so a
// tunnel peer reaches HA at an address in Listening. Only Running is present
// when no forward was started.
type WireGuardForward struct {
	Running           bool     `json:"running"`
	Listening         []string `json:"listening,omitempty"`
	Target            string   `json:"target,omitempty"`
	ConnectionsTotal  int      `json:"connections_total,omitempty"`
	ConnectionsActive int      `json:"connections_active,omitempty"`
	LastError         *string  `json:"last_error,omitempty"`
}

// WireGuardIface holds the local interface details of an active tunnel.
type WireGuardIface struct {
	PublicKey     string `json:"public_key,omitempty"`
	ListeningPort int    `json:"listening_port,omitempty"`
}

// WireGuardPeer holds per-peer details from `wg show <tunnel> dump`. The
// *Secs/*Bytes fields are the raw numerics; the string fields are humanized.
type WireGuardPeer struct {
	PublicKey           string `json:"public_key,omitempty"`
	Endpoint            string `json:"endpoint,omitempty"`
	AllowedIPs          string `json:"allowed_ips,omitempty"`
	LatestHandshake     string `json:"latest_handshake,omitempty"`
	LatestHandshakeSecs *int   `json:"latest_handshake_secs,omitempty"`
	TransferRx          string `json:"transfer_rx,omitempty"`
	TransferTx          string `json:"transfer_tx,omitempty"`
	TransferRxBytes     int64  `json:"transfer_rx_bytes,omitempty"`
	TransferTxBytes     int64  `json:"transfer_tx_bytes,omitempty"`
}

// WireGuardMonitor reflects the companion's live dyndns re-resolution monitor.
type WireGuardMonitor struct {
	Running              bool              `json:"running"`
	Hostnames            []string          `json:"hostnames,omitempty"`
	Healthy              bool              `json:"healthy,omitempty"`
	Resolved             map[string]string `json:"resolved,omitempty"`
	LastCheckSecsAgo     *int              `json:"last_check_secs_ago,omitempty"`
	LastReresolveSecsAgo *int              `json:"last_reresolve_secs_ago,omitempty"`
	Attempt              int               `json:"attempt,omitempty"`
	NextRetrySecs        *int              `json:"next_retry_secs,omitempty"`
	LastError            string            `json:"last_error,omitempty"`
}

// WireGuardActionResponse is the response from config/start/stop.
type WireGuardActionResponse struct {
	Status string `json:"status"`
	Tunnel string `json:"tunnel"`
}

// --- Logs ---

// LogsResponse is the response from GET /v1/logs.
type LogsResponse struct {
	Entries []LogEntry `json:"entries"`
}

// LogEntry is a single captured companion log record. Ts is epoch seconds.
type LogEntry struct {
	Ts      float64 `json:"ts"`
	Level   string  `json:"level"`
	Name    string  `json:"name"`
	Message string  `json:"message"`
}

// LogsParams are the optional filters for GET /v1/logs.
type LogsParams struct {
	Component string // friendly alias (e.g. "wireguard") or logger-name substring
	Level     string // minimum severity
	Since     string // relative duration like "30m", "24h"
	Limit     int    // 0 = no limit
}
