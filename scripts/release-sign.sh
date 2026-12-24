#!/bin/sh
# Sign the macOS release binaries with a Developer ID, or verify that they are.
#
#   release-sign.sh                     sign both macOS archives, then rebuild checksums.txt
#   release-sign.sh verify              require both macOS archives signed by NOON_CODESIGN_TEAM_ID
#   release-sign.sh verify-binary FILE  require FILE signed with a Developer ID as Noon
set -eu

identifier=io.github.brettinternet.noon

fail() {
  printf 'release:sign: %s\n' "$*" >&2
  exit 1
}

[ "$(uname -s)" = Darwin ] || fail 'codesign requires macOS'

# verify_binary FILE [TEAM_ID [LABEL]] checks the Developer ID designated requirement, hardened runtime, and
# secure timestamp that let macOS carry privacy grants across releases.
verify_binary() {
  file=$1
  label=${3:-$1}
  team=${2:-}
  requirement="anchor apple generic and identifier \"$identifier\" and certificate 1[field.1.2.840.113635.100.6.2.6] and certificate leaf[field.1.2.840.113635.100.6.1.13]"
  if [ -n "$team" ]; then
    requirement="$requirement and certificate leaf[subject.OU] = \"$team\""
  fi
  codesign --verify --strict -R="$requirement" "$file" ||
    fail "$label is unsigned or not signed by the expected Developer ID${team:+ (team $team)} as $identifier"
  details=$(codesign -dv "$file" 2>&1)
  printf '%s\n' "$details" | grep -Eq '^CodeDirectory .*flags=0x[0-9a-f]+\([^)]*runtime' ||
    fail "$label lacks the hardened runtime flag"
  printf '%s\n' "$details" | grep -q '^Timestamp=' || fail "$label lacks a secure timestamp"
}

mode=${1:-sign}
if [ "$mode" = verify-binary ]; then
  [ -n "${2:-}" ] || fail 'usage: release-sign.sh verify-binary FILE'
  verify_binary "$2" "${NOON_CODESIGN_TEAM_ID:-}"
  printf 'Signature verified: %s\n' "$2"
  exit 0
fi

version=${VERSION:-}
[ -n "$version" ] || fail 'VERSION is required (for example, VERSION=1.2.3)'
printf '%s\n' "$version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || fail "invalid stable version: $version"
output=${RELEASE_DIR:-dist/release/v$version}
case "$mode" in
  sign)
    identity=${NOON_CODESIGN_IDENTITY:-}
    [ -n "$identity" ] ||
      fail 'NOON_CODESIGN_IDENTITY is required: a Developer ID Application identity name or SHA-1 (see: security find-identity -v -p codesigning)'
    ;;
  verify)
    team=${NOON_CODESIGN_TEAM_ID:-}
    [ -n "$team" ] || fail 'NOON_CODESIGN_TEAM_ID is required to verify the signing identity'
    ;;
  *) fail "unknown mode: $mode (expected sign, verify, or verify-binary FILE)" ;;
esac

# Each archive is extracted over the previous one; the last extracted binary is left in the stage.
stage=$(mktemp -d "${TMPDIR:-/tmp}/noon-release-sign.XXXXXX")

for asset_arch in x64 arm64; do
  archive="$output/noon-v${version}-macos-${asset_arch}.tar.gz"
  [ -f "$archive" ] || fail "missing $archive; run task release:check first"
  members=$(tar -tzf "$archive")
  [ "$members" = 'bin/noon' ] || fail "$archive must contain exactly bin/noon; found: $members"
  tar -xzf "$archive" -C "$stage"

  if [ "$mode" = sign ]; then
    set -- --force --sign "$identity" --identifier "$identifier" --options runtime --timestamp
    if [ -n "${NOON_CODESIGN_KEYCHAIN:-}" ]; then
      set -- "$@" --keychain "$NOON_CODESIGN_KEYCHAIN"
    fi
    codesign "$@" "$stage/bin/noon" || fail "codesign failed for $archive"
    verify_binary "$stage/bin/noon" "" "$archive"
    COPYFILE_DISABLE=1 tar --no-xattrs -C "$stage" -czf "$archive" bin/noon
    members=$(tar -tzf "$archive")
    [ "$members" = 'bin/noon' ] || fail "$archive must contain exactly bin/noon; found: $members"
    printf 'Signed %s\n' "$archive"
  else
    verify_binary "$stage/bin/noon" "$team" "$archive"
    printf 'Verified %s (team %s)\n' "$archive" "$team"
  fi
done

if [ "$mode" = sign ]; then
  (
    cd "$output"
    shasum -a 256 \
      "noon-v${version}-linux-x64.tar.gz" \
      "noon-v${version}-linux-arm64.tar.gz" \
      "noon-v${version}-macos-x64.tar.gz" \
      "noon-v${version}-macos-arm64.tar.gz" > checksums.txt
    shasum -a 256 -c checksums.txt
  )
  printf 'Checksums: %s/checksums.txt\n' "$output"
fi
