# Agent & Contributor Guide

This repository contains `cloudedits`, a standalone MIT-licensed Go server implementing the public **hdr.toys Remote Library HTTP API v1** and the canonical **`.hdrtoys/<rel-posix-path>.edits`** sidecar format.

## Non-Negotiable Public Repository Boundary

1. **Contract-only scope:** This repository is public and MIT-licensed. Document and implement only the public Remote Library HTTP API v1, the `.hdrtoys/` + `.edits` sidecar format, OpenAPI 3.1 contract, public SLOs, generic `//go:build dev_apis` test helpers, and standard browser/HTTP/storage engineering rules.
2. **No private internal references:** Never commit internal editor repository names, private paths, private issue numbers, private commit SHAs, or private test harness names.
3. **No dev logs:** Never create a `dev_logs/` directory or `dev-log` markdown files in this repository. Keep notes in PR descriptions, commit messages, or design docs under `docs/`.
4. **Automated gate:** Run `./scripts/check-public-boundary.sh` before every commit. CI enforces it on every push and pull request.
5. **Permissive dependencies only:** Only MIT, BSD, ISC, or Apache-2.0 Go modules may be added to `go.mod`. Never add GPL/AGPL dependencies.

## Engineering Invariants

- **Source folders are strictly read-only.** Never modify, rename, or remove original media files. Sidecars write only under `<folder>/.hdrtoys/` (or `--sidecar-dir` when configured).
- **Atomic durable sidecars.** Every `.edits` write acquires a per-asset lock, reads and merges disk state first, writes to `<sidecarRoot>/.tmp/<uuid>`, calls `fsync`, closes, atomically renames into place, and `fsync`s the target directory. A response may say `durable: true` only after all of that. Another process may write the same file, so the rename happens only while the sidecar still holds the bytes that were read; otherwise the read-merge-write restarts. `CLOUDEDITS_FSYNC=0` is an explicit operator opt-out, never the default.
- **Canonical `.edits` serialization.** Emit exactly the bytes `JSON.stringify(value, null, 2) + "\n"` produces for a recursively key-sorted object: array-index keys first in numeric order, then UTF-16 code-unit order, `hdrt` ahead of every non-index top-level key, `variants` sorted by `id`, JSON.stringify string escaping and number formatting (`internal/jsjson`). Preserve unknown top-level and nested fields. `testdata/reference_vectors/` is the byte-identity gate against the browser editor; never edit a vector to make a test pass.
- **Numeric HLC comparison.** Parse `<unixMillis-hex>-<counter-hex>-<deviceId>` (splitting on the first two `-` only) and compare numerically on `(millis, counter)` before `deviceId` (UTF-16 code-unit order). Never use raw string comparison on HLC values.
- **Fail-closed `RouteSpec` registry.** Every HTTP endpoint must register through `internal/api/routespec.go` with explicit `AuthPolicy`, `Permission` (when `Authenticated`), `ResourceScope`, and `SLOBudgetMs`.
- **Compile-time dev API isolation.** All `/__dev/*` handlers live strictly behind `//go:build dev_apis`. Default release builds compile only a zero-symbol stub (`dev_stub.go`).

## Guiding First-Time Users Through Setup (GUI & CLI Parity)

When helping a user set up `cloudedits` via CLI, walk them through the same 5 steps as the Setup GUI:
1. **Pick photo folder(s)** to share (originals stay strictly read-only; edits save in `.hdrtoys/`).
2. **Connect to Tailscale with a one-time auth key** (`https://login.tailscale.com/admin/settings/keys`, leave Ephemeral off, enable Pre-approved if device approval is on). Explain Tailscale in one sentence: *"Tailscale creates a private, encrypted network between your own devices — your photos stream directly from this computer to your phone without going through a cloud server."* Share the intro video (`https://www.youtube.com/watch?v=TvB6HBcyKU4`) and official Tailscale docs (`https://tailscale.com/kb/1017/install`) for users who want to learn more.
2.5. **Enable MagicDNS & HTTPS Certificates** (`https://login.tailscale.com/admin/dns`) if not yet enabled, and explain why: it provides a clean `https://library.<tailnet>.ts.net` URL with automatic trusted TLS required by mobile browsers for `hdr.toys`.
3. **Connect client devices to the same tailnet** — remind the user to sign in to Tailscale (same account) on their phone/tablet/computer:
   - iOS: `https://apps.apple.com/app/tailscale/id1470499037`
   - Android: `https://play.google.com/store/apps/details?id=com.tailscale.ipn`
   - Mac / Windows / Linux: `https://tailscale.com/download`
4. **Start the server** (`cloudedits setup --install-service` or `cloudedits serve --tsnet`), and monitor indexing progress via `cloudedits doctor --json` / `cloudedits qr`.

## Verification Commands

```bash
./scripts/check-public-boundary.sh
go vet ./...
go vet -tags dev_apis ./...
go test -race -count=1 ./...
go test -race -count=1 -tags dev_apis ./...
golangci-lint run
```

To verify zero dev symbols in a release binary (`go tool nm` reports nothing for a `-s -w` stripped binary, so use the script, which also scans embedded strings):

```bash
go build -trimpath -ldflags="-s -w" -o /tmp/cloudedits-release ./cmd/cloudedits
./packaging/scripts/check-release-symbols.sh /tmp/cloudedits-release
rm -f /tmp/cloudedits-release
```
