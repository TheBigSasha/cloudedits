# External Batch Export Runner Contract

`cloudedits` delegates server-side batch exports (`POST /exports/batch`) to an operator-configured external CLI command (`exportCommand` in `config.json`, `--export-command`, or `CLOUDEDITS_EXPORT_COMMAND`).

## 1. Capability Probe

`cloudedits` invokes:

```
<exportCommand...> --probe
```

With a 10-second timeout. Exit code `0` with one JSON object on stdout:

```json
{
  "available": true,
  "adapter": "Apple M3 Max",
  "backend": "metal",
  "formats": ["jpeg", "png", "webp", "avif"]
}
```

- `available`: whether GPU acceleration is available on the host.
- `adapter` / `backend`: optional display strings surfaced under `caps.serverExport.gpu`.
- `formats`: non-empty list of supported output format identifiers.

A non-zero exit code, invalid JSON, or an empty `formats` list disables `caps.serverExport` with `reason: "probe-failed"`.

## 2. Batch Export Execution

`cloudedits` prepares a per-job directory under `exportDir` (default `<first-folder>/.hdrtoys/exports/<jobId>/`), writes each item's resolved recipe (if any) to `<jobDir>/.recipes/item-<index>.json`, writes `<jobDir>/.manifest.json`, and invokes:

```
<exportCommand...> --job <abs-path-to-manifest.json>
```

### Manifest Schema (`version: 1`)

```json
{
  "version": 1,
  "jobId": "exp_...",
  "exportDir": "/abs/path/to/exports/exp_...",
  "assets": [
    {
      "index": 0,
      "id": "<assetId>",
      "inputPath": "/abs/path/to/original.arw",
      "recipePath": "/abs/path/to/exports/exp_.../.recipes/item-0.json",
      "variantId": "vc-optional",
      "outputName": "DSC0100.jpg"
    }
  ],
  "options": {
    "format": "jpeg",
    "quality": 92,
    "maxEdge": 4096,
    "hdr": "gainmap"
  }
}
```

The runner writes each output atomically (temp file + rename) to `<exportDir>/<outputName>`.

### Stdout Progress Protocol (NDJSON)

One JSON object per line on stdout:

- `{"event":"item_done","index":0}` — server stats `<exportDir>/<outputName>` to compute verified `bytesWritten` and throughput.
- `{"event":"item_failed","index":1,"error":"decode failed"}` — marks item failed without aborting the rest of the batch.
- `{"event":"progress"}` — optional heartbeat forwarded to SSE subscribers.
- `{"event":"finished"}` — batch complete.

Any item still incomplete when the process exits is marked `failed`. Cancellation sends `SIGTERM` followed by `SIGKILL` after 5 seconds.
