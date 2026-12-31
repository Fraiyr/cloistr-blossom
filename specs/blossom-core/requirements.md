Status: REQUIREMENTS DRAFT
Owner: cloistr-blossom
Tier: none
Signed-requirements: (none)
Signed-design: (none)

# cloistr-blossom baseline spec: requirements

## Problem

cloistr-blossom (`files.cloistr.xyz`, `blossom.cloistr.xyz`) has no spec. Its
behavior lives in CLAUDE.md's feature table, `docs/reference.md`, 614 Go test
functions, and the live `/.well-known/blossom` endpoint — three documents and
a running server that can each say something different, and have (see the
2026-10-14 WV3 audit finding that the capability doc itself was stale). This
spec is the first `specs/blossom-core/` baseline: what the server does today,
grounded either in a test that asserts it or marked `GAP` when no such test
exists. It is descriptive, not a redesign.

Every requirement also carries a live-status marker. All are `NOT CHECKED`
in this draft; a live walk against `files.cloistr.xyz` comes later and fills
those in without changing the requirement text.

## Scope

In scope: every HTTP route registered in `api/gin/routes.go`, the Nostr auth
scheme (kind 24242), rate limiting, blocklist/moderation/reporting, quotas,
blob expiration, server capability advertisement, the admin dashboard and
API, observability endpoints, and the items already called out in
`CLAUDE.md`'s Watch Items and Known Issues tables.

Out of scope: BUD-07 payment *correctness* (code exists, not connected to
LND — tracked on the roadmap, not re-specified here), video transcoding
internals (off in prod, no FFmpeg in the image), the Atlas/Kubernetes
deployment topology (see `~/Atlas/roles/kube/cloistr-files/`), and anything
inside cloistr-me (platform quotas, tenant pooling) except where blossom's
own behavior depends on it.

No existing spec covers any part of this server — `specs/` does not exist on
`origin/master` for this repository. This is the first.

## Acceptance criteria

Format per requirement: `ID. WHEN <trigger> THE SYSTEM SHALL <response>.
Live: NOT CHECKED. Test: <file>::<Test> | GAP`. A `GAP` line states, in
brackets, what's missing (a test, the behavior itself, or both).

### Upload (`PUT /upload`, `PUT /media`)

BLS-UP-01. WHEN a caller `PUT`s `/upload` with a valid kind-24242 event
whose `t` tag is `upload`, THE SYSTEM SHALL store the body content-addressed
by its SHA-256 and return a blob descriptor. Live: NOT CHECKED. Test:
`src/bud-02/upload_test.go::TestUpload`

BLS-UP-02. WHEN `PUT /upload` carries no valid auth event, THE SYSTEM SHALL
refuse the upload. Live: PASS 2026-12-31 (unsigned PUT /upload -> 401). Test:
`src/bud-02/upload_test.go::TestUnauthUpload`

BLS-UP-03. WHEN `upload_limits` is configured and enabled, THE SYSTEM SHALL
refuse an upload whose sniffed MIME type is not on the tier's allowed-prefix
list. Live: NOT CHECKED. Test:
`src/bud-02/upload_test.go::TestUploadLimits_MimeType_BlockedPrefix`

BLS-UP-04. WHEN `upload_limits` is enabled and a declared `Content-Type`
conflicts with the magic-byte-sniffed type, THE SYSTEM SHALL enforce the
limit against the sniffed type, not the declared one. Live: NOT CHECKED.
Test: `src/bud-02/upload_test.go::TestUploadLimits_MimeType_MagicByteWins`

BLS-UP-05. WHEN an upload declares `text/javascript` or `text/css` (or
`application/json`, `text/markdown`, `text/csv`) over bytes that sniff as
plain text, THE SYSTEM SHALL store and serve it under the declared type
(accepted disclosure, blossom MR !51, 2026-10-16 — files.cloistr.xyz is a
working JS/CSS host; no Cloistr CSP may list it in `script-src`/`style-src`).
Live: NOT CHECKED. Test: `src/pkg/mimetypes/resolve_test.go::TestResolve`,
`src/bud-02/upload_test.go::TestUpload_DeclaredTypeUpgrade`

BLS-UP-06. WHEN an upload declares `text/html`, an `+xml` type, or
`image/svg`, over bytes that sniff as plain text, THE SYSTEM SHALL ignore the
declared type and store it as sniffed (no upgrade). Live: NOT CHECKED. Test:
`src/pkg/mimetypes/resolve_test.go::TestResolve`

BLS-UP-07. WHEN `upload_limits` is enabled, THE SYSTEM SHALL refuse an
upload at or over the tier's file-size cap. Live: NOT CHECKED. Test:
`src/bud-02/upload_test.go::TestUploadLimits_FileSize_AtAndOverLimit`

BLS-UP-08. WHEN `upload_limits` is enabled, THE SYSTEM SHALL refuse an
upload once a pubkey's per-day upload count is exhausted. Live: NOT CHECKED.
Test: `src/bud-02/upload_test.go::TestUploadLimits_UploadsPerDay`

BLS-UP-09. WHEN a pubkey has no platform username (including a service
key), THE SYSTEM SHALL apply the anonymous tier's limits to it. Live: NOT
CHECKED. Test:
`src/bud-02/upload_test.go::TestUploadLimits_AnonymousTier_Config` — see
Watch Item: harmless only while tier upload limits are off in prod.

BLS-UP-10. Production `config.yml` carries no `upload_limits` block, so
none of BLS-UP-03/04/07/08/09 is enforced live today. Live: NOT CHECKED.
GAP: [no test asserts the *absence* of enforcement matches the live config;
tracked as a correction already recorded 2026-10-29].

