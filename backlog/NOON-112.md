---
id: NOON-112
title: Add auth failure rate-limiting, throttled auth logging, and webhook replay protection
status: done
type: feature
priority: medium
labels: [security, http]
refs:
  - docs/decisions/decision-3 - Runtime-state-lives-per-user-in-SQLite-not-in-the-repository.md
  - docs/decisions/decision-6 - An-optional-web-viewer-is-an-authenticated-adapter-on-the-scheduler-listener.md
files:
  - internal/httpapi/ratelimit.go
  - internal/httpapi/ratelimit_test.go
  - internal/httpapi/listener.go
  - internal/httpapi/api_test.go
  - internal/httpapi/webhooks.go
  - internal/httpapi/webhooks_test.go
  - internal/web/web.go
  - internal/web/web_test.go
  - internal/store/store.go
  - internal/store/store_test.go
  - internal/store/webhooks.go
  - internal/scheduler/serve.go
  - docs/webhooks.md
  - docs/web.md
  - docs/design.md
created: 2026-12-05T18:03:19Z
updated: 2026-12-05T19:49:24Z
---

Why: Two defense-in-depth gaps exist on the optional HTTP listener (`noon serve --listen`):
1. **Unthrottled auth failures & log flooding:** `POST /login` (`internal/web/web.go:117`), `/v1/`, and `/mcp` (`internal/httpapi/listener.go:38`) have no per-client failure rate limiting or backoff, and `web.login` logs every failed sign-in attempt to stderr/service logs. An attacker or misconfigured script on the network/proxy can hammer credentials and flood disk logs.
2. **Webhook replay window & retention gap:** Custom webhooks (`internal/httpapi/webhooks.go`) have no timestamp freshness check, and delivery-ID deduplication (`X-GitHub-Delivery` / `X-Noon-Delivery`) relies solely on `runs.idempotency_key`, which is pruned once 50 newer runs complete for that job—allowing older signed deliveries to be replayed after 50 runs.

Outcome: Failed auth attempts on `/login`, `/v1/`, and `/mcp` are rate-limited per peer IP with throttled logging, custom webhooks support signed timestamp freshness checks, and webhook delivery IDs remain deduplicated beyond the 50-run retention window.

Settled contract:
- **Per-peer auth failure rate limiter (stdlib-only, no new module per decision-6):**
  - Implement a small, concurrency-safe, bounded in-memory per-IP auth failure limiter (e.g., `internal/httpapi/ratelimit.go`, injectable clock for deterministic tests) shared across `/login`, `/v1/`, and `/mcp`.
  - Extract client key from `net.SplitHostPort(r.RemoteAddr)` (do NOT trust spoofable `X-Forwarded-For` by default).
  - Cap tracked IP entries (e.g., max 4096 entries with oldest/expired eviction) so memory stays bounded under random-IP floods.
  - Only count **failed** auth attempts (successful auth resets or never penalizes valid traffic). After a sensible burst (e.g., 10 failures within a 1-minute sliding/fixed window), return `429 Too Many Requests` with `Retry-After` header (and human-readable message on `/login`).
  - Throttle failed-auth log output per peer (e.g., log the first failure and then periodic summaries of suppressed failures, never one line per request during a flood).
- **Optional signed timestamp replay protection for custom webhooks (`internal/httpapi/webhooks.go`):**
  - Preserve 100% backward compatibility with GitHub `X-Hub-Signature-256` and existing body-only `X-Noon-Signature-256` callers that do not send `X-Noon-Timestamp`.
  - When `X-Noon-Timestamp` is present (Unix seconds integer or RFC 3339):
    - Reject requests whose timestamp is more than ±5 minutes from server `now` (HTTP `401` or `400` with clear message `timestamp outside allowed window`).
    - Require `X-Noon-Signature-256` to verify `HMAC-SHA256(secret, rawTimestamp + "." + body)` (so an attacker cannot alter the timestamp on a captured body).
- **Durable bounded delivery-ID replay table (`internal/store`):**
  - Append a new SQLite migration (decision-3) adding `webhook_deliveries(project_id INTEGER NOT NULL, job TEXT NOT NULL, delivery_id TEXT NOT NULL, received_at TEXT NOT NULL, PRIMARY KEY(project_id, job, delivery_id))`.
  - When a signed webhook includes `X-GitHub-Delivery` or `X-Noon-Delivery`, record/check it in `webhook_deliveries` (and prune entries older than 7 days or beyond e.g. 1000 rows per job). If the delivery ID was already recorded (even if its original run was pruned past the 50-run limit), return HTTP `200 OK` with `created: false, reason: "duplicate"` without queueing a duplicate run!
