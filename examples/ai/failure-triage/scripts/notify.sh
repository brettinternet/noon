#!/bin/sh
# Lifecycle hook for triage and remediate: prefer the validated structured result
# ($NOON_RESULT_FILE or stdin run.result.summary), falling back to the newest report.
set -eu

payload=$(cat 2>/dev/null || true)
summary=""
artifact=""

if [ -n "${NOON_RESULT_FILE:-}" ] && [ -f "$NOON_RESULT_FILE" ]; then
  summary=$(jq -r '.summary // ""' "$NOON_RESULT_FILE" 2>/dev/null || true)
  artifact=$(jq -r '.artifacts[0].path // ""' "$NOON_RESULT_FILE" 2>/dev/null || true)
fi

if [ -z "$summary" ] && [ -n "$payload" ]; then
  summary=$(printf '%s' "$payload" | jq -r '.run.result.summary // ""' 2>/dev/null || true)
  if [ -z "$artifact" ]; then
    artifact=$(printf '%s' "$payload" | jq -r '.run.result.artifacts[0].path // ""' 2>/dev/null || true)
  fi
fi

if [ -z "$summary" ]; then
  newest=$(ls -1t "${TRIAGE_DIR:-.noon-triage}"/*.md 2>/dev/null | head -n 1 || true)
  if [ -n "$newest" ]; then
    summary=$(head -n 1 "$newest" 2>/dev/null | cut -c 1-180 || true)
  fi
fi

job=${NOON_JOB:-triage}
status=${NOON_STATUS:-}
project=$(basename "${NOON_PROJECT:-$PWD}")
title="noon $job${status:+ ($status)}: $project"
message=${summary:-"Run ${NOON_RUN_ID:-unknown} ready: noon logs ${NOON_RUN_ID:-$job}"}
if [ -n "$artifact" ]; then
  case "$message" in
    *"$artifact"*) ;;
    *) message="$message [$artifact]" ;;
  esac
fi
message=$(printf '%s' "$message" | cut -c 1-240)

printf '%s: %s\n' "$title" "$message"
if command -v osascript >/dev/null 2>&1; then
  osascript -e 'on run argv' -e 'display notification (item 2 of argv) with title (item 1 of argv)' -e 'end run' "$title" "$message"
elif command -v notify-send >/dev/null 2>&1; then
  notify-send "$title" "$message"
fi
