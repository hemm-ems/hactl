# Invariants

Cross-cutting rules the CLI must satisfy regardless of which command grows
next. Server-side counterparts (auth on every route, dry-run defaults,
backup-before-mutate) live in the hactl-companion repo's `INVARIANTS.md`.

**Discipline:** a law enters this file only through this checklist, in the PR
that adds it:

- It states a **universal over a set a gate can derive** (cobra tree, source
  scan, spec) — never over "the commands below".
- It declares a **pole**, not parity with a sibling (parity was satisfied by
  the commit that broke `device ls --pattern`).
- It names its enforcing test under "Enforced by:", and that test was
  **watched to fail** against the defect it covers.
- Its site set is dispositioned in `dev/surfaces/invariant.manifest`.
- It contains **no hand-maintained count**.

When behavior changes intentionally, the test and this file change in the
same PR.

## H-1 — Non-idempotent requests are never auto-retried

A `POST` is retried only when the request provably never left the client
(dial/connection-refused class). A 5xx or lost response means the server may
have acted, so only idempotent methods (GET/HEAD/PUT/DELETE/OPTIONS) retry —
a create is never silently duplicated. A signed 401 (expired Ingress session)
is safe to retry for any method: the server rejected before acting.

- Enforced by: `internal/httpretry/idempotent_test.go` (`TestShouldRetry` — the
  policy truth table, one definition shared by every client),
  `internal/haapi/retry_test.go` (`TestPostNotRetriedOn5xx`,
  `TestNonIdempotentWritesAreIssuedOnce` over all seven POST sites,
  `TestGetStillRetriedOn5xx` as the negative control),
  `internal/companion/client_retry_test.go` (`shouldRetry` truth table
  including the signed-401 case this client alone has);
  `internal/cmd/svc_test.go` (`TestSvcCallConfirmSendsOnePostOn5xx` — the
  command, not the client: `svc call --confirm` against a Home Assistant that
  answers 500 sends exactly one POST, so nothing between the command and the
  wire repeats it).
- Quantified by: `internal/surfaceaudit` (`TestRetrySurfaceIsClosed`, `make
  test-surface`) over `dev/surfaces/retry.manifest` (D-367) — the set is every
  loop in the packages the release builds that can send a non-idempotent
  request again: a POST or PATCH, or a websocket command the classifier maps
  as a write or does not map, reached over the SSA call graph from the loop's
  body, or reached from below by a retry helper a sender routes through. No
  helper is named. A loop that ranges over a collection and reads the element
  is a fan-out and no site; every other shape is. The key carries whether the
  loop asks `httpretry` (through code that sends nothing itself — the
  predicate the helper below `CallService` consults does not gate a loop
  around `CallService`), so a helper that stops asking is a stale row and a
  new site. Watched to fail on 2026-12-06 against the real tree under both of
  the review's mutations — `doWithRetry` without `httpretry.IsIdempotent`
  (M18) and a three-attempt `CallServiceReliably` used by `svc call` (M18c),
  which also turned `TestSvcCallConfirmSendsOnePostOn5xx` red with three
  POSTs — and on fixture modules: `TestRetrySurfaceDerivesTheFixtureExactly`,
  `TestRetrySurfaceGoesRedWhenTheHelperStopsAskingThePredicate`,
  `TestRetrySurfaceGoesRedOnALoopAroundCallService`,
  `TestRetrySurfaceSeesEveryRepeaterShape`. Not derived: a repeat written as
  a second call rather than a loop (D-367 says why).

  Until 2026-12-06 that gate could not fail. It flagged calls to the helpers
  of a hand map — `doPost` and `doPostOnce`, both marked safe — and skipped
  every helper not on it, so the surface was empty by construction and stayed
  green under M18c, the defect this law was written for one layer up, while
  `dev/surfaces/invariant.manifest` counted it as this law's quantifying
  proof (review 2026-12-06, lane D).

  This invariant was enforced against one of the two HTTP clients for months.
  The rule was stated as a universal and the citation named
  `internal/companion/client_retry_test.go`; `internal/haapi` had no method
  check at all, so `svc call --confirm` could fire a service three times. The
  predicate now lives in `internal/httpretry` and both clients import it, which
  is why this list can be short again.

## H-2 — Mutating commands are dry-run by default

Every command family that writes (config, dash, ref, …) reports what it
*would* do unless `--confirm` is given, and the companion request carries
`dry_run=true` accordingly. The first `--confirm` of a write family in a
session is refused with the family how-to, so an uninformed apply cannot be
the first thing that executes.

**A preview fails exactly where the confirmed run would.** The target is
resolved, and the input file parsed, *before* the plan is printed. Thirteen
write commands used to accept a fabricated id and print a confident
"would delete X" at exit 0 while `--confirm` failed on the same argument;
`script create`/`helper create` reported a file's size without ever reading
it, so an unusable file previewed happily. The manual tells agents to stop at
the first miss, which turned a typo into a verified plan. Where the confirmed
run accepts more identifiers than a naive lookup does, the preview must accept
them too: `auto delete` takes a config id, an alias or a live entity_id, so
its check is "the companion has the definition **or** HA has the entity" — a
stricter dry run is the same dishonesty pointing the other way.

*Input* is the half a create has. `area create` has no target to resolve — the
name does not exist yet — and that reading exempted the three registry creates
from the `confirm` surface until `area create "" --confirm` created a real area
with a blank `area_id` on a production instance, which then failed every `area`
command including `area delete` (H-14 refuses an identity-less record, and
`delete` must list first) until a raw WebSocket call removed it. The oracle
says HA accepts a blank name, mints a blank id for it and files a
whitespace-only name under an id it chose, so the refusal cannot be the
server's and cannot come after the request: it is client-side, in both modes,
and the preview refuses exactly what `--confirm` refuses. An exemption argued
from one half of a rule is how the other half goes unenforced.

**Resolving the target is not the whole check.** Some confirmed runs fail on a
fact about the *instance* rather than about the argument, and the preview owes
that fact too. On a Home Assistant whose `input_boolean:` is written inline in
`configuration.yaml` instead of `!include`-ing a file, every `helper create
--confirm` is a structural 400 — and every dry run printed "would create"
anyway, eight domains out of eight, because the layout check lived inside the
companion's create where nothing could ask it. It is askable now
(`GET /v1/config/wiring`, companion C-10), and the preview asks. Two rules fall
out of that episode: hactl does not re-derive a server-side rule to keep a
promise — it asks the server, so the two cannot drift and the preview quotes
the same refusal the confirmed run would print — and a preview that cannot
reach its check fails rather than proceeding, because a silent fallback
restores exactly the behaviour the check exists to remove.

The converse half is what a *read* fix can break. `helper delete` resolves
through the companion's helper lookup; teaching that lookup to resolve
storage-backed (UI-created) helpers — which is what makes `helper show`/`cat`
work at all on a normal instance — turned "the lookup succeeded" into a weaker
claim than "the delete can happen". The preview now checks the source, so a
target the confirmed run refuses is refused in preview too.

**The identifier and the payload are one question, and the answer belongs to
Home Assistant.** Resolving the target says nothing about the *value* being
written, and two previews shipped as `proven` on this surface while accepting
values HA refuses. `ent rename input_boolean.x 'input_boolean.pg w5 bad'`
printed "would rename … references: 2" at exit 0 for five malformed or
cross-domain ids, each of which `config/entity_registry/update` answers with
"Invalid entity ID" or "New entity ID should be same domain". `svc call
automation.trigger --data '{"target":{"entity_id":[…]}}'` echoed the JSON back
unexamined and --confirm answered 400, because HA validates service data with
PREVENT_EXTRA and `target:` is script syntax it flattens before the call.
Both are now judged by HA's own rule — `homeassistant/core.py`'s
`VALID_ENTITY_ID`, mirrored in `internal/haapi/entityid.go` under an oracle
that reads the regex out of the running container, and the accepted key set of
`GET /api/services` — never by a check invented here.

The same measurement bounds the refusal. HA answers 200 to an `entity_id` that
names nothing, to a payload for a service whose registry entry documents no
fields (`script.<name>` takes arbitrary variables), and to a nested section's
leaf field (`mqtt.publish` `qos`) while refusing the section name itself. A
preview refusing any of those would be this rule pointing the other way, so
the enforcement carries both directions in one table.

**Where a preview cannot refuse, it states.** A targeted service called with no
`entity_id`/`device_id`/`area_id`/`label_id`/`floor_id` reaches *no* entity —
HA's target extraction returns before it looks at one — and `entity_id: all`
reaches every entity of the domain. Both are legal, so neither is refused;
both are stated in the plan, because a preview that renders identically for a
no-op and for a domain-wide broadcast is not a preview of either.

**A preview is machine-readable.** `--json` used to be a byte-for-byte no-op
on nearly every preview, so an agent that asked for JSON got prose. Previews
share one shape (`internal/cmd/dryrun.go`) that renders as text or as an
object stating `"dry_run": true` — a caller must be able to tell a plan from a
result by looking at the answer, not by remembering which flags it passed.

- Enforced by: `internal/cmd/ref_test.go` (dry-run default asserted against a
  stubbed companion), `internal/haapi/servicedata_test.go`
  (`TestUnknownFieldsRefusesWhatHomeAssistantRefuses`,
  `TestMalformedEntityIDsMatchesHomeAssistantsRefusal`,
  `TestTargetsAnythingSeesTheTwoExtremes`,
  `TestAcceptedFieldsFlattensSectionsAndIsSorted`,
  `TestValidEntityIDMirrorsHomeAssistantsRegex` — each table carries the
  payloads HA answered 400 to *and* the ones it answered 200 to); oracle:
  `internal/integration/entityid_oracle_test.go`
  (`TestOracleEntityIDRule`, `make test-int`),
  `internal/cmd/confirm_guard_test.go` (first-write
  refusal + informed retry), `internal/cmd/config_delete_test.go`
  (`TestConfigDeleteDryRunRefusesUnknownEntry`),
  `internal/cmd/create_delete_test.go` (`TestRegistryDeleteDryRunResolvesTarget`,
  `TestCreateDryRunRejectsUnusableInput`, `TestPreviewJSONIsMachineReadable`,
  the four `…DryRunRefusesUnresolvable` cases),
  `internal/integration/dash_test.go`
  (`TestDashDeleteAgreesOnUnknownDashboard`),
  `internal/companiontest/write_config_test.go`
  (`TestE2EDryRunRejectsFabricatedTargetCLI`,
  `TestE2ECreateDryRunValidatesInputCLI`,
  `TestE2EConfirmedRunRejectsWhatDryRunRejectsCLI`),
  `internal/cmd/registry_write_gate_test.go`
  (`TestRegistryCreateRefusesABlankName` over both modes and all three
  registries, with `TestRegistryCreateAcceptsANameWithSurroundingSpace` as the
  no-false-positive control); oracle:
  `internal/integration/registry_blank_name_oracle_test.go`
  (`TestOracleRegistryCreateAcceptsABlankName`, `make test-int`),
  `internal/cmd/helper_family_test.go`
  (`TestHelperCreatePreviewAgreesWithConfirmOnEveryLayout`),
  `internal/cmd/helper_storage_test.go`
  (`TestHelperDeleteStorageAcceptsTheEntityID` — both written as an
  equality between the dry run's verdict and `--confirm`'s, plus equality of
  the explanation, rather than as two hand-written expectations that can drift
  apart), `internal/companiontest/helper_family_e2e_test.go`
  (`TestE2EHelperCreatePreviewMatchesConfirmOnEveryLayoutCLI`,
  `TestE2EHelperDeleteAgreesWithItselfOnAUIHelperCLI` — the same equalities
  against a real HA, on the inline layout and the UI-created helper that
  produced the defect; `make test-companion`)
- Quantified by: `internal/cmd/surface_confirm_test.go`
  (`TestConfirmSurfaceIsClosed`, over `dev/surfaces/confirm.manifest`) — the set
  of `--confirm` commands is walked from the cobra tree, not listed here.

## H-3 — The vendored companion contract must not drift

`testdata/companion-v1.yaml` is a verbatim copy of the companion's generated
spec (`make sync-spec` to refresh); the CLI is coded against it. Contract
tests run the real CLI against a companion built from source, so an
incompatible companion change fails before release.

- Enforced by: `make check-spec-drift` (byte-level diff against
  `../hactl-companion`), `internal/companiontest/contract_test.go`
  (CI "Companion Tests" job, companion built from `main`). The
  "Companion Tests" CI job now runs `make check-spec-drift
  COMPANION_DIR=companion-src` right after checking out
  `hactl-companion`, so a drifted vendored spec fails CI before it can
  reach a release.

## H-4 — An automation write is verified against HA, not against hactl's output

`auto apply` and `auto rollback` are proven by reading the config back from HA
and comparing it, never by asserting on the CLI's echo. `applied: <id>` is
printed unconditionally once the write call returns nil, so an assertion on it
holds whether or not anything reached HA.

This exists because stubbing `haapi.Client.UpdateAutomationConfig` to
`return nil` — discarding every automation write — left both the unit tier and
the whole integration package green. The prior test asserted only that the
automation still existed after each step, which is true either way.

The comparison used to fold HA's legacy singular keys (`trigger`/`condition`/
`action`, and `service` within a step) onto the modern plural ones, because
writing through the Config API migrated the schema and a faithful round trip
still came back different. The write goes through the companion's single-entry
route now (D-14, issue #128), which splices the caller's own bytes, so nothing
migrates and the comparison is exact — the entry after a rollback is byte-identical
to the entry before the apply, and so is every other entry in the file.

- Enforced by: `internal/companiontest/auto_write_e2e_test.go`
  (`TestE2EAutoApplyWritesOnlyItsOwnEntryCLI`, `make test-companion`), with
  `internal/integration/write_test.go`
  (`TestAutoWritesRefuseWithoutACompanion`, `make test-int`) pinning that there
  is no fallback to the endpoint that rewrites the file

## H-5 — No automation or script write without a successful backup

The writer (`internal/writer`, `Writer.Commit`) returns an error rather than
writing when the backup fails. It is the one write pipeline for an automation
or a script entry (D-397): `writer.Automation` and `writer.Script` are its two
kinds, and the order — check, then the companion's rehearsal (preview) or the
backup, the write and the reload (`--confirm`) — is the writer's, not each
command's.
Without the backup the previous config is unrecoverable, so `auto rollback`
would have nothing to restore; warning and writing anyway traded the user's
only undo for a log line that `HACTL_LOG_LEVEL` routinely hides.

Scope, as the code stands: six commands write an automation through the
companion — `auto apply` (`Writer.ApplyContent`), `auto rollback`/`rollback`
(`Writer.Rollback`), `auto create`, `auto delete`, and the two that rewrite a
reference wherever it stands, `automations.yaml` included, through
`/v1/ref/replace`: `ref replace --confirm` and `ent rename --confirm` (its
reference sweep, `addRenameReferences` in `internal/cmd/ent.go`). Only `auto
apply` takes hactl's per-automation backup, the one `auto rollback` restores;
the other five rely on the companion's own backup of the file before it is
changed (companion C-5). Nothing in this repository derives the set of
automation writes, so the law is debt in `dev/surfaces/invariant.manifest`
(D-374, revised 2026-12-07). Scripts: `script apply` writes through the same
writer (`writer.Script`, D-397) and takes hactl's backup of the text it diffed
against, `<stamp>_script_<key>.yaml`; `script create` and `script delete` still
call the companion directly, outside the writer (D-397 lists them).

- Enforced by: `internal/writer/writer_test.go`
  (`TestWriter_Apply_BackupFailureAborts`), `internal/writer/object_test.go`
  (`TestScriptCommitRefusesToWriteWithoutABackup`)

## H-6 — A backup belongs to exactly one automation

Backup selection matches the whole id after the timestamp, never a trailing
underscore-delimited segment of it. Segment matching made
`auto rollback door` select `bathroom_light_on_door`'s backup and write that
config back under the id the user asked for — one automation's config restored
over another's. Underscore-suffixed ids are ordinary in real HA configs.

A backup also belongs to exactly one *kind*: `script apply`'s backups
(`<stamp>_script_<key>.yaml`) share the directory, and the automation rollback
skips them — by name, with the backup's own `id:` deciding for an automation
whose config id starts with `script_` (D-398).

- Enforced by: `internal/writer/writer_test.go` (`TestContainsAutoID`, the
  collision cases; `TestFindLatestBackup_SkipsScriptBackups`,
  `TestFindLatestBackup_AnAutomationCalledScriptKeepsItsBackups`)

## H-7 — A decode that yields nothing never renders as success

When a wire decode produces an all-zero value, the result is reported as
`UNPARSED`, not as a passing outcome. `overallResult` returns `StepUnknown`
when both `script_execution` and `state` are empty, and `Condense` forces it
when the decode carries no identity and no steps at all; an empty domain and
item_id render as nothing rather than a bare `.`.

Empty was previously spelled "success": a `trace/get` struct whose tags did not
match HA's wire shape unmarshalled to zero, and every automation run — including
failures — rendered as `  .    PASS` for months while the whole suite stayed
green. The marker is also scanned for by the integration harness itself, so
every command a test runs is checked for it, including tests that assert
nothing of their own.

The law's set is derived, not enumerated. H-14's sweep derives every
`json.Unmarshal` in `degeneracy.WirePackages` and forces each to call
`degeneracy.Check` or carry a written reason; `surfaceaudit.DecodeSurface`
derives every decode that sweep structurally cannot see — yaml unmarshals
anywhere, decoder constructions, gorilla's `ReadJSON` (a json decode that
never says json), dot imports of codec packages, and json decodes outside the
wire packages or in shapes the sweep cannot record — and requires a
disposition for each in `dev/surfaces/decode.manifest`. `internal/writer` sat
in exactly that gap: it decoded the live automation config from HA into a bare
map — no tag to drift, but the whole document can decode to nothing without an
error — so an empty answer (`{}`, `null`) rendered as a fictitious full-file
diff, was written out as a backup of nothing standing in for the user's only
undo, and an empty backup file would restore an empty config over the live
one. All three paths now refuse, carrying the marker and
`degeneracy.ErrDegenerate`. What neither gate can see is a codec library the
module has never imported — the same boundary the clock surface accepts for
its layout tokens.

- Enforced by: `internal/analyze/trace_unparsed_test.go`
  (`TestOverallResult_EmptyIsNotPass`, `TestCondense_EmptyDecodeIsUnknown`,
  `TestFormatCondensed_UnparsedNeverLooksLikePass`),
  `internal/integration/degeneracy_test.go` (`looksDegenerate`, wired into
  `runHactl`/`runHactlDir`/`runHactlErr`/`runHactlDirErr`),
  `internal/writer/writer_test.go`
  (`TestWriter_Diff_EmptyRemoteConfigIsUnparsed`,
  `TestWriter_Backup_RefusesEmptyRemoteConfig`,
  `TestWriter_Rollback_RefusesEmptyBackup`)
- Quantified by: `internal/surfaceaudit/surface_test.go`
  (`TestDecodeSurfaceIsClosed`, over `dev/surfaces/decode.manifest`, its
  extractor pinned by `TestDecodeExtractorSeesEveryForm`) together with
  `internal/degeneracy/sweep_test.go` (`TestSweep_EveryDecodeSiteIsChecked`) —
  the set of decode sites is derived from the source, not listed here.

## H-8 — An entity's effective area includes the one it inherits from its device

