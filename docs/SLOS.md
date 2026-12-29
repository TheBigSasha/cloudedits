# Serving SLOs & Benchmarks

Every HTTP endpoint registered in `internal/api` carries a declarative `RouteSpec.SLOBudgetMs`
enforced by `internal/api/slo_audit_test.go`.

## Methodology: First-Principles I/O Bounds + Ratcheting

Each endpoint's SLO is derived in two steps:

1. **Physical I/O Model -> First-Principles Bound**: Derived strictly from the minimum I/O and CPU
   work the operation actually needs on a local NVMe/SSD host (zero-I/O memory lookup, single
   indexed SQLite page read, bounded covering-index scan, atomic temp-file + `fsync` + rename,
   SQLite WAL commit, cryptographic KDF, or direct file streaming).
2. **Performance Ratchet**: `Effective Ratcheted SLO = min(First-Principles Bound, Ratcheted Measured p95)`.
   Whenever measured current p95 beats the theoretical first-principles bound, the SLO ratchets
   down to lock in actual observed performance (retaining tight jitter headroom for local NVMe
   `fsync` and GC variance).

`TestEveryEndpointSLODocumentedAndWithinBudget` fails the build if:
- Any route in `srv.Routes()` is missing from the tables below or its `SLOBudgetMs` disagrees with
  the **Effective Ratcheted SLO** column.
- Any route's `SLOBudgetMs` exceeds its **First-Principles Bound**.
- Any route's live measured p95 on a seeded 250-asset EXIF library exceeds `SLOBudgetMs`.

## Core API Endpoints (60 Routes)

