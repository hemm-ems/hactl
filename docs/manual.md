# hactl Manual — LLM Usage Guide

> For agents using hactl as a tool. Assumes familiarity with Home Assistant concepts.

## Quick routing

Match the user's question here first and run exactly the listed sequence — complete it before drilling into any single finding.

| User asks | Run, in order | Notes |
|---|---|---|
| "What went wrong?" / "What broke?" | `health`, `log --errors --warnings --unique`, `changes --since 24h` | All three first; `log show <id>` only afterwards. Many operational signals ("skipping X", "no fallback") are WARNINGs, not errors |
| "Daily report" / "Morning check" / "Status" | `health`, `issues`, `log --errors --warnings --unique`, `changes --since 24h` | Summarize per section |
| "Which automation failed?" | `auto ls --failing`; if empty `log --errors --warnings --unique` | `trace show` only when a failure appears |
| "Is <sensor> behaving normally?" | `ent anomalies <id>` | `ent hist <id>` if anomalies found |
| "Why did X turn on?" / "What controls <entity>?" | `ent who <id>`, `ref scan <id>` | `who` = actor history; `scan` = config/dashboard references — inspect hits with `auto show` |
| "Where is <word> used?" | `grep <term>` | substring, config + dashboards |
| "Which entities belong to <concept>?" | `ent ls --pattern '*<term>*'` (ids), `device ls --name <term>`, or the name search under "Filtering & discovery" | `--pattern` matches ids, never display names |
| "Disable / turn on / trigger X" | verify (`auto show` / `ent show`), then `svc call` dry-run | `--confirm` only after the user confirms the plan |
| "Build / change a dashboard" | `ent ls --pattern <topic>`, then `dash create` dry-run | Same confirmation rule |
| "List labels / areas / helpers / scripts" | exactly: `label ls` · `area ls` · `helper ls` · `script ls` | One call, answer. `helper` is not an entity domain — never `ent ls --domain helper` |
| "Am I allowed to …?" | `policy check <kind>:<id> <verb>` | exit 0 allowed, 1 denied; `policy show` lists the rules |

Full command set (family → subcommands):

- `health` · `issues` · `changes` · `log [show <id>]` · `cc ls|show|logs` · `trace show <id>`
- `ent ls|show|hist|anomalies|related|who|set-label|set-area|delete`
- `auto ls|show|cat|diff|apply|create|delete|rollback` · `script ls|show|cat|run|diff|apply|create|delete`
- `helper ls|show|cat|create|delete` · `tpl eval|cat|create|delete` · `svc call`
- `dash ls|show|save|create|delete|resources|grep|replace`
- `device ls|show` · `label|area|floor ls|create|delete` · `stats ls|clear|merge`
- `config entries|show|options|delete|files|file|block|flow-start|flow-step|flow-inspect`
- `grep` · `ref scan|replace|validate` · `cache status|refresh|clear` · `companion status|logs|wireguard`
- `policy show|check|lint|review|activate` · `agent add|ls`

No other commands exist — never invent one. Flags unclear: `<command> --help`; full manual: `rtfm`.

## Mental model

hactl is a read-heavy CLI. Most commands query HA via REST/WebSocket, condense the result, and print compact text. One directory = one HA instance. All state lives in `.env` (credentials) + `cache/` (SQLite + JSONL).

**Token budget:** output is capped at 500 tokens by default — `--tokensmax=N` raises the cap, `0` removes it (details under Output conventions).

## Agent workflows

> **Rule:** Call `hactl rtfm` as the first tool call in every session. It prints the current manual so subsequent calls use accurate command syntax. `hactl rtfm` is uncapped by default — pass `--tokensmax=N` only when you want to truncate it.

### "Why did my automation fail?"
```
hactl auto ls --failing
# if --failing is empty: check the error log for automation names
hactl log --errors --warnings --unique
hactl auto show <id>
hactl trace show <trc:XX>
```

### "Is this sensor behaving normally?"
```
hactl ent hist <id> --since 7d
hactl ent anomalies <id>
```

### "What else is related to this entity?"
```
hactl ent related <entity_id>
hactl ent ls --area <area> --domain sensor
```

### "Which entities belong to <concept>?" (find things by concept)
```
hactl ent ls --pattern '*<term>*'
hactl device ls --name <term>
hactl tpl eval "{{ states | selectattr('name','search','(?i)<term>') | map(attribute='entity_id') | list }}"
```
Pick the query that matches the kind of term you hold: `ent ls --pattern` matches entity_ids only, `device ls --name` matches device display names, and the template resolves entity **display names** — the only query that finds `light.ap_gast_v2_led` when the user says "AP6 Flur LED". Search with the shortest distinctive substring — `heat`, not `heat pump`; names are often localized or vendor-specific. Inspect near-miss candidates (`device show`, `ent show`) before asking the user. `label ls` / `area ls` cover concepts that are organized rather than named.

### "Deploy an automation change"
```
hactl auto diff <id> -f new.yaml
hactl auto apply <id> -f new.yaml --confirm
hactl auto show <id>
```

### "Deploy a script change"
```
hactl script diff <id> -f new.yaml
hactl script apply <id> -f new.yaml --confirm
hactl script show <id>
```

### "Create a new automation / script / helper"
```
hactl auto create -f auto.yaml              # dry-run preview — parses and validates the file
hactl auto create -f auto.yaml --confirm    # create + reload
hactl script create -f script.yaml --confirm
hactl helper create input_boolean -f toggle.yaml --confirm
hactl helper create input_boolean --source storage -f toggle.yaml --confirm   # a UI (storage) helper, no companion
```
`script create` and `helper create` take a mapping with **exactly one top-level key — the id** (`my_toggle:` with `name:`/`icon:` nested under it); a bare `name:`/`icon:` mapping is rejected. That id becomes the entity's object id, so it must be one HA can use: lowercase letters, digits and single underscores, not starting or ending with one. `helper create` refuses anything else, and refuses a domain outside its eight (nine with `--source storage`), before it plans or sends anything. `tpl create` takes an entity item or a full block instead (see Templates). If HA does not confirm the reload, the command says so — a written file HA never read produces no entity.