An entity's effective AREA is `entity.area_id` if set, else
`device_registry[entity.device_id].area_id` — the entity's own area always
wins when set, but falls back to its device's area when it isn't. This
mirrors HA's own rule exactly (`homeassistant/helpers/template/extensions/
areas.py`, `AreaExtension.area_name`/`area_entities`, verified against running
HA 2026.7.2 source): placing the DEVICE in a room is the normal HA pattern,
entity-level area assignment is the exception, so reading only the entity's
own `area_id` (as every call site here used to) makes most real entities in
a device-centric area invisible to `--area` filtering, blank in `area:`
output, and absent from area-based relation-finding.

LABELS do **not** follow the same rule, even though they look like they
should. Confirmed against the same HA source
(`homeassistant/helpers/template/extensions/labels.py`): `label_entities()`
resolves via `entity_registry.async_entries_for_label` with no device (or
area) expansion at all — a label attached only to a device is invisible to
`label_entities()`, even though `label_devices()` finds the device carrying
it. So `registryContext.labelNames` deliberately keeps reading only the
entity's own `labels` field; giving it the same device fallback as area
would make hactl disagree with HA itself.

This was four independent read sites making the same area mistake —
`registryContext.areaName` (label.go; shared by `ent ls`, `ent show`,
`auto ls`, `script ls`), `findAreaNeighbors` (ent.go's `ent related`, which
read `entity.area_id` inline and bypassed the shared helper entirely), and
`registryEntityAreaName` (device.go's `device show` entity table, a separate
hand-rolled copy of the same missing fallback) — plus `filterEntitiesByArea`,
which inherits the fix for free by calling `registryContext.areaName`.

**One implementation (R15, D-392).** The rule is computed in exactly one
place: `registry.Index.EffectiveAreaID` (`internal/registry`), the index over
haapi's registry rows that `ent`/`device`/`label` (internal/cmd's
`registryContext`), the enforcement's `where:` answerer and registry-reach
check (`internal/policy/enforce`) and policy lint (`internal/policy`) all read.
Before it there were five hand-written copies — they agreed on every edge case
(`TestEffectiveAreaEdgeCases` is that table), and nothing tied them together.
The `effectivearea` surface (`dev/surfaces/effectivearea.manifest`,
`TestEffectiveAreaSurfaceIsClosed`) finds every function that reads both an
entity row's and a device row's area; outside `internal/registry` such a
function cannot be `proven:` — it calls the index, or it is exempted with what
else it computes (an area delete clearing each row's own field, a deliberate
superset). What to SHOW for an area id the area registry does not hold stays
per command: the CLI's tables print the id, the policy answers carry no name.

Two lower-severity read-surface defects surfaced by the same investigation
and fixed alongside it, in the same files:

- `ent ls --label`/`device ls --label` used to disagree with their own
  existence pre-check (`labelExistsInRegistry` matched a label id/name
  exactly; the actual filter matched by substring on the entity's *joined*
  "name1, name2" display string — which could also false-positive across the
  ", " separator between two unrelated labels). Both now resolve to a
  `map[string]bool` of matching label ids via `matchingLabelIDs` (substring on
  id or name, per-label — not per joined string) and agree with each other;
  substring semantics are kept because docs/manual.md documents them for
  every `--label`-supporting command and `auto ls`/`script ls` (outside this
  fix's scope) already implement them that way.
- `device ls --pattern` lowercased both sides before matching while
  `ent ls --pattern` didn't — one command's filters disagreeing about case.
  It was first harmonised toward case-sensitivity (the outlier deleted, not
  the sibling fixed); D-2 (docs/decisions.md) has since decided the opposite
  pole, so every filter flag folds case (`matchPattern`), and
  `TestFilterFlagsAgreeOnCase` asserts that pole over every filter probe.
- `ent show --json` encoded only the raw `/api/states` struct, omitting
  `name`/`unit`/`area`/`labels`/`changed_by` even though the human table
  right below it computes and prints all five; `--json` now carries the same
  fields.
- `ent hist`/`ent anomalies`/`ent related` printed a human summary line
  ("`<id>: N points`" etc.) before the JSON table body even under `--json`,
  so piping their `--json` output through a strict decoder failed. All three
  (plus their non-numeric-entity fallback paths, `renderStateTimeline`/
  `renderStateAnomalies`/`renderStaleRefs`) now suppress that line when
  `flagJSON` is set.

- Enforced by: `internal/integration/oracle_inheritance_test.go`
  (`TestEntLsAreaMatchesOracleInheritance`,
  `TestEntLsLabelMatchesOracleInheritance`,
  `TestEntShowOverrideAreaViaDeviceEntities`, `TestEntShowInheritedAreaLine`,
  `TestEntRelatedAreaNeighborsUseInheritedArea`,
  `TestDeviceShowEntitiesShowInheritedArea`, `TestEntLsAreaNegativeControl`,
  `TestEntShowJSONIncludesTableFields`, `TestEntHistJSONParsesStrictly`,
  `TestEntAnomaliesJSONParsesStrictly`, `TestEntRelatedJSONParsesStrictly` —
  all against `oracleAreaEntities`/`oracleLabelEntities`/`oracleEntityArea`,
  HA's own `area_entities()`/`label_entities()`/`area_name()`, invariant H-9),
  `internal/cmd/ent_test.go` (`TestRegistryContext_AreaName_DeviceFallback`,
  `TestRegistryContext_AreaName_OwnAreaWinsOverDevice`,
  `TestRegistryContext_AreaName_NoDeviceStaysEmpty`,
  `TestRegistryContext_LabelNames_NoDeviceFallback`,
  `TestFilterEntitiesByArea_DeviceFallback`,
  `TestFindAreaNeighbors_UsesDeviceFallback`,
  `TestFilterEntitiesByLabel_MatchesPerLabelNotJoinedString`,
  `TestLabelExistsInRegistry_AgreesWithFilter`,
  `TestRunEntShow_JSON_IncludesTableFields`,
  `TestRunEntHist_JSON_NoHeaderLine`, `TestRunEntAnomalies_JSON_NoHeaderLine`,
  `TestRunEntRelated_JSON_NoHeaderLine`),
  `internal/cmd/device_test.go` (`TestDeviceMatchesPattern_IgnoresCase`,
  `TestDeviceMatchesPattern_MatchesEitherNameADeviceCarries`,
  `TestDeviceHasLabel_SubstringMatchesEnt`,
  `TestRegistryEntityAreaName_DeviceFallback`),
  `internal/registry/registry_test.go` (`TestEffectiveAreaEdgeCases`), and
  the one-implementation gate `dev/surfaces/effectivearea.manifest`
  (`TestEffectiveAreaSurfaceIsClosed`,
  `TestEffectiveAreaSurfaceGoesRedOnASecondCopy`)

## H-9 — Home Assistant's own identifier is the lookup key, and HA is the oracle

A resource is addressed by the identifier HA itself keys it under, never by one
derived from a different field that happens to look similar. Concretely:
automation **traces** are keyed by the automation's config `id:` (surfaced as
`attributes.id`), while the **logbook** is keyed by `entity_id` — HA derives
`entity_id` from the alias, so the two are independent strings. Using one where
the other belongs fails silently, because a map lookup on the wrong key returns
a zero value rather than an error.

This is not an edge case: HA's UI automation editor assigns a millisecond
timestamp as the config id and derives the entity_id from the alias, so the two
differ for essentially every UI-authored automation. `auto ls --failing`,
`auto ls`'s `errors`/`last_err`, `auto show`'s trace table, and every `trc:`
stable ID were all silently empty for those automations.

The testing half of the rule: for any read HA can answer itself, the expected
value is computed from HA at test time — `area_entities()`, `label_entities()`,
`trace/list`, `manifest/list`, `system_log/list` — never hardcoded and never
golden-filed. A hand-written expectation is written by whoever wrote the
implementation and repeats its modelling mistake; HA's own resolver cannot.
The fixture must also make identifiers *distinguishable* (config id never equal
to the slug of the alias) and must actually *exercise* them: the pre-existing
fixtures already contained divergent automation ids, but nothing ever fired
those automations, so no trace existed and the divergence was inert.

- Enforced by: `internal/cmd/auto_test.go` (`TestAutomationTraceKey`,
  `TestBuildAutoRows_ErrorsWhenConfigIDDiffers`),
  `internal/integration/oracle_identity_test.go`
  (`TestOracleFixtureIsDistinguishing`, `TestOracleFixtureIsExercised`,
  `TestAutoShowFindsTracesForDivergentConfigID`, `TestAutoLsFailingMatchesHA`,
  `TestAutoLsErrorCountsMatchHA`, `TestTraceShowResolvesByEntityIDForm`,
  `TestScriptTracesStillWork` as the no-split control),
  and the oracle harness in `internal/integration/oracle_test.go`

## H-10 — `--json` is a machine contract: it parses, it is complete, and it is never silently truncated

Every read command's `--json` output must (1) parse strictly as JSON with
nothing else on stdout, (2) never shrink because of `--top` — `--top` caps
rows in **text** tables only, and (3) never be preceded by a human header
line. All three were violated at once: `format.Table.visibleRows` applied
`--top` identically to JSON and text, so `hactl ent ls --json` silently
returned 10 of 179 entities as a bare array with no truncation marker —
`--stats` even reported it as comfortably under the token cap, so nothing
signalled the loss. Separately, seven read commands (`auto show`,
`script show`, `trace show`, `cc show`, `log show`, `version`, root
`--help`) never checked `flagJSON` at all and printed plain text with exit 0.
Root `--help` had a third, distinct failure mode: cobra's help writer went
through the same `--tokensmax` cap as normal output, so `hactl --help` was
cut off mid-word.

This matters most over MCP, where `--json` is the machine interface and a
silently-short or silently-ignored `--json` reads as a complete, valid
answer.

**A sweep that could only read part of the instance is truncated the same way.**
`ref validate` skipped every dashboard whose config would not fetch, at
`slog.Debug`, and then printed a clean bill of health — so a machine consumer
under `--exit-code` (a CI verdict) or `--json` (a parsed document) received a
certificate covering a tree hactl had never seen. Truncation by unavailability is
not distinguishable, to the consumer, from truncation by `--top`. D-7 fixes the
pole: an unreadable half makes `ref validate` refuse and certify nothing whenever
the answer goes to a machine, and state its scope in the report body when it goes
to a person; `--allow-partial` is the only way to obtain a partial answer, and
passing it is the acknowledgement.

The rule is per *source*, and stating it in terms of dashboards is how it was
first shipped one source short. `ref validate` reads four — the entity registry,
live states, config files, every dashboard — and the registry degraded the live
set at `slog.Warn` and reached no gate at all, so the fix for a silent dashboard
left a silent registry directly beneath it. What is now true of all four is that
each is recorded in one place, `validateScope`, and reaches the reader through
one function, `reportValidateScanScope`: that is the universal, and it is the one
the registry broke. The refusal on top of it is **three plus one**, deliberately.
Three sources — registry, config files, dashboards — share
`validateScanGateError`, which refuses only when `--exit-code` or `--json` makes
the answer unreadable by a human. Live states do not go through it: they refuse
unconditionally, in plain text too, from their own branch in `liveEntitySet`,
because the registry alone omits every state-only entity and is not a usable live
set at all — so the sentence that has to be printed is a different sentence, not
the shared one behind a posture flag. The two directions differ and both are
covered: an unread config file or dashboard hides references, risking a false
clean bill; a degraded live entity set reports entities that exist as dangling,
risking a false alarm. **A source added later joins `sweepScope` — that part
is not optional — and takes `validateScanGateError` unless it is unusable in kind
the way live states are, in which case it refuses where it is read and says why
there.**

Search commands (`ref scan`, `dash grep`, `grep`) answer "where is X?" rather than "is
the tree clean?", so they still answer over what they could read — but **where**
they say so is decided by the medium, not by the command's job (D-31). This
clause used to end "they warn and still answer, and their `--json` shape does not
change, because a scope note on stdout would break clause (1) for them", and that
is the door #34 walked through: with the companion timing out, `ref scan <id>
--json` returned three of twenty-four references at exit 0, and for an id whose
references are all in config files it returned `[]` — a verified negative for a
query that never ran, in the mode whose whole contract is clause (2). A `slog.Warn`
is not a report: it is invisible to every machine and to anyone whose
`HACTL_LOG_LEVEL` hides it. So the scope goes in the REPORT BODY in plain text,
and under `--json` — where the document is a bare array of rows and clause (1)
forbids a note beside it — the command REFUSES and prints nothing, the same
posture `ref validate` takes, with `--allow-partial` as the acknowledgement.
Clause (2) outranks answering: a caller can always ask for the partial answer,
and cannot ask a short one to tell them it is short.

The config half is a SOURCE, not a transport, and it can be short without
failing: the companion answers 200 and names in `skipped` every file its walk
could not read (a renamed `!include` target, a file the path guard refuses).
D-7 recorded that as a known limit "until hactl consumes the array"; it is
consumed now, on every consumer of the routes that report it — `ref scan`,
`grep`, `ref validate`, `ref replace` and `ent rename`'s reference count — because a 200
that skipped a file is the partial answer that looks complete.

Fix shape: `format.Table.visibleRows` now returns every row whenever
`opts.JSON` is set, full stop — `--top` has no code path into JSON output at
all, so no per-command opt-out can regress it. `hactl --help` (and every
path that renders cobra help — `-h`, a bare non-runnable command, the
built-in `help` subcommand) now goes through a wrapped `HelpFunc` that marks
the invocation as `helpRendered`, which `applyTokenPolicy` checks to skip
the cap without touching the `--json` exemption it already had. `version`
and `script show` gained a `flagJSON` branch each, encoded straight from a
struct (`versionInfo`, `scriptShowResult`) with nothing printed before it.

**The contract holds on the branch that WROTE, not only on the branch that
planned.** Every write in hactl is dry-run by default (H-2), and the preview
half of this law was closed one release earlier: no `--confirm`-gated command
may assemble a plan outside `dryRun()`, enforced by the `preview` surface. The
confirmed branch had no such rule and no such gate, so fourteen commands printed
their result as unconditional prose — `svc call --confirm --json` answered
`called script.turn_on` at exit 0 immediately after really firing the script,
and area/label/floor create and delete, tpl create and delete,
script/auto/helper create/delete/apply, dash create/save/delete/replace, ent
set-area/set-label, device set-area/set-label, rollback and `config delete` all
did the same. A caller that scripted the documented global flag received a JSON
parse error at the one moment it could no longer retry safely. The pole: **a
confirmed write renders through `done()`, `dryRunPlan`'s counterpart, so both
branches answer the machine and a caller tells a plan from a result by reading
`dry_run` rather than by remembering which flags it passed.** `config delete`
shows why "valid JSON" is not the rule on its own: it echoed HA's
`{"require_restart":false}`, which parses and still names neither what was done
nor whether it worked.

**A rendered wall clock is not a timestamp.** `format.Table` renders one set of
cells as text and as JSON, so every command that put `clock.Short`'s output in a
row also put it in its machine contract: `ent ls --json` answered
`"last_changed": "06:31"` for an entity whose wire value was
`2026-07-30T04:31:28.653662+00:00`, degrading to `"07-28 11:52"` — undatable —
for anything older than today, while `ent show --json` answered the full instant
for the same field. The pole: **JSON carries the full instant with its UTC
offset; the short form belongs to the text table.** The two audiences diverge in
exactly one place, `format.Table.SetMachine`, and the gate is written against
the SHAPE of the value rather than against a list of timestamp-ish field names —
`first_seen`/`last_seen` on the deduped log view is precisely the column a name
list forgets. Seven commands were affected; three of them no report had named.

**And neither is a rendered absence.** The same mechanism, the same table, one
column over: `dashIfEmpty` puts `-` in a cell that stands for "no value" and
`yesNo` puts `yes`/`no` in a cell that stands for a bool, and both reached
`--json` verbatim. `config entries --json` reported `disabled_by: "-"` on 212 of
213 entries while `config show --json` reported `""` for the same field of the
same entry, so `if entry["disabled_by"]` — the obvious thing for a consumer to
write — answered "every entry is disabled" from one command and the truth from
its sibling; `options` was the string `"yes"` where a machine wanted `true`, and
`"no"` is non-empty, so a boolean read as true in both of its states. The pole
is the clock rule's: **a cell whose text form is a rendering declares its
machine value with `format.Table.SetMachine`.** The gate is clause (5) of the
`TestJSONContract` sweep and is written against the value's SHAPE, with one
per-field exemption that states its reason — `state` is HA's own payload, and an
input_select may honestly hold `yes`.

**And a gate against a rendering is only as wide as its vocabulary.** The
paragraph above was written when `yesNo` and `dashIfEmpty` were fixed, and
clause (5) was built from those two renderers' output — `-`, `yes`, `no`. It
says of itself that it checks "the SHAPE of the value ... a list of column names
is the enumeration that forgets whichever column is added next", and it was
right about columns and wrong about values: `strconv.FormatBool` renders `true`
and `false`, neither of which was in the list, so `dash ls --json` answered
`"admin": "false"` for two years past a gate built to catch precisely that
(finding #59). Three more sites — `ent ls` and `auto ls`'s `restored`, and one
more inside `config` — were in the same state, and no report named any of them.
The vocabulary now covers `strconv`'s pair too, and that is still the weaker
half: `boolCell` renders false as `""`, which no value check can ever
distinguish from a string that is honestly empty. The structural half is
`dev/surfaces/boolcell.manifest` — every place a bool becomes a table cell,
derived from the typed source and each one dispositioned — so a cell whose
wording nothing recognises is still a site nobody may leave silent.

**And neither is a rendered abbreviation.** The third instance of the same
mechanism, in the same table, and the widest: six functions in five files each
did their own `if len(msg) > 60 { msg = msg[:57] + "..." }` while ASSEMBLING the
row, so the value reached `format.Table` already cut and `--json`, `--full` and
`--tokensmax 0` were all downstream of a decision nothing could undo. `hactl log
--json --full --tokensmax 0` answered messages of exactly 60 characters for
entries whose real text was a multi-kilobyte Python traceback — 43 of the
reference instance's 54 — and `log show <id>` was the only way to read a message
hactl had received in full. The report named that one site. Of the five it did
not, two reached a machine: `ent ls --json` answered `"state":
"2026-07-31T03:13:..."` for 76 of 4486 entities while `ent show --json` answered
`"2026-08-01T03:33:44+00:00"` for the same field of the same entity, and `trace
show --json` carried the last forty characters of a step's error. The pole is
the clock rule's, one level up: **a column too wide to print declares its width
with `format.Table.SetWidth`, which only `renderText` consults** — so the cap is
a property of the column rather than a step in building the value, `--full`
lifts it because that is what the flag says it does, and there is one
implementation of "shorten a string" (`format.Clip`) rather than six.

Three things were wrong in those six lines and only one was reported. The cut
was a **length** test, so a message whose first line was under the budget passed
through untouched and put its newline in a table cell: the reference instance
printed 58 lines for 54 rows plus a header, three rows split, the continuation
carrying no columns at all — a row per line is what makes a table a table, and
every line-oriented consumer downstream depends on it. And the cut sliced
**bytes**, so a two-byte character straddling offset 57 was left in half; that
instance's messages are German, and the invalid UTF-8 survives into `--json`,
where the encoder writes U+FFFD. `format.Clip` counts runes and
`format.Table.displayRows` folds a cell onto one line, marking the fold.

**The same table, one column further: a value must be reported as the value it
was matched against.** `--component` matches the full dotted logger name and
`shortComponent` cut it to its last segment — for display, said its own comment,
except that a table cell IS the JSON value. `log --component template --json`
answered rows whose component read `config`, `state` and `trigger`, none of
which contains the filter term, while their real names were
`homeassistant.components.template.config` and two siblings; a caller could
neither audit the match nor grep the answer for their own filter, and `log show
--json` reported the full name for the same field of the same entry. The
machine value is the matched value (`SetMachine("component", …)`), the last
segment stays the reader's column.

**A number hactl re-emits is the number Home Assistant sent.** H-21 was reported
as a decode defect and fixed as one; the encode half shipped standing.
`encoding/json` decodes every JSON number into `float64` for a `map[string]any`
and marshals `float64(5000)` back as `5000`, so `ent show --json` re-emitted
HA's `"max": 5000.0` — a float by construction on every `number.*` entity — as a
bare integer, while `12.7` round-tripped untouched, which is why it survived a
release. The pole: **an attribute map decodes with `json.Number` and re-encodes
byte for byte**, a property of the type (`wireAttributes`) rather than of one
renderer, so every decode of an entity state has it and no second site has to
remember.

**Truncation is not the cap's business when the output is a document.**
`--tokensmax` chops at a byte boundary and appends a plain-English notice.
`--json` was exempt and documented as exempt; nothing else was, although
`dash show --raw` (its own help: "for LLM round-trip editing"), `--yaml`,
`--view`, the verbatim `cat` family, `config file`/`block` and `hactl completion
bash` all write documents. A 91 541-byte dashboard came back as 2 096 bytes of
invalid JSON at exit 0; `auto cat > backup.yaml` truncated inside a quoted
scalar, so the backup did not parse; `completion bash >
/etc/bash_completion.d/hactl`, the line that command's own `--help` prints,
produced a script `bash -n` rejects. The pole is the one `--json` already set:
**output whose contract is "this parses" is never capped — a caller narrows it
with filters — and a command declares itself a document with
`markStructuredOutput`.** Prose is still capped, which is the control the
exemption has to keep passing.

**Two flags naming one format is a question with no answer.** Clause (1) is why
`dash show x --raw --yaml` cannot be fixed by noting which flag won: under
`--json` a note on stdout breaks "it parses, with nothing else on stdout", and a
note on stderr is the same silence one stream over. So the combination is
refused — the only answer that also stays true when a fourth format arrives.
`--raw` beat `--yaml` beat `--json` by the order of three if-statements,
documented nowhere, and a caller who asked for YAML got compact JSON at exit 0
(finding #60). The set of format flags lives in one place
(`outputFormatFlagNames`), read by both the runtime check and the closure gate
over `dev/surfaces/outputformat.manifest`, so a command that grows a second way
to spell its output format is a site somebody has to disposition rather than a
new silent precedence rule.

**A failure under `--json` says what kind of failure it is (D-383).** Only a
policy refusal used to (`"error": "policy_denied"`, D-70): a mistyped flag, a
reference that names nothing, an instance that did not answer and a missing
companion were all exit 1 with prose on stderr and nothing on stdout, so a
caller that asked for structure had to parse English to choose between fixing
its command line, retrying and giving up. The exit code could not carry the
difference without breaking the callers that already match on 0/1/2, so a
command that fails under `--json` without having printed its answer prints one
object, `{"ok": false, "error": "<class>", "message"}`, with the class read off
the error's type (`errorClass`; a policy refusal keeps its own class name) and
the classes listed in one manual table held to the code. It is additive and it
never adds a second document: a verdict report or a policy refusal's envelope
already on stdout stays the only one, and the exit code carries the verdict.
"A refusal prints nothing on stdout" is now a text-mode statement; under
`--json` this object is all a refusal prints — never a verdict, never data. `--json` cannot reach some commands at all (D-385 (b)); there the root
refuses the flag with class `usage` rather than letting a document arrive under
a flag that promised JSON.

**(8) Every key a document prints is in the glossary, with one type (D-386).**
The vocabulary had no list, so one concept grew a spelling per family — an area
as `area` (its name), `area_id`, and `"Name (id)"` under `new_area`; labels a
comma-joined string of names in listings and an array of ids in `set-label`;
`who` beside `changed_by`; a count an int in one command and a string in the
next; a run count whose key changed with `--since`. A caller that learned a key
in one family read it wrong in the next, and nothing could say how many such
keys there were. The pole: the manual's `## JSON keys` holds a row per key and
type, and the gate reads what the commands **print** — every key of every
object at every depth of every document both sweeps produce — not a list kept
beside the code. A key printed with a type its rows do not carry is red: a key
never changes type, a new type gets a new key. The keys listed with two types
are counted (`homonyms: N`, equal to the live number), so a new homonym is a
visible edit rather than a drift. A retiring key travels with its replacement
in the same object for one release, so a caller reading the new key never meets
an object that lacks it. Containers whose keys are Home Assistant's are listed
as containers and not read key by key. The gate's reach is the sweeps' reach: a
key only an undriven branch prints is unproven, not unlisted.