| Endpoint | Physical I/O Model | First-Principles Bound | Measured Current p95 | Effective Ratcheted SLO |
|---|---|---|---|---|
| `GET /` | In-memory struct / 302 URL format; zero disk I/O | 2 ms | 0.01 ms | **2 ms** |
| `GET /open` | In-memory 302 redirect URL build; zero disk I/O | 2 ms | 0.01 ms | **2 ms** |
| `GET /h/{id}` | In-memory 302 redirect URL build; zero disk I/O | 2 ms | 0.01 ms | **2 ms** |
| `GET /capabilities` | In-memory struct + RLock snapshot; zero disk I/O | 3 ms | 0.21 ms | **2 ms** |
| `POST /auth/session` | Scrypt/PIN KDF verification + in-memory session mint | 50 ms | 11.67 ms | **30 ms** |
| `GET /assets/count` | Single covering/composite SQLite `COUNT(*)` index scan | 8 ms | 0.20 ms | **3 ms** |
| `GET /assets/facets` | 6 covering EXIF index `SELECT DISTINCT` scans + count | 10 ms | 0.33 ms | **4 ms** |
| `GET /assets/range` | Composite/EXIF index walk (limit 200, `fields=grid`, zero `exif_json` unmarshal) + batched keyword/thumb stamps | 20 ms | 3.29 ms | **12 ms** |
| `GET /assets` | Cursor-paginated index walk (limit 100, thin/grid projection) | 15 ms | 1.92 ms | **8 ms** |
| `GET /assets/{id}` | Single SQLite PK lookup + 2 tiny PK joins + `exif_json` decode | 5 ms | 0.09 ms | **3 ms** |
| `GET /assets/{id}/blob` | Warm tier: SQLite PK lookup + `stat` + disk cache read (`ETag`/`304`); cold bounds below | 10 ms | 0.15 ms | **4 ms** |
| `GET /assets/{id}/file` | Original TTFB: SQLite PK lookup + `open` + `http.ServeContent` (`206` Range) | 10 ms | 0.28 ms | **4 ms** |
| `GET /assets/{id}/recipe` | SQLite PK lookup + single `.edits` sidecar read (~4 KiB) | 8 ms | 0.36 ms | **4 ms** |
| `POST /assets/{id}/rating` | Per-asset lock + atomic `.edits` temp/fsync/rename + SQLite WAL tx | 35 ms | 11.75 ms | **30 ms** |
| `GET /assets/{id}/variants` | SQLite PK lookup + single `.edits` sidecar read (~4 KiB) | 8 ms | 0.32 ms | **4 ms** |
| `GET /assets/{id}/variants/{variantId}/recipe` | SQLite PK lookup + single `.edits` sidecar read (~4 KiB) | 8 ms | 0.33 ms | **4 ms** |
| `DELETE /assets/{id}/variants/{variantId}` | Per-asset lock + atomic `.edits` temp/fsync/rename + SQLite WAL tx | 35 ms | 18.33 ms | **30 ms** |
| `PUT /assets/{id}/edit-thumbnail` | SQLite PK lookup + bounded JPEG write (<= 4 MiB) + atomic rename + feed stamp update | 25 ms | 0.70 ms | **10 ms** |
| `GET /assets/{id}/aux/{channel}` | SQLite PK lookup + single auxiliary sidecar file read + ETag | 10 ms | 0.15 ms | **4 ms** |
| `PUT /assets/{id}/aux/{channel}` | SQLite PK lookup + magic sniff + atomic temp/fsync/rename (<= 16 MiB) | 40 ms | 11.50 ms | **30 ms** |
| `DELETE /assets/{id}/aux/{channel}` | SQLite PK lookup + per-channel lock + `unlink` + dir sync | 25 ms | 9.16 ms | **20 ms** |
| `GET /assets/{id}/artifacts` | SQLite PK lookup + asset sidecar dir `readdir` + small artifact header check | 12 ms | 0.50 ms | **6 ms** |
| `HEAD /assets/{id}/artifacts/{artifact}` | SQLite PK lookup + `os.Root` stat + magic check + ETag | 10 ms | 0.20 ms | **4 ms** |
| `GET /assets/{id}/artifacts/{artifact}` | SQLite PK lookup + `os.Root` open + `http.ServeContent` (Range/ETag) | 10 ms | 0.25 ms | **4 ms** |
| `PUT /assets/{id}/artifacts/{artifact}` | SQLite PK lookup + streaming magic check + atomic temp/fsync/rename | 40 ms | 11.50 ms | **30 ms** |
| `DELETE /assets/{id}/artifacts/{artifact}` | SQLite PK lookup + per-artifact lock + `unlink` + dir sync | 25 ms | 9.16 ms | **20 ms** |
| `POST /assets/{id}/renders` | SQLite PK lookup + atomic render file write/fsync + sidecar manifest update | 50 ms | 15.58 ms | **35 ms** |
| `GET /assets/{id}/renders` | SQLite PK lookup + renders directory `readdir` + metadata read | 10 ms | 0.47 ms | **5 ms** |
| `POST /ops` | Coalesced per-asset atomic `.edits` temp/fsync/rename + single SQLite WAL tx | 40 ms | 20.36 ms | **35 ms** |
| `GET /changes` | Indexed `ops_log` range scan (`seq > ?`) + batched changed-asset PK lookup | 15 ms | 1.63 ms | **8 ms** |
| `POST /handoff` | In-memory map insert + random token mint; zero disk I/O | 2 ms | 0.01 ms | **2 ms** |
| `GET /handoff/{id}` | In-memory map lookup + TTL check; zero disk I/O | 2 ms | 0.00 ms | **2 ms** |
| `POST /imports` | In-memory session allocation + SQLite `content_hash` dedup lookup | 10 ms | 0.03 ms | **4 ms** |
| `GET /imports/{importId}` | In-memory session snapshot under RLock; zero disk I/O | 2 ms | 0.02 ms | **2 ms** |
| `PUT /imports/{importId}/items/{clientId}` | Streaming SHA-256 + atomic temp/fsync/rename + header-only EXIF probe + SQLite insert + journal | 60 ms | 22.94 ms | **45 ms** |
| `PUT /imports/{importId}/items/{clientId}/recipe` | In-memory provisional recipe bind (or atomic sidecar write once committed) | 10 ms | 0.09 ms | **4 ms** |
| `POST /exports/batch` | Asset PK lookup + JSON job manifest write + SQLite WAL persist + async worker spawn | 20 ms | 1.90 ms | **10 ms** |
| `GET /exports` | In-memory snapshot (or indexed SQLite `idx_export_items_asset_created` lookup when `?assetId=` is set) | 5 ms | 0.19 ms | **2 ms** |
| `GET /exports/{jobId}` | In-memory job state snapshot under RLock; zero disk I/O | 2 ms | 0.01 ms | **2 ms** |
| `DELETE /exports/{jobId}` | In-memory cancel signal + state update; zero disk I/O | 5 ms | 0.02 ms | **3 ms** |
| `GET /exports/{jobId}/events` | SSE initial snapshot flush (TTFB); zero disk I/O | 5 ms | 0.16 ms | **3 ms** |
| `GET /exports/{jobId}/items/{index}/file` | Direct `http.ServeContent` streaming of completed export file (TTFB) | 10 ms | 0.05 ms | **4 ms** |
| `GET /exports/{jobId}/archive` | Streaming ZIP archive writer over completed export files (TTFB / small batch) | 30 ms | 0.05 ms | **8 ms** |
| `GET /presets` | Presets directory `readdir` + small JSON preset reads | 10 ms | 0.17 ms | **4 ms** |
| `GET /presets/{presetId}` | Single small JSON preset file read + ETag | 6 ms | 0.04 ms | **3 ms** |
| `PUT /presets/{presetId}` | Atomic preset JSON temp/fsync/rename + SQLite library change-feed journal | 35 ms | 11.63 ms | **30 ms** |
| `DELETE /presets/{presetId}` | Preset file `unlink` + SQLite library change-feed journal | 25 ms | 5.82 ms | **20 ms** |
| `GET /blobs/cube` | Content-addressed `.cube` directory `readdir` + stat | 10 ms | 0.18 ms | **4 ms** |
| `POST /blobs/cube` | Streaming SHA-256 + `.cube` syntax check + atomic temp/fsync/rename | 40 ms | 10.50 ms | **30 ms** |
| `HEAD /blobs/cube/{sha256}` | Single `os.Root` `.cube` read/verify + immutable ETag | 10 ms | 0.12 ms | **4 ms** |
| `GET /blobs/cube/{sha256}` | Single `os.Root` `.cube` read/verify + immutable ETag | 10 ms | 0.15 ms | **4 ms** |
| `PUT /blobs/cube/{sha256}` | Digest check + `.cube` syntax check + atomic temp/fsync/rename | 40 ms | 10.50 ms | **30 ms** |
| `DELETE /blobs/cube/{sha256}` | Single `os.Root` `.cube` `unlink` + dir sync | 25 ms | 6.00 ms | **20 ms** |
| `POST /inference/depth` | Asset PK lookup + JSON job manifest write + SQLite WAL persist + async worker spawn | 20 ms | 2.00 ms | **10 ms** |
| `POST /inference/denoise` | Asset PK lookup + JSON job manifest write + SQLite WAL persist + async worker spawn | 20 ms | 2.00 ms | **10 ms** |
| `GET /inference/jobs` | In-memory snapshot (or indexed SQLite lookup when `?assetId=` is set) | 6 ms | 0.20 ms | **3 ms** |
| `GET /inference/jobs/{jobId}` | In-memory job state snapshot under lock; zero disk I/O | 2 ms | 0.02 ms | **2 ms** |
| `DELETE /inference/jobs/{jobId}` | In-memory cancel signal + state update; zero disk I/O | 5 ms | 0.03 ms | **3 ms** |
| `GET /inference/jobs/{jobId}/events` | SSE initial snapshot flush (TTFB); zero disk I/O | 5 ms | 0.15 ms | **3 ms** |
| `GET /inference/jobs/{jobId}/items/{index}/result` | Direct `http.ServeContent` streaming of committed photo artifact (TTFB) | 10 ms | 0.25 ms | **4 ms** |
| `POST /combine` | Asset PK lookups + JSON combine manifest write + async runner spawn | 20 ms | 2.00 ms | **10 ms** |
| `GET /combine/{jobId}` | In-memory combine job state snapshot under lock; zero disk I/O | 2 ms | 0.02 ms | **2 ms** |
| `DELETE /combine/{jobId}` | In-memory combine cancel signal + state update; zero disk I/O | 5 ms | 0.03 ms | **3 ms** |
| `GET /combine/{jobId}/events` | SSE initial snapshot flush (TTFB); zero disk I/O | 5 ms | 0.15 ms | **3 ms** |
| `GET /combine/{jobId}/result` | Direct `http.ServeContent` streaming of completed combine EXR (TTFB) | 10 ms | 0.15 ms | **4 ms** |
| `GET /combine/{jobId}/depth` | Direct `http.ServeContent` streaming of completed combine depth EXR (TTFB) | 10 ms | 0.15 ms | **4 ms** |