### "Delete an automation / helper"
```
hactl auto delete <id>                      # dry-run preview — errors if <id> is not real
hactl auto delete <id> --confirm            # delete + reload
hactl helper delete <id> --confirm                 # a YAML helper, wherever it is written
hactl helper delete input_boolean.<id> --confirm   # by entity_id; a storage (UI) helper is backed up first
```
Before deleting a helper, find what still points at it — a deleted id leaves every reference dangling, and the delete itself does not look everywhere:
```
hactl ref scan input_boolean.<id>    # config files, ESPHome node files, config-entry options, dashboards
hactl ent related input_boolean.<id> # entities whose config entry names it (a group, min/max or template helper made in the UI)
```
`ref scan` names what it searched; what it cannot see (an ESPHome id built by substitution, a `bayesian` helper's observations) is listed under References.

The preview names what would go (the alias, the domain, the entity_id). Deleting also removes the entity's registry entry, so the id does not linger as an `unavailable` ghost — see "Ghost entities". An automation or script whose config is already gone is a ghost: `auto delete` and `script delete` refuse it in the preview and name `hactl ent delete <entity_id>`, which removes what is left.

### "Organize entities with labels"
```
hactl label ls
hactl label create "Solar" --icon mdi:solar-power
hactl ent ls --pattern 'sensor.solar_*'
hactl ent set-label sensor.solar_power solar
hactl ent set-label sensor.solar_power --remove solar    # take it back off this one entity
hactl auto ls --label solar
```
Positional labels are always ADDED — `set-label` never replaces an entity's or device's existing labels, so repeated calls accumulate. `--remove <label>` (repeatable) is the other half: it takes one or more labels back off the target named, and may be combined with positional labels to add and remove in the same write, but the same label cannot be named on both sides. This is deliberately narrower than `label delete <id> --confirm`, which removes a label from EVERY entity, device and area that carries it — `--remove` touches only the one target the command names.

### "Find and act on a group of automations"
```
hactl auto ls --pattern victron
hactl svc call automation.turn_off -d '{"entity_id":"automation.victron_charge"}'
hactl auto ls --label victron
```
`svc call` is dry-run by default: it prints the planned call without executing. Repeat with `--confirm` only after the user confirms the plan; the final `auto ls` verifies the result.

### "What went wrong recently?" / "What broke?"
```
hactl health
hactl log --errors --warnings --unique
hactl changes --since 24h
```
Complete all three before drilling into a single entry with `log show` — breadth first, depth only where the sweep flagged something.

### "Show me the daily report" / "Morning check" / "Status summary"
```
hactl health
hactl issues
hactl log --errors --warnings --unique
hactl changes --since 24h
```
Run all four, then summarize per section: system health, open issues, errors, notable changes.

### "Build a dashboard" / "Design or modify a dashboard"
```
hactl ent ls --pattern <topic>
hactl dash create --url-path <path-with-hyphen> --title "<title>"
hactl dash save <url_path> -f dash.json
hactl dash show <url_path>
```
One discovery call, then stop. `dash create` and `dash save` are dry-run by default: they preview without writing. Present the dry-run plan and wait for the user's explicit confirmation before repeating a command with `--confirm`. The original request ("build me a dashboard") is not that confirmation.

---

## Setup

Your instance is normally configured already — verify with `hactl health`. Instance selection: a directory with a `.env` (`HA_URL`, `HA_TOKEN`) is one instance; select it with `--dir <path>` or `HACTL_DIR`, otherwise hactl walks up from the current directory and falls back to `~/.hactl/default/`.

If hactl cannot connect: `hactl companion status` prints a one-screen connectivity diagnostic and **exits 1 when the companion is not usable**, naming the cause it observed — a token HA rejected, an `HA_URL` that redirects to another origin, or nothing answering at all. Human-facing installation and troubleshooting live in `docs/setup.md`.

---

## Command Reference

### Setup & health

```bash
hactl setup                   # interactive first-time setup: prompts for HA_URL + HA_TOKEN, writes .env in the current dir (or --dir)
hactl setup --url http://ha:8123 --token <token>   # non-interactive (agents/scripts); --token - reads from stdin; --force overwrites
hactl health                  # HA version, state, recorder, location, timezone, error count
hactl health --json            # same as structured JSON
hactl issues                  # active HA repairs/issues, every severity incl. WARNING (domain, severity, fixable, ignored, breaks_in)
hactl issues --all            # also include ignored (dismissed) issues
hactl changes --since 24h     # logbook: what changed recently (state changes, auto triggers)
```

`changes` reads the logbook of every entity. It asks for at most 24 hours per request,
one request after another, and it refuses a `--since` above `7d` unless `--allow-heavy`
is passed. A long window on a busy instance is a lot of work for Home Assistant, and HA
finishes the work even when hactl has stopped waiting (#195).

### Automations

```bash
hactl auto ls                             # table: id, state, area, labels, runs_24h, errors, last_err, last_triggered, name
hactl auto ls --failing                   # only automations with recent errors
hactl auto ls --pattern 'ess_*'           # glob/substring on object id, entity_id, config id or alias
hactl auto ls --label victron             # filter by label name (substring)
hactl auto ls --restored                  # only "ghost" automations (restored from registry, no live config)
hactl auto show climate_schedule          # config summary + last 5 traces with stable IDs
hactl auto cat climate_schedule           # the automation's remote YAML, verbatim (no header)
hactl trace show trc:a7                   # condensed trace (trigger → condition → action, pass/fail)
hactl trace show climate_schedule         # the automation's most recent run, by any of its identifiers
hactl trace show trc:a7 --full            # raw trace JSON
```

The run-count column is named for the window it counted: `runs_24h` by default,
`runs_1h` under `--since 1h`. It counts **runs**, not triggers: a trigger blocked by its conditions never
entered the actions and does not count — it appears in `auto show`'s trace table as
`result: failed_conditions`. An errored run still counts, with the failure reported in
`errors`. The two reconcile — `runs_24h` equals the trace rows *not* marked
`failed_conditions` — whenever HA still holds the window's history (it keeps the last 5
traces per automation; `runs_24h` comes from the uncapped logbook). `script ls`'s
`runs_24h` is a plain invocation count: script conditions are steps inside an
already-running sequence, so nothing gates a start from being counted.

`last_triggered` is when the automation last entered its actions (for a script: last
started), as Home Assistant's own attribute says. It is part of the state, so it costs no
extra request and does not depend on `--since`. It is empty (`null` in `--json`) for an
automation that never ran. Home Assistant restores the value after a restart, and after an
unclean shutdown it can be up to 15 minutes behind.

`name` is the name Home Assistant shows (`friendly_name`). That is the name set in the UI
(entity registry) if there is one, and otherwise the config `alias:`. Observed on HA 2026.11:
after a rename in the UI, `friendly_name` is the new name, for automations and scripts alike.
The `alias:` is then shown nowhere in the state, but hactl still resolves it: the entity
registry keeps it as the entity's original name, so `auto show "<alias>"` and `auto show
"<new name>"` name the same automation (D-297).

**The run count costs Home Assistant work, so it is bounded.** HA runs a logbook query to
completion even after hactl gives up on it. One unbounded `--since 30d` read once used up
the memory of a 4 GB instance and restarted it (#195). The read is therefore bounded in
four ways:

- **Only the rows you list.** `auto ls` and `script ls` ask the logbook only about the rows
  they print, after `--pattern`, `--label`, `--failing` and `--restored` have been applied.
  A narrow filter is a small query.
- **In small pieces.** Each request asks about at most 24 hours. The ids are sent in
  chunks, and the requests run one after another.
- **Never sent twice.** A logbook request is not retried. If a piece fails, nothing more is
  sent, `runs_*` falls back to the trace count, and stderr says so.
- **At most 7 days.** A `--since` above `7d` is refused before anything is sent. Pass
  `--allow-heavy` to read further anyway. The same cap applies to `changes`.

A window longer than the recorder keeps (`purge_keep_days`, 10 days by default) counts only
what the recorder still holds.

**Automation identifiers:** every command that takes an automation — `auto
show|cat|diff|apply|delete|rollback`, `trace show` — accepts any of its
interchangeable names: the config `id:`, the name (the `name` column; after a rename
in the UI that is the new name), the config `alias:` (also after such a rename), the
entity_id, or the entity_id's object id (the `id` column of `auto ls`). Copy an identifier out of
any listing and it works in the next command. The config `id:` is the canonical
one hactl prints (`auto ls --json`'s and `auto show --json`'s `config_id`, `auto create`'s result);
`--pattern` matches all forms. `auto ls --json` carries `config_id` on every row — `""` for an
automation without one, a restored ghost included — while the text table keeps its columns; it is
the id a policy's `automation:` rules name (see Policy).

**When an identifier names nothing, or more than one thing** — the same for the `auto`,
`script` and `tpl` families (D-298):

- **Nothing matches:** the command says `no <automation|script|template> matches "<ref>"`,
  names what it compared the reference against, and adds `did you mean <x>?` for up to
  three close spellings. It never sends a guessed address to Home Assistant and reports
  HA's 404 as the answer.
- **Two match** (one automation's alias is another's object id, say): the command refuses,
  lists each candidate by its canonical id and entity_id, and picks none. Pass the
  canonical id.
- **Another family's id** (`script cat automation.x`): refused, naming the command that
  takes it (`hactl auto cat automation.x`).

A write command resolves first and its preview prints the resolved canonical id (the
config id, the script's config key, the template's unique_id) beside the entity_id, so a
resolution is visible before `--confirm`.

`auto show` summarizes; `auto cat` prints the stored config itself, so it is what
you feed back into `auto diff -f` / `auto apply -f`. It needs the companion.
Output is YAML by design — `--json` does not change it; the full list of
commands `--json` does not reach is under Output conventions.

Condensed trace format:
```
trc:a7  automation.climate_schedule  2026-04-16 09:42  FAIL
 1 trigger  time         09:42:00
 2 cond     state==home  true
 3 cond     tmpl         FAIL  → 'unknown' not float
 X action   service_call skipped
```
`X` = skipped. Stable trace IDs persist in `cache/ids.json` for follow-up calls.

### Automations — create & delete

```bash
hactl auto create -f new_auto.yaml              # dry-run (default, no write)
hactl auto create -f new_auto.yaml --confirm    # create via companion + reload
hactl auto delete climate_schedule              # dry-run
hactl auto delete climate_schedule --confirm    # delete via companion + reload
```

Requires hactl-companion. YAML file format matches HA automation config (id, alias, trigger, condition, action).

A confirmed create prints the automation's live `entity_id`. Home Assistant derives it from the alias, not from `id`, so the two can disagree: when the entity's object id (the part after `automation.`) is not the config id, the result adds `note: live entity_id (automation.<x>) differs from config id (<id>)`. When they agree there is no note.

### Scripts

```bash
hactl script ls                    # table: id, state, area, labels, runs_24h, errors, last_err, last_triggered, name
hactl script ls --pattern kino     # glob/substring filter
hactl script ls --label energy     # filter by label name (substring)
hactl script ls --failing          # only scripts with recent errors
hactl script show kino_start       # config summary + last 5 traces
hactl script cat kino_start        # the script's remote YAML, verbatim (needs companion)
hactl script run kino_start        # dry-run: verify the script exists + preview
hactl script run kino_start --confirm  # execute via script.turn_on
```

**Script identifiers:** every command that takes a script — `script
show|cat|run|diff|apply|delete` — accepts any of its interchangeable names: the config key
(the script's top-level key in scripts.yaml), `script.<key>`, the entity_id — also one
renamed in the UI, which then is no longer `script.<key>` — its object id (the `id` column
of `script ls`), or its name (the `name` column, or the config `alias:`). hactl maps an
entity_id to the config key through the entity registry, where Home Assistant files a
script under its config key (D-84, D-295). The config key is the canonical id: it is what a policy's `script:` rules name and
what Home Assistant files the script's traces under, so `script show` finds the traces of a renamed
script too, and `script ls` counts them (`errors`, `last_err`, and `runs_24h` when the logbook has
no answer) on the renamed row. `script show` names the config key on a `config key:` line under its
header only when it differs from the entity's object id (a script renamed in the UI); `script show
--json` always carries `config_key` beside `id` (the object id, unchanged) and `entity_id`. If the registry cannot be read, the key forms still work and a not-found says
the registry was not read. Not found, ambiguous and another family's id: as for automations.

`state` column: `off` = idle, `on` = currently running. `script cat` prints the
`scripts.yaml` top-level-key form (`kino_start:` → definition), which is exactly
what `script apply -f` accepts back.

**What `executed` means.** It is Home Assistant's verdict: HA started the script
and answered the call with success. HA does not check that the entities a step
targets exist — a step aimed at a missing entity does nothing, the call still
succeeds, and the script's trace shows a finished run without an error. The one
place HA says so is its log, as a warning that does not name the script.
`script run --confirm` reads that log once, right after the call returns, and
passes each such line through verbatim:

```
executed script.pg_core_script
warning: Home Assistant logged during this run: Referenced entities input_boolean.pg_core_flag_b are missing or not currently available
```

Under `--json` the same sentence is in `warnings`, and the exit code stays 0 —
the script did run. If the log cannot be read, the run says `warning: could not
read Home Assistant's log to check for missing targets: <reason>`; the absence
of a warning is never taken as proof that nothing was missing. The check has
limits: it sees only steps that ran before the call returned (anything after a
`delay` or `wait` runs later — `hactl log --warnings` and the traces in `script
show` cover those); a matching line another caller caused in the same moment is
reported too, which is why it says "logged during this run"; and an instance
whose `logger:` is set above `warning` logs nothing, so there is nothing to
report. The dry run runs nothing and cannot know.

Home Assistant's log groups these lines. Every missing reference is logged
from one place, so the log keeps them as one entry with one time — the latest
— and up to five different sentences, and a repeated sentence does not move
within it. When that entry holds one sentence, the run passes it through as
above. When it holds several, the log says that one of them was logged during
the run but not which, and the run says exactly that, naming them all:

```
warning: Home Assistant logged during this run one of these lines, and its log does not say which: Referenced entities input_boolean.a are missing or not currently available; Referenced entities input_boolean.b are missing or not currently available
```

"During this run" is measured on Home Assistant's clock: from HA's own time
stamp on the script's state in its answer to the call. If that answer carries
no state of the script, there is no start to measure from, and the run says
`warning: could not check Home Assistant's log for missing targets: its answer
to the call carries no state of script.<id> to time the run by` instead of
guessing.

### Scripts — create & delete

```bash
hactl script create -f new_script.yaml             # dry-run
hactl script create -f new_script.yaml --confirm   # create via companion + reload
hactl script delete kino_start                     # dry-run
hactl script delete kino_start --confirm           # delete via companion + reload
```

Requires hactl-companion. YAML file format matches HA scripts.yaml (top-level key = script ID).

### Entities & history

```bash
hactl ent ls                              # all entities
hactl ent ls --pattern 'sensor.wp_*'      # glob/substring on entity_id (automations: also config id + alias)
hactl ent ls --domain sensor              # filter by domain
hactl ent ls --area living                # filter by area name (substring)
hactl ent ls --label energy               # filter by label name (substring)
hactl ent ls --restored                   # only "ghost" entities (restored from registry, no live entity)
hactl ent ls --platform hue               # filter by integration (registry platform, exact)
hactl ent ls --device "Wozi TV"           # filter by device (id, or name substring)
hactl ent ls --dead 7d                    # only entities with no valid state for 7 days (+ undecided ones)
hactl ent show sensor.wp_vl               # state + key attributes + area + labels + ownership (platform, unique_id, config_entry_id) + attribute count
hactl ent show sensor.wp_vl --full        # + all attributes
hactl ent hist sensor.wp_vl --since 7d    # ~50 resampled datapoints (time/value)
hactl ent hist sensor.wp_vl --resample 5m # override bucket size
hactl ent hist sensor.wp_vl --attr brightness  # track attribute instead of state
hactl ent hist sensor.wp_vl --since 90d --stats                 # long-term statistics (kept forever): mean/min/max per period
hactl ent hist sensor.meter --since 365d --stats --period month  # sum statistics: consumption (change) + meter reading per period
hactl ent hist tibber:energy_consumption_x --since 30d --stats   # external statistic ids (as printed by `energy show`)
hactl ent anomalies sensor.wp_vl          # gaps (>1h), stuck (>2h/24h), spikes (z>3)
hactl ent related sensor.wp_vl            # related automations, device siblings, every entity in the same area
hactl ent who light.kitchen --since 7d    # who/what changed it: per-event + counts summary
hactl ent rename sensor.old sensor.new            # dry-run: registry rename + reference count
hactl ent rename sensor.old sensor.new --confirm  # rename + rewrite every reference (needs companion)
hactl ent delete automation.old_x                 # dry-run: is it a ghost, who references it
hactl ent delete automation.old_x --confirm       # remove the ghost's registry entry
hactl ent delete --restored --domain automation   # dry-run: every ghost automation
hactl ent delete --restored --pattern 'sensor.old_*' --max 20 --confirm
```

`ent ls` also names who owns each entity, from the registries it already
reads (no extra request): `platform` (the integration, e.g. `hue`, `mqtt`,
`template`) and `device` (the device's user-facing name: the name you gave it,
else its own). `--json` adds `device_id` and `config_entry_id`; the text table
keeps the two readable columns. An entity with no registry entry (state only)
has no platform and no device, so `--platform` and `--device` never match it;
a device the active policy profile may not read leaves `device` and
`device_id` empty. `--platform` matches the platform exactly, ignoring case;
`--device` matches the device id exactly, or a substring of either device
name. `--area`, `--label`, `--platform` and `--device` need the entity
registry: when it cannot be read, `ent ls` fails rather than answer as if
the filter were not there.

`--dead <dur>` (at most `30d`) lists the entities that had no valid state for
the whole window, plus the ones hactl cannot decide, never fewer. Valid means
anything but `unavailable`, and anything but `unknown`, except for the domains
whose state is a "last used" time and `unknown` until first use (`button`,
`input_button`, `scene`, `event`, `notify`, `image`, `tts`, `stt`,
`wake_word`, `conversation`, `ai_task`, `infrared`, `radio_frequency`): a
never-pressed button is healthy. Two columns say why, `dead` (`yes`, or `?`;
JSON `true` / `null`) and `dead_reason`:

| `dead_reason` | dead | means |
|---|---|---|
| `ghost` | yes | a restored state with no live entity behind it (`--restored`) |
| `unchanged` | yes | invalid now, and unchanged since before the window opened |
| `no_valid_state` | yes | the recorder covers the window, and every state in it is invalid |
| `unrecorded` | ? | the recorder has no rows for it (excluded from the recorder, purged, never recorded) |
| `partly_recorded` | ? | the recorder's rows start after the window opened; what came before is unknown |

`last_changed` alone cannot answer this: Home Assistant resets it on every
restart. hactl decides what it can from the states it already holds and asks
the recorder only about invalid entities that changed inside the window, and
only about the part of the window before that change (since then the entity
has had the state it has now). Home Assistant finishes a history query even
after hactl stops waiting (#218), so each request is kept small:

- **In small pieces.** A request covers at most one day of the window and at
  most 50 entity-days (50 entities over a day, more over a shorter window, never
  more than about a hundred ids). The newest day goes first, and an entity found
  alive is not asked about again. Each request asks for minimal rows without
  attributes, and for changes of the state only.
- **One after another, sent once.** If a request fails or times out, nothing
  more is sent and the command fails, naming the batch (`batch 2 of at most 9`)
  and its window. It never answers for half the entities, and it never repeats
  a request.
- **At most 7 days, at most 100 requests.** A `--dead` above `7d`, or one that
  would take more than 100 requests, is refused before the recorder is asked
  anything; the refusal says how many entities and requests it would take.
  Narrow the listing (`--pattern`, `--domain`, …) or the window, or pass
  `--allow-heavy` to read it anyway. `device delete`'s idle guard reads the same
  way, without the cap: it asks about one device's entities.

A `?` row is not a dead one: check it with `ent hist <id>`, which reads the
same recorder.

`ent rename` is the one-command form of "rename the entity, then `ref replace`
its references": the registry entry is renamed first (the authoritative
object), then every literal reference in config files and dashboards is
rewritten in the same pass. Only registry entities can be renamed. If the
rewrite half fails after the registry half succeeded, the error names the
completed half and the idempotent remediation (`ref replace <old> <new>
--confirm`). Requires hactl-companion; `--allow-partial` mirrors `ref
replace`. It searches what `ref replace` searches, ESPHome node files and
config-entry options included, and also the energy configuration (as `ref
scan` reads it), and writes what `ref replace` writes: a reference in an
ESPHome node, a helper's options or the energy configuration is counted apart
in the preview (`references` is what the rename rewrites,
`unwritable_references` and `unwritable` what it found and cannot write — an
energy reference reads `energy: <path> (change it in the Energy dashboard)`,
e.g. `energy: device_consumption[0].stat_consumption`) and refuses the run
without `--allow-partial` — a confirmed run refuses **before the registry
update**, so nothing is renamed. With `--allow-partial` the registry entry and
the config and dashboard references are renamed, and the others are reported
`skipped: <reason>` for you to change by hand; hactl never writes the energy
configuration, so pick the new entity in the Energy dashboard's settings. An
energy configuration that cannot be read refuses the run as an unread
dashboard does (`--allow-partial` proceeds and names it: the preview's `unread`,
the report's `partial sweep:` line); none set up is nothing to search. Under `--json`, the dry run is
one plan object; a confirmed run returns the reference report (registry success
is the exit code).

`ent delete` removes the registry entry of a **restored ghost** (see "Ghost
entities") and nothing else: an entity HA reports `unavailable` with
`restored: true`, so no integration, automation, script, template or helper
provides it any more. Each entity is checked first, and refused when it is not
a ghost:

| entity | `ent delete` |
|---|---|
| live (any other state) | refused: it has an owner, and HA would register it again on the next reload; the refusal names the owner's delete (`auto delete`, `script delete`, `tpl delete`, `helper delete`, `config delete`) |
| restored, its config entry `loaded`, or no config entry, or one that no longer exists | deleted |
| restored, its config entry in any other state (`setup_retry`, `setup_error`, `not_loaded`, …) | refused: the integration is down, not gone — it comes back when the integration does; fix it, or remove the integration with `config delete` |
| no registry entry, or disabled (HA writes no state for it) | refused |

Before it deletes, it runs the **reference search** — the one `device
delete`, `config delete` and `stats clear` run too (D-284, D-285). It searches
every place a reference to an entity can sit that hactl reads: the config files,
the ESPHome node files under `esphome/` and the helpers' config-entry options
(all three through the companion, as `grep` searches them), the energy
configuration (every string of it, under any key — `stat_energy_from`,
`stat_consumption`, `stat_rate`, `included_in_stat`, …), and every dashboard. A
reference blocks the delete — it would dangle afterwards — unless you pass
`--force-refs`. Each hit is named by where it sits, so the source is in the
name: `automations.yaml: [3].triggers[0].entity_id`, `esphome/garage.yaml:
sensor[0].entity_id`, `config_entry:01J… (min_max "Living room avg"):
options.entity_ids[0]`, `energy: device_consumption[13].stat_consumption`,
`dashboard Overview: views[0].cards[2].entity`; `ref scan <id>` lists them all.

When the search could not read everything — no companion, a file the companion
skipped, a truncated answer, an energy configuration that could not be read, a
dashboard that could not be read — the delete is refused unless you pass
`--allow-partial`. Two things are **not** a partial search: an instance with no
energy configuration (the Energy dashboard was never set up, or the energy
integration is not loaded) has nothing there to search; and a companion older
than the `sources` parameter searches the config files alone — the check then
says it searched only the config files and dashboards (and the energy
configuration, which hactl reads itself), the reach every delete had before.
The preview's `references` line says what the search found and over what. A
file the companion skipped is named there as an exception, and every other
file was still searched and its hits count: `none found in the config files
except esphome/bad.yaml (unparseable), esphome/, the helpers' options, the
energy configuration and 4 of 4 dashboard(s)`. Only when the companion could
not be asked at all, or capped its answer, does the line start `only` and say
`config files unread: <reason>`. A skipped file is named once, however many
requests the search took (a long list of ids is searched in chunks).
A skipped file whose text does not contain any id being deleted cannot hold a
reference to it, so it does **not** make the search partial and needs no
`--allow-partial`; it is still named, as unread, in the line's closing
parentheses: `none found in the config files, esphome/, … and 4 of 4
dashboard(s) (esphome/bad.yaml unread (unparseable) but its text does not
contain sensor.x)` (with several ids: `… contains none of the 3 ids`). The
companion checks the raw bytes, ignoring case, so this is broader than the
search itself; a file it cannot check (a denied file, a config file that names
an include) still counts, and so does every skip from a companion older than
this check.
`not_searched` says what the search cannot see: the options of config entries other than
helpers (the companion's term search reads the 17 helper domains alone;
`ref scan` reads every entry), config-entry data and subentries, ids an ESPHome
node builds by substitution, blueprints, custom_components, the registry and
states — `ent related <id>` lists the config entries Home Assistant itself
records as using an entity.

Name the entities, or pick ghosts in bulk with `--restored` plus
`--domain`, `--pattern` or `--max` (`--restored` alone is refused: every
ghost of the instance at once is not a selection). `--max N` refuses a run
that would delete more than N instead of cutting it. With named entities, one that is refused refuses the
whole run; in bulk, refused ghosts are listed as kept, with the reason. The
confirmed run reads the states and the registry again right before it
deletes, and reads the registry back afterwards; an entry still there is
reported.

There is no undo through hactl. HA keeps a tombstone of the entry: if an
integration ever provides the same unique_id again, the entity comes back with
its old entity_id, area, labels and name (a tombstone without a config entry is
purged after 30 days). The recorder history stays.

The new id is judged before the plan is printed, by HA's rule rather than by a
dot check: `<domain>.<object_id>`, lowercase letters, digits and underscores,
no leading, trailing or doubled underscore — and the **same domain** as the old
id, because HA refuses a cross-domain rename (`switch.x` for an
`input_boolean`). Those are the two answers HA gives at confirm time
("Invalid entity ID", "New entity ID should be same domain"), so the preview
gives them first.

`ent hist` auto-resamples to ~50 points. For binary/non-numeric entities the timeline shows time/state/duration, one row per **state run** — consecutive records reporting the same state are one row lasting until the state actually changes, and an `unavailable` gap splits the run rather than being spanned. Anomaly detection runs client-side on cached history.

`ent hist` reads the recorder's **raw state history**, which Home Assistant
purges after `purge_keep_days` (default 10 days). When the history does not
reach back to the start of `--since` and long-term statistics do, the output
ends with a `note:` naming where the history starts, whether the statistics
cover the whole window or where inside it they start, and the `--stats` command
to run (under `--json` the note goes to
stderr; the JSON document is unchanged). No note means the history covers the
window, or no statistics reach further.

`--stats` reads Home Assistant's **long-term statistics** instead: hourly
aggregates kept forever, for entities with a `state_class` (and for external
statistics such as `tibber:…`, which are not entities). Without `--period` the
finest of `hour`/`day`/`week`/`month` giving at most ~50 rows over `--since` is
used; `--period 5minute` (short-term statistics, kept like the raw history) and
`--period year` must be asked for. A **mean** statistic (temperature, power)
renders `mean`/`min`/`max`; a **sum** statistic (energy/gas/water meters)
renders `change` — the consumption within that period — and `state`, the meter
reading at the period's end. The header names the period and unit. Periods
are Home Assistant's calendar buckets (days, Monday weeks, months in HA's time
zone), and `--since` cuts the first one: a `week` row starting before the
window aggregates only the part of that week inside it, so its `change` is not
a whole week's consumption. Under
`--json` each row carries `start`, `end` and every field Home Assistant
returned (`null` where it has none). `--stats` cannot be combined with `--attr`
or `--resample`; `--period` requires `--stats`. Ids are matched lowercase, as
Home Assistant writes them. A missing statistic is an error that says which
case it is — no such entity; an entity without a `state_class` (HA compiles
statistics only for those — run `ent hist` without `--stats`); or an entity
WITH one that still has none (the recorder holds no rows for it, or it is
under an hour old) — and names statistics under a neighbouring id
(`sensor.x` ↔ `sensor.x_2`), where a renamed entity's old rows live. An empty
window on a statistic that exists is an empty list followed by a `note:` with
the newest row's time and a `--since` that reaches it (stderr under `--json`).
Statistics outlive their entity: `ent hist` on a deleted entity, and an
`ent hist` whose history request fails (a long window over a busy sensor can
exceed `--timeout`), end with the `--stats` command that answers instead.
`ent show` says whether an entity has long-term statistics (`statistics: mean
°C`, `sum kWh`, or `none`).

`ent show` closes with `attributes: N total; use --full to see all`. `N` is the
entity's **whole** attribute count, not the number withheld — the four it always
shows (`friendly_name`, `unit_of_measurement`, `device_class`, `restored`) are
included in it.

**An empty answer means the entity was quiet, never that it was mistyped.**
`ent hist`, `ent who` and `ent anomalies` fail — like `ent show` — when the
entity has no live state *and* nothing recorded in the window, because those two
cases are indistinguishable from a typo. An entity that was deleted but still
has recorder history reports that history as before. `--resample` must be a
positive duration; `0m` and negative values are refused rather than ignored. A
`--resample` bucket is the width it says: buckets are that wide, there are as
many as it takes to cover the recorded span, and a bucket holding no samples
produces no row — so a gap in the history stays a gap rather than being closed
up.

`ent show`'s `changed_by:` line and `ent who` answer the same question — who or what changed this entity — through **one shared resolution**: the logbook's answer when it has one, the state's own `context` otherwise, and every answer names its source (`source: logbook` | `source: state context`). The sources are not equal: the logbook knows the proximate cause (`Automation: <alias>`, `Script: <id>`, `Device: <name>`, `User <name>`), while the state context carries only the propagated user id — it can name the human who started a causal chain but never the automation that acted.

**Logbook-excluded entities.** HA's logbook permanently excludes "continuous" sensors — any `unit_of_measurement`, `state_class`, or numeric `device_class` — and the `counter`, `image`, and `proximity` domains: for those it answers `[]` forever even though the entity changes. Both commands say so instead of silently disagreeing: `ent show` renders `changed_by: <actor> (source: state context; excluded from logbook — <reason>)`, and `ent who` states the exclusion and gives the same state-context fallback. An excluded entity is **not** a quiet one: `no changes for <id> in the last 24h (source: logbook)` is a verified zero for an entity the logbook covers.

`ent who` aggregates per-event attribution over `--since` with a counts summary (`Jan: 12, Automation 'Sunset lights': 5, ...`). `--json` returns `{events, summary, window, source, logbook_excluded}` — the flag distinguishes an excluded entity from a quiet one by fields, not emptiness, and an excluded entity carries a top-level `changed_by` fallback; `ent show --json` mirrors this in `changed_by`, `changed_by_source`, `logbook_excluded`. Resolving user UUIDs to names needs an admin token; without one raw UUIDs appear while automation/script/device attribution keeps working. The `changes` command's `who` column is the same per-event label as a raw logbook feed, so excluded entities never appear there either.

`ent who` answers who *changed* an entity; to find what is *wired to* change it, run `ref scan <entity_id>` — every automation, script, and dashboard referencing it — then inspect each hit with `auto show` (enabled? recent traces?). Note that listings print entity_ids without display names, and a display name can share no token with its id (`light.ap_gast_v2_led` ↔ "AP6 Flur LED"): `ent show` prints the name, and the name search under "Filtering & discovery" resolves name → entity_id.

### Devices

```bash
hactl device ls                           # device_id, name, area, labels, entity count
hactl device ls --pattern '*heat*'        # glob/substring on device ID or name
hactl device ls --area basement           # filter by area name or ID
hactl device ls --label heat_pump         # filter by label name or ID
hactl device ls --dead 7d                 # only devices whose entities were all dead for 7 days (+ undecided)
hactl device show summt_heizung           # device profile, identifiers + registered entities
hactl device set-area summt_heizung basement            # dry-run (device by ID or name)
hactl device set-area summt_heizung basement --confirm  # place the device in the area
hactl device set-area summt_heizung --clear --confirm   # remove the device's own area
hactl device set-label summt_heizung heat_pump --confirm # add label(s) to the device
hactl device set-label summt_heizung --remove heat_pump --confirm # take one back off
hactl device delete old_plug                      # dry-run: what Home Assistant would remove with it
hactl device delete old_plug --confirm            # remove the device (refused while it is in use)
hactl device delete old_plug --idle 14d --confirm # judge "in use" over 14 days instead of 7
hactl device delete old_plug --ignore-idle --confirm # remove it although it was in use, or cannot be judged
hactl device delete old_plug --force-refs --confirm  # remove it although an automation or dashboard names one of its entities
```

`device ls --dead <dur>` judges a device by its enabled entities that have a
state, with `ent ls --dead`'s rule: alive when any one is alive, dead
(`all_entities_dead`) when every one is dead, undecided (`?`) when none is
alive and some are undecided (`entities_undecided`) or when it has no such
entity at all (`no_stateful_entity`). A device the recorder is asked about
costs no more than its entities do, and `device ls --dead` reads the recorder
in the same small requests, under the same `7d` / 100-request cap and
`--allow-heavy`, as `ent ls --dead`.

Placing the **device** in a room is the normal HA pattern: a device's area is
inherited by every one of its entities that has no own `area_id` (H-8), so one
`device set-area` moves all of them at once — `ent set-area` is the per-entity
exception for overrides. `set-label` merges into the device's existing labels.
Both are dry-run by default; the preview resolves the device (ID or name) and
the area/label, so a typo is an error, not a plan.

Pass exactly one of `<area>` or `--clear` to `set-area` — naming both, or
neither, is refused before anything is read. `--clear` removes the device's OWN
area (its entities without an own `area_id` then have none to inherit, unless a
new `set-area` gives it one); it does not touch any other device, which is what
distinguishes it from `area delete`. `set-label --remove <label>` (repeatable)
is the same shape for labels: it takes one label off THIS device alone, and may
combine with positional labels to add and remove in the same write, but the
same label cannot be named on both sides.

`device delete` removes a device from the registry the way the UI's "Delete"
does, by asking the device's integration to let it go
(`config/device_registry/remove`). **Home Assistant removes the rest itself,
and the preview lists it:** the device's child devices (a power strip's
outlets), and every entity of the device's own config entry on any of them —
registry entry and state alike (`entities_removed`). An entity another
integration attached to the device (a template helper, say) is kept and only
loses its device (`entities_detached`; it loses the area it inherited from the
device too, H-8), and a device that was linked `via` this one loses that link
(`via_unlinked`). hactl removes nothing else and reads both registries back
afterwards; the result names what went and warns about anything still there.

It refuses, preview and `--confirm` alike, before anything is written — in
this order, so the first refusal that applies is the one you see (a policy
denial comes before all three):

- **when the integration cannot remove single devices** (its config entry's
  `supports_remove_device` is false — `demo` and ESPHome among them) and has
  no removal of its own that `device delete` sends (ZHA's is; see below). The
  refusal quotes Home Assistant (`Config entry does not support device
  removal`) and names the alternative: for ESPHome, remove the node's config
  entry (`hactl config delete <entry_id>`); for Z-Wave JS, Xiaomi Aqara and
  Guardian it names the integration's own removal, which `device delete` does
  not send yet (and which, sent by hand, skips these checks); otherwise remove
  the whole integration (`config delete`) or use the integration's own UI.
- **when something still references an entity it would remove.** It runs
  `ent delete`'s reference search (config files, ESPHome node files, helpers'
  options, the energy configuration, every dashboard) for each entity in
  `entities_removed`, disabled ones included — not the detached ones, which
  stay. A reference blocks the remove — it would dangle afterwards — unless you
  pass `--force-refs`; `ref scan <id>` shows where. A search that could not
  read everything refuses unless you pass `--allow-partial`. Both flags, and
  what counts as partial, are `ent delete`'s, and the search is the same one.
  The preview states what it found and over what (`references`) and what it
  cannot see (`not_searched`).
- **when the device is in use.** Every enabled entity HA would remove with it
  is judged over `--idle` (default `7d`, at most `30d`) by `ent ls --dead`'s
  rule: an entity that had any valid state in the window is in use, and one
  the recorder cannot answer for (`unrecorded`, `partly_recorded`) cannot be
  proven idle — both refuse, naming the entities. A device with no such entity
  has nothing in use. `--ignore-idle` skips the judgement; the preview then
  says it was skipped.

One refusal cannot be foreseen: the integration may still say no when asked
(`Failed to remove device entry, rejected by integration`). Nothing is removed
then, and the error says so verbatim.

**A ZHA (Zigbee) device goes through ZHA.** ZHA has no registry removal, so
Home Assistant refuses `config/device_registry/remove` for it; ZHA removes a
device with its own action, `zha.remove`, which asks the device to leave the
network, forgets it, and then has Home Assistant drop it from the registry —
the same registry removal, so the same child devices and entities go with it.
`device delete` sends that action for a ZHA device, behind the same preview
and the same three refusals. The preview adds the call it will make
(`removal: zha.remove (ieee <ieee>)`; the IEEE address is the device's `zha`
identifier, which `device show` prints) and its own undo: **re-pair the
device** — when it joins again, Home Assistant restores its old id, name, area
and labels from the registry's tombstone. It also refuses, before anything is
sent, what ZHA would refuse or silently ignore: a ZHA group (remove the group
in ZHA's settings instead), a device without an IEEE address, the coordinator
(every other ZHA device is linked via it; ZHA never removes it), and a ZHA
config entry that is not loaded (Home Assistant answers `ZHA is not loaded, so
this action cannot be performed`).

The policy checks it as what it is: the call (`control service:zha.remove`)
and the device delete it causes, cascade included — so a profile that forbids
either refuses it. `--confirm` sends `zha.remove` **once and never retries
it**; a 5xx answer may still have reached ZHA, and the error says to check
`device ls` before sending it again. ZHA answers before Home Assistant removes
the device from the registry, so hactl then reads the registries for up to
**30 s** until the device and the entities it takes are gone. Gone: the result
says `status: removed` and warns about anything left behind, as above. Still
there after 30 s: the result says `status: requested` — **requested, not yet
gone (check `hactl device ls`)** — and the command exits 1; it never reports a
removal it did not see. ZHA also answers without an error for an address its
gateway does not know, which is why the registry, not the answer, decides.

**There is no undo.** Home Assistant keeps a tombstone of the device: if the
integration reports the same device again — rediscovery, a reload, an MQTT
publisher with retained discovery topics does so at once — it comes back with
its old id, area, labels and name. A device ID that names no device (or
names a pre-2026 composite device, which `device ls` no longer lists) is
refused like any unknown device.

LLM workflow for area assignment: discover the device with `device ls`, inspect its entities with `device show`, preview `device set-area <device> <area>`, then repeat the exact command with `--confirm` only after the user confirms the device and target area. Use `ent set-area` only when a single entity must differ from its device.

### Registry: labels, areas, floors

```bash
hactl label ls                            # label_id, name, color, description
hactl label create "Energy" --color red --icon mdi:flash --description "Power consumers"  # dry-run
hactl label create "Energy" --color red --icon mdi:flash --confirm                          # actually create

hactl area ls                             # area_id, name, floor (name), labels
hactl area create "Kitchen" --icon mdi:silverware-fork           # dry-run
hactl area create "Kitchen" --icon mdi:silverware-fork --confirm  # actually create
hactl area delete kitchen --confirm       # delete (dry-run without --confirm)

hactl floor ls                            # floor_id, name, level, icon
hactl floor create "Ground Floor" --icon mdi:home-floor-0 --level 0           # dry-run
hactl floor create "Ground Floor" --icon mdi:home-floor-0 --level 0 --confirm # actually create
hactl floor delete ground_floor --confirm # delete (dry-run without --confirm)

hactl label delete old-label --confirm    # delete a label (dry-run without --confirm)

hactl ent set-label sensor.wp_vl energy                # dry-run: preview merged labels
hactl ent set-label sensor.wp_vl energy --confirm      # assign label(s) (by ID or name)
hactl ent set-label sensor.wp_vl --remove energy --confirm  # take one label back off
hactl ent set-area  sensor.wp_vl living_room            # dry-run
hactl ent set-area  sensor.wp_vl living_room --confirm  # set entity area
hactl ent set-area  sensor.wp_vl --clear --confirm      # remove the entity's own area
```

Labels and areas are applied via the entity registry (dry-run by default; `--confirm` to apply). Multiple labels can be passed to `set-label` at once.

`set-label` and `set-area` can also UNDO what they assign — H-27, "every assignment a command can make, it can also unmake." `set-label --remove <label>` (repeatable) takes one or more labels off the one entity named, leaving its other labels and every other entity's copy of the same label untouched; it may combine with positional labels to add and remove in the same call, but a label cannot be named on both sides — that is refused rather than resolved by picking a winner. `set-area --clear` removes the entity's own area the same way; pass exactly one of `<area>` or `--clear`. Before this, the only way to take a label off one entity or clear one entity's area was `label delete <id> --confirm` or `area delete <id> --confirm` — both instance-wide: they strip the value from every entity, device and area that carries it, not just the one a caller meant.

**Names.** `label`/`area`/`floor create` refuse a blank name (empty or whitespace only) before contacting HA, in dry-run and with `--confirm` alike. Home Assistant would accept it: an empty name mints a record with an empty `area_id`/`floor_id`/`label_id`, and every command of that family then fails — `ls`, `create` and `delete` together, because each has to list the registry first — until the record is removed outside hactl. A name that merely carries surrounding spaces (`" Kitchen "`) is a real name and is sent verbatim.

**`floor --level`** is optional and `0` is a value, not an absence: `--level 0` is stored as level 0 (HA's ground floor), a negative level is a basement, and omitting the flag leaves the floor with no level at all.

### Write path (automations)

```bash
hactl auto diff climate_schedule -f new.yaml          # diff local vs remote
hactl auto apply climate_schedule -f new.yaml          # dry-run (default, no write)
hactl auto apply climate_schedule -f new.yaml --confirm  # write + reload
hactl auto rollback                                    # dry-run: preview the backup that would be restored
hactl auto rollback --confirm                          # undo last backup
hactl auto rollback climate_schedule --confirm         # undo specific automation

```

**Safety:** `apply` and `rollback` without `--confirm` are always a dry-run and write nothing (no backup files either). The candidate's trigger/condition/action blocks are validated against HA's real config schema (WS `validate_config`) in both dry-run and confirm mode — an invalid config aborts before anything is written. On `--confirm`, a backup of the current config is saved to `backups/` before the write. The result names it (`backup: <path>`; `details.backup` under `--json`), and that is the only place it is reported: nothing about the backup goes to stderr at the default log level.

**What the diff means, and what a write changes.** Both sides of the diff are the YAML text: the stored entry as `auto cat` prints it, and the file you pass. A confirmed apply writes **that file's bytes** into `automations.yaml` and leaves every other entry byte-identical — so key order and formatting are part of the diff, because they are part of what lands. Start from `hactl auto cat <id> > new.yaml` and edit; a hand-written file in a different style diffs as changed, and honestly so. `changed_lines` counts the `+`/`-` lines. If the entry cannot be spliced, the response says `reformatted: true` and the run warns that other entries' formatting may have moved.

**Identity: the file's `id:` must be the target's config id.** A write replaces the target's entry with the file, so a file carrying another `id:` would not edit the automation you named — it would replace it with a different one, under a different config id. `apply` therefore refuses a file whose top-level `id:` differs from the target's config id, is missing, or is not a string (an unquoted number — quote it), and refuses it in the dry run already: exit 1, the error on stderr, empty stdout, nothing validated or written, no diff printed. `hactl auto cat <id> > new.yaml` starts you with the right id. The error names both ids and the deliberate paths:

```
file new.yaml has id "pg_other", not the config id of the automation it would replace ("pg_target"): writing it would replace pg_target with a different automation. To give the automation a new config id, run `hactl auto create -f new.yaml`, then `hactl auto delete pg_target`; to rename its entity, run `hactl ent rename`
```

A file without one reads `file new.yaml has no id, not the config id …`; a number reads `file new.yaml has id 1700000000000 (a number — quote it), not the config id …`. `rollback` applies the same rule to the backup it would restore, against the id it would restore it to: `backup <path> has id "pg_other", not the config id of the automation it would restore ("pg_target") …`, with the same paths. Nothing changes for a file whose `id:` matches.

Both commands need **hactl-companion**: they write through its single-entry route. HA's own automation endpoint re-serializes the entire `automations.yaml` on every write, so there is deliberately no fallback — without a companion these two commands refuse rather than reformat the file.

### Write path (scripts)

```bash
hactl script diff kino_start -f new_script.yaml
hactl script apply kino_start -f new_script.yaml             # dry-run (default, no write)
hactl script apply kino_start -f new_script.yaml --confirm   # write via companion + reload
```

Requires hactl-companion. Input may be UI-style script YAML (`alias`, `sequence`, `mode`, ...) or `scripts.yaml` top-level-key form (`kino_start: ...`). Confirmed applies validate the candidate `sequence` against HA's action schema before writing and save a local backup under `backups/`.

### Templates — create & delete

```bash
hactl tpl create -f sensor_tpl.yaml                  # dry-run
hactl tpl create -f sensor_tpl.yaml --confirm        # create via companion + reload
hactl tpl create -f binary_tpl.yaml --domain binary_sensor --confirm  # non-default domain
hactl tpl create -f trigger_block.yaml --confirm     # trigger-based (full block, see below)
hactl tpl cat my_template_uid                        # the entry's remote YAML, verbatim
hactl tpl cat sensor.room_temp                       # the same, by the entity_id
hactl tpl delete my_template_uid                     # dry-run
hactl tpl delete my_template_uid --confirm           # delete via companion + reload
```

**Template identifiers:** every command that takes a template entity — `tpl
cat|delete` — accepts any of its interchangeable names: the `unique_id` as template.yaml
holds it, the `unique_id` the entity registry holds (a block with a `unique_id` of its own
prefixes its entities' there: `<block>-<entity>`), or the entity_id. hactl maps the
entity_id through the entity registry (platform `template`); the `unique_id` in the file is
the canonical id, and the preview of `tpl delete` prints it beside the entities it removes
(D-296). A template made in the UI (Settings → Helpers) is a config entry, not an entry in
template.yaml: `tpl` refuses it and names `hactl config show <entry_id>` and
`hactl config delete <entry_id>`, which own it. An entity the registry holds under another
integration is refused with that integration's name. An entity the registry files under a
template unique_id that no template file holds is not found, and the error names that
unique_id. Not found, ambiguous and another family's id: as for automations.

Requires hactl-companion. Default domain is `sensor`. A full block may declare
any template entity domain (sensor, binary_sensor, number, select, button,
weather, light, switch, cover, fan, lock, vacuum, alarm_control_panel, event,
image, device_tracker, update).

**Each domain has its own required keys, and the `state:` example below is only
correct for `sensor` and `binary_sensor`.** Home Assistant validates a template
entry *asynchronously*, during the reload that follows the write: an entry that
fails its domain schema is logged and skipped while the reload itself still
succeeds. So a write can be reported as done, be byte-clean in the file, and
still never become an entity — `hactl log --component config` is where the
reason appears. Give the domain what it requires:

| domain | required beyond `name`/`unique_id` |
|---|---|
| `sensor`, `binary_sensor` | `state` |
| `number` | `set_value` (an action block) |
| `select` | `options` — **a Jinja template string, never a YAML list** |
| `button` | `press` (an action block) |
| `image` | `url` |
| `update` | `installed_version`, `latest_version` |
| `event` | `event_type`, `event_types` |
| `lock` | `lock`, `unlock` (action blocks) |
| `light`, `fan` | `turn_on`, `turn_off` (action blocks) |
| `vacuum` | `start` (an action block) |
| `weather` | `condition`, `humidity`, `temperature` |
| `switch`, `cover`, `device_tracker`, `alarm_control_panel` | nothing — every key is optional |

`select` is the one the example above actively misleads on: `options` is the
only list-shaped field in the schema that is not a list. Write
`options: "{{ ['alpha','beta'] }}"`, not `options: [alpha, beta]`.

There is no Jinja syntax pre-check either — an unterminated `{{ ...` is written
and reported the same way a valid one is.

The `-f` file is either a **bare entity item** (state-based; placed into a block
for `--domain`) or a **full block** for trigger-based / multi-domain entries. In
HA's `template:` schema the trigger lives at the *block* level, never inside the
entity — a trigger nested in an entity item is rejected with guidance:

```yaml
# trigger_block.yaml — a full block
triggers:
  - trigger: state
    entity_id: sensor.source
sensor:
  - name: Sampled
    unique_id: sampled
    state: "{{ trigger.to_state.state }}"
```

`--domain` applies only to the bare-item form; it is ignored for a full block
(the block declares its own domains). Deleting the last entity of a trigger
block removes the whole block, so no orphan trigger is left behind.

### Helpers

```bash
hactl helper ls                                      # list all helpers
hactl helper ls --domain input_boolean               # filter by domain
hactl helper ls --pattern guest                      # filter by helper id (glob/substring)
hactl helper ls --name "Guest Mode"                  # filter by display name (substring)
hactl helper show guest_mode                         # id + domain + source header, then the YAML definition
hactl helper show input_boolean.anwesenheit_flur     # storage helpers: address them by entity_id
hactl helper cat guest_mode                          # the same YAML with no header (pipe-friendly)
hactl helper create input_boolean -f toggle.yaml             # dry-run
hactl helper create input_boolean -f toggle.yaml --confirm   # create via companion + reload
hactl helper create input_boolean --source storage -f toggle.yaml --confirm  # a storage (UI) helper
hactl helper delete guest_mode                       # dry-run
hactl helper delete guest_mode --confirm             # delete via companion + reload
hactl helper delete input_boolean.anwesenheit_flur --confirm  # a storage helper: backup, then delete
```

Supported domains: input_boolean, input_number, input_select, input_text, input_datetime, counter, timer, schedule; `--source storage` also takes input_button. The YAML route (the default) requires hactl-companion; the storage route talks to Home Assistant only.

`helper ls` shows a **source** column, and `show`/`cat` report it too:

- `yaml` — defined in a YAML file Home Assistant loads: the domain's
  `!include` file, a member of an `!include_dir_merge_named` directory,
  `configuration.yaml` when the domain is written there inline, or a package.
  `create` appends to an `!include` file; `delete` removes the helper from
  wherever it is written.
- `storage` — created in the HA UI (or by `helper create --source storage`),
  which is how most helpers on a real instance exist. `cat` output for a
  storage helper carries a leading `# source: storage` comment; it is still
  valid YAML.

`show`, `cat` and `delete` take either address for either source (D-343): the
bare id (`anwesenheit_flur`, a YAML helper's key) or the entity_id
(`input_boolean.anwesenheit_flur`). For a YAML helper renamed in the entity
registry, the entity_id is the one the registry holds now; `<domain>.<key>`
also still names it. A bare id that two domains share is refused as ambiguous;
the entity_id names one.

**Which route a create takes is the caller's choice** (D-239): `--source yaml`
(the default) appends to the domain's helper file through the companion;
`--source storage` creates the helper in Home Assistant's own store, the way the
UI does, over the WebSocket — no companion, and it works whatever
`configuration.yaml` looks like. hactl never switches route by itself; when the
YAML route is refused because the domain is written inline, the refusal names
`--source storage`.

A storage create uses the same `-f` file. Home Assistant mints the helper's id
from its name, so hactl creates it with the file's key as its name — the id,
and the entity `<domain>.<key>`, are then the key — and, when the file's `name:`
differs, sets the display name in a second write that resends every field
(Home Assistant's update replaces the item, D-240). The dry run refuses a key
whose address is taken, because Home Assistant would not fail: it would create
`<key>_2` or `<domain>.<key>_2` instead (D-241). Taken means: `<domain>.<key>`
is in the states or the entity registry, `<domain>/list` holds an item with
that id, or the registry holds an entry of platform `<domain>` with unique_id
`<key>`. `--confirm` checks again right before it writes. The result reports
the entity_id Home Assistant registered (a warning if it is not
`<domain>.<key>`). If the second write fails, the helper exists under its key as
name: the result says so and what failed, and the exit is non-zero. Fields are
passed through as written; Home Assistant's own schema refuses an unknown key or
a missing required one (`input_number` needs `min` and `max`), and hactl prints
its message.

**Deleting a YAML helper** (D-343): `helper delete` removes the helper's entry
from the file that defines it, whichever of the four that is. The preview asks
the companion to make every check the delete makes, writing nothing, and prints
the file — and, for an entry kept under a key (`configuration.yaml`, a
package), the lines that would go. A delete the companion would refuse is
refused in the preview, with the same message `--confirm` would print. An entry
under a key is cut the way `config block-rm` cuts a block: its own lines and the
comment lines directly above it, nothing else; the cut is proven before it is
written, `check_config` runs before and after, the file is backed up to
`.hactl_backups/` first, and a cut that adds a config error is undone. The last
helper under its domain key leaves the key empty (`timer:`), which Home
Assistant loads as no timers. The companion then reloads the domain, and Home
Assistant removes the entity and its registry entry with it; a registry entry
still there afterwards (the reload failed) is removed by hactl. `config
block-rm` still refuses a helper and names `helper delete`, because a helper is
removed as one entry, with its reload and its registry cleanup. A companion too
old to preview a delete answers `helper show` without a file; the preview then
cannot ask it, and says so.

**Deleting a storage helper** (D-243): `helper delete` takes it by bare id or by
entity_id when the companion resolves it as `source: storage`. Without a
reachable companion, an entity_id is deleted as a storage helper directly — an
entity_id that is not a storage helper is then refused, naming what it is. Before the delete, hactl
writes the helper's definition to `backups/helpers/` in the instance directory,
as a `-f` file, and prints the path: `hactl helper create <domain> --source
storage -f <backup> --confirm` makes it again, with the same entity_id. Home
Assistant removes the entity's registry entry and state with the helper; the
result confirms both are gone.

`helper delete --confirm` names the helper's domain in its request — the domain
the dry run resolved and printed — so a slug that exists in two helper domains
is deleted in exactly that domain, with or without a policy (D-123).

`helper create`'s dry run checks everything `--confirm` does, in the order that
answers cheapest first: the domain is one of the eight it writes (nine with `--source storage`) (`script`,
`automation` and `template` are HA domains but not helper domains); the id is
one HA can turn into an entity; and `configuration.yaml` has a `<domain>:` key
which `!include`s a file (the YAML route only). If the domain is written
**inline** in `configuration.yaml` instead, no YAML create can append to it, and
the preview says so with the same message `--confirm` would — rather than
planning a create that cannot happen — and names `--source storage`. The id check is stricter than the companion, deliberately: HA
validates a helper file as a whole, so one unusable key stops every helper in
that file from loading.

The `-f` file must be a **keyed mapping with exactly one top-level key** — the
helper id — not a bare definition:

```yaml
# toggle.yaml
guest_mode:
  name: Guest Mode
  icon: mdi:toggle-switch
```

A bare `name:`/`icon:` mapping is rejected by the dry run as well as by
`--confirm`: the file must be a mapping with exactly one top-level key, the
helper id, with `name:`/`icon:` nested under it.

### Templates & services

```bash
hactl tpl eval '{{ states("sensor.temperature") | float * 2 }}'
hactl tpl eval -f my_template.j2          # read from file

hactl svc call light.turn_on -d '{"entity_id":"light.kitchen","brightness":200}'
hactl svc call light.turn_on -d '{"entity_id":"light.kitchen","brightness":200}' --confirm
hactl svc call weather.get_forecasts -d '{"entity_id":"weather.home","type":"daily"}' --return --confirm
hactl svc call light.turn_on -d @payload.json --confirm
```

Templates evaluated server-side by HA's Jinja engine — semantically correct, including `states()` and custom filters.

`tpl eval` is also the discovery escape hatch — set questions in one call instead of a listing sweep:

```bash
hactl tpl eval "{{ states | selectattr('name','search','(?i)<term>') | map(attribute='entity_id') | list }}"
hactl tpl eval '{{ area_entities("living_room") | list }}'
hactl tpl eval '{{ label_entities("energy") | list }}'
```

`area_entities`, `device_entities`, `label_entities`, and `integration_entities` resolve membership; `states | selectattr(...)` filters on any attribute (display name, device_class, …) and is the only way to search entities by display name.

`svc call` is dry-run by default and prints the planned call; `--confirm` executes it (only after the user confirmed). `--return` prints the service response for services that support `return_response` (e.g. `weather.get_forecasts`, `calendar.get_events`). `-d @file.json` reads the payload from a file and avoids shell quoting.

The dry run judges the **payload**, not just the service name, against HA's own service registry — an undeclared field or a malformed `entity_id` ends the command, because HA answers both with 400. Two payload shapes are worth naming:

- **`-d '{"target":{"entity_id":…}}'` is refused.** The `target:` wrapper is automation/script YAML syntax, which HA flattens before calling the service; a service call takes `entity_id`/`device_id`/`area_id`/`label_id`/`floor_id` at the top level.
- **A targeted service with no target reaches nothing.** The preview says so (`targets: none — …`); HA selects no entity when none of the five selector fields is present. `"entity_id":"all"` is the opposite and the preview says that too.

**`--data` must be a JSON object**, or left out (which sends `{}`), with or without a policy: `null`, a list, a string, a number or a boolean is refused in the dry run already — exit 1, nothing on stdout, nothing sent — as `invalid --data: want a JSON object ({…}), got null` (D-122). Malformed JSON stays `invalid --data JSON: <parser error>`.

What the preview does *not* refuse: an `entity_id` naming an entity that does not exist (HA accepts it and changes nothing), and any payload for a service whose registry entry documents no fields — `script.<name>` takes arbitrary keys as script variables.

A confirmed call reports what HA attributed to it: `changed: light.kitchen`, or `changed: none reported`. Read that as HA's own answer, not as proof of a miss — a service that acts asynchronously (`automation.trigger`) reports no change either.

### Energy

```bash
hactl energy show                         # what the Energy dashboard measures: sources + tracked devices
hactl energy show --json                  # same, as {configured, sources[], device_consumption[]}
```

One row per statistic feeding the dashboard (`type` grid/solar/battery/gas/water,
`direction`, `statistic`), plus the individually tracked devices — the joins to
run before touching anything (`ent show <statistic>` answers who owns it).
`direction` is what that statistic means for that source type, in HA's own
terms: grid `consumption`/`return`, solar `production`, battery
`discharge`/`charge`, gas and water `consumption`, and the whole-home meter
(`home`, HA 2026.11 and later) `consumption`. Only a generative source
reads `production`; a source type this build does not know reads `unknown`
rather than a guess. An
instance whose Energy dashboard was never set up says exactly that (`--json`:
`{"configured": false}`) — HA answers an error for missing preferences, so an
empty dashboard and a missing one are never conflated. Read-only; there is no
write half and no raw WS passthrough (D-12).

### Statistics

```bash
hactl stats ls                                    # every long-term statistic: statistic_id, source, unit, issues HA's validation reports
hactl stats ls --issue units_changed              # only statistics with that issue type (no_state, units_changed, entity_no_longer_recorded, …)
hactl stats ls --orphaned                         # statistics no entity owns, with status orphaned | referenced | unproven, where they are referenced, and kept: energy
hactl stats clear --orphaned                      # dry-run: which orphaned statistics would be cleared, which kept and why (energy: with months, first/last month, change)
hactl stats clear --orphaned --pattern 'sensor.old_*' --max 20 --confirm
hactl stats clear sensor.old_temp --confirm       # named ids: all or nothing
hactl stats clear --orphaned --include-energy     # only when the owner asked for it: also empty/trivial energy and cost statistics
hactl stats clear --orphaned --wait 30m --confirm # wait up to 30 min per chunk of 50 on a large database
hactl stats merge sensor.old_meter sensor.new_meter  # dry-run: continue the old sensor's history under its successor's id
hactl stats merge sensor.old_meter sensor.new_meter --confirm
hactl stats merge --undo <backup>                 # dry-run: restore the new id's statistics from the backup a merge wrote (--confirm to apply)
```

**`stats clear` and `stats merge` (with `--undo`) are experimental** (D-355):
their output and behaviour may change between releases; always dry-run first
and read it; keep the backup path it prints. Both say so in `--help`, on one
stderr line per run, and as `"experimental": true` in `--json` (the plan and the
result; a policy refusal keeps its own keys). `stats clear` writes no backup —
nothing of hactl's brings a cleared statistic back.
`stats ls` is not experimental.

Long-term statistics are the hourly aggregates HA keeps forever — also after
the sensor they were compiled from is gone, which is what HA's Developer Tools
→ Statistics page reports as `no_state`. `stats ls` lists every statistic with
the issue types `recorder/validate_statistics` reports for it; it never counts
rows. Reading a statistic's values is `ent hist <id> --stats` (D-47).

A statistic is **orphaned** (D-258) when all of these hold: HA reports
`no_state` for it; the entity registry has no entry for the id — a *disabled*
entity is `no_state` too, because HA writes no state for it, and it still owns
its statistics; it is the recorder's own (never an external `domain:name`
statistic an integration imports); and nothing names it — `ent delete`'s
reference search finds nothing: not the energy configuration (every string in
it, under any key), not a config file, ESPHome node or helper's options
(companion), not a dashboard. `stats ls --orphaned` lists the statistics that
pass the first three, with `status`:

| status | meaning |
|---|---|
| `orphaned` | nothing references it; `stats clear --orphaned` clears it |
| `referenced` | the `references` column names where (`energy: …`, a config file, `esphome/…`, `config_entry:…`, `dashboard …`); kept unless `--force-refs` |
| `unproven` | nothing found, but the search could not read everything (no companion, a skipped file, an unreadable dashboard or energy configuration, or rows a policy hid) |

The `kept` column (`--json`: `"kept": "energy"`, otherwise `null`) marks an
**energy or cost statistic** (D-346): `stats clear` keeps it whatever its
status. It is decided from the metadata alone, any of: `has_sum` (a meter or a
cost: state_class `total`/`total_increasing`), a unit HA classes as `energy`
or `volume` (Wh, kWh, GJ, m³, L, …), or a currency unit (`EUR`, `€`, any
three-capital code, and a price like `EUR/kWh`). Old energy series are kept so
they can be merged into their successor; that every counter with a sum is kept
too is deliberate.

Statistics of registered entities are not listed; a note counts them. Other
issue types (`units_changed`, `entity_no_longer_recorded`,
`state_class_removed`, …) are listed by `--issue` and never cleared by
`--orphaned` (D-260).

`stats clear` deletes the rows and the metadata. **Named ids** are all or
nothing: one that is refused refuses the run. Refused: an id HA has no
statistic for; a registered entity's statistics — delete the entity first
(`ent delete`), there is no override; an id with a live state (HA compiles it
again); and a referenced one unless `--force-refs`. **`--orphaned`** clears the
orphaned statistics and lists every other `no_state` statistic as kept, with
the reason (`registered`, `disabled`, `live`, `referenced in …`);
`--pattern` narrows it, `--max N` refuses a run that would clear more than N
instead of cutting it.

**Energy and cost statistics are kept** (D-346), with named ids and with
`--orphaned` alike: a named one refuses the run, `--orphaned` lists it as kept.
The reason reads `energy — <why>; <summary>; deleting it is the owner's
decision`, and it is meant literally: an agent leaves the statistic alone and
reports it. The summary says whether the series holds anything — `months`
(how many months have rows: HA reports no row count, so this is the count
hactl can read cheaply), `first_month` and `last_month` (month precision), and
`change` (how much the sum moved over the whole series, in its unit; HA counts
the first row's sum from 0, so a series that sits at a nonzero sum is not
zero). `--json` carries it per statistic under `energy`. `--include-energy`
also clears a protected statistic that is **empty or trivial** — no rows, or a
change of exactly 0 in every month — and only when the owner asked for it; a
statistic with data is kept even then, and nothing in hactl clears it. Its
rows are read 50 statistics per request, and only for the protected ones the
run decides about; a statistic whose rows could not be read is not trivial.

The reference search is `ent delete`'s (the energy
configuration is one of its sources, so it is searched for every delete, not
only here): a search that could not read everything refuses the run unless
`--allow-partial`, and the preview's `not_searched` names what it cannot see.

The preview says how the run will send what it clears (`chunks: 4 (at most 50
statistics each), sent one at a time; …`). The confirmed run reads everything again right before it
clears, then clears in chunks of 50, one request at a time. HA answers a clear
once it has run, or after 10 seconds with a timeout while the clear stays
queued; either way hactl reads the metadata back until the chunk is gone, and
sends the next chunk only then. On a large recorder database one chunk can take
minutes. hactl waits up to `--wait` (default `10m`) per chunk and prints a
progress line to stderr while it waits. HA offers no completion signal to wait
on instead: `recorder/info`'s backlog does not count the clear that is running.
A chunk still there after `--wait`, an error answer, or a read-back that fails
three times in a row ends the run: no further chunk is sent, and a `stopped:`
line says why.

The result reports each statistic as `cleared`, `queued` (HA took it, not yet
confirmed gone), `failed`, `not_sent` (the run stopped before its chunk) or
`kept`. It always closes with the summary line, followed by a `resume` line when
something is left to send again:

```
summary: cleared 50 · queued (unconfirmed) 50 · failed 0 · not sent 100 · kept 3
resume: hactl stats clear --orphaned --confirm
```

With `--orphaned` the resume command repeats the selection (and `--pattern`,
`--wait` and the other flags passed), which picks up whatever is still there,
queued statistics included until HA has finished them. For named ids it names
only the ones not sent or failed; a queued one may be gone by then, so check it
with `hactl stats ls --pattern <id>`. `--json` carries the same counts in
`counts`, the reason in `stopped` and the command in `resume`. When the output
cap (`--tokensmax`) cuts a long run, the summary and resume lines (and, in the
preview, the count and the chunking) are still printed after the cut. The run
exits non-zero when anything is not confirmed cleared. There is no undo: only a
backup taken before has the rows. External statistics can be cleared by name
without a policy profile (the integration may import them again); under a
profile they have no address and are always refused (D-257).

#### Merging a statistic

A sensor that was replaced — a new integration, a renamed device — leaves its
history under the old id. `stats merge <old> <new>` continues it under the new
one: afterwards `<new>` holds the hours of both. Experimental, see above.

What it does with a sum (energy, water, cost): the new series' running total
moves up by the old one's at the handover, and the hours only the old series
has are imported below it. **The handover hour** — the one hour both may hold,
when the swap happened inside it — counts what both recorded, as HA showed each
of them. So the merged total is old + new, and the dry run prints all three;
check them against what `ent hist <id> --stats` says before you confirm. A mean
(temperature, power) has no running total: the old hours are copied with their
mean, min and max. Units of one class are converted to the new id's (an old
series in Wh, a new one in kWh). Several handovers back and forth are one merge.

The dry run's lines: `fill` the hours it would import; `shift_new` from which
hour on the new sums move and by how much; `handover_hour`; `enters` where a
series begins or comes back from a gap and what that counts (`UNUSUAL`: far
more than its usual hour — HA shows the same spike today; look at it first);
`restarts` a meter that began again at zero at the splice; `decreases` drops
inside a series, which are its own and stay as they are.

Refused, and there is no flag for any of it (D-351):

| refusal | why |
|---|---|
| an external statistic (`domain:name`) on either side | the integration that owns it writes its recent hours again and again, over what was merged |
| a sum with a mean; units Home Assistant cannot convert | they are not one quantity |
| the series ran in parallel: more shared hours than the handover's | two sensors measured the same thing, merged it counts twice |
| nothing to fill | the old series has no hour the new one lacks |
| the sum drops at the splice and that is no clean restart | a correction or a restart — hactl does not guess; correct it in Developer Tools → Statistics, then merge |
| an hour Home Assistant has not finished | a row imported there makes HA's hourly compile fail, and every statistic in the house loses that hour. The current hour always, the one before it until 10 minutes past; the message names the time from which the same command runs (D-350) |

The new sensor may be live. The confirmed run saves both series to
`<instance>/backups/stats/<stamp>_merge_<new id>.json`, writes, waits for HA's
recorder and compares every hour with the plan; on a large database that takes
minutes, with a progress line on stderr. A failure after the first write names
the `--undo` command: restore first, **never merge again over a half-written
statistic**, because a sum moved twice counts twice.

hactl leaves two things alone (D-352). **The old series stays as it is**;
`stats clear <old>` is the command for it, which keeps an energy or cost series
that has data (D-346) — deleting it is the owner's decision. **The Energy
dashboard is not edited**: when it names the old id, the dry run says where
(`energy`). Pointing it at the new id is a separate step in Settings →
Dashboards → Energy (HA's `energy/save_prefs`); while it names both, the merged
hours count twice.

**Undo.** `stats merge --undo <backup>` restores the new id's statistics from
that file; it takes no ids, and it is a dry run without `--confirm`. HA cannot
take single hours out of a statistic, so this clears it whole, imports the
saved hours and reads them back — after saving what it holds now to a backup of
its own (`…_undo_…json`), from which the undo can be undone the same way. Hours
HA compiled since the merge are kept, with their sums moved back down. **All
5-minute rows of the statistic are lost**: HA deletes them with it and cannot
import them, so the last ten days or so show hourly values only. For a sensor
that still records a sum, the run then waits up to 6 minutes for HA's next
5-minute row and puts the running total back; if that fails it says which
amount to add by hand.

### Config entries & flows

```bash
hactl config entries                              # list config entries (entry_id, domain, title, state, source, options, disabled_by, entities, devices)
hactl config entries --domain zha                 # filter by integration domain
hactl config show <entry_id>                      # what an integration is set up as AND how it's configured (read-only)
hactl config show <entry_id> --probe-options-flow # when no diagnostics platform: read current values via a transient options flow (starts a flow: a write over MCP)
hactl config delete <entry_id>                    # delete a config entry: dry run shows what goes with it (add --confirm to apply)
hactl config delete <entry_id> --confirm --force-refs  # delete although an entity it removes is still referenced
hactl config options <entry_id>                   # start options flow for an existing config entry (dry-run; --confirm to start)
hactl config flow-start <domain>                  # start a new config flow for a domain/integration (dry-run; --confirm to start)
hactl config flow-step <flow_id> --data '{...}'   # submit data to advance a flow step (dry-run; --confirm to submit)
hactl config flow-step <flow_id> --data '{...}' --options  # same, but for an options flow
hactl config flow-inspect <flow_id>               # current step, schema, errors — HA runs the step again to answer (a write)
hactl config flow-inspect <flow_id> --options     # same, but for an options flow

```

`entities` and `devices` count the registry rows that name the entry: an
entity's `config_entry_id`, a device's `config_entries` (on 2026.x a
one-element echo of the device's owning entry; an older instance could list
several, and such a device counted under each). `0/0` on a `loaded` entry is a
candidate for cleanup; a `setup_error` or `not_loaded` entry still owns its
rows. The counts cost two registry reads, not one per entry. If those reads
fail, the cells say `-` (JSON `null`), never `0`. Under a policy profile they
count what the profile may read.

`config delete <entry_id>` removes an integration (or a helper, or an ESPHome
node) with everything Home Assistant removes with it. Its dry run is the same
contract as `ent delete` and `device delete` (D-286), computed from the
registries before anything is written:

| field | what it says |
|---|---|
| `entry_id`, `domain`, `title` | the entry |
| `state` | the entry's state; a `loaded` entry is unloaded first, so the line warns that its entities stop now, not at the next restart |
| `devices_removed` | every device the entry owns (its `config_entry_id`), and their sub-devices — a count and the first 20 |
| `entities_removed` | every entity of the entry (its `config_entry_id`), disabled ones included, and a removed sub-device's own entities (as `device delete` counts them) — a count and the first 20 |
| `entities_detached` | entities of **other** entries that sit on a device the delete removes: they stay, with no device (Home Assistant clears their `device_id`) |
| `references` | `ent delete`'s reference search over `entities_removed`: a hit blocks unless `--force-refs` |
| `not_searched` | what that search cannot see |
| `undo` | what comes back and what does not |

A device of several config entries is not removed by one entry's delete — but
on Home Assistant 2026.x there is no such device: a device has one owning entry
(`config_entry_id`), its `config_entries` list is a one-element echo of it, and
a helper attached to a device in its config flow puts its *entity* on the
device without joining the device (observed against 2026.11.2). Such a helper's
entity is in `entities_detached` when its device goes, and a helper's own
`config delete` removes its entity and leaves the device.

The reference search refuses exactly as on `ent delete`: a reference to an
entity the delete removes refuses it unless `--force-refs`, and a search that
could not read everything refuses unless `--allow-partial` — so without the
companion `config delete` refuses unless `--allow-partial`, like every other
delete. `undo`: there is no undo — adding the integration again creates a
**new** entry (a new entry_id) and its options are not restored; Home Assistant
keeps the deleted entities' registry tombstones, so a re-add of the same
devices gets back their entity_ids, names, areas and labels; history and
statistics stay in the recorder. With `--confirm` it deletes the entry, reads
the registries back once and says if anything it expected gone is still there,
and `require_restart` says when Home Assistant needs a restart to finish.

```bash
hactl config files                                # list configuration.yaml and every !include'd file
hactl config file automations.yaml                # print a config file as YAML, !include's resolved
hactl config file configuration.yaml --raw        # leave !include directives unresolved
hactl config block automations.yaml climate_schedule  # one keyed block from a file
hactl config block template.yaml '[3]'            # the fourth block of a list-rooted file, by position
```

`files`/`file`/`block` read the config directory **through the companion**;
with `rm` and `trash` (below) they are the only `config` subcommands that need it. `file` without `--raw` returns
the merged document (an `automation: !include automations.yaml` line comes back
as the inlined list); `--raw` returns the file's own bytes. `block` matches
`id:` or `alias:` on the direct items of a top-level list (automations.yaml),
or a top-level mapping key (scripts.yaml), and prints that block verbatim, so
its output may carry a trailing comment line that sits before the next key.
A list-rooted file is also addressable **by position**: a zero-based index,
bracketed (`'[3]'` — quote it, the shell treats brackets as a glob) or bare
(`3`). The bracketed form is exactly the prefix `ref scan` prints in its `path`
column, so a hit pastes back: `ref scan` shows `template.yaml  [3].sensor[0].state`
→ `config block template.yaml '[3]'` prints that whole block. An `id:`/`alias:`
match wins over a bare number (HA's UI mints purely numeric automation ids, and
a printed id must keep resolving), so use the bracketed form when you mean the
position; it never collides. An index past the end is an error naming the valid
range. `template.yaml` blocks carry no `id:`/`alias:`, so position is how
`block` reads them; to read one template entity by its `unique_id`, use
`tpl cat <unique_id>` — `block` says so when the id you gave is a template
unique_id, so a wrong guess costs one command rather than a search. All three are YAML-only — `--json` is
accepted but does not change the output. A missing file or block is an error
with a non-zero exit, not an empty result. `file` without `--raw` re-renders the
document, and HA's own tags survive that rendering as tags (`!input`, `!secret`,
`!env_var` are printed, never resolved and never quoted into strings).

```bash
hactl config rm appdaemon                         # dry-run: what would move to the trash — kind, files, bytes, a row per subfolder, the first paths
hactl config rm appdaemon --full                  # dry-run listing every path (--json always carries every one)
hactl config rm packages/old_sensor.yaml --confirm  # move it into the trash
```

`config rm <path>` removes a file, a symlink or a whole directory from the
config directory, **through the companion**, and never deletes anything. The
path is moved with one rename to `.hactl_backups/trash/<trash_id>/<path>`,
where `trash_id` is the UTC time of the move, `20261129T143005Z` (`-2`, `-3` …
within the same second). A manifest beside it,
`.hactl_backups/trash/<trash_id>.manifest.json`, lists every file moved, with
its size and sha256. Home Assistant skips dot-names, so nothing in the trash is
ever loaded, and `config files` does not list it. Nothing expires from the
trash (D-265). A symlink is moved as the link and never followed. A trailing
`/` is dropped (`config rm appdaemon/` is `config rm appdaemon`).

**Restoring:** `hactl config trash restore <trash_id>` moves the batch back
(below). The result of the `--confirm` run prints that line with its id. A
restored file Home Assistant loads takes effect after a restart or the
domain's reload.

**Refused**, with nothing moved. The companion decides; hactl prints its
reason verbatim and exits 1 (D-266):

- `secrets.yaml` anywhere, and `.storage/` (the companion's path guard, 403);
- Home Assistant's own files at the config root: `configuration.yaml`,
  `automations.yaml`, `scripts.yaml`, `scenes.yaml`, `.HA_VERSION`,
  `home-assistant_v2.db*`, `home-assistant.log*`;
- these root directories and everything in them:
  - `deps/`;
  - `custom_components/`;
  - `www/`, since a dashboard's `/local/` URL would dangle silently;
  - `blueprints/`, since an automation's `use_blueprint` would dangle silently;
  - `hactl/`;
- anything inside a `.hactl_backups` directory (the backups and the trash);
- **a file loaded through a plain `!include`.** Removing it would make the
  config fail to load, so remove the `!include` first. A directory holding
  such a file is refused too;
- a directory that holds any refused path;
- a directory over **5,000 files or 500 MB**, the removal cap;
- a path on another filesystem than the trash (the move would have to copy and
  delete), a special file, and a directory that cannot be read;
- a path outside the config directory, `..`, or the config directory itself
  (400), and a path that does not exist (404).

A refusal reads `config rm <path>: DELETE /v1/config/file: 409 Conflict:
<reason>`: the request, its status, then the companion's message. Every
companion-backed command prints a refusal this way, the message taken out of
the companion's `{"error": {"code", "message"}}` envelope; a body that is not
that envelope (a proxy's page, plain text) is printed as it came. The message
is bounded at 8 KiB and Home Assistant's own error body at 500 bytes; a longer
one is cut and ends `… (N bytes cut)` (D-330).

**Validation.** `loaded: true` in the dry run means the path is a member of an
`!include_dir_*` tree, or holds one, so Home Assistant loads it. For those
paths only, the confirmed run asks Home Assistant's `check_config` before and
after the move and compares the error and warning lines:

- **A new line moves the path back.** The run fails (400) with Home
  Assistant's lines: `Config validation failed: removing <path> adds: ….
  Moved back; nothing is in the trash.` hactl adds `— moved back: <path> is
  where it was and nothing is in the trash`, which stays when a list of lines
  over 8 KiB cuts the companion's own note off.
- **A problem that was already there does not block.** A cleanup that repairs
  a broken config stays possible. Lines are compared with their `line N` and
  `column N` positions ignored, so a line that only moved is not new, and each
  line is counted, so a second copy of one already there is.
- **When the check cannot run** (503, `Config validation could not run: …`),
  nothing is moved, or the path is moved back, and the run exits 1 with
  `— nothing changed: <path> is where it was and nothing is in the trash`. It
  is not one of the failures that may have moved the path (below): the
  companion says what it did. Only a move back that fails too is a 500, which
  names where the path is.

`validated: yes` means exactly this check passed: **the move added no error or
warning line** to `check_config`'s report. Problems that were there before may
remain; the text says so (D-311).

A path Home Assistant does not load is moved without `check_config`, so a
config that is broken elsewhere never blocks an unrelated cleanup.
`validated: false` says so. The removal reaches Home Assistant after a restart
or the domain's reload; hactl does neither.

The dry run (exit 0) is the companion's own plan:

```
dry-run: would move a config path to the trash
  path:       appdaemon
  kind:       dir
  files:      57
  bytes:      1234567
  summary:    3 subfolders, and 2 files directly in appdaemon
    path                  files  bytes    newest
    appdaemon (directly)  2      3301     2026-11-29 14:02
    appdaemon/apps        12     40112    2026-11-29 13:55
    appdaemon/compiled    0      0        -
    appdaemon/example     43     1191154  2024-03-01 10:00
  paths:      the first 10 of 57
    appdaemon/apps.yaml
    appdaemon/apps/heating.py
    …
  more:       and 47 more — --full or --top 0 lists every path
  loaded:     false
  validation: none — Home Assistant does not load appdaemon, so it is moved without check_config
  to:         .hactl_backups/trash/<trash_id>/appdaemon
use --confirm to move it to the trash
```

**What a directory holds** (#246, companion D-15, D-344):

- `summary` has one row per **first-level** subfolder, counting everything
  below it: `files`, `bytes`, and `newest`, the newest modification time of
  any file or symlink in it. An old `newest` across a whole subfolder reads as
  untouched add-on samples or a clone; a recent one is somebody's work. The
  `(directly)` row is the files and symlinks that sit in the path itself, and
  is left out when there are none. An empty subfolder is a row with `0`, `0`
  and `-`. A symlink to a directory is a file of its parent, never a row,
  because it moves as the link. The rows add up to `files` and `bytes`. Times
  are in your zone, written as a table column is (above). To look one level
  deeper, dry-run that subfolder: `hactl config rm appdaemon/example`.
- `paths` is every file and symlink the move takes, sorted. The text lists the
  first `--top` of them (default 10) and the summary's first `--top` subfolder
  rows; `more` says how many paths are left out. **`--full` or `--top 0` lists
  every path and every row.** `--full` lifts the token cap as well; `--top 0`
  alone leaves it (Output conventions).
- **`--json` always carries every path and every summary row**, whatever
  `--top` says, and has no `more`. `summary` is `{"top_level": {path, files,
  bytes, newest}, "subdirs": [{path, files, bytes, newest}, …]}`, where
  `top_level` is always present (`files: 0` when nothing sits directly in the
  path) and `newest` is full ISO 8601 with your offset, or `null` for a row
  that counts nothing.
- `--full`, `--top` and `--json` are output flags, so they are not part of
  the confirm witness: a `--full` preview authorizes `config rm appdaemon
  --confirm`.

**What `--confirm` moves.** The `--confirm` run sends its own dry run first,
checks its policy plan against that list, and then moves the path with one
rename. So it moves what is in the path at that moment. When nothing was
added or removed since the preview, that is exactly the preview's list. The
result's `moved` names every path that went, so compare it with the preview's
`paths` when the directory may have changed in between.

A file has no `paths` lines. The `--confirm` run prints where the path went,
reads the trash back through the companion (`in the trash: 57 files, 1234567
bytes`, or a warning when that read disagrees), and gives the restore line:

```
moved appdaemon (dir, 57 files, 1234567 bytes) to .hactl_backups/trash/20261129T143005Z/appdaemon
validated: no — Home Assistant does not load it
in the trash: 57 files, 1234567 bytes
restore: hactl config trash restore 20261129T143005Z
```

`--json` gives the plan as `details` (`path`, `kind`, `files`, `bytes`, and
for a directory `summary` and `paths`; then `loaded`, `validation`, `to`) and
the result as `details` with `path`, `kind`, `files`, `bytes`, `moved` (every
path), `summary` (for a directory), `loaded`, `validated`,
`trash_id`, `trash`, `location` (`<trash>/<path>`, where the path now is),
`manifest`, `in_trash` (`{files, bytes}` as the trash read back; absent when
that read failed, which is a warning) and `restore`. A path that still answers
where it was after the move is a warning too. A
confirmed run is sent once and never retried (D-269). If it fails with a 5xx or
a lost answer, the path may already be in the trash, and the error says to
look in `.hactl_backups/trash/` before running it again. The companion's
validation refusals (400, 503 — above) are not among them: it says what it
did. Under a policy profile
the plan is `delete file:<path>` plus `delete file:<p>` for every path the
move takes (D-267). The built-in deny on `file:hactl/**` refuses every write
there under every profile (D-268).

```bash
hactl config trash ls                                  # every batch config rm left in the trash, newest first
hactl config trash restore 20261129T143005Z            # dry-run: what would come back, and whether check_config runs
hactl config trash restore 20261129T143005Z --confirm  # move it back to where it was
```

`config trash ls` lists what `config rm` moved into `.hactl_backups/trash/`,
**through the companion**, one row per batch, newest first:

```
trash_id          moved_at                   path       kind  files  bytes    validated  status
20261129T150210Z  2026-11-29T15:02:10+00:00  old.yaml   file  1      12       no         occupied
20261129T143005Z  2026-11-29T14:30:05+00:00  appdaemon  dir   57     1234567  no         ok
20261128T090000Z  -                          -          -     -      -        -          problem: its manifest cannot be read; restore it by hand
```

- `validated` is the removal's: `yes` when `check_config` ran before and after
  the move.
- `status` is `ok` when the listing finds nothing in the way of a restore,
  `occupied` when something exists at the original path again (a restore
  refuses and never overwrites it), and `problem: <reason>` for a damaged
  batch, in the companion's words: no manifest, a manifest that cannot be read
  or names a path a restore may not write, or one that disagrees with the disk.
  A damaged batch is listed, never hidden. A restore refuses it, so the File
  editor is the way to put it back by hand.
- The listing compares each entry's presence, kind and size. Only the restore
  compares every sha256, so `ok` does not promise the restore passes.
- A batch already restored is not listed. Nothing expires from the trash.
- An empty trash prints `the trash is empty` (`[]` under `--json`).
- `--json` is the companion's rows as it gave them, an array of `trash_id`,
  `trash` (the batch directory), `moved_at`, `path`, `kind`, `files`, `bytes`,
  `loaded`, `validated`, `occupied`, and `problem` only on a damaged batch.
  With an unreadable manifest a row has only `trash_id`, `trash` and `problem`.

`config trash restore <trash_id>` moves a batch back to its original path
with one rename, **through the companion**, and never overwrites anything. It
is dry-run by default. The dry run makes every check the move makes, the
sha256 of every file included, and refuses with the same answer:

```
dry-run: would restore a config path from the trash
  trash_id:   20261129T143005Z
  path:       appdaemon
  kind:       dir
  files:      57
  bytes:      1234567
  restored:   the first 10 of 57
    appdaemon/apps.yaml
    appdaemon/apps/heating.py
    …
  more:       and 47 more — --full or --top 0 lists every path
  recreated:  none
  loaded:     false
  validation: none — the removal was not validated and Home Assistant does not load appdaemon now, so it is restored without check_config
  from:       .hactl_backups/trash/20261129T143005Z/appdaemon
use --confirm to restore it
```

`restored` is every file and symlink that comes back, the list `config rm`
moved, and a file has its own path as the one line. As with `config rm`, the
text lists the first `--top` (default 10), `--full` or `--top 0` lists them
all, and `--json` always carries every one, with no `more` (#246). `recreated` lists the
parent directories that no longer exist and are created again, outermost
first. Only the path's own ancestors are ever created.

**Validation.** `loaded: true` means the restore runs `check_config` before
and after the move back. That happens when the removal was validated, or when
Home Assistant would load the path now (a plain `!include` target, or a
`*.yaml` an `!include_dir_*` tree reaches). An error or warning line the move
adds puts the path back into the trash, and the run fails with Home
Assistant's lines (400). A line that was already there does not block; lines
are compared as `config rm` compares them (positions ignored, each line
counted). When the check cannot run (503, `Config validation could not run:
…`), nothing is restored, or the path goes back into the trash, and the run
exits 1 with `— nothing changed: the batch is still in the trash (config trash
ls lists it) and nothing was restored` — not the "may have happened" of a
lost answer, since the companion says what it did (D-311). `validated: yes`
means the restore added no error or warning line to `check_config`'s report;
problems already there may remain.

**Refused**, with nothing restored. The companion decides; hactl prints its
reason verbatim and exits 1:

- an id that is not a trash id (400), and an id with no batch (404);
- **a batch already restored** (409, naming its `<trash_id>.restored.json`
  record). A restore is not repeatable;
- something at the original path again, a file, a directory or a symlink,
  dangling or not (409);
- a damaged batch, and one whose bytes no longer match its manifest (409, with
  no override; restore it by hand);
- a parent of the path that is now a file or a symlink, or that another batch
  holds (409, naming the batch to restore first);
- a path or an entry `config rm` would refuse now: the path guard, Home
  Assistant's own files, `hactl/` (409);
- a rename the filesystem refuses (409).

The `--confirm` run prints what came back and reads it back through the
companion: the path in the config directory (`in place: 57 files, 1234567
bytes`, or a warning when that read disagrees) and the trash listing, which no
longer lists the batch (a warning when it still does):

```
restored appdaemon (dir, 57 files, 1234567 bytes) from .hactl_backups/trash/20261129T143005Z
validated: no — check_config did not run (the removal was not validated and Home Assistant does not load it now)
in place: 57 files, 1234567 bytes
record: .hactl_backups/trash/20261129T143005Z.restored.json
```

A run that recreated directories adds `recreated: <dir>, …`. The restored path
reaches Home Assistant after a restart or the domain's reload; hactl does
neither. `--json` gives the plan as `details` (`trash_id`, `path`, `kind`,
`files`, `bytes`, `restored` (every path), `recreated`, `loaded`,
`validation`, `from`) and the result as `details` with `trash_id`, `trash`,
`path`, `kind`, `files`, `bytes`, `restored` (every path), `recreated`,
`loaded`, `validated`, `record`, and `in_place` (`{files, bytes}` as read back;
absent when that read failed, which is a warning).

A confirmed restore is sent once and never retried. If it fails with a 5xx or
a lost answer, it may have happened, and the error says to check `hactl config
trash ls` and the path before running it again; run again after a restore
that did happen, it is a 409. A validation that fails after the move (400)
says the batch is back in the trash. Under a policy profile the plan is
`create file:<path>` plus `create file:<p>` for every path in `restored` and
every directory in `recreated` (D-282): the confirmed run sends the dry run
first, and the restore only for the same id. The built-in deny on
`file:hactl/**` refuses a restore into `hactl/` under every profile (D-268).
`config trash ls` is `read file:*` on every file (D-281).

```bash
hactl config trash empty --older 30d            # dry-run: which batches and records are at least 30 days old, and what that frees
hactl config trash empty --older 30d --confirm  # delete them for good
hactl config trash empty --older 0 --confirm    # delete everything in the trash
```

`config trash empty --older <dur>` deletes trash batches and restore records
that are at least `<dur>` old, **through the companion**. It is the one
command that deletes for good: nothing in the trash expires by itself (D-265),
and what this removes cannot be restored. It is dry-run by default.

- `--older` is required. It takes `--since`'s spelling (`90m`, `12h`, `30d`).
  `0` means everything in the trash. A negative or unreadable value is an error
  before anything is sent.
- A batch's age is its manifest's `created`, the time `config rm` moved it.
  A damaged batch, one whose manifest cannot be read, is aged by its
  directory's modification time, so it can still be emptied. A
  `<trash_id>.restored.json` record (what a restore leaves) goes by the same
  rule.
- The companion only deletes below the trash's real path, and never follows a
  link.

The dry run lists exactly what the confirmed run deletes, oldest first:

```
dry-run: would empty the trash of what is at least 30d old
  older:              30d
  older_than_seconds: 2592000
  batches:            2
    20261028T090000Z  packages/old_sensor.yaml  32d  1 file    1204 bytes
    20261029T101500Z  appdaemon                 31d  57 files  1234567 bytes
  records:            1
    20261027T080000Z  .hactl_backups/trash/20261027T080000Z.restored.json  33d  212 bytes
  files:              61
  bytes:              1235983
  kept:               3 (younger than 30d)
use --confirm to delete them for good
```

- A batch line is its trash id, its original path (or `problem: <reason>` for a
  damaged batch), its age, and the files and bytes deleted. `files` counts the
  batch directory as it is on disk, not what the manifest says. `bytes` and the
  totals include the manifests and records.
- `kept` is what stays: batches and records younger than `--older`.
- With nothing old enough, the dry run says `nothing in the trash is at least
  30d old`, and the `--confirm` run says the same and sends nothing.

The `--confirm` run deletes what the dry run listed and reads the trash back
through the companion:

```
deleted 2 batches and 1 record from the trash (61 files, 1235983 bytes)
  20261028T090000Z  packages/old_sensor.yaml
  20261029T101500Z  appdaemon
  20261027T080000Z  .hactl_backups/trash/20261027T080000Z.restored.json
kept: 3
in the trash: 3 batches
```

- **The confirmed run never deletes more than its dry run listed.** It sends a
  threshold raised by the seconds since the dry run, plus two. A batch that
  turned old enough in between, or one `config rm` added meanwhile, stays. So
  does one younger than that raise, even with `--older 0`; the result says
  `not deleted: <n> items the dry run listed, …; run it again`. A batch the
  answer names that the dry run did not is a warning, and the run exits 1.
- A batch the trash still lists after the run is a warning too.
- `--json` gives the plan as `details`: `older` (as typed), `older_than_seconds`,
  `batches`, `records` (the companion's rows: `trash_id`, `trash`, `path`,
  `moved_at`, `age_seconds`, `files`, `bytes`, and `problem` on a damaged batch;
  a record has `trash_id`, `record`, `age_seconds`, `bytes`), `files`, `bytes`
  and `kept`. The result's `details` are `older_than_seconds` (the threshold
  sent), `batches`, `records`, `files`, `bytes`, `kept`, and `in_trash` (the
  batch count as read back; absent when that read failed, which is a warning).
- A confirmed run is sent once and never retried. If it fails with a 5xx or a
  lost answer, part of it may have happened; the error says to check `hactl
  config trash ls` before running it again. A 500 from the companion names the
  batch it stopped at and every batch deleted before it.
- Against a companion older than v2026.11.5 the run fails: `this companion does
  not serve POST /v1/config/trash/empty: it needs hactl-companion v2026.11.5 or
  later; update the add-on`.

Under a policy profile the plan comes from the dry run (D-324). Each batch is
`delete file:<trash>` and `delete file:<trash>.manifest.json`. A batch with a
readable manifest also gets `delete file:<path>`, since emptying it destroys
what was at that path. A record is `delete file:<record>`. The dry run itself
is `read file:*` on every file, as `config trash ls` is (D-281), because its
answer names original paths. The confirmed run is mapped only through a dry
run under the same policy, and only with a threshold at least that dry run's
plus the seconds since it, so it deletes nothing the plan did not list. A profile that keeps the
trash denies `delete` on `file:.hactl_backups/**`.

```bash
hactl config block-rm configuration.yaml shell_command.old_backup            # dry-run: the exact lines that would go
hactl config block-rm configuration.yaml shell_command.old_backup --confirm  # remove them, with a backup
hactl config block-rm packages/garden.yaml '[2]'                            # a list item, by its position
```

`config block-rm <file> <yaml-path>` removes one YAML key, with its value, or
one list item, at any depth, from a config file, **through the companion**. It
changes no other byte of the file. It is dry-run by default.

- The address is the one `ref scan` prints in its `path` column:
  `shell_command.old_backup`, `sensor[0]`, `[3].sensor[0]`. A hit pastes back.
- The address is matched against the file's own keys, so a key that holds a
  dot matches as written. An address that reads two ways is refused, naming
  both readings.
- The removal takes the key line through the node's last line, and the
  comment lines directly above it at its own indentation. Blank lines and
  comments after it stay.

The dry run shows exactly what goes:

```
dry-run: would remove a YAML node from a config file
  path:         configuration.yaml
  key:          shell_command.old_backup
  domain:       shell_command
  loaded:       true
  lines:        41–43
  comments:     1
  removed:      3 lines
    -  # replaced by the backup add-on
    -  old_backup: >-
    -    rsync -a /config /backup
  orphaned:     none
  validation:   check_config before and after the write — a new error or warning line restores the backup
  takes_effect: after a restart of Home Assistant or a reload of shell_command
nothing was written; use --confirm to remove it
```

- `removed` is the companion's text as it sits in the file, each line after a
  `-`.
- `domain` is the integration the node belongs to as Home Assistant loads it:
  the top-level key, or the key inside a package. It is `(none)` for a file
  Home Assistant does not load.
- `loaded: true` means Home Assistant loads the file: `configuration.yaml`, or
  a file it reaches through `!include`, `!include_dir_*` or a package.
- `orphaned` lists the files Home Assistant loads only through an `!include`
  inside the node, so it stops loading them. They stay on disk, and the
  `--confirm` run names `hactl config rm <file>` for each.

**Refused**, with nothing written. The companion decides, and hactl prints its
reason verbatim and exits 1:

- **typed config.** An automation, a script, a template entity or a helper
  (`input_*`, `counter`, `timer`, `schedule`), or a node that holds or lies
  inside one, is refused. The refusal names the command that deletes one as one
  body: `hactl auto delete <id>`, `script delete`, `tpl delete`, `helper delete`
  (409);
- a removal that would need the file re-written:
  `reformatted would be needed`, with the reason. Examples are a parent in flow
  style (`{…}`, `[…]`), a node sharing its first line with its parent (a compact
  `- key:`), and an anchor the rest of the file aliases (409). There is no
  whole-file fallback;
- the last entry of a mapping or a list, since its parent would become null;
  remove the parent instead (409);
- the only top-level entry; remove the file with `config rm` instead (409);
- an address that runs into an `!include` (404, naming the file to address
  instead), an address that is not in the file (404), and an address that
  reads two ways (400);
- `secrets.yaml` and `.storage/` (403), a file in `hactl/` (409, E-8) or in a
  `.hactl_backups` directory (409), a file that is not `*.yaml`/`*.yml` (400),
  and a file that does not exist (404);
- a file that changed while the request ran (409; run it again).

**Validation.** For a file Home Assistant loads, the confirmed run asks
`check_config` before and after the write and compares the error and warning
lines. A line the removal adds restores the backup, and the run fails with Home
Assistant's lines (400). A line that was already there does not block. When the
check cannot run, nothing is written, or the backup is restored, and the run
exits 1 (503). A file Home Assistant does not load is written without
`check_config`.

The `--confirm` run is sent once and never retried. It prints the removal and
reads the file back through the companion. The file must be the text it held
before the removal, minus the removed lines:

```
removed shell_command.old_backup from configuration.yaml (lines 41–43, 1 comment)
validated: yes — check_config found no new error or warning line
backup: .hactl_backups/configuration.yaml.bak.20261130T101500Z
takes effect: after a restart of Home Assistant or a reload of shell_command
read back: configuration.yaml holds its text before, without the removed lines
```

- An orphaned file adds `orphaned: <file> — Home Assistant no longer loads it;
  remove it with: hactl config rm <file>`.
- A read-back that disagrees is a warning, and so is a file that changed
  between hactl's read and the removal. Either way the run exits 1.
- The removal reaches Home Assistant after a restart or the domain's reload
  (`takes_effect`); hactl does neither.
- If the run fails with a 5xx or a lost answer, the file may already be
  written, and the error says to check the file and its backup before running
  it again.
- `--json` gives the plan as `details` (`path`, `key`, `domain`, `loaded`,
  `lines` `[first, last]`, `comments`, `removed` (the text as one string),
  `orphaned`, `validation`, `takes_effect`) and the result as `details` with
  the same fields plus `validated`, `backup` and `read_back` (`ok`, `differs`,
  `changed_before`, or `failed`).
- Against a companion older than v2026.11.5 the run fails: `this companion does
  not serve DELETE /v1/config/block: it needs hactl-companion v2026.11.5 or
  later; update the add-on`.

Under a policy profile the plan is `edit file:<file>` plus `read file:<file>`,
because the answer carries the file's bytes (D-321). It is known from the
arguments, so it is checked before anything is sent. A deny on a block in the
file (`file:<file>/block/<id>`) holds the edit too. The built-in deny on
`file:hactl/**` refuses a file in `hactl/` locally, without asking the
companion (D-268).

`entries --json` carries values, not the table's renderings: `disabled_by` is
`""` when the entry is enabled (the same shape `config show --json` gives) and
`options` is a boolean.

`options`, `flow-start`, and `flow-step` are dry-run by default (they start or advance a stateful flow, and a step can complete the flow and create a config entry) — add `--confirm` to actually start/submit. `entries` and `--json` reads are always live. `flow-inspect` takes no `--confirm` but is no read: Home Assistant answers a flow's GET by running its current step again, with no input — which can advance the flow and, where a step completes on no input, finish it (observed on 2026.12, D-365). So the policy checks it like a step, and a read-only MCP server refuses it.

Config flows are multi-step and stateful. An LLM agent driving integration setup uses this pattern:

```bash
# 1. Start a flow (dry-run first to preview, then --confirm to actually start)
hactl config options abc123-entry-id --confirm --json
# → {"flow_id":"xyz","type":"form","step_id":"init","data_schema":[...]}

# 2. Submit data to advance
hactl config flow-step xyz --data '{"action": "add_device"}' --options --confirm --json
# → {"flow_id":"xyz","type":"form","step_id":"select_device","data_schema":[...]}

# 3. Complete the flow
hactl config flow-step xyz --data '{"device_type": "heat_pump"}' --options --confirm --json
# → {"flow_id":"xyz","type":"create_entry","title":"Heat Pump"}
```

Some steps are **menus** (`"type": "menu"`): a choice of next steps instead of fields. `flow-inspect` lists the options; advance with `hactl config flow-step <id> --data '{"next_step_id": "<option>"}'` (plus `--options` in an options flow). **Select fields** list their submittable values below the field table the same way.

Some steps contain **expandable sections** (schema fields of type `expandable`, e.g. the Generic Camera `advanced` section). Their fields must be nested under the section name in `--data`, not passed flat — otherwise HA returns a 400. `flow-inspect` shows the nested fields (as `advanced.framerate`) and prints the exact nesting to use:

```bash
hactl config flow-step xyz --data '{"stream_source": "rtsp://...", "advanced": {"framerate": 2, "verify_ssl": false}}' --confirm
```

When a step fails, the HA error detail (e.g. the offending field) is included in the error message.

When starting a *new* integration (not reconfiguring an existing entry), use `flow-start` + `flow-step` without `--options`.

To **read back** how an entry is currently configured (e.g. to confirm a value you just set via an options flow), use `config show <entry_id>` — do not infer configuration from behavior. It prints the setup summary (domain, state, source, options/reconfigure support, disabled/failure reason) plus the current configuration, sourced from the integration's diagnostics dump (secrets redacted by the integration). When the integration ships no diagnostics platform, pass `--probe-options-flow` to read current values from a transient options flow (started and immediately aborted); without the flag no options flow is started and the note tells you to add it. Starting the flow runs its first step, so the probe is a write: a read-only MCP server refuses a `config show` carrying the flag and runs it without (D-365). Under a policy that denies `edit config_entry:<entry_id>/options` the probe is skipped, nothing is started, and the note says so, naming the rule — `config show` itself still answers (D-79). The `config_source` field (`diagnostics` | `options_flow` | `unavailable`) tells you which. Without the probe it is a read; needs an admin token.

Every `config` command except `files`/`file`/`block`/`rm` uses HA's REST API directly — no companion needed. Add `--json` for structured output suitable for LLM consumption.

### Dashboards (Lovelace)

```bash
hactl dash ls                                      # list all dashboards (url_path, title, mode)
hactl dash ls --json                               # structured JSON for all dashboards
hactl dash show                                    # default dashboard: views summary, or an honest no-stored-config report
hactl dash show my-dashboard                       # views summary by url_path (from `dash ls`, NOT a view path)
hactl dash show my-dashboard --json                # pretty-printed full config JSON
hactl dash show my-dashboard --raw                 # raw HA JSON (for round-trip editing)
hactl dash show my-dashboard --view living-room    # single view detail as JSON
hactl dash show my-dashboard --view living-room --raw  # raw JSON for only that view

hactl dash create --url-path my-dash --title "My Dashboard" --icon mdi:home --confirm
hactl dash save my-dash --file config.json --base sha256:<hex>            # dry-run: structural diff against the stored config
hactl dash save my-dash --file config.json --base sha256:<hex> --confirm  # write; refused if the dashboard changed since that base
hactl dash delete my-dash --confirm

hactl dash resources                               # list custom card/CSS resources

hactl dash grep sensor.wp_vl                       # where is this string used, across all dashboards
hactl dash grep sensor.wp_vl --allow-partial       # answer from the dashboards that could be read
hactl dash replace sensor.old sensor.new my-dash   # dry-run: rename within one dashboard
hactl dash replace sensor.old sensor.new my-dash --confirm  # apply
```

**LLM round-trip workflow:** `dash show --raw` (its stderr names the base) → modify JSON → `dash save --file --base <hash>` (preview) → the same line with `--confirm`. The `--confirm` must repeat the preview's words, `--base` included, as for every write. Config replacement is always full — HA has no partial update API. `--view` scopes inspection output only; do not feed a single-view object to `dash save`. The input must be a JSON object (a dashboard config); anything else is refused.

**The `dash save` preview is a structural diff** against the config Home
Assistant holds now — show it to the user before `--confirm`. It is grouped by
container, one header per view or card and one line per change under it:

```
views[2] "Kitchen" › cards[4] "Lights" (entities)
  - entities: light.old_lamp
  ~ entities: light.desk (name: "Desk" → "Desk lamp")
views[3→2] "Garden"
  - cards[1] "Old stuff" (markdown)
  + cards[5] (tile light.porch)
  > cards[0] (vertical-stack) moved to cards[3]
  ~ title: "Garden" → "Outside"
```

`-` removed, `+` added, `~` changed, `>` moved (the same item, unchanged, at a
new position). Views match by `path` (else `title`), entities rows by entity id,
cards by type plus title or entity (else by position among the cards of the same
type around them). Nested `cards` (stacks, grids), a sections view's `sections`,
a conditional card's `card`, `badges` and every `entities` list are walked; any
other key is compared as a value, maps key by key (`tap_action.action: …`). An
index is the stored config's; `[3→2]` is an item that shifted because something
before it went. `summary:` counts views, cards, entities rows and other keys
added, removed, changed and moved (a card counts as changed when its own keys or
rows changed, not merely a card nested in it; a view counts as changed when
anything in it did), and `totals:` gives views, cards and entities rows stored →
saved. The diff text is capped by `--tokensmax` like any answer; the summary
above it counts everything, `--full` shows the whole diff, and `--json` carries
every change in `details.diff` (`where`, `change`, `kind`, `item`, and `from`/`to`
for a changed value) with the counts in `details.summary`. Under a policy
profile, a view the profile may not read is named by index alone —
`views[3] (not readable under this profile)` — never by its content. A dashboard
with no stored config diffs against an empty one: every view is added.

**Stale-write guard.** Home Assistant's save takes no version: a save made from
an old read silently replaces whatever was saved since — the household's edit in
the UI, another agent's save. So hactl hashes the stored config: `dash show`
prints `# base: sha256:<hex>` to **stderr** (stdout stays the pure document under
`--raw`, `--json` and `--yaml`; the hash is the whole dashboard's, with `--view`
too), and the `dash save` preview prints the same hash as `base:`. Pass it back
as `--base sha256:<hex>` (the bare hex is accepted too): when the stored config
no longer hashes to it, the save is refused at exit 1, preview and `--confirm`
alike, naming both hashes — re-read with `dash show --raw`, re-apply the edit,
and save with the new base. Without `--base` the save goes ahead and its result
warns that no stale check ran. A dashboard with no stored config has no base, and
`--base` on it is refused. The check compares the read the save makes just
before writing; a write landing in the moment between is not caught.

**`dash save --confirm` reads the save back** from Home Assistant and compares
it with what was sent (`readback: ok`); a difference or a failed read is a
warning, never a silent pass. The result carries `base:` of the saved config,
ready for the next `--base`.

**`dash show` reports what Home Assistant holds, for any dashboard.** With a
stored config you get the views summary; the same holds when configuration.yaml
defines the default as a YAML dashboard (a `lovelace` entry under `lovelace:
dashboards:`; the config is read from the file it names). The older top-level
`lovelace: mode: yaml` does that up to Home Assistant 2026.11 only: 2026.12
ignores it, so `ui-lovelace.yaml` is no dashboard there any more and the default
answers as auto-generated.
Three answers are not a views summary, and each says which it is:

- **No stored config.** HA holds nothing for this dashboard. For the **default**
  that means HA builds it at view time — the state of every fresh instance —
  and `dash show` says so and points to `dash ls`; it never fabricates a
  rendering of what HA would generate. For a **named** dashboard it is the state
  between `dash create` and its first `dash save`. Under `--json` the answer is
  an object carrying `"state": "auto-generated"` or `"state":
  "no-stored-config"` (a stored answer is the config document itself, which
  carries `views` and no `state` key — check for `state` to tell them apart);
  `--raw`/`--yaml` refuse, because there is no document to round-trip. Store one
  with `dash save <url_path> --confirm`.
- **Strategy-generated.** The stored config carries a `strategy` and no views —
  HA's own `map` dashboard is one — so `dash show` names the strategy and says
  the frontend builds the views at view time. `--raw` shows the stored document.
- **A `--view` that does not exist** is an error at exit 1, whatever the
  dashboard's shape, including a dashboard with no views at all.

A url_path that names no dashboard is an error, never one of the answers above.

**One output format per invocation.** `--raw`, `--yaml` and `--json` each name
a format and `dash show` refuses more than one rather than silently picking:
`--raw` is the stored document verbatim, `--json` the same document indented,
`--yaml` the same document as YAML.

**`grep` and `replace` work on string values, not on entity fields.** Both walk
each dashboard's JSON and match any string **equal to** the argument, wherever it
sits — a card's `entity`, but equally a markdown card whose `content` is exactly
that string, or a view `title`. `dash grep P` finds a view titled `P`. Matching
is whole-value, so a mention *inside* a longer sentence is not a hit, and map
keys are never matched or rewritten. Output is `dashboard` + `path`
(`views[0].cards[1].content`); a miss says "not referenced **as a whole
value**" and routes term discovery to `ent ls --pattern`, exit 0 — it is a
verified negative only for the exact value asked about, and only when every
dashboard could be read: a dashboard whose config does not fetch puts a `partial
sweep: …` line above the answer, makes the miss read "in the dashboards that
could be read", and makes `--json` refuse until you pass `--allow-partial` (see
References, below). To find a term *inside* values — `balkony` in
`sensor.balkony_p_ac`, a word in a markdown card — use `hactl grep`, which
substring-searches every dashboard and the config files in one call.

`dash replace` takes one dashboard (omit `url_path` for the default dashboard),
is dry-run until `--confirm`, and rewrites every matching value at once. A
dashboard with no stored config contains no occurrences of anything, so it
reports zero and writes nothing; a url_path that names no dashboard is refused.
Writes to a YAML-mode dashboard are refused up front — preview and `--confirm`
alike — because HA's save API answers "Not supported" for them; the same applies
to `dash save` and `dash delete` (a YAML dashboard is removed from
configuration.yaml, not over the API). Whether the **default** is YAML-mode is
read from its own `mode` in `dash ls`, not from whether it is listed: recent
Home Assistant migrates a stored default into the dashboard list under url_path
`lovelace`, in `storage` mode, and that one is writable. To rename across config files *and*
dashboards in a single pass, use `ref replace`.

> **Skill:** For LLM agents designing dashboards, load the `lovelace-design` skill (`.github/skills/lovelace-design/SKILL.md`). It covers card types, grid sizing, layout patterns, and common pitfalls.

### Term search (`grep`)

```bash
hactl grep balkony                          # every config-file key/value and dashboard value containing it
hactl grep küche                            # case-insensitive: finds Küche and KÜCHE (not "kueche")
hactl grep Licht --case-sensitive           # exact case only
hactl grep --regex 'wp_(vl|rl)'             # a pattern instead of a substring
hactl grep balkony --json                   # one document: per-source counts + every hit row
hactl grep balkony --allow-partial --json   # answer from what could be read when a source is unavailable
```

Requires hactl-companion — it reads every source but the dashboards. `grep`
answers "where does this **term** appear?" in one read-only call: every string
value and every mapping key in the YAML config files (following `!include`, the
same files `ref scan` reads), in the ESPHome node files and in the options of
helpers made in the UI, and every string value in every dashboard. It has no
`--confirm` and never writes; to rename an id everywhere use `ref replace`, on
the exact id.

**What it searches** (D-50, D-263) — four sources, each named in the answer with
its count:

- `config`: the config files Home Assistant loads — `configuration.yaml` and
  everything it includes. String values and mapping keys (a key hit is where a
  script or YAML helper is *defined* — `licht_an:` under `script:` — which no
  value holds), reported with `kind` `key` or `value`.
- `esphome`: every node file under `esphome/` (`esphome/<node>.yaml` and the
  packages beside it; `.esphome/` and `secrets.yaml` are not read). Nothing
  includes these, so Home Assistant never loads them — the ESPHome add-on
  compiles them into firmware — but they name entity ids (`homeassistant`
  sensors, `on_…` actions), and a rename must know about them.
- `entries`: the `options` of each config entry of a **helper** domain — the
  helpers made in the UI (`group`, `min_max`, `template`, `threshold`,
  `utility_meter`, `derivative`, `statistics`, … — 17 domains), which keep their
  members and source entities there. Other integrations' entries are not read
  by `grep` (their options are settings, not your words); `ref scan` reads every
  entry's options. A hit's location is `config_entry:<entry_id>`, its path
  starts with `options.`, and the row names the helper's domain and title.
- `dashboard`: string values only (dashboard keys are card schema, never your
  words).

Not searched: numbers and booleans, `!secret`/`!input` values, blueprints and
custom_components, config-entry `data` and subentries (a `bayesian` helper's
observations live in subentries, so its watched entities are not found), and
entity display names, registry data or states — for display names use the name
search under "Filtering & discovery". An ESPHome id built by substitution
(`${name}_temp`) is not the id it becomes, so a search for the id does not find
it.

**Matching.** A substring, case-insensitive by default, by the simple Unicode
lowercase on both halves: `küche` finds `Küche` and `KÜCHE`, `istanbul` finds
`İstanbul`, `straße` does **not** find `STRASSE`, and nothing is transliterated.
`--case-sensitive` compares as written. A term must be at least 2 characters
(`ü` is one); an empty or whitespace-only term is refused. Both refusals happen
before anything is contacted.

**`--regex`** reads the term as a pattern, searched anywhere in each string,
case-insensitive unless `--case-sensitive`. The two halves run in two regex
engines (Python on the companion, Go here), so only their common subset is
accepted, and hactl refuses everything else before contacting anything:

- accepted: literals and escaped punctuation (`sensor\.wp`), classes with
  explicit members (`[a-z_]`, `[^0-9]`, `[äöüß]`), `|`, groups `(…)`, `(?:…)`,
  `(?P<name>…)`, `* + ? {n} {n,} {n,m}` (n, m ≤ 1000) and their lazy forms, `.`,
  `^`, `$`, `\A`, leading flags `(?i)` `(?m)` `(?s)`, scoped `(?m:…)` `(?s:…)`
  and `(?i:…)` inside an already case-insensitive pattern,
  `\t \n \r \f \v \a`, `\xHH`;
- refused because the engines read them differently: `\w \W \d \D \s \S \b \B`
  (write `[A-Za-z0-9_]`, `[0-9]`, `[ \t\n]` instead), digit escapes such as
  `\12` (write `\x0a`), `{,n}` (write `{0,n}`), POSIX classes `[[:alpha:]]` and
  any `[`, `--`, `&&`, `~~` or `||` inside a class, and a group that switches
  case-sensitivity for part of the pattern — `(?-i:…)` in the default
  case-insensitive search, `(?i:…)` under `--case-sensitive` (spell the case
  variants out instead: `[Kk]üche`);
- refused because only one engine has them: lookahead/lookbehind,
  backreferences, possessive and atomic groups, `\Z`, `\z`, `\p{…}`, `\Q…\E`,
  `\x{…}`, `\u…`, `(?<name>…)`, `(?U)`, a flag group that is not at the start
  (`a(?i)b`) or that negates (`(?-i)`), repeat counts above 1000.

`$` means what it means in Python on both halves: the end of the value, or just
before one final newline (block scalars keep theirs). Case-insensitive matching
is Python's `re.IGNORECASE` on both halves too, which treats a few characters as
cases of each other where Go alone would not — `I`, `i`, `İ` and `ı` are one
letter, as are `ΐ`/`ΐ`, `ΰ`/`ΰ` and `ﬅ`/`ﬆ` — so `--regex istanbul` finds
`İstanbul` and `ISTANBUL` in config files and dashboards alike. A pattern is not
length-limited; a pattern the companion cannot finish within its deadline
(catastrophic backtracking) is refused with its message.

**Output.** The answer opens with one line naming the term, the mode and the
counts per source (`config files 2, esphome 1, entries 1, dashboards 3`), then a
`searched:` line with what was read (`searched: config 142 files · esphome 23
files · entries 61 helper entries · dashboards 9`), then a summary with one row
per file, entry or dashboard and its exact `keys`/`values` hit counts — always
complete, so you can see where the hits are before reading any. The hit rows follow (`source`, `location`,
`path`, `key` = the enclosing mapping key such as `alias`, `entity` or
`value_template`, `value`), capped by `--top` with `…+N more`; long values are
shortened in the table and whole under `--json`/`--full`. Narrow a noisy term
rather than raising the caps: the per-source counts say where to look next. Each
half returns at most **1,000** hit rows; beyond that the answer says
`truncated` and gives that half's exact total — never a silently short list.
`--json` is one object: `term`, `regex`, `case_sensitive`, `total`,
`truncated`, `config` (every companion source together) and `dashboards` (each
`{total, returned, truncated}`), `sources` (`{source, location, key_hits,
value_hits}`), `hits` (`{source, location, path, key, kind, value}`, plus
`entry_id`, `domain` and `title` on an `entries` hit), `searched` (`{source,
files|entries|dashboards, present, scope?}` — `present: false` is a source the
instance does not have, such as no `esphome/` directory: a complete zero),
`partial` and `unread`. `source` is `config`, `esphome`, `entries` or
`dashboard`; there is no flag to narrow the sources — filter the rows.

**A miss** reads `no hit for "<term>" in config 142 files · esphome 23 files ·
entries 61 helper entries · dashboards 9 (…; not searched: …)` — a verified
negative for that substring (or pattern) over exactly what it names, and the
line names what it did not search. After a partial sweep it reads `… in what
could be searched` instead.

**An older companion** (before the `sources` parameter) searches the include
graph alone and does not say what it covered. hactl then says `the config files
Home Assistant loads (configuration.yaml and everything it includes) or any
dashboard`, names esphome and config-entry options as not searched, and adds
`the companion does not report which sources it searched (an older version)`;
`--json` has no `searched`. Update the add-on to search the other sources.

**Partial sweeps** follow the `ref scan` rule (see References): an unread config
file or dashboard is named in a `partial sweep: …` line above the answer;
`--json` refuses until you pass `--allow-partial`, and then carries `"partial":
true` and the `unread` list. A missing companion is not a partial sweep —
`grep` aborts, as every `ref` command does.

**How it differs from its neighbours.** `ref scan <entity_id>` and `dash grep
<value>` match an *exact* id or a *whole* value and exist to feed `ref replace`
/ `dash replace`; `grep` finds a *term inside* anything, for discovery. `ent ls
--pattern` matches entity identifiers in the registry, which `grep` does not
read.

### References (find and rename entity_ids)

```bash
hactl ref scan sensor.wp_vl                    # every reference: config files, ESPHome, entry options, energy, dashboards
hactl ref scan sensor.wp_vl --allow-partial    # answer from what could be read when a source is unavailable
hactl ref validate                             # dangling references: pointers to entities that are gone
hactl ref validate --exit-code                 # exit 1 if any dangling reference is found (CI gating)
hactl ref validate --exit-code --allow-partial  # gate on what could be read when a half is unavailable
hactl ref validate --ghosts=false              # count references to restored ghosts as live (old behaviour)
hactl ref replace sensor.old sensor.new        # dry-run: rename everywhere
hactl ref replace sensor.old sensor.new --confirm   # apply
hactl ref replace sensor.old sensor.new --confirm --allow-partial  # apply even when a dashboard or the energy configuration can't be read, or a reference can't be written
```

Requires hactl-companion — it is what reads the config directory. `ref` is the
whole-instance version of `dash grep`/`dash replace`: YAML config files
(following `!include`), ESPHome node files, the options of config entries
**and** every dashboard in one pass (D-263). `scan` and `replace` read the same
sources as `grep`, with one difference: they read the options of **every**
config entry, not only helpers', because an id is never noise. They miss what
`grep` misses: ids an ESPHome node builds by substitution, config-entry `data`
and subentries (a `bayesian` helper's observations), blueprints,
custom_components, the registry and states. So before deleting or renaming an
entity, also run `ent related <entity_id>`: it lists entities whose config
entry names this one (`config-entry-reference`), which is how Home Assistant
itself tracks a helper's sources. `scan` says what it searched above its table
(`searched: config 142 files · esphome 23 files · entries 61 entries ·
dashboards 9`), and a miss says the same and what it did not search; an older
companion that does not report its sources gets the include-graph wording and
says so, as in `grep`. `scan` finds
references to an exact id, not free-text terms (a term inside values is
`grep`, above; display names are the name search under "Filtering &
discovery") — but its two halves do not match
identically: dashboards match whole string values (exactly like `dash grep`),
config files match the id as a word-bounded token, so `scan` **does** find an
id inside a config-file template string (`{{ states('sensor.wp_vl') }}`) while
never finding one inside a dashboard's. ESPHome files and entry options match
like config files. Reports `source` (`config` | `esphome` | `entries` |
`dashboard` | `energy`), `location` (file name, `config_entry:<entry_id>` — shown with the
helper's domain and title in text — dashboard, or `energy`), and `path`
(`[1].trigger[0].entity_id`, `options.entity_ids[0]`,
`device_consumption[13].stat_consumption`). `--json` is the bare
array of these rows; filter on `source` to narrow it.

The **energy configuration** (the Energy dashboard's sources and devices) is
read by hactl itself over the WebSocket API, not through the companion (D-285):
every string in it equal to the id is a row, whatever its key. An instance
without one (never set up, or the energy integration not loaded) has nothing
there; one that could not be read is a partial sweep like an unread dashboard,
and the header says `energy: unread`.

**The target must be a whole token**: it has to start and end on a letter, digit
or underscore, because the config half matches it with a word boundary at each
end. `scan`/`replace` refuse anything else before contacting Home Assistant —
`.` would otherwise match the dot inside every entity_id and every service name
(2747 hits on a real instance, and `ref replace . X` a plan to rewrite all of
them). Display names are fine (`Wozi TV`, `Küche`); pasted syntax is not
(`'sensor.x'`, `.turn_on`, `{{`). For term discovery use `grep`, which takes
any substring of 2+ characters.

`replace` changes only the bytes of each matching value in a config file — its
quotes, block style and every other line stay as they were. When the companion
cannot verify that in-place edit for a file, it rewrites that file whole
instead (content correct, formatting elsewhere in it normalized): the row's
status then reads `applied (file re-serialized whole)` — `pending (would
re-serialize the file whole)` in a dry run — and a `note:` line after the table
names the file, so a config kept in git is not surprised by an unrelated diff.

To rename a **live** entity and its references in one step, use `ent rename`
(registry rename + this replace pass); `ref replace` alone is the tool when
only the references must move — e.g. onto an already-existing entity.

`validate` is the one to reach for after deleting or renaming an entity: it
sweeps every entity reference and reports the ones that no longer resolve. The
live set is the union of the entity registry and current states, so state-only
entities (`sun.sun`, `zone.home`, `weather.*`, template sensors) are not falsely
flagged. Deliberately conservative — only values in known entity-holding
positions are checked (`entity_id`/`entity` in config;
`entity`/`entities`/`badges`/`camera_image` in dashboards), so `light.turn_on`
is never mistaken for an entity. The energy configuration is checked too: every
entity-shaped string in it (`stat_energy_from`, `stat_consumption`, `stat_rate`,
…) — those are statistic ids, and the recorder's own ones are entity_ids. Two
blind spots are the accepted price of zero
false positives: **entities inside templates** (`{{ states('sensor.x') }}`) and
entities under non-standard custom-card keys. `validate` reports; it never
fixes — rename with `ref replace`.

**The companion half reads every source the other reference readers search**
(D-310): the config files (`configuration.yaml` and everything it includes),
the ESPHome node files under `esphome/`, and the options of every helper config
entry — the helpers made in the UI (group, min_max, derivative, threshold, …).
An ESPHome node is checked like a config file (`entity_id`/`entity`); a
helper's options by the keys its config flow keeps entities under (`entities`,
`entity_ids`, `entity_id`, `entity`, `source`, `heater`, `target_sensor`,
`humidifier`, and mold_indicator's three sensors) — a template helper's
`state` is a template, the blind spot above. The two lines above the findings
say what was read and what the verdict does not cover:

```
searched: config 12 files · esphome 3 files · entries 9 helper entries · dashboards 4 · energy
not validated: the options of config entries other than helpers, entities inside templates, blueprints, custom_components, an ESPHome id built by substitution (${name}_x)
source   location                                  path                       entity           status
entries  config_entry:01JX… (min_max "Avg temp")   options.entity_ids[0]      sensor.old_temp  dangling
esphome  esphome/garage.yaml                       sensor[0].entity_id        sensor.old_door  dangling
```

`entries` counts helper entries only: the companion reads the helper domains
alone on this route (its D-10), so an integration's options (Z-Wave, Hue, …)
are never validated, and the `not validated:` line always says so — `ref scan`
finds such a reference by id. An entries row's location is
`config_entry:<entry_id>`, with the helper's domain and title in the text
(`--json` keeps the bare location; each row's `source` says where it sits).
**With a companion older than v2026.11.4** the request's source list is
ignored: the answer covers the include graph alone, and says nothing about it.
`validate` then keeps that answer — it is complete for what it read, so it is
not a partial sweep, and `--exit-code` and `--json` still answer — and says
on the `searched:`/`not validated:` lines that `esphome/` and the helpers'
options were not read. `--json` is the bare array in both cases (D-7); the two
lines are text only.

**A restored ghost is not live** (D-287). Each row has a `status`: `dangling`
(the id is in neither the registry nor the states) or `ghost` — the id has a
state, but only the one Home Assistant restored for a registry entry nothing
provides any more (`restored: true`; the rule is `ent delete`'s, so a `ghost`
row's entity is one `ent delete` would remove). A reference to a ghost will
dangle the moment someone cleans the ghost up, so `validate` reports it and
`--exit-code` fails on it. The summary counts both, then says how many are
ghosts: `5 dangling reference(s) to 3 entity(ies)` and `of which 2 to 1 restored
ghost(s)`. `--ghosts=false` counts a ghost as live, which is what `validate` did
before; reading config entries is part of the ghost rule, so an unreadable
entry list is a partial sweep (`--ghosts=false` does not read it).

**A partial sweep never passes as a clean tree — and never as a short answer.**
`validate` reads its sources — entity registry, live states, config files
(with the ESPHome node files and the helpers' options), dashboards, the energy configuration, and (for ghosts) the config entries — and states its scope when one is unreadable: in plain text it still
answers, with one `partial sweep: …` line per unread source; under `--exit-code`
or `--json` it **refuses** with a non-zero exit, because those modes feed a CI
gate or a parser that cannot see a stderr warning, and certifying a half-read
tree would make the gate vacuous. `--allow-partial` proceeds over whatever could
be read, in any mode, scope stated. One source is stricter: missing **live
states** refuse in every mode (the registry alone holds no state-only entities —
most reports would be false positives); an unread config file or dashboard risks
the opposite, false negatives — references that were never checked. A dashboard
Home Assistant holds **no config for is not a partial sweep** — the
auto-generated default, and equally a dashboard created but not yet saved: HA
holds nothing, so zero references there is the complete truth. `--exit-code`
stays green on a fresh instance, and one unsaved dashboard does not make
`validate` refuse to certify the tree.

**`scan` and `dash grep` take the same rule, one step softer.** They answer
"where is X?", so they still report what they found — with the same `partial
sweep: …` lines above the table, in the body where you can see them. Under
`--json` they **refuse** instead: that document is a bare array of rows with
nowhere to say the search was incomplete, and a short list parses exactly like a
complete one. Both take `--allow-partial` to get the partial array. An empty
result never claims more than it tested either: after a partial sweep the miss
reads `no reference to X in what could be scanned`, not `not referenced`.

The **config half can be short without failing**: the companion reports files
its walk could not read (a renamed `!include` target, a file it may not open),
and every `ref` command treats that as partial — `scan` says so, `validate`
refuses to certify, `replace` refuses in dry run and, if a confirmed run hits
it, names the files that may still hold the old id instead of reporting a
completed rename. One exception: `scan` and `replace` (and `ent rename`) ask
about one id, and a skipped file whose raw text does not contain it cannot hold
a reference to it. Such a file is **not a gap** — no refusal, no
`--allow-partial` — but it is still named as unread: `scan` prints `not a gap:
these config file(s) could not be read, but their text does not contain <id>:`
with one `<location>: <reason>` line each (under `--json` that note goes to the
log, the array has no place for it), `replace` adds a row with status `unread:
<reason>; text does not contain <id>`, and `ent rename`'s preview has
`unread_without_id`. A file the companion cannot check, or a companion older
than the check, counts as before. `validate` asks about every id at once and
`grep` about a free term, so for them every skipped file still counts.

**A missing companion is not a degraded source, and `--allow-partial` does not
cover it** — the companion is the transport for the config half, so every `ref`
command aborts in every mode when its discovery fails. Without the add-on (HA
Container, HA Core) `ref` does not run at all; `dash grep` still works over the
WebSocket API alone, but it answers "where is this value?", not "is the tree
clean?" — like `ref scan`, it prints the hits it found with exit 0 and states any
unread dashboard above them.

`replace` is dry-run until `--confirm` and aborts before writing anything if
the companion cannot be reached — a rename that silently skips config files is
the exact failure this command exists to prevent. The **default dashboard is
included** whenever it has a stored config. Three situations refuse with a
non-zero exit, before any write, unless `--allow-partial` is given: a dashboard
whose config could not be read, an energy configuration that could not be read
(either way the scan would be silently partial), and references in **YAML-mode
dashboards**, which HA's API cannot write — under `--allow-partial` those are
reported `skipped: yaml-mode` and everything else is renamed. **What went unread
is said, in the preview and in the result** (D-359): under `--allow-partial` the
text names each unread source in a `partial sweep: …` line below the
`searched:` line (`partial sweep: the energy configuration could not be read, so
references in it are unknown:` and the reason), and the `--json` preview carries
it in `details.unread` (`energy configuration: <reason>`, one `; `-separated
clause per source). A confirmed run's `--json` is the bare report, so there the
scope goes to the log: the `--allow-partial` you passed is the acknowledgement.
`ent rename --allow-partial` does the same: its preview has `unread`, and the
reference report after the registry update has the `partial sweep:` lines. A
confirmed run is idempotent, so re-running after a partial failure is safe.

**What `replace` finds but does not write** (D-263, companion C-19, D-359): a
reference in an **ESPHome node file** (the change only takes effect after a
reflash, and a node file is firmware source, not config Home Assistant reloads),
in a **config entry's options** (an entry changes through its options flow,
`hactl config options <entry_id>`, never by editing `.storage`), or in the
**energy configuration** — read as `scan` reads it, every string equal to the
old value, and changed in the Energy dashboard's settings: hactl does not write
it (`energy/save_prefs` is unprobed). All three are reported, never written.
The header then ends `· energy` (`· energy none (not set up)`, `· energy
unread`). They refuse the run like YAML-mode dashboards do:
without `--allow-partial` the preview shows the plan and then refuses, and a
confirmed run refuses before writing anything, naming each reference and why —
`esphome/livingroom.yaml at sensor[0].entity_id: esphome (reflash needed)`,
`config_entry:01J… (min_max "Living room avg") at options.entity_ids[0]: config
entry 01J… (use the options flow)`, `energy: device_consumption[0].stat_consumption
(change it in the Energy dashboard)`. Under `--allow-partial` they are rows with
status `skipped: <reason>`, and the preview counts them apart from what it would
rename: `dry-run: would rename "sensor.old" → "sensor.new" (5 occurrence(s));
not written: 2 (esphome 1, entries 1)`. Rename them by hand: edit and reflash
the node, step through the helper's options flow, pick the new entity in the
Energy dashboard's settings.

### Logs & custom components

```bash
hactl log --errors                        # ERROR-level entries only
hactl log --warnings                      # WARNING-level entries only (operational signals)
hactl log --errors --warnings --unique    # both levels, deduplicated, sorted by count
hactl log --component zha                 # filter by component name (substring)
hactl log --errors --since 2h             # only entries from the last 2 hours
hactl log --json                          # whole messages, whole logger names
hactl log --full                          # whole messages in the text table too
hactl log show log:f2                     # full detail: timestamp, component, message

hactl cc ls                               # installed custom components + versions
hactl cc show hacs                        # CC details + entity count
hactl cc logs hacs --unique               # CC-specific errors, deduplicated
```

The message column is shortened **for the text table only** — `--json` carries
the message Home Assistant sent, tracebacks and all, and `--full` shows it in
the table too. A cell always renders as one line; where a message had more, the
table marks the fold with `⏎` and `log show <id>` prints the whole thing.

The `component` column works the same way, in the other direction: `--component`
matches the **full dotted logger name**, the table shows its last segment, and
`--json` carries the full name — so `log --component template --json` reports
`homeassistant.components.template.config`, the value the match was made
against, not `config`. All four views (`log`, `log --unique`, `cc logs`,
`cc logs --unique`) carry `id`, so any row can be drilled into with `log show`.

`cc logs <name>` takes the name of an **installed custom component** — the ones
`cc ls` prints — and refuses anything else, like `cc show`. "no log entries for
X" therefore means X is installed and quiet, never that X was a typo.

`cc show` attributes entities through the entity registry's `platform` field,
which names the integration that created them — never through the entity_id,
whose first segment is the *entity* domain (`powercalc` publishes `sensor.*`).
`entities: N` counts the entities HA holds a state for. When the registry
attributes more than that to the component, the line says so and names the
usual reason — `entities: 159 (registry: 402, of which 243 disabled)` — because
a disabled entity is one the integration owns and somebody turned off, not one
that does not exist. `--json` carries `entity_count`, `disabled_count` and
`registry_count` with the ids behind each; `--full` lists both sets.

Log source: WS `system_log/list` (structured, preferred) with automatic fallback to REST `/api/error_log`.

HA's system log is a fixed-size in-memory buffer, not a time-indexed store, so
`log` and `cc logs` show **the whole buffer by default** — the global `--since`
default of 24h is deliberately not applied, because the buffer routinely holds
older entries and hiding them is the opposite of what these commands are for.
Passing `--since` explicitly narrows the buffer to that window (entries whose
timestamp cannot be parsed are kept rather than silently dropped).

`hactl log` shows **Home Assistant core** logs only. Add-on logs (including the
companion's own WireGuard/dyndns monitor output) run in a separate Supervisor
container and never reach the core logger — they will **not** appear here. To read
the companion's own logs, use `hactl companion logs` (see below).

```bash
hactl companion logs                           # recent companion add-on logs
hactl companion logs --component wireguard      # just the WG tunnel + dyndns monitor
hactl companion logs --component wireguard --since 1h --level warning
```

Companion logs come from an in-memory ring buffer on the add-on, fetched over the
same Ingress lifeline as the other companion commands. `--since` sets the time
window; `--top` caps the printed line count only — with `--json` you always get
the whole window. A record the companion logged with an exception (companion
v2026.11.6 and later) carries its traceback: the lines after the first are printed
indented by four spaces under the record, so each record still starts with its time.
Requires hactl-companion.

### Cache & version

```bash
hactl cache status                        # age + size + item counts per category
hactl cache refresh traces                # pull fresh trace data
hactl cache refresh                       # refresh everything
hactl cache clear                         # wipe all local cache, stable IDs included

hactl version                             # version, commit, build date (same first line as --version)
hactl rtfm                                # print this manual (for LLM self-teaching)
hactl rtfm --reference policy             # a family's reference section, which no command delivers on its own
hactl rtfm --skill policy-setup           # a procedure for an agent, shipped in the binary (today: policy-setup)
```

The cache is derived local state that hactl rebuilds as it is used, so clearing or refreshing it destroys nothing Home Assistant holds: `cache clear` and `cache refresh` are reads — no `--confirm`, no policy write verb, allowed on a read-only MCP server (D-360). A refresh reads Home Assistant under the read rules, so what a profile hides is not cached. Several hactl processes may use one cache at once (a writer waits up to 5 s for another's lock), and `cache clear` repairs a cache database that is damaged — not a database any more — by removing its files; the audit log in `cache/` is never touched (D-366).

### WireGuard (companion lifeline)

```bash
hactl companion wireguard status                       # tunnel state, handshake, rx/tx, monitor; while down: startup retries
hactl companion wireguard config -f peer.conf --confirm # push a .conf (persisted on /data)
hactl companion wireguard up --confirm                 # bring the tunnel up now
hactl companion wireguard down --confirm               # bring the tunnel down now
```

Manages the companion's WireGuard tunnel — the remote lifeline hactl rides over. The
endpoints are Ingress-only (a bare bearer token gets 401); this command handles the
Supervisor Ingress session auth automatically. Configs persist on the add-on's `/data`
volume; `up`/`down` only affect the live interface. To have the tunnel return after a
reboot, set the add-on's `vpn.enabled` option (it reconciles on every add-on (re)start). If the
network is not there at that moment, the add-on keeps trying, at least every 5 minutes;
`status` of the inactive tunnel then shows `startup  retrying` with the attempt, the next
try and the last error, and `down --confirm` ends the retries (companion v2026.12.0 or newer).
Mutations are dry-run by default — pass `--confirm` to apply. Use `--tunnel <name>` for a
non-default tunnel (default `wg0`). Requires hactl-companion.

### Policy (permission guardrail)

```bash
hactl policy show                                  # the profile in effect, its rules, the file it came from
hactl policy check entity:lock.front_door control  # exit 0 allowed, 1 denied; names the rule that decided
hactl policy check automation:pg_heating write     # every write verb at once; exit 0 only if every enforced one is allowed
hactl policy lint                                  # validate the file, then check every rule against the live instance
hactl policy lint --allow-partial                  # accept what lint could not check (it is still listed)
hactl rtfm --skill policy-setup                    # asked to propose your own rules: how to draft them
hactl policy lint --file policy.draft.yaml         # check a draft; show and check take --file too
hactl policy review --file policy.draft.yaml       # what the draft would allow here, in counts and names
hactl rtfm --reference policy                      # the full reference: file format, grammar, every --json field
```

**A guardrail against mistakes, not a security boundary.** `<instance>/policy.yaml` tells hactl what may be changed. It stops a misread instruction, a target wider than meant, a typo in an id; it does not stop anything with a shell — the token in `.env` can do everything. **The file is the owner's: never edit, move or delete `policy.yaml`.** Only the owner puts a policy in effect, with `hactl policy activate` in a terminal of their own; you may draft one (`policy.draft.yaml`, see `hactl rtfm --skill policy-setup`), never activate it. A denial is an answer to report, not an obstacle to remove.

**What is enforced.** While a profile is in effect, every command that switches, edits, creates or deletes something works out everything its `--confirm` run would touch and checks all of it in the dry run, and again under `--confirm`, before its first write. All or nothing: if one of 40 files is denied, none is written. Every command that reads is filtered the same way: a listing drops what the profile may not read and ends with `hidden by policy: N (profile <p>)`, a denied attribute reads `<denied>`, and reading one denied thing is refused (see "Enforcement (reads)"). Without `policy.yaml` nothing changes and nothing is checked.

**A refusal** exits 1 with the error class `policy_denied`; the report is on stdout:

```console
$ hactl auto delete prod_heating
policy_denied: would delete automation — refused by policy, nothing was written
  denied: delete automation:prod_heating — deny "automation:prod_*" [delete] (line 14)
  checked: 2 resources, 1 denied
  profile: agent (selected by active)
  hint: the owner would change the rule on line 14; allowed: 1 of 2 checked resources, but the command is refused as a whole — ask the owner; a change goes through a draft and `hactl policy activate`
```

stderr carries one summary line, `policy_denied: 1 of 2 resources denied (profile agent)`. With `--json` it is the preview object with `"ok": false`, `"error": "policy_denied"`, every denial under `details.policy.denied` and the same `hint`.

Read the rule each `denied:` line names:

- `deny "…"` — the owner wrote a rule against this;
- `default: deny` — no rule allows it; an indented `where not met:` line under it says that an allow matched but its area or label did not hold for this resource;
- `fail-closed: …` — hactl could not work out everything the command would touch (Home Assistant did not answer, a file could not be read), so it refused rather than guess.

Report the refusal to the user with the rule and its line. Do not work around it: dropping the denied part is a different, narrower command, which the user confirms like any other. A refused dry run does not open the `--confirm` window. A `--confirm` can still be refused after its preview passed — when the policy, an area or a label, or what a service call reaches changed in between — and the refusal says so.

**Ask before you act.** `policy check <resource> <verb>` answers without changing anything. Verbs: `read`, `control` (switch: `svc call`, `script run`), `edit`, `create`, `delete`, or `write` for every write verb that applies there. A resource is `<kind>:<id>[/<sub>]`: `entity:light.kitchen`, `entity:light.kitchen/registry/labels`, `automation:<config id>` (the `id:` in its config — `config_id` in `auto ls --json` — not the alias), `script:<id>/run`, `helper:<domain>/<id>`, `dashboard:<url_path>/views/<path>`, `service:light.turn_on`, `file:packages/x.yaml`. The answer names the rule that decided it; the exit code is the verdict. The reference lists every kind and sub-resource.

**A broken file** — a typo, an unknown key — refuses every command except `policy show`, `policy lint`, `version`, `help`, `completion` and `rtfm` (and the owner's `policy activate` and `agent add`), with one `policy_broken: <file>:<line>: <message>` line per problem. The owner fixes it; report it, do not edit it.

**Over MCP**, a server started without `--allow-writes` refuses every write first; with it, the policy decides each write exactly as on the command line.

**Writing or reviewing a policy?** Run `policy lint` before relying on a deny: a misspelt deny matches nothing and protects nothing. Everything else — the file format, matching, what each command checks, every `--json` field, worked examples such as protecting one automation — is in `hactl rtfm --reference policy`.

### Policy reference

The policy family's full contract: the file format, the address grammar, how a verdict is reached, what each write command checks, and every `--json` field. Nothing delivers it automatically — `hactl rtfm --reference policy` prints it (D-121); the how-to above is what a caller working under a policy needs.

```bash
hactl policy show --as agent                       # what-if: another declared profile's rules; changes nothing
hactl policy show --json
hactl policy check entity:device_tracker.jan/attr/latitude read --as agent   # what-if verdict
hactl policy check automation:pg_heating edit --json
hactl policy check entity:lock.front_door write --json   # one verdict per write verb that applies
```

**A guardrail against mistakes, not a security boundary: the token in .env can do everything** (D-51, level A). A policy stops a misread instruction, a too-wide target or a typo in an id; it does not stop anything with a shell, which can reach Home Assistant directly or edit the file. hactl reads `<instance>/policy.yaml` and writes it in exactly two places, both the owner's and both behind a terminal: `policy activate` and `agent add`'s read-only starter (D-148). The policy is the owner's: never edit, move or delete `policy.yaml`. A denial is an answer to report, not an obstacle to remove.

**Writes and reads are enforced.** Every command that changes something — `control`, `edit`, `create`, `delete` — checks its whole plan against the policy in its dry run and again under `--confirm`, and refuses before its first write if anything in the plan is denied (see "Enforcement" below). Every command that reads filters what it reads the same way: a listing drops what you may not read and says how many, a denied attribute reads `<denied>`, and reading one denied thing is refused (see "Enforcement (reads)"). `policy show` says `enforced: writes and reads` (`"enforced": true`, `"enforced_verbs": ["read", "control", "edit", "create", "delete"]` in `--json`).

**No file, no change.** Without `policy.yaml` everything is allowed, byte-identical to hactl without a policy (D-58) — in what every command sends, writes and prints as its own answer (D-108): `policy show` says `no policy file`, `policy check` allows everything with rule `no policy file`, `policy lint` reports nothing and exits 0.

#### Policy file format

```yaml
# <instance>/policy.yaml
version: 1
active: agent                     # the profile in effect, for CLI and MCP alike
profiles:
  default:                        # in effect when there is no active:
    deny:
      "entity:lock.*":                  [write]
  agent:
    default: deny
    allow:
      "entity:*":                       [read]
      "entity:light.*":                 [control]
      "service:light.*":                [control]
      "automation:pg_*":                [read, edit, create]
      "entity:*/registry/labels":       [edit]
    deny:
      "entity:lock.*":                  [read, write]
      "entity:device_tracker.*/attr/latitude":  [read]
      "file:**":                        [write]
    where:
      "entity:light.*": { area: wohnzimmer }
```

- `version` — required, the integer `1`.
- `active` — optional, the name of a declared profile.
- `profiles` — optional, a mapping of profile name to profile. A profile has up to five keys:
  - `default` — `deny` or `allow`; omitted means `allow`. Only a profile that declares `default: deny` denies what no rule matched (D-52).
  - `allow`, `deny` — a mapping of resource pattern to a non-empty list of verbs.
  - `indirect` — optional; the only value is `unchecked`, which switches off the check of what a written automation, script or template would do (D-135). Omitted means checked.
  - `where` — a mapping of an `allow` pattern of the same profile, written exactly as in `allow`, to a selector `{area: <v>, label: <v>}`. A value is a string or a non-empty list of strings, held to the same Unicode rule as an id (D-69, under Resources).

**An instance that must have a policy** (D-136). `HACTL_POLICY=required` in the instance's `.env` turns a missing `policy.yaml` from "allow-all" (D-58) into a refusal: every command except `version`, `help`, `completion`, `rtfm`, `policy show` and `policy lint` exits 1 with `policy_missing: <path> — this instance requires a policy; the owner restores it` on stderr, followed by a `why:` line (the file does not exist, or selects no profile) and a `hint:` line. A `policy.yaml` that exists but selects no profile (`implicit-allow-all`) is refused the same way. An agent's instance directory should always carry it; `hactl agent add` writes it.

**Which profile applies** (D-61, D-62). Only the file selects it, never the caller: there is no `--profile` flag, no `HACTL_PROFILE` variable and no `hactl mcp --profile`; the owner switches profile by editing `active:`.

| the file has | profile in effect | `selected_by` |
|---|---|---|
| no file at all | none — allow-all | `no-file` |
| `active: <p>` | `<p>` | `active` |
| no `active:`, a profile named `default` | `default` | `default-profile` |
| no `active:`, no `default` profile | none — allow-all, and `policy show` says so loudly: `ALLOW-ALL` | `implicit-allow-all` |
| (`--as <p>` on `show`/`check`) | `<p>`, for this answer only | `what-if` |

`--as <profile>` is a read-only what-if: it evaluates another declared profile and never changes the effective one. Its output says `what-if` (`"what_if": true`). It names a declared profile; any other name, and any name when there is no file, is refused (exit 1).

Nor does the caller choose the instance, and with it the policy file, per call over MCP (D-64): an `hactl mcp --dir <instance>` server refuses a call whose `--dir` names another directory (see "MCP server"). On the CLI, `--dir` picks the instance as always — another instance directory is another instance, with its own `policy.yaml`.

**A broken file fails closed** (D-60). A file hactl cannot read as a policy is refused, never read leniently, because a typo must never silently become allow-all. Broken means any of:

- not valid YAML, the top level is not a mapping, or more than one YAML document (a second `---` would be ignored);
- a YAML anchor, alias or merge key (`&d`, `*d`, `<<:`) anywhere, an anchor nothing refers to included — write every value out;
- any mapping key twice at any level (top level, a profile name, a profile's keys, an `allow`/`deny` pattern, a `where` pattern, a selector key) — both lines are named;
- a key this section does not define, at any level (`profile:` for `profiles:`, `allows:`, a selector key other than `area`/`label`);
- a value of the wrong shape: `profiles`, a profile, `allow`, `deny`, `where` or a selector that is not a mapping — an empty `agent:` included (write `agent: {}`);
- `version` missing or not `1`;
- `active` present but empty (`active:`, `active: ~`, `active: ""`) or not a string, or naming a profile the file does not declare;
- `default` other than `allow` or `deny`;
- a pattern that breaks the grammar below — unknown kind, wrong number of id segments, unknown sub-resource, a wildcard where the grammar wants a literal, a `system` id that names (or, as a glob, matches) none of its set, a character outside the id's charset, a `.`/`..` or ambiguous `block` segment in a `file` id, or an `entity`/`service` id with neither a `.` nor a wildcard (it can never match: `entity:front_door` — write `entity:*.front_door`; D-63);
- a verb list that is empty, not a list, or holds an unknown verb (`wirte`);
- a `where` key that is not an `allow` pattern of the same profile, a `where` on a kind other than `entity` and `device` (or on `*`), an empty selector, or an empty selector value;
- a `policy.yml` in the instance directory — hactl reads only `policy.yaml`, and a policy saved under the wrong name must not silently be no policy;
- a `policy.yaml` (or `policy.yml`) that exists but cannot be read — a dangling symlink, a directory, no permission: the error names the path, and it is never `no policy file`.

Every problem is one line, worded the same everywhere — in `policy show` and `policy lint` (stdout), in `policy check` and every refused command (stderr), and in an MCP refusal: `policy_broken: <file>:<line>: <message>`. An unknown verb, key, kind, sub-resource word or registry field name ends ` — did you mean "<word>"?` when a valid word of that position is within two edits (the nearest; a tie goes to the first in this manual's order): `policy_broken: /home/u/ha/home/policy.yaml:12: verbs for "entity:lock.*": unknown verb "wirte" (want read, control, edit, create, delete or write) — did you mean "write"?`. The output closes with one line, `policy_broken: policy.yaml belongs to the owner; only the owner changes it, through `hactl policy activate` — report this, do not edit it` (D-117). `policy show` and `policy lint` report the problems (exit 1; their stderr line is `policy_broken: <n> problem(s) in <file>`); `policy check` refuses (exit 1, empty stdout). **Every other command refuses the same way** — exit 1, the problem lines and the closing line on stderr, nothing on stdout, nothing sent to Home Assistant — reads included, because a file that cannot be read cannot say which reads it would have allowed. The only commands that still run are `policy show` and `policy lint` (so you can see what to fix) and the ones that read no instance and send nothing: `version` (and `--version`), `help` (and `--help`), `completion` and `rtfm`. `setup` refuses like every other command — fix the file first. `hactl mcp` starts, and refuses each tool call the same way except that same list (D-60); the file is read again on every call, so fixing it takes effect without a restart.

#### Resources

A rule pattern and a `policy check` resource share one address grammar:

```
<kind>:<id>[/<sub>[/<sub>]]
```

The id is Home Assistant's own identifier, written exactly as hactl prints it (an automation's config id, not its alias — D-1).

| kind | id | sub-resources |
|---|---|---|
| `entity` | entity_id (`light.kitchen`) | `state` · `attr/<name>` · `registry/<field>`, field one of `name` `area_id` `labels` `icon` `disabled_by` `entity_id` · `history` · `stats` |
| `device` | device_id | `registry/<field>`, field one of `area_id` `labels` `name_by_user` |
| `area` · `floor` · `label` | registry id | — |
| `automation` | config id | `config` · `trace` |
| `script` | config id (the object id) | `config` · `trace` · `run` |
| `template` | unique_id — of a YAML template entity; a template helper made in the UI is a config entry (`config_entry:<entry_id>`, its entity `entity:<id>`), not a `template:` | `config` |
| `helper` | `<domain>/<id>` — two segments (`input_boolean/guest_mode`); `edit` on its `config` is the display-name write of `helper create --source storage` (D-242), and switching one is `control` on its entity | `config` |
| `dashboard` | url_path; the default dashboard is the empty id (`dashboard:`, `dashboard:/views/home`) | `views/<path>` · `resources` |
| `config_entry` | entry_id | `options` · `flow` |
| `file` | companion-relative path, one or more segments | `block/<id>` |
| `service` | `<domain>.<service>` | — |
| `system` | one of `logs` `wireguard` `reload` `check_config` `cache` `template` | `<domain>`, below `reload` only (`system:reload/automation`) |

- A sub-resource path may stop early: `entity:x/attr` is every attribute of `x`, `entity:x/registry` every registry field.
- Sub-resource words (`attr`, `registry`, `views`, `block`, …) and the registry field names are literal: a misspelling is a broken file, not a rule that matches nothing.
- For `file`, a trailing `/block/<id>` is always the block sub-resource; everything before it is the path. A segment named `block` (in any case) anywhere else — `file:a/block`, `file:a/block/b/c.yaml`, `file:block/x` with no path before it — is refused as ambiguous with the block sub-resource (D-67).
- A `file` path never holds a `.` or `..` segment (`file:./secrets.yaml`, `file:packages/../secrets.yaml`): refused, never canonicalised (D-67).
- **Id charset** (D-68). `entity` and `service` ids: ASCII letters, digits, `_` and `.`; `helper`: ASCII letters, digits and `_` in each of its two segments; `area`, `floor`, `label`: ASCII letters, digits and `_` — Home Assistant's own charset, letters in any case (D-2). Patterns may add `*` and `?`. Every other kind's id takes any character except these, which no id segment and no free sub-resource segment (`attr/<name>`, `views/<path>`, `block/<id>`, `reload/<domain>`) of any kind may hold: white space at either end (a leading or trailing space, a trailing no-break space), a control character anywhere (a tab, NUL), and an invisible format character anywhere (Unicode category Cf: zero-width space and joiners, word joiner, BOM, soft hyphen, bidi overrides). White space inside is allowed where Home Assistant allows it — in `automation`, `script` and `template` ids, `dashboard` url_paths, `file` paths and every free sub-resource segment (`file:packages/my file.yaml`, `entity:weather.home/attr/Hourly forecast`); `device` and `config_entry` ids, which Home Assistant generates, hold no white space at all. Free sub-resource segments take no other charset.
- **One Unicode rule for every text site** (D-69). In every id, every free sub-resource segment and every `where:` value, anywhere in the text, these are refused as well: any White_Space character other than the ASCII space (a no-break space, an ideographic space, a line or paragraph separator, a tab), any Default_Ignorable_Code_Point (a variation selector, a combining grapheme joiner, a Hangul filler, besides the format characters above), and bytes that are not valid UTF-8. The ASCII space stays refused at either end. The same rule applies to every id hactl reads off an outgoing request (see Enforcement): a request whose id breaks it cannot be mapped, and a write carrying it is refused.
- A `policy check` resource is concrete: it holds no `*` or `?`. A resource that breaks any rule of this section is refused (exit 1, nothing on stdout); a pattern that breaks one is a broken file.
- Kinds, sub-resource words and verbs are lowercase, exactly as written here.

#### Verbs

| verb | means | e.g. |
|---|---|---|
| `read` | see it | `ent show`, `config file`, `dash show` |
| `control` | change runtime state, not config | `svc call`, `script run` |
| `edit` | change an existing config or registry field | `auto apply`, `ent set-label`, `dash save` |
| `create` | bring a new resource into existence | `auto create`, `area create` |
| `delete` | remove it | `auto delete`, `dash delete`, `ent delete` |

`write` stands for the write verbs — `control`, `edit`, `create`, `delete` — **that apply at the rule's address** (D-53, D-110). A verb applies at an address only if some command asks for it there; the table below is the complete list, held in lockstep with what hactl's checks emit. A pattern covers its own address and everything below it, so a verb applies at a pattern when the table lists it at any address the pattern covers (`*` covers every kind). **A deny also holds every verb that changes what it covers from above** (D-125) — a part of it is denied, so all of it is: `create` and `delete` reach every part of what they create or delete, `control` on `entity:<id>` changes its `state` and `attr/…`, and `edit` on `file:<path>` rewrites its `block/…`. An allow does not: it grants only the part. So `"entity:*/registry/entity_id": [write]` means `[edit]` in an allow and `[edit, create, delete]` in a deny — never `control`, because no command switches a registry field; the no-renames rule is therefore `deny "entity:*/registry/entity_id": [edit]`, since with `[write]` it refuses deleting (and creating) every entity, and `policy lint` reports each allow it overrides as `blocked-by-part` (D-127) — while `"entity:lock.*": [write]` means all four, `deny "entity:lock.*/state": [write]` means control, create and delete, and `"system:reload/*": [write]` means nothing. `policy show` lists the result as `expanded` (in text, ` → [<verbs>]` after a rule holding `write`). `read` applies at every address.

| address | write verbs that apply there |
|---|---|
| `entity:<id>` | control, create, delete |
| `entity:<id>/registry/<field>` | edit |
| `entity:<id>/stats` | edit, delete |
| `device:<id>` | delete |
| `device:<id>/registry/<field>` | edit |
| `area:<id>` | create, edit, delete |
| `floor:<id>`, `label:<id>` | create, delete |
| `automation:<id>`, `template:<id>`, `helper:<domain>/<id>`, `script:<id>` | control (checked for denies only — Enforcement, "Service calls: reach"), create, delete |
| `automation:<id>/config`, `template:<id>/config`, `script:<id>/config`, `helper:<domain>/<id>/config` | edit |
| `script:<id>/run` | control |
| `dashboard:<url_path>`, `dashboard:<url_path>/views/<path>` | create, edit, delete |
| `config_entry:<id>` | create, edit, delete |
| `config_entry:<id>/options` | edit |
| `file:<path>` | create, edit, delete |
| `service:<domain>.<service>` | control |
| `system:wireguard` | control, edit |
| every other address: `entity:<id>/state`, `/attr/<name>`, `/history`; `automation:<id>/trace`, `script:<id>/trace`; `dashboard:<url_path>/resources`; `config_entry:<id>/flow`; `file:<path>/block/<id>`; `system:logs`, `system:check_config`, `system:reload`, `system:template`, `system:cache` (D-360) | none — `read` only |

A verb written by name is kept as written, on any kind — the file is not broken, and a check of exactly that address still matches it — but a write verb that applies nowhere its pattern reaches (for a deny, counting the verbs that change it from above) decides nothing a command asks: `policy lint` reports it as `verb-not-applicable`, and a `write` that applies to nothing the same way. `policy check` accepts `write` and answers each write verb that applies at the resource (see `policy check`).

#### Matching

- The pattern `*` matches every resource of every kind.
- Otherwise the kind must be equal, and the id is matched **segment by segment** with the same glob engine as `--pattern`: case-insensitive (D-2), `*` any run of characters and `?` exactly one character (one Unicode code point, not one byte — `file:k?che.yaml` matches `küche.yaml`), but neither crosses a `/`. A segment that is exactly `**` matches zero or more whole segments, and only in a `file` id (`file:packages/**`).
- **The full id only** (D-63). Unlike `--pattern`, a policy pattern has no second anchor after the domain (D-28 is for filters): `entity:kitchen*` matches no entity, because every entity id starts with its domain, and `entity:sensor.*` does not match `binary_sensor.x`. Across domains write the domain as a wildcard: `entity:*.front_door` matches `lock.front_door` and `cover.front_door`. An `entity` or `service` pattern with neither a `.` nor a wildcard (`entity:front_door`, `service:turn_on`) can never match and is a broken file.
- **Unlike `--pattern`, a pattern without a wildcard is exact, never a substring.** `entity:light.kitchen` matches `light.kitchen` (any case) and not `light.kitchen_2`: a filter may err towards more rows, an allow may not err towards more rights.
- A pattern without a sub-resource covers the resource and everything below it. A pattern with one covers that sub-resource and everything below it, and not the resource itself (each sub segment glob-matched the same way).

#### Evaluation

For one resource and one verb, in the effective profile (D-52):

1. **A deny that matches decides: denied.**
2. Otherwise, **an allow that matches decides: allowed** — if it has a `where:`, only when the selector holds.
3. Otherwise, **the profile default decides:** `default: deny` denies, anything else allows.
4. **Partial** (D-66). If steps 2–3 allowed the resource but a deny of the same profile, for the same verb, covers a strict descendant of it **and that verb applies at the deny's own address** — the table's verbs there, or a verb that changes it from above (Verbs, D-110, D-125) — the verdict is partial. A strict descendant is the same kind and id with one or more further sub-resource segments: `deny "entity:*/registry/entity_id" [edit]` covers a descendant of `entity:light.x` and of `entity:light.x/registry`, and a deny on `entity:device_tracker.*/attr/latitude` one of `entity:device_tracker.jan`. A `file` path is not a descendant of another path — a deny on `file:packages/x.yaml` leaves `file:packages` whole; `file:packages/x.yaml/block/b` is a descendant of `file:packages/x.yaml`.
   - For a write verb (`control`, `edit`, `create`, `delete`) **partial is denied**: the rule named is the first of those descendant denies.
   - For `read` **partial is allowed**: the rule named is still the one that allowed it, and the descendant denies are listed — the parts a read masks (D-54; see "Enforcement (reads)").

   A deny whose verb does not apply where the deny sits never makes anything partial: `deny "entity:*/registry/entity_id" [write]` holds no `control`, so `control entity:light.x` is allowed, and an explicit `deny "entity:*/registry/labels" [control]` refuses nothing — no command's `control` changes a registry field, and `policy lint` says so. A verb that changes the deny's part does make it partial: `deny "automation:x/config" [write]` refuses `delete automation:x` (deleting the automation deletes its config), `deny "entity:lock.*/state" [control]` refuses a service call on a lock, and `deny "file:x.yaml/block/b" [edit]` refuses an edit of `file:x.yaml`. A deny that matches the resource itself, or an ancestor of it, is step 1, never partial. A verdict with no profile in effect (`no policy file`, implicit allow-all) is never partial.

Rule order in the file means nothing; deny always overrides allow, so there are no exceptions to exceptions — narrow the allow instead. A parent covers its children: `read` on `entity:light.kitchen` covers `entity:light.kitchen/attr/brightness`. A deny on a child cuts out only the child — and makes a check on the parent partial (step 4). An allow on a child alone grants only the child (`entity:*/registry/labels` [edit] allows editing labels and nothing else of the entity). When several rules of the deciding kind match, the one named is the first in the file: the lowest line, then the leftmost column (two rules can share a line in a flow mapping, `deny: {"entity:lock.*": [write], "entity:*": [control]}`).

**Selectors** (`where:`, D-55) narrow an allow on an `entity` or `device` pattern and are evaluated live on every check — a relabel takes effect at once. `area` holds when the resource's area matches by id or name: for an entity its effective area, its own or else its device's (H-8); for a device its own. `label` holds when one of the resource's own labels matches by id or name (an entity does not inherit its device's labels). Values glob like patterns; several values of one key are alternatives; `area` and `label` together must both hold. A selector is evaluated only while it can still change the verdict or the rule it names: never when a deny matches the resource (step 1), and the narrowed allows that match are tried in file order (line, then column) — none after an allow that already grants, and none placed after a matching allow without `where:`. If a tried selector cannot be evaluated — Home Assistant unreachable — that narrowed allow does **not** match, the next one is tried, and the verdict says so in a note. A tried selector that evaluated to false is reported when no allow granted, so a denial by the default says which narrowed allow matched the resource and why its selector did not hold (`unmet_where`, text `where not met:`, D-112): the reason names the first key that failed, area before label — `input_boolean.pg_x has no label pg_core_label`, `light.desk is in area office, not wohnzimmer`, `light.desk has no area` (an entity's area is its own, or else its device's). A selector never tried is not evaluated and not noted.

Every verdict names what decided it, as `deny "entity:lock.*" [read write]`, `allow "entity:light.*" [control] where area=wohnzimmer`, `default: deny`, `default: allow`, `no policy file`, or `implicit allow-all: no active: and no default profile`. A rule is shown with its verbs as written.

#### Enforcement (writes)

**When it applies.** Only while a profile is in effect (D-74). With no `policy.yaml`, or with a file that puts no profile in effect (`implicit-allow-all`), every command behaves byte-identically to hactl without a policy (D-58): no check, no extra request to Home Assistant, no audit line. This section covers the write verbs — `control`, `edit`, `create`, `delete`; `read` is enforced too (see "Enforcement (reads)").

**The plan is checked in the dry run.** Every write command first works out everything its confirmed run would touch — each `(resource, verb)`, including the follow-up writes the command makes on its own — and checks all of it **before printing its preview**. `--confirm` checks the same plan again before its first write. So a dry run refuses exactly what `--confirm` would refuse, naming the same rule (preview parity, H-2). A passing dry run means the confirmed run is allowed **as long as nothing it depends on changes**: `--confirm` re-reads `policy.yaml`, re-evaluates `where:` selectors and recomputes a service call's reach, so a moved or relabelled entity or a grown area can still refuse it — and that refusal says the preview had passed under this policy (D-80, D-215). A preview counts for that only under the policy it passed under — the same active profile and the same file content: after an edited policy or another profile, a refused `--confirm` says `no preview of this command passed under this policy` instead. A refused dry run does not count as the dry run that authorises `--confirm`: the 30-minute window opens only on a preview that passed, so a `--confirm` right after a refused preview is refused by the confirm guard (its own message, no rule) before the policy is asked. The commands that write without `--confirm` (`cache clear`, `cache refresh`, `config flow-inspect`, `config show`'s probe) check the same way before they write.

**All or nothing** (E-7). If any resource in the plan is denied, the whole command is refused and nothing is written — also when the other 39 of 40 files are allowed. The refusal lists **every** denied resource, not only the first. `--allow-partial` never overrides a denial: it accepts sources that could not be *read*, not resources the policy refuses.

**What a refusal looks like.** Exit 1, the error class `policy_denied`, the report on stdout, one summary line on stderr:

```console
$ hactl auto delete prod_heating
policy_denied: would delete automation — refused by policy, nothing was written
  denied: delete automation:prod_heating — deny "automation:prod_*" [delete] (line 14)
  checked: 2 resources, 1 denied
  profile: agent (selected by active)
  hint: the owner would change the rule on line 14; allowed: 1 of 2 checked resources, but the command is refused as a whole — ask the owner; a change goes through a draft and `hactl policy activate`
$ echo $?
1
```

stderr: `policy_denied: 1 of 2 resources denied (profile agent)` — a count, never a repeat of the report (D-119). Under `--json` the report keeps the preview envelope, with `ok` false and the error class (D-70):

```json
{"dry_run": true, "ok": false, "error": "policy_denied", "action": "delete automation",
 "details": {"policy": {
   "denied": [{"resource": "automation:prod_heating", "verb": "delete",
               "rule": "deny \"automation:prod_*\" [delete]", "line": 14, "partial": false}],
   "checked": 2, "profile": "agent", "selected_by": "active", "level": "A", "written": []}},
 "hint": "the owner would change the rule on line 14; allowed: 1 of 2 checked resources, but the command is refused as a whole — ask the owner; a change goes through a draft and `hactl policy activate`"}
```

`dry_run` is `true` for a refused preview and `false` for a refused `--confirm`. `details.policy.denied` lists every denied `(resource, verb)` of the plan in plan order, each with the rule and line that decided it; `"partial": true` marks a denial by a deny on a part of the resource (below), and `"kind_wide": true` a check on every id of a kind, reported as `<kind>:*` (Ids Home Assistant mints, below). `checked` counts the plan's `(resource, verb)` pairs. `written` lists what had already been written when the refusal came — always `[]` for a refusal of the plan; non-empty only when a request was refused mid-run (a hactl bug to report) or when `ref replace` wrote outside its checked plan (below). A refusal hactl makes without a rule — fail-closed, below — has `rule` `fail-closed: <reason>` and `line` 0. A denial by `default: deny` after a narrowed allow was tried carries `"unmet_where": [{"rule": "allow \"entity:*.pg_*\" [control] where label=pg_core_label", "line": 9, "reason": "input_boolean.pg_x has no label pg_core_label"}]` (only when non-empty; Selectors), and the text adds `    where not met: <rule> (line <n>) — <reason>` under its `denied:` line; a denial by a deny on a part of the resource ends `— a part of it is denied, so all of it is`. An allowed preview, while a profile is in effect, adds `policy: <n> checked, allowed (profile <p>)` to its text and `"policy": {"checked": <n>, "profile": "<p>"}` to its `details`. A broken file is `policy_broken` (D-60), also exit 1.

**The hint** (D-118) is the report's last text line, `  hint: <text>`, and the JSON `hint` holds the same text. It is built from the denials' causes, in this order, joined by `; `: `the preview had passed under this policy, and something it depends on changed since (an area or label, a service call's reach)` for a refused `--confirm` whose preview passed under the same profile and policy file, `no preview of this command passed under this policy` for a refused `--confirm` with none (D-215; a command without `--confirm` says neither); `the owner would change the rule on line <n>[, <m>…]` for every line a deny decided (partial included), ascending; `nothing allows <resource>[ (and <k> more)]; the owner would add an allow` for denials by `default: deny`; `hactl could not check <resource> (<reason>), so it refused` for the first fail-closed denial; `allowed: <a> of <n> checked resources, but the command is refused as a whole` when only some were denied. It always ends `` — ask the owner; a change goes through a draft and `hactl policy activate` ``. A request-layer refusal whose plan had allowed the request says `hactl's own plan missed this request — a hactl bug to report; do not edit policy.yaml` instead. The hint never suggests `--confirm`. The one stderr line is `policy_denied: <m> of <n> resources denied (profile <p>)`, `<m>` the denials and `<n>` the checked pairs; a request-layer refusal appends ` — refused at the request layer[ although the command's plan allowed it (a hactl bug to report)]; already written: <what, or nothing>`.

**Partly denied means denied** (D-66). A write to a resource checks the resource *and* everything below it: with `deny "entity:*/registry/entity_id" [edit]`, a command that edits `entity:light.x` as a whole is refused, naming that deny. Commands write at the finest address they can: `ent set-label` checks `entity:<id>/registry/labels`, never the whole entity; `dash save` checks each changed view (`dashboard:<u>/views/<path>`), and the dashboard itself only for changes outside views, in a view without a `path`, or when the stored config could not be read; a dashboard Home Assistant holds no config for (`config_not_found`, e.g. right after `dash create`) is compared against an empty config, so each view its first save brings is a `create` (D-126); a first save that brings no view (`{}`, an empty or null `views`) is still `edit dashboard:<u>` — it stores a dashboard where none was (D-126); and a save of the very config Home Assistant already holds is `edit dashboard:<u>` too — it is still sent, and Home Assistant rewrites the dashboard and tells every open frontend to reload, so it is a write, never a no-op (D-180). **A change a command can address only at the parent is refused by any denied part, touched or not:** with `deny "dashboard:main/views/secret" [edit]`, changing `main`'s title (a non-view key) is refused. A view deny `[edit]` does not stop removing or re-adding the view through an allow of `create`/`delete` on the dashboard; `[write]` does, but then also refuses deleting and creating the dashboard itself (D-125, D-127). A deny on a part no command writes on its own still refuses every write that changes the part (Verbs, D-125): `deny "file:<path>/block/<id>" [edit]` refuses `ref replace` editing `file:<path>`, whichever block the rewrite touches, and `deny "automation:<id>/config" [write]` refuses `auto delete <id>`. Only a verb that cannot change the part refuses nothing — `deny "entity:*/registry/labels" [control]` — and `policy lint` reports such a rule as `verb-not-applicable`.

**What each write command checks.** `{x}` is the resolved identifier (an automation's config id, never its alias — D-1). The default dashboard is `dashboard:` however it was named (`""`, `lovelace`).

| command | checks |
|---|---|
| `svc call <d>.<s>` | `control service:<d>.<s>`, always (E-2) + `control` on every entity the call reaches, every entity named in `--data` and every member of a group or scene among them (E-1, below); `homeassistant.turn_on`/`turn_off`/`toggle` reach only the entities of a domain that has the service, + `control service:<domain>.<s>` for each such domain (D-211); a call that starts scripts (`script.<x>`, `script.turn_on`, `script.toggle`, `homeassistant.turn_on`/`toggle`) + `control script:{x}/run` for each; a call that starts a script or runs an automation (`automation.trigger`) + what the started stored config would do, checked as a written candidate, nested scripts included (D-207); + `control` on the typed address of every automation, script, helper or template entity it reaches, decided by denies only (below); + what a mapped service's own fields address (`group.set`'s `object_id`, `recorder.purge_entities`' `domains`, below), `delete` on what a service removes (`scene.delete`, `group.remove`, the scenes and groups a reload or restart drops) and `control entity:zone.home` for `homeassistant.set_location` and `reload_core_config` (below); an opaque service (`conversation.process`, `shell_command.*`, …) needs an allow by its exact name while the profile denies anything (below) |
| `script run <x>` | `control script:{x}/run` + `control service:script.turn_on` + `control entity:script.{x}` — `{x}` is the script's config key from the entity registry; when hactl cannot read it, the run of every script (`script:*/run`) is checked instead |
| `script apply <x>` | `edit script:{x}/config` + `control service:script.reload` (hactl reloads scripts itself after the write), checked before the diff is shown; an apply with no changes writes nothing and checks nothing |
| `script create`, `auto create`, `helper create <d>`, `tpl create` | `create` on the id the file declares: `script:{key}`, `automation:{id}`, `helper:<d>/{key}`, `template:{unique_id}` for every unique_id in the file — a template entity without `unique_id` has no address, so `tpl create` refuses it (`fail-closed: template entity without unique_id`); `helper create --source storage` adds `edit helper:<d>/{key}/config` when the file's `name:` needs the second write (D-242) |
| `auto apply <x>` | `edit automation:{x}/config`; a file whose `id:` differs from `x` or is missing is refused before the plan, with or without a policy (D-130) |
| `auto rollback [x]`, `rollback [x]` | `edit automation:{x}/config` (the target from the backup's name when no `x`); a backup whose own `id:` differs or is missing is refused before the plan, with or without a policy (D-130) |
| `auto delete`, `script delete`, `helper delete`, `tpl delete` | `delete` on the definition + `delete entity:{e}` for each registry entry the delete then removes (the cleanup after a delete is part of the plan); an automation without a config id (a YAML entry found by alias) is refused (`fail-closed: automation has no config id`); `helper delete` names the helper's domain in its request — always, with or without a policy (D-123) — so a slug that exists in two domains is deleted in the one `helper show` resolves rather than refused as ambiguous; a storage helper's delete is `delete helper:<d>/{id}` + `delete entity:{e}` of its registry entry, which Home Assistant removes with it (D-242) |
| `area create`, `floor create`, `label create` | `create` on **every** id of the kind (Home Assistant mints the id, below) |
| `area delete <x>` | `delete area:{x}` + `edit entity:{e}/registry/area_id` and `edit device:{d}/registry/area_id` for every entity and device whose own area it is + `control entity:{e}` for an entity that falls back to its device's area when an automation, script or template entity targets that area (D-195, below) |
| `floor delete <x>` | `delete floor:{x}` + `edit area:{a}` for every area on that floor |
| `label delete <x>` | `delete label:{x}` + `edit entity:{e}/registry/labels` and `edit device:{d}/registry/labels` for every entity and device holding it, `edit area:{a}` for every area holding it |
| `ent set-label`, `ent set-area` | `edit entity:{x}/registry/labels` / `…/registry/area_id` (`--clear` and `--remove` too) + `control entity:{x}` when an automation, script or template entity targets a label, area or floor the edit adds (below) |
| `device set-label`, `device set-area` | `edit device:{x}/registry/labels` / `…/registry/area_id` + `control` on each of the device's entities that a targeted label, area or floor the edit adds would reach (below) |
| `ent rename <old> <new>` | `edit entity:{old}/registry/entity_id` + `create entity:{new}` (E-5) + everything `ref replace` checks (E-7) + `control entity:{old}` when an automation, script or template entity targets `{new}` (below) |
| `ref replace <old> <new>` | `edit file:<path>` for every config file the rewrite touches + `edit automation:{id}/config` / `script:{key}/config` / `template:{uid}/config` for every automation, script or template entity a change lies in (a changed `id:` or `unique_id:` is a rename: + `create` on the new id) + `edit dashboard:<u>[/views/<v>]` for every dashboard it rewrites — all or nothing, so one denied entry in a file refuses the whole replace |
| `dash save`, `dash replace` | `edit` per changed view, `create`/`delete` per added/removed view, `edit dashboard:<u>` for the rest — against an empty config when Home Assistant holds none (D-126), as the whole dashboard when the stored config cannot be read or a save changes nothing (it is still sent, D-180) |
| `dash create`, `dash delete` | `create` / `delete dashboard:<url_path>` |
| `device delete <x>` | `delete device:{x}` + `delete device:{c}` for each child device + `delete entity:{e}` for each entity Home Assistant removes with them (the device's own config entry and subentry); an entity it only detaches is not in the plan; registries hactl could not read make it every device and entity. A ZHA device, removed through `zha.remove`: the same plan + `control service:zha.remove` (D-291) |
| `ent delete <x>…` | `delete entity:{x}` for each ghost the run deletes (a refused one is not checked) |
| `stats clear <id>…`, `stats clear --orphaned` | `delete entity:{id}/stats` for each statistic the run clears — named ids before anything else is decided, `--orphaned` for the ones its verdicts clear; an external statistic (`domain:name`) has no address and is refused under every profile (`fail-closed: no address`, D-257) |
| `stats merge <old> <new>` | `edit entity:{new}/stats` and `read entity:{old}/stats` — the merge copies the old rows to where the new id's readers see them — asked before anything else is decided. An external statistic is refused as above (D-354) |
| `stats merge --undo <backup>` | `edit` and `delete entity:{id}/stats` for the statistic the backup names |
| `config delete <x>` | `delete config_entry:{x}` + `delete` on every device and entity whose registry entry names that entry — checked as a deliberate superset (a device that also belongs to another entry is checked too) |
| `config rm <path>` | `delete file:<path>` + `delete file:<p>` for every path the move takes — the companion's dry run lists them, a directory's every file and symlink (D-267); the `--confirm` run sends the dry run first and the move only for the same path. A path or a moved path the grammar cannot address (a `.`, `..` or `block` segment) is refused. Any write under `hactl/` is refused by the built-in deny (D-268) |
| `config trash restore <id>` | `create file:<path>` + `create file:<p>` for every path in the companion's dry run's `restored` and every directory in its `recreated` (D-282); the `--confirm` run sends the dry run first and the restore only for the same id. A path the grammar cannot address is refused. Any write under `hactl/` is refused by the built-in deny (D-268) |
| `config trash empty --older <dur>` | `delete file:<trash>` + `delete file:<trash>.manifest.json` for every batch the companion's dry run lists, + `delete file:<path>` for a batch whose original path it names, + `delete file:<record>` for every restore record (D-324); the dry run is `read file:*` on every file, as `config trash ls` (D-281). The `--confirm` run sends the dry run first, and the deletion only under the same policy with a threshold at least the dry run's plus the seconds since it, so it deletes nothing the plan did not list. A path the grammar cannot address is refused |
| `config block-rm <file> <yaml-path>` | `edit file:<file>` + `read file:<file>`, the answer carries the file's bytes (D-321); known from the arguments and checked before anything is sent, so a deny on a block in the file (`file:<file>/block/<id>`) and the built-in deny on `file:hactl/**` (D-268) refuse it locally |
| `config options <x>` | `edit config_entry:{x}/options` |
| `config flow-step --options`, `config flow-inspect --options` | `edit config_entry:{x}/options`, the entry the flow belongs to — on every entry's options when hactl cannot tell which (a flow started by an earlier command) |
| `config flow-start`, `config flow-step`, `config flow-inspect` | `create` on every config entry id (and `edit` too for `flow-step` and `flow-inspect`: the flow may be reconfiguring an existing entry). `flow-inspect` is checked like a step because asking Home Assistant for a flow runs its current step — it can finish the flow (observed on 2026.12, D-365) |
| `companion wireguard config` / `up` / `down` | `edit` / `control` / `control system:wireguard` |
| `config show` | its options-flow probe needs `edit config_entry:{x}/options`; when denied, the probe is skipped with a note — `config show` itself is never refused for it |

**Service calls: reach** (E-1, D-59). A service call acts on whatever its target expands to — an area, a floor, a label, a device, a group. hactl asks Home Assistant for that set (`extract_from_target`, with groups expanded) in the dry run and requires `control` on each entity in it. A service counts as one domain's entity service only when its domain is not `homeassistant` and has live entities (`light.turn_on`): then only the available entities of that domain count. `homeassistant.turn_on`, `turn_off` and `toggle` call `<domain>.<service>` for each domain of the expanded target and skip a domain without that service (observed on HA 2026.11: a cover, a lock, an alarm panel — also one inside a group — keep their state; D-211): hactl reads Home Assistant's service list (`GET /api/services`, once per invocation, as its own question) and keeps only the entities of a domain other than `homeassistant` that has the service; the target's entity ids are not counted again as data. A member a kept entity forwards the call to (a scene's lock, below) is kept whatever its domain. If the service list cannot be read, the whole set counts. Any other service — an integration's own service such as `zwave_js.clear_lock_usercode` that acts on `lock` entities, anything hactl cannot classify — is checked against the whole set the target names, across domains; this can refuse more than the call would touch, never less. `entity_id: all` (in any case) is never sent to that question: it means every live entity of the service's domain for an entity service, every live entity of a domain that has the service for `homeassistant.turn_on`/`turn_off`/`toggle` (Home Assistant answered `all` there with 400 on 2026.11 — a superset), and every live entity of every domain otherwise. `homeassistant.turn_on`, `turn_off` and `toggle` call each domain's own service in turn, so they also need `control service:<domain>.<service>` for every domain in the reach; and a call that can start scripts — `script.<x>`, `script.turn_on`, `script.toggle`, `homeassistant.turn_on`/`toggle` — needs `control script:{x}/run` for every script it starts, as `script run` does. **Starting something is checked like writing it** (D-207): a call that starts a script — those above — or runs an automation's actions — `automation.trigger`, with `skip_condition` either way — also needs what the started thing's stored config would do, read through the companion as `script cat`/`auto cat` read it — without a companion (none configured, or it cannot be reached), from Home Assistant's config API (`GET /api/config/script/config/<key>`, `GET /api/config/automation/config/<config id>`), which serves only what `scripts.yaml` and `automations.yaml` hold — and checked as a written candidate (E-3: its actions as service calls, its mentions, its template reads, its blueprint), and what each script that config starts would do, recursively; a script already on the chain is not expanded again. Each check names its run path after its rule — `(run of script.goodnight: action at /sequence/1)` — and a stored config hactl cannot read (an error, a script whose config key the registries do not hold, one defined outside `scripts.yaml`/`automations.yaml` — a package — when there is no companion: `… is not readable without the companion`) refuses the call: `fail-closed: stored config unreadable`. A start the call's own checks already refuse (`deny "script:x/run"`) is refused by that rule, its config not read. A written automation or script that starts a script is checked against that script's stored config the same way. Not expanded under `indirect: unchecked` or in a profile that denies nothing. Entity ids passed outside the target are checked too: every mapping key and every string value in `--data`, at any depth, that names a live entity needs `control` (`scene.apply` with `entities: {lock.front_door: unlocked}` needs `control entity:lock.front_door`). An entity that passes the call on — a group, a light (switch, cover, fan, lock, media_player) group, a scene — needs `control` on every member its live state lists in its `entity_id` attribute, members of members included, because Home Assistant's answer names only the group or scene itself (D-106): `scene.turn_on` on a scene that unlocks `lock.front_door` needs `control entity:lock.front_door`. The members' own services are not added. **An entity that is a typed resource is also checked at its typed address, for denies only** (D-107): an automation as `automation:<config id>` (its `id` attribute), a script as `script:<config key>`, a helper as `helper:<domain>/<id>`, a template entity as `template:<unique_id>` (each read from the entity registry). A deny there refuses the call — `deny "automation:prod_*" [write]` refuses `svc call automation.turn_off` on `prod_heating` — but neither an allow nor `default: deny` decides it: the call's grant is the entity's. An automation without a config id has no typed address and is checked as its entity; when the registries cannot be read, a script, helper or template address is checked on every id of its kind (`<kind>:*`). **If the reach cannot be computed — Home Assistant does not answer the question, or answers with an error — the call is refused** (`fail-closed: reach unknown`), never sent unchecked. A service with no target and no entity in its data needs only its `service:` check.

**Service calls: the service itself** (E-2). `control service:<domain>.<service>` is checked on every service call, with or without a target — the ones you type (`svc call homeassistant.restart`) and the ones hactl sends itself (`script.turn_on` for `script run`, `script.reload` for `script apply`). The service check is never skipped because the entity checks passed. It is decided like any resource (D-52, D-73): under `default: deny` a service needs an allow (`"service:light.*": [control]`); a profile without `default: deny` allows a service no deny matches. A profile that uses `script apply` under `default: deny` must allow `service:script.reload`. `<domain>.reload` needs no `system:reload/<domain>`.

**Service calls: fields that name entities another way** (D-184). Some services address an entity by something other than its entity id, and hactl reads those fields too: `group.set` and `group.remove` need `control entity:group.<object_id>`, `scene.create` needs `control entity:scene.<scene_id>` — also when the group or scene does not exist yet, as the id it will have; `recorder.purge` needs `control` on every live entity (it deletes every entity's history), `recorder.purge_entities` on every live entity of each domain in `domains` and every live entity an `entity_globs` glob matches — matched exactly as Home Assistant matches it, Python's `fnmatch` (`[!a]ock.*` matches `lock.front_door`; case-sensitive; an unclosed `[` is a literal `[`; a pattern Python would reject matches every live entity; D-192); `recorder.get_statistics` needs `read entity:<id>/stats` for each entity in `statistic_ids`; `recorder.get_history` (Home Assistant 2026.12 and later) needs `read entity:<id>/history` and `read entity:<id>/state` for each entity in `entity_id`, beside the `control` every entity a call names needs — the states it answers are not masked one by one, so a denied one refuses the call (D-357); the `shopping_list` services need `control` on the shopping list's own `todo` entity (every live `todo.*` when the registries could not be read). Every service Home Assistant 2026.11 and 2026.12 ship on the reference instances is classified — target-only, mapped or opaque — in `dev/surfaces/service.manifest`, and a service added to the inventory without a class fails the build. A service of a custom integration is read by its target and the entity ids in its data only: its own fields are not mapped. **Services that remove or move entities** (D-191, D-193, D-194). `scene.delete` needs `delete` on each scene it targets and `group.remove` `delete entity:group.<object_id>`, as well as `control`. A reload or restart that drops what was created at run time (`scene.reload`, `homeassistant.reload_all`: every runtime scene; `homeassistant.restart`, `homeassistant.stop`: every runtime group and scene) needs only its service: dropping them is not checked as deleting (D-199, refining D-193). `homeassistant.set_location` moves `zone.home`, so it needs `control entity:zone.home`; `homeassistant.reload_core_config` re-reads the location into it and needs the same. `homeassistant.reload_config_entry` sets the config entry up again — its entities come back in the state the integration starts them in (observed: a demo light turned off is on again, a demo lock unlocked is locked) — so it needs `control` on every entity of the entry `entry_id` names, and, for a target, on every entity of every config entry the targeted entities and devices belong to, read from the entity and device registries (D-200); registries hactl cannot read refuse it (`fail-closed: config entry reach unknown`). No other service without a target writes an entity. `zha.remove` removes the ZHA device its `ieee` (or the deprecated `ieee_address`) names, in any form ZHA's schema reads — colons optional, any case — and Home Assistant then removes it from the registry with its child devices and their entities, so it needs what `device delete` of that device needs: `delete device:{x}` + each child device + `delete entity:{e}` for each entity removed with them, read from complete registries; an address no registered ZHA device carries, or registries hactl could not read completely, make it every device and entity (D-291).

**Service calls: services that reach what the call does not name** (D-184). `conversation.process`, `ai_task.generate_data`, `ai_task.generate_image`, `ai_task.evaluate`, `assist_satellite.start_conversation`, `file.read_file`, `device_tracker.see`, `demo.randomize_device_tracker_data` and every service of `shell_command`, `python_script`, `rest_command` and `pyscript` act on what a sentence means or a script does — nothing in the call says what that is. While the profile denies anything (a deny rule, or `default: deny`), `control service:<x>` on one of them is allowed only by an allow whose pattern is exactly `service:<x>` and lists `control`; a wildcard allow (`service:*`, `service:shell_command.*`) or the default never grants it, and the refusal is `fail-closed: this service reaches what its call does not name — it needs an allow by its exact name while the profile denies anything`. `policy check service:conversation.process control` answers the same. A profile that denies nothing is unchanged. An exact allow grants whatever the service then does.

**Registry edits that put an entity where an automation looks** (D-186). An automation, script or template entity that targets a label, an area, a floor or an entity id switches whatever is there when it runs, not what was there when it was written. So a registry edit that makes an entity reachable through a container it was not reachable through before needs `control` on that entity, when an automation, script or template entity — written by the agent or not — targets the container with an action that can switch it (D-212): `ent set-label` (each label it adds), `ent set-area` (the new area, its floor and its labels), `device set-label` and `device set-area` (the same, for every entity of the device that the device's label or area reaches; an entity with its own area is not moved by its device's), `ent rename` (the new entity id), and `area delete` — an entity in the deleted area falls back to its device's area (D-195). hactl applies the edit to a copy of the registries and compares every entity's containers before and after, so `floor delete` and `label delete` are checked the same way (they only remove containers). An edit that adds no targeted container needs nothing beyond its registry check, so tidying labels and areas nothing targets stays a plain `edit`. hactl asks Home Assistant's `search/related` which automations and scripts reference each new container, reads each one's stored config (as `auto cat`/`script cat`), and counts only its actions whose target or data names the container and whose service can affect the entity's domain: a service of that domain, `homeassistant.turn_on`/`turn_off`/`toggle` when the domain has the service (D-211), any other service of a domain without live entities (an integration's own, `homeassistant.*`), or a templated service. `lock.lock` on `area_id: hallway` does not make a light moved there need `control`; it does a lock. A mention only in a trigger or a condition switches nothing. A templated target (`label_id: "{{ lab }}"`, or a whole `target:` template) may name any container: a variable can hold it. A stored config hactl cannot read, or one naming the container inside a template, counts for every domain. The check names the targeter after its rule: `(because automation.hallway_area_lock targets area:hallway)`. With a companion, hactl also searches the config files for the container's id as a whole word, under any key (a `variables:` value a templated target reads too), which finds YAML template entities: a hit inside an automation or a script is read as that config, as above; any other hit counts for every domain. A question that gets no answer counts as targeting, and so does a config file the search could not read (a missing `!include_dir_*` directory is not one: Home Assistant reads it as empty; a missing plain `!include` file is a load error Home Assistant's config check reports). The check runs in the dry run and again on the registry request. Not searched: template helpers made in the UI, YAML template entities when no companion is configured; not checked: a container that changes outside hactl (an area moved to another floor in Home Assistant's UI), and a group helper's members changed through its options flow.

**Rename** (E-5). Renaming moves a resource to a new id, so it needs `edit` on the old one and `create` on the new one — a deny on the new id stops the rename, and so does a deny on renaming the old. This covers `ent rename` and the hidden renames: `auto apply` (and `auto rollback`) with a file whose `id:` is not the target's, and a `ref replace` that rewrites an automation's `id:` or a template's `unique_id:`.

**Ids Home Assistant mints.** `area create`, `floor create`, `label create` and a new config entry (`config flow-start`, `config flow-step`) send a name or a domain; Home Assistant chooses the id. Since there is no id to check yet, hactl checks `create` on **every** id of the kind (D-75): allowed only if no deny for `create` matches any id of that kind and an allow covers them all (`"area:*": [create]`) or the default allows. So `deny "area:secret" [create]` refuses every `area create`, and so does a `create` deny on a part of any id of the kind (`deny "config_entry:*/options" [create]` refuses every new config entry — partly denied means denied). A refusal reports the resource as `area:*` with `"kind_wide": true`.

**Unmapped requests fail closed** (E-9, D-74). Beneath the plan, every request hactl sends — Home Assistant websocket and REST, and the companion — is mapped to the resources it touches before it leaves, once per request however often it is retried. A request hactl cannot map is refused — any websocket command, any HTTP method, a read too (`fail-closed: unmapped request <what>`, D-145). So is a request whose path holds a `.` or `..` segment or an encoded slash, or whose id breaks the grammar (D-67, D-68, D-69). You should never see one: it means a hactl bug, and the refusal says what was already written.

**`ref replace` and `ent rename`, confirmed** (E-7, D-77). The confirmed run first asks the companion for the rewrite as a dry run, checks everything in it, and only then sends the real rewrite of the same `old`/`new` (`ent rename` does this before its registry update, and sends the rewrite after it through the plan it checked). To find the automation, script or template entity a change lies in, hactl reads the file the change is in and walks the change's path: an entry of a top-level list or of an `automation`/`automation <label>` key that has an `id:` and triggers, actions or a blueprint is that automation; a key of a `script` mapping, or a top-level key holding a `sequence`, is that script (a file that is one script — `!include_dir_named` — is the script its file name names); an entity item with a `unique_id` under a template entity domain of a template block is that entity, and a change in the block's shared part (its trigger, condition, action, variables) lies in every entity of the block. A path that matches the file two ways gets both. A change in a node the file shares through a YAML anchor — `&x` in one entry, `*x` or `<<: *x` in another — lies in every entry that shares it, since the rewrite changes them all (D-104). A change in a file another file pulls in with `!include` (or `!include_dir_list`/`_named`/`_merge_list`/`_merge_named`) lies in the entry the include sits in, up through includes of includes: hactl reads the instance's config files to find them (D-105). A file hactl cannot read, that no longer holds the change's path, that may include the changed file but does not parse, or whose anchors or includes make the entries too many to work out, refuses the run (`fail-closed: typed owner unknown`). A file that starts matching in the moment between the two is written without a check: the run then exits 1 with `policy_denied`, names each such file with `fail-closed: written outside the checked plan` and lists it in `written` (as `edit file:<path>`). In text the rename's report comes first and the refusal after it; under `--json` the refusal is the run's only document.

**What a written automation, script or template would do** (E-3, D-56 as refined by D-133). Writing an automation that unlocks the door is unlocking the door later, so a candidate is checked for what it would switch and what it would read, in the dry run already:

- **every action** in it — at any depth, inside `choose`, `if`, `parallel`, `repeat`, `sequence`, and a template entity's `turn_on`, `lock`, `press`, … lists — is checked exactly as `svc call` would check it: `control` on the service, on everything its target reaches (areas, labels, devices, groups, scenes, `all`) and on every entity its data names, and `run` on every script it starts. `scene: scene.x` counts as `scene.turn_on`; a device action (`device_id`, `domain`, `type`) needs `control` on the entity it names;
- **every other entity the candidate mentions** — in a trigger, a condition, a state template — needs `read` (D-133): an automation that watches the door sensor needs to see it, not to switch it;
- the **whole candidate** is checked, not only what changed against the stored one (D-134), so an edit of an automation that already switches a denied entity is refused until the owner allows it;
- what hactl cannot read off the candidate refuses it, whatever the template evaluates to: a service name that is a template (`action: "{{ … }}"`) — `fail-closed: action service is a template`; a target, or a target key in `data:`, holding a template (`entity_id: "{{ expand(…) }}"`) — `fail-closed: action target is a template`; a template hactl cannot compute in any data field that names entities (`entities`, `object_id`, `scene_id`, `group_members`, `entity_globs`, … — D-189) — `fail-closed: action data naming entities is a template`; a device action whose entity cannot be resolved — `fail-closed: device action target unresolved`; a template that does not parse — `fail-closed: template does not parse`. A template hactl can compute from constants alone — a literal, a concatenation (`{{ 'input_boolean.' ~ 'guard' }}`), a variable assigned one — is checked as the value it renders to, in any field. Literal entity ids inside a template anywhere else (a message, a condition) are found as in `ref validate` and need `read`;
- **what a template reads needs `read` on it** (D-198, refining D-188 and D-190). hactl reads every template with a Jinja parser and states what it reads, wherever it can name it:
  - `states('x')`, `is_state('x', …)`, `has_value('x')`, `state_translated('x')`, `'x' | states`, `'x' is is_state(…)`: `read entity:x/state`; `states('x', with_unit=…)` or `rounded=…`: the whole entity;
  - `state_attr('x', 'a')`, `is_state_attr('x', 'a', …)`, `state_attr_translated('x', 'a')`: `read entity:x/attr/a` (every attribute, `entity:x/attr`, when the name is computed);
  - `states.d.o` (or `states['d.o']`) followed by `.state`, `.last_changed`, `.last_updated` or `.last_reported`: the state; by `.attributes.a`, `.attributes['a']` or `.attributes.get('a')`: that attribute; by `.attributes`: every attribute; by `.name`: `attr/friendly_name`; by `.entity_id`, `.domain` or `.object_id`: `read entity:d.o`; anything else, or the state object itself: the whole entity;
  - `states.d` and `states` used as a whole — iterated, filtered (`states.light | selectattr('state', 'eq', 'on')`), counted, indexed by a computed key: the whole of every live entity of domain `d`, or of every live entity;
  - `expand(…)` of ids or state objects hactl can name: the whole of each, and of every member its live `entity_id` attribute lists, members of members included;
  - `area_entities`, `floor_entities`, `label_entities`, `device_entities` with an area, floor, label or device id the registries hold: `read` on every entity they resolve to (an entity in the area, or whose device is; on a floor's areas; with the label, or whose device has it; of the device); `area_devices`, `label_devices`: `read device:<id>` on each device; `floor_areas`, `label_areas`: `read area:<id>` on each area. An area, floor or label given by name, or registries hactl could not read, cannot be resolved;
  - `map('states')`, `select('is_state', …)`, `reject('has_value')` and the like over a list hactl can name: the same read on each element;
  - `trigger.to_state` and `trigger.from_state` (also through `wait.trigger`): the same reads as `states.d.o` on every entity a `state`, `numeric_state` or `zone` trigger names, or a device trigger resolves to (D-201); `trigger` or `wait` used as a whole: the whole of each. `trigger.entity_id` names those entities, so `states(trigger.entity_id)` needs their state.
  
  An id is whatever hactl can compute: a literal, a concatenation, a variable assigned one, a string escape decoded as Home Assistant decodes it (D-205), `trigger.entity_id`, a list of these. Ids are lower-cased as Home Assistant's state machine does; a string that is no entity id reads nothing. A whole-entity read is refused when any part of the entity is denied — its state, an attribute, its history (`partly denied means denied`); a narrower one is decided on that part. **Where hactl cannot tell what a template reads, it needs `read system:template`** (D-190) — while the profile denies anything, only an allow by that exact name grants it (`"system:template": [read]`; `"*": [read]` does not): an id computed from a state, `closest`, `distance`, the name and attribute lookups (`area_name`, `area_id`, `device_id`, `device_attr`, `is_device_attr`, `entity_name`, `labels`, `floor_id`, `is_hidden_entity`, `config_entry_id`, `config_entry_attr`, `integration_entities`, `issue`, `issues`, `areas`, `floors`, …), `selectattr`/`rejectattr` with a state test, `trigger.to_state` when a `template` (or another) trigger hands it an entity hactl cannot name, `trigger` at all with an `event` trigger on an event that carries other entities' states or service data — `state_changed`, `state_reported`, `logbook_entry`, `call_service`, `core_config_updated`, `entity_registry_updated`, `device_registry_updated`, `*` — or on a templated event type, or with a `geo_location` trigger (D-203), a macro, `import`/`include`, a reading function's name rebound by the template or a variable, an unknown name, filter, test or tag, and a variable assigned from any of these wherever it is used. Needing nothing: constants and operators, the template's own `set`/`for`/`with` names, the candidate's variables and a script's `fields` (a variable's own template is checked where it is defined), `this`, `context`, `repeat`, `wait.remaining`, the tags `if`, `for`, `set`, `with`, `filter`, `do`, `break`, `continue`, and Home Assistant's time, math, string, list, hashing, JSON and regex functions, filters and tests (`now`, `as_timestamp`, `float`, `round`, `regex_replace`, `join`, `selectattr` with a safe test, …). The refusal names the construct and where it is: `denied: read entity:sun.sun/state — default: deny — the template at /conditions/0/value_template uses is_state`, `denied: read system:template — system:template needs an allow by its exact name while the profile denies anything — the template at /actions/1/data/message uses variable s (from closest)`;
- **a template that reuses Home Assistant's own names is refused** (D-204): a variable, a `trigger_variables` or `fields` key, a `response_variable`, a template's `set`, `for` or `with` target, or a macro's or `call`'s argument named `trigger`, `this`, `wait`, `repeat` or `context` — `fail-closed: template rebinds a reserved name`. hactl does not follow scopes; the name means one thing in the whole candidate;
- **a `state` or `numeric_state` trigger or condition reads what it compares** (D-202): with `attribute: a`, `read entity:x/attr/a` on each entity it names; without, `read entity:x/state`. A `zone` trigger or condition reads its entities and zone whole (their location attributes);
- `ref replace` and `ent rename` need `control` on the new id wherever a change lies inside an automation, script or template entry;
- a candidate built from a blueprint (`use_blueprint`, at any depth — an automation, a script, a template entity) is checked as it expands (D-185): hactl reads `blueprints/<domain>/<path>` through the companion, replaces every `!input` with the candidate's input or the blueprint's default (inputs inside a `section` included), lets the candidate's own keys override the blueprint's, and checks the result like any other candidate. It refuses (`fail-closed: blueprint cannot be expanded — <why>`) a blueprint it cannot read (no companion, a missing file), a path that is absolute or holds `..`, a file that is not a blueprint of that domain, a YAML tag other than `!input`, an `!input` or a given input the blueprint does not declare, a required input with neither value nor default, and any input with a `visible:` condition. A later change to the blueprint file is not checked.

These checks run for `auto create`, `auto apply`, `auto rollback` (the backup it restores), `script create`, `script apply` and `tpl create`, in the plan and again on the companion write that carries the candidate. They run only while the profile denies anything (D-218): a profile with no deny rule and no `default: deny` checks no candidate, so nothing above refuses it — a templated target, an unparsable template and a blueprint hactl cannot expand are written as they are — and starts (D-207) are decided the same way. A denial names the resolved entity, never a registry uuid. A profile may switch this off with `indirect: unchecked` (D-135); `policy show` then says so on its own line (`indirect: unchecked (line N) — what written automations, scripts and templates would do is not checked`, `"indirect": "unchecked"` in `--json`), and the guardrail no longer covers what written automations do.

**Not covered** (guardrail, D-51). What Home Assistant does on its own after an allowed write, beyond what hactl can enumerate from its registries, is not checked: the companion reloads a domain after writing it, and an automation firing on its own trigger does whatever it does. What the agent starts is checked (a script run, `automation.trigger`, D-207); what Home Assistant runs on its own is not. (Deleting a label, area, floor or config entry *is* checked against its current holders, above.) A typed write is checked as its type (`automation:x/config`), not also as the file it lands in (`file:automations.yaml`); a `ref replace` change hactl cannot place in an automation, script or template entry is checked as its file only. Created automations, scripts, helpers and templates are checked as what they are, not as the entities Home Assistant mints for them. A template allowed `system:template` (`tpl eval`, or a written one) can read any state. Reloading scenes and restarting or stopping Home Assistant drop the scenes and groups made at run time, unchecked (D-199). A value an existing automation's template computed from a state shows in its trace only while its config reads nothing the profile denies (D-196, D-208). What a write command prints about the thing it changes is read unfiltered (D-82, D-182): its name, title and current values in the preview and the result (`ent set-label`'s current labels, `helper delete`'s domain, a delete's title), the `auto apply`/`script apply` diff of the stored config, the files, YAML paths and views `ref replace`, `ent rename` and `dash replace` would rewrite (and the ESPHome files and config entries they found and do not write, D-263), and the current options a `config options`/`config flow-step`/`config flow-inspect` form shows — a profile that denies reading a thing but allows writing it shows that thing in the write's output. A refusal's report and its `where not met` reason name the resources it checked and an entity's live area and labels. Which of several things exists can be told apart past the read rules (D-183): `helper show`/`helper cat` and `config block … <alias|[n]>` refuse a denied thing that exists and say `not found` for a missing one, and a write command's preview tells a missing target from an existing one whatever `read` says. Cross-checking typed and file writes comes in a later version. The built-in deny on `file:hactl/**` (E-8, D-268) is built: under every profile in effect, every verb but `read` on `hactl/` and everything below it is refused before any rule of the profile, as `built-in: deny "file:hactl/**" [control edit create delete] (hactl's own folder)` at line 0, and no allow lifts it; with no policy file, or under the implicit allow-all, nothing is checked (D-58). What a *written* automation, script or template would do *is* checked (above), and so is what an existing one does when the agent starts it (D-207); what it does when Home Assistant runs it on its own trigger is not — except that a registry edit putting an entity where one of them looks is (D-186, D-212). A blueprint file edited after an automation was built from it is not re-checked (D-185). A device whose entity is read-denied is still listed and shown with its own name, and a group's, light group's or scene's `entity_id` attribute lists its members' ids unmasked (D-183); a refusal names every entity it denied, also one the profile may not read that a call's area or label reaches (D-187).

**MCP.** `hactl mcp` checks in this order (D-72): a server started without `--allow-writes` refuses every write command first (its own error, no policy involved); then a broken `policy.yaml` refuses (D-60); then the policy decides, exactly as on the CLI. `--allow-writes` permits writes in general; the policy decides which. The policy is read on every tool call, from the pinned instance (D-64), and nothing one call checked is trusted by the next.

**Audit log.** While a profile is in effect, every write check is appended to `<instance>/cache/policy-audit.log`, one JSON object per line — previews and confirmed runs, allowed and denied:

```json
{"time": "2026-11-01T09:42:07+01:00", "command": "hactl auto delete prod_heating", "dry_run": false,
 "layer": "command", "resource": "automation:prod_heating", "verb": "delete", "allowed": false,
 "rule": "deny \"automation:prod_*\" [delete]", "line": 14, "profile": "agent"}
```

A line also carries `unmet_where`, as in the refusal, when a narrowed allow was tried and did not hold. `layer` is `command` for the plan check and `request` for the check of each request sent — one line per request, not per retry. `command` is the command path and its positional arguments; flag values that carry content (`--data`, `-f`) are not logged. At 10 MiB the file is renamed to `policy-audit.log.1`, replacing the previous one; `cache clear` does not remove it. If the line cannot be written, the write is refused (`fail-closed: audit log not writable`) — a preview too, since a preview is what authorises `--confirm` (D-71). hactl never reads the log back, except `agent ls`, which shows its last line; it is for the owner.

#### Enforcement (reads)

While a profile is in effect, **what a command reads is filtered before the command sees it** (D-138): every answer from Home Assistant and the companion passes the policy at the request layer, before any command decodes it (H-21), so no output path — prose, `--json`, a count, an error message — can carry a denied value. This holds for every command, the wide reads included.

- **A listing drops the rows you may not read** — entities, devices, areas, floors, labels, automations, scripts, dashboards, statistics, traces, logbook rows, search hits — and says how many: a last line `hidden by policy: N (profile <p>)` on stdout. Under `--json` the JSON keeps its shape and the same line goes to stderr (D-139). Counts the command prints describe what it shows; the trailer is what it does not (H-11). A logbook row without an entity (Home Assistant started, stopped) is shown (D-214).
- **A part you may not read is masked, not dropped** (D-140): a denied attribute keeps its key and reads `<denied>`, a denied `state` reads `<denied>`, and the trailer counts them: `hidden by policy: 0, masked: 3 (profile <p>)`. `masked` counts only what the shown output masks (D-216): a part the command masked in an answer it read for itself and did not print — the persons' coordinates behind `ent ls --domain light` — is not counted.
- **Reading one thing you may not read is refused** like a denied write (exit 1, `policy_denied`, the rule and its line): `ent show lock.front_door`, `auto cat <id>`, `trace show`, `dash show <u>`, `config file <path>`, `ent hist`, `log` without `read` on `system:logs`.
- **What is checked:**

| what | checked as |
|---|---|
| an entity's state and attributes | `read entity:<e>`; `…/state`, `…/attr/<name>` mask |
| the home's location and name (`health`, Home Assistant's core config) | they are `zone.home`'s: `read entity:zone.home/attr/<name>` masks each — `latitude`, `longitude`, `elevation`, `radius`, and the name as `friendly_name` |
| registry rows | `read entity:<e>` / `device:<d>` / `area:<a>` / `floor:<f>` / `label:<l>` |
| history, statistics, statistics validation (`stats ls`) | `read entity:<e>/history`, `…/stats` (an external statistic `domain:name` has no address: hidden) |
| automation, script, template config; traces | `read automation:<id>` (`script:`, `template:`); `…/trace` — inside a trace (`trace show`, `--full` and `--json` alike) every state of an entity the profile may not read is `<denied>` and every `entity_id` naming one reads `<denied>` (D-196); when the trace's own config reads something the profile denies (a template read, a compared value — or a construct hactl cannot name the reads of while the profile denies some read), every leaf value of each step's `changed_variables` and `result` reads `<denied>` too, keys and nesting kept (D-208) — a profile that denies no read, and a trace whose config reads nothing denied, are unchanged |
| dashboards, a dashboard's views | `read dashboard:<u>`; a denied view is dropped from the config, counted |
| config files and blocks | `read file:<path>` as one body: a denied block refuses the file, and so does every automation, script or template entity in it whose config the profile may not read (D-217) |
| `grep` and `ref scan` hits | config: `read file:<path>`, plus the typed owner a hit lies in; esphome: `read file:<path>` alone; entries: `read config_entry:<entry_id>/options` (D-263) |
| the trash (`config trash ls`) | `read file:*` on every file, kind-wide: a row names an original path and a trash directory the request cannot name, so a read deny on any file refuses the listing (D-281) |
| config entries, flows | `read config_entry:<id>` |
| logs, repairs | `read system:logs` |
| logbook (`changes`) | each row by `read entity:<e>`; a row without an entity is shown, unless the profile reads nothing at all (D-214); the row's context (`context_entity_id`, its name, state and message) masked without `read entity:<context>` (D-196) |
| energy preferences | each source by `read entity:<statistic>`; an external statistic is hidden |
| `tpl eval` | what the template reads, read off it as for a written template (D-198): `{{ now().hour }}` nothing, `{{ states('sun.sun') }}` `read entity:sun.sun/state`, a whole-entity use refused by a denied part the entity's live state holds — its state or an attribute it has (D-209: a deny on every `latitude` refuses `states.person`, not `states.light`); a list ending in `map(attribute='p')` reads only `p` and what `selectattr`/`rejectattr`/`sort(attribute=…)` on the way read — the name search above reads each name and existence (D-209); a `for` loop over a list of ids reads each (D-210); what hactl cannot tell needs `read system:template` — while the profile denies anything, only an allow by that exact name grants it (D-143 as refined by D-190) |

- **A row hactl cannot address is hidden**, never shown unchecked (D-141): a listing row without an id, an external statistic, a trace without an item id.
- **An unmapped read is refused** (D-145): a GET or websocket read no row names fails closed, as writes always did (E-9).
- **Not covered** (guardrail, D-51): what a raw config file *says* about a denied entity (`config file automations.yaml` is checked as the file and the automations, scripts and template entities it defines, not redacted — an automation in it that switches a lock you may not read is shown), the text of a log message, and anything outside hactl.

- **The trailer counts the rows the listing does not show** (D-139): every logbook row, history or statistics point, trace, search hit and energy source left out counts — four hidden logbook rows of one entity are 4. A thing several answers build into one row counts once: an entity whose state and registry row `ent ls` both hides is 1; an attribute masked in every history point is 1 masked. A read the command could do without (a best-effort part of its answer) and that was refused counts as hidden. A command that ends in a policy refusal prints the refusal and no trailer. Under `--json` — and for any other document a command prints, such as `dash show --raw` — the trailer goes to stderr; over MCP it is a second text item beside the answer.
- **A refused read** is reported exactly like a denied write (D-155, D-70, D-119): exit 1, `policy_denied`; on stdout the refusal report — `policy_denied: would read entity:lock.front_door — refused by policy, nothing was written`, then `  denied: read entity:lock.front_door — deny "entity:lock.*" [read] (line 7)`, `  checked:`, `  profile:` and `  hint:` — and under `--json` the refusal envelope (`"ok": false`, `"error": "policy_denied"`, `"action": "read entity:lock.front_door"`, `details.policy.{denied, checked, profile, selected_by, level, written}`, `hint`); on stderr the one count line `policy_denied: 1 of 1 resources denied (profile agent) — reading it is refused`. The refusal is the whole answer: nothing the command printed before it is shown, and no trailer. The same holds for `tpl eval` refused on `system:template` (`denied: read system:template — system:template needs an allow by its exact name while the profile denies anything`) and for `log` and `log show <log:id>` without `read system:logs` (`log show` prints from hactl's own id cache, and is checked the same), on the command line and over MCP. A config entry's diagnostics are one body: a denied part (`config_entry:<id>/options`) refuses them whole. So is a config file (D-217): `config file <path>` is refused by a denied block of the file (`file:<path>/block/<id>`) and by any automation, script or template entity the file defines whose config the profile may not read (`automation:<id>`, `script:<key>`, `template:<unique_id>`), naming that rule; `config block` is refused by an entry the block defines the same way. Nothing is redacted. `config file` without `--raw` inlines every file the path includes, so it needs `read` on every file, and the entries it inlines count as the file's.
- **What a write command prints from Home Assistant's answer to its write is filtered** (D-182): `svc call --confirm` lists only the changed entities you may read (`changed:`, `changed_entities`), with each state and attribute masked as in a listing, and `svc call --return` drops each `service_response` entry keyed by an entity you may not read; the trailer counts them. The call itself is made as before. An answer hactl cannot read is withheld (an empty list or object, counted 1), never shown unchecked.
- **A write command's own reads are exempt** (D-82): what a write command — every command with `--confirm`, previewed or confirmed, and `config flow-inspect` — reads before it writes (the entity it resolves, the label or dashboard list it looks the target up in, the stored config it diffs against, `validate_config`, the snapshot before a save) is neither refused nor filtered, and no trailer counts it. Its plan decides the write: checked in the dry run and again under `--confirm`, before the first write. So a profile with `edit` on `entity:light.desk/registry/labels` and no `read` at all still labels the lamp with `ent set-label`, while `ent show light.desk` under it is refused and `ent ls` leaves the lamp out. A request no row maps is still refused in a write command (D-145).
- **A hidden view is never deleted by a save** (D-153): `dash save` of a config made from a filtered `dash show` would delete the view `dash show` left out. Deleting a dashboard view the profile may not read is refused whatever allows it (`fail-closed: deletes a dashboard view this profile may not read`), in the preview and under `--confirm`. A masked list field keeps its shape: `"labels": ["<denied>"]`.

Reads are not written to the audit log (D-146); a refused read is reported like a refused write.

#### `policy show`

Prints the file path (or `no policy file`), the level-A sentence above verbatim, the effective profile and how it was selected, the profile default, its rules — deny rules first, then allow rules, each in file order (line, then column) with its line, and after a rule whose verbs hold `write` what it expands to, ` → [<verbs>]` (D-128: `deny "entity:*/registry/entity_id" [write] → [edit create delete]`, `allow "entity:*/registry/labels" [write] → [edit]`) — the declared profiles, and `enforced: writes and reads`. With no `active:` and no `default` profile it says `ALLOW-ALL` and why. On an instance that requires a policy (`HACTL_POLICY=required`, D-136) while no profile is in effect, it says so instead of `everything is allowed` or `ALLOW-ALL`: `no policy file (looked for <path>), and this instance requires one` (or `NO PROFILE: …` for a file that selects none) and `enforced: no profile is in effect and this instance requires one (HACTL_POLICY=required in .env), so every command except version, help, completion, rtfm, policy show and policy lint is refused (policy_missing) until the owner restores it`. `--as <p>` shows profile `<p>` and marks the output `what-if`. **The whole report is printed whatever `--tokensmax` says** — it is a document, like `--json` (Output conventions). Exit 0, or 1 for a broken file: its text report is the `file:` line, the disclaimer, one `policy_broken: <file>:<line>: <message>` line per problem and the closing owner line (Policy file format).

```json
{"file": "/home/u/ha/home/policy.yaml", "exists": true, "valid": true, "problems": [],
 "level": "A", "disclaimer": "a guardrail against mistakes, not a security boundary: the token in .env can do everything",
 "enforced": true, "enforced_verbs": ["read", "control", "edit", "create", "delete"],
 "profile": "agent", "selected_by": "active", "what_if": false, "allow_all": false, "required": false,
 "default": "deny", "profiles": ["agent", "default"],
 "rules": [{"effect": "deny", "pattern": "entity:lock.*", "verbs": ["read", "write"],
            "expanded": ["read", "control", "edit", "create", "delete"], "where": null, "line": 16},
           {"effect": "allow", "pattern": "entity:light.*", "verbs": ["control"], "expanded": ["control"],
            "where": {"area": ["wohnzimmer"], "label": []}, "line": 12}]}
```

`enforced` is true and `enforced_verbs` lists the verbs commands enforce, in the order read, control, edit, create, delete — every verb while a profile is in effect. With no profile in effect nothing is checked, and they say so: `enforced` false, `enforced_verbs` `[]`. `verbs` is the list as written, `expanded` the verbs it grants or denies at its address — `write` replaced by the write verbs that apply there (Verbs), a verb written by name kept — in the order read, control, edit, create, delete (`"entity:*/registry/entity_id": [write]` expands to `["edit"]`). `profiles` is sorted. With no file: `exists` false, `profile` "", `selected_by` `no-file`, `allow_all` true, `default` `allow`, `profiles` and `rules` empty. `required` is true when the instance's `.env` holds `HACTL_POLICY=required` (or a value that is not valid, which counts as required); while it is true and no profile is in effect, every other command is refused, so `allow_all` is false. A broken file: `valid` false, `problems` `[{"line": 7, "message": "…"}]` (the message with its "did you mean", without the `<file>:<line>:` prefix) and `"hint": "policy.yaml belongs to the owner; only the owner changes it, through `hactl policy activate` — report this, do not edit it"` — `hint` appears only when `valid` is false; `profile`, `selected_by` and `default` are "", `allow_all` is false, `profiles` and `rules` are empty.

#### `policy check <resource> <verb>`

Answers one question and **its exit code is the verdict: 0 allowed, 1 denied** — a partial verdict exits by what it resolved to (1 for a write verb, 0 for `read`). The text answer is `allowed: <resource> <verb>` or `denied: <resource> <verb>`, then the deciding rule and its line (`rule: <rule> (line <n>)`), then one `where not met: <rule> (line <n>) — <reason>` line per narrowed allow that was tried and did not hold (Selectors), then — for a partial verdict only — one `partial: <rule> (line <n>)` line per descendant deny, then the profile and how it was selected; a what-if starts with a `what-if: --as <p>` line. It contacts Home Assistant only when a `where:` selector can still change the verdict (see Selectors): a check a deny or an earlier plain allow decides never contacts it.

```json
{"resource": "entity:lock.front_door", "verb": "control", "allowed": false,
 "rule": "deny \"entity:lock.*\" [read write]", "line": 16, "profile": "agent",
 "selected_by": "active", "what_if": false, "level": "A", "enforced": true, "notes": [],
 "partial": false, "partial_denies": [], "unmet_where": []}
```

`line` is 0 when no rule decided. `enforced` says whether a command would act on this verdict: true while a profile is in effect — for `read` the text answer then ends `enforced: a read hides, masks or refuses what this verdict denies`, for a write verb `enforced: a write command refuses what this verdict denies` — and false when no profile is in effect. A `read` of `system:template` is answered as `tpl eval` is decided (D-143, D-190): while the profile denies anything, only an allow whose pattern is exactly `system:template` grants it — not a wildcard, not the default (`rule` `system:template needs an allow by its exact name while the profile denies anything`, `line` 0). `control` on an automation, a helper, a template entity or a script itself is checked for denies only (D-107): a verdict `default: deny` decided there is not enforced (`"enforced": false`, text `not enforced: control on <kind>:<id> is checked for its denies only — …`). A script is the exception when the same default also denies its run: `script run` and a service call starting the script check `control script:<id>/run` in full, so that verdict is enforced and carries the note `a run is checked as control script:<id>/run, denied — <rule>: script run and a service call starting the script refuse it`; while the run is allowed, the script's `not enforced: …` line says `a run is decided by control script:<id>/run, which is allowed` (D-128). `notes` lists every narrowed allow whose `where:` was tried and could not be evaluated, and two notes of their own: `control on <kind>:<id> is checked for its denies only — this allow grants nothing; a service call is decided by the entity's own verdict` when an allow decided `control` on an automation, helper or template address (D-111; not a script, whose allow also grants its `run`, D-128), and `<verb> does not apply at <resource>: no command asks for it there, so this verdict decides no command` for a write verb no command asks for at or below the resource (D-110, D-128). Each note is a `note:` line in text. `unmet_where` lists every narrowed allow that was tried and whose selector did not hold, in the order tried, as `{"rule", "line", "reason"}` — `[]` when none (Selectors, D-112). A partial verdict has `"partial": true` and lists every descendant deny of step 4 in `partial_denies`, in file order (line, then column), each as `{"rule": "deny \"entity:device_tracker.*/attr/latitude\" [read]", "line": 18}`; for a write verb `allowed` is false and `rule`/`line` are those of its first entry, for `read` `allowed` is true and `rule`/`line` name what allowed it. Otherwise `partial` is false and `partial_denies` is `[]`. An invalid resource or verb, an unknown `--as` profile, or a broken file is refused: exit 1, the reason on stderr, nothing on stdout — so a denial is exit 1 **with** a verdict on stdout, and a refusal is exit 1 without one.

**`write`** (D-120) answers one verdict per write verb that applies at or below the resource (Verbs), in the order control, edit, create, delete, and **exits 0 only when every one a command enforces is allowed** — a deny-only `control` the default decided (`not enforced`) is shown denied and does not count — on an automation, a helper or a template only: a script's counts whenever the default also denies its run (D-128) — the top line and `allowed` follow the exit code (D-128). Text: `allowed: <resource> write` or `denied: <resource> write`, then per verb `<verb>: allowed|denied — <rule> (line <n>)` with that verb's `partial:`, `where not met:` and `note:` lines indented below it (and, for a deny-only `control` the default decided, its `not enforced: …` line), then `profile:` and the `enforced:` line as for one verb:

```console
$ hactl policy check entity:light.sofa write
denied: entity:light.sofa write
control: allowed — allow "entity:light.*" [control] where area=wohnzimmer (line 12)
edit: denied — default: deny
create: denied — default: deny
delete: denied — default: deny
profile: agent (selected by active)
enforced: a write command refuses what this verdict denies
```

JSON: `resource`, `"verb": "write"`, `allowed` (true only when every enforced verdict is), `profile`, `selected_by`, `what_if`, `level`, `enforced`, and `verdicts` — one object per applicable verb, each exactly the document `policy check <resource> <verb> --json` prints. A one-verb answer has no `verdicts` key. A resource at which no write verb applies is refused — exit 1, nothing on stdout, `write applies to nothing at entity:light.sofa/attr/brightness: no command asks for a write there`.

#### `policy lint`

Validates the file, then checks every rule of **every** profile, not only the effective one — a typo in an inactive profile is a hole the day the owner switches to it. Findings, each with its profile, rule and line:

| code | means |
|---|---|
| `broken` | a broken-file problem, as above; no live checks run |
| `implicit-allow-all` | profiles are declared, but no `active:` and no `default` profile puts any of them in effect |
| `redundant-allow` | an allow in a profile without `default: deny` — that profile already allows what no deny matches, so the allow and its `where:` decide nothing |
| `no-match` | the pattern's id matches nothing of its kind on the live instance, or its `attr/<name>` matches no attribute of any entity the id matches — a typo in a deny is a silent hole otherwise. A rule whose only verb is `create` is never `no-match`: it names ids that do not exist yet (D-171) |
| `unreachable` | for one of its verbs, every live match of the allow is denied by a deny of the same profile, so it can never decide |
| `verb-not-applicable` | a write verb written by name applies nowhere the pattern reaches, or a `write` applies to nothing there (Verbs, D-110): `"control" does not apply at entity:*/registry/entity_id — no command asks for it there, so the rule decides nothing for it (control on entity is checked at: entity:<id>)`, or `"write" applies to nothing at system:reload/* — no command asks for a write there, so the rule decides nothing for writes` — one finding per rule and verb |
| `no-effect` | an allow on an `automation`, `helper` or `template` address naming `control`: control there is checked for denies only, so the allow grants nothing for it (D-111) — `control on automation:<id> is checked for denies only, so this allow grants nothing for control — grant switching on the entity instead: allow "entity:automation.*": [control], and its service` |
| `blocked-by-part` | under `default: deny`, an allow whose write verb a deny of the same profile on a strict-descendant pattern always refuses from above — the verb is in both, applies at the deny's pattern (D-125: `create`/`delete` of the owner, `control` via `state`/`attr`, `edit` via a file `block`) and some command asks it between the two — wherever the patterns overlap (D-127); one finding per allow and deny: `never grants delete where deny "entity:*/registry/entity_id" [write] (line 61) covers a part: a part of it is denied, so all of it is — if the deny should only stop changes to the part itself, narrow it to [edit]` (the last clause only when such a narrower deny exists) |
| `self-grant` | under `default: deny`, a narrowed allow's `where:` that another allow of the profile lets the agent satisfy itself — an allowed edit of the matched entities' `registry/labels` or `registry/area_id`, or of their devices' `registry/area_id` (D-114): `the agent can satisfy this where: itself — allow "entity:*/registry/labels" [edit] (line 9) lets it change labels on 3 of the entities this allow matches (e.g. input_boolean.pg_x); a guardrail does not stop that — to close it, deny the field edit: deny "entity:*.pg_*/registry/labels": [edit]` |
| `half-protected` | a deny protects an automation's, script's, helper's or template's config but not the entity it owns, or the entity but not the config (D-115; see "Worked example: protect one automation") — the message names the counterpart address, resolved live |
| `template-reads-denied` | an allow naming `system:template` with `read` in a profile that denies reading anything — a deny rule listing `read`, or `default: deny` without an allow of `read` on `*` (D-206): `this allow lets a template read every state, also what this profile denies reading — allow system:template only where every read is allowed` |
| `control-without-service` | under `default: deny`, an allow listing `control` on `entity:<domain>.<…>` (a literal domain) when no allow of the profile listing `control` can match a service of that domain (D-213): `this allow lets the agent control light entities, but no allow grants a light service, so every service call on them is refused — add "service:light.*": [control]` |

Live checks compare the id against: `entity` — the entity_ids in states and the entity registry; `device`, `area`, `floor`, `label` — their registries; `automation` — the config ids (D-1; not the entity object id `auto ls` prints, which differs for every UI-authored automation); `script` — the ids `script ls` prints; `dashboard` — the url_paths `dash ls` prints plus the default; `service` — the services Home Assistant reports; `system` — its fixed set; `helper` — `<domain>/<id>` of every helper `helper ls` lists (the companion's YAML helpers and the storage helpers in the states); `template` — the `unique_id`s of the companion's template list; `config_entry` — the entry ids `config entries` lists (D-116). Without the companion, `helper` is checked against its storage half and listed **unchecked** with the companion's error — a match in the storage half counts as one, but no rule is reported `no-match` or `unreachable` against half a list — and `template` is unchecked with the companion's error. `file` is not enumerated (the companion lists only the YAML files it serves, not the config directory): every rule naming it is listed **unchecked** with reason `not enumerated`, its profile, rule and line (D-128) — as is every kind Home Assistant could not be read for — an unchecked kind is never reported clean. After the first transport failure (refused, timed out) lint stops asking: every Home Assistant-backed kind not yet read is listed unchecked with that same error as its reason, so a stalled host costs one `--timeout`, not one per kind.

Below the id (D-65), closed sub-resource words and registry field names need no live check (a misspelling is a broken file). Of the free segments, `attr/<name>` is checked against the attribute names in the live state of every entity the pattern's id matches — glob and case as in Matching; a pattern that stops at `attr` has nothing to check, and an id that matches no entity is one `no-match`, not two. Every other free segment — `views/<path>`, `block/<id>`, `reload/<domain>` — cannot be checked: each rule holding one is listed in `unchecked` with reason `sub-resource not checked`, whether or not its kind is enumerated, so lint is never clean without `--allow-partial` while such a rule exists. A free segment of only `*` (`*`, `**`) counts as checked — nothing in it can be misspelt — so it is not listed, and `attr/*` is not looked up; a segment with any literal character (a `?` too) is unchecked, or for `attr/<name>` checked live.

**`where:` values** (D-113) are checked too: each `area` value against the area registry and each `label` value against the label registry, by id or by name, glob and case as in Matching. A value that matches nothing is `no-match` with the narrowed allow's profile and rule and the `where:` entry's line — `where: label "pg_core_lable" matches no label on this instance (by id or name)` — since a misspelt selector silently denies everything the allow was meant to grant. A value of only `*` counts as checked. A registry lint could not read lists its kind (`area`, `label`) as **unchecked** once, like any other kind.

**`self-grant`** asks the profile itself, with the live registries, whether the edit that satisfies the selector is allowed and by which allow — so a deny on the field, or a granting allow narrowed by its own `where:` that does not hold, is no finding. Only entities in the entity registry count (nothing else has labels or an area to change). When the registries cannot be read the narrowed allow is listed unchecked with reason `self-grant not resolved`.

**`half-protected`** resolves each typed entry's entity live, as the service-call check does (an automation's entity by its `id` attribute, a script's, helper's or template's by the entity registry): a deny on `automation:<id>`, `script:<id>`, `helper:<domain>/<id>` or `template:<id>` (or its `config`) holding `edit` or `delete` whose entity still allows `edit` on a registry field — the first one still editable is named, in the order `name`, `area_id`, `labels`, `icon`, `disabled_by`, `entity_id` — and a deny on `entity:<e>` holding `edit` whose owner still allows `edit <kind>:<id>/config` or `delete <kind>:<id>` (a deny on any one form of a helper's id protects it). One finding per rule, naming the first counterpart (by id, then entity) and the others in a closing `; the same holds for <x>[, <y>, <z>][ and <n> more]` (D-128): `deny "automation:pg_v9_auto_1" [write] protects the automation's config, but its entity automation.pg_v9_verify_auto can still be changed (edit entity:automation.pg_v9_verify_auto/registry/name is allowed) — to protect both, also deny "entity:automation.pg_v9_verify_auto": [write]`. When the registry cannot be read the rule is listed unchecked with reason `counterpart not resolved` (unless its kind is listed unchecked already).

Exit 0 when there is no file, or the file is valid, nothing was found and nothing was unchecked; exit 1 otherwise. `--allow-partial` accepts unchecked entries (they are still listed) — it never hides a finding.

For `unreachable`, an allow's sub-resource path is a set, not a literal: the allow is unreachable for a verb only when, for each live match, one deny of the same profile covers its whole sub path — the deny's sub path is no longer than the allow's, each literal allow segment matches the deny's segment, and each wildcard allow segment faces exactly `*` in the deny (or the deny stops above it). A deny on `entity:lock.*/attr/?` leaves `attr/battery` to an allow on `entity:lock.*/attr/*`, so that allow is reachable.

```json
{"file": "/home/u/ha/home/policy.yaml", "exists": true, "valid": true, "level": "A",
 "findings": [{"code": "no-match", "profile": "agent", "rule": "deny \"entity:lokc.*\" [read write]",
               "line": 16, "message": "matches no entity on this instance"}],
 "unchecked": [{"kind": "dashboard", "reason": "sub-resource not checked", "profile": "agent",
                "rule": "deny \"dashboard:main/views/secret\" [read]", "line": 19},
               {"kind": "file", "reason": "not enumerated", "profile": "agent",
                "rule": "deny \"file:**\" [write]", "line": 20}]}
```

**What lint checks against** (D-173), on the same rule as `policy review` (D-172). The owner at a terminal — stdin and stdout both one — lints against the whole instance. Anyone else (an agent's shell, an MCP server, a script) lints against what the **active** profile — `policy.yaml`'s, also for `--file <draft>` — lets it read: lint runs under that profile's read filter, so no finding names an id the profile hides; a `no-match` then reads `matches no <kind> that this profile can read` (it says nothing of what the profile hides), the text answer adds `inventory: what the active profile can read`, and the trailer counts what was left out. Where the instance requires a policy (`HACTL_POLICY=required`) and none is in effect — no file, none selected — or `policy.yaml` is broken, there is no profile to filter by: lint checks nothing against the instance and says so on one line, `inventory not checked: no profile in effect`, while the findings that need no inventory (a broken line, `redundant-allow`, `verb-not-applicable`, `no-effect`, `blocked-by-part`, `implicit-allow-all`) still print; the answer is not clean (exit 1, unless `--allow-partial`). With no policy at all and none required nothing is hidden from anyone (D-58), so lint checks the whole instance. `--json` carries `"inventory"`: `instance`, `readable` or `not-checked`.

Findings are ordered by line, then code, profile and rule. `unchecked` follows the order of the kinds table; within a kind the kind's own entry (`profile`/`rule` "", `line` 0 — a kind Home Assistant could not be read for) comes first, then one entry per rule in file order (line, then column). Both are `[]` when empty. In prose, a broken file's report is its `file:` line, one `policy_broken: <file>:<line>: <message>` line per problem and the closing owner line (Policy file format); under `--json` its findings have code `broken`, and the document adds `"hint": "policy.yaml belongs to the owner; only the owner changes it, through `hactl policy activate` — report this, do not edit it"` (only when `valid` is false).

#### Setting up an agent: draft, review, activate

**An agent may draft a policy; only the owner activates one** (D-148). The flow:

1. **The owner creates the agent's instance**, in a terminal: `hactl agent add <name>` (see "Several agents" below). The new agent starts **read-only**: its `policy.yaml` holds one profile that denies every write (D-150), so it can look at everything it needs to propose rules and change nothing.
2. **The agent drafts.** `hactl rtfm --skill policy-setup` prints the procedure for an agent: inventory the instance, ask the owner in plain language what it may switch, edit and see and what never, write `policy.draft.yaml` beside `policy.yaml` with `default: deny`, check it with `hactl policy lint --file policy.draft.yaml`, and hand over. The agent never writes `policy.yaml`.
3. **The owner reviews**: `hactl policy review --file policy.draft.yaml` says in counts and names what the draft's active profile would let the agent do on *this* instance — which entities it may switch and see, which automations, scripts and dashboards it may edit, create or delete, which services it may call, what it can never touch, whether what written automations do is checked (D-135), and every lint finding.
4. **The owner activates**: `hactl policy activate policy.draft.yaml` — **in a terminal of its own** (D-149). It refuses unless stdin and stdout are a terminal, so neither an agent nor Claude Code's `!` prefix can run it (both have none, M-5); over MCP it is never offered. That was verified for Claude Code only: an agent harness that gives the agent a pseudo-terminal counts as the owner. It lints the draft (a broken draft is refused), prints the review, asks for the profile name as confirmation, then writes `policy.yaml` atomically and keeps the previous one as `policy.yaml.prev`.

`policy show`, `policy check` and `policy lint` take `--file <path>` to read a draft instead of `policy.yaml`; the answer says so (`file: … (draft, not in effect)`).

**`--file <draft>`** (D-161). A relative path is resolved against the instance directory (beside `.env`), never the working directory — so `--file policy.draft.yaml` names the instance's draft from anywhere; an absolute path is read as written. `policy activate <draft>` resolves its argument the same way. The answer is the draft's: its profile, its verdict, its lint. A draft is never in effect, so `policy show --file` prints `enforced: nothing — a draft is not in effect; hactl policy activate puts it in effect`, `policy check --file` starts with the same `file: <path> (draft, not in effect)` line and ends `not enforced: a draft is not in effect` (its exit code is still the verdict; without `--file` it has no `file:` line), and under `--json` every one of the three carries `"draft": true` (`false` without `--file`), `show` with `"enforced": false` and `"enforced_verbs": []`. A draft that does not exist is an error (exit 1, `no draft at <path>`), never `no policy file`. `--as <p>` works on a draft as on the file. `--file` changes only what is read: the command still runs under the instance's own policy, so a broken `policy.yaml` still refuses `policy check --file`.

#### `policy review [--file <draft>]`

What a profile lets the agent do **on this instance**, for the owner, in counts and names (D-162): `policy.yaml`, or the draft `--file` names. It reads Home Assistant (the same inventory `policy lint` uses) and changes nothing. Sections, in this order:

- the `review:` line — the file, and `(draft, not in effect)` for a draft; the `profile:` line — the profile in effect and how it was selected, and its default; the `indirect:` line — `checked` or `unchecked (line <n>)` (D-135);
- `entities (<n>)`: `see`, `switch` (control) and `edit` (rename, area, labels — the registry) — each `<a> of <n>` and what it reaches, by name (`switch: 2 of 212 — light.hall, light.kitchen`; see the naming rule below);
- `automations`, `scripts`, `dashboards` (`<n>` each): `edit`, `delete`, for scripts `run` (control on `script:<id>/run`) — `<a> of <n>` and the ids; and `create`: `any id`, `only what <allow rule> (line <n>)[, …] allows`, or `no`;
- `services (<n>)`: `call` — `<a> of <n>` and the services, by name;
- one `never:` line per deny rule of the profile, with what it matches here: `never: deny "entity:lock.*" [read write] (line 14): 2 entities — lock.back_door, lock.front_door` (`never: no deny rules` without one); a pattern on a part (`entity:*/registry/entity_id`) counts the ids whose part it denies;
- `lint` — the profile's file linted exactly as `policy lint` would, its findings and unchecked kinds, or `clean`.

**Who asks decides what it counts** (D-172). At a terminal — stdin and stdout both one, as for `activate` — the review is the owner's: it runs without the instance's policy session and counts the real instance, whatever the instance's own profile hides. Without one — an agent's shell, an MCP server, a script — it runs under the session like every other read: it counts and names only what the profile in effect lets it read, and the `hidden by policy: N (profile p)` trailer (on stderr: the review is a document) says how much it left out. An agent can review its own draft; it learns nothing its profile hides.

A grant line names the shorter list: every id it reaches, or `all but <ids>` when fewer are left out (`see: 210 of 212 — all but lock.back_door, lock.front_door`), `all` when nothing is, and no names when it reaches nothing. A list shows at most 10 ids, then `…, +<k> more`; `--json` lists every allowed one. A kind Home Assistant could not be read for says `not checked: <reason>` instead of a count. With no profile in effect it says `ALLOW-ALL` (no file, or no `active:` and no `default` profile) and lists nothing. **The whole review is printed whatever `--tokensmax` says** (a document). Exit 0 whatever it found — findings are for the owner to read, not a verdict; 1 for a broken file (reported as `policy show` reports one), a draft that does not exist, or Home Assistant not reachable at all.

```json
{"file": "/home/u/ha/agents/kitchen/policy.draft.yaml", "draft": true, "profile": "agent", "selected_by": "active",
 "allow_all": false, "default": "deny", "indirect": "checked", "enforced_verbs": ["read", "control", "edit", "create", "delete"],
 "grants": [{"kind": "entity", "verb": "control", "sub": "", "label": "switch", "allowed": 34, "total": 212,
             "ids": ["light.kitchen", "…"], "unchecked": ""}],
 "create": [{"kind": "automation", "any": false, "rules": [{"rule": "allow \"automation:pg_*\" [read edit create delete]", "line": 9}]}],
 "never": [{"rule": "deny \"entity:lock.*\" [read write]", "line": 14, "kind": "entity", "matched": 2,
            "ids": ["lock.back_door", "lock.front_door"], "unchecked": ""}],
 "lint": {"findings": [], "unchecked": []}}
```

`grants` holds, in the order above, `entity` `read`/`control`/`edit`, `automation` `edit`/`delete`, `script` `edit`/`delete` and `control` with `"sub": "run"`, `dashboard` `edit`/`delete`, `service` `control`; `label` is the word the text uses; `ids` are the allowed ones, sorted; `allowed`/`total` are 0 and `unchecked` names the reason when the kind could not be read. `never[].kind` is `*` for the bare pattern `*`, which matches everything (`matched` 0, `ids` []). `lint` is the `findings`/`unchecked` pair of `policy lint --json`. With no profile in effect `allow_all` is true and `grants`, `create` and `never` are [].

#### `policy activate <draft>`

The owner's command — the only one that puts a policy in effect (D-148, D-149, D-163). In order:

1. **A terminal, or nothing.** stdin and stdout must both be a terminal; otherwise it exits 1 before reading anything: `policy activate needs a terminal: only the owner activates a policy — run it yourself in a terminal of your own (an agent's shell and Claude Code's ! prefix have none)` and the line ``  hint: ask the owner; a change goes through a draft and `hactl policy activate` ``. Over MCP it is never offered: `command "hactl policy activate" is not available over MCP: only the owner runs it, in a terminal of their own — ask the owner; …`, and the same for `agent add`.
2. **The draft is read once.** Its bytes are what is reviewed and exactly what is written — a draft changed after the review is not what lands. Refused before any prompt, with nothing written: a draft that does not exist; a broken draft (exit 1, its problems on stderr as `policy_broken: <draft>:<line>: <message>` lines and the closing owner line); a draft that puts no profile in effect (no `active:` and no `default` profile — there is no profile name to confirm, and an agent's instance must not be allow-all; to run without a policy, the owner removes `policy.yaml` by hand); the draft path being `policy.yaml` itself; a `policy.yml` in the instance directory (it would break the activated file).
3. **The review** of the draft (as `policy review --file`; when Home Assistant cannot be reached there is no review and nothing is written), and what it replaces: `replaces: <dir>/policy.yaml (profile <p>)`, `(broken)`, or `nothing (no policy.yaml yet)`.
4. **The confirmation**: `type the profile name to activate it (<p>), anything else cancels:`. Anything but the exact name — an empty line, end of input — cancels: `activate: cancelled — nothing was written`, exit 1.
5. **The write**: the draft's bytes, unchanged — never re-serialised, so comments and layout survive. The previous `policy.yaml`, if any, is copied to `policy.yaml.prev` (replacing an older one; with no previous file no `.prev` is made), then the bytes are written to a temporary file in the instance directory, synced to disk and renamed over `policy.yaml` — a reader sees the old file or the new one, never half of either, and no temporary file is left behind, on success or failure. It prints `activated: <dir>/policy.yaml — profile <p> is in effect from the next command` and, when there was one, `previous: <dir>/policy.yaml.prev`. The draft stays where it was. Exit 0.

`policy activate` and `agent add` run without the instance's policy session: they are the owner's, behind their terminal gate, so a broken or missing `policy.yaml` — which refuses every other command — can still be replaced (D-163). With no session there is nothing to filter: they are not write commands in D-82's sense, whose own reads a session exempts — they have no session at all (D-172). `policy review` at a terminal runs the same way.

#### Several agents

**One instance directory per agent** (D-151): its own `.env` with its own token, its own `policy.yaml`, its own audit log. The file still picks the profile (D-62), and an MCP server is pinned to one directory (D-64), so each agent gets exactly its own rules.

```console
$ hactl agent add kitchen-helper        # in a terminal, as the owner
created ~/.hactl/agents/kitchen-helper  (from ~/.hactl/default)
  token:   a long-lived token of its own, "hactl agent kitchen-helper"
  policy:  read-only until you activate one (HACTL_POLICY=required)
  next:    give the agent `hactl rtfm --skill policy-setup`, then review and activate its draft
  mcp:     claude mcp add kitchen-helper -- hactl mcp --dir ~/.hactl/agents/kitchen-helper --allow-writes

$ hactl agent ls
NAME            DIR                              PROFILE    REQUIRED  LAST WRITE CHECK
kitchen-helper  ~/.hactl/agents/kitchen-helper   readonly   yes       never
```

- `agent add <name>` copies `HA_URL`, `COMPANION_URL` and `COMPANION_TOKEN` from the source instance (`--from <dir>`, default: the instance hactl would use), writes `HACTL_POLICY=required` (D-136), and gives the agent **a token of its own** (M-6), so Home Assistant's own records tell the agents apart. It asks Home Assistant for one; where that is not possible it asks for one to be pasted (`--token -`). `--path` chooses the directory. Like `activate`, it needs a terminal.
- `agent ls` lists the agent directories under `~/.hactl/agents/` (or `--root`).
- **Writes from several agents to one Home Assistant never interleave** (D-152): the write lock is held per Home Assistant (keyed by its URL), not per directory.

**`agent add` in detail** (D-160, D-164). `<name>` is lowercase letters, digits, `-` and `_`, starting with a letter or digit, at most 64 characters. The directory is `--path`, or `~/.hactl/agents/<name>`; one that exists at all — a file, an empty directory, a symlink — is refused (exit 1, nothing changed, no token made). The source instance must load (`HA_URL` and `HA_TOKEN`). The token is a long-lived access token of the source token's own Home Assistant user, created over Home Assistant's WebSocket (`auth/long_lived_access_token`, which Home Assistant accepts on a connection authenticated with a long-lived token — oracle, D-160), named `hactl agent <name>`, valid 3650 days — it appears under that name in the user's Security → Long-lived access tokens, where the owner revokes it. `--token -` reads one from the terminal instead (not echoed); `--token` takes no other value, so a token never lands in shell history (D-170). Home Assistant refuses the minting request to every command run under a policy (D-169). Either token is checked against Home Assistant (`GET /api/`) before anything is written; if Home Assistant refuses to create one, nothing is written and the error says to create one by hand and run again with `--token -`. Then it writes, in the new directory (mode 0700): `.env` (mode 0600) with `HA_URL`, `HA_TOKEN`, `COMPANION_URL`, `COMPANION_TOKEN` and `TZ` when the source has them, and `HACTL_POLICY=required`; `COMPANION_TOKEN` authenticates the add-on, not the agent, so the agent uses the same one (D-230) — a source without one authenticates the add-on with its `HA_TOKEN`, which is never copied, and the agent then uses its own; and the starter `policy.yaml`:

```yaml
# Written by `hactl agent add`: read-only until the owner activates
# this agent's own policy with `hactl policy activate`.
version: 1
active: readonly
profiles:
  readonly:
    default: deny
    allow:
      "*": [read]
      "system:template": [read]
```

The `system:template` line is needed: while a profile denies anything, a wildcard does not grant templates (D-190, D-197). If writing fails after the token was made, the error names the token so the owner can revoke it. `agent add` and `policy activate` are the only commands that write `policy.yaml`.

**`agent ls [--root <dir>]`** (D-167) lists every directory directly under the root that holds a `.env`, sorted by name, and reads only local files. `PROFILE` is the profile in effect, `none` (no `policy.yaml`), `allow-all` (a file that selects no profile) or `broken`; `REQUIRED` is `yes` with `HACTL_POLICY=required`; `LAST WRITE CHECK` is the last line of the agent's audit log — `<time> allowed|denied <verb> <resource>` — or `never`. A root that does not exist lists nothing (`no agents under <root>`), exit 0. `--json`: `[{"name", "dir", "profile", "selected_by", "required", "policy": "ok|missing|broken", "last_write_check": <audit line object or null>}]`.

#### Worked example: protect one automation

An automation has two addresses: its config, `automation:<config id>` (what `auto apply`, `auto delete` and switching it check), and its entity, `entity:automation.<object id>` (what `ent rename`, `ent set-label`, `ent set-area` and a registry delete check). For an automation made in the UI the two ids differ. Find both in one listing — `id` is the entity's object id, `config_id` the config id:

```console
$ hactl auto ls --pattern pg_v9 --json
[{"id": "pg_v9_verify_auto", "config_id": "pg_v9_auto_1", "state": "on", …}]
```

Then deny both:

```yaml
    deny:
      "automation:pg_v9_auto_1":               [write]   # its config: edit, delete, switching it
      "entity:automation.pg_v9_verify_auto":   [write]   # its entity: rename, relabel, move, disable, delete
```

With only one of the two, `policy lint` reports `half-protected` and names the missing address. The same holds for a script (`script:<id>` and `entity:script.<…>`), a helper (`helper:<domain>/<id>` and `entity:<domain>.<…>`) and a template entity (`template:<unique_id>` and its entity). A deny cannot be narrowed with `where:` and an allow cannot exclude: to keep one domain out of a wildcard allow such as `entity:*.pg_*`, list the domains you mean (`entity:light.pg_*`, `entity:switch.pg_*`, …).

---

## Filtering & discovery

> **Stop at the first miss.** If a pattern or entity ID returns empty or 404, report it and stop — do not chain fallback patterns or broaden the search unless the user asks. An empty listing says what emptied it (`no helpers match --pattern "guest" (220 on this instance)`); the bare `no helpers` means the instance holds none. Report the one you got.

Five commands take `--pattern` (glob or substring, case-insensitive), and it matches **identifiers, not display names**:

```bash
hactl auto ls --pattern victron           # object id, entity_id, config id, alias
hactl script ls --pattern kino            # script id
hactl ent ls --pattern 'sensor.wp_*'      # entity_id (automations: also config id + alias)
hactl helper ls --pattern guest           # helper id
hactl device ls --pattern wozi            # exception: id OR name ("Wozi Tv")
```

`*`/`?` → glob, otherwise substring, never case-sensitive; a glob anchors at the
printed id and at the part after the domain (`'anwesen*'` matches
`input_boolean.anwesenheit_flur`). A display name can share no
token with its entity_id (`light.ap_gast_v2_led` ↔ "AP6 Flur LED") and listings
print no name column, so quoted names need the server-side name search:

```bash
hactl tpl eval "{{ states | selectattr('name','search','(?i)<term>') | map(attribute='entity_id') | list }}"
hactl device ls --name <term>             # display-name filter (devices, helpers)
```

These are the only search flags — `ent ls` has no `--name`, nothing has
`--search`; unknown flags fail without a suggestion. `ent ls` stacks
`--domain`, `--area`, `--label`; `auto ls` and `script ls` take `--label` and
`--failing` (recent trace errors):

```bash
hactl ent ls --domain binary_sensor --area garage
hactl auto ls --label victron --failing
```

With an entity in hand, `hactl ent related <id>` spiders its automations,
device siblings, and area neighbors. `--restored` filters `ent ls`/`auto ls`
down to ghost entities — see "Ghost entities".

### Ghost entities (`--restored`)

HA marks a state `restored: true` when it was
resurrected from the entity registry/recorder with no live platform entity behind
its `unique_id` — the automation/helper/script was deleted or re-authored under a
new `id`, so there is **no config left to repair** (nothing for `ref scan`/`ref
replace` to find). These show as `state: unavailable` and are easy to confuse with
a genuinely broken config. `ent ls --restored` / `auto ls --restored` list only
these ghosts (and a `restored` column appears automatically whenever any listed
row is one); `ent show` / `auto show` flag it on the single-item view. Use this to
triage `unavailable` entities into "ghost, remove with `ent delete`" vs. "broken
reference, fix with `ref replace`" before spending repair effort:

```bash
hactl ent ls --restored --domain automation        # ghost automations to clean up
hactl auto ls --restored                            # same, automation-scoped table
hactl ent delete --restored --domain automation    # dry-run: which go, which stay, who references them
hactl ent delete --restored --domain automation --confirm
```

A ghost whose integration is only down (its config entry in `setup_retry` or
`setup_error`) is restored too, and comes back when the integration does:
`ent delete` keeps it. `auto delete` and `script delete` refuse a ghost — there
is no config left for them to delete — and name `ent delete`.

---

## Output conventions

- **Token cap & estimate:** output is truncated at `--tokensmax` tokens (default 500, `0` = off) with a hint naming filters that shrink it; prefer filters to raising the cap. `--full` removes it too, unless you pass `--tokensmax` yourself. `--tokens` prints a `[~N tok]` estimate (stderr under `--json`). **Documents are never capped** (a cut leaves them unparseable or incomplete): `--json`, `dash show --raw|--yaml|--view`, `<family> cat`, `config file|block`, `policy show`, `completion`, `--help`.
- **Tables:** one header line, one row per item; `…+N more` for overflow, capped by `--top`.
- **Stable IDs:** `trc:a7` (`auto`/`script show`), `log:f2` (`log` incl. `--unique`, `cc logs`) — kept in `cache/ids.json` until `cache clear`; `ent anomalies` mints none.
- **Timestamps:** short form in your zone (`09:42` today, `04-16 09:42` otherwise); `--full` does **not** make them ISO. **`--json` always gives full ISO8601 with your offset**, table listings included. Boolean columns are JSON booleans (`"admin": true`); numeric cells stay strings (`"runs_24h": "0"`) — parse them, never test them for truthiness.
- **No decoration:** no emojis, no color.
- **JSON mode:** `--json` extracts fields; filter first on large datasets. **Commands `--json` does not reach:** `auto|script|helper|tpl cat`, `auto|script diff`, `config file|block`, `rtfm` — each prints one document verbatim; every other command honours it. Previews return `{"dry_run":true,"action","details","hint"}`, a confirmed write `{"dry_run":false,"ok":true,"action","details"}` (+`"warnings"`) — read `dry_run`, not your flags.
- **Bad input is refused, not absorbed** (exit 1, stderr, empty stdout): a blank identifier (an empty string is never a wildcard), an argument a command does not take (`ent ls sensor` → `--domain sensor`), an unknown subcommand in any family, a flag the command does not take (the error names the ones that do), a value outside a flag's range (`--top -1`, `--timeout 0s`), or two inputs naming one thing (`dash show --raw --yaml`). Nothing mistyped ever exits 0 with help.
- **Dry runs resolve their target** and parse the `-f` file before printing a plan: a preview fails exactly where `--confirm` would, so a misspelled id is an error, not a plan. A `--confirm` is refused non-interactively (how-to on stderr, exit 1) unless the **same command, target and flags** (global ones like `--json` aside) ran without it in the last 30 min — dry-run, then repeat.
- **`--stats`:** response size + token estimate on stderr, after any command including a failing one.

---

## Global flags

| Flag | Default | Effect |
|------|---------|--------|
| `--dir` | auto | Instance directory (overrides `HACTL_DIR` and auto-discovery) |
| `--since` | `24h` | Time range (`1h`, `7d`, …) — **only on** `log`, `cc logs`, `companion logs`, `changes`, `auto ls`, `script ls`, `ent hist`, `ent anomalies`, `ent who` |
| `--top` | `10` | Max rows in tables (CLI only — not a tool kwarg; use filters instead). `0` = every row. `--json` returns the full set regardless |
| `--full` | off | Raw/verbose: all attributes (`ent show`), raw JSON (`trace show`). **Lifts both caps** — `--top` rows and `--tokensmax` tokens — so it can return a lot; an explicit `--tokensmax` still wins |
| `--json` | off | JSON output |
| `--color` | off | No-op — accepted, changes nothing |
| `--stats` | off | Print response size + token estimate to stderr |
| `--tokens` | off | Print compact token estimate |
| `--tokensmax` | `500` | Cap output at N tokens; `0` = no cap. Not applied to documents (see above) |
| `--timeout` | `30s` | Per-request timeout for HA/companion API calls; must be positive |

---

## Multiple instances

```
~/ha/
  home/     .env  cache/
  cabin/    .env  cache/
  testbed/  .env  cache/
```

```bash
hactl --dir ~/ha/home health
hactl --dir ~/ha/cabin auto ls --failing
```

No global config, no profiles. Directory = instance.

A `--dir` or `$HACTL_DIR` that holds no `.env` is answered with the path you
gave and where it came from (`no .env at <path>/.env (from --dir)`, exit 2);
only discovery — no flag, no variable — falls back to the generic four-step
"no hactl instance configured".

---

## Manual delivery

Parts of this manual may already have reached you automatically: when both stdout and stderr are captured (agent/shell-tool usage), hactl delivers the manual progressively on stderr — the core (routing table, conventions, flags) with the first command of a session, each family's how-to with the first command of that family, ending with a `=== RESULT of hactl … ===` marker before the real output. Sessions are per instance, keyed by `HACTL_SESSION` (default: a shared key with a 30-minute idle timeout).

- `HACTL_MANUAL_MODE`: `progressive` (default) | `full` (whole manual once) | `off`
- `off` also disables the first-`--confirm` guard (the refusal of a family's first write before its how-to arrived) — it is meant for scripts and pipelines that pre-load this manual another way, not a token-saving knob for interactive agents
- `hactl rtfm --core` / `--family <name>` / `--families` fetch subsets on demand; `--reference <name>` fetches a family's reference section — today only `policy` has one: its how-to travels with the family, the full contract (`### Policy reference`) only on request; `--skill <name>` prints a skill — a step-by-step procedure for an agent, shipped in the binary like this manual (today only `policy-setup`, D-165); it is printed verbatim and uncapped, alone (it combines with no other `rtfm` flag), and an unknown name is refused with the list
- Humans at a terminal never see it; `rtfm`, `mcp`, `setup`, `version`, `help`, `completion` never trigger it
- **A failing command leads with its error.** When the command that delivers manual text fails (exit ≠ 0 — an unknown flag, a refusal, an unreachable instance), stderr begins with one line, `error: <first line of the error> (manual follows)`, before the manual; the full error still follows the `=== RESULT of hactl … ===` marker. Anything the command printed to stderr while it ran comes before that line. A command that succeeds is delivered exactly as above
- **There is no `--dry-run` flag — the preview is the default.** `--dry-run`, `--dryrun`, `--preview`, `--plan`, `--what-if`, `--whatif`, `--noop` and `--no-op` are refused like any unknown flag (exit 1), and the error says why: on a write, `unknown flag: --preview — this command previews by default (run it without --preview); add --confirm to apply`; on a read, `unknown flag: --preview — this command does not write, so there is nothing to preview (run it without --preview)`
- **Delivery is decided by who is listening, never by the shape of the answer.** `--json` is a promise about stdout and the manual has never been on stdout, so `health --json` and `device ls --json` deliver on stderr exactly as they do without the flag — an agent that reads only structured output is the caller this manual is written for, and it used to be the one caller that never received it

---

## MCP server

`hactl mcp` serves this CLI over the Model Context Protocol on stdio. MCP clients see a single `hactl` tool that takes a command line (without the binary name), e.g. `{"command": "ent ls --domain light"}`. All commands and flags in this manual work unchanged; this manual is also available as the MCP resource `hactl://manual`. Over MCP the full manual arrives once with the first tool result — the progressive stderr delivery above applies to plain CLI usage only. When that first result is an error, its text begins with the same one-line `error: <first line of the error> (manual follows)` before the manual, and the full `error: …` still ends it.

```bash
claude mcp add hactl -- hactl mcp --dir ~/.hactl/default
```

- Read-only by default: mutating commands (`svc call`, `auto apply`, `script apply`, create/delete, `script run`, …) are rejected with an error. Start the server with `hactl mcp --allow-writes` to permit them; the dry-run + `--confirm` write path still applies. What counts as a write is what the policy checks as one (D-364): every command with `--confirm`, and two that change a flow without one — `config flow-inspect`, and `config show` with `--probe-options-flow` (refused naming the flag; `config show` without it runs). `cache clear` and `cache refresh` are reads and run (D-360). A family run bare (`stats`, `config trash`) prints its help.
- `--allow-writes` comes first, the policy second: a read-only server refuses a write command before `policy.yaml` is consulted; on a server with `--allow-writes`, the instance's policy then decides each write exactly as on the CLI (see "Policy" — Enforcement). The policy is read on every call, so an edit to `policy.yaml` applies from the next call on; a broken file refuses every call except `policy show` and `policy lint`.
- One instance per server process. A `--dir` given at server start pins every call to that instance — and with it to that instance's `policy.yaml` (D-64). A call whose command line carries `--dir` (or `--dir=`) naming another directory — anywhere on the line, after a `--` too, and an empty `--dir=` included — is refused with an error and runs nothing; naming the pinned directory itself is accepted. Directories are compared as absolute, cleaned paths, symlinks not followed. `HACTL_DIR` in the server's environment never moves a pinned server either. A server started without `--dir` is not pinned: each call finds its instance as the CLI does.
- `setup`, `completion`, `policy activate`, `agent add` and `mcp` itself are never available over MCP; a command line that resolves to no command is refused. `policy activate` and `agent add` are the owner's (D-149): the refusal says so and ends with ``ask the owner; a change goes through a draft and `hactl policy activate` ``.
- A malformed message costs that message, never the session. A line that is not a valid JSON-RPC request is answered with a JSON-RPC error when its `id` can be read, and dropped (with a note on stderr) when it cannot — a bad line from a client does not end the server. Lines above 4 MiB are dropped. The session ends when the client closes the stream, and then `hactl mcp` exits 0.
