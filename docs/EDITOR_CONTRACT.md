# hdr.toys Remote Library HTTP API v1 Contract

`cloudedits` implements the **hdr.toys Remote Library HTTP API v1** with the `chrome-local-parity/1` profile.

## Headers Law

Every HTTP response (JSON, binary blobs, redirects, and errors) includes:

- `Cross-Origin-Resource-Policy: cross-origin`
- `X-Content-Type-Options: nosniff`
- `Vary: Origin`
- `Server-Timing: app;dur=<ms>`

Responses to a request whose `Origin` is allowed additionally include:

- `Access-Control-Allow-Origin: <that origin>` (never `*`, never an origin that is not on the allowlist)
- `Access-Control-Allow-Methods: GET, HEAD, POST, PUT, DELETE, OPTIONS`
- `Access-Control-Allow-Headers: Authorization, Content-Type, Range, If-Range, If-None-Match, Idempotency-Key, X-HDRT-Profile, X-HDRToys-Client, X-HDRToys-Image-Id, X-HDRToys-Render-Id, X-HDRToys-Variant-Id, X-HDRToys-Channel, X-HDRToys-Filename, X-HDRToys-Schema-Version`
- `Access-Control-Expose-Headers: Content-Disposition, Content-Range, Content-Length, ETag, X-Content-SHA256, X-HDRT-Source-Revision, X-HDRT-Tier-Source, X-HDRT-Aux-Channel, X-HDRT-Artifact, Server-Timing`
- `Access-Control-Allow-Private-Network: true` on a preflight that asks for it

## Origin Law

A server that authenticates by network position (loopback, tailnet identity) MUST NOT serve requests on behalf of arbitrary web pages: the browser attaches that position to every request, whichever page issued it.

1. A request carrying an `Origin` header that is not on the allowlist is refused with `403` `origin-not-allowed` before routing or authentication, for every method including `OPTIONS`. Omitting CORS headers is not sufficient: a `text/plain` `POST` needs no preflight.
2. The allowlist is the editor origin (`https://hdr.toys`), the server's own public URL, and any origin configured with `--allow-origin` (or `allowedOrigins` in `config.json`). `https://*.example.com` matches subdomains; `*` disables enforcement.
3. A loopback origin (`http://localhost:<port>`, `http://127.0.0.1:<port>`, `http://[::1]:<port>`) is allowed only when the request itself arrives directly over loopback.
4. Requests without an `Origin` header (non-browser clients, navigations, `<img>` loads) are not subject to the allowlist and receive no CORS headers.
5. Loopback trust requires a direct loopback connection whose `Host` header names the local machine (`localhost`, `*.localhost`, or a loopback IP) and which carries no `Forwarded` / `X-Forwarded-For` / `X-Forwarded-Host` / `X-Real-IP` header. DNS-rebound and reverse-proxied requests must present a bearer token.

## Original Blob Streaming Law (`?tier=original`)

Requests to `GET /assets/{id}/blob?tier=original` (and alias `GET /assets/{id}/file?tier=original`) MUST satisfy:

1. `Cache-Control: private, no-store` — prevents mobile/WebKit caches from retaining multi-hundred-megabyte RAW buffers.
2. `Content-Encoding: identity` — never gzip/br-compress original media bytes so byte ranges remain deterministic.
3. `Accept-Ranges: bytes` with full `206 Partial Content` and `If-Range` support.
4. Strong quoted `ETag: "<sourceRevision>"` matching `X-HDRT-Source-Revision: <sourceRevision>`.
5. Immediate read/stream cancellation when the client aborts (`r.Context().Done()`).

## Thumbnail Tier Priority (`?tier=t0|t1|t2|thumb|preview`)

