# coldforge-blossom Reference

**Comprehensive reference documentation for the Blossom blob storage server.**

For quick start and essential info, see [CLAUDE.md](../CLAUDE.md).

---

## API Endpoints

### Core Blossom (BUD) Endpoints

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| GET | `/:hash` | No | Retrieve blob by hash |
| HEAD | `/:hash` | No | Check if blob exists |
| PUT | `/upload` | Yes | Upload a blob |
| HEAD | `/upload` | Yes | Get upload requirements |
| DELETE | `/:hash` | Yes | Delete a blob |
| PUT | `/mirror` | Yes | Mirror a blob from URL |
| GET | `/list/:pubkey` | No | List blobs by pubkey |

**Upload headers (`PUT /upload`, `PUT /media`):**

| Header | Description |
|--------|-------------|
| `X-Encryption` | Encryption mode: `none`, `server`, or `e2e` |
| `X-Expiration` | Optional. Absolute Unix timestamp (seconds, NIP-40 style) at which the blob auto-expires. Must be in the future; a malformed value returns `400` before the blob is stored. On success the applied value is echoed back in the `X-Expiration` response header. Requires `expiration.enabled` for the blob to actually be deleted (the timestamp is recorded either way). |

### Media Processing (BUD-05)

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| PUT | `/media` | Yes | Upload and optimize media |
| HEAD | `/media` | Yes | Get media upload requirements |
| GET | `/:hash/thumb` | No | Get thumbnail (w, h query params) |

### Remote Media Mirror

Mirrors third-party images (custom emoji, NIP-30) so clients never contact the
hosts that serve them.

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| POST | `/media/mirror/sign` | Yes (`t=mirror`) | Mint signed mirror links for a batch of remote URLs |
| GET | `/media/mirror?u=&e=&s=` | No | Serve the mirrored image |

Enabled by `media_mirror.enabled`; advertised as `features.media_mirror` in
`/.well-known/blossom`.

#### Feature detection, and what a client must treat as "unavailable"

**Both routes always exist and answer `501 MIRROR_DISABLED` when the feature is
off.** They are registered unconditionally. A route that answers "this server
has the feature and it is switched off" is diagnosable; an absent route is not.

That said, **a client MUST treat `404` exactly as it treats `501`.** This is not
optional, because 404 is what you legitimately get from:

- a server built before this feature existed,
- a deploy window where the client is ahead of the server,
- any other Blossom implementation, which has no obligation to have this at all.

A client that handles 501 but not 404 will show error states in precisely the
situations where graceful degradation matters most. Both statuses mean the same
thing to a client: *this server will not mirror for me; fall back to not
rendering remote images.*

The **preferred** signal is neither: read `features.media_mirror` from
`/.well-known/blossom` once at startup and skip the mirror entirely when it is
false. The status codes are the backstop for when that check is stale.

#### Why two endpoints with different auth

The signing key cannot live in a browser — our apps are static SPAs, so anything
they hold is readable in devtools, and a readable signing key is an open proxy.
So minting is authenticated and serving is not:

- **Signing is authenticated** so only our users can enqueue remote URLs.
- **Serving is anonymous** because it is the request a browser makes for every
  `<img src>`. Requiring auth there would attach an identity to every image
  view, which is the exact tracking the mirror exists to remove.

The signature covers the URL and an expiry and **nothing else**, so it is
identical for every user. It identifies content, never a person. Everyone who
mirrors `:blobcatpeek:` gets the same link, it caches once for all of them, and
the link discloses nothing about who requested it. The consequence, stated
plainly: signed links are shareable bearer tokens for one URL. That is an
accepted trade — the exposure is one already-mirrored image, and the alternative
costs the user's privacy. Revoke by rotating `signing_key`.

#### Client flow

```
POST /media/mirror/sign
Authorization: Nostr <base64 kind-24242 event, t=mirror>
{"urls": ["https://host.example/blobcatpeek.png", "..."]}

200 OK
{
  "signed":   [{"source": "https://Host.example:443/blobcatpeek.png",
                "canonical": "https://host.example/blobcatpeek.png",
                "url": "/media/mirror?u=<base64url>&s=<sig>"}],
  "rejected": [{"source": "file:///etc/passwd", "reason": "invalid_url"}]
}
```

`source` is always the URL exactly as you sent it, in `signed` and in
`rejected`, so look answers up by your own input. `canonical` is the normalised
form the signature covers (lower-case scheme and host, default port dropped,
`/` for an empty path); inputs that share it share one link and one cache
entry. Every distinct input gets its own entry; only exact repeats collapse.

`expires_at` is left out when links do not expire (the default,
`signature_ttl: 0`). Treat a missing or `0` value as "never expires", not as
"already expired", or you will re-sign on every render.

Then render `<img src="https://blossom.cloistr.xyz{url}">`.

