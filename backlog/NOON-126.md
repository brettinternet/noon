---
id: NOON-126
title: Sign macOS release binaries with a Developer ID so privacy grants survive upgrades
status: done
type: feature
priority: medium
labels: [ops, security]
created: 2026-12-23T06:29:35Z
updated: 2026-12-24T20:05:22Z
---

Outcome: a macOS privacy grant given to Noon (Full Disk Access, Automation) keeps working after `noon` is upgraded, because every release binary carries the same code identity.

Why: release binaries are linker-signed ad hoc with the identifier `a.out` and no team (run `codesign -dv` on the binary from a v0.23.1 archive). macOS can only recognize that exact file, so each release is a new program with no grants. macOS also charges a job's protected-file and Apple Events access to the scheduler that launchd started, not to the job's own process, so the scheduler's identity is the one that matters. Seen in practice: after an upgrade from 0.22.0 to 0.23.1, a job that reads a protected file failed with `authorization denied` on every run until the grant was made again and the service was restarted.

Scope:
- A `release:sign` step (`scripts/release-sign.sh`) that signs the two macOS binaries with a Developer ID Application identity, identifier `io.github.brettinternet.noon`, the hardened runtime, and a secure timestamp, then rebuilds the two macOS archives and `checksums.txt`.
- The release workflow runs it on a macOS runner between packaging and publication, importing the certificate into a temporary keychain from `release` environment secrets, and refuses to publish a macOS archive that is unsigned or signed by another identity. The native macOS smoke jobs verify the signature.
- `task release:check` stays credential-free and unsigned, so contributors and forks can still build and verify archives.
- `docs/service.md` gains a short "macOS privacy permissions" section: a grant attaches to the scheduler and covers every job it runs; grants persist across upgrades from the first signed release; run `noon service install` after upgrading; a grant made to an earlier unsigned binary must be made once more.
- `docs/development.md` documents the signing step and its secrets.

Non-goals: notarization and stapling (binaries fetched by `mise`, `curl`, or Homebrew are not quarantined; revisit if a distribution channel needs it); signing Linux binaries; an app-bundle wrapper; changing how jobs are spawned or which process macOS holds responsible; scoping a grant to a single job.

Modified-file contract: `scripts/release-sign.sh` (new), `.taskfiles/release.yaml`, `.github/workflows/release.yml`, `scripts/release-smoke.sh`, `docs/service.md`, `docs/development.md`.

Dependencies: none in the backlog. A person must add the Developer ID Application certificate, its password, and the team ID to the `release` environment secrets before the first signed tag; the local acceptance commands need only an identity in the login keychain.

## Acceptance criteria

- [x] task release:check VERSION=9.9.9 COMMIT="$(git rev-parse HEAD)" BUILD_TIME="$(date -u +%Y-%m-%dT%H:%M:%SZ)" passes with no signing identity or secrets present, and each archive still contains exactly bin/noon
  Evidence: AC#1: on 731073d, env -u NOON_CODESIGN_IDENTITY -u NOON_CODESIGN_TEAM_ID task release:check VERSION=9.9.9 COMMIT=$(git rev-parse HEAD) BUILD_TIME=... exit 0 (4 checksums OK, native metadata matched); tar -tzf on all four archives printed exactly bin/noon. release-check.sh unchanged; signing is a separate step.
- [x] With NOON_CODESIGN_IDENTITY set to a local identity, task release:sign VERSION=9.9.9 rebuilds both macOS archives and checksums.txt; for each extracted bin/noon, codesign --verify --strict exits 0 and codesign -dv reports Identifier=io.github.brettinternet.noon, the runtime flag, and a secure timestamp; shasum -a 256 -c checksums.txt passes
  Evidence: AC#2: NOON_CODESIGN_IDENTITY="Developer ID Application: Brett Gardiner (4NQM9EVPZ3)" task release:sign VERSION=9.9.9 exit 0, rewrote both macOS archives and checksums.txt. For extracted x64 and arm64 bin/noon: codesign --verify --strict exit 0; codesign -dv shows Identifier=io.github.brettinternet.noon, CodeDirectory flags=0x10000(runtime), Timestamp=Dec 24, 2026 12:57 PM; shasum -a 256 -c checksums.txt: 4 OK.
- [x] Two builds with different VERSION values signed with the same identity print the same designated requirement from codesign -d -r-, and it names the identifier and the certificate, not a cdhash
  Evidence: AC#3: built VERSION=9.9.9 and 9.9.8, both signed via task release:sign with identity 796B22EA... (same Developer ID); codesign -d -r- on each arm64 bin/noon printed identical: designated => identifier "io.github.brettinternet.noon" and anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] and certificate leaf[field.1.2.840.113635.100.6.1.13] and certificate leaf[subject.OU] = "4NQM9EVPZ3" (no cdhash). Signed 9.9.8 binary runs (--version) and passes NOON_REQUIRE_SIGNATURE=1 release-smoke.sh.