1. If `.hdrtoys/<rel>.edit_thumbnail.jpg` exists, serve it verbatim with `X-HDRT-Tier-Source: edit-thumbnail` (preserving UltraHDR gain maps when present).
2. Otherwise serve cached thumbnail from app-data disk cache (`X-HDRT-Tier-Source: embedded` or `generated`).
3. Otherwise extract embedded JPEG preview from RAW/EXIF/TIFF/CR3/RAF (never full RAW decode) or generate a bounded raster downscale (<= 640 px long edge, JPEG q82).
4. Emit strong `ETag`, support `If-None-Match` -> `304 Not Modified`, and set `Cache-Control: private, max-age=3600, stale-while-revalidate=86400`.

## Auxiliary Channels (`/assets/{id}/aux/{channel}`)

Auxiliary channels store disposable, pre-transform derived image buffers alongside an asset's `.edits` sidecar so editors can reuse expensive computed maps (starting with `depth`) across reloads and devices. Servers advertise support with `caps.auxiliaryChannels: true` and `limits.maxAuxChannelBytes: 16777216` in `GET /capabilities`.

- **Channel names:** Strictly validated against `^[a-z][a-z0-9_-]{0,31}$` and an explicit recognized channel allowlist (`depth` -> `.depth.jpg` or `.depth.png`). Unknown, malformed, or traversal names are rejected with `400`.
- **Upload (`PUT`):** Capped at `limits.maxAuxChannelBytes` (16 MiB, `413` `payload-too-large` if exceeded), verified against the JPEG (`FF D8 FF`) or 8-byte PNG (`\x89PNG\r\n\x1a\n`) signature (`415` `unsupported-media-type` on mismatch), committed atomically to `<sidecarRoot>/<rel>.<channel>.jpg` (JPEG) or `<sidecarRoot>/<rel>.<channel>.png` (PNG), and removes any stale opposite-format sibling under the same asset-channel lock. Responds `200 OK` with `{ ok: true, assetId, channel, bytes, contentType: "image/jpeg" | "image/png", etag }`.
- **Fetch (`GET`):** Reads `<sidecarRoot>/<rel>.<channel>.{jpg,png}` first (preferring newest mtime when both exist), falling back to a read-only colocated `<photoFolder>/<rel>.<channel>.{jpg,png}`. Serves raw bytes with matching `Content-Type` (`image/jpeg` or `image/png`), strong quoted `ETag`, `Cache-Control: private, max-age=3600`, `X-HDRT-Aux-Channel: <channel>`, `If-None-Match` -> `304 Not Modified`, and `404` when absent.
- **Delete (`DELETE`):** Removes only disposable sidecars under `<sidecarRoot>/<rel>.<channel>.{jpg,png}` and returns `200 OK` `{ ok: true, assetId, channel, deleted }`. Original media and colocated files in the source folder are never modified or removed.

## Generalized Photo Artifacts (`/assets/{id}/artifacts/{artifact}`) & Content-Addressed `.cube` Blobs (`/blobs/cube/{sha256}`)

Servers advertise support via `caps.photoArtifacts` (`types: ["depth", "denoised", "edit_thumbnail", "mask"]`, `namedMasks: true`, `cubeBlobs: true`) and payload limits (`limits.maxArtifactBytes`, `limits.maxDenoisedArtifactBytes`, `limits.maxMaskArtifactBytes`, `limits.maxCubeBlobBytes`) in `GET /capabilities`.

- **Typed per-photo artifacts:** `depth` / `depth.png` / `depth.jpg`, `denoised` / `denoised.dng` / `denoised.exr`, `edit_thumbnail` / `edit_thumbnail.jpg`, and `mask` / `mask.{png,jpg}` / `mask.<id>[.{png,jpg}]` (`<id>` matching `^[a-z0-9][a-z0-9_-]{0,47}$`). `depth` and `edit_thumbnail` share the exact same on-disk files and locks as `/assets/{id}/aux/depth` and `/assets/{id}/edit-thumbnail` for 100% backward compatibility.
- **Content-addressed `.cube` LUT blobs:** Stored under `<sidecarRoot>/blobs/cube/<sha256>.cube` (`sha256` strictly `^[0-9a-f]{64}$`). `PUT /blobs/cube/{sha256}` verifies `.cube` syntax (`415` on invalid LUT) and exact SHA-256 digest match (`422` `checksum-mismatch`). `GET`/`HEAD` emit `Cache-Control: private, max-age=31536000, immutable` and `ETag: "sha256-<sha256>"`.
- **Originals are sacred:** Every write and delete operates strictly inside `<sidecarRoot>` via `os.Root`. Path traversal, symlink escapes, and unknown keys are rejected; source photo folders are never modified.