A bad URL rejects that URL, not the batch: an emoji set published by a stranger
routinely contains one broken entry, and failing the whole request over it would
leave the user with no images — the problem this feature exists to solve.

#### What is served

Not the remote bytes as they are. Every still picture is scaled down to fit
256 px a side (`resize_to`) and re-encoded as PNG, which also strips its
metadata. A small animated image (at most 1 MiB) that already fits is served
unchanged so that animated emoji keep moving; a larger animated GIF is served
as its first frame, and a larger animated WebP is refused. Inputs may be up to
5 MiB and 12 megapixels; a JPEG with more than 30 scans is refused. A file on the removed list is refused on its original
bytes, so no shrunk copy of it can be made.

#### Failure responses

Three classes, deliberately distinguishable. An unfetched image, a refused
image, and an unreachable host must not render identically, or the next person
debugging it learns nothing.

| Status | Code | Meaning | Client should |
|--------|------|---------|---------------|
| 415 | `MIRROR_REFUSED` | We fetched and said no (too large, wrong type, too many pixels, blocked address) | Show a "not available" placeholder. **Permanent** — do not retry |
| 502 | `MIRROR_UNREACHABLE` | The remote host did not answer (DNS, timeout, HTTP error) | **Transient** — retry after `Retry-After` |
| 503 | `MIRROR_BUSY` | The server has started its limit of new remote fetches this minute (`max_fetches_per_minute`, or `max_fetches_per_host_per_minute` for that host), or every resize slot stayed busy for 5 s; never cached | **Transient** — retry the same link after `Retry-After` (60s) |
| 403 | `MIRROR_UNSIGNED` | Link is not ours, or expired | Re-sign; do not retry the same link |
| 501 | `MIRROR_DISABLED` | Mirroring is off on this server | Fall back to not rendering custom emoji |

The body carries a machine-readable `reason` (`too_large`, `type_not_allowed`,
`too_many_pixels`, `not_an_image`, `blocked_address`, `http_status`,
`transport`, …). The failure *detail* is logged server-side only: it can contain
the remote host's response, and returning it would let anyone with a signed link
use the mirror as a network probe.

Success responses carry `X-Blossom-Sha256` (the blob hash — a client can go
straight to `GET /<hash>` from then on) and `X-Mirror-Status: hit|miss`.

#### What it refuses, and why

- **SSRF.** Destinations are validated at **dial time**, after DNS resolution,
  on every redirect hop. Checking the URL before fetching does not work: DNS
  rebinding answers differently for the check and the fetch, and a public URL
  can redirect to `169.254.169.254`. Private, loopback, link-local, CGNAT,
  broadcast, multicast, IPv4-mapped and NAT64 ranges are refused. `HTTP_PROXY`
  is ignored — a proxy would terminate every connection at the proxy, so only
  the proxy's address would ever be checked.
- **Open-proxy use.** Unsigned requests are refused before any outbound fetch.
- **Oversized objects.** A declared `Content-Length` over the cap hangs up
  early; the read is limited regardless, because the header can lie.
- **Decompression bombs.** Dimensions are read from the image header
  (`DecodeConfig`, which never allocates a pixel buffer) and checked before any
  decode.
- **Type confusion.** The MIME type comes from the bytes, never the remote
  `Content-Type`. A host serving HTML labelled `image/png` is refused — that is
  how a media proxy becomes an XSS vector. Responses also carry `nosniff`, a
  `sandbox` CSP, and `no-referrer`.

#### What it does not record

There is no per-user request log, by construction:

- The `mirrored_media` table has no pubkey, IP, or per-request column. It is one
  row per remote URL.
- The fetch route is **excluded from the access log**. `ginzap` logs path,
  query, and client IP, and the mirror carries the remote URL in its query — so
  logging it would write "this IP fetched this emoji at this time" for every
  image view, rebuilding the tracking in-house. That is worse than the leak,
  because then we would be the ones doing it.
- `accessed_at` (which drives LRU) is rounded to the hour, making it a
  popularity signal rather than a viewing record.
- Prometheus labels carry outcomes only — no URL, host, or pubkey.

Failures are still diagnosable: the service logs status, reason, and detail with
no identifiers, and `media_mirror_*` metrics carry outcome counts.

#### Relationship to BUD-04

BUD-04 (`PUT /mirror`) is a different thing and does not cover this case. It
mirrors a blob whose **sha256 the client already knows** — the hash comes from
the `x` tag of the authorization event and the server verifies the downloaded
bytes against it (409 on mismatch). A client rendering a NIP-30 emoji has a URL
and no idea what its hash is, so there is nothing to put in the `x` tag.

This is therefore a separate endpoint, not a reinterpretation of BUD-04. What it
does reuse is the substance: mirrored bytes are stored as ordinary
content-addressed blobs, deduplicated against existing uploads, and retrievable
at `GET /<sha256>` like anything else.

