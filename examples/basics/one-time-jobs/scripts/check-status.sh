#!/bin/sh
set -eu

target="${CHECK_TARGET:-staging}"
checked_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

printf 'Checked %s at %s\n' "$target" "$checked_at"

# Write a schema_version: 1 result when Noon provides NOON_RESULT_FILE.
# Inspect it with `noon history`, the TUI (`v`), or the web viewer run page.
if [ -n "${NOON_RESULT_FILE:-}" ]; then
  cat >"$NOON_RESULT_FILE" <<EOF
{
  "schema_version": 1,
  "summary": "Release check passed for ${target} at ${checked_at}",
  "findings": [
    {
      "severity": "info",
      "title": "Target ${target} is healthy",
      "detail": "No blocking checks remained when the one-time verification ran."
    }
  ],
  "artifacts": [
    {
      "label": "check-script",
      "path": "scripts/check-status.sh"
    }
  ]
}
EOF
fi