BLS-UP-11. WHEN `upload_limits` is enabled, THE SYSTEM SHALL enforce tier
limits consistently across `/upload`, `/media`, `/mirror`, batch, chunked
and tus uploads. Live: NOT CHECKED. GAP: [as of 2026-10-29, only `PUT
/upload` enforced tier checks; `/media`, `/mirror`, batch, chunked and tus
skipped them, and `/mirror` also skipped quota and usage — the `/mirror`
SSRF-fix MR routes it through the upload path, the rest are "being wired"
per CLAUDE.md; no regression test yet proves parity across all six paths].

BLS-UP-12. WHEN the same bytes are uploaded by a second owner, THE SYSTEM
SHALL create a reference without re-storing the bytes, and SHALL charge each
owner's quota once per owned blob. Live: NOT CHECKED. Test:
`src/bud-02/charge_once_test.go::TestUpload_ChargesOncePerOwnedBlob`

BLS-UP-13. WHEN `X-Expiration` is malformed or in the past, THE SYSTEM SHALL
reject the upload with 400 before storing the blob; WHEN it is valid, THE
SYSTEM SHALL echo it back in the response header regardless of whether
`expiration.enabled` will act on it. Live: NOT CHECKED. Test:
`api/gin/expiration_helper_test.go::TestParseUploadExpiration`

BLS-UP-14. WHEN `X-Encryption` selects `none`, `server`, or `e2e`, THE
SYSTEM SHALL apply that mode to the stored blob. Live: NOT CHECKED. Test:
`internal/encryption/encryption_test.go::TestEncryptionModes`

BLS-UP-15. WHEN `PUT /media` receives an image, THE SYSTEM SHALL optimize
it (resize/convert) and generate thumbnails on request. Live: NOT CHECKED.
Test: `src/bud-05/media_test.go::TestMediaServiceProcessImage`,
`src/bud-05/media_test.go::TestThumbnailGeneration`

BLS-UP-16. WHEN `HEAD /upload` or `HEAD /media` is called, THE SYSTEM SHALL
report upload requirements (size/type limits) for the authenticated caller.
Live: NOT CHECKED. Test:
`src/bud-06/upload_requirements_test.go` (function present; covers
requirements computation)

### Retrieve (`GET`/`HEAD /:hash`)

BLS-GET-01. WHEN a caller `GET`s or `HEAD`s an existing `/:hash`, THE SYSTEM
SHALL serve it with no auth required. Live: PASS 2026-12-31 (GET of a missing hash -> 404, no sign-in asked). Test:
`api/gin/blob_headers_test.go::TestBlobResponseHeaders`

BLS-GET-02. WHEN `/:hash` does not exist, `HEAD` and `GET` SHALL both answer
404. Live: PASS 2026-12-31 (GET and HEAD of a missing hash -> 404). Test:
`api/gin/blob_headers_test.go::TestBlobHead_MissingBlobIs404`,
`::TestBlobGet_MissingBlobStatus`

BLS-GET-03. WHEN a blob's type is not an inline-safe media type, THE SYSTEM
SHALL serve it with `nosniff`, a sandboxed CSP, and `Content-Disposition:
attachment`. Live: NOT CHECKED. Test:
`api/gin/blob_headers_test.go::TestBlobResponseHeaders`

BLS-GET-04. WHEN a blob is server-encrypted, THE SYSTEM SHALL serve it
directly (no CDN redirect) even when CDN redirect is otherwise configured,
and THE SYSTEM SHALL answer 500 `DOWNLOAD_FAILED` rather than ever return
the stored ciphertext to a caller it cannot decrypt for. Live: NOT CHECKED.
Test:
`api/gin/blob_headers_test.go::TestBlobGetAndHead_NoCDNRedirectForServerEncrypted`

BLS-GET-05. WHEN a caller sends a `Range` header against `/:hash`, THE
SYSTEM SHALL serve a partial-content response. Live: NOT CHECKED. GAP: [no
test file asserts `Range`/206 handling for `GET /:hash`].

### Delete + ownership (`DELETE /:hash`)

BLS-DEL-01. WHEN `DELETE /:hash` carries a valid `delete` auth event whose
`x` tag names the hash, THE SYSTEM SHALL remove the caller's own reference
and credit the freed bytes to the caller's usage once. Live: NOT CHECKED.
Test: `src/bud-02/credit_once_test.go::TestDelete_ConcurrentDeletesCreditOnce`

BLS-DEL-02. WHEN a `delete` auth event has no `x` tag, THE SYSTEM SHALL
refuse it before it reaches the delete handler. Live: NOT CHECKED. Test:
`api/gin/auth_middleware_test.go::TestNostrAuthMiddleware_DeleteWithoutXTag`