## Cloud Depth & Denoise Inference Jobs (`/inference/*`)

Servers advertise inference capability via `caps.inference` (`enabled`, `runner`, `gpu`, `tasks.depth`, `tasks.denoise`) in `GET /capabilities` after probing the configured external runner (`docs/INFERENCE_RUNNER.md`). Jobs reuse the same asynchronous lifecycle as server-side batch exports: `POST /inference/depth` or `POST /inference/denoise` (`202 Accepted`), poll `GET /inference/jobs/{jobId}`, stream SSE `GET /inference/jobs/{jobId}/events`, cancel `DELETE /inference/jobs/{jobId}`, and download committed artifacts via `GET /inference/jobs/{jobId}/items/{index}/result` or `/assets/{id}/artifacts/{artifactKey}`.

## Endpoints

| Method | Path | Auth | Permission | Purpose |
|---|---|---|---|---|
| `GET` | `/` | Public | — | `302` redirect to `https://hdr.toys/?gallery_api_url=<self>&gallery_name=<name>` (or JSON if `Accept: application/json`) |
| `GET` | `/open` | Public | — | `302` redirect to `https://hdr.toys/?gallery_api_url=<self>&image_id=<a>` |
| `GET` | `/h/{id}` | Public | — | `302` redirect to `https://hdr.toys/?gallery_api_url=<self>&handoff=<id>` |
| `GET` | `/capabilities` | Public | — | Advertise `protocol` (`hdrtoys-lp` v2), `profiles`, `caps`, `permissions`, `limits`, `library`, and `auth` (active access provider, see [AUTH.md](AUTH.md)) |
| `POST` | `/auth/session` | Session exchange | — | Exchange Tailnet WhoIs identity or bearer token (plus the access provider's challenge, e.g. `{"pin"}`) for a short-lived session bearer token |
| `GET` | `/assets/count` | Authenticated | `library:read` | Count matching assets (`{ total, count, exact }`) |
| `GET` | `/assets/range` | Authenticated | `library:read` | Offset/limit slice (`{ total, exact, offset, limit, assets[] }`, `limit <= 500`, `fields=grid|full`) |
| `GET` | `/assets` | Authenticated | `library:read` | Cursor-paginated list (`{ assets[], nextCursor, total }`, `limit <= 200`) |
| `GET` | `/assets/{id}` | Authenticated | `asset:read` | Full asset metadata (including `thumbnailUrl`, `rawUrl`, `recipeUrl`, `editedByHdrToys`, full `exif`) |
| `GET` | `/assets/{id}/blob` | Authenticated | `asset:read` | Asset bytes (`?tier=original|t0|t1|t2|thumb|preview`) |
| `GET` | `/assets/{id}/file` | Authenticated | `asset:read` | Alias for `/assets/{id}/blob` |
| `GET` | `/assets/{id}/recipe` | Authenticated | `asset:read` | Current working recipe envelope `{ assetId, recipe, hlc }` (`404` `not-found` when unedited) |
| `POST` | `/assets/{id}/rating` | Authenticated | `edits:write` | Write asset rating (`0`–`5`) durably as an HLC op |
| `GET` | `/assets/{id}/variants` | Authenticated | `asset:read` | Active immutable variants (`{ id, name, hlc, recipeUrl, recipe }`; pass `?includeTombstones=true` for deleted entries) |
| `GET` | `/assets/{id}/variants/{variantId}/recipe` | Authenticated | `asset:read` | Fetch one variant's recipe JSON |
| `POST` | `/ops` | Authenticated | `edits:write` | Canonical batch HLC mutation endpoint (accepts raw `[op, ...]` or `{ "ops": [...] }`; returns `{ durable, applied, duplicates, stale, receipts }`) |
| `GET` | `/changes` | Authenticated | `library:read` | Monotonic change feed `?since=<cursor>&limit=<n<=500>` -> `{ ops[], assets[], nextCursor, snapshotRequired? }` |
| `PUT` | `/assets/{id}/edit-thumbnail` | Authenticated | `media:write` | Persist edited JPEG preview (<= 4 MiB, `FF D8` verified) |
| `GET` | `/assets/{id}/aux/{channel}` | Authenticated | `asset:read` | Fetch auxiliary channel PNG sidecar (e.g. `depth`) with strong `ETag`, `If-None-Match` (`304`), and `X-HDRT-Aux-Channel` |
| `PUT` | `/assets/{id}/aux/{channel}` | Authenticated | `media:write` | Persist auxiliary channel PNG sidecar atomically (<= 16 MiB, PNG signature verified) |
| `DELETE` | `/assets/{id}/aux/{channel}` | Authenticated | `media:write` | Remove disposable auxiliary channel sidecar under `.hdrtoys/` (never touches original media) |
| `POST` | `/assets/{id}/renders` | Authenticated | `variants:write` | Idempotent rendered export upload (`Idempotency-Key` header or `renderId` query; owning variant from `variantId` query or `X-HDRToys-Variant-Id` header) |
| `GET` | `/assets/{id}/renders` | Authenticated | `asset:read` | List stored rendered exports for an asset |
| `DELETE` | `/assets/{id}/variants/{variantId}` | Authenticated | `variants:write` | Append a tombstone op for a variant |
| `POST` | `/handoff` | Authenticated | `handoff:create` | Create ephemeral 5-minute UI state handoff (`8`-char base62 ID) |
| `GET` | `/handoff/{id}` | Authenticated | `asset:read` | Fetch ephemeral UI state handoff payload |

## Filtering & Sorting Query Parameters

Supported on `/assets/count`, `/assets/range`, and `/assets`:

- `q`: case-insensitive substring match against filename, relative path, or keywords
- `rating`: exact integer rating (`0`–`5`)
- `rating_gte`: minimum integer rating (`0`–`5`)
- `flag`: `pick`, `reject`, `any` (any flagged), or `none`
- `label`: color label string (e.g. `red`, `yellow`, `green`, `blue`, `purple`), `any` (any labeled), or `none`
- `keyword`: repeatable (`&keyword=tokyo&keyword=night`), matched with logical AND
- `kind`: repeatable or comma-separated, matched with logical OR: `raw`, `image` / `photo` (every non-RAW asset), `ultrahdr` (assets with an UltraHDR gain map), or a file extension (`jpeg` covers `.jpg`/`.jpeg`, `tiff` covers `.tif`/`.tiff`, `heif` covers `.heic`/`.heif`/`.hif`)
- `folder`: folder ID or folder label filter
- `sort`: `captured`, `imported`, `edited`, `name`, `rating` (default `captured`); the single-token forms `<field>_asc` / `<field>_desc` (for example `name_asc`, `rating_desc`) are accepted as well
- `dir`: `asc` or `desc` (default `desc`; overrides a `sort` token suffix)
- `fields`: `grid` (compact) or `full`

## Change Feed (`GET /changes`)

- `since` is the opaque `nextCursor` of the previous page. Omit it to read from the oldest retained entry. Pass `since=head` to receive no entries and the current head as `nextCursor`: the starting point for a client that has just listed the assets and only needs what changes from now on.
- Each page carries the journal entries after the cursor (oldest first), the current summaries of the assets they touched, and the `nextCursor` to poll with next. An empty `ops` array means the client is caught up.
- An entry with `outcome: "applied"` is an op that `POST /ops` accepted. Apply it with the same last-writer-wins rule as a local edit.
- An entry with `outcome: "observed"` is not an op. The server noticed the asset change outside the op stream, and `field` says what changed:
  - `sidecar`: another program rewrote the asset's `.edits` state (a browser editor with direct access to the folder, a file sync, a hand edit, or a removed file). The entry's `hlc` is the newest HLC in the sidecar; fold it into the local clock so the next edit sorts after it. Take the asset's verdicts from `assets[]` and re-read its recipe and variants.
  - `editThumbnail`: the asset's edited preview was replaced. The asset's `thumbnailUrl` in `assets[]` has changed; show that one.
- `thumbnailUrl` carries a version (`v=`) that changes whenever the bytes it returns change, so a thumbnail may be cached for as long as its URL is in use.
- `snapshotRequired: true` means the cursor is not a position in this server's retained journal: the rebuildable index was re-created after the cursor was issued, or the entries after it were already removed. The client must re-run its initial sync (`GET /assets` or `/assets/range`) and continue polling from the returned `nextCursor`.
- The journal keeps its newest 20,000 entries. It is also what answers `duplicate` for a replayed `(device, hlc)`: an op replayed after its entry was removed is evaluated again and answered `stale` or `applied`.
- Assets added to or removed from a folder are not journaled. A client learns of them by listing.

## Batch Operations (`POST /ops`)

Request body:

```json
{
  "ops": [
    {
      "hlc": "019a2f0012ab-0001-devA",
      "device": "devA",
      "assetKey": "<assetId>",
      "field": "rating",
      "value": 5
    }
  ]
}
```

Response body:

```json
{
  "durable": true,
  "receipts": [
    {
      "device": "devA",
      "hlc": "019a2f0012ab-0001-devA",
      "status": "applied"
    }
  ]
}
```

`POST /ops` answers `200` with exactly one receipt per op, in request order. Only a body that is not a JSON op list (or exceeds the batch limit) fails the request as a whole; an op that cannot be applied gets its own `rejected` receipt and never blocks the ops around it.

A `503` with `Retry-After` means another process (for example a browser editor that has the same folder open through direct file access) kept rewriting a target sidecar for the whole attempt. Nothing was applied; keep the ops and send them again.

Limits: at most `limits.maxOpsBatch` ops and `limits.maxOpsBodyBytes` request-body bytes per call (both advertised by `GET /capabilities`). A request over either limit is rejected whole with `413` and error code `payload-too-large`; split the batch and retry.

Receipt `status` values:
- `applied`: accepted and written atomically to `.hdrtoys/<rel>.edits`.
- `duplicate`: `(device, hlc)` was already processed (`originalStatus` included).
- `stale`: an equal or newer HLC already won on disk. The op is journaled and will not apply on retry.
- `rejected`: not applied and not journaled; `reason` says why.
  - `asset-not-found`: `assetKey` (and the optional `file` hint) resolve to no indexed asset, or the hint matches more than one. The photo may have been removed, or a rescan may be in progress, so a later retry can succeed.
  - `invalid-op`: missing `device`/`field`/`assetKey`, a malformed `hlc`, or a value the field cannot hold. Retrying the same op cannot succeed.
  - `clock-skew`: the op's `hlc` is more than 24 hours ahead of the server's clock (see the drift bound in `docs/SIDECAR_FORMAT.md`). Retrying the same op cannot succeed until that time has passed, and it would then win against every edit made in between; the device has a wrong clock and must issue the edit again once it is corrected.

`durable: true` covers every op reported `applied`.

**A losing recipe is not snapshotted by `/ops`.** Op application is plain last-writer-wins, identical to the browser editor's: a `recipe` op that arrives `stale`, or that overwrites an older recipe, creates no "Merged edit" variant, because an op stream carries no signal that tells a concurrent edit from the next debounced save. Conflict rescue happens only when two *sidecar copies* of one asset are joined (see `docs/SIDECAR_FORMAT.md`). A client that receives `stale` for a recipe it wants to keep must save it as a variant itself.