**What a run warns about reaches the document (D-387).** A read had no
`warnings` key, so a degraded read — traces counted because the logbook did not
answer, a `--label` filter emptied because the registry did not — said so in a
log line a machine never reads, and over MCP on the server's stderr, which no
client shows the model. The route is structural rather than 53 hand edits:
every run collects what is logged at Warn or above, whatever the log level, and
the entry point that flushes stdout adds it to an object document as
`warnings`, after any a write already carries. An array document keeps its
shape — clause (1), and a key never changes type — and its warnings stay on
stderr; over MCP they go to the call's own stderr. A document that is Home
Assistant's own, passed through (`dash show`, `trace show --full`, `svc call
--return`), never gets them: a caller feeds it back, and a key hactl put there
would be written into the dashboard; its output is the same bytes whether the
run warned or not. What a document does not carry still reaches stderr, also
when the log level hid it. A run carries one entry per message and at most 20.

- Enforced by: `internal/format/format_test.go` (`TestRenderJSON_TopN` —
  inverted from asserting the truncation bug as correct to asserting `--top`
  has no effect on `--json`), `internal/cmd/json_contract_test.go`
  (`TestJSONContract`, which walks the live cobra command tree — so a newly
  added read command is covered automatically — and asserts all three
  properties on every non-mutating leaf that does not refuse `--json` (the
  classification is the command's own `hactl.json-inert` annotation, D-385), so
  a new leaf is either swept or refuses the flag, and — clause (4) — fails on any string value
  anywhere in any swept document shaped like `clock.Short`/`ShortSeconds`
  output; and — clause (6) — on any string value carrying
  `format.TruncationMarker`, with NO field exemption: `state` is exempt from
  clause (5) and is precisely where `ent ls` truncated, so inheriting that
  exemption would have left the check blind to the site it was written for;
  `TestRootHelp_NeverTokenTruncated`, `TestVersionJSON_Shape`,
  `TestScriptShowJSON_Shape`, `TestLogJSON_CarriesTheWholeMessage` as clause
  (6)'s positive half — a document that simply dropped the column satisfies the
  sweep — and `TestLogText_ComponentIsTheLastSegment` as its control, since a
  fix that showed the whole logger name to the reader too satisfies the
  positive half),
  `internal/format/format_test.go` (`TestSetWidth_JSONCarriesTheWholeValue`,
  `TestSetWidth_FullLiftsTheCap`, `TestSetWidth_ACellIsOneLine`,
  `TestSetWidth_TextCapsTheColumn` as the control that the cap did not become
  "nothing is capped", `TestClip_NeverCutsARuneInHalf` over every width),
  `internal/analyze/trace_test.go` (`TestStepOutcomeKeepsTheWholeError` — the
  condensed step keeps Home Assistant's whole error and `FormatCondensed`
  shortens it),
  `internal/livefire/log_honesty_test.go` (the two-profile sweep, against the
  reference instance as well as the rig: `TestSweepLogJSONCarriesTheWholeMessage`
  — which also fails when the longest message on the instance is too short to
  reach the cut, so the case cannot pass vacuously —
  `TestSweepLogTextIsOneRowPerLine`,
  `TestSweepLogJSONComponentIsWhatTheFilterMatched`,
  `TestSweepLogFamilyAgreesOnItsSchema`),
  `internal/cmd/boolcell_test.go` (`TestBooleanColumnsRenderAsJSONBooleans` —
  every bool column across five commands, each asserted true AND false so a
  constant column cannot satisfy it) with
  `internal/cmd/surface_boolcell_test.go` (`TestBoolCellSurfaceIsClosed`) as its
  closure half,
  `internal/cmd/surface_outputformat_test.go`
  (`TestOutputFormatSurfaceIsClosed`, `TestDashShowRefusesConflictingOutputFormats`),
  `internal/cmd/errclass_test.go` (`TestJSONFailureCarriesAMachineClass` over
  the real entry point, with a text-mode failure and `--json=false` as its
  controls; `TestErrorClassOfEachKind`, which also fails for a class nothing
  produces; `TestErrorClassTableMatchesTheCode` and
  `TestExitCodeTableMatchesTheCode`, which hold the manual's `## Exit codes`
  tables to every `ExitCode()` literal in the module),
  `internal/cmd/json_confirm_contract_test.go` (`TestJSONConfirmContract` — the
  write half: every `--confirm`-gated command the fixture can answer is driven
  through BOTH branches and must report `dry_run`, `action` and `ok`; a write in
  the tree that is neither driven nor recorded with a reason fails by name),
  `internal/cmd/json_glossary_test.go` (clause (8): `assertKeysInGlossary`,
  called by both `TestJSONContract` and `TestJSONConfirmContract` on every
  document they print; `TestJSONGlossaryIsWellFormed`, which also holds the
  homonym count to the rows; `TestDeprecatedJSONKeysTravelWithTheirReplacement`),
  `internal/cmd/runwarn_test.go` (D-387: `TestReadJSONObjectCarriesTheRunsWarnings`
  over the real entry point, `TestReadJSONArrayKeepsItsShapeWhenWarned` as its
  control, `TestWarningsAreCollectedWhateverTheLogLevel`,
  `TestWriteResultWarningsAndRunWarningsMerge`, `TestMCPCallCarriesTheRunsWarnings`,
  `TestWarningsLeftOutOfADocumentStillReachStderr`, `TestRunWarningsAreBounded`,
  `TestMCPServerRunCollectsNothingBetweenCalls`; `runwarn_passthrough_test.go`:
  `TestPassthroughDocumentsNeverCarryRunWarnings`, a forced Warn against a calm
  run, byte for byte),
  `internal/cmd/json_timestamp_test.go` (the positive half of clause (4):
  `TestEntLsJSON_TimestampIsTheInstantHASent`,
  `TestEntHistJSON_TimestampIsTheInstantHASent`,
  `TestLogJSON_TimestampCarriesAZone`, `TestLogShowJSON_TimestampCarriesAZone`,
  `TestTraceShowJSON_StepTimeCarriesAZone`, plus
  `TestEntShowJSON_WholeFloatAttributeStaysAFloat`, which asserts on the BYTES
  because Go decodes `5000` and `5000.0` to one value),
  `internal/integration/json_wireform_oracle_test.go`
  (`TestOracleEntShowJSONPreservesWireNumberForm` — the same claim against a
  live HA, since a stub answering `5000.0` proves hactl preserves what it is
  handed and not that HA hands it over; `TestOracleEntShowJSONNumberDomains`
  records how wide that oracle is),
  `internal/cmd/tokencap_document_test.go`
  (`TestDocumentOutputIsNeverTokenCapped`,
  `TestCompletionScriptIsNeverTokenCapped`, `TestProseOutputIsStillTokenCapped`
  as the control that the exemption did not become "nothing is capped", and
  `TestVerbatimLeavesAreDispositionedForTheTokenCap` as the closure clause over
  the tree-derived verbatim set),
  `internal/cmd/ref_test.go`
  (`TestRunRefValidate_UnscannableDashboardRefusesUnlessAllowPartial` — the
  unavailability half, watched red against a scanner that swallows the failure;
  `TestRunRefValidate_AutoGeneratedDefaultIsNotAPartialSweep` as the
  cry-wolf control, since a dashboard HA holds no config for has no references
  to miss; `TestRunRefScan_UnscannableDashboardStillAnswers` as the
  search-command control),
  `internal/cmd/ref_partial_test.go` (the search half, D-31:
  `TestRunRefScan_PartialRefusesUnderJSONUnlessAllowPartial` — a bare array
  cannot carry the caveat, so it refuses and `--allow-partial` is the
  acknowledgement; `TestRunRefScan_AnUnreadConfigHalfIsStatedInTheBody` as the
  plain-text half; `TestRunRefScan_APartialScanNeverClaimsNotReferenced`, which
  is the sharpest form — the empty answer used to be a verified negative for a
  query that never ran; `TestRunDashGrep_PartialIsStatedAndRefusesUnderJSON` as
  the sibling site; and the `skipped`-array half on all four consumers:
  `TestRunRefScan_SkippedConfigFilesMakeTheAnswerPartial`,
  `TestRunRefValidate_SkippedConfigFilesTakeTheGate`,
  `TestRefReplaceRefusesWhenTheCompanionSkippedAFile`,
  `TestEntRenameRefusesWhenTheConfigHalfSkippedAFile`),
  `internal/livefire/ref_family_test.go` (the two-profile sweep:
  `TestSweepAPartialScanSaysSoOrRefuses` and
  `TestSweepAScanThatSkippedFilesIsPartialToo`, both producing the condition
  from a stub companion beside the profile's real HA rather than waiting for
  one)
- Quantified by: `internal/surfaceaudit` (`TestResultSurfaceIsClosed` — the set
  of confirmed-write result renderings is derived from the source, mirroring
  `TestPreviewSurfaceIsClosed` one branch over, and is empty by design;
  `TestResultExtractorFlagsProseOnConfirm` feeds it a known-bad function so an
  extractor that stopped matching cannot pass while proving nothing;
  `TestTruncationSurfaceIsClosed` over `dev/surfaces/truncation.manifest` — the
  set is every `<something> + <ellipsis>` in the source, so a seventh site
  written from memory is red the day it appears. It is the surface finding #14
  needed: the report named one of six, and nothing in the tree could have said
  how many there were;
  `TestPartialScopeSurfaceIsClosed` over `dev/surfaces/partialscope.manifest` —
  the set is derived in two passes from the code that PRODUCES partial answers
  (every internal/cmd function returning a scope type, every companion route
  whose response declares a `Skipped` field), so a command that starts reading
  one of those sources is red until somebody says what it does about a short
  read. This paragraph had been written twice over a set that lived in prose,
  and was one source short both times)

## H-11 — hactl never invents an identifier, and every count it reports reconciles with the count its source reported

A listing command's rows must be a subset of what its source system can
independently confirm, and a count column must sum to the same total the
source itself reports — never a proxy for either (a truncated string that
happens to match sometimes, a record count standing in for an occurrence
count, a shared ID-registry lookup that ignores which namespace minted it).

Four read-surface commands violated this the same way — silently, because
each substituted something *plausible* for the real signal:

- `log --component` / `cc logs <name>` filtered on a logger name truncated to
  its last dot-segment (`systemLogToEntries`), so `--component automation`
  matched zero of HA's own `homeassistant.components.automation.*` entries.
  The full logger name is now kept for matching; only the rendered table
  column shortens it for display (`shortComponent`).
- `log --unique` counted how many records `DeduplicateLogs` merged into a
  group instead of summing each record's own HA-reported `count` — HA's
  `system_log/list` already pre-aggregates, so a message HA reports with
  `count=3` showed as `1`, and the "sorted by count" promise put the
  genuinely-repeating failures at the bottom.
- `ent who` / `changes` attributed a change to the propagated
  `context_user_id` even when the logbook entry also carried a specific
  `context_event_type` (`automation_triggered`/`script_started`) or
  `context_name` (a device). HA propagates the *originating* human's user id
  down the whole causal chain, so the proximate cause must win — `triggerLabel`
  now checks automation/script/device before falling back to the user id.
- `cc ls` / `cc show` treated any `update.*` entity carrying `title` +
  `installed_version` as a custom component with no `is_built_in` check, so a
  built-in integration's own update entities (e.g. `demo`) were reported as
  custom. `manifest/list`'s `is_built_in` is now the sole source that can
  nominate a domain; an `update.*` entity can only enrich a domain manifest/
  list already confirmed non-built-in, never add one.
- `cc show`'s `entities: N` counted only the registry rows HA also holds a
  state for, and said nothing about the rest. The filter was documented as
  removing stale rows for removed devices; measured against a real instance it
  removes nothing but DISABLED entities — 243 of `homematicip_local`'s 402, 56
  of `dwd_weather`'s 75, and across all 5524 registry rows there not one row
  without a live state for any other reason. A caller checking the number
  against the registry saw 159 where HA says 402, with nothing naming the
  difference. `entity_count`, `disabled_count` and `registry_count` are
  reported together now, and a row in neither list is still in the total —
  so a genuinely stale row, the case the filter claimed to handle, shows up as
  the three numbers failing to add up rather than as a silent subtraction.

**Two summaries of ONE run are two counts that have to reconcile.** The clause
above is about a count and its source; this is the same clause with both numbers
inside hactl. `ref validate` ends its report with "429 dangling reference(s) to
318 entity(ies)" — two measurements, explicitly distinguished — while
`--exit-code`'s one-line verdict said "318 dangling reference(s) found",
constructed as `&danglingRefsError{len(uniq)}`, the deduplicated ENTITY count.
The number was right and the noun was the other measurement's, so a CI log and a
report of the same instance disagreed about what was counted. Both now render
through one `danglingSummary(refs, entities)`, which is the general shape: a
label that names what was counted cannot be kept in step with a second copy of
the sentence, only with the same one. Its full harm was invisible until D-33 —
under `--exit-code` the report was discarded by the entry point, so the
mislabeled line was the entire answer.