- Document auth rate limiting in `docs/web.md` / `docs/design.md` and `X-Noon-Timestamp` + delivery replay semantics in `docs/webhooks.md`.

Non-goals: Adding TLS termination, reverse-proxy trusted-CIDR lists, external rate-limit stores (Redis), or mandatory `X-Noon-Timestamp` breaking existing webhook senders.

Dependencies: none.

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [x] `task cli:test PKG="./internal/httpapi ./internal/web" -- -count=1` exits 0: tests prove (1) exceeding the failed-auth threshold on `POST /login`, `/v1/`, and `/mcp` returns `429 Too Many Requests` with `Retry-After` and recovers after the window elapses (fake clock), (2) valid requests from another IP are unaffected and tracked IP map stays bounded, and (3) repeated failed `/login` attempts throttle log lines instead of emitting one per request.
  Evidence: task cli:test PKG="./internal/httpapi ./internal/web" -- -count=1 exited 0 (TestAuthLimiterWindowEvictionAndLogThrottling, TestListenerAuthRateLimiting, TestLoginRateLimitAndThrottledLogging).
- [x] `task cli:test PKG="./internal/httpapi ./internal/store" -- -count=1` exits 0: tests prove (1) `X-Noon-Timestamp` with valid `<timestamp>.<body>` HMAC succeeds within ±5m and rejects stale/future (>5m) or tampered timestamps, (2) legacy body-only `X-Noon-Signature-256` and GitHub `X-Hub-Signature-256` still work unchanged, and (3) replaying a previously seen `X-Noon-Delivery`/`X-GitHub-Delivery` after >50 newer runs have pruned the original run still returns duplicate (`created: false`) without creating a new run.
  Evidence: task cli:test PKG="./internal/httpapi ./internal/store" -- -count=1 exited 0 (TestWebhookTimestampReplayProtection, TestWebhookDeliveryReplaySurvivesRunRetention, TestWebhookDeliveryReplayAndPruning).
- [x] `docs/webhooks.md`, `docs/web.md`, and `docs/design.md` accurately describe the implemented behavior. `task ci` exits 0.
  Evidence: Updated docs/webhooks.md, docs/web.md, and docs/design.md; task ci exited 0 on commit a7f82e0.

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci exited 0 on commit a7f82e0.
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1, AC#2, and AC#3 evidence lines recorded in Implementation Notes and criteria.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: All modified files are within contract except internal/store/queue.go (18 lines for atomic tx integration), justified in Implementation Notes.
- [x] No test was deleted, skipped, or weakened
  Evidence: No test was deleted, skipped, or weakened; added focused tests for rate limiting, timestamps, and delivery replay.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: docs/webhooks.md, docs/web.md, and docs/design.md match implemented behavior.

## Notes

Implemented per-peer auth failure rate limiting and throttled logging (internal/httpapi/ratelimit.go, internal/httpapi/listener.go, internal/web/web.go, internal/scheduler/serve.go), optional signed X-Noon-Timestamp verification (internal/httpapi/webhooks.go), and durable bounded webhook_deliveries replay protection (migration 18 in internal/store/store.go, internal/store/webhooks.go, internal/store/queue.go). Modified-file deviation: internal/store/queue.go (18 lines) calls hasWebhookDelivery/recordWebhookDelivery inside QueueRun so replay check and recording are atomic within the existing immediate SQLite transaction. Commit a7f82e0 merged into main; worktree noon-112 removed.

AC#1: task cli:test PKG="./internal/httpapi ./internal/web" -- -count=1 -> ok internal/httpapi, ok internal/web (exit 0). AC#2: task cli:test PKG="./internal/httpapi ./internal/store" -- -count=1 -> ok internal/httpapi, ok internal/store (exit 0). AC#3: docs/webhooks.md, docs/web.md, docs/design.md updated; task ci exited 0 on commit a7f82e0.

## Summary

Added bounded per-IP auth failure rate limiting and throttled failure logging across /login, /v1/, and /mcp; added optional X-Noon-Timestamp signed replay-window validation for custom webhooks; added SQLite migration 18 (webhook_deliveries) for durable bounded delivery-ID deduplication beyond the 50-run limit; updated docs/webhooks.md, docs/web.md, and docs/design.md. Commit a7f82e0 merged to main, verified with task ci, worktree noon-112 cleaned up.
