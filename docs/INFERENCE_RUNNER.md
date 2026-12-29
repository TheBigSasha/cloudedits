# External Cloud Inference Runner Contract

`cloudedits` delegates asynchronous cloud depth and neural denoise inference jobs (`POST /inference/depth`, `POST /inference/denoise`) to an operator-configured external CLI command (`inferenceCommand` in `config.json`, `--inference-command`, or `CLOUDEDITS_INFERENCE_COMMAND`). Alternatively, a unified `exportCommand` may advertise an `"inference"` block in its `--probe` JSON output.

## 1. Capability Probe

`cloudedits` invokes:

```
<inferenceCommand...> --probe
```

With a 10-second timeout. Exit code `0` with one JSON object on stdout:

```json
{
  "available": true,
  "gpu": {
    "available": true,
    "adapter": "Apple M3 Max",
    "backend": "metal"
  },
  "tasks": {
    "depth": {
      "available": true,
      "models": ["depth-anything-v2-small", "depth-anything-v2-large"],
      "defaultModel": "depth-anything-v2-small",
      "outputFormats": ["png", "jpg"],
      "defaultFormat": "png"
    },
    "denoise": {
      "available": false,
      "reason": "weights-missing",
      "message": "denoise model weights are not installed",
      "models": [],
      "outputFormats": []
    }
  }
}
```

- Hosts without a GPU or without model weights for a task MUST report `"available": false` with a clear `reason` (such as `"weights-missing"` or `"gpu-unavailable"`). `cloudedits` surfaces this accurately in `GET /capabilities` under `caps.inference` and rejects job submission for unavailable tasks with `409 Conflict` rather than crashing or fabricating fake outputs.
- Supported output formats are strictly filtered to `png`/`jpg` for `depth` and `exr`/`dng` for `denoise`.

## 2. Inference Job Execution

`cloudedits` creates a private per-job staging directory inside `<sidecarRoot>/.tmp/inference/<jobId>/`, writes `.manifest.json`, and invokes:

```
<inferenceCommand...> --job <abs-path-to-manifest.json>
```

### Manifest Schema (`version: 1`)

```json
{
  "version": 1,
  "jobId": "inf_...",
  "task": "depth",
  "stagingDir": "/abs/path/.hdrtoys/.tmp/inference/inf_...",
  "assets": [
    {
      "index": 0,
      "id": "<assetId>",
      "inputPath": "/abs/path/to/original.arw",
      "outputPath": "/abs/path/.hdrtoys/.tmp/inference/inf_.../item-0.depth.png",
      "artifactKey": "depth.png",
      "sourceRevision": "a1b2c3d4e5f60718293a4b5c",
      "sourceWidth": 6000,
      "sourceHeight": 4000
    }
  ],
  "options": {
    "model": "depth-anything-v2-small",
    "format": "png",
    "maxEdge": 1024
  }
}
```

- Original source media at `inputPath` is strictly read-only.
- The runner writes each result atomically to `outputPath` inside `stagingDir` and emits NDJSON progress events on stdout using the exact same protocol as `docs/EXPORT_RUNNER.md`:
  - `{"event":"item_done","index":0}` — `cloudedits` verifies `outputPath` is a non-empty regular file within the artifact size limit with valid format magic bytes (`PNG`/`JPEG` for depth, `EXR`/`TIFF-DNG` for denoise), confirms the source photo's live revision still matches `sourceRevision`, and for `denoise` verifies the EXR/DNG header dimensions match the full-size source image (rejecting downscaled or header-less outputs; `options.maxEdge` is rejected with `422` for denoise jobs), then commits it atomically with its `.meta.json` revision record into `<sidecarRoot>/<rel>.<artifactKey>`. Invalid, stale, downscaled, or missing outputs mark the item `failed` without writing corrupt data.
  - `{"event":"item_failed","index":1,"error":"out of memory"}` — marks the item failed without aborting remaining items.
  - `{"event":"progress"}` — optional heartbeat forwarded to SSE subscribers.
  - `{"event":"finished"}` — job complete.
- Cancellation sends `SIGTERM` followed by `SIGKILL` after 5 seconds. The staging directory is removed once the job reaches a terminal state.

## 3. Local Model Directory & Hardware-Aware Defaults

Local weights for `depth` and `denoise` are completely optional and stored under `<modelsDir>/<task>/<modelId>/` (default `<dataDir>/models/<task>/<modelId>/`), alongside a `.model.json` metadata record containing the verified SHA-256 digest and byte size.

`cloudedits models recommend` (and the optional card in the loopback setup wizard) probes available GPU memory with bounded timeouts and picks a default tier:

| Hardware | Tier | Depth | Denoise |
| --- | --- | --- | --- |
| `>= 12 GB` VRAM or `>= 24 GB` Apple unified RAM | `large` | `depth-anything-v2-large` | `drunet-gat-large` |
| `>= 6 GB` VRAM or `>= 16 GB` Apple unified RAM | `standard` | `depth-anything-v2-base` | `drunet-gat-base` |
| `< 6 GB` VRAM or unknown | `compact` | `depth-anything-v2-small` | `drunet-gat-small` |

Selections are stored in an optional, backwards-compatible `models` block in `config.json`:

```json
{
  "models": {
    "modelsDir": "",
    "tasks": {
      "depth": { "model": "depth-anything-v2-base", "backend": "local" },
      "denoise": { "model": "drunet-gat-base", "backend": "local" }
    }
  }
}
```

- A request's explicit model takes precedence. Otherwise the server uses the configured selection if the runner advertises it, then the runner's supported default. Without a valid default, depth prefers `depth-anything-v2-small` when available. Other tasks fall back to the first advertised model. A saved selection alone never enables an unavailable task.
- `GET /capabilities` surfaces `selectedModel`, `backend`, and `installedModels` inside `caps.inference.tasks.{depth,denoise}` without exposing any local filesystem paths.
- Upstream download URLs and SHA-256 checksums are intentionally unpinned in this build. Attempting to install without a pinned source returns `download-not-configured` rather than skipping verification. Operators can install verified weights from a local pinned manifest via `cloudedits models install --manifest manifest.json <id...>`.

### Extending the `tasks` / `backend` Seam

The `models.tasks.<task>.{model, backend}` configuration shape is designed to grow cleanly when future tasks (such as infill or diffusion) or additional backends (such as ComfyUI or remote API providers) are implemented, without requiring breaking changes to `config.json` or `GET /capabilities`.