A fifth command fabricated *fields*, not rows: `log show` resolved any ID
`pkg/ids.Registry` recognized regardless of prefix, so a `trc:` or `anom:` ID
(the latter's key shape — `entity_id|type|start_time` — coincidentally matches
a log key's own pipe-delimited 3-part shape) would resolve and print an
unrelated record's fields as if they were this entry's
timestamp/component/message. `log show` now rejects any ID without a `log:`
prefix before resolving, mirroring the same check `trace.go`'s
`resolveTraceID` already did for `trc:`.

The `anom:` namespace itself no longer exists. `ent anomalies` minted those
ids into `cache/ids.json` and printed them in an `id` column while no command
accepted one — an identifier without a consumer is a fabricated address, this
invariant's class in its purest form — so the minting was deleted rather than
given a consumer (D69; D-5 in `docs/decisions.md`), and a standing gate pins
both anomaly renderers, both output formats and the id-registry file, so
re-minting can only arrive in the same PR as its consumer. `log show`'s
prefix check stays load-bearing regardless: `cache/ids.json` persists across
upgrades, so a registry written by an older hactl can still hold `anom:`
entries, and `Resolve` accepts any prefix.

- Enforced by: `internal/analyze/logdedup_test.go`
  (`TestDeduplicateLogs_SumsPreAggregatedCounts`,
  `TestDeduplicateLogs_ZeroCountTreatedAsOne`,
  `TestParseLogLines_CountDefaultsToOne`),
  `internal/cmd/pure_test.go` (`TestSystemLogToEntries_Basic`,
  `TestSystemLogToEntries_CountDefaultsToOneWhenHAOmitsIt`,
  `TestShortComponent`),
  `internal/cmd/whoresolve_test.go` (`TestTriggerLabel` precedence cases),
  `internal/cmd/ws_cmd_test.go` (`TestRunCCLs_ExcludesBuiltInUpdateEntities`,
  `TestRunCCShow_RejectsBuiltInDomain`, `TestRunLogShow_RejectsForeignNamespace`,
  `TestRunLogShow_JSON`, `TestRunCCShow_JSON`,
  `TestRunCCShow_ReconcilesWithTheRegistry`,
  `TestRunCCShow_StaleRegistryRowIsVisibleNotSubtracted`),
  `internal/cmd/ent_anomalies_id_test.go` (`TestEntAnomaliesMintsNoIdentifier`
  — the D-5 standing gate, watched red against the re-introduced minting),
  `internal/integration/oracle_diagnostics_test.go` (all tests, checked
  against HA's own `system_log/list`, `manifest/list`, and logbook —
  invariant H-9),
  `internal/cmd/ref_partial_test.go`
  (`TestDanglingSummaryIsOneSentenceInBothPlaces` — the two-summaries clause,
  over a fixture of three references to two entities, because a count that
  divides evenly hides which of the two a label names) and
  `internal/livefire/ref_family_test.go`
  (`TestSweepRefValidateExitCodeAnswersOnStdout` — the same reconciliation
  against whatever the profile actually holds, plus the report reaching stdout
  at all)

## H-12 — A write is proven by reading it back from Home Assistant

Every write family is gated the way H-4 gates automations, generalised: read
the current state **from HA directly**, write via hactl with `--confirm`, read
back **from HA directly**, and compare the whole document — not just the field
the renderer happens to show. At least one assertion is on a field the command
never mentioned, as an independent witness that the whole document was written
and nothing else moved. The dry run is asserted to change nothing, and the
restore is asserted too.

Reading back through hactl does not count: then hactl both writes and verifies,
and a shared modelling mistake agrees with itself. `dash show --raw` reads
faithfully today, but a test built on it proves the pair consistent, not the
write correct.

`docs/testing.md` recorded the gap this closes: `dash save` "can each be
replaced with a stub without any test failing". Deleting the
`DashboardConfigSave` call from `runDashSave` — the exact stub named — now
fails `TestDashCreateSaveDeleteRoundTrip` at the read-back. Discarding the
registry write in `runEntSetLabel` fails `TestEntSetLabelRoundTrip`
("labels are [], want write_rt_a among them"), and a write that additionally
sets a field it was never asked to set (`name`) fails the witness comparison
even though the field it *was* asked to set is correct.

Two commands writing the same registry must also agree on the same input.
`ent set-label` planned a write for an entity that is not in the entity
registry — printing a confident "would set entity labels" plan at exit 0 —
while `ent set-area` resolved the entity first and failed. Under the manual's
stop-at-the-first-miss rule that turns a typo into a successful plan. The dry
run must fail exactly where the confirmed run would, so `set-label` now
resolves the entity first, like `set-area` always did.

**A delete leaves nothing behind.** HA keeps the entity registry entry of
anything that ever had a unique_id, so removing a definition from YAML leaves
the entity listed with `state: unavailable` and `restored: true` — a ghost
`ent ls` still shows, which silently re-adopts the id if the same unique_id
comes back. `auto delete` always cleaned this up; `script delete` and
`tpl delete` did not, so the same operation left a different amount of debris
depending on the family. All three now share `removeOrphanedEntity`.

**A write claims nothing HA did not confirm.** The companion reports whether
HA reloaded, and `tpl create`/`script create` decoded no such field, so both
printed "created …" for a definition HA may never have read. The live case:
`tpl create` writes `template.yaml` even when no `template:` key !include's
it, and the entity never appears. Both now warn when HA confirms no reload —
the same gate `auto create` and `helper create` already had (issue #40).

Write tests mutate registry state that read tests assert on, so they run
against their own HA instance (`getWriteHA`), which — like every lazily
started instance — must have a matching teardown line in
`internal/integration/main_test.go`. The companion tier's own rig had a
matching gap: HA's onboarding config !include's automations, scripts and
scenes and nothing else, so the seeded `template.yaml` was never loaded and no
`tpl` write could be proven against HA at all. `seedConfigFiles` now wires
`template:` in and restarts HA through its own `homeassistant.restart`
service — not `docker compose restart`, which re-allocates the ephemeral host
port and leaves every captured URL pointing at a dead socket.

**The config-flow family is proven end to end, not echoed.** `config
flow-start`/`flow-step`/`options`/`delete --confirm` create and remove real
config entries, but the confirmed path only echoes HA's flow response and
`delete` prints "deleted config entry" the moment the call returns nil — so an
assertion on hactl's output holds whether or not anything reached HA. This was
the last pre-H-4 stubbable mutation surface (W7): the round-trip drives
flow-start → flow-step → create_entry for a flow-capable domain (`met_eireann`,
whose single `user` step is Required-with-default so `--data {}` completes with
no network access and no credentials), reads the created entry back from HA's
own `config_entries` list, asserts its witnessed title/state, then `config
delete --confirm` and asserts the entry is gone from that list. The options flow
is proven the same way against the default `met` entry: a new `elevation` is
submitted through `config flow-start --options --confirm` + `flow-step --options --confirm`,
then read straight back from a fresh options flow's HA-seeded form default.
Stubbing `StartConfigFlowOnce`/`StepFlow`/`DeleteConfigEntry`/`StartOptionsFlow`
to canned success fails these at the read-back.

**A write that Home Assistant reports as FAILED claims nothing either.** The
clause above is one direction of the rule and it shipped without the other. On a
url_path long enough that `.storage/lovelace.<id>` passes the filesystem's
255-byte filename limit, HA removes the dashboard from its collection and *then*
fails unlinking the file — from a listener that runs after the removal — so the
websocket answers `Unknown error` about an object that is already gone
(`OSError: [Errno 36]`, traceback captured on the reference instance
2026-07-31). `dash delete --confirm` reported that as a plain failure at exit 1,
which tells a caller the dashboard still exists; a retry then fails with "not
found", and a script gating on the exit code takes the wrong branch either way.
Whether the object changed is a question the error does not answer, and the only
thing that answers it is a read-back: `runDashDelete` re-resolves the url_path
before it decides what to say, reports the delete as done when it is gone, and
carries HA's own error into `warnings` so the failure is not swallowed on the
way. The general rule is that a confirmed write's *outcome* is a fact about the
instance, not about the last call's return value — and that fact is free to
disagree with it in either direction.

**A flow preview resolves the domain the way the confirmed run does.** `config
flow-start`'s dry run validated the domain against `manifest/list` — the
integrations HA has *loaded* — so every not-yet-configured integration (the very
thing you start a flow for) was refused as "no loaded integration" while a
confirmed flow-start lazily loaded it and succeeded. The dry run failed exactly
where the confirmed run worked, the inverse of the H-2 contract, and it broke
the command's whole purpose. It now resolves against HA's `flow_handlers` list
(the authority on what `StartConfigFlow` accepts), so preview and confirm agree.

- Enforced by: `internal/companiontest/auto_write_e2e_test.go`
  (`TestE2EAutoApplyWritesOnlyItsOwnEntryCLI`, the original H-4 case, now
  reading automations.yaml back as bytes),
  `internal/integration/write_entity_test.go` (`TestEntSetLabelRoundTrip`
  incl. merge-not-replace and label-deletion detachment,
  `TestEntSetAreaRoundTrip` incl. resolution by name and HA's own
  `area_entities()` as the oracle,
  `TestEntSetLabelAndSetAreaAgreeOnUnknownEntity`),
  `internal/integration/write_dash_test.go`
  (`TestDashCreateSaveDeleteRoundTrip`, `TestDashReplaceRoundTrip`),
  `internal/integration/write_flow_test.go`
  (`TestConfigFlowCreateDeleteRoundTrip`, `TestConfigOptionsRoundTrip`),
  `internal/integration/flow_test.go`
  (`TestConfigFlowStartDryRunPreviewsUnloadedDomain`,
  `TestConfigFlowStartRejectsUnknownDomain`),
  `internal/cmd/ws_cmd_test.go`
  (`TestRunConfigFlowStart_DryRunResolvesViaFlowHandlers`),
  `internal/haapi/client_test.go` (`TestConfigFlowHandlers`) —
  `make test-int`; and the companion-backed families in
  `internal/companiontest/write_config_test.go`
  (`TestE2EScriptWriteRoundTripCLI`, `TestE2ETplWriteRoundTripCLI`,
  `TestE2EHelperWriteRoundTripCLI`) — `make test-companion`
- Quantified by: `internal/cmd/surface_writeback_test.go`
  (`TestWriteBackSurfaceIsClosed`, `make test-surface`) — the set of write
  commands is derived from the live cobra tree (every `--confirm` flag, the same
  walk H-2's gate uses, because H-2 makes `--confirm` the definition of a
  mutating command), and `dev/surfaces/writeback.manifest` dispositions every one
  of them as proven by a read-back from HA, exempt because HA holds no record to
  read, or recorded as debt. The citation list above is what this replaces — it
  names the families somebody wrote a round-trip test for, which is where its
  scope came from, so `dash save` could sit stubbable through a release and the
  `area`/`floor`/`label` writes can still be checked by reading them back through
  `hactl … ls` without leaving a trace anywhere. A write family added tomorrow is
  now unclassified, and unclassified is red.

## H-13 — A contract is field-level: every decoded field is documented, and every documented field is decoded

Path-and-method presence is not a contract. For the companion seam, the
contract holds in both directions: every `json:` tag on a Go response struct in
`internal/companion` maps to a property the vendored spec
(`testdata/companion-v1.yaml`) documents, and every response property the spec
documents is decoded by the corresponding struct or carries an explicit,
justified `decodeIgnore` entry. Both sweeps derive from one table —
`companion.Endpoints`, which pairs each (method, path) with its decode target —
so a new client call is covered automatically and a new spec path with no entry
fails loudly.

This exists because a path-only contract cannot see a field. HA's companion
grew a `reloaded` flag; the Go create structs decoded no such field, so
`tpl create`/`script create` printed "created …" for a definition HA never
reloaded (D45). The same class hid `IntegrationManifest` decoding 4 of N
manifest fields (D68). A `(method, path)` presence check — which is all
`TestClientEndpointsInSpec`/`TestSpecPathCountMatchesClient` do — passes through
every one of these: the route is unchanged, only the body drifted, and a
wrong-shape body decodes to a zero value, not an error.

The field sweep surfaced exactly this drift on `main` and it was closed by
decoding, not ignore-listing: `reloaded`/`diff` on the shared write/delete
acknowledgement (`ConfigDeleteResponse`), `validated` on the file-write
response, and the `trigger` flag on the template list/get responses were all
documented in the spec yet decoded by no struct. The `decodeIgnore` list is
empty by design — a growing ignore list would re-hide the class it exists to
expose.

- Enforced by: `internal/companion/contract_conformance_test.go`
  (`TestGoStructTagsAreDocumented` — every Go tag is documented;
  `TestSpecResponseFieldsAreDecoded` — every documented field is decoded;
  `TestEndpointsCoverSpecPaths` — the table covers the spec both ways) —
  `make test` (unit tier, no Docker). The `(method, path)` half stays in
  `internal/companiontest/contract_test.go`, now derived from the same
  `companion.Endpoints` table.

## H-14 — A record that decoded without its identity is spelled UNPARSED, never rendered as an answer

A wrong-shape JSON payload does not produce an error in Go. It produces a zero
value, and a renderer prints a zero value as a plausible answer. Every wire
record hactl decodes therefore declares its *identity* — the field or fields
without which the record cannot be a real answer, an entity with no
`entity_id`, a manifest with no `domain` — and every decode site calls
`degeneracy.Check`. A record that arrives without its identity has that field
overwritten with the literal `UNPARSED` and fails its command, naming the wire
source. Both the poisoned value and the error text carry the marker, so the
text renderer, the `--json` renderer and the error path are covered by one
string.

The converse is half the invariant: a record whose zero value is a *legitimate*
answer must NOT declare an identity. A dashboard with no views is a real empty
dashboard; a `restored` ghost automation really has no attributes; an
automation with no `id:` is legal Home Assistant and the companion reports it
with an empty id. Poisoning those makes the suite cry wolf on correct
behaviour, and a gate that fires on correct behaviour gets deleted by the next
person who trips it. Both of those cry-wolf identities were in the first draft
of this invariant and were removed only after reading the companion routes that
emit the field.

That converse binds per FIELD, not only per struct, and for a year nothing
enforced it there. `state` was an identity field on five structs on the
strength of one comment — "HA rejects an empty state string ... so a blank one
means the payload, not the entity, is empty" — which was authored from hactl's
model of Home Assistant rather than probed against one, and is false. Home
Assistant served 62 of 407 history records with `"state": ""`, the key present
on every record, so `ent hist` and `ent anomalies` exited 1 with empty stdout
on a real entity: the cry-wolf failure this invariant already forbade, reached
through a field rather than a struct (finding #38). The struct-level sweep
stayed green throughout, and correctly — it asks whether a struct is
*classified*, never whether a classification is *sound*.

The check compares a decoded value against Go's zero value; `encoding/json`
gives an absent key and a present-but-empty one the same zero value, so it
cannot distinguish "the wire never sent this" from "the wire sent it empty".
Every identity field therefore rests on a premise — that empty is not a value
this wire can carry — and that premise is now written down per field, with its
grounds, in `identityFieldEvidence`. A field whose premise nobody has probed
says so rather than carrying an invented justification, and the count of those
may only fall: fabricating a plausible reason there would reproduce the exact
failure the ledger exists to prevent, one layer up. The error text was corrected
in the same change — it said a record "carries no" the field, which is a claim
about the wire that a value comparison cannot make.

This generalises H-7. `trace/get` decoded every automation run into an all-zero
struct because hactl read the wrong wire tags, and `overallResult` rendered
every run as `PASS` for months while sitting at 100% statement coverage (D1).
The fix at the time — render `UNPARSED`, and have every `runHactl*` helper grep
for it — turned integration tests that assert nothing about their output into
detectors for the class, but it only ever matched the marker
`analyze.FormatCondensed` emitted. Entity, registry, manifest, config-entry,
flow and every companion decode stayed exposed to the identical mechanism.
`analyze.UnparsedMarker` is now defined as `degeneracy.Marker`, so there is one
token and one scan.

- Classification enforced by: `internal/degeneracy/sweep_test.go`
  (`TestSweep_EveryWireStructIsClassified` — every json-tagged struct in
  `internal/{haapi,companion,cmd,analyze}` either declares an `Identity` or is
  listed in `unidentifiedWireStructs` with the reason its zero value is a
  legitimate answer; `TestSweep_EveryDecodeSiteIsChecked` — every
  `json.Unmarshal` in those packages sits in a function that also calls
  `degeneracy.Check`, or is listed in `uncheckedDecodeSites` with a reason).
- Soundness enforced by: `internal/degeneracy/sweep_test.go`
  (`TestSweep_EveryIdentityFieldStatesItsGrounds` — every field name declared
  inside any `Identity` method carries a row in `identityFieldEvidence` saying
  why empty cannot be a legitimate answer there, and a row whose field no longer
  exists fails too; `TestSweep_UnprobedIdentityFieldsOnlyShrink` — the number of
  fields whose premise is unprobed is a ratchet that may only fall).
  Both tables are derived from the source and fail on a *stale* entry as well as
  a missing one, so the classification cannot rot silently and an anonymous
  decode target — which can never declare an identity — cannot ship unnoticed.
- Semantics pinned by: `internal/degeneracy/check_test.go`
  (`TestCheck_PoisonsMissingIdentityAndErrors`,
  `TestCheck_EmptyAndNilAreLegitimateAnswers`,
  `TestCheck_ConditionalIdentityOnlyAppliesWhenItClaimsFailure`,
  `TestCheck_ReachesRecordsThroughSlicesMapsAndPointers`,
  `TestCheck_DetectsThroughANonPointerValue`,
  `TestCheck_TerminatesOnASelfReferentialType`).
- Scanned in every test that runs a command by
  `internal/integration/degeneracy_test.go` (`assertNoDegenerateOutput`, called
  by all four `runHactl*` helpers on stdout *and* on the returned error) and by
  `internal/companiontest/degeneracy_test.go` (`assertNoDegenerateE2EOutput`,
  called by `runHactlE2E`). The predicates are proved against real
  `degeneracy.Check` output rather than a hand-typed token
  (`TestLooksDegenerate_FlagsPoisonedDecode`,
  `TestLooksDegenerateE2E_FlagsPoisonedDecode`), and against legitimate empty
  output for the no-false-positive half.
- Marker/renderer lockstep for the trace half stays with H-7
  (`internal/analyze/trace_unparsed_test.go:TestUnparsedMarkerMatchesRendering`).
- Tier: `make test` for the sweeps and the semantics; `make test-int`,
  `make test-companion` and `make test-int-discovery` for the scans, which are
  the only tiers where a real server produces the payload.

Scope, stated honestly. All 56 identity-declaring records were mutation-swept
(each identity tag renamed to a name the wire never sends; see
`audits-2026-07-25/t6-report.md` for the table). 51 of 56 are detected by the
unit tier. The remaining five — `SystemLogEntry`, `FlowResult`, `SchemaField`,
`addonEntry`, `addonInfo` — have no hand-written JSON fixture, so the unit tier
is *structurally* blind to a tag rename there: a fixture built by marshalling
the same Go struct moves with the mutation and round-trips unchanged. Those
five are arbitrated by a real-wire tier instead. Note also that for ten
companion records the unit-tier detection comes from H-13's static
struct↔spec sweep rather than from this poison; H-13 and H-14 cover the
companion seam together, and only H-13 can see a drift that never reaches a
decode.
## H-15 — A detector is proven against history containing what it looks for, never against an empty answer

`ent anomalies` and long-window `ent hist` are only meaningful over a span long
enough to contain the behaviour they report. Every test of them must therefore
run against recorded history that is **known in advance to contain** a gap, a
stuck run and a spike, and must run against a well-behaved control entity that
contains none of the three. An empty result is a valid answer only about the
control, and only when the size of the series it is empty about has been read
back from Home Assistant in the same test.

This exists because the opposite was true for the entire life of the commands.
The only coverage `ent anomalies` had was `TestEntAnomaliesJSONParsesStrictly`,
which accepted `[]` as success — so a detector that found nothing and a detector
that was broken produced the same green (mechanisms M1 and M3 in one assertion).
The cause was fixture-shaped rather than lazy: HA has no API that can write
past-dated history, a freshly booted test container holds minutes of it, and no
gap, stuck run or spike can exist inside minutes. Nothing could be asserted, so
nothing was.

`hatest.Instance.Backfill` removes the excuse. It stops the container, writes the
rows HA's own recorder would have written straight into `home-assistant_v2.db`,
and restarts it, so the history is authored by the test and served by HA through
its ordinary APIs. Three properties keep that rig from becoming a
fixture-fiction generator, and each is enforced rather than documented:

- **It refuses to write into a recorder schema it was not verified against.**
  `supportedRecorderSchema` is a tripwire, not a formality: writing a stale row
  shape into a future HA would manufacture plausible-but-wrong history, which is
  the exact disease the harness treats. The image in use today reports schema 53.
- **Its rows are reconciled against HA, not against their author.** Every
  backfilled series is read back through HA's own history API over plain HTTP
  with hactl nowhere in the path, and the `last_changed_ts` convention that
  governs HA's significant-changes filter is pinned by writing twelve
  attributes-only updates and requiring HA to return exactly one.
- **The fixture is checked for still being distinguishing before the container
  starts.** A changed cadence or a value collision that silently removed the
  anomaly from the input fails loudly instead of turning the suite green for the
  wrong reason.

The anomaly expectations themselves are hand-stated, which is legitimate here for
one reason and only that reason: the input was authored by the test and HA has
confirmed it holds exactly that input. What is deliberately never used as an
expected value is anything computed by re-running hactl's own gap / stuck /
z-score logic over the series — that would confirm the detector against itself.
The `ent hist` expectations have no such licence and are computed from HA's raw
series at test time (count, min, max, mean, span).

- Enforced by: `internal/integration/backfill_test.go`, `TestRecorderBackfill` —
  `make test-int` (Docker tier); `internal/cmd/since_runs_test.go`
  (`TestRunsColumnNamesTheWindowItCounted`, over the default and three other
  windows); sweep case `TestSweepACountNamesTheWindowItCounted` (both
  profiles). Subtests: `rig_lands_in_has_own_history` (the
  rig writes what HA reads back, and HA's attribute-only filter still behaves as
  the row shape assumes), `anomalies_finds_injected_gap`,
  `anomalies_finds_injected_stuck_run`, `anomalies_finds_injected_spike` (each
  pins the anomaly's position and duration, not merely its presence),
  `anomalies_negative_control_is_quiet` (a detector that flags everything fails
  here), `hist_long_window_buckets` and `hist_long_window_drops_empty_buckets`
  (bucket averaging, and empty buckets omitted rather than rendered as a zero
  reading the recorder never held). The rig itself is
  `internal/hatest/recorder.go`.

## H-16 — An answer is a function of the instance, never of map iteration order

Two invocations of a read command against an unchanged Home Assistant MUST
produce byte-identical output. Where a command assembles its answer from several
sources — and especially where any of them walks a Go map — the assembled result
MUST be made canonical before rendering, by a comparator that is a **total**
order over everything that distinguishes two rows. Rendering MUST NOT be the
place ordering is decided.

`ent related` is the case that named the rule. It concatenates rows from four
sources: the companion's config/YAML scan, `findDeviceSiblings` and
`findAreaNeighbors` — both of which range over `registryContext.entityByID`, a
map whose iteration order the Go runtime randomises on purpose — and
`findGroupMemberships`. `format.Table` renders rows in slice order and re-sorts
nothing. Only `dedupeAndSortRelated` stands between a randomised walk and the
user's terminal, and it is load-bearing in a way that is easy to lose: it dedups
on the whole `relatedEntry` struct and then sorts on all three of its fields, so
no two surviving rows can compare equal and the unstable `sort.Slice` cannot
choose between them. Weaken the comparator to `entityID` alone — the obvious
"tidy-up" — and two device-siblings of the same entity start swapping places
between runs.

Nothing in the suite watched for this. Every content assertion on `ent related`
is a substring check that passes on any permutation, so a reordering was
invisible; and the one test that ran the command twice spent its second run
asserting a wall-clock ceiling (`cold <=10s`, `warm <=3s`) against a command that
has no cache, which measured process start-up and the machine's load and nothing
about the answer. Determinism is what repeating a command can actually prove.

The unit half of the enforcement is deliberate, not belt-and-braces: the
companion tier's fixture entity is absent from HA's registry, so at that tier the
graph comes entirely from the companion and the two map-walking sources
contribute no rows. The E2E check therefore pins the renderer and the companion
half; the map-iteration half is only pinned where it can be pinned on every
machine without Docker.

- Enforced by: `internal/cmd/pure_test.go`,
  `TestDedupeAndSortRelated_Canonical` (all 120 permutations of a five-row set
  that includes rows differing only in `relationship` and only in `detail`, so a
  first-field-only comparator fails) and
  `TestDedupeAndSortRelated_DropsExactDuplicates` — `make test`; plus
  `internal/companiontest/e2e_test.go`,
  `TestE2EEntRelatedCompanionGraphCLI`, which drives the real binary against a
  real HA and a real companion three times and requires stdout to be identical
  across runs — `make test-companion` (Docker tier). The comparison is over
  stdout alone because hactl's slog handler stamps every stderr line with
  `time=`.
- Quantified by: `internal/surfaceaudit/surface_test.go`
  (`TestMapRangeSurfaceIsClosed`) — the set of map walks is derived from the
  typed source across every build-tag configuration, and
  `dev/surfaces/maprange.manifest` dispositions every one of them, so a new
  map-range site cannot appear silently. The hand sweep this replaces ran once
  (2026-07-26), found `companion wireguard status` printing one arbitrary map
  entry, and was never run again. Mechanising it immediately found a second
  live violation the hand sweep had cleared: `renderFlowResult` printed a
  failed flow-step's per-field errors in map order. Both renders are now pinned
  byte-identical by `internal/cmd/wireguard_format_test.go`
  (`TestWriteWireguardStatus_ResolvedRenderIsDeterministic`) and
  `internal/cmd/flow_render_test.go`
  (`TestRenderFlowResult_ErrorsAreDeterministic`) — `make test`.

## H-17 — An identifier hactl prints is an identifier hactl accepts

Whatever hactl displays as a name for a resource, every hactl command that
filters or resolves that resource must match it. The rule is one-directional and
absolute: printing is a promise. A caller who copies a string out of one command
and pastes it into another is doing the thing the output invited, and the second
command answering "nothing" is hactl contradicting itself.

Home Assistant carries four interchangeable names for one automation: the
config `id:` (surfaced as `attributes.id`, and the key HA files traces under),
the alias (`attributes.friendly_name`, verbatim), the `entity_id` HA derives
from the alias, and that entity_id's object id. HA's UI mints a millisecond
timestamp for the config id, so for essentially every UI-authored automation it
is a *completely different string* from the object id `auto ls` prints in its
`id` column. D-1 (docs/decisions.md) fixes the pole for the family: every
command that takes an automation accepts every one of these forms, and where
one is printed as *the* identifier, it is the config id.

hactl printed all of them and resolved most — `auto show` displays the
entity_id and the `config_id`, `auto create` prints the config id it just wrote,
and `auto cat`/`diff`/`apply`/`delete` key on it — while `auto ls --pattern` and
`ent ls --pattern` matched only the entity_id forms. So an id hactl printed was
an id hactl refused (D6/R2). The consequence is worse than an inconvenience: the
manual routes a caller who cannot find something to `ent ls --pattern` as the
discovery fallback, and under the stop-at-the-first-miss rule an empty listing
there reads as "no such entity" — a wrong answer, not a missing one.

The same mechanism recurred twice after the `--pattern` fix, in the two family
members whose lookup did not route through the shared resolver. `auto rollback`
matched the caller's raw reference against backup filenames, which `auto apply`
keys by config id — so the object id, the entity_id and the alias all answered
"no backup found" for an automation whose backup existed. And `auto delete`
forwarded the raw reference to the companion, whose DELETE resolves a config
id, an alias, or a live entity_id but never the bare object id — the one
identifier `auto ls` prints — so the preview succeeded (the live entity
resolves) and `--confirm` 404'd, H-2's contract inverted. Both are why the set
of resolver sites is now derived from the source rather than remembered: every
entrypoint taking an automation reference must reach the automation resolver.

**One resolver per family, in one place (D-395, D-396).** Automation, script
and template references resolve through `internal/resolve`'s `Resolver` —
`AutomationRef`, `ScriptRef`, `TemplateRef`, one signature, over the
invocation's own clients — and nowhere else: the command layer may not declare
a resolver of its own for these families, and the match itself is unexported.

Two bounds keep the rule from degrading into "match anything":

- **Only identifiers hactl actually prints for that resource count.** The
  automation config id and alias are claimed because hactl prints them; a
  `sensor` that happens to carry an `id` attribute — or a friendly_name — is
  not addressable by it, because nothing in hactl ever offers either as that
  sensor's name or resolves the sensor by it.
- **A resource that matches on two of its identifiers is still one row.** The
  filter widens what matches, never how often.

**A glob is anchored at every identifier form the listing prints.** The
substring form of `--pattern` matches anywhere in the id, so `helper ls
--pattern anwesenheit` found six helpers; the glob form is anchored, so
`--pattern 'anwesen*'` found none — an id is `input_boolean.anwesenheit_flur`
and the anchor lands on the domain (finding #29). `helper ls` makes that
unanswerable rather than merely surprising: it prints a bare YAML slug for a
companion-managed row and a full entity_id for a storage-backed one, IN THE SAME
COLUMN, so one anchor cannot serve both and `--pattern 'pg_*'` matched by which
source a row happened to come from. D-28 fixes the pole: the id as printed and
the part after the domain are both anchors, in the one shared matcher. A dot
still selects — the tail of `binary_sensor.foo` is `foo`, which `sensor.*` does
not match — so the fix widens the promise without weakening the filter.

**And when a match finds nothing, the answer says what it was matching.** The
same stop-at-the-first-miss rule that makes an empty listing read as "no such
entity" makes `no helpers` read as "this instance has none": `helper ls
--pattern zzz` printed exactly that on an instance holding 220, `device ls` on
one holding 307, and `config entries` the same (finding #28). Four more listings
printed a bare table header — honest, and byte-identical to the answer on an
instance that really is empty, which is the pair a caller most needs to tell
apart. D-29 fixes the pole: **an empty listing names the narrowings that emptied
it and how many records they were applied to.** The narrowings are read from the
command's own flag set (`activeNarrowings`), never enumerated per call site,
because a listing that grows a sixth filter is exactly the site an enumeration
forgets — the same mechanism that let three `--domain` filters sit outside the
D-2 case pole for as long as that pole's set was four names typed into a test.

**The column's NAME is part of the count.** It was `runs_24h` whatever `--since`
said, so `auto ls --since 1h --json` answered `"runs_24h": "0"` for a count that
covered one hour (live-fire #72). The number was right; the key was a claim
about it that the invocation contradicted, and a JSON consumer that trusts the
key over the command line that produced it reads the wrong thing. The name is
derived from the flag — `runs_24h` at the default, `runs_1h` under `--since 1h`,
`runs` for a window that cannot be spelled inside an identifier — so it cannot
fall out of step with it, and no caller who left `--since` alone sees any change
at all. This is H-11's reconciliation rule one layer up from the count: a label
is kept in step with what it labels by being the same expression, never by a
second copy of it.

- Enforced by: `internal/cmd/auto_test.go` —
  `TestFilterAutosByPattern_AcceptsTheConfigIDHactlPrints`,
  `TestFilterAutosByPattern_AcceptsTheAliasHactlPrints`,
  `TestFilterAutosByPattern_MatchesEachAutomationOnce`,
  `TestBuildAutoRows_CarriesTheConfigID`; `internal/cmd/ent_test.go` —
  `TestFilterEntitiesByPattern_AcceptsTheConfigIDHactlPrints`,
  `TestFilterEntitiesByPattern_AcceptsTheAliasHactlPrints` (their
  `sensor.thermostat` rows are the scope bound),
  `TestFilterEntitiesByPattern_MatchesEachEntityOnce`;
  `internal/cmd/rollback_target_test.go` —
  `TestAutoRollbackAcceptsTheIdentifierAutoLsPrints`,
  `TestAutoRollbackStillRefusesWhatDoesNotExist`;
  `internal/cmd/auto_delete_target_test.go` —
  `TestAutoDeleteSendsTheCompanionAnIdItAccepts`,
  `TestAutoDeleteDryRunStillRefusesUnresolvable`;
  `internal/companiontest/e2e_test.go` — `TestE2EAutoDeleteByObjectIDCLI`
  (`make test-companion`, Docker tier);
  `internal/integration/oracle_pattern_test.go` —
  `TestPatternAcceptsEveryIdentifierHactlPrints` (reads the entity_id/config
  id/alias tuples from the live instance's `/api/states`, asserts `auto show`
  prints the config id HA reports, then requires `auto ls --pattern` and
  `ent ls --pattern` to match on every form) and
  `TestPatternStillRejectsWhatDoesNotExist` (the negative control — a filter that
  matched everything would satisfy the first test just as well). `make test-int`
  (Docker tier).
- Quantified by: `internal/surfaceaudit`
  (`TestAutomationRefSurfaceIsClosed`, `make test-surface`) — the set of
  entrypoints taking an automation reference is derived from the source, and
  one that bypasses `resolve.Resolver.AutomationRef` fails the build the day it
  appears (the scriptref and tplref surfaces do the same for `ScriptRef` and
  `TemplateRef`); `TestObjectResolutionLivesInResolve` fails the build when
  `internal/cmd` grows a resolver of its own (D-396);
  and `TestTargetSurfaceIsClosed` for the wider any-resource half;
  `internal/cmd/surface_filter_test.go`
  (`TestGlobIsAnchoredAtEveryIdentifierFormTheListingPrints` — over the live
  tree's glob-documented filters rather than the command that reported it, with
  a fixture whose records are named after the needle so an anchor on the domain
  prefix cannot pass; `TestNarrowingFlagsDeclareThemselves`, which holds the
  tree to the convention the derivation reads) and
  `internal/cmd/surface_emptyanswer_test.go`
  (`TestEveryNarrowedListingSaysWhatNarrowedIt` — every narrowing flag in the
  tree, driven against the contract fixture until it finds nothing, with the
  unfiltered run as the negative control so a command that always prints a flag
  name cannot pass; `TestEmptyListingCountsTheInventoryItSearched`,
  `TestEmptyListingUnderJSONIsStillAnArray`).

**`trace show` was named in this law's own statement and refused every form of
it.** docs/manual.md says: "every command that takes an automation — `auto
show|cat|diff|apply|delete|rollback`, `trace show` — accepts any of its
interchangeable names". All four were answered `invalid trace ID format`
(live-fire #66), and "invalid" was the wrong word: the forms are valid, they
address an automation rather than one of its runs. The command now resolves such
a reference through `resolveAutomation` and shows the automation's most recent
stored run.

The reason the gate did not catch it is the more important half. The
`autoref` surface derived its membership from the PARAMETER NAME of each
entrypoint — `autoID`, `automationID` — and `trace show`'s is `traceID`, so the
one command the manual names outside the `auto` family was invisible to the rule
it was named in. A membership test read off a local naming convention covers
exactly the sites that followed the convention. The surface now unions that
derivation with a second one: the commands the manual's own sentence lists.
The spec makes the promise, so the spec decides the set.

## H-18 — The run count counts runs, it counts the same runs `auto show` lists, and its name is the window it counted

A **run** is a trigger whose conditions passed: the automation entered its
actions. An errored run is still a run — the `errors` column reports it, not the
absence of a count. A trigger the conditions blocked is not a run, and never
appears in the number, whichever source produced it.

The definition is Home Assistant's own, not hactl's. HA fires
`EVENT_AUTOMATION_TRIGGERED` — the logbook's only record of an automation —
after the conditions have been evaluated and before the action script starts, so
a condition-blocked trigger is traced (`script_execution: failed_conditions`) but
never logged. Two consequences are load-bearing:

- **A logbook that answered and holds no entry for an automation is a zero, not a
  blank.** Conflating "answered, nothing to say" with "could not be read" is
  D65. An automation whose every trigger was condition-blocked has no logbook
  entry, so the count silently fell through to the raw trace count and reported
  runs for an automation that never ran — while for any automation that ran at
  least once it reported the logbook's number, which excludes blocked triggers.
  One column, two meanings, depending on the data. The two states are now a
  named type (`fireCounts`) rather than a nil map.
- **The fallback applies the same definition.** When the logbook genuinely
  cannot be read the in-window traces stand in, filtered by `traceIsRun`. A
  fallback that counted triggers would make the column mean "runs" with a
  logbook and "triggers" without one.

The logbook is preferred over the traces where both exist because HA caps stored
traces per automation (default 5), which would undercount a high-fire rule
badly. It is *not* preferred when it demonstrably records no automation at all:
excluding the automation domain from the recorder or the logbook is ordinary HA
tuning, and that answers 200 with nothing to say about automations forever, which
under "an answered logbook is authoritative" would report `0` for the whole
instance. An automation-less logbook is therefore classified as no answer.

Because `auto ls` counts and `auto show` lists the same underlying traces, the
two commands must not reach two different conclusions about one trace. They
cannot: `traceResult` is the only place this package classifies a trace, and
`traceIsRun` reads its answer back rather than re-deriving one. The difference
between the trace table's row count and `runs_24h` is exactly the rows the table
itself marks `failed_conditions`, with nothing else unaccounted for. This is the
H-11 reconciliation rule applied across two commands.

- Enforced by: `internal/cmd/auto_test.go` —
  `TestFetchAutomationFireCounts_ClassifiesTheLogbooksAnswer` (which wire
  response lands in which state, including the automation-less logbook),
  `TestFireCounts_AnsweredZeroIsNotUnknown`,
  `TestBuildAutoRows_BlockedTriggersAreNotRuns` (the direct D65 regression, run
  in both states), `TestBuildAutoRows_AnsweredSilenceIsZeroNotUnknown`,
  `TestBuildAutoRows_TraceFallbackCountsRunsNotTriggers`,
  `TestTraceIsRun_MatchesTheWordAutoShowPrints`,
  `TestRuns24hReconcilesWithAutoShowTraceTable`;
  `internal/integration/oracle_runcount_test.go` —
  `TestRuns24hMatchesHAsOwnRunCount` (reconciles HA's logbook against HA's
  traces first, so the expectation is never hactl's own model of a run, then
  requires `runs_24h` to equal both), `TestRuns24hIsZeroWhenEveryTriggerWasBlocked`,
  `TestAutoShowTraceTableReconcilesWithRuns24h`, and
  `TestOracleGatedFixtureHasBothOutcomes` — the fixture guard, because an
  automation whose triggers all ran, and one whose triggers were all blocked, are
  each satisfied by counting traces; only `cfgid_gated_charge`, which the rig
  gates shut for three triggers and open for two, can see the difference.
  `make test-int` (Docker tier).

## H-19 — A test must be able to fail for a reason other than the process dying

Every test function in this repository, in every tier, must reach a failure site
that observes a value. Running a command, checking that it returned no error and
then discarding its answer is not a test: it goes green whether the command
answered correctly, answered nothing, or answered garbage. That floor is not a
review convention — it is enforced mechanically, and a thirteenth such test
cannot be added.

The rule is deliberately structural rather than lexical. `out := runHactl(t, …)`
followed by `_ = out` is only the most visible spelling; a gate that grepped for
it would be satisfied by renaming the variable. What the analyzer looks for is a
`t.Error*`/`t.Fatal*` whose nearest enclosing condition inspects something other
than an error:

- `if out != want`, `if !strings.Contains(out, x)`, `if len(rows) == 0` — all
  observational, all count.
- `if err == nil { t.Fatal("want error") }` counts: requiring the command to
  refuse is a behavioural claim.
- `if err != nil { t.Fatalf(…) }` does **not** count. That is the liveness check
  the whole rule is named after; every command that runs at all passes it.
  `t.Skip` in any form does not count either — a skip is a silent pass (TC-8).
- A call to a same-package helper counts when the helper is itself
  assertion-bearing, so `assertContains(t, out, "dry-run")` is an assertion even
  though the `t.Errorf` lives a frame down. A helper only qualifies if it
  **returns nothing**: `runHactl` hands its output back, so its internal
  `t.Fatalf(… failed …)` is ambient — it applies identically to every test in
  the tier and therefore distinguishes none of them. Descending into it would
  mark all 274 integration tests as asserting and the gate would prove nothing.

**What it deliberately does not catch.** It does not judge whether the asserted
value was worth asserting, and in particular it cannot see a test that asserts a
value it had itself just supplied ("write X, read back X through the same
tool") — that is a dataflow property across a process boundary, not a syntactic
one. H-12 covers that class by requiring every write family to read back from
Home Assistant directly and assert a witness field the command never mentioned.
It also says nothing about assertion strength: one `assertContains` on a header
row passes. This is the floor beneath H-12, not a substitute for it.

**Opt-out.** A test that genuinely has nothing to observe declares it in its doc
comment:

```go
//test:no-assert <why this test can only prove liveness>
```

The reason is mandatory, is held to a minimum length so `n/a` cannot become the
idiom, and is printed by the gate — an exemption is a visible decision with an
author, in the same spirit as the repo's `//nolint` suppressions. An exemption on
a test that *does* assert is itself a failure, so exemptions cannot rot in place.
**No test in the repository uses one today**, and the tally the gate prints is
the number to keep at zero.

The gate refuses to pass on an empty or lopsided corpus: each tier is known to
hold a non-trivial number of tests, so a walker that stopped early or a build tag
that stopped matching fails loudly instead of reporting a perfect score over
nothing (TC-7).

- Enforced by: `internal/testaudit/assertions.go` and
  `internal/testaudit/assertions_test.go`, `TestAssertionFloor` — the **unit**
  tier, no Docker required, run as its own step by `make test-assert-floor`
  (named ahead of the tiers it judges in `make gates`, and its own CI step) as
  well as incidentally by `make test`. Files are parsed from disk rather than
  loaded through `go/packages`, so the build-tag-gated tiers are covered too;
  the tier is derived from the file's `//go:build` line, and an unrecognised tag
  fails the gate rather than silently widening the blind spot. The classifier's
  own two load-bearing verdicts — `err != nil` is not an assertion, a
  value-returning helper is not an assertion helper — are pinned by
  `TestClassifierVerdicts` against synthetic packages.

## H-20 — A rendered time is in the reader's zone, and `--since` counts back from now

Every wall-clock hactl prints is converted to the local zone before rendering;
a raw HA timestamp (UTC) never reaches the terminal. `--since` names how far
*back* to look — a positive duration (`24h`, `7d`), rejected when negative,
because an inverted window returns HA's empty answer, which the manual's
"stop at the first miss" rule turns into a confident wrong negative.

The timezone half shipped wrong twice: the first fix converted the renderers
it grepped for, and `analyze.shortTimestamp` — a fourth renderer that never
parses a time at all — kept rendering UTC, with a unit test pinning
UTC-in/UTC-out as correct (#94). The pole is therefore stated here once, and
the set of renderers is derived, not listed.

- Enforced by: `internal/surfaceaudit/surface_test.go`
  (`TestClockSurfaceIsClosed` — derives every clock layout in the source, so a
  new renderer must be dispositioned before it merges),
  `internal/cmd/since_test.go` (`TestParseSince_RejectsNegative`),
  `internal/cmd/ws_cmd_test.go` (`TestApplyLogSince`).

## H-21 — A listing decodes only the entities it lists

A command that renders one entity domain reads `/api/states`, which is every
entity in the instance. The set whose attributes it decodes into a
domain-specific schema must be a subset of the set it renders: split the
payload, read the identity, filter, then decode. An entity the command discards
can never determine whether the command succeeds.

The pole is the **ordering**, not schema tolerance. A command may keep a typed
attribute schema for the entities it actually renders — `automationAttributes`
is a correct description of an automation, and `Current int` is right by
construction, HA computes it as `Script.runs` → `return len(self._runs)`. What a
command may not do is apply that schema to entities it never describes.

**The collision ships in the box.** Attribute keys in HA are neither
domain-scoped nor type-stable across domains, and this needs no third-party
integration to demonstrate: in a single `/api/states` response from HA's own
integrations, `max` is an integer on `automation.*`/`script.*` (the `max_runs`
count) and a fraction on `number.*` (`100.0`); `current_temperature` spans
integral, fractional and null across `climate` and `water_heater`; seven further
keys behave the same way. `max` is the load-bearing one, because it is a key the
*listed* domains themselves carry — `automationAttributes` is exactly one
`Max int` field away from failing on a stock Home Assistant with any `number`
entity present. Nobody decided that; the field simply was never added. **The old
ordering held only by luck, and reading this defect as "a weird third-party
sensor" turns the rule into a hardening nicety it is not.**

What it cost while the ordering was wrong: `auto ls` and `script ls` both died
on a live instance (HA 2026.7.4) with `cannot unmarshal number -1.7525 into Go
struct field automationAttributes.attributes.current of type int` — an entity
neither command lists. Neither H-7 nor the H-14 sweep fires here, because both
govern decodes that silently yield *nothing*; this one fails loudly on data it
should never have read.

Two consequences carry the same weight as the ordering:

**The failure names its record.** Decoding per entity means the loop knows the
entity_id, which `encoding/json` cannot report for a slice element. The error
reads `parsing states: entity sensor.<id>: attributes.current: cannot unmarshal
number -1.7525 into Go value of type int`. The report above cost a source-reading
session only because the message named hactl's Go type instead of the instance's
entity, and the instance is a third party's that this project cannot reach. An
error that names the record means the next report arrives with its diagnosis
inside it.

**A fetch that failed is not an empty answer.** `resolveAutomation` (now
`resolve.Resolver.AutomationRef`) used to
discard `fetchAutomations`' error and return "no match", so an unreadable
`/api/states` made every automation reference resolve as unknown with nothing
printed: `auto show` fell back to its `"automation." + id` guess and 404'd as if
the caller had typed a bad name, `auto delete` forwarded the raw object id to
the companion (H-17), `auto cat`/`diff`/`apply`/`rollback` skipped the config-id
path, and `trace show` passed the reference through unrewritten. That is H-7 at
five sites — an unavailable source rendering as a confident negative answer —
and the ordering fix does not retire it, because the fetch can still fail on
network, on auth, or on a genuinely degenerate payload.

- Enforced by: `internal/surfaceaudit/surface_test.go`
  (`TestDomainDecodeSurfaceIsClosed` — derives every place a domain-specific
  attribute schema can meet a states payload, so a new schema, a new
  whole-payload read, or a new join must be dispositioned before it merges),
  `internal/cmd/states_domain_decode_test.go`
  (`TestAutoLsIgnoresAttributesOfEntitiesItDiscards`,
  `TestScriptLsIgnoresAttributesOfEntitiesItDiscards` — a discarded entity
  carrying every key of the command's own attribute struct at a colliding type;
  `TestColliderCoversEachStructsOwnKeys`, which derives that key set from each
  struct rather than hand-copying one list for two different structs;
  `TestStatesDecodeErrorNamesTheEntityAndKey`;
  `TestStatesWithoutEntityIDStillPoisonsTheListing`, the H-14 half — filtering
  earlier must not narrow a payload that lost its identity into "no automations
  found"), `internal/cmd/auto_resolve_failure_test.go`
  (`TestAutomationReferenceCommandsReportAFailedStatesFetch` over every command
  that takes an automation reference, `TestResolveAutomationDistinguishesNoMatchFromNoAnswer`),
  `internal/integration/domaindecode_test.go`
  (`TestAutoLsIgnoresAForeignEntitysAttributeTypes`,
  `TestScriptLsIgnoresAForeignEntitysAttributeTypes` through the real CLI
  against a payload HA produced, with `TestEntListingsStillSeeTheColliderIsTheControl`
  as the negative control that the colliders were in that payload at all).
- Premises probed, not assumed: `internal/integration/domaindecode_oracle_test.go`
  (`TestOracleStatesCarriesOneKeyAtTwoJSONTypes` — the stock-HA collision above;
  `TestOracleAutomationScriptCurrentIsIntegral` — `current` read out of the
  running container's own source and observed above zero, which is why widening
  the field is not the fix; `TestOracleStatesSixKeyDomainCensus` — every key
  both structs decode is reachable at a colliding type, so the acceptance
  fixture covers all of them).
- Tier: `make test` for the ordering, the error naming and the resolver;
  `make test-int` for the real-wire half and the oracles.

The set this law quantifies over is derivable and **is** derived, by
`TestDomainDecodeSurfaceIsClosed` over `dev/surfaces/domaindecode.manifest`. The
rule is a conjunction — a domain-specific schema meets an unfiltered payload —
so the surface derives all three of its legs and none can appear silently: the
schemas (every struct declaring a `json:"attributes"` field whose type is not a
map), the payloads (every function that reads the whole `/api/states`
document), and the joins (every function that hands a pointer to a domain
attribute schema into a call, or that names one in its signature and unmarshals
wire bytes). A newly added domain-typed attribute struct is unclassified on the
day it appears.

The derivation immediately contradicted the count this law was written with.
`SPEC-states-domain-decode.md` §2 called the class "exactly two sites — not a
guess, a derived count"; it was neither. Sixteen sites carry the rule, and three
of them — `auto show`, `script show`, `script apply` — are domain-typed decodes
of a states payload that the ordering fix never touched. They are safe, but only
because each addresses `/api/states/<entity_id>` inside its own domain, so the
set decoded is the single entity rendered. That is a reason somebody had to
write down; before the surface existed, nobody had checked it.

## H-22 — An argument a command cannot act on ends the command

Every command in the tree declares what positional arguments it takes, and the
declaration refuses three things before the command body runs: an argument that
is empty or whitespace-only, an argument on a command that takes none, and — on
a command that holds subcommands — a subcommand it does not have. The pole is
**refuse**: an empty string is not a wildcard, an ignored argument is not a
filter, and a mistyped subcommand is not a help request.

The rule is about the *boundary*, not about any one resolver. Where a resolver
compares the caller's reference to a field, a record that legitimately carries
that field empty answers the empty string — and Home Assistant produces such
records in the ordinary course of being used. A restored automation ("ghost":
registry entry, no config) has an empty config id and an empty friendly_name; a
device the user renamed has an empty registry `name`, because the override lives
in `name_by_user`. So `hactl auto show ''` printed a real, unrelated automation,
`hactl auto delete ''` printed a plan to delete it, and `hactl device show ''`
answered with an arbitrary real device — each at exit 0, each one flag from a
write against an object nobody named.

The other two legs are the same defect where the argument is not an identifier:

- **A command that takes no positionals must say so.** `Args == nil` is cobra's
  ArbitraryArgs, so `hactl ent ls sensor` accepted `sensor`, discarded it, and
  printed the same listing as `hactl ent ls` — the most plausible mistake an LLM
  caller makes with that command, answered with a plausible wrong result. The
  refusal names the flag that does what the caller meant (`--domain sensor`),
  built from the command's own flag set rather than a table.
- **A family group must refuse an unknown subcommand like the root does.**
  Cobra's `legacyArgs` errors for the root and returns nil for every other
  group; a group with no `Run` then answers *anything* with its help text at
  exit 0. Twelve families were confirmed doing it. Setting `Args` on such a
  group changes nothing — `execute` returns `flag.ErrHelp` before
  `ValidateArgs` — so a group carries a `RunE` that prints its own help, which
  is what makes cobra validate its arguments at all.

- Enforced by: `internal/cmd/surface_positional_test.go`
  (`TestNoCommandAcceptsABlankPositional` — every command in the live tree,
  driven through the real entry point with one, two and three blank arguments,
  asserting the refusal comes from the contract rather than from the next error
  down; `TestEveryFamilyRefusesAnUnknownSubcommand` over every command that
  holds subcommands; `TestFamilyGroupsAreMarkedAsSuch`, which pins the
  annotation the MCP gate, the `--json` sweep and the manual guardrail read),
  `internal/cmd/args_test.go` (the message contracts: the blank refusal names
  the placeholder from the command's own `Use` line, the unexpected-positional
  refusal carries the flag alternative, the unknown-subcommand refusal keeps
  cobra's did-you-mean, and `TestValidUsageIsUnchanged` holds the other half —
  a bare family still prints help at exit 0, optional arguments stay optional;
  `TestResolveAutomationRefusesABlankReference` and
  `TestResolveDeviceRefusesABlankReference` at the two resolvers where the wrong
  match was actually made),
  `internal/integration/positional_test.go`
  (`TestBlankAutomationIdentifierResolvesNothing` against a ghost this test
  creates through HA's own config API, with the ghost's real identifiers as the
  control; `TestListingRefusesAPositionalFilter`;
  `TestUnknownSubcommandFailsAgainstALiveInstance`).
- Premise probed, not assumed:
  `TestOracleAutomationWithoutAnIDCarriesNoConfigID` (`make test-int`, the
  `idless` fixture) — HA reports `attributes.id` only for an automation that has
  an `id:`, so an automation without one is an entity whose config id is empty.
  That is the record the empty string matched, and it is stock YAML rather than
  the field instance's ghost: the same probe established that creating an
  automation through HA's config API and deleting it again removes the entity
  outright on HA 2026.x, so the rig cannot make a ghost that way and nothing
  here needs one.
- Quantified by: `internal/cmd` (`TestPositionalSurfaceIsClosed`,
  `make test-surface`) over `dev/surfaces/positional.manifest` — the set is the
  live cobra tree, and a command whose `Args` is not one of the five
  constructors in `internal/cmd/args.go` is a site. A new command inherits
  nothing silently: it is red until its contract is written.

## H-23 — Every connection hactl opens is bounded by the caller's `--timeout`

`--timeout` is documented as "per-request timeout for HA/companion API calls",
and hactl opens three kinds of connection: REST to Home Assistant, a WebSocket
to Home Assistant, and HTTP to the companion add-on. Each of them takes its
bound from that flag, directly or through the one shared constructor. A
constant is not a bound the caller can ask to be smaller, and `DialTimeout` —
which exists so an unreachable host fails in seconds rather than consuming the
whole budget — is a ceiling on the wait, never a floor under it.

The rule covers the WHOLE of establishing a connection, including a retry the
caller did not ask for. `WSClient.Connect` retries once, and two attempts do not
entitle a command to twice the time the caller allowed: the retry runs inside
the budget and is skipped when the budget is gone. The REST transports obey the
same rule for the 5xx retry `httpretry.ShouldRetry` grants a GET: the logical
request — every attempt and every backoff — shares one `httpretry.Budget`, a
retry starts only if its backoff leaves budget, and it is given only what
remains. They did not until #155: each attempt carried the full `--timeout`, so
a reverse proxy answering 504 after ~90s made `ent hist --since 60d --timeout
180s` take 272s, while `--timeout 30s` stopped at 30.02s because a client-side
timeout is not retried. When the budget ends the retries, the caller is told
the server's last answer — the 504, still typed — marked as final, not a
client-side timeout.

Three transports, three files, three changes, and the flag reached two of them.
The WebSocket dialled with a 5-second constant, twice, behind a 10-second
constant handshake, so `companion status --timeout 1s` against a host that never
answers returned after **10.02s** — with `--timeout 3s` and `--timeout 20s`
landing on the same 10.02s — while `health --timeout 1s` and `ent ls --timeout
1s` against the identical host aborted at 1.01s. Against a host that accepts the
connection and then stalls it was 20.00s. Nothing about that was findable from
the outside: the flag was documented, and most of the product obeyed it.

The second clause is the same rule about *where* a connection goes. hactl talks
to the URL it was configured with; a redirect that moves the origin — a
different scheme, host or port — ends the request with a `*RedirectError` naming
the origin to configure, rather than being followed. Following it is what a
browser does, and it made `hactl health` against an `http://` URL a reverse
proxy 301s to `https://` return a real version, state, location and timezone
beside `errors: -1` and `companion: not found (unreachable)`, at exit 0: the
REST half followed the redirect with the credentials intact, and the WebSocket
half could not, there being no redirect step in the protocol. Half the product
worked and nothing named the cause. Same-origin redirects are followed to the
same depth the standard library allows — a trailing-slash redirect is a server
tidying its own URL space, and Ingress is served under a path prefix.

- Enforced by: `internal/haapi/transport_test.go`
  (`TestWSConnectHonoursTheCallerTimeout` and
  `TestHTTPClientIsBoundedByTheCallerTimeout`, both asserting an upper bound on
  wall time against a host that accepts and never answers — what the caller
  asked for is "come back within a second", and every way of not doing that is
  the same defect; `TestRESTRefusesARedirectThatMovesTheOrigin`,
  `TestWSConnectReportsARedirectAsTheSchemeProblemItIs`, and the boundary
  `TestRESTFollowsARedirectWithinTheSameOrigin`);
  `internal/haapi/retry_budget_test.go` and
  `internal/companion/client_retry_budget_test.go`
  (`TestRetryStaysInsideTheCallerTimeout`, against a gateway that answers 504
  after a delay, plus the control `TestRetryInsideTheBudgetIsUnchanged`);
  `internal/httpretry/budget_test.go`; sweep cases
  `TestSweepEveryTransportHonoursTheCallerTimeout` and
  `TestSweepRetriesStayInsideTheCallerTimeout` (both profiles).
- Quantified by: `internal/surfaceaudit` (`TestTransportSurfaceIsClosed`,
  `make test-surface`) over `dev/surfaces/transport.manifest` (D-369) — the set
  is every transport decision in the typed source of the packages the release
  builds: a construction of `http.Client`, `http.Transport`, `net.Dialer`,
  `tls.Dialer` or `websocket.Dialer` however it is spelled (a literal, `var x
  T`, `new(T)`, a struct field of the type), every use of `http.DefaultClient`
  (no timeout at all), `http.DefaultTransport` or `websocket.DefaultDialer` (a
  45s constant handshake), and every call of `net.Dial*`, `tls.Dial*` or
  `http.Get/Post/PostForm/Head`; a product file no release build compiles is
  read by spelling. A fourth transport is unclassified on the day it appears
  (`TestTransportSurfaceSeesTypedUses`). Until 2026-12-06 the set was composite
  literals alone, so `var d net.Dialer`, `net.Dial` and
  `websocket.DefaultDialer` passed unseen (review lane A, probes A, B, B2, E);
  the one product use of `websocket.DefaultDialer` — its `Proxy`, read by the
  websocket connect — became a site that day and was replaced by
  `http.ProxyFromEnvironment`, which is what it held. Opening a connection
  anywhere but `internal/haapi` is refused outright by H-29's connection rule.

## H-24 — A connectivity answer names the cause the transport reported, and its exit code carries the verdict

A command whose subject is "can hactl reach this?" answers in two channels, and
they say the same thing. The body names the cause — and it is the cause the
transport established, not a category inferred from the absence of a
connection. The exit code is non-zero when the answer is that it cannot.

`companion status` did neither. It printed `WS connect: failed (authentication
failed: Invalid access token or password)` and then, one line below,
`discovery: failed (unreachable)` with a hint reading "Check Ingress / network,
or set COMPANION_URL in .env" — a remediation that cannot help, for a cause its
own output had already identified correctly. A rejected token, a refused port
and a blackholed host produced that identical text, because the discovery
reason was derived from a nil WebSocket client rather than from the error that
left it nil: three root causes, one label, one wrong fix. And all three exited
**0**, so `hactl companion status && proceed` proceeded.

The two clauses are one rule because they fail together. A verdict nobody can
gate on and a cause nobody can act on are the same command answering a question
it was not asked.

The exit code follows the command's subject, which for `companion status` is the
companion: discovery failing or the health check failing is exit 1, and a
WebSocket that could not open beside a companion reached directly through
`COMPANION_URL` is not — the companion is usable and the body says what else is
not. The report is rendered before the verdict is returned and reaches stdout
(D-33).

`health` is the same rule one subject wider (D-384). It printed `WARNING: SAFE
MODE ACTIVE`, `config_check=INVALID: …` or `companion=unreachable` and exited
0, so `hactl health && deploy` deployed. Its subject is the instance, so its
verdict is what stays broken until someone acts: safe or recovery mode, an
INVALID configuration or a check that could not run when `--check-config` asked
for one, and a companion that was found and does not answer. A companion that
is not there is not its verdict — the companion is optional, and whether it is
usable is `companion status`'s subject. Under `--json` the codes behind the
exit are `problems`.

- Enforced by: `internal/cmd/health_verdict_test.go`
  (`TestHealthExitsNonZeroOnEachProblem` in both renderings, the report whole
  and `--json` still one document; `TestHealthExitsZeroWhenNothingIsWrong` as
  the control; `TestHealthIgnoresACompanionThatIsNotThere`), the oracle tier
  (`TestOracleHealthSafeModeReachesTheExitCode`, Home Assistant booted in safe
  mode) and the companion tier (`TestE2EHealthCheckConfigInvalidExitsNonZero`,
  Home Assistant's own check of a broken file),
  `internal/cmd/companion_verdict_test.go`
  (`TestCompanionStatusExitsNonZeroWhenTheCompanionIsNotUsable`, asserting the
  code through the `interface{ ExitCode() int }` the entry point reads;
  `TestCompanionStatusExitsZeroWhenTheCompanionAnswers`, the control without
  which the first is satisfied by a command that always fails;
  `TestCompanionStatusNamesTheCauseTheTransportReported` over a rejected token,
  a redirected origin and a refused port),
  `internal/companion/discovery_typed_test.go` (`TestClassifyConnectError`,
  `TestDiscoveryErrorMessages` — every reason names its own fix and quotes the
  cause).
- Quantified by: `internal/surfaceaudit` (`TestTransportSurfaceIsClosed`) for
  the transport half — the set of places a cause can be produced is the set of
  connections H-23 closes.

## H-25 — A flag hactl offers is a flag hactl honours

H-22 gave every command a positional contract. This is its other half, and it
says the same thing about the other kind of input: a flag appears on the
commands that act on it, it accepts the values it says it accepts, and where two
inputs name the same thing, passing both ends the command. There is no third
state between honouring a flag and refusing one. A flag that is declared and
ignored is the defect; documenting the gap is not the fix.

The live-fire run found nine symptoms of the missing rule, in three shapes.

**Reach.** `--since` was a root persistent flag: 112 commands offered it and
nine read it. `area ls --since garbage-value-xyz` exited 0 with output
byte-identical to `area ls`, while `log` and `changes` refused the identical
value — so whether a mistyped window was an error depended on which command you
happened to be running, and every one of those help screens advertised the flag.
`rtfm --json` printed Markdown while the manual's enumeration of the commands
`--json` does not reach failed to name it, and did name `tpl eval`, which
honours it. `hactl --version --json` printed the plain banner while `hactl
version --json` printed JSON. After `--since` was moved, `--top` was still a
root flag that the eighty-odd commands without a table accepted and ignored
(`version --top 5`, exit 0), and the corrected enumeration still described
eleven commands that took `--json` and printed something else — the gap written
down instead of closed. D-385 closes both: `--top` is declared by the commands
that read it, and the commands `--json` cannot reach refuse it, read off one
annotation by the root's pre-run, the sweep that proves the rest honour it, and
the manual's sentence alike. `--full` stays everywhere because it is honoured
everywhere: nothing is cut where it is passed.

**Domain.** `--top -1`, `--top 0`, `--tokensmax -5` and `--timeout 0s` were each
reinterpreted rather than refused. `--top 0` silently meant "no cap", documented
for `--tokensmax` and for nothing else. The sharp one is `--timeout`: H-23 says
every connection hactl opens is bounded by the caller's `--timeout`, so a `0s`
that removes the bound makes that law vacuous — and a negative reached
`net.Dialer` as a deadline already in the past, so hactl answered `dial tcp:
lookup <host>: i/o timeout` against a host that was up. A flag value became a
network diagnosis. A cap and a bound are different promises, and the flag that
promises a bound may not be talked out of it: `--top 0` and `--tokensmax 0` mean
"no cap" and say so, `--timeout 0s` is refused.

**Exclusivity.** `tpl eval "{{ 1+1 }}" -f file.jinja` evaluated the file and
discarded the argument, printing nothing on either stream about the input it had
thrown away — the defect `dash show --raw --yaml` had one flag over, refused
since D-26 for the reason that applies here too: an undocumented precedence is a
rule every caller has to learn instead of a question the tool answers, and
naming the winner in the output is not available under `--json`.

The corollary the reach clause earns: because a flag a command cannot act on is
now an error rather than silence, that error owes the caller an address.
`unknown flag: --since` alone would make the next move a guess, so the refusal
names the commands that do declare it — and a flag that resembles one the
command takes is answered with that flag, which is the help a mistyped
*subcommand* has always received.

- Enforced by: `internal/cmd/flagcontract_test.go`
  (`TestSinceIsDeclaredOnlyOnTheCommandsThatReadIt` and
  `TestEveryCommandDeclaringSinceReadsIt` — the declaration set and the
  consumption set are proven equal, the second by instrumenting the only read of
  the flag and driving each of the nine; `TestACommandThatCannotActOnSinceRefusesItAndSaysWhereItLives`
  over every other command in the tree;
  `TestGlobalFlagDomainsRefuseWhatTheyCannotHonour` with the legal values
  asserted beside the illegal ones; `TestATimeoutThatCannotBoundNeverReachesATransport`,
  which is about ORDER — the refusal happens before the value is installed;
  `TestUnknownFlagOffersTheNearestFlagTheCommandTakes` with a flag resembling
  nothing as its control; `TestVersionFlagAndVersionCommandAgreeInBothModes`;
  `TestJSONIsRefusedWhereItIsInert`, which runs every command the annotation
  marks and every one the manual names, `config file --raw --json` among them,
  and `TestJSONIsRefusedWhereOnlyHelpWouldAnswer` for every command group and
  `--help`;
  `TestSinceIsReadThroughOneAccessor`, which holds the source to
  the single-accessor claim the consumption proof rests on),
  `internal/cmd/top_test.go` (`TestTopIsDeclaredOnlyOnTheCommandsThatReadIt`,
  `TestEveryCommandDeclaringTopReadsIt`, `TestNoCommandReadsTopWithoutDeclaringIt`,
  `TestACommandThatCannotActOnTopRefusesItAndSaysWhereItLives`,
  `TestTopIsReadThroughOneAccessor` — `--since`'s proof, for `--top`),
  `internal/cmd/top_reach_test.go` (`TestEveryCommandReachingTopRowsDeclaresIt`,
  the static half over every command, write leaves included),
  `internal/cmd/tpl_test.go`
  (`TestResolveTemplate_RefusesTwoTemplates`, replacing a test that asserted the
  defect), `internal/cmd/inject_test.go`
  (`TestManualDeliveryIsNotDecidedByOutputFormat`).
- Quantified by: `TestEveryNumericGlobalFlagStatesItsDomain` over the root's own
  flag set for the domain clause, and `TestFlagContractSurfaceIsClosed`
  (`dev/surfaces/flagcontract.manifest`) over every flag name more than one
  command offers — the only place the reach clause can be broken.

---

## H-26 — hactl is never the only caller

Every other law here is about hactl and Home Assistant. This one is about
hactl and the *other* hactl: the second terminal, the CI job, the MCP server,
the multi-agent fleet all three of its findings were reported from. hactl's
instance directory is shared state — it carries the `.env` naming the
instance, the session cache, the write lock and the backups a rollback reads —
and hactl treated it as private.

The rule has four clauses, and they are the four ways a shared thing can be got
wrong: **held**, **witnessed**, **unique**, and — the one this law does not
claim — **honest about what it cannot exclude**.

**Held.** A confirmed write takes the instance's exclusive lock for as long as
it runs, so two hactl processes writing to one instance never interleave their
read-modify-write. `auto apply --confirm` fetches the stored entry (that fetch
is also its backup), validates the candidate against HA over the WebSocket, and
only then asks the companion to splice the new text in. Measured on the
reference instance that span is two to three seconds, and two applies launched
together both read the same starting state inside it: both printed their own
diff, both printed `applied` and `reload: ok`, both exited 0, and one of the two
edits was not in the file afterwards (#100). The companion's own read-modify-write
is milliseconds wide and was never the interesting half.

Serialising does not stop the second write from replacing the first — two
sequential applies do that too, and it is what the caller asked for. What it
stops is a write being *planned against a state that no longer exists*: with
the lock, the second writer's backup holds the first writer's result, so
`auto rollback` can still reach the version that was replaced. Without it, both
backups held the pre-race state and the intermediate version was unrecoverable.

Two bookkeeping files need the same exclusion for milliseconds and take it on a
lock file of their own (D-405): `ids.json` from reading it to replacing it, or
an id one process printed resolves to nothing, or to another process's key; and
the policy audit log while it rotates, or the second of two processes renames
the first one's new log over the generation just kept.

**Witnessed.** A `--confirm` write is authorized by a dry-run *of the same
command, the same target, and the same session*, recorded in the instance cache
and expiring with it. The guard used to ask a different question — whether the family how-to had
reached the session — answered out of state under the session key `default`,
which every process sharing the directory writes. So one caller could switch
the guard off for another: measured live, a process running `area ls` under
`HACTL_MANUAL_MODE=full` set `full: true`, and a second process, in another
directory, in progressive mode, whose first-ever automation command it was,
then wrote to the instance with no refusal and nothing on stderr (#61).

A delivery record was never evidence about the caller; it is evidence about the
directory, and a directory is shared. It was also weaker than it read: `auto ls`
delivers the automation how-to, so `auto ls` followed by `auto apply --confirm`
satisfied a guard whose entire subject is writes nobody previewed. A preview is
evidence about the write, and it is what the manual has always instructed.

The session is part of the key, not decoration: without it one caller's preview
authorizes another caller's write, which is #61 rebuilt two levels down. The
sweep found exactly that — two sibling cases previewing one automation
authorized a third whose entire precondition was that nothing had — so a caller
that names itself with `HACTL_SESSION` has a private record. Callers that leave
it unset share the key `default` and therefore share their previews, target by
target. That residue is the same knob the manual documents, and it is stated
rather than left to be discovered.

**Unique.** A file hactl writes to preserve a state it is about to replace
never overwrites an existing file. All three of them — the automation backup,
the script backup, the dashboard snapshot — named the file from a clock at
one-second resolution and wrote it with `os.WriteFile`, which truncates.
Demonstrated on the reference instance without needing two writers at all: a
file was planted at the path the next backup would choose, the apply was run,
and the backup overwrote it and printed that path to its caller as a recovery
point (#101). The defect is not that a clock repeats. It is that nothing asked
whether the name was free.

The lock is held **per Home Assistant, not per directory** (D-152, D-168): it
lives in the user's cache directory, keyed by the instance's `HA_URL`, because
one directory per agent (D-151) made the directory the wrong unit — two agents'
directories on one Home Assistant took two different locks, and their writes
interleaved exactly as #100's did. Spellings of one URL that differ only in the
case of scheme and host, a default port or a trailing `/` are one instance.

**What this law does not claim.** A writer that is not this hactl — Home
Assistant's own UI, a second machine, a hactl whose `HA_URL` names the same
instance another way (an IP for a host name, a proxy) — is not excluded by a
lock on a local file. H-26 makes hactl consistent with itself; H-12's
read-back is what catches everybody else. Stated here rather than discovered
later.

- Enforced by: `internal/instancelock/lock_test.go`
  (`TestLockIsExclusiveAcrossProcesses`, which asks `flock(1)` rather than
  hactl's own implementation whether the lock is held — flock is per open file
  description, so a same-process acquire and a cross-process one are different
  questions and only one of them is the one hactl faces;
  `TestAcquireGivesUpAndSaysWhoHasIt`, because an unbounded wait on a peer that
  may itself be blocked is a hang, and a hang is the one failure an agent
  cannot report; `TestAcquireHonoursContextCancellation`;
  `TestUnresolvableCacheDirFailsOpenVisibly`; `TestDirForURLIsOneLockPerInstance`
  for the key, and `TestWriteLockIsKeyedByTheHAURL` in `internal/cmd` for two
  directories that must share it), `TestAssignConcurrentlyLosesNoID`
  (`pkg/ids/assign_test.go`), `TestConcurrentRotationKeepsTheFullGeneration`
  (`internal/policy/enforce/audit_rotate_test.go`), `internal/backupfile/backupfile_test.go`
  (`TestWriteNeverOverwritesAnExistingBackup`, which freezes the clock so the
  collision happens by construction — two live writes landed 2.1 s apart
  however hard they were launched together, so a test that waits for one second
  to be shared proves nothing; `TestWriteDoesNotClobberAFileItDidNotWrite`, the
  live sentinel reproduction; `TestLayoutCarriesSubSecondPrecision`, because a
  stamp that cannot express the retry's advance makes the retry a spin;
  `TestWriteFailsRatherThanReturningAPathItDidNotWrite`),
  `internal/cmd/confirm_guard_test.go`
  (`TestExecute_ConfirmGuardRefusesUnpreviewedWrite`,
  `TestExecute_ConfirmGuardRefusalDoesNotAuthorizeTheRetry` — the old guard
  delivered the how-to *as* it refused, so the immediate retry passed;
  `TestExecute_ConfirmGuardIsNotSatisfiedByAFamilyRead`, the hole stated as a
  test; `TestExecute_ConfirmGuardPassesAfterDryRun`;
  `TestWitnessKeyDistinguishesCommandAndTarget`; `TestWitnessExpires`),
  `internal/livefire/concurrency_test.go`
  (`TestSweepConcurrentAppliesDoNotShareAStaleRead`,
  `TestSweepAConfirmedWriteNeverOverwritesABackup`,
  `TestSweepAConfirmRequiresItsOwnDryRun` — all three on both profiles, driven
  by rig capability R8).
- Quantified by: `TestSharedStateSurfaceIsClosed`
  (`dev/surfaces/sharedstate.manifest`) over every site the typed source shows
  writing a file into an instance directory or reading state another process
  can have written — the only places a second caller can be forgotten.

## H-27 — Every assignment a command can make, it can also unmake

`ent set-label` merged labels onto an entity and could not take one back off.
`ent set-area` required a real, existing area and refused `""` and `none`
outright. Neither gap was a missing feature so much as a missing SYMMETRY: the
verb `set-*` names an assignment, and an assignment a command can make but
never undo leaves exactly one door out — the instance-wide one. Taking a
single label off a single entity meant `label delete <id> --confirm`, which
removes that label from every entity, device and area holding it. Clearing one
entity's area meant `area delete <id> --confirm`, which does the same to every
holder of that area. Both are correct commands for the question "make this
value stop existing anywhere"; neither answers "make this ONE assignment stop
holding", and nothing else did either (finding #81). `device set-label` and
`device set-area` are the same two gaps one registry over — the class is
exactly the four `set-*` leaf commands the live tree has today, not a
hand-picked pair of them, which is the failure this project keeps finding one
command short of fixed (`dev/surfaces/README.md`'s four defects, all "the
unfixed half of a fix shipped in the same release").

The rule: a command whose name is `set-<something>` — hactl's one spelling for
"assign this value to this one target's registry field": `set-area` replaces
the area, `set-label` adds its labels to the ones the target already holds
(a merge, never a replace; D-382) — offers a way to unmake what it last made,
scoped to the one target it names. `ent`/`device set-label` gained
`--remove <label>` (repeatable), additive to the existing merge-only
behaviour rather than replacing it — `TestEntSetLabelRoundTrip` pinned merge
as intentional, and this law does not revisit that, only completes it.
`ent`/`device set-area` gained `--clear`. Both flags refuse the shape that
would let them say two things at once: naming a label in both the positional
adds and `--remove`, or passing an `<area>` alongside `--clear`, ends the
command rather than picking a winner (H-25's exclusivity clause, one syntax
over — `refuseAddRemoveOverlap`, `validateAreaTarget`).

**What this law does not claim.** It does not say every command that assigns
something must offer an inverse regardless of cost or of whether HA's own API
has one — `label create`/`area create`/`floor create` already have their
inverse in `label delete`/`area delete`/`floor delete`, because a label or an
area is itself the object being created, and deleting the object it names IS
the unmake. The class this law is about is narrower and sharper: a command
that assigns one object's REFERENCE to another (a label onto an entity, an
area onto a device) where the only existing way to sever that one reference
was to destroy the referenced object for everybody holding it.

**Oracle status: probed 2026-08-01.** Whether `area_id: null` and `labels: []`
actually reach Home Assistant's registry as a clear rather than a no-op or a
rejection was first read off HA core's dev-branch source, which is not evidence
for the version under test. It was then asked directly:
`internal/integration/registry_clear_oracle_test.go` passes against the
`stable` image, which is 2026.7.4 — the same version the reference instance
runs — so the answer covers both profiles. Both registries accept both writes
and read the value back cleared, and the four oracle markers that
stood in for the answer are gone (D-44). The LAW does not depend on the
mechanism — it says the command has to offer an unmake, not that the unmake
must be `area_id: null` specifically — but the CURRENT implementation's proof
does, which is why those markers blocked `make lint` until a container answered
rather than being quietly assumed correct.

- Enforced by: `internal/cmd/ent_unmake_test.go`
  (`TestRunEntSetLabel_RemoveTakesOneLabelOff`, asserting the PARTIAL
  property that distinguishes `--remove` from `label delete` — a second
  entity carrying the same label is untouched;
  `TestRunEntSetLabel_AddAndRemoveSameLabelIsRefused`,
  `TestRunEntSetLabel_NeitherAddNorRemoveIsRefused`;
  `TestRunEntSetArea_ClearRemovesTheArea`, the same partial property for
  `--clear`; `TestRunEntSetArea_AreaAndClearIsRefused`,
  `TestRunEntSetArea_NeitherAreaNorClearIsRefused`),
  `internal/cmd/device_unmake_test.go` (the same six, one registry over);
  sweep cases `TestSweepRemovingOneLabelLeavesTheOtherHolderAlone`,
  `TestSweepClearingOneEntitysAreaLeavesAnothersAlone`
  (`internal/livefire/unmake_test.go`, both profiles, H-26's dry-run-then-confirm
  witness observed throughout).
- Quantified by: `TestUnmakeSurfaceIsClosed` (`dev/surfaces/unmake.manifest`)
  over every leaf command in the live cobra tree named `set-*` — so a fifth
  such command inherits the question the day it is added, rather than
  silently landing outside a hand-picked list of four.

## H-28 — A field that describes the object is read from the instance, never assigned by the branch that built the row

`helper ls` builds its listing from two reads: the companion's per-domain YAML
files, then every remaining helper-domain entity in `/api/states`. The second
branch set `Source: "storage"` on every row it produced. So the column did not
report where a helper is defined — it reported which of hactl's two code paths
had produced the row, and nothing in the output distinguished the two readings.

They agree only while the instance is tidy. A helper domain written inline in
`configuration.yaml` is in no `<domain>.yaml`, the companion's read returns
nothing for it, every helper falls through to the second branch, and all 222
helpers on the reference instance were announced as created in the Home
Assistant UI. Forty-two of those are YAML-defined. The consequence is not
cosmetic: `helper set` and `helper delete` refuse them citing a reason that is
false, and `helper show` 404s under a message naming every file it searched —
none of them the file the helper is in (finding #104).

Home Assistant had already answered. `editable` rides on the same state payload
the entity was being read out of, set by the helper collection itself: true for
a storage collection, false for a YAML one. The fix reads it.

The third arm is the law's real content, and it is H-14 at field level. On a
restored ghost `editable` is ABSENT — the integration no longer provides the
entity, so HA serves the registry entry with `restored: true` and almost no
attributes, which is the state of 10 of the reference instance's 222 helper
entities. Reading absent as false would call every one of them YAML-defined:
a zero value taken for evidence, which is the class WP12 spent its length on.
So an unstated source stays unstated, and the column is empty rather than
confident. `helper show` had already made that choice for a companion predating
the field; this makes it the rule rather than one site's good judgement.

A constant is legal in this position only when it states a property of the
ANSWER rather than of the object — `GET /v1/config/helpers` reads YAML files and
nothing else, so `yaml` on a row that route returned is what the route said, not
what hactl concluded from no other read having claimed the row. That is the
distinction the manifest's one `exempt` line has to make.

- Enforced by: `internal/cmd/helper_test.go`
  (`TestRunHelperLs_SourceFollowsEditableNotTheCodePath`, all three arms —
  `editable:true` → `storage`, `editable:false` → `yaml`, absent → empty —
  watched red on the third and second arms before the fix);
  sweep case `TestSweepHelperSourceIsReadNotInvented`
  (`internal/livefire/helper_family_test.go`), which asks Home Assistant for
  `editable` over the raw API rather than through hactl, because a case that
  sourced its truth from hactl would agree with the defect.
- Quantified by: `TestAttributedSurfaceIsClosed`
  (`dev/surfaces/attributed.manifest`) over every row-type composite literal in
  the tree that assigns a string constant to a field. It is a violation surface
  — zero sites is the goal — so `TestAttributedExtractorFlagsAnInventedField`
  guards the derivation against silently matching nothing. Named constants count
  as literals there: `Source: "yaml"` → `Source: helperSourceYAML` is the first
  tidy-up anyone makes, and a rule matching only string literals would go to
  zero sites and stay there while the invented value survived.

## H-29 — Every request hactl sends carries a policy verdict, and a write command checks its whole plan before its first write

**Phase 2 of the permission policy (`SPEC-permissions.md` §4), shipped in
v2026.11.1.** This entry was written as a draft before its gate was built, as
the checklist above asks; it left draft when every `cmd` line of
`dev/surfaces/policy.manifest` was proven (stage 2b, 2026-11-01) and every read
line was proven or exempt (W-2, 2026-11-05). `TestPolicySurfaceIsClosed`
derives both sets the law speaks about — every request the binary can send,
and every command that can write — and is its row in
`dev/surfaces/invariant.manifest` (D-374).

A policy (D-51 to D-82) is a guardrail against mistakes, so it is only as good
as its coverage: a request the policy never sees is a request it allows. hactl
has no single choke point. It sends Home Assistant websocket commands through
`sendCommand` and through five direct `conn.WriteJSON` calls, REST through
`haapi.Client`, and companion calls through `companion.Client` — which, under
Ingress, rides the very same HTTP transport as HA REST, as
`/api/hassio_ingress/<token>/v1/…`. A mapping written by hand from "the
requests the write commands send" would be the enumeration this file keeps
finding one site short (`dev/surfaces/README.md`'s four defects).

The rule has two halves, one per layer, and both hold **while a profile is in
effect** (D-74). With no `policy.yaml`, or a file that puts no profile in
effect, nothing is checked, nothing extra is sent and nothing is logged —
byte-identical to hactl without a policy (D-58).

**Request layer (the guarantee).** Every request hactl sends is mapped to the
`(resource, verb)` pairs it touches before it leaves the process, from what the
request carries — path, query, body, websocket params — and from what the same
command invocation already read under the same loaded policy (a dashboard's
stored config, a dashboard's id-to-url_path map, an automation's verified
config id, a checked `ref/replace` dry run). Nothing verified is trusted
beyond that invocation and that policy's content hash — under `hactl mcp`, one
process serves many invocations (D-72). One verdict per logical request: never
per retry attempt, never skipped because a retry rebuilt the request; a
redirect hop is mapped again, and a hop that maps differently is refused.
Companion requests are checked once, in `companion.Client` by logical route,
and marked so the shared HTTP transport's hook skips them — on the direct URL
and under Ingress alike (D-74). Before any row is matched, the whole path is
checked: no `.` or `..` segment and no `%2F`/`%5C` anywhere, each `{name}`
placeholder exactly one segment; a request whose path or ids break that or
the policy grammar (D-67, D-68, D-69) is unmappable, and an unmappable write
is refused — never canonicalised. A request the mapping does not know is
refused if it can change anything: every websocket type and every HTTP method
other than GET counts as mutating unless a row says otherwise (E-9); an
unmapped read is refused too from W-2 on (D-145; the gate makes it a build
failure first).

**Command layer (preview parity).** A write command computes its whole plan —
every resource every request of the confirmed run will touch, follow-up writes
included (the orphan registry remove after a delete, `script apply`'s
`script.reload`, `ent rename`'s reference rewrite, a delete's registry
cascade enumerated as a deliberate superset, D-76) — and checks it **in the
preview**, before rendering, and again under `--confirm` before the first
write. A denied write is denied in the dry run and in the confirmed run, with
the same rule named (H-2's pole, applied to the policy). A denied dry run
records no confirm witness, so a `--confirm` that follows it is refused by the
confirm guard first, as today (D-80); parity is asserted with a witness
present. A passing preview promises only that the same policy, registry and
reach allow the confirmed run: `where:` is live, the reach is recomputed and
the file re-read, so `--confirm` may still be refused, and its refusal says
the preview had passed (D-80). Any denial in the plan refuses the whole
command (E-7). The request layer then never refuses a confirmed write that the
command layer allowed; when it does, the command layer's plan was wrong, and
the refusal is an error that names what was already written — never a log
line. The write commands are derived, never hand-listed: every `--confirm`
command, and every entrypoint that reaches a mapped write request without one
(D-80). The local cache is no write: it is derived, rebuildable state, and
`cache clear|refresh` are reads (D-360). A read-only MCP server's write class
is this same set (D-364).

**The pole.** Fail closed, while a profile is in effect: an unmapped mutating
request is denied (an unmapped read too, from W-2 on, D-145), unparseable is
denied, an unanswerable question (Home Assistant unreachable, or answering
with an error, while computing a service call's reach) is denied. Over-deny is
allowed, under-deny is not (D-59).

**Reads (W-2, D-138..D-147, D-82, D-153).** Every read is decided at the request layer
too: what it names itself before it is sent, its answer by the session's
filter before any command decodes it (H-21) — rows dropped, parts masked
`<denied>`, the rows not shown counted in the `hidden by policy` trailer
(an occurrence each time, a thing built from several answers once). The
session's own questions (the facts a write check needs) are never filtered,
nor are a write command's own reads — its plan decides the write (D-82) — and
a save never deletes a dashboard view a read hid (D-153).

**What this law does not claim.** It does not redact what a read is allowed
to return about something else: a raw config file's text, a log message, a
trace's recorded states (D-144, D-142, guardrail D-51). It does not
model what Home Assistant does server-side beyond what hactl can enumerate
from the registries (D-76) — the companion's implicit domain reload, a running
script doing what it does (`SPEC-permissions.md` §8). It does not close the
window between `ref replace`'s checked dry run and its confirmed write: a file
that starts matching in between — a file change between preview and confirm,
two accidents — is written unchecked and reported after the fact, exit 1,
listed in `written` (D-77). It does not cross-check typed writes against the
file they land in, nor file writes against typed entries the change path
cannot name (D-77, phase 4). And it holds against mistakes, not intent: the
token in `.env` can do everything (D-51).

**Enforcement as planned while this law was a draft** (the draft's names; what
was built and watched to fail is under "Enforced by" below — every planned test
exists under its planned name except `TestPreviewRefusesWhatConfirmRefuses`:
the single deny-everything walk over the tree was never written, and preview
parity is proven per family instead, by the `…RefusedByItsPlan` tests,
`TestTypedPlansAreTheSameInPreviewAndConfirm` and
`TestRegistryFamilyRefusesItsPlanNamingTheRule`, D-374):

- `TestPolicySurfaceIsClosed` over `dev/surfaces/policy.manifest`: the request
  set derived from the source (every `sendCommand` type and direct
  `WriteJSON`; every `haapi.Client` path; every companion operation
  `companion.Client` sends (`companion.Endpoints`), plus a scan that no
  `companion.Client` method builds a path outside them) and the command set
  derived from the live cobra tree (every `--confirm` command, plus every
  entrypoint that reaches a mapped write request without one — derived,
  never listed). Unclassified, stale and phantom rows
  fail as on every surface. BUILT in stage 2a (see "Enforced by" below): the
  request set is derived from the hactl binary's own packages (test rigs are
  not product), every file of them whatever its build constraints and every
  package-level initialiser as well as every function; any request built or
  sent outside the request builders — `http.NewRequest` under any import
  name, an `http.Request` literal, a `*http.Client`'s `Do`, a `RoundTrip`,
  resolved by type — is an extractor error, as are a send taken as a value
  rather than called, a websocket write other than `WriteJSON`, and a
  `WriteJSON` message whose type is set after it is built
  (`TestPolicyRequestExtractorRefusesWhatItCannotName`,
  `TestPolicyTypedCheckSeesWhatSpellingCannot`); the command set is the
  `--confirm` commands plus every command whose Run or any hook cobra runs
  around it (PreRun/PostRun, persistent hooks up the tree) reaches a write
  sink over the product's SSA call graph, through interface calls and
  package func variables (`TestPolicyCommandSitesOnAModule`); the
  request lines are also held in lockstep with the classifier's row table
  (`internal/policy/reqmap`) and with `companion.Endpoints`
  (`TestPolicyManifestIsInLockstepWithTheClassifier`), and the command census
  is checked to hold every `--confirm` command plus config show, config
  flow-inspect, mcp and setup, and none of eight read commands — cache
  clear|refresh among them (D-360) — (`TestPolicyCommandCensusFindsEveryWriter`).
  The MCP gate's read/write class is derived from the command tree by the
  same predicate and held to the census in both directions, with no
  exception list (`TestMCPClassIsThePolicyCommandCensus`, D-364); every
  census member has `--confirm` unless it is one of the justified writers
  without it (`TestWriteCommandsHaveConfirmFlag`).
- `TestEveryWriteRequestHasAMapping`: table-driven, one case per mapped write
  row — the request in, the `(resource, verb)` set out; plus the whole-path
  vectors (a dot segment, `%2F`, a placeholder absorbing two segments →
  refused). BUILT in stage 2a: the vectors
  (`testdata/policy/requests/vectors.json`, `dashboard_diff.json`) were
  written from the contract before the classifier existed, and
  `TestEveryPolicyRequestRowHasAVector` holds them to the manifest both ways.
- `TestUnmappedMutatingRequestIsRefused`: under a named profile, a websocket
  type and a POST no row names are refused at the hook, with nothing sent;
  with no profile the same requests are sent unchanged (D-58).
- `TestPreviewRefusesWhatConfirmRefuses`: walks the cobra tree's `--confirm`
  commands under a deny-everything-written profile, with a confirm witness
  present; each preview exits 1 naming the rule, each `--confirm` exits 1 with
  the same rule and nothing written.
- `TestEveryConfirmedRequestIsInThePlan`: each `--confirm` command under an
  allow-all profile against a recording transport; the request layer's
  `(resource, verb)` verdicts are a subset of the command's plan — the test
  that catches a plan one resource short, which a deny-everything profile
  cannot.
- `TestCompanionRequestGetsOneVerdictOnEveryTransport`: a companion write on
  the direct URL and under Ingress yields exactly one verdict and one audit
  line each.
- `TestBrokenPolicyRefusesEveryCommand`: walks the cobra tree and the MCP tool
  list with a broken `policy.yaml`; every command except D-60's exempt list
  (one table, CLI and MCP alike) refuses.
- Docker tier (`make test-int`): one test per verb, plus E-1 fan-out
  (area/label/group targets against `extract_from_target`) and E-7 bulk
  (`ref replace` with one denied file writes nothing).

**Watched to fail** (the step this law owed before it left draft; each was
done, against the tests named under "Enforced by" rather than the draft's
`TestPreviewRefusesWhatConfirmRefuses`): add a
websocket command type to `haapi` without a mapping row — the gate must go red
as unclassified, and at runtime the request must be refused; delete one
command's plan check — `TestPreviewRefusesWhatConfirmRefuses` must go red on
exactly that command; drop one resource from one command's plan (the orphan
registry remove, `script.reload`) — `TestEveryConfirmedRequestIsInThePlan`
must go red on exactly that command.

- Enforced by: TestPolicySurfaceIsClosed over `dev/surfaces/policy.manifest`
  (both sets derived; every line proven or exempt), with the history of how
  each half was built and watched to fail. `label create` was the reference
  command; every other family wired its plan in stage 2b.
  Built in stage 2b core (2026-11-01): the policy is loaded in the root's
  pre-run once per invocation and per MCP call, and only while a profile is
  in effect is a session started and the request gate (`internal/policy/
  reqgate`) installed — TestNoProfileIsByteIdentical, TestNoGateNoChange; the
  hooks — one verdict per logical request before the retry loop
  (TestRESTRequestGetsOneVerdictBeforeItsRetries), nothing sent when refused
  (TestRefusedRESTRequestIsNeverSent, TestRefusedCompanionRequestIsNeverSent),
  a redirect hop mapped again (TestRedirectHopPassesTheGateAgain), a request
  no client decided decided at the transport
  (TestUnmarkedRequestIsDecidedAtTheTransport), every websocket send through
  one gated connection (TestEveryWebsocketSendPassesTheGate), the companion by
  logical route (TestCompanionRequestGetsOneVerdictOnEveryTransport), unmapped
  mutating refused and the same requests sent without a profile
  (TestUnmappedMutatingRequestIsRefused); the session — every write decided
  and audited, reads not (TestRequestLayerDecidesWritesOnly), the reach asked
  and refused when unanswered (TestServiceCallReach), facts per invocation and
  per policy hash (TestFactCacheIsTaggedWithThePolicyHash,
  TestFetchedFactsAreDroppedAfterAWrite, TestObservedFactsAuthorise); the
  command layer — TestLabelCreateRefusedByItsPlan, TestLabelCreateAllowedPlan,
  TestRefusedPreviewRecordsNoWitness, TestRequestLayerRefusalEndsTheInvocation;
  R-12's harness — TestEveryConfirmedRequestIsInThePlan (families register
  their commands) and its watched-to-fail half
  TestUncoveredChecksCatchesAPlanOneResourceShort; D-60's half —
  TestBrokenPolicyRefusesEveryCommand, TestMCPRefusesEachCallOnABrokenPolicy;
  the request half derived for every release target (A-9) —
  TestPolicyRequestSitesCoverEveryReleaseTarget. Built in stage 2b svc
  (2026-11-01): `svc call`, `script run` and `script apply` check their plans
  — every service call through the request layer's own mapping, hactl's own
  script.turn_on and script.reload included (D-73, D-90) —
  TestSvcCallRefusedByItsReach, TestScriptRunPlan,
  TestScriptApplyPlanChecksTheReload, TestServiceFamilyNoProfileIsByteIdentical;
  watched to fail: `script.reload` dropped from `script apply`'s plan went red
  in TestEveryConfirmedRequestIsInThePlan on exactly `script apply`. Built in
  stage 2b, typed family (2026-11-01): `auto|script|tpl|helper` apply, create, delete and
  `auto rollback`/`rollback` check their plans (D-78, D-91, D-92) —
  TestAutoApplyRefusedByItsPlan, TestAutoCreateRefusedByItsPlan,
  TestAutoDeleteRefusedByItsPlan, TestAutoRollbackRefusedByItsPlan,
  TestRollbackRefusedByItsPlan, TestScriptApplyRefusedByItsPlan,
  TestScriptCreateRefusedByItsPlan, TestScriptDeleteRefusedByItsPlan,
  TestTplCreateRefusedByItsPlan, TestTplDeleteRefusedByItsPlan,
  TestHelperCreateRefusedByItsPlan, TestHelperDeleteRefusedByItsPlan; the
  same plan in preview and --confirm (TestTypedPlansAreTheSameInPreviewAndConfirm);
  the plan reads a body as the request layer does
  (TestTypedPlansReadBodiesAsTheRequestLayerDoes); each registered in R-12's
  harness; D-58 for the family against a transcript recorded before the
  wiring (TestTypedWritesWithoutAProfileAreUnchanged). Watched to fail under
  fourteen mutants (an orphan, the reload, the rename's create, a block's
  later items, the delete's id proof, the preview's registry read, the
  helper delete's domain, each dropped or widened). Built in
  stage 2a and watched to fail on 2026-11-01 (a websocket type added to
  `haapi` without a line went red as unclassified; a read command made to
  reach a registry remove went red as a new write command; a manifest line
  removed went red as a classifier row without a line):
  TestPolicySurfaceIsClosed, TestPolicyManifestIsInLockstepWithTheClassifier,
  TestPolicyCommandCensusFindsEveryWriter; the extractor on fixture trees
  (each family injected goes red as exactly one unclassified site; a deleted
  site goes red as stale; test rigs stay out): TestPolicyGateFailsOnANewSite,
  TestPolicyGateFailsOnAStaleRow, TestPolicyExtractorLeavesOutTestInfrastructure,
  TestPolicyExtractorFindsEveryFamily. The request mapping, row by row, from
  vectors written before the classifier (watched to fail against a stub, and
  against the classifier with the D-72 policy-hash check removed):
  TestEveryWriteRequestHasAMapping, TestRedirectHopIsMappedAgain,
  TestDashboardViewDiff; and the implementer's own: TestClassifyWriteRequests,
  TestServiceCallMapping, TestDashboardSaveMapping, TestDiffDashboard,
  TestWholePathRule, TestUnmappedRequests, TestEveryRowHasAVector.
  Built in stage 2b, registry family (2026-11-01): the plans of `ent` and
  `device set-label|set-area`, `area|floor create|delete`, `label delete`,
  `config delete|options|flow-start|flow-step|flow-inspect` and `config show`'s
  probe — each the manual's row, checked in the
  preview and under `--confirm` before the first write, refused naming the
  rule (TestRegistryFamilyPlansAreTheManualsTable,
  TestRegistryFamilyRefusesItsPlanNamingTheRule,
  TestRegistryFamilyRefusalJSONIsThePreviewEnvelope,
  TestConfigShowProbeSkippedWhenDenied; the cache's commands are reads since
  D-360: TestCacheIsReadClassEverywhere);
  the delete cascades planned through the request layer's own mapping
  (D-93: TestRequestChecksIsTheRequestLayersMapping); without a profile each
  preview sends exactly the requests it sent before
  (TestRegistryFamilyWithoutAProfileAsksNothingMore); all eighteen write
  runs registered in TestEveryConfirmedRequestIsInThePlan — watched to fail
  by dropping `area delete`'s cascade and `ent set-label`'s field.
  Built in stage 2b, the multi-target writes (2026-11-01): `ref replace` and
  `ent rename` check the companion's dry run of the rewrite, each change
  placed in the automation, script or template entry its path runs through
  (D-77, R-3; a rewritten id or unique_id is a rename, E-5), before the first
  write, and report a file written outside that plan after the fact (A-7);
  the dash family checks per view (D-66) — TestRefReplaceRefusedByItsPlan,
  TestRefReplaceChecksFileAndDashboardParts, TestRefReplaceIDRewriteIsARename,
  TestRefReplaceUnplaceableChangeFailsClosed,
  TestRefReplaceConfirmChecksADryRunFirst,
  TestRefReplaceReportsAFileWrittenOutsideThePlan,
  TestEntRenameRefusedByItsPlan, TestEntRenameConfirmChecksOncePerInvocation,
  TestDashSaveRefusedByItsPlan, TestDashDefaultDashboardIsOneAddress,
  TestDashReplaceCreateDeleteRefusedByTheirPlans,
  TestBulkWritesWithoutAProfileAreUnchanged (D-58: the same bytes and the same
  requests as before the policy, pinned against the pre-enforcement build),
  the placement itself — TestRefChangeOwners and its siblings in
  `internal/policy/reqmap` — and the six commands registered in
  TestEveryConfirmedRequestIsInThePlan. Watched to fail: dropping the
  dashboard part, the typed owners, the recorded plan, the confirmed run's
  dry-run check, the dash save diff, the default dashboard's canonical id or
  the written-outside-the-plan report each turned these red.
  Built at stage 2b's integration (2026-11-01): `companion wireguard
  config|up|down` check `edit`/`control system:wireguard` in the preview and
  under `--confirm` before the companion is asked (TestWireguardRefusedByItsPlan,
  TestWireguardAllowedRunPostsOnce, TestWireguardWithoutAProfileIsUnchanged,
  registered in TestEveryConfirmedRequestIsInThePlan) — watched to fail with
  `up`'s plan emptied and with `config` checked in the preview only. With this
  every write and cmd row of `dev/surfaces/policy.manifest` is proven; the
  ceiling (45) is the read-deferred-phase3 rows. W-2 (2026-11-05) proved
  every read row (TestEveryReadRowIsEnforced) or exempted it (D-147); the
  ceiling is 0.
  The blind Docker suite written from the contract alone
  (`internal/integration/policy_enforce_test.go`,
  `internal/companiontest/policy_enforce_e2e_test.go`) is green against the
  integrated build and was watched to fail: with the command layer's check
  disabled (`checkWritePlan` returning allowed) all 17 of its tests that
  assert a refusal or an audit line went red (the D-58 and D-60 tests do not
  depend on that check).
  Fix wave after the stage-2b verification (2026-11-01): a `ref replace`
  change is placed in every entry sharing the changed node through a YAML
  anchor (D-104) and in every entry that pulls its file in with an
  `!include` (D-105); a service call needs `control` on every member a
  group or scene among its entities forwards to (D-106) and is checked, for
  denies only, at the typed address of every automation, script, helper or
  template entity it reaches (D-107). Each was a reproduced bypass on the
  Docker rig and is proven there (TestE2EPolicyRefReplaceSharedAndIncludedChangesCLI,
  TestPolicyEnforceForwardedEntities, TestPolicyEnforceTypedControl) and at
  the unit tier (TestRefChangeOwnersPlacesAChangeInEveryEntryThatSharesIt,
  TestRefChangeIncluderOwners, TestSvcCallChecksTheMembersAGroupOrSceneForwardsTo,
  TestSvcCallChecksTheTypedAddressOfWhatItReaches), each watched to fail
  with its placement or check removed.
  The connection rule (D-368, 2026-12-06): the request extractor keyed a
  `WriteJSON` by the literal type of its message whatever it was called on,
  so a raw `*websocket.Conn` dialled in `internal/cmd` and writing
  `config/entity_registry/remove` was classified as that row's existing,
  proven site while bypassing `reqgate` entirely, and a raw `net`/`tls` dial
  was seen by nothing (review lane A, probes A, B, B2, E). Resolved by type
  now: a websocket write is accepted only with haapi's gated `wsConn` as its
  receiver (the raw connection only inside `wsConn`'s own methods), and a
  dial — gorilla's `Dialer` (`DefaultDialer` included), `net.Dial*`,
  `net.Dialer`, `tls.Dial*`, `tls.Dialer` — anywhere but `internal/haapi` is
  an extractor error; a product file no release build compiles is checked by
  spelling, and a test rig is outside the rule because the binary does not
  import it — TestPolicyConnectionRuleCatchesLaneAProbes (each probe passed
  every gate before, and fails against the earlier extractor),
  TestPolicyConnectionRuleKnowsWhereConnectionsBelong.