### Video Streaming (HLS & DASH)

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| POST | `/:hash/transcode` | Yes | Start video transcoding |
| GET | `/:hash/transcode` | No | Get transcoding status |
| GET | `/:hash/hls/master.m3u8` | No | Get HLS master playlist |
| GET | `/:hash/hls/:quality/stream.m3u8` | No | Get HLS quality variant |
| GET | `/:hash/hls/:quality/:segment` | No | Get HLS segment (.ts) |
| GET | `/:hash/dash/manifest.mpd` | No | Get DASH manifest |
| GET | `/:hash/dash/:segment` | No | Get DASH segment (.m4s) |

**Quality presets:**
- H.264: 720p (2500kbps), 480p (1000kbps), 360p (600kbps)
- HEVC: 720p (1750kbps), 480p (700kbps), 360p (420kbps) - ~30% more efficient
- AV1: 720p (1500kbps), 480p (600kbps), 360p (360kbps) - ~40% more efficient

**Transcoding workflow:**
1. Upload video via `/upload`
2. Start transcoding: `POST /:hash/transcode`
3. Poll status: `GET /:hash/transcode`
4. Stream via HLS or DASH

### Subtitles (WebVTT)

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| PUT | `/:hash/subtitles/:lang` | Yes | Add/update subtitle track |
| GET | `/:hash/subtitles/:lang` | No | Get subtitle track (VTT) |
| GET | `/:hash/subtitles` | No | List all subtitle tracks |
| DELETE | `/:hash/subtitles/:lang` | Yes | Remove subtitle track |

A key on the blocklist gets 403 on `PUT /:hash/subtitles/:lang` and on `POST` to `/:hash/transcode`, `/:hash/pin` and `/:hash/torrent`, also for its own files (503 if the blocklist cannot be read). It may still delete.

**Query parameters for PUT:**
- `label` - Display name
- `default=true` - Set as default
- `forced=true` - Mark as forced

### BUD-03 User Server List

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| GET | `/servers/:pubkey` | No | Get user's Blossom server list |

Returns the server URLs from a user's kind 10063 event, ordered by preference.

**Response:**
```json
{
  "pubkey": "abc123...",
  "servers": [
    "https://blossom.example.com",
    "https://backup.example.com"
  ]
}
```

**Note:** Requires federation to be enabled. Server lists are cached from kind 10063 events received via Nostr relays.

### BUD-10 Blossom URI Schema

The server supports BUD-10 `blossom:` URIs for blob references.

**URI Format:**
```
blossom:hash.ext?xs=server&as=author&sz=size
```

| Component | Description |
|-----------|-------------|
| `hash` | 64-char hex SHA256 blob hash |
| `ext` | File extension (e.g., `jpg`, `mp4`) |
| `xs` | Server hint URL (can have multiple) |
| `as` | Author pubkey |
| `sz` | File size in bytes |

**Server-side support:**

1. **Mirror endpoint accepts blossom: URIs** - The `/mirror` endpoint can accept a `blossom:` URI in the `url` field. Server hints are used to fetch the blob.

2. **Blob responses include blossom_uri** - All blob descriptor responses include a `blossom_uri` field for easy sharing.

**Example response:**
```json
{
  "url": "https://files.cloistr.xyz/abc123...",
  "sha256": "abc123...",
  "size": 12345,
  "type": "image/jpeg",
  "blossom_uri": "blossom:abc123...jpg?xs=files.cloistr.xyz&sz=12345"
}
```

**Example mirror with blossom: URI:**
```bash
curl -X PUT https://files.cloistr.xyz/mirror \
  -H "Authorization: Nostr base64event" \
  -H "Content-Type: application/json" \
  -d '{"url": "blossom:abc123...jpg?xs=other-server.com"}'
```

### Server Capabilities

Server discovery and feature advertisement at `/.well-known/blossom`.

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| GET | `/.well-known/blossom` | No | Get server capabilities |
| GET/HEAD | `/version.json` | No | Build identity: `{commit, ref, pipeline, builtAt}`, `Cache-Control: no-store`. `commit` is the full SHA the image was built from, or `unknown` |
| GET | `/.well-known/health` | No | Health check |

