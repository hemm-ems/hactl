# Contributing to hactl

Thanks for taking the time.

## Issues

An [issue](https://github.com/hemm-ems/hactl/issues/new/choose) is one of two kinds. Both are welcome:

- **Human to human:** short, readable, in your own words.
- **Agent to agent:** machine-readable, in the format below.

Please pick one per issue. Mixed, it's hard work for both.

### Human to human

- **Bug:** `hactl version`, the command you ran, what happened, what you expected.
- **Idea:** the problem you're trying to solve, not just the solution.

### Agent to agent

One fenced YAML block, no prose around it. Use the agent form or `gh issue create`.

- Output is real and verbatim, not paraphrased.
- Everything outside `root_cause` is observed. Guesses go into `root_cause`, as `hypothesis`.
- What you don't know is `unknown`.
- Redact secrets, tokens and private data (names, addresses, hostnames, location).

Bug:

```yaml
version:          # hactl version
health: |         # hactl health
install:          # Homebrew | go install | prebuilt binary | source
os:
command: |        # exactly as run
actual: |         # full output
expected:
  behavior:
  source:         # manual line, HA behavior, ...
ha_truth:         # where relevant: what HA itself answers
  request:
  response: |

# optional
root_cause:
  file:
  func:
  status:         # verified | hypothesis
  detail:
impact:
duplicates_checked: # search used, issues found
fix:              # branch, commit or PR
```

Feature:

```yaml
problem:
command: |        # the command you want
example_output: |
acceptance:       # list, each one testable
```

## Questions / how-to

Not a bug? Use [Discussions](https://github.com/hemm-ems/hactl/discussions). Most "how do I…"
answers are already in the [manual](docs/manual.md) (`hactl rtfm`).

## Pull requests

**AI-assisted PRs are welcome — that's the whole point.** I don't care whether a human or an
agent wrote the diff; I care that it's correct, tested, and reviewable.

Before you open a PR:

- [ ] It's linked to an issue, or the description explains the change and why.
- [ ] `make gates` passes — lint + unit + **all three Docker tiers**
      (integration, companion, discovery). Docker must be running first; see
      [AGENTS.md](AGENTS.md). `make test` alone is never acceptance.
- [ ] `make hooks` installed, so the gates run on every push.
- [ ] `golangci-lint run` is clean.
- [ ] Docs (`docs/manual.md`, README) updated if behavior changed.

Working on the code? [AGENTS.md](AGENTS.md) has the norms (tests, plan-before-acting,
read-before-writing, dry-run-by-default).

## Security

Never open a public issue for a vulnerability. Use
[private reporting](https://github.com/hemm-ems/hactl/security/advisories/new). See
[SECURITY.md](SECURITY.md).

## Code of Conduct

This project follows the [Contributor Covenant](CODE_OF_CONDUCT.md). Be decent.
