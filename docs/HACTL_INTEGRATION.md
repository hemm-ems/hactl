# hactl ↔ companion: integration notes

> How hactl (Go CLI) reaches hactl-companion (Python add-on), and where the
> contract between them lives. This file used to be the phase-13/14 design
> ("API Contract v2") and listed routes, client methods and commands that were
> since renamed or never built; it was cut down to what exists on 2026-12-06
> (#271). The old text is in git history.

## Where the contract lives

- **Routes and payloads:** the OpenAPI spec `testdata/companion-v1.yaml`. It is
  generated in the companion repo (`companion/openapi.py` → `make spec`) and
  vendored here by `make sync-spec`; never edit the vendored copy. CI's
  "companion released" leg builds the companion tag that spec's `info.version`
  names, so the two cannot drift silently.
- **The Go client:** `internal/companion/` — one method per route the commands
  use; nothing else (D-81 deleted the methods no command called).
- **What each command does with it:** `docs/manual.md` (the commands that need
  the companion say so in their own sections), not this file.

## What the companion is for

Home Assistant's REST/WebSocket API does not expose the YAML configuration: the
files, their blocks, their `!include` structure, script `fields:`, template
Jinja source. The companion mounts `/config` and serves exactly that — reading,
writing with a backup, removing into a trash, scanning for references — plus a
few things only an add-on can do (the WireGuard tunnel, its own logs). Anything
the HA API does answer (states, registries, config entries, reloads, the error
log) hactl asks HA for directly.

## Discovery

1. `COMPANION_URL` in `.env` → used as given.
2. Otherwise the Supervisor, through HA's WebSocket proxy (`supervisor/api`):
   enumerate `/addons`, read `/addons/<slug>/info`, take its Ingress URL.
3. A request to an Ingress URL carries a Supervisor `ingress_session` cookie,
   which hactl obtains over the same WebSocket and refreshes on a 401.

`hactl companion status` prints the result and, when discovery failed, the
typed reason (`internal/companion/discovery.go`) with its fix.

## Authentication

- A request through HA Ingress is let through when it provably comes from the
  Supervisor's ingress proxy (the proxy already authenticated the user).
- Any other request needs `Authorization: Bearer <token>` matching the
  companion's `SUPERVISOR_TOKEN`; with no token configured the companion fails
  closed (503). `/v1/health` (liveness) is exempt.
- In the Docker test stack `SUPERVISOR_TOKEN` is the HA token the test harness
  creates.

## Error responses

The companion's error middleware answers every refusal in one envelope,
`{"error": {"code": <status>, "message": "<text>"}}`, with the HTTP status as
`code`. hactl's companion client takes the message out of it for every route
and prints that, capped at 8 KiB (D-330); a body that is not the envelope is
printed as it came.

| Status | Meaning | Body |
|--------|---------|------|
| 400 | Bad request (path traversal, invalid params, a config validation that failed) | `{"error": {"code": 400, "message": "Path traversal not allowed: <path>"}}` |
| 401 | Missing/invalid auth token | `{"error": {"code": 401, "message": "Invalid or missing authentication token"}}` |
| 403 | Forbidden (secrets.yaml, .storage/) | `{"error": {"code": 403, "message": "Access to secrets.yaml is denied"}}` |
| 404 | Not found (file, block, template, script, automation) | `{"error": {"code": 404, "message": "File not found: <path>"}}` |
| 409 | Refused (a removal the companion will not do, a conflict) | `{"error": {"code": 409, "message": "<reason>"}}` |
| 422 | A file `resolve=true` cannot render (invalid YAML, an include cycle) | `{"error": {"code": 422, "message": "<file>: <problem>"}}` |
| 500 | Internal server error | `{"error": {"code": 500, "message": "..."}}` |

## Tests

- `make test-companion` — `internal/companiontest/`: a real HA and the
  companion built from `COMPANION_SRC`, on one shared `/config` volume
  (`docker-compose.yaml`), driving hactl's commands end to end; plus
  `contract_test.go`, which holds the client to the vendored spec.
- `make sync-spec` / `make check-spec-drift` — the vendored spec against the
  companion.
