---
id: NOON-126
title: Sign macOS release binaries with a Developer ID so privacy grants survive upgrades
status: todo
type: feature
priority: medium
labels: [ops, security]
created: 2026-12-23T06:29:35Z
updated: 2026-12-23T06:29:38Z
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

- [ ] task release:check VERSION=9.9.9 COMMIT="$(git rev-parse HEAD)" BUILD_TIME="$(date -u +%Y-%m-%dT%H:%M:%SZ)" passes with no signing identity or secrets present, and each archive still contains exactly bin/noon
- [ ] With NOON_CODESIGN_IDENTITY set to a local identity, task release:sign VERSION=9.9.9 rebuilds both macOS archives and checksums.txt; for each extracted bin/noon, codesign --verify --strict exits 0 and codesign -dv reports Identifier=io.github.brettinternet.noon, the runtime flag, and a secure timestamp; shasum -a 256 -c checksums.txt passes
- [ ] Two builds with different VERSION values signed with the same identity print the same designated requirement from codesign -d -r-, and it names the identifier and the certificate, not a cdhash
- [ ] task release:sign exits non-zero with a clear message when no identity is configured, and the publish path of the release workflow fails when a macOS archive member is unsigned or signed by another identity
- [ ] docs/service.md and docs/development.md describe the signing step, the secrets it needs, and what a grant covers, and task ci passes

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
