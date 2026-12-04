#!/usr/bin/env bash
#
# What ha-early-warning.sh does with the issue, against a stub gh that answers
# `issue list` from a file and records every other call. Needs bash and jq.

set -uo pipefail
cd "$(dirname "$0")" || exit 2

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"
cat >"$work/bin/gh" <<'STUB'
#!/usr/bin/env bash
if [ "$1 $2" = "issue list" ]; then cat "$STUB_DIR/issues.json"; exit 0; fi
echo "$1 $2 ${3:-}" >>"$STUB_DIR/calls"
while [ $# -gt 0 ]; do
  if [ "$1" = --body-file ]; then cp "$2" "$STUB_DIR/body"; fi
  shift
done
STUB
chmod +x "$work/bin/gh"
export STUB_DIR=$work PATH="$work/bin:$PATH" RUN_URL=https://example.invalid/run/1 COMMIT=abc1234

pass=0 fail=0
check() { # <name> <wanted> <got>
  if [ "$2" = "$3" ]; then pass=$((pass + 1)); return; fi
  printf 'FAIL  %s\n      wanted: %s\n      got:    %s\n' "$1" "$2" "$3"
  fail=$((fail + 1))
}

# run <issues-json> <lane> <outcome> <log text>; prints the gh calls on one line
run() {
  printf '%s' "$1" >"$work/issues.json"
  printf '%s\n' "$4" >"$work/log"
  : >"$work/calls"; rm -f "$work/body"
  ./ha-early-warning.sh "$2" "$3" 2027.1.0b1 "$work/log" >/dev/null 2>&1 || echo "exit $?" >>"$work/calls"
  sed 's/ *$//' "$work/calls" | paste -sd'|' -
}

two_fail='--- FAIL: TestB (1.00s)
    --- FAIL: TestB/sub (0.10s)
--- FAIL: TestA (2.00s)
FAIL	github.com/hemm-ems/hactl/internal/integration	300.1s'

issue() { # <number> <lane> <marker>
  jq -nc --argjson n "$1" --arg t "Integration tests fail on Home Assistant $2" --arg b "text
$3" '[{number: $n, title: $t, body: $b}]'
}

check "failure without an issue opens one" \
  "label create ha-early-warning|issue create --title" "$(run '[]' beta failure "$two_fail")"
check "the body names top-level tests, sorted, and no subtest" \
  "- \`TestA\`|- \`TestB\`" "$(grep '^- ' "$work/body" | paste -sd'|' -)"
check "the beta body says that releases wait" 1 "$(grep -c 'Releases wait' "$work/body")"

same=$(issue 7 dev '<!-- failing: TestA TestB -->')
check "the same failure only refreshes the body" \
  "issue edit 7" "$(run "$same" dev failure "$two_fail")"
check "the dev body doesn't claim to block" 0 "$(grep -c 'Releases wait' "$work/body")"
check "a body GitHub stored with CRLF still compares equal" \
  "issue edit 7" "$(run "$(issue 7 dev $'<!-- failing: TestA TestB -->\r')" dev failure "$two_fail")"
check "a different set of failures is commented" \
  "issue edit 7|issue comment 7" "$(run "$(issue 7 dev '<!-- failing: TestA -->')" dev failure "$two_fail")"

check "success closes the lane's issue" "issue close 7" "$(run "$same" dev success ok)"
check "success without an issue does nothing" "" "$(run '[]' dev success ok)"
check "the other lane's issue is left alone" "" "$(run "$same" beta success ok)"
check "the other lane's issue is not reused" \
  "label create ha-early-warning|issue create --title" "$(run "$same" beta failure "$two_fail")"

check "a run cancelled half way says nothing" "" "$(run "$same" dev cancelled "$two_fail")"

check "a failure that names no test opens an issue too" \
  "label create ha-early-warning|issue create --title" "$(run '[]' dev failure 'container did not start')"
check "and quotes the log" 1 "$(grep -c 'container did not start' "$work/body")"

printf '%d passed, %d failed\n' "$pass" "$fail"
[ "$fail" -eq 0 ]
