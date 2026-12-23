---
name: config-cleanup
description: 'Take an overgrown Home Assistant configuration.yaml apart into one file per block, without changing what Home Assistant loads. Use when asked to clean up, split, tidy or restructure configuration.yaml, to sort helpers, sensors or templates into their own files, or to introduce packages.'
---

# Clean up configuration.yaml

`hactl config split` moves one top-level block into its own file and leaves an
`!include`. The companion moves the text itself, comments included, and refuses a move
that would change the loaded config. **Never copy blocks by hand or retype YAML.**

## Order of work

1. **Look, write nothing.**
   ```bash
   hactl health --check-config                    # errors and warnings there are already
   hactl config split configuration.yaml          # every block: where it could go, or why it stays
   ```
   Tell the user about existing errors first. Have them make a Home Assistant backup.
2. **Agree the plan with the user:** which blocks move, into which files. The listing's
   `split: yes` rows are a good default.
3. **One block at a time:** dry-run, show it, confirm, next.
   ```bash
   hactl config split configuration.yaml sensor
   hactl config split configuration.yaml sensor --confirm
   ```
4. **Check at the end:** `hactl health --check-config` again. Restart Home Assistant only
   when the user says so, then run `hactl health` and `hactl issues`.

To go back, undo in reverse order: `hactl config restore configuration.yaml` lists the
backups, `--backup <name>` writes one back. The new files stay on disk, unused; remove
them with `hactl config rm`.

## What the listing says

| Reason | Do |
|---|---|
| a key is there more than once | Home Assistant loads only the last one and says nothing. Show the user both blocks and merge them (`config write`). This changes what Home Assistant loads |
| `<file> already exists` | often a leftover of an earlier attempt. Compare it with the block; then name another file with `--to`, or remove the leftover with `config rm` |
| `short enough to stay` | leave it, unless the user wants every block out |
| `http` is imported once | since 2026.12 Home Assistant keeps these settings itself and ignores the YAML after the import. Have the user check in Home Assistant that the values arrived, then remove the block with `config block-rm` |
| `homeassistant` | stays: `auth_providers` and `packages` are read from `configuration.yaml` |

## Rules for the files

- An included file does not repeat its key: `sensor.yaml` starts with `- platform: …`, not
  with `sensor:`.
- Indent by two spaces.
- `automations.yaml`, `scripts.yaml` and `scenes.yaml` are written by Home Assistant's
  editors. Only what is in them can be edited in the UI.
- YAML automations beside the UI's go under a labelled key: `automation manual: !include …`
  next to `automation: !include automations.yaml`.
- `!include_dir_list`, `!include_dir_merge_list`, `!include_dir_named` and
  `!include_dir_merge_named` read every `.yaml` file below the directory, subdirectories
  included, and no other suffix.

## Afterwards, if the user wants more

- **Dead entries:** `hactl ref validate` finds references to entities that are gone.
- **Passwords in plain text** belong in `secrets.yaml` as `!secret <name>`, comments
  included. hactl never reads or writes that file, so the user adds the value. Never print it.
- **Packages** group everything one room or device needs in one file, under
  `homeassistant: packages: !include_dir_named packages`. Worth it when the same topic is
  spread over several files. Package names are lowercase, without spaces, and unique
  across subdirectories. This is a rewrite, not a split: do it with `config write`, one
  package at a time.
