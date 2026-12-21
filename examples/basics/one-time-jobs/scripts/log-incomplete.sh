#!/bin/sh
set -eu

# Runs when a scheduler-owned run ends expired, interrupted (after restart), or missed.
# Output is captured in the run log (`noon logs RUN --section hook`).
printf 'on_incomplete: job=%s run=%s status=%s project=%s\n' \
  "${NOON_JOB:-unknown}" \
  "${NOON_RUN_ID:-unknown}" \
  "${NOON_STATUS:-unknown}" \
  "${NOON_PROJECT:-unknown}"
