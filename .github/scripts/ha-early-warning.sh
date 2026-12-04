#!/usr/bin/env bash
#
# Keep one GitHub issue per Home Assistant pre-release lane in step with the
# last integration run: open it when the lane fails, comment when the set of
# failing tests changes, close it when the lane passes.
#
# Why an issue: the `dev` leg in ci.yml is advisory, so its failures were a
# ::warning:: inside a green job. All three breaks of HA 2026.12 were in there
# from 16, 20 and 27 November 2026. Nobody read them, and on 2 December the
# release pipeline failed on the same three tests.
#
#   ha-early-warning.sh <lane> <success|failure> <ha-version> <test-log>
#
# Needs gh (GH_TOKEN, GH_REPO) and RUN_URL. COMMIT is optional.

set -euo pipefail

lane=$1 outcome=$2 version=$3 log=$4
label="ha-early-warning"
title="Integration tests fail on Home Assistant ${lane}"

# The title is compared exactly: --search is a fuzzy match, and the two lanes'
# titles differ in one word.
open_issue() {
  gh issue list --state open --label "$label" --limit 50 --json number,title,body |
    jq -c --arg t "$title" '[.[] | select(.title == $t)] | first // empty'
}

issue=$(open_issue)
number=""
if [ -n "$issue" ]; then number=$(jq -r .number <<<"$issue"); fi

case "$outcome" in
success)
  if [ -n "$number" ]; then
    gh issue close "$number" --comment "The integration tests pass on Home Assistant ${version} (${lane}): ${RUN_URL}"
  fi
  exit 0
  ;;
failure) ;;
*)
  echo "ha-early-warning: outcome '${outcome}' says nothing about Home Assistant; leaving the issue alone" >&2
  exit 0
  ;;
esac

# Top-level tests only: a failing subtest always fails its parent, and go test
# indents the subtest's own line.
failing=$(sed -nE 's/^--- FAIL: ([^ ]+).*/\1/p' "$log" | sort -u | tr '\n' ' ')
failing=${failing% }
marker="<!-- failing: ${failing:-none named} -->"

body=$(mktemp)
trap 'rm -f "$body"' EXIT
{
  echo "\`make test-int\` fails on Home Assistant **${version}** (\`${lane}\`)."
  echo
  if [ -n "$failing" ]; then
    echo "Failing tests:"
    echo
    for t in $failing; do echo "- \`$t\`"; done
  else
    echo "No test was named as failing, so the run broke before or outside a test. The end of the log:"
    echo
    echo '```'
    tail -n 30 "$log" | cut -c1-300
    echo '```'
  fi
  echo
  echo "Last failing run: ${RUN_URL}${COMMIT:+ (hactl ${COMMIT})}"
  echo
  if [ "$lane" = beta ]; then
    echo "**Releases wait for this.** The release workflows test against beta too and stop while it fails, unless they are started with \`allow_beta_failure\`."
  else
    echo "Nothing is blocked yet. What fails on ${lane} today fails on stable once Home Assistant releases it, unless it is a bug that Home Assistant fixes first."
  fi
  echo
  echo "This issue is kept up to date by \`.github/workflows/ha-early-warning.yml\`, which closes it when the lane passes."
  echo
  echo "$marker"
} >"$body"

if [ -z "$number" ]; then
  gh label create "$label" --force --color d93f0b \
    --description "hactl's tests fail on a Home Assistant pre-release" >/dev/null
  gh issue create --title "$title" --label "$label" --body-file "$body"
  exit 0
fi

# Editing the body notifies nobody, which is right for the same failure on the
# next day. A different set of failures is news and gets a comment.
previous=$(jq -r .body <<<"$issue" | tr -d '\r' | grep -E '^<!-- failing: ' | tail -n 1 || true)
gh issue edit "$number" --body-file "$body"
if [ "$previous" != "$marker" ]; then
  gh issue comment "$number" --body "The failing tests changed on Home Assistant ${version}. Now failing: ${failing:-none named, see the log}. ${RUN_URL}"
fi