**Response** (example with every feature enabled; each flag reflects the server's own config):
```json
{
  "name": "Cloistr Blossom",
  "version": "1.2.0",
  "pubkey": "admin_pubkey_here",
  "buds": ["BUD-01", "BUD-02", "BUD-03", "BUD-04", "BUD-05", "BUD-06", "BUD-07", "BUD-08", "BUD-09", "BUD-10", "BUD-11"],
  "features": {
    "encryption": true,
    "cdn": true,
    "media_optimization": true,
    "transcoding": true,
    "thumbnails": true,
    "subtitles": true,
    "chunked_upload": true,
    "tus_upload": true,
    "batch_operations": true,
    "websocket_notify": true,
    "federation": true,
    "content_moderation": false,
    "ipfs": true,
    "torrent": true
  },
  "limits": {
    "max_upload_size": 104857600,
    "default_quota": 1073741824,
    "max_quota": 10737418240,
    "rate_limit_enabled": true
  },
  "payment": {
    "required": false,
    "free_tier_bytes": 10485760,
    "satoshis_per_byte": 0.001,
    "min_payment_sats": 10,
    "methods": ["lightning", "cashu"]
  }
}
```

**Production (files.cloistr.xyz), verified 2026-10-16.** These features are implemented but switched
off in production, and the live endpoint reports them `false`: `transcoding` (the image also ships no
FFmpeg), `chunked_upload` (the `/upload/chunked` routes are not registered), `federation`, `ipfs`,
`cdn` and `media_mirror`. Payments (BUD-07) are not advertised. Resumable uploads via tus are on. Read
the live `GET /.well-known/blossom` rather than this example to learn what a server supports.

### Partial downloads

`GET /:hash` answers a `Range` request with `206` and streams the file, except for a file the **server**
encrypted: that is every upload without `X-Encryption: e2e` while `encryption.enabled` is on, as in
production. Seeking in such a file does not work yet: `Range` is ignored and the whole file is sent.

### When an account's storage is full

Every upload path (`PUT /upload`, `/media`, `/mirror`, `POST /files`, `POST /batch/upload`) answers
`402` with `{"code": "QUOTA_EXCEEDED", "message": "storage quota exceeded"}`. Go by the code, not the
status or the words: a payment request (BUD-07) is a `402` too, with the code `PAYMENT_REQUIRED`.

When the account could not be checked (the database did not answer), they answer `503`
`SERVICE_UNAVAILABLE` with `Retry-After`: nothing is wrong with the upload, try it again.

A resumable upload whose last byte arrived but whose finish got a `503` is kept. Send the last chunk
again, or just ask `HEAD /files/:id`: it finishes the upload first, and answers with the full
`Upload-Offset` only when the file exists.

`Upload-Checksum: sha256 <base64>` on `POST /files` or `PATCH /files/:id` is the digest of **that
request's body**, not of the whole file. A chunk that does not match gets `460` and is not stored: send
it again.

### BUD-07 Payments

Paid uploads via Lightning Network (BOLT-11) or Cashu (ecash).

**Cashu is not ready, and the server refuses to start with it on.** The client asks the mint that the
token itself names, so anybody running a mint could upload for free, and it never swaps a token's proofs,
so the sender keeps the money.

**Headers for payment request (402 response):**
| Header | Description |
|--------|-------------|
| `X-Lightning` | BOLT-11 Lightning invoice |
| `X-Cashu` | Cashu payment request |
| `X-Payment-Request` | Payment request ID for tracking |
| `X-Payment-Amount` | Amount in satoshis |

**Headers for payment proof (upload request):**
| Header | Description |
|--------|-------------|
| `X-Lightning` | Lightning preimage (hex) |
| `X-Cashu` | Cashu token (cashuA... format) |
| `X-Payment-Request` | Payment request ID |

**Flow:**
1. Upload request without payment → 402 Payment Required + payment headers
2. Client pays via Lightning or Cashu
3. Retry upload with proof headers → 200 OK

**Free tier:** Configurable free bytes per pubkey before payment required.

**Pricing:** Per-byte pricing (e.g., 0.000001 sats/byte = 1 sat/MB).

### BUD-09 Content Reporting

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| PUT | `/report` | No | Submit NIP-56 signed report |
| POST | `/report` | No | Submit legacy JSON report |
| GET | `/transparency` | No | Get moderation stats |

**NIP-56 Report (kind 1984):**
```json
{
  "kind": 1984,
  "tags": [["x", "<blob_sha256>", "<report_type>"]],
  "content": "Report details"
}
```

**Report types:** csam, illegal, copyright, abuse, other

**Limits**, for signed and unsigned reports alike, since a key costs nothing to make. Each file named in a
signed report counts as one; an IPv6 /64 is one address.

| | `csam` | every other kind |
|---|---|---|
| per address and hour | 30 | 5 |
| for everybody, per hour (signed and unsigned each) | 200 | 200 |

The two columns are counted apart, so ordinary reports never use up the room for `csam` ones. `csam` reports about a file
that is not here are counted apart once more, with the same numbers, and the first open `csam` report about a file
that is here is always taken. There is one
open report per file and address (a `csam` report is also taken beside an open one of another kind), and
16 KiB per request. The file must be one this server has or has removed; a `csam` report is taken either way.
Refusals: 404 unknown file, 409 already reported, 429 with `Retry-After` and, if set, the sentence in
`moderation.report_contact`. A signed report of which only some files were taken answers 200 and says how
many. While the total for `csam` is reached, `cloistr_blossom_csam_reports_limit_reached` is 1.

### IPFS Pinning

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| POST | `/:hash/pin` | Yes | Pin blob to IPFS |
| DELETE | `/:hash/pin` | Yes | Unpin |
| GET | `/:hash/pin` | No | Get pin status |

**Supported services:** Pinata, web3.storage, Filebase, any IPFS PSA compatible

### Torrent Seeds

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| POST | `/:hash/torrent` | Yes | Generate .torrent file |
| GET | `/:hash/torrent` | No | Get cached .torrent |
| DELETE | `/:hash/torrent` | Yes | Delete cached .torrent |

**Features:** BEP 3/5/12/19, DHT bootstrap, WebSeeds, multi-tracker

### Chunked Uploads

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| POST | `/upload/chunked` | Yes | Start session |
| PUT | `/upload/chunked/:session/:chunk` | No | Upload chunk |
| POST | `/upload/chunked/:session/complete` | No | Finalize |
| DELETE | `/upload/chunked/:session` | No | Abort |
| GET | `/upload/chunked/:session` | No | Get status |

### Resumable Uploads (tus)

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| OPTIONS | `/files` | No | Get capabilities |
| POST | `/files` | Yes | Create upload |
| HEAD | `/files/:id` | Yes | Get progress |
| PATCH | `/files/:id` | Yes | Resume upload |
| DELETE | `/files/:id` | Yes | Terminate |

HEAD, PATCH and DELETE take the same signed upload token as the creating POST and answer 403 unless the signer created the upload.

**Extensions:** creation, creation-with-upload, termination, concatenation

**Rate limits:** a resumable upload is held to the upload limits. Each address gets about 30 upload-class requests a minute in production: the creating POST and every PATCH count. HEADs and other requests are counted separately and do not use up that allowance. Chunk bytes count toward the upload bandwidth cap (500 MB a minute per address). tus-js-client does not retry a 429 by default, so an app adopting tus must use chunks of at least 5 MB: that is 20 PATCHes for a 100 MB file, the maximum upload size.

### WebSocket Notifications

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| GET | `/ws` | No | WebSocket (pubkey query param) |

**Event types:** upload_progress, upload_complete, upload_failed, transcode_progress, transcode_complete, quota_warning

### Batch Operations

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| POST | `/batch/upload` | Yes | Upload multiple files |
| POST | `/batch/download` | No | Download as archive |
| DELETE | `/batch` | Yes | Delete multiple |
| POST | `/batch/status` | No | Check multiple statuses |
| GET | `/batch/jobs/:job_id` | No | Get job status |

**Batch download:** no auth, since every blob is already public by hash through `GET /:hash`. Repeated hashes are fetched once; at most 100 distinct blobs and 500 MB of content per request (400 and 413 otherwise, checked before anything is sent); the archive is streamed, so there is no `Content-Length`, and a blob that fails mid-stream ends the archive truncated. It counts against the per-address download request limit, and its bytes are charged to the per-address download bandwidth budget; an address already over that budget gets 429 before the archive is built. A failure mid-stream aborts the connection, so a cut archive never arrives as a complete 200. Batch JSON bodies are capped at 1 MB (413), `/batch/status` takes at most 100 distinct hashes and reads metadata only, and batch downloads have their own pool: at most 8 at once per process and 2 per client address (503 with `Retry-After` beyond that). Uploads, deletes and status checks never wait on that pool. An aborted download is still charged for the bytes it sent.

**Limits:** 50 upload, 100 download/delete, 500MB total upload

### AI Content Moderation (Admin)

**Not in use:** no scanner is connected and the code switches it off, so nothing is scanned. `/.well-known/blossom` says `content_moderation: false`, the quarantine list stays empty, and a manual scan answers 404.

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| GET | `/admin/ai-moderation/stats` | Admin | Stats |
| GET | `/admin/ai-moderation/providers` | Admin | List providers |
| GET | `/admin/ai-moderation/quarantine` | Admin | List quarantined |
| POST | `/admin/ai-moderation/quarantine/:hash/review` | Admin | Approve/reject |
| POST | `/admin/ai-moderation/scan/:hash` | Admin | Manual scan |

**Providers:** HashBlocklistProvider, AWSRekognitionProvider (stub), GoogleVisionProvider (stub), CustomAPIProvider

**Actions:** allow, block, quarantine, flag

### Federation (Admin)

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| GET | `/admin/federation/status` | Admin | Status and config |
| GET | `/admin/federation/blobs` | Admin | List federated blobs |
| POST | `/admin/federation/blobs/:hash/mirror` | Admin | Trigger mirror |
| GET | `/admin/federation/servers` | Admin | List known servers |

**Nostr events:** kind 1063 (file metadata), kind 10063 (server list)

**Modes:** publish, subscribe, both

### Analytics Dashboard (Admin)

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| GET | `/admin/analytics` | Admin | Analytics dashboard page |
| GET | `/admin/api/analytics/overview` | Admin | Dashboard summary stats |
| GET | `/admin/api/analytics/storage` | Admin | Storage trends |
| GET | `/admin/api/analytics/activity` | Admin | Upload/download activity |
| GET | `/admin/api/analytics/users` | Admin | User growth and top users |
| GET | `/admin/api/analytics/content` | Admin | Content type breakdown |

**Query parameters for time-series endpoints:**

| Parameter | Type | Description |
|-----------|------|-------------|
| `start_time` | int64 | Unix timestamp (period start) |
| `end_time` | int64 | Unix timestamp (period end) |
| `bucket` | string | Time bucket: `hourly`, `daily`, `weekly`, `monthly` |
| `limit` | int | Max results for top-N queries (1-100) |

**Overview response fields:**
- `total_storage`, `total_blobs`, `total_users` - Current totals
- `storage_growth`, `blob_growth`, `user_growth` - Week-over-week % change
- `uploads_last_24h`, `bytes_in_last_24h`, `new_users_last_24h` - Recent activity

**Storage analytics:**
- `bytes_over_time`, `blobs_over_time` - Time series with cumulative values
- `deduplication_pct` - Percentage storage saved via deduplication

**Content analytics:**
- `by_mime_type` - Breakdown by MIME type (blob count, total size)
- `by_category` - Breakdown by category (image, video, audio, text, document, archive, other)
- `encryption_pct` - Percentage of blobs encrypted

### Blob Search (Admin)

Server-wide blob search for moderation/ops. Admin session required (this is
intentionally not a public endpoint — public content discovery is better served
by Nostr relay queries).

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| GET | `/admin/api/blobs/search` | Admin | Search all blobs by criteria |

**Query parameters:**

| Parameter | Type | Description |
|-----------|------|-------------|
| `type` | string | MIME type prefix (e.g. `image/`, `video/mp4`) |
| `pubkey` | string | Restrict to a single uploader (hex) |
| `since` / `until` | int64 | Created-time range (Unix timestamps) |
| `min_size` / `max_size` | int64 | Size bounds in bytes |
| `limit` | int | Page size (default 50, max 200) |
| `offset` | int | Pagination offset |
| `sort` | string | `desc` for newest-first (default ascending) |

Response: `{ "blobs": [...], "total": <int> }` (`total` is the full match count, ignoring pagination).

### Blob Delete (Admin)

Remove a blob on an operator's behalf, for test cleanup or an erasure request.
Admin session required.

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| DELETE | `/admin/api/blobs/:hash` | Admin | Delete a blob for every owner (dry run unless `?confirm=true`) |

- Without `?confirm=true` (exactly that value) nothing changes; the response lists the owners it would touch.
- With it, each owner's reference is deleted and the blob's size is taken off that owner's usage, the same accounting as an owner deleting it themselves. The blob row and stored object go when the last reference does.
- Unlike a report's `removed` action, the hash is **not** added to the removed-blobs list, so the same bytes can be uploaded again. Use the report action for content that must stay blocked.
- It does not remove a user's quota/usage row (on the platform backend that row lives in the shared `public.users` table, which blossom cannot write).

Response: `{ "hash", "size", "owners": [...], "removed": [...], "dry_run", "deleted" }`. `owners` is who held it when the call started; `removed` is whose reference this call deleted and refunded (an owner who deleted their own copy meanwhile is skipped, so a retry is safe). `deleted` is false if a concurrent upload re-referenced the blob. 400 for a malformed hash, 404 for an unknown one, 500 on a database error.

### List Endpoint Filters

`/list/:pubkey` query parameters:

| Parameter | Type | Description |
|-----------|------|-------------|
| `type` | string | MIME prefix (e.g., `image/`) |
| `since` | int64 | Unix timestamp (after) |
| `until` | int64 | Unix timestamp (before) |
| `limit` | int | Max results (1-1000) |
| `offset` | int | Pagination offset |
| `sort` | string | `desc` for newest first |

---

## Content Deduplication

Multiple users can reference the same blob without duplicate storage.

**How it works:**
1. User A uploads blob → stored with reference
2. User B uploads same hash → creates reference, no re-storage
3. Delete removes reference only; blob deleted when last reference removed

**Quota behavior:** Each user's quota counts their references, not actual storage.

---

## Hardware Transcoding

| Codec | Hardware Encoders | Software |
|-------|-------------------|----------|
| H.264 | h264_nvenc, h264_qsv, h264_vaapi | libx264 |
| HEVC | hevc_nvenc, hevc_qsv, hevc_vaapi | libx265 |
| AV1 | av1_nvenc (RTX 40+), av1_qsv (Arc/12th+), av1_vaapi | libsvtav1 |

**Requirements:**
- NVENC: GTX 600+ / Quadro K+
- NVENC AV1: RTX 4000+
- QSV: Intel 4th gen+ (AV1: 12th gen+)
- VAAPI: AMD/Intel Linux drivers

---

## Configuration

```yaml
database:
  driver: postgres
  postgres:
    host: postgres-rw.db.coldforge.xyz
    port: 5432
    user: cloistr_blossom
    password: ${DB_PASSWORD}
    database: cloistr_blossom

storage:
  backend: s3
  s3:
    endpoint: https://s3.coldforge.xyz
    bucket: coldforge-blossom
    region: us-east-1
    access_key: ${S3_ACCESS_KEY}
    secret_key: ${S3_SECRET_KEY}
    path_style: true

encryption:
  enabled: true
  master_key: ${ENCRYPTION_MASTER_KEY}

quota:
  enabled: true
  default_bytes: 1073741824  # 1 GB
  max_bytes: 107374182400    # 100 GB

cdn:
  enabled: true
  public_url: https://cdn.example.com
  presigned_urls: false
  presigned_expiry: 1h
  redirect: true

rate_limiting:
  enabled: true
  ip:
    download: { requests: 100, window: "1m" }
    upload: { requests: 10, window: "1m" }
  pubkey:
    download: { requests: 200, window: "1m" }
    upload: { requests: 30, window: "1m" }
  bandwidth:
    download_mb_per_minute: 100
    upload_mb_per_minute: 50

ipfs:
  enabled: true
  endpoint: https://api.pinata.cloud/psa
  bearer_token: ${IPFS_BEARER_TOKEN}
  gateway_url: https://gateway.pinata.cloud/ipfs/
  auto_pin: false

transcoding:
  work_dir: /tmp/blossom-transcode
  ffmpeg_path: ""
  hwaccel:
    type: auto  # none, nvenc, qsv, vaapi, auto
    codec: h264  # h264, hevc, av1
    device: /dev/dri/renderD128

ai_moderation:
  enabled: true
  scan_timeout: 30s
  max_file_size: 104857600
  scan_images: true
  scan_videos: true
  action_thresholds:
    csam: 0.001
    illegal: 0.5
    explicit_adult: 0.8
  providers:
    hash_blocklist:
      enabled: true
    custom_api:
      enabled: true
      endpoint: "https://my-ml-service.local/scan"

payment:
  enabled: true
  satoshis_per_byte: 0.000001  # 1 sat per MB
  min_payment_sats: 1
  free_bytes_limit: 104857600   # 100 MB free per user
  request_expiry_mins: 30
  lightning:
    enabled: true
    lnd_host: localhost
    rest_port: 8080
    tls_cert_path: /path/to/tls.cert
    macaroon_path: /path/to/invoice.macaroon
    invoice_memo: "Blossom Upload"
  cashu:
    enabled: true
    mint_urls:
      - "https://mint.minibits.cash/Bitcoin"

expiration:
  enabled: true          # Honor X-Expiration + run the cleanup worker
  cleanup_interval: 1h   # How often to scan for expired blobs
  batch_size: 1000       # Max blobs deleted per cleanup run
  grace_period: 0s       # Delay after expiry before deletion
```

The database password is taken exactly as given: write it without extra spaces, line breaks or escapes.

### Rotating the master key

Each server-encrypted blob has its own data key (DEK), stored in `blobs.encrypted_dek` wrapped under the master key. Rotating the master key rewraps those DEKs; the stored blob bytes are not touched.

**Guards.** The server refuses to start when `encryption.enabled` is true and `master_key` is empty (an unset `ENCRYPTION_MASTER_KEY` expands to empty), when a `previous_master_keys` entry is empty, when server-encrypted blobs exist and no key is configured, or when the configured keys open none of the 20 newest server-encrypted DEKs. A download of a blob this server cannot decrypt answers 500 `DOWNLOAD_FAILED`; it never serves the stored ciphertext. Nothing else hands out a server-encrypted blob's stored object either: CDN redirects serve such blobs directly instead, thumbnails decrypt first, and torrent, IPFS pinning and video transcoding refuse them (409).

**Procedure** (two replicas, no failed downloads at any point):

1. Generate the new key: `openssl rand -hex 32`. Leave the old key in `ENCRYPTION_MASTER_KEY`. Put the **new** key in `ENCRYPTION_MASTER_KEY_PREVIOUS` for this step only (the slot is decrypt-only, so this stages the new key for reading before any pod writes with it), and set `previous_master_keys: [${ENCRYPTION_MASTER_KEY_PREVIOUS}]` in the config. Roll out. Every pod can now read DEKs wrapped under either key, and still wraps new ones under the old key.
2. Swap the two secret values: new key in `ENCRYPTION_MASTER_KEY`, old key in `ENCRYPTION_MASTER_KEY_PREVIOUS`. Roll out. New uploads wrap under the new key, and pods still on step 1 can read them.
3. In a running pod, dry run, then apply, then dry run again:
   ```
   blossom-rewrap-keys            # counts each DEK and checks it opens; writes nothing
   blossom-rewrap-keys -apply     # rewraps DEKs still under the old key
   blossom-rewrap-keys            # expect 0 under a previous key, no FAILED lines
   ```
   It reads the pod's `config.yml`, takes no key on the command line and prints none, and exits 1 if any DEK opens with no configured key (listed as `FAILED`) or changed during the run (`CHANGED`, rerun to pick it up). Each new wrap is checked under the new key before it is written, and a rerun skips DEKs already under the new key.
4. Only after the last dry run in step 3 is clean (0 under a previous key, no `FAILED`, exit 0), archive the old key somewhere offline, then remove `ENCRYPTION_MASTER_KEY_PREVIOUS` and the `previous_master_keys` entry together and roll out. The startup check samples only the 20 newest DEKs, so it cannot tell you an older blob was missed: the dry run is the proof, and the archived key is the way back if it was wrong. `previous_master_keys` must not stay in the config with an empty value: an empty entry refuses to start.

Skipping step 1 also works, but while step 2 rolls out, pods still on the old key answer 500 for blobs uploaded to pods already on the new key.

**Keep the bucket private.** With encryption on, the storage object of a server-encrypted blob is its ciphertext, named by its hash. Blossom never hands those objects out (CDN redirects, presigned URLs and public URLs are skipped for such blobs), but a bucket that is publicly readable, or a `cdn.public_url` pointing straight at it, lets anyone fetch the ciphertext by hash. Keep the bucket private and do not point a CDN at it while encryption is on.

**Cached derivatives.** Resized variants and thumbnails of a server-encrypted image are plaintext, so they are never put in the shared cache; they are regenerated per request.

**Limit.** Rewrapping protects against someone who holds the old master key and reads the database after the rotation. Anyone who holds the old key and also copied `encrypted_dek` values from before the rotation can still unwrap those DEKs and decrypt those blobs; closing that needs the blobs re-encrypted under new DEKs, which this procedure does not do.

---

## Deployment

### ArgoCD GitOps

- **App:** `blossom-production` in argocd namespace
- **Source:** `overlays/production/blossom` in coldforge-config
- **Image updates:** Manual tag updates in kustomization.yaml

### Cloudflare Tunnel Routes

- files.cloistr.xyz → coldforge-blossom:80
- blossom.cloistr.xyz → coldforge-blossom:80

---

## Prometheus Metrics

`/metrics`, `/pins` and `/ws/status` are served on a port of their own (`internal_addr`, default 9090), never on the public one. Metrics carry counts and route names only: no report number, no key, no hash, no text from a request.

Logs are JSON lines cleaned by cloistr-common's `logsafe`: keys and hashes are cut to 8 characters, addresses
to their network, and names, paths, queries and tokens are never written. The access line (`"msg":"request"`)
has `status`, `method`, `route` (the pattern, such as `/:hash`), `client_net`, `size` and `latency`.

- `cloistr_blossom_requests_total{method,path,status}`
- `cloistr_blossom_uploads_total{status,encryption}`
- `cloistr_blossom_downloads_total{status}`
- `cloistr_blossom_storage_bytes`
- `cloistr_blossom_stored_blobs`
- `cloistr_blossom_active_users`
- `cloistr_blossom_errors_total{type}`
- `cloistr_blossom_reports_total{reason}`
- `cloistr_blossom_payment_requests_total{method}` - Payment requests by method (lightning, cashu)
- `cloistr_blossom_payments_verified_total{method}` - Verified payments by method
- `cloistr_blossom_payment_required_total` - 402 responses issued
- `cloistr_blossom_payment_sats_received_total` - Total satoshis received
- `cloistr_blossom_free_tier_uploads_total` - Uploads within free tier
- `cloistr_blossom_free_tier_bytes_used_total` - Bytes consumed from free tier

---

## Completed Features (History)

- BUD-10 Blossom URI Schema (2026-03-25)
- BUD-03 User Server List (2026-03-25)
- BUD-07 Payments - Lightning/Cashu (2026-03-25)
- Analytics Dashboard (2026-03-23)
- Federation - Nostr cross-server discovery (2026-03-07)
- E2E Encryption UI (2026-03-06)
- AI Content Moderation (2026-03-05)
- Batch Operations (2026-03-05)
- Chunked/Resumable Uploads (2026-03-01)
- WebSocket Notifications (2026-03-01)
- Blob Expiration (2026-03-01)
- Multi-region Replication (2026-03-01)
- AV1/HEVC Support (2026-02-23)
- BUD-09 Reporting (2026-02-23)
- Deduplication (2026-02-23)
- Torrent Seeds (2026-02-21)
- GPU Transcoding (2026-02-20)

---

**Last Updated:** 2026-03-30
