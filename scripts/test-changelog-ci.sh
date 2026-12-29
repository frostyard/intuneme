#!/bin/sh
# Run the strict changelog fixture suite without failing the advisory workflow.
#
# Usage: scripts/test-changelog-ci.sh [TEST_FILE] [LOG_FILE]
#
# The suite is strict; a failure is printed, copied to the GitHub step summary
# and annotated as a warning, but this wrapper always exits 0 so the distinct
# Changelog advisory job reports success and core triage is not tripped.
# `make ci` runs the same suite as a gate.
set -u

test_file=${1:-scripts/test-changelog.mjs}
log_file=${2:-${RUNNER_TEMP:-/tmp}/changelog-fixtures.log}

mkdir -p "$(dirname "$log_file")" 2>/dev/null || true
set +e
node --test "$test_file" >"$log_file" 2>&1
status=$?
cat "$log_file" 2>/dev/null || true
if [ "$status" -ne 0 ]; then
  {
    echo "### Changelog fixture suite failed (advisory only)"
    echo '```'
    tail -n 100 "$log_file" 2>/dev/null || true
    echo '```'
  } >>"${GITHUB_STEP_SUMMARY:-/dev/null}"
  echo "::warning::Changelog fixture suite failed (advisory only); see the step summary."
fi
exit 0
