Status: REQUIREMENTS DRAFT
Owner: cloistr-blossom
Tier: none
Signed-requirements: (none)
Signed-design: (none)

# cloistr-blossom baseline spec: tasks

Rule: an item is checked ONLY with an `Evidence:` line naming what was run
and what came back. An item left unchecked carries a `Blocked:` line.

Ranked worst-for-users first: live security/data-loss exposure, then
features that are silently broken for every caller, then correctness bugs
with a narrow blast radius, then missing test coverage for behavior that
already works, then usability/observability gaps.

- [ ] T1. `/ws` takes `?pubkey=` with no signature check (BLS-WS-01/02):
      anyone can subscribe to any key's upload-notification feed. Add
      kind-24242 auth with its own `t` verb; `?pubkey=` must equal the
      verified key. Land before any notification publisher is added.
      Owner: cloistr-blossom

- [ ] T2. Batch delete/upload never match the auth token's `x` tags
      (BLS-BATCH-01): a leaked single-blob delete token can delete every
      blob a key owns. Require each batch item's hash to appear in the
      token's `x` tags, same check `src/bud-02/delete.go` already does for
      single-blob delete. Add a test that a token scoped to one hash is
      refused for a different hash in the same batch.
      Owner: cloistr-blossom

- [ ] T3. tus DELETE has no owner check (part of BLS-TUS-02/03's broader
      gap) and batch upload/delete skip the blocklist and platform ACR
      check (BLS-BATCH-02). Add the blocklist+ACR check to batch upload
      and the owner check to tus DELETE. (MR !65 already adds the
      blocklist check to tus as a first step — this task is the batch
      half plus tus DELETE ownership, both named as prerequisites in
      CLAUDE.md's Watch Items before the key-name rename lands.)
      Owner: cloistr-blossom

- [ ] T4. Resumable (`/files`) and batch (`/batch/upload`, `/batch`
      DELETE) read context key `pubkey`; the auth middleware sets `pk`
      (BLS-AUTH-06, BLS-TUS-03). Every caller gets 401 today — these
      endpoints have never worked. Fix the key name once T2 and T3 are
      merged (the fix is explicitly gated on those). Add an end-to-end
      test that authenticates and successfully creates a tus upload / runs
      a batch call, not just a unit test that bypasses the key mismatch.
      Owner: cloistr-blossom

- [ ] T5. tus has a 100 GiB upload cap instead of the global 100 MB cap
      (BLS-TUS-04). Cap tus uploads at `MaxUploadSizeBytes` like every
      other path. Add a test that a >100MB tus upload is refused.
      Owner: cloistr-blossom

- [ ] T6. Ban, unban, and recalculate-usage admin calls log success and do
      nothing in platform mode (BLS-MOD-06); an operator banning an
      abusive key gets a false "banned" response. Ship MR !64 (answer 501
      instead of fake success), matching the precedent already merged for
      quota writes (MR !63, BLS-QUOTA-03). Add the fail-first test the
      quota fix used as a template.
      Owner: cloistr-blossom

- [ ] T7. Expired blobs never reduce platform usage (BLS-QUOTA-05): a
      user's usage stays inflated by blobs that no longer exist, which can
      wrongly block their uploads against quota. Finish the fix already
      "in progress" per CLAUDE.md as of 2026-10-29. Add a test that
      cleaning up an expired blob reduces the platform usage row, matching
      the existing standalone-mode test
      (`src/service/expiration_usage_sqlite_test.go::TestCleanupExpiredReleasesUsageForEveryOwner`)
      but against the platform-mode usage path.
      Owner: cloistr-blossom

- [ ] T8. A file re-uploaded within milliseconds of its last owner
      deleting it can lose its bytes (BLS-DEL-03, Known Issue, accepted as
      rare but unscheduled). Add a tombstone or generation number to the
      blob row so a storage delete only removes the generation it was
      issued for. Write the race as a regression test before fixing it.
      Owner: cloistr-blossom

- [ ] T9. Remote media mirror has no port allowlist (BLS-EMO-08): fetches
      are only checked by destination IP range, not port 80/443. Add the
      port check to `internal/safefetch`. Lower urgency than T1-T8 because
      `features.media_mirror` is off in production pending audit, but it
      is one of the things that audit should require closed first.
      Owner: cloistr-blossom

- [ ] T10. Remote media mirror has no server-wide concurrent-fetch cap
      (BLS-EMO-11): `FetchTimeout` bounds one fetch's duration but nothing
      bounds how many run at once, which is a DoS surface once the feature
      is turned on. Add a bounded worker pool or semaphore around outbound
      mirror fetches, and a test that fetch N+1 waits or is rejected once
      the cap is hit. Same audit-gate note as T9.
      Owner: cloistr-blossom

- [ ] T11. No test verifies the remote media mirror's edge-layer logging
      guarantee (BLS-EMO-13) — the application-layer guarantee (no pubkey
      or IP column, excluded from `ginzap`) is structurally true and
      checked, but whether the Cloudflare tunnel / Atlas ingress records a
      value tying a viewer to an icon is unverified and out of this repo's
      reach. File this against the Atlas role
      (`~/Atlas/roles/kube/cloistr-files/`) rather than fixing it here;
      this task is "confirm and route," not "implement."
      Owner: cloistr-blossom (routes to atlas-ops)

- [ ] T12. No test covers the report-submission (`POST`/`PUT /report`) or
      `removed`-action admin path end to end (BLS-MOD-03/04/05): the only
      grounding today is `docs/reference.md` prose and one operator
      conversation describing a live manual walkthrough. Write handler
      tests for both report-submission routes and for
      `POST /admin/api/reports/:id/action {"action":"removed"}`, asserting
      the blob is deleted, every owner's usage decremented, and the hash
      lands in `removed_blobs`.
      Owner: cloistr-blossom

- [ ] T13. No test asserts `GET /list/:pubkey`'s fix for board card #181
      (unauthenticated enumeration, BLS-LIST-02) is actually the deployed
      binary, after the 2026-09-16 merge/deploy mismatch that let the
      vulnerability stay live for ten days post-fix. Add a deploy-parity
      check (binary hash or a smoke probe hitting `GET /list/:pubkey`
      unauthenticated against the live digest) to the release pipeline,
      not just a unit test.
      Owner: cloistr-blossom

- [ ] T14. Upload tier limits are inconsistently enforced across upload
      paths even when `upload_limits` is enabled (BLS-UP-11): only
      `PUT /upload` is fully covered; `/media`, `/mirror`, batch, chunked
      and tus vary. Finish wiring tier checks to all six paths (the
      `/mirror` half is already done via the SSRF-fix MR) and add one
      cross-path parity test.
      Owner: cloistr-blossom

- [ ] T15. No test asserts a `blossom:` URI's hash-mismatch refusal (409)
      on `PUT /mirror` (BLS-MIR-06), nor that `PUT /mirror` actually
      accepts a `blossom:` URI with server hints (BLS-MIR-07). Add both;
      this is a correctness gap in an otherwise well-tested path.
      Owner: cloistr-blossom

- [ ] T16. No test asserts `GET /:hash` honors a `Range` header
      (BLS-GET-05). Add one; range support matters for video/large-file
      clients even though transcoding itself is off in prod.
      Owner: cloistr-blossom

- [ ] T17. No test asserts the admin blob-search endpoint
      (`GET /admin/api/blobs/search`) actually requires an admin session
      (BLS-ADM-08) — only query-filter parsing is tested. Add a 401/403
      test for an unauthenticated call.
      Owner: cloistr-blossom

- [ ] T18. No test asserts the disabled-feature response codes documented
      in CLAUDE.md and `docs/reference.md` (BLS-OFF-01/02/03/04/05:
      transcode 503 with no FFmpeg, pin 503 "not configured", federation
      503, CDN-off direct-serve default, chunked-upload 404-not-501). Add
      one lightweight test per route confirming the status code, so a
      future change can't silently flip a 503 into a 500 or a 200.
      Owner: cloistr-blossom

- [ ] T19. No test asserts `GET /metrics` or `GET /.well-known/health`
      answer at all (BLS-OBS-01/02). Add a one-line smoke test for each —
      cheap insurance against a routing regression.
      Owner: cloistr-blossom

- [ ] T20. No test or check exists for the admin dashboard's responsive
      layout at 390px/1400px, its empty/loading/unreachable states looking
      distinct, or plain-language error text (BLS-UI-01 through 04). These
      are frontend claims this Go repo's test suite cannot assert; route
      to whichever admin-frontend owner maintains `/admin`'s templates/JS,
      or add a Playwright/visual check if that lives in this repo.
      Owner: cloistr-blossom (routes to frontend owner once identified)
