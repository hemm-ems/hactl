package companion

import "github.com/hemm-ems/hactl/internal/degeneracy"

// Identity declarations for the companion wire records (H-14).
//
// The companion seam already has a field-level contract (H-13: every json tag
// is documented, every documented property is decoded), but that contract is
// checked against the *vendored* spec. Between a companion release and the next
// `make sync-spec`, hactl decodes a wire it has no schema for — and a renamed
// property there degrades exactly like the HA wire does: zero values, no error,
// a rendered table of blanks. The identities below make that loud instead.
//
// List wrappers (ConfigFilesResponse, HelpersResponse, TemplatesResponse,
// RefEntitiesResponse, LogsResponse) have no method on purpose: an empty list is a legitimate
// answer, and poisoning it would turn "no helpers configured" into a failure.
// Their *elements* carry the identity instead, which is where a wire-shape
// change actually shows.

// Identity reports the companion's health verdict and version — the two things
// GET /v1/health exists to answer.
func (h *HealthResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "status", Value: &h.Status},
		{Name: "version", Value: &h.Version},
	}
}

// Identity reports the companion version. The booleans beside it are
// legitimately false on a stock install.
func (s *StatusResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "version", Value: &s.Version}}
}

// Identity reports which file was read. Content is legitimately empty — an
// empty configuration file is a real answer.
func (r *ConfigFileResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "path", Value: &r.Path}}
}

// Identity reports the file and the block key that was read.
func (r *ConfigBlockResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "path", Value: &r.Path},
		{Name: "id", Value: &r.ID},
	}
}

// Identity reports the shared write/delete acknowledgement status.
func (r *ConfigDeleteResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "status", Value: &r.Status}}
}

// Identity reports a helper delete's or its preview's status (D-343).
func (r *HelperDeleteResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "status", Value: &r.Status}}
}

// Identity reports the entity the relation graph was asked about.
func (r *RelatedEntityResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "entity_id", Value: &r.EntityID}}
}

// Identity reports the neighbour and the edge kind. An edge with no
// relationship is not an answer — it is the row `ent related` prints blank.
func (e *RelatedEntityEntry) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "entity_id", Value: &e.EntityID},
		{Name: "relationship", Value: &e.Relationship},
	}
}

// Identity reports where a stale reference lives and what was found there.
func (s *StaleRef) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "location", Value: &s.Location},
		{Name: "matched_value", Value: &s.MatchedValue},
	}
}

// Identity reports what the scan was for.
func (r *RefScanResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "target", Value: &r.Target}}
}

// Identity reports where a reference was found and what matched.
func (h *RefScanHit) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "location", Value: &h.Location},
		{Name: "matched_value", Value: &h.MatchedValue},
	}
}

// Identity reports what the grep was for. The companion refuses an empty term,
// so an empty one here means the payload, not the search, is empty.
func (r *RefGrepResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "term", Value: &r.Term}}
}

// Identity reports where a grep hit was found, what kind it is and what
// matched. matched_value always contains the (non-empty) term.
func (h *RefGrepHit) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "location", Value: &h.Location},
		{Name: "kind", Value: &h.Kind},
		{Name: "matched_value", Value: &h.MatchedValue},
	}
}

// Identity reports which file a per-source count belongs to.
func (s *RefGrepSource) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "location", Value: &s.Location}}
}

// Identity reports where an entity-shaped value was found and what it was. Key
// is deliberately not part of it: a value at a bare list position has none.
func (e *RefEntity) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "location", Value: &e.Location},
		{Name: "matched_value", Value: &e.MatchedValue},
	}
}

// Identity reports whether the replace was a dry run or applied — the single
// field that decides whether hactl tells the user their config changed.
func (r *RefReplaceResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "status", Value: &r.Status}}
}

// Identity reports the rewritten location and both sides of the rewrite.
func (c *RefChange) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "location", Value: &c.Location},
		{Name: "before", Value: &c.Before},
		{Name: "after", Value: &c.After},
	}
}

// Identity reports the template entity's domain — the `template:` block key it
// was found under, which the companion always fills from _ENTITY_DOMAINS.
//
// unique_id is deliberately excluded: HA does not require one on a template
// entity, and the companion reports such an entity with an empty unique_id
// rather than skipping it. An entity nothing can address is a real answer.
func (d *TemplateDefinition) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "domain", Value: &d.Domain}}
}