- [x] task release:sign exits non-zero with a clear message when no identity is configured, and the publish path of the release workflow fails when a macOS archive member is unsigned or signed by another identity
  Evidence: AC#4: env -u NOON_CODESIGN_IDENTITY task release:sign VERSION=9.9.9 exits non-zero with "NOON_CODESIGN_IDENTITY is required: a Developer ID Application identity name or SHA-1 (see: security find-identity -v -p codesigning)". Publish job (now macos-15) runs sh scripts/release-sign.sh verify with NOON_CODESIGN_TEAM_ID=secrets.APPLE_TEAM_ID before gh release create; same check via task release:verify-signature: unsigned 9.9.9 archives -> exit 1 "...macos-x64.tar.gz is unsigned or not signed by the expected Developer ID (team 4NQM9EVPZ3)"; 9.9.7 archives signed by Apple Development (team H9C5YA94CD) -> exit 1 with team 4NQM9EVPZ3 and also with team H9C5YA94CD (not Developer ID); wrong team AAAAAAAAAA on Developer ID-signed 9.9.9 -> exit 1; correct team -> exit 0. release:sign also refuses a non-Developer-ID identity. actionlint .github/workflows/release.yml exit 0.
- [x] docs/service.md and docs/development.md describe the signing step, the secrets it needs, and what a grant covers, and task ci passes
  Evidence: AC#5: docs/service.md gains "macOS privacy permissions" (grant attaches to scheduler, covers every job, persists from first signed release, run noon service install after upgrade, unsigned-era grant must be re-made); docs/development.md gains "macOS signing" (step, local commands, APPLE_DEVELOPER_ID_CERTIFICATE / _PASSWORD / APPLE_TEAM_ID release secrets) and task table rows. task ci exit 0 on the tree committed as 731073d.

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci exit 0 on tree committed as 731073d
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1-AC#5 evidence lines recorded in Implementation Notes
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: Diff touches only the six contract files
- [x] No test was deleted, skipped, or weakened
  Evidence: No test files changed (git show --stat 731073d)
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: docs/service.md and docs/development.md describe only the implemented signing/verify steps; docs/design.md has no release-signing contract

## Notes

AC#1: on 731073d, env -u NOON_CODESIGN_IDENTITY -u NOON_CODESIGN_TEAM_ID task release:check VERSION=9.9.9 COMMIT=$(git rev-parse HEAD) BUILD_TIME=... exit 0 (4 checksums OK, native metadata matched); tar -tzf on all four archives printed exactly bin/noon. release-check.sh unchanged; signing is a separate step.
AC#2: NOON_CODESIGN_IDENTITY="Developer ID Application: Brett Gardiner (4NQM9EVPZ3)" task release:sign VERSION=9.9.9 exit 0, rewrote both macOS archives and checksums.txt. For extracted x64 and arm64 bin/noon: codesign --verify --strict exit 0; codesign -dv shows Identifier=io.github.brettinternet.noon, CodeDirectory flags=0x10000(runtime), Timestamp=Dec 24, 2026 12:57 PM; shasum -a 256 -c checksums.txt: 4 OK.
AC#3: built VERSION=9.9.9 and 9.9.8, both signed via task release:sign with identity 796B22EA... (same Developer ID); codesign -d -r- on each arm64 bin/noon printed identical: designated => identifier "io.github.brettinternet.noon" and anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] and certificate leaf[field.1.2.840.113635.100.6.1.13] and certificate leaf[subject.OU] = "4NQM9EVPZ3" (no cdhash). Signed 9.9.8 binary runs (--version) and passes NOON_REQUIRE_SIGNATURE=1 release-smoke.sh.
AC#4: env -u NOON_CODESIGN_IDENTITY task release:sign VERSION=9.9.9 exits non-zero with "NOON_CODESIGN_IDENTITY is required: a Developer ID Application identity name or SHA-1 (see: security find-identity -v -p codesigning)". Publish job (now macos-15) runs sh scripts/release-sign.sh verify with NOON_CODESIGN_TEAM_ID=secrets.APPLE_TEAM_ID before gh release create; same check via task release:verify-signature: unsigned 9.9.9 archives -> exit 1 "...macos-x64.tar.gz is unsigned or not signed by the expected Developer ID (team 4NQM9EVPZ3)"; 9.9.7 archives signed by Apple Development (team H9C5YA94CD) -> exit 1 with team 4NQM9EVPZ3 and also with team H9C5YA94CD (not Developer ID); wrong team AAAAAAAAAA on Developer ID-signed 9.9.9 -> exit 1; correct team -> exit 0. release:sign also refuses a non-Developer-ID identity. actionlint .github/workflows/release.yml exit 0.
AC#5: docs/service.md gains "macOS privacy permissions" (grant attaches to scheduler, covers every job, persists from first signed release, run noon service install after upgrade, unsigned-era grant must be re-made); docs/development.md gains "macOS signing" (step, local commands, APPLE_DEVELOPER_ID_CERTIFICATE / _PASSWORD / APPLE_TEAM_ID release secrets) and task table rows. task ci exit 0 on the tree committed as 731073d.
DoD: diff stays within the modified-file contract (scripts/release-sign.sh, .taskfiles/release.yaml, .github/workflows/release.yml, scripts/release-smoke.sh, docs/service.md, docs/development.md). No tests changed. Added task release:verify-signature (in release.yaml) to expose the publish gate locally.

Re-proved on rebased tip 56618d7: task release:check (unsigned), task release:sign + release:verify-signature (team 4NQM9EVPZ3), checksums, and task ci all exit 0.