## Dev-Only Test Endpoints (`-tags dev_apis`, Loopback Only)

| Endpoint | Physical I/O Model | First-Principles Bound | Measured Current p95 | Effective Ratcheted SLO |
|---|---|---|---|---|
| `POST /__dev/fault` | In-memory `sync.Map` store; zero disk I/O | 2 ms | 0.01 ms | **2 ms** |
| `GET /__dev/stats` | `runtime.ReadMemStats` + `/dev/fd` count + SQLite `COUNT(*)` | 5 ms | 0.15 ms | **3 ms** |
| `POST /__dev/reset` | Scratch sidecar wipe + cache clear + SQLite truncate + full 250-asset header rescan | 200 ms | 79.51 ms | **150 ms** |

## Cold Thumbnail & Startup Budgets

| Operation | p50 Target | p95 Budget | p99 Target | Implementation Guarantee |
|---|---|---|---|---|
| `GET /assets/{id}/blob?tier=t1` (cold RAW) | <= 45 ms | **<= 120 ms** | <= 200 ms | Embedded JPEG offset scan (TIFF/EXIF/CR3/RAF); never full RAW decode |
| `GET /assets/{id}/blob?tier=t1` (cold raster) | <= 80 ms | **<= 250 ms** | <= 400 ms | Bounded worker pool (`min(3, NumCPU)`) + decode memory gate |
| Startup -> `/capabilities` ready | <= 150 ms | **<= 500 ms** | <= 1000 ms | Serves immediately from persisted SQLite index; incremental rescan & EXIF backfill run in background |

## Resource & Overload Budgets

- **Peak RSS:** <= 256 MiB under 3 concurrent browser clients inside a 512 MiB Docker container.
- **Backpressure:** Thumbnail generation and heavy streaming use bounded concurrency semaphores. Saturation returns fast `429 Too Many Requests` with `Retry-After` rather than queuing unbounded goroutines or hanging sockets.
- **Client abort cancellation:** Aborting an original blob download cancels reading immediately so open file descriptors and active stream counts return to `0` within milliseconds.

## Reproducible Benchmarks & SLO Verification

```bash
# Enforce exact ratcheted SLOs across all core and dev routes:
go test -count=1 -v -run TestEveryEndpointSLODocumentedAndWithinBudget ./internal/api
go test -count=1 -tags dev_apis -v -run TestEveryEndpointSLODocumentedAndWithinBudget ./internal/api

# Microbenchmarks:
go test -bench=. -benchmem ./internal/hlc ./internal/sidecar ./internal/index ./internal/thumb
```

Every HTTP response emits `Server-Timing: app;dur=<ms>` so clients and load harnesses can inspect server-side latency directly against each route's `SLOBudgetMs`.