// Identity reports which template definition was returned.
func (r *TemplateResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "unique_id", Value: &r.UniqueID}}
}

// Identity reports the create acknowledgement and the id it created.
func (r *TemplateCreateResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "status", Value: &r.Status},
		{Name: "unique_id", Value: &r.UniqueID},
	}
}

// Identity reports the entity's domain, and deliberately not its unique_id.
//
// `domain` is a member of the companion's own _ENTITY_DOMAINS — a block's
// domain key, or the validated `--domain` parameter — so it is never a legal
// empty string. `unique_id` looks like the stronger identity and is not one:
// the route rejects an item with no `unique_id` KEY (`"unique_id" not in
// item`) and a block where no item has one, but neither check rejects the
// empty STRING, so `unique_id: ""` reaches this struct as a legitimate value.
// Declaring it would poison a real answer, which is finding #38's mistake
// repeated on a new struct — read out of the emitting route rather than
// assumed, per H-14.
func (r *TemplateEntityResult) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "domain", Value: &r.Domain},
	}
}

// Identity reports which script definition was returned.
func (r *ScriptResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "id", Value: &r.ID}}
}

// Identity reports the create acknowledgement and the id it created.
func (r *ScriptCreateResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "status", Value: &r.Status},
		{Name: "id", Value: &r.ID},
	}
}

// Identity reports which automation definition was returned.
func (r *AutomationResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "id", Value: &r.ID}}
}

// Identity reports the create acknowledgement and the id it created. entity_id
// is excluded by design: the companion documents it as empty when HA never
// confirmed the entity.
func (r *AutomationCreateResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "status", Value: &r.Status},
		{Name: "id", Value: &r.ID},
	}
}

// Identity reports the config-check verdict's status. Valid is a pointer
// precisely so an omitted verdict stays distinguishable, and Errors is empty on
// a healthy config.
func (r *CheckConfigResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "status", Value: &r.Status}}
}

// Identity reports the helper key and its domain.
func (d *HelperDefinition) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "id", Value: &d.ID},
		{Name: "domain", Value: &d.Domain},
	}
}

// Identity reports which helper definition was returned. Source is deliberately
// excluded: a companion older than the release that added the field omits it,
// and an empty source is that companion's honest answer rather than a decode
// that fell through — poisoning it would break `helper show` against every
// companion still in the field. The drift this would otherwise catch is caught
// statically instead, by H-13's struct-tag-versus-spec sweep, which sees a
// renamed wire field without needing a payload.
func (r *HelperResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "id", Value: &r.ID},
		{Name: "domain", Value: &r.Domain},
	}
}

// Identity reports the domain the wiring verdict is about. Wired is a bool, so
// it cannot distinguish "false" from "never decoded" — the domain echo can, and
// a preview that acted on an undecoded verdict would silently report every
// instance unwired.
func (r *WiringResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "domain", Value: &r.Domain}}
}

// Identity reports where the walk stopped short. An entry with no location
// cannot be acted on and cannot even be reported to the operator.
func (s *SkippedFile) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "location", Value: &s.Location},
		{Name: "reason", Value: &s.Reason},
	}
}

// Identity reports the create acknowledgement and the id it created. entity_id
// is excluded: HA may not have created the entity yet.
func (r *HelperCreateResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "status", Value: &r.Status},
		{Name: "id", Value: &r.ID},
	}
}

// Identity reports the tunnel and its state. WireGuardIface/WireGuardMonitor
// deliberately have none: every one of their fields is optional, so no value
// there distinguishes "absent" from "not decoded".
func (r *WireGuardStatusResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "tunnel", Value: &r.Tunnel},
		{Name: "state", Value: &r.State},
	}
}

// Identity reports the peer's public key — a peer is nothing else.
func (p *WireGuardPeer) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "public_key", Value: &p.PublicKey}}
}

// Identity reports the action acknowledgement and the tunnel it acted on.
func (r *WireGuardActionResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "status", Value: &r.Status},
		{Name: "tunnel", Value: &r.Tunnel},
	}
}