BLS-DEL-03. WHEN the deleted blob has no remaining owner, THE SYSTEM SHALL
remove the database row; the storage (S3) object delete happens afterward,
outside that transaction. Live: NOT CHECKED. GAP: [Known Issue, accepted
2026-10-29: identical bytes re-uploaded inside the gap between the row
commit and the storage delete can have the late delete remove the new
upload's bytes. Not scheduled; no tombstone/generation fix exists yet].

### List (`GET /list/:pubkey`)

BLS-LIST-01. WHEN `GET /list/:pubkey` carries a valid `list` auth event
whose signer matches `:pubkey`, THE SYSTEM SHALL return that pubkey's blobs.
Live: NOT CHECKED. Test:
`api/gin/list_auth_test.go::TestListAuth_OwnerCanListOwnBlobs`

BLS-LIST-02. WHEN the authenticated signer does not match `:pubkey` (with
or without a `type` filter), THE SYSTEM SHALL answer 403. Live: NOT CHECKED.
Test: `api/gin/list_auth_test.go::TestListAuth_CannotListOtherPubkey`,
`::TestListAuth_FilterWithWrongPubkeyReturns403` — closes board card #181
(unauthenticated enumeration), fixed 2026-09-16; a 2026-09 incident shows
the fix shipping to source without a matching deploy, so live confirmation
matters here specifically.

BLS-LIST-03. WHEN `GET /list/:pubkey` carries no auth, THE SYSTEM SHALL
answer 401. Live: PASS 2026-12-31 (unsigned GET /list -> 401). Test:
`api/gin/list_auth_test.go::TestListAuth_UnauthenticatedReturns401`

### Mirror (BUD-04, `PUT /mirror`)

BLS-MIR-01. WHEN `PUT /mirror` carries a valid `upload` auth event with a
`url` and an `x` tag naming the expected hash, THE SYSTEM SHALL fetch the
URL and store it as an ordinary blob. Live: NOT CHECKED. Test:
`src/bud-04/mirror_ssrf_test.go::TestMirror_RecordsUsage`

BLS-MIR-02. WHEN `PUT /mirror` has no valid auth, THE SYSTEM SHALL refuse
it. Live: PASS 2026-12-31 (unsigned PUT /mirror -> 401). Test: `src/bud-04/mirror_test.go::TestMirrorUnauth`

BLS-MIR-03. WHEN the mirror source resolves to a private, loopback,
link-local or other non-public address, THE SYSTEM SHALL refuse the fetch.
Live: NOT CHECKED. Test:
`src/bud-04/mirror_ssrf_test.go::TestMirror_RefusesPrivateSource`

BLS-MIR-04. WHEN the mirror source exceeds the configured size cap, THE
SYSTEM SHALL refuse it. Live: NOT CHECKED. Test:
`src/bud-04/mirror_ssrf_test.go::TestMirror_RefusesOversizedSource`

BLS-MIR-05. THE SYSTEM SHALL check access (blocklist/ACR) and quota before
fetching the remote URL, not after. Live: NOT CHECKED. Test:
`src/bud-04/mirror_ssrf_test.go::TestMirror_ChecksAccessBeforeFetch`,
`::TestMirror_ChecksQuotaBeforeFetch`

BLS-MIR-06. WHEN the fetched bytes' SHA-256 does not match the auth event's
`x` tag, THE SYSTEM SHALL refuse with 409. Live: NOT CHECKED. GAP: [no test
file name asserts the 409 mismatch path directly; `docs/reference.md`
documents it].

BLS-MIR-07. `PUT /mirror` accepts a `blossom:` URI (BUD-10) in the `url`
field, using its `xs` server hints to fetch the blob. Live: NOT CHECKED.
GAP: [no test found exercising a `blossom:` URI through the mirror path].

### Remote media mirror for picture icons (`POST /media/mirror/sign`, `GET /media/mirror`)

Not covered by BUD-04 (BLS-MIR-07's note doesn't apply: BUD-04 needs a hash
the client already knows; emoji URLs have none). **OFF in production**
pending audit (`features.media_mirror: false` live, confirmed 2026-12-31;
config branch cloistr-config `blossom-media-mirror-config`, unmerged);
every requirement below describes code behavior, not live behavior, until
that audit and flag flip.

BLS-EMO-01. WHEN `POST /media/mirror/sign` carries a valid `mirror`-action
auth event and a batch of URLs, THE SYSTEM SHALL mint one signed link per
URL and reject invalid ones individually rather than failing the batch.
Live: NOT CHECKED. Test:
`src/service/media_mirror_service_test.go::TestMirrorSignURLsRejectsBadInputsIndividually`

BLS-EMO-02. WHEN `POST /media/mirror/sign` has no valid auth, THE SYSTEM
SHALL refuse before any outbound fetch. Live: NOT CHECKED. Test:
`src/service/media_mirror_service_test.go::TestMirrorRejectsUnsignedRequestWithoutFetching`,
`api/gin/media_mirror_controller_test.go::TestMirrorSignStillRequiresAuthWhenEnabled`

BLS-EMO-03. `GET /media/mirror` SHALL remain unauthenticated even when the
feature is enabled (anonymous-serve-by-design, so an image view carries no
identity). Live: NOT CHECKED. Test:
`api/gin/media_mirror_controller_test.go::TestMirrorServeStaysAnonymousWhenEnabled`

BLS-EMO-04. THE SYSTEM SHALL classify the mirrored content's type from its
decoded bytes, never the remote `Content-Type`, and SHALL refuse a type not
on the allowlist (default: png/jpeg/gif/webp — SVG and any other type is
refused by omission). Live: NOT CHECKED. Test:
`src/service/media_mirror_service_test.go::TestMirrorRefusesTypeMismatch`,
`::TestMirrorRefusesDisallowedImageType`

BLS-EMO-05. THE SYSTEM SHALL read image dimensions from the header
(`DecodeConfig`) before any decode and refuse content over the pixel or
single-dimension cap, without ever allocating a full decode buffer for an
oversized image. Live: NOT CHECKED. Test:
`src/service/media_mirror_service_test.go::TestMirrorRefusesDecompressionBomb`

BLS-EMO-06. THE SYSTEM SHALL validate the destination address at dial time,
after DNS resolution, on every redirect hop — not only on the original URL
— and refuse private/loopback/link-local/CGNAT/broadcast/multicast ranges.
Live: NOT CHECKED. Test:
`internal/safefetch/safefetch_test.go::TestGuardBlocksNonPublicRanges`,
`::TestClientRefusesRedirectToBlockedAddress`

BLS-EMO-07. THE SYSTEM SHALL ignore `HTTP_PROXY`/environment proxy settings
for mirror fetches, so destination checks cannot be bypassed by a proxy.
Live: NOT CHECKED. Test:
`internal/safefetch/safefetch_test.go::TestClientIgnoresEnvironmentProxy`

BLS-EMO-08. THE SYSTEM SHALL restrict mirror fetches to ports 80 and 443,
checked at dial time so redirects are covered too. Live: NOT CHECKED. Test:
`internal/safefetch/safefetch_test.go` (port cases, MR !100),
`src/service/media_mirror_hardening_test.go`

BLS-EMO-09. THE SYSTEM SHALL cap total mirror storage and evict
least-recently-accessed entries once the cap is exceeded, draining to a low
water mark rather than re-triggering every insert. Live: NOT CHECKED. Test:
`src/service/media_mirror_service_test.go::TestMirrorEvictsToLowWaterMark`,
`::TestMirrorEvictIsNoOpUnderCap`, `::TestMirrorRefetchesAfterEviction`

BLS-EMO-10. THE SYSTEM SHALL apply a per-address rate limit to mirror
routes (shared with the general upload-class limiter, not a dedicated
mirror budget). Live: NOT CHECKED. Test:
`api/gin/ratelimit_middleware_test.go` (path-classification case `"mirror"`
at line ~743) — note: this is the same IP-keyed limiter the Watch Items
table says runs before auth, so a signed-in caller gets no higher budget.

BLS-EMO-11. THE SYSTEM SHALL cap new outbound mirror fetches per pod per
minute (`max_fetches_per_minute`, default 300) and per remote host
(`max_fetches_per_host_per_minute`, default 120), answering 503
`MIRROR_BUSY` with Retry-After over either cap and caching nothing. Live:
NOT CHECKED. Test:
`src/service/media_mirror_hardening_test.go::TestMirrorCapsRemoteFetchesPerMinute`,
`src/service/media_mirror_shrink_test.go::TestMirrorCapsFetchesPerHost`

BLS-EMO-12. THE SYSTEM SHALL NOT log any value that ties a viewer to the
icon they fetched, at the application layer: `ginzap` explicitly excludes
the mirror's fetch route from access logging, the `mirrored_media` table
carries no pubkey/IP/per-request column, `accessed_at` is rounded to the
hour, and Prometheus labels carry outcomes only. Live: NOT CHECKED. Test:
`routes.go` comment + code (`SkipPaths: []string{service.MirrorRoutePath}`)
— no automated test asserts the *absence* of a log line; the guarantee is
structural (no identifier field exists to log), not test-enforced.

BLS-EMO-13. THE SYSTEM SHALL NOT let the edge/CDN layer (Cloudflare tunnel,
ingress) record a value tying a viewer to the icon they fetched. Live: NOT
CHECKED. GAP: [out of this repo's reach — edge logging is Atlas/Cloudflare
config, not Go code; no test or doc here verifies it, and this requirement
cannot be checked from cloistr-blossom alone].

BLS-EMO-14. THE SYSTEM SHALL answer every signed URL under the caller's own
input (`source`), with the normalised form in `canonical`, so a client can
look answers up by what it sent. Live: NOT CHECKED. Test:
`src/service/media_mirror_service_test.go::TestMirrorSignURLsAnswersEachInputByItsOwnURL`

BLS-EMO-15. THE SYSTEM SHALL serve every still picture scaled down to fit
256 px a side (`resize_to`) and re-encoded as PNG, with camera rotation
applied. Live: NOT CHECKED. Test:
`src/service/media_mirror_shrink_test.go::TestMirrorShrinksLargePicturesToFit`

BLS-EMO-16. THE SYSTEM SHALL strip picture metadata (EXIF location, PNG
text) from what it stores and serves. Live: NOT CHECKED. Test:
`src/service/media_mirror_shrink_test.go::TestMirrorStripsMetadata`

BLS-EMO-17. WHEN an animated picture is at most 1 MiB and already fits
256 px, THE SYSTEM SHALL serve it unchanged; WHEN a larger animated GIF
arrives it SHALL serve its first frame; WHEN a larger animated WebP arrives
it SHALL refuse it. Live: NOT CHECKED. Test:
`src/service/media_mirror_shrink_test.go::TestMirrorKeepsSmallAnimatedGIFs`,
`::TestMirrorLargeAnimatedGIFBecomesItsFirstFrame`,
`::TestMirrorRefusesLargeAnimatedWebP`

BLS-EMO-18. THE SYSTEM SHALL accept inputs up to 5 MiB and 25 Mpx and
decode them in a pool of its own (`resize_workers`, default 1); a picture
that finds no free slot within 5 s SHALL be answered 503 busy. Live: NOT
CHECKED. Test:
`src/service/media_mirror_shrink_test.go::TestMirrorResizePoolAnswersBusyWhenFull`,
`::TestMirrorDefaultsFitProfilePictures`

BLS-EMO-19. THE SYSTEM SHALL refuse a remote picture whose ORIGINAL bytes
are on the removed list, and store nothing made from it. Live: NOT
CHECKED. Test:
`src/service/removed_every_route_sqlite_test.go::TestMirror_RefusesRemovedHash`

### Auth (kind 24242)

BLS-AUTH-01. WHEN an auth event's kind is not 24242, THE SYSTEM SHALL
reject it. Live: NOT CHECKED. Test:
`api/gin/auth_middleware_test.go::TestNostrAuthMiddleware_WrongKind`

BLS-AUTH-02. WHEN an auth event's `t` tag does not match the route's
expected verb, THE SYSTEM SHALL reject it. Live: NOT CHECKED. Test:
`api/gin/auth_middleware_test.go::TestNostrAuthMiddleware_WrongAction`

BLS-AUTH-03. WHEN an auth event has no expiration tag, or is expired, THE
SYSTEM SHALL reject it. Live: NOT CHECKED. Test:
`api/gin/auth_middleware_test.go::TestNostrAuthMiddleware_MissingExpirationTag`,
`::TestNostrAuthMiddleware_ExpiredEvent`

BLS-AUTH-04. THE SYSTEM SHALL tolerate a signer's clock running slightly or
moderately ahead, without weakening the expiration or `created_at`-in-future
checks otherwise. Live: NOT CHECKED. Test:
`api/gin/auth_clock_skew_test.go::TestAuth_AcceptsSignerClockModeratelyAhead`,
`::TestAuth_SkewToleranceDoesNotBypassOtherChecks`

BLS-AUTH-05. WHEN an auth event's signature does not verify, THE SYSTEM
SHALL reject it. Live: NOT CHECKED. Test:
`api/gin/auth_middleware_test.go::TestNostrAuthMiddleware_InvalidSignature`

BLS-AUTH-06. WHEN the context key the auth middleware sets (`pk`) is read
by a handler expecting a different key name (`pubkey`), THE SYSTEM SHALL
still authenticate the caller. Live: NOT CHECKED. GAP: [the opposite is
true and is a Known/Watch Item: tus (`/files`) and batch (`/batch/upload`,
`/batch` DELETE) read `pubkey` while the middleware sets `pk`, so every
caller gets 401 in prod — found 2026-10-29, fix approved but gated on
proving blocklist/quota/size checks and batch-DELETE ownership first; MR
!65 lands the blocklist check on tus as the first step. No test in this
repo currently proves the end-to-end 401, because the unit tests construct
the handler chain with the correct key already].

### Rate limiting

BLS-RATE-01. WHEN `rate_limiting.enabled` is true, THE SYSTEM SHALL limit
requests per IP and per pubkey on separate budgets. Live: PASS 2026-12-31 (x-ratelimit-* headers on every answer)
(known live: enabled since 2026-10-12). Test:
`api/gin/ratelimit_middleware_test.go::TestRateLimitMiddleware_PerIP`,
`::TestRateLimitMiddleware_PerPubkey`

BLS-RATE-02. WHEN a request exceeds its budget, THE SYSTEM SHALL answer 429
with rate-limit headers. Live: NOT CHECKED. Test:
`api/gin/ratelimit_middleware_test.go::TestRateLimitMiddleware_ExceedsLimit`,
`::TestRateLimitMiddleware_Headers`

BLS-RATE-03. THE SYSTEM SHALL also enforce a bandwidth budget (MB/minute)
per IP, separate from the request-count budget. Live: PASS 2026-12-31 (x-bandwidth-* headers on upload-class answers). Test:
`api/gin/ratelimit_middleware_test.go::TestBandwidthLimitMiddleware_UploadExceedsLimit`,
`::TestBandwidthLimitMiddleware_PerIP`

BLS-RATE-04. `rate_limiting.whitelisted_pubkeys` SHALL exempt a listed
pubkey's requests from the pubkey-based limiter. Live: NOT CHECKED. Test:
`api/gin/ratelimit_middleware_test.go::TestRateLimitMiddleware_WhitelistedPubkey`
(unit test sets `pk` by hand) — but see BLS-RATE-05.

BLS-RATE-05. `rate_limiting.whitelisted_pubkeys` is dead in production: the
limiter middleware runs before per-route Nostr auth, so no pubkey is known
at limiter time and every caller — whitelisted or not — is limited by IP
alone. Live: NOT CHECKED. Test:
`api/gin/ratelimit_verified_test.go::TestRateLimit_ForgedWhitelistedKeyIsLimited`,
`::TestRateLimit_UnsignedIsLimitedByIP` — these prove the live gap exists;
a fix that verifies the signed auth header inside the limiter is queued,
not yet landed.

BLS-RATE-06. WHEN `rate_limiting.enabled` is false, THE SYSTEM SHALL apply
no rate or bandwidth limiting. Live: NOT CHECKED. Test:
`api/gin/ratelimit_middleware_test.go::TestRateLimitMiddleware_Disabled`,
`::TestBandwidthLimitMiddleware_Disabled`

BLS-RATE-07. A resumable (tus) upload SHALL be held to the same upload-class
budget as `PUT /upload` (≈30 requests/minute/address in prod), counting the
creating `POST` and every `PATCH`; chunk bytes count toward the upload
bandwidth cap. Live: NOT CHECKED. Test: `api/gin/ratelimit_tus_test.go`
(function names present; covers tus-specific rate accounting)

### Blocklist / moderation / reports

BLS-MOD-01. WHEN the blocklist lookup itself errors (store unreachable),
THE SYSTEM SHALL fail closed and refuse the upload rather than allow it
through. Live: NOT CHECKED. Test:
`api/gin/blocklist_failclosed_test.go::TestUploadPaths_BlocklistLookupErrorRefuses`,
`::TestTusUpload_BlocklistFailsClosed`

BLS-MOD-02. WHEN a hash is on the blocklist, THE SYSTEM SHALL refuse new
uploads of that hash. Live: NOT CHECKED. Test:
`api/gin/blocklist_failclosed_test.go` (same file; blocklist-hit path)

BLS-MOD-03. WHEN a report action is `removed`, THE SYSTEM SHALL delete the
blob, decrement every owner's usage, and add the hash to `removed_blobs` so
re-upload is permanently blocked. Live: NOT CHECKED. GAP: [no test file
found asserting the `removed` report-action path end to end — the behavior
is documented in `docs/reference.md` and corroborated by an operator
conversation describing the exact live workflow, but not test-grounded here].

BLS-MOD-04. `POST /report` (legacy JSON) and `PUT /report` (BUD-09,
NIP-56-signed, kind 1984) SHALL both accept a report with no auth required.
Live: PASS 2026-12-31 (an unsigned legacy POST /report was accepted, as
report 34). GAP: [no test file matched for either report-submission handler].
GAP, decided 2026-12-31 (orchestrator): somebody without any account must
still be able to report a file, but the unsigned form needs limits: the file
must exist here or be known as removed; one open report per file and address;
a small limit per address and one for all; and its own queue behind signed and
csam reports, so unsigned reports cannot bury those. No Cloistr app or
file-server page calls the legacy form today.

BLS-MOD-05. `GET /transparency` SHALL return moderation stats with no auth
required. Live: PASS 2026-12-31 (GET /transparency -> 200 with counts). GAP: [no test found].

BLS-MOD-06. In platform mode, `PUT /admin/api/users/:pubkey/ban` (and
unban, and recalculate) SHALL log and return success while making no
change — the platform account's `enabled` flag, not the blossom ban call,
is what actually cuts a key off. Live: NOT CHECKED. GAP: [documented in
CLAUDE.md Watch Items as current live behavior; no test in this repo proves
the silent no-op, and MR !64 (making these answer 501 instead) is not yet
merged — fixed quota precedent is MR !63, already merged, see BLS-QUOTA-03].

BLS-MOD-07. The blossom **blocklist** (not the ban call) is the only
working per-key ban in platform mode. Live: NOT CHECKED. Test:
`api/gin/blocklist_failclosed_test.go`, `api/gin/tus_blocklist_test.go`

### Quotas

BLS-QUOTA-01. Blossom's own `PUT /admin/api/users/:pubkey/quota` SHALL
answer 200 and change nothing in platform mode (quotas are owned by
cloistr-me there). Live: NOT CHECKED. Test:
`src/service/platform_quota_service_test.go::TestPlatformQuotaService_AdminWritesRefuse`

BLS-QUOTA-02. In local/standalone mode, the same admin quota endpoint SHALL
actually update the stored quota. Live: NOT CHECKED. Test:
`api/gin/admin_quota_test.go::TestQuotaAdminHandlersInPlatformMode` (covers
both branches via the mode flag)

BLS-QUOTA-03. MR !63 makes platform-mode quota writes answer 501
`NOT_IMPLEMENTED` instead of a no-op 200, naming `POST /admin/v1/quotas` on
cloistr-me as the real path. Live: NOT CHECKED. GAP: [per CLAUDE.md this MR
was "in review 2026-10-29"; confirm merge status and live behavior before
treating BLS-QUOTA-01's 200-no-op as still accurate].

BLS-QUOTA-04. Each owner's quota SHALL count references, not actual
storage bytes (a deduplicated blob counts fully against every owner who
references it). Live: NOT CHECKED. Test:
`src/bud-02/charge_once_test.go::TestUpload_ChargesOncePerOwnedBlob`

BLS-QUOTA-05. Expired blobs SHALL reduce platform usage when cleaned up.
Live: NOT CHECKED. GAP: [CLAUDE.md Watch Items: "Expired blobs never reduce
platform usage (fix in progress, 2026-10-29)" — current live behavior is
the bug, not the fix].

BLS-QUOTA-06. A service key with no platform username resolves to the
anonymous tier for upload limits. Live: NOT CHECKED. Test:
`src/bud-02/upload_test.go::TestUploadLimits_AnonymousTier_Config` — see
BLS-UP-09; harmless only while tier limits are off in prod (Watch Item).

### Expiration (`X-Expiration` + cleanup)

BLS-EXP-01. WHEN `expiration.enabled` is true, THE SYSTEM SHALL run a
cleanup worker that deletes blobs past their recorded expiry, in batches
bounded by `expiration.batch_size`. Live: NOT CHECKED. Test:
`src/service/gc_service_test.go`, `src/service/gc_service_integration_test.go`
(cleanup-worker coverage)

BLS-EXP-02. WHEN a blob expires and is cleaned up, THE SYSTEM SHALL release
usage for every owner that referenced it. Live: NOT CHECKED. Test:
`src/service/expiration_usage_sqlite_test.go::TestCleanupExpiredReleasesUsageForEveryOwner`

BLS-EXP-03. WHEN `expiration.enabled` is false, THE SYSTEM SHALL still
record a requested `X-Expiration` timestamp but SHALL NOT delete the blob
at that time. Live: NOT CHECKED. Test:
`api/gin/expiration_helper_test.go::TestParseUploadExpiration` (parsing
only) — GAP on the "recorded but inert" half: [no test confirms a blob with
`expiration.enabled=false` and a past `X-Expiration` is left alone by the
cleanup worker].

### Capabilities (`/.well-known/blossom`)

BLS-CAP-01. `GET /.well-known/blossom` SHALL report the server's name,
pubkey, supported BUDs, feature flags and limits, reflecting the live
config (no auth required). Live: PASS 2026-12-31 (capabilities match the switched-off features) — confirmed live 2026-12-29:
`{"transcoding":false,"chunked_upload":false,"federation":false,"ipfs":false,
"cdn":false,"media_mirror":false,"tus_upload":true,"batch_operations":true,
"rate_limit_enabled":true,...}`. Test:
`api/gin/capabilities_controller_test.go::TestGetServerCapabilities`

BLS-CAP-02. WHEN payment is enabled, `/.well-known/blossom` SHALL advertise
`BUD-07` in `buds` and include a `payment` block; when disabled, it SHALL
NOT. Live: PASS 2026-12-31 (no BUD-07, no payment block) (confirmed live: `BUD-07` absent, payment not
connected to LND). Test:
`api/gin/capabilities_controller_test.go::TestCapabilitiesFeatureFlags`

### Features switched off in production (transcoding, chunked upload, federation, IPFS, CDN)

BLS-OFF-01. WHEN `transcoding` has no config and the image has no FFmpeg, a
SIGNED transcode request from an owner (`POST /:hash/transcode`) SHALL answer
503. An unsigned one is refused for missing sign-in first (401), which is the
intended order; `features.transcoding: false` is the anonymous way to tell.
Live: unsigned -> 401 2026-12-31; signed case NOT CHECKED. GAP: [no test asserts the 503-on-missing-ffmpeg path; code exists
for the feature itself, e.g. `src/core/video_test.go`, but not for its
disabled state].

BLS-OFF-02. WHEN IPFS pinning is not configured, `POST/DELETE/GET
/:hash/pin` SHALL answer 503 with body "IPFS pinning is not configured".
Live: PASS 2026-12-31 (GET /:hash/pin -> 503 not configured). Test: code at `api/gin/ipfs_controller.go` returns this
exact message on all four pin handlers — GAP: [no `_test.go` file asserts
it; grounded in source, not a test].

BLS-OFF-03. WHEN federation is disabled, `GET /servers/:pubkey` SHALL
answer 503. Live: PASS 2026-12-31 (GET /servers/:pubkey -> 503). GAP: [CLAUDE.md states this is current live
behavior; no test file found for `bud03_controller.go`'s disabled path].

BLS-OFF-04. WHEN `cdn` has no config, blobs SHALL be served directly (no
redirect, no presigned URL). Live: NOT CHECKED. Test:
`api/gin/blob_headers_test.go::TestBlobHead_MatchesGetCDNRedirect` (covers
the redirect-vs-direct branch) — GAP on asserting the specific "no cdn
config" default: [test constructs config explicitly rather than testing
the zero-value default].

BLS-OFF-05. The `/upload/chunked/*` routes are not registered in
production (no routing short-circuit — `services.ChunkedUpload() == nil`
in prod config skips `RegisterChunkedUploadRoutes` entirely), so a request
there SHALL answer 404, not 503. Live: PASS 2026-12-31 (/upload/chunked -> 404). Test: `routes.go:291`
guard is structural; GAP: [no test asserts the 404-when-unregistered
behavior specifically].

### Admin

BLS-ADM-01. The admin login page SHALL offer two methods: a NIP-07 browser
extension, and pasting an event signed elsewhere. (The NIP-46 remote-signer
tab was removed on 2026-12-11 because it never completed a login, and with it
the two scripts it loaded from another site.) Live: PASS 2026-12-31 (page
shows exactly those two tabs). Test:
`api/gin/admin_login_page_test.go::TestAdminLoginPageOffersTwoMethods`

BLS-ADM-02. A login event SHALL work exactly once, even under concurrent
replay. Live: NOT CHECKED. Test:
`api/gin/admin_session_test.go::TestAdminLoginEventWorksOnce`,
`::TestAdminLoginEventWorksOnceConcurrently`

BLS-ADM-03. A login event SHALL carry the server's own name/identity so an
event signed for a different server cannot be replayed here. Live: NOT
CHECKED. Test:
`api/gin/admin_session_test.go::TestAdminLoginEventMustNameThisServer`

BLS-ADM-04. WHEN the admin changes (config `admin_pubkey` rotates), THE
SYSTEM SHALL end every existing admin session. Live: NOT CHECKED. Test:
`api/gin/admin_session_test.go::TestAdminSessionEndsWhenTheAdminChanges`

BLS-ADM-05. WHEN the session store cannot answer (DB hang or error), THE
SYSTEM SHALL refuse the admin request within a bounded time rather than
hang or fail open. Live: NOT CHECKED. Test:
`api/gin/admin_session_test.go::TestAdminRefusedInTimeWhenDatabaseHangs`,
`::TestAdminRefusedWhenSessionStoreCannotAnswer`

BLS-ADM-06. WHEN the token key cannot be loaded, every admin token SHALL be
refused (fail closed, not fail open). Live: NOT CHECKED. Test:
`api/gin/admin_token_tag_test.go::TestAdminTokenCheckDoesNotFailOpenWithoutKey`

BLS-ADM-07. `GET /stats` SHALL report zero bytes/blobs stored when the
store is empty, rather than erroring or reporting a stale value. Live: NOT
CHECKED. Test: `src/service/stats_service_test.go::TestStatService_SQLite`,
`src/service/stats_service_integration_test.go::TestStatService_Postgres`
(fix(stats): report zero bytes stored when there are no blobs, merged to
master per repo history)

BLS-ADM-08. `GET /admin/api/blobs/search` SHALL require an admin session
and support filtering by type/pubkey/time range/size with pagination. Live:
NOT CHECKED. Test: `api/gin/search_controller_test.go::TestParseSearchFilter`
(filter parsing only) — GAP on the handler's admin-session gate: [no test
file matched asserting 401/403 for an unauthenticated search call].

BLS-ADM-09. `DELETE /admin/api/blobs/:hash` (MR !55) SHALL default to a dry
run, require `?confirm=true` to actually delete, delete each owner's
reference and refund their usage, and SHALL NOT add the hash to
`removed_blobs` (unlike the report `removed` action). Live: NOT CHECKED.
Test: `api/gin/admin_blob_delete_test.go::TestAdminDeleteBlobHandler`,
`src/bud-02/admin_delete_test.go::TestAdminDeleteBlob`

BLS-ADM-10. There is no admin removal of a user's quota/usage row in
platform mode — the blossom DB role cannot write platform `public.users`.
Live: NOT CHECKED. GAP: [CLAUDE.md roadmap item "(2) still open" — this is
an acknowledged gap, not a bug to test around].

### Metrics, health, version

BLS-OBS-01. `GET /metrics` SHALL expose Prometheus metrics inside the cluster
(scraped by the ServiceMonitor) and SHALL NOT be reachable on the public
hostnames. Live: PASS 2026-12-31 (public GET /metrics -> 404). GAP: [no test found for the `/metrics` route
itself; it's a direct `promhttp.Handler()` wrap with nothing blossom-specific
to assert beyond routing].

BLS-OBS-02. `GET /.well-known/health` SHALL answer 200 with no auth and no
body, unconditionally (not a dependency check). Live: PASS 2026-12-31 (/.well-known/health -> 200). GAP: [no
test found; the handler is a one-line `ctx.Status(http.StatusOK)` with no
downstream check].

BLS-OBS-03. `GET`/`HEAD /version.json` SHALL return build identity
(`commit`, `ref`, `pipeline`, `builtAt`) with `Cache-Control: no-store`, and
`commit` SHALL be `unknown` when the image was built without the build
metadata. Live: PASS 2026-12-31 (/version.json fields present, no-store). Test:
`api/gin/version_route_test.go::TestVersionJSONRoute`

### Admin web page usability (`/admin`, 390px / 1400px)

BLS-UI-01. The admin dashboard SHALL render usably at 390px (phone) width.
Live: NOT CHECKED. GAP: [no viewport/responsive test found in this Go
backend's test suite; this is a frontend-rendering claim this repo's tests
cannot assert either way].

BLS-UI-02. The admin dashboard SHALL render usably at 1400px (desktop)
width. Live: NOT CHECKED. GAP: [same as BLS-UI-01].

BLS-UI-03. Empty, loading, and could-not-reach states on admin pages
(stats, search, analytics) SHALL look visibly different from one another.
Live: NOT CHECKED. GAP: [no test asserts distinct UI states; BLS-ADM-07
shows the *data* layer now returns a correct empty value, but nothing tests
that the page renders "empty" distinctly from "loading" or "unreachable"].

BLS-UI-04. Admin-facing error messages SHALL be in plain words, not raw
error codes or stack traces. Live: NOT CHECKED. GAP: [no test asserts
message wording/tone].

### Resumable (tus, `/files`) and batch (`/batch/*`) — known-broken paths

BLS-TUS-01. `OPTIONS /files` SHALL report tus capabilities with no auth.
Live: PASS 2026-12-31 (OPTIONS /files -> 204 with Tus headers). Test: `api/gin/tus_sizecap_test.go`,
`api/gin/tus_uploadid_test.go` (capability/session-id coverage)

BLS-TUS-02. `HEAD`, `PATCH`, and `DELETE /files/:id` SHALL answer 403
unless the caller's signed token created that upload. Live: NOT CHECKED.
Test: `api/gin/tus_owner_test.go`

BLS-TUS-03. `POST /files`, every `PATCH /files/:id`, and both batch
endpoints (`/batch/upload`, `DELETE /batch`) SHALL authenticate using the
context key the auth middleware actually sets. Live: NOT CHECKED. GAP: [the
opposite is live and current, see BLS-AUTH-06 — these endpoints are 401 for
every caller in prod as of 2026-10-29. Not fixed yet; fix is gated on the
blocklist/quota/size/ownership work below].

BLS-TUS-04. `/files` (tus) SHALL be held to the global 100 MB max-upload
size, not a larger cap. Live: NOT CHECKED. GAP: [CLAUDE.md Watch Items: tus
currently has a 100 GiB cap, not the 100 MB global cap — a bug to fix
alongside the key-name rename, not current correct behavior]. Test (for the
100GiB-not-100MB current state): `api/gin/tus_sizecap_test.go`

BLS-BATCH-01. `POST /batch/upload` and batch delete SHALL match each item
against the auth token's `x` tags, so a single-blob delete token cannot be
replayed to delete every blob owned by that key. Live: NOT CHECKED. GAP:
[CLAUDE.md Watch Items: current live behavior is that batch delete and
upload do *not* match the token's `x` tags — "one leaked single-blob delete
token could delete every blob of that key." Fix queued in the same MR as
the `/ws` auth fix and the key-name rename, not yet landed]. Test (existing,
for what batch *does* check today): `api/gin/batch_xtag_test.go`,
`api/gin/batch_job_owner_test.go`

BLS-BATCH-02. `POST /batch/upload` and `/mirror`-equivalent batch paths
SHALL check the blocklist and platform ACR before fetching/storing. Live:
NOT CHECKED. GAP: [CLAUDE.md Watch Items: "batch upload skips the blocklist
and platform ACR check" today — current live behavior is the gap].

BLS-BATCH-03. `POST /batch/download` SHALL require no auth (every blob is
already public by hash), cap at 100 distinct blobs / 500MB per request,
dedupe repeated hashes, and charge bandwidth even on a mid-stream abort.
Live: NOT CHECKED. Test: `api/gin/encryption_hardening_test.go::TestBatchDownload_MidStreamFailureAbortsTheResponse`,
`::TestBandwidth_BatchDownloadIsCharged`, `api/gin/batch_pools_test.go`
(concurrency pool caps)

### WebSocket notifications (`/ws`)

BLS-WS-01. `GET /ws` SHALL refuse a caller without a valid signed auth
event, whatever `?pubkey=` it names. Live: PASS 2026-12-31 (unsigned
`GET /ws?pubkey=...` -> 401). The no-auth subscription found 2026-10-29 is no
longer live. Test: `api/gin/websocket_auth_test.go`

BLS-WS-02. A fix verifying kind-24242 auth with its own `t` verb and
`?pubkey=` matching the verified key SHALL land before any notification
publisher is added. Live: NOT CHECKED. GAP: [not yet built; browsers will
also need a first-message auth flow once it is].

## Non-goals

- Re-deriving or re-justifying BUD-07 payment design; it's out until LND is
  connected (roadmap P1).
- Specifying the Atlas/Kubernetes deployment or Cloudflare tunnel routing —
  that belongs to the Atlas role, not this spec.
- Specifying cloistr-me's fleet-tenant quota pooling design — blossom's
  dependency on it (quota writes routed there in platform mode, BLS-QUOTA-01
  through 03) is in scope; cloistr-me's own tenant API is not.
- Re-litigating the accepted JS/CSS-hosting disclosure (BLS-UP-05/06) — it
  is accepted per CLAUDE.md and restated here only as a grounded behavior.
- A live walk of every `NOT CHECKED` marker. That is follow-up work, not
  part of writing this baseline.
