Status: REQUIREMENTS DRAFT
Owner: cloistr-blossom
Tier: none
Signed-requirements: (none)
Signed-design: (none)

# cloistr-blossom baseline spec: design

This is a description of the architecture as built, not a proposal. It
exists so `requirements.md`'s Test/GAP citations have a map to follow.

## Layers

```
api/gin/            HTTP handlers, middleware, routing (Gin)
  routes.go           single route table — the ground truth for what's
                       mounted; requirement groups map onto it 1:1 below
  <bud>_controller.go  one file per BUD/feature area
  *_test.go            80 files; httptest-level handler tests

src/
  bud-01..bud-06/    one package per BUD, holding the business logic a
                     controller calls into (keeps Gin out of domain code)
  core/              domain types and interfaces (core.Services, blob
                     descriptor, MediaMirrorConfig, video types)
  service/           implementations of core's interfaces: blob storage,
                     quota, moderation, admin sessions, media mirror,
                     batch, GC/expiration, stats, encryption key rewrap
  pkg/config/        config.Config, loaded from config.yml
  pkg/mimetypes/     the sniff-vs-declared-type resolver (BLS-UP-05/06)
  pkg/blossom/       BUD-10 URI parsing
  pkg/urlsign/       media-mirror link signing (BLS-EMO-01/02)

internal/
  storage/           S3/local backend
  cache/              Redis (Dragonfly) / memory cache
  ratelimit/         token-bucket limiters used by api/gin middleware
  safefetch/         SSRF-safe HTTP client (dial-time address checks,
                     no-proxy transport) — used by both BUD-04 mirror and
                     the remote media mirror
  encryption/        AES-GCM + DEK wrapping for server-side encryption
  media/              image decode/resize/thumbnail
  metrics/           Prometheus collectors

db/                  sqlc-generated queries + migrations; schema.sql is
                     the ground truth for tables (blobs, blob_references,
                     mirrored_media, removed_blobs, blocklist, reports,
                     admin_sessions, tus_uploads, ...)
```

A request flows `api/gin` middleware chain → controller → `src/bud-*` or
`src/service` → `db` (sqlc) and `internal/storage` (S3). Auth
(`nostrAuthMiddleware`) and rate limiting are Gin middleware, applied per
route in `routes.go`; they run *before* the controller, which is why
BLS-RATE-05 (rate limiter runs before auth, so pubkey whitelisting is dead)
is a structural fact about `routes.go`'s middleware order, not a bug in any
one limiter.

## Platform mode vs standalone

`core.Services` is an interface; which implementation it's wired to is
decided at startup from config, not from a build tag. Two implementations
matter to this spec:

- **Standalone**: blossom owns its own `users`/quota tables fully.
  `PUT /admin/api/users/:pubkey/quota` and ban/unban/recalculate act for
  real (BLS-QUOTA-02, BLS-MOD-06's standalone branch).
- **Platform mode** (production): blossom runs as DB role `cloistr_blossom`
  with `search_path blossom,public`; it can read but not write `public.users`
  (cloistr-me's table). Quota writes, ban, unban and recalculate therefore
  log success but change nothing (`src/service/platform_quota_service.go`
  and friends) — BLS-QUOTA-01, BLS-MOD-06. A pubkey's tier/access
  (`has_service_access`, `EnsureUser`) is decided by cloistr-me, which is
  why a service key with no platform username falls through to the
  anonymous tier (BLS-UP-09/QUOTA-06): there is no platform row to read a
  tier from.

Which mode is active is a config value (`platform.enabled` or equivalent in
`src/pkg/config/config.go`), read once at service construction; tests for
both branches live side by side (e.g.
`src/service/platform_quota_service_test.go` vs `api/gin/admin_quota_test.go`
covering the standalone branch).

## Where each requirement group lives

| Group | Controller | Business logic | Tests |
|---|---|---|---|
| Upload | `api/gin/bud02_controller.go` | `src/bud-02/upload.go`, `src/pkg/mimetypes` | `src/bud-02/upload_test.go`, `*charge_once*`, `*credit_once*` |
| Retrieve | `api/gin/bud01_controller.go` | `src/service/blob_service.go` | `api/gin/blob_headers_test.go` |
| Delete | `api/gin/bud02_controller.go::deleteBlob` | `src/bud-02/delete.go` | `src/bud-02/credit_once_test.go` |
| List | `api/gin/bud02_controller.go::listBlobs` | `src/bud-02` (`bud02.ListBlobs`) | `api/gin/list_auth_test.go` |
| Mirror (BUD-04) | `api/gin/routes.go::mirrorHandlers` | `src/bud-04/mirror.go` | `src/bud-04/mirror_ssrf_test.go` |
| Remote media mirror | `api/gin/media_mirror_controller.go` | `src/service/media_mirror_service.go`, `internal/safefetch` | `src/service/media_mirror_service_test.go`, `internal/safefetch/safefetch_test.go` |
| Auth | `api/gin/auth_middleware.go` (nostrAuthMiddleware) | — | `api/gin/auth_middleware_test.go`, `auth_clock_skew_test.go` |
| Rate limiting | `api/gin/ratelimit_middleware.go` | `internal/ratelimit` | `api/gin/ratelimit_*_test.go` |
| Blocklist/moderation | `api/gin` report/search controllers | `src/service/moderation_service.go` | `api/gin/blocklist_failclosed_test.go` |
| Quotas | admin quota controller | `src/service/platform_quota_service.go` | `src/service/platform_quota_service_test.go` |
| Expiration | `api/gin/expiration_helper.go` | `src/service/gc_service.go` | `src/service/gc_service_test.go`, `expiration_usage_sqlite_test.go` |
| Capabilities | `api/gin/capabilities_controller.go` | `src/pkg/config` | `capabilities_controller_test.go` |
| Admin | `api/gin/admin_*.go` (session, login, blob delete, quota) | `src/service/admin_session_store.go` | `admin_session_test.go`, `admin_blob_delete_test.go` |
| Observability | `routes.go` (`/metrics`, `/.well-known/health`), `version_route.go` | `internal/metrics` | `version_route_test.go` (metrics/health untested) |
| tus/batch | `api/gin/tus_*.go`, `api/gin/batch_*.go` | `src/service/tus_store.go`, `src/service/batch_service.go` | `tus_owner_test.go`, `batch_xtag_test.go` |
| WebSocket | `api/gin/websocket_*.go` | `src/service` notifications | `websocket_auth_test.go` |

## Rejected

- **A single "feature flags" source of truth file instead of reading
  `/.well-known/blossom` live.** Rejected because the live endpoint already
  computes flags from the actual config (`capabilities_controller.go`
  reads `conf` directly), so a second static file would drift from it the
  same way `docs/reference.md` already had (WV3 audit, 2026-10-14). The
  live endpoint stays the one source this spec points clients at.
- **Documenting the Watch Items/Known Issues as prose instead of numbered
  GAP requirements.** Rejected: an unnumbered prose gap can't be checked
  off a task list or cited from a merge trailer (R5/R9 of the
  spec-driven-development methodology — every check must be decidable by a
  program reading files). Numbering them as `BLS-*` requirements with `GAP`
  lets `tasks.md` reference them directly.
- **One giant requirement per endpoint ("the upload endpoint works")
  instead of one per distinct behavior.** Rejected: it would hide exactly
  the kind of partial coverage this baseline exists to surface (e.g.
  BLS-UP-01 upload succeeds, is tested; BLS-UP-11 tier-limit parity across
  six upload paths, is not).