// Identity reports a log record's severity and logger. The message can be
// empty; a record with neither level nor logger did not decode.
func (e *LogEntry) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "level", Value: &e.Level},
		{Name: "name", Value: &e.Name},
	}
}

// Identity reports the Supervisor add-on slug — how discovery addresses the
// companion add-on.
func (a *addonEntry) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "slug", Value: &a.Slug}}
}

// Identity reports the slug of the add-on whose info was fetched.
func (a *addonInfo) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "slug", Value: &a.Slug}}
}

// Identity reports which path was walked. Files and bytes are legitimately
// zero — an empty directory is a real answer — but every walked path has a
// kind.
func (r *ConfigTreeResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "path", Value: &r.Path},
		{Name: "kind", Value: &r.Kind},
	}
}

// Identity reports what the remove did and to which path. Moved is
// legitimately empty — an empty directory moves no file — but the companion
// names the status (dry_run or moved) and the path of every answer.
func (r *ConfigRmResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "status", Value: &r.Status},
		{Name: "path", Value: &r.Path},
	}
}

// Identity reports which part of a removal a summary row counts. Files, bytes
// and newest are legitimately zero or null (an empty subfolder); the path is
// always the removal's path or one of its first-level subdirectories.
func (r *ConfigRmSummaryRow) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "path", Value: &r.Path}}
}

// Identity reports which batch a trash row is. Every other field is absent on
// a batch whose manifest cannot be read, which is a real answer the listing
// shows as a problem; the id and the directory it names are always sent.
func (b *TrashBatch) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "trash_id", Value: &b.TrashID},
		{Name: "trash", Value: &b.Trash},
	}
}

// Identity reports what the restore did, which batch it was and where it
// lands. Restored and recreated are legitimately empty — an empty directory
// restores no file, a parent that exists is not recreated.
func (r *TrashRestoreResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "status", Value: &r.Status},
		{Name: "trash_id", Value: &r.TrashID},
		{Name: "path", Value: &r.Path},
	}
}

// Identity reports what the removal did and to which node. Orphaned is
// legitimately empty and Domain nil for a file Home Assistant does not load,
// but every answer names its status, its file and the node's address.
func (r *ConfigBlockRmResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "status", Value: &r.Status},
		{Name: "path", Value: &r.Path},
		{Name: "key", Value: &r.Key},
	}
}

// Identity reports which file the listing is of. Blocks and duplicates are
// legitimately empty.
func (r *ConfigSplitListing) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "path", Value: &r.Path}}
}

// Identity reports which block a row is; target and reason are each absent on
// some rows.
func (b *ConfigSplitBlock) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "key", Value: &b.Key}}
}

// Identity reports what the split did, to which block, and into which file.
func (r *ConfigSplitResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "status", Value: &r.Status},
		{Name: "path", Value: &r.Path},
		{Name: "key", Value: &r.Key},
		{Name: "target", Value: &r.Target},
	}
}

// Identity reports whether it was a dry run; the answer names nothing else.
func (r *ConfigWriteResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "status", Value: &r.Status}}
}

// Identity reports which file the backups are of; there may be none.
func (r *ConfigBackupsResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "path", Value: &r.Path}}
}

// Identity reports which backup a row is.
func (b *ConfigBackup) Identity() []degeneracy.Field {
	return []degeneracy.Field{{Name: "name", Value: &b.Name}}
}

// Identity reports what the restore did, to which file, from which backup.
func (r *ConfigRestoreResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "status", Value: &r.Status},
		{Name: "path", Value: &r.Path},
		{Name: "backup", Value: &r.Backup},
	}
}

// Identity reports which batch an empty deletes. Path is absent on a damaged
// batch; the id and its directory are always sent.
func (b *TrashEmptyBatch) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "trash_id", Value: &b.TrashID},
		{Name: "trash", Value: &b.Trash},
	}
}

// Identity reports which restore record an empty deletes.
func (r *TrashEmptyRecord) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "trash_id", Value: &r.TrashID},
		{Name: "record", Value: &r.Record},
	}
}

// Identity reports what the empty did. Batches and records are legitimately
// empty (nothing old enough), but every answer names its status.
func (r *TrashEmptyResponse) Identity() []degeneracy.Field {
	return []degeneracy.Field{
		{Name: "status", Value: &r.Status},
	}
}
