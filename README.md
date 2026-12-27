# ferix-cache

## What it does

Ferix is a shared download cache for your Nix devices. Point each device at
Ferix as a substituter. When a device needs a package, Ferix serves it from its
own disk if it has it. If it does not, Ferix fetches it from an upstream cache
(by default, `cache.nixos.org`), saves a copy, and returns it to the device.
The next device asking for the same package can get it directly from Ferix.

Ferix does not build packages. If no cache has the package, the device builds
it locally. The optional Nix post-build hook can then upload that result to
Ferix, so other devices can reuse it. In short: devices build missing packages
for themselves, and Ferix shares the results and keeps copies for later.

```mermaid
flowchart LR
  D[User device: Nix] -->|1. request narinfo / NAR| F[Ferix cache]
  F -->|2a. cache hit| D
  F -->|2b. miss| U[Configured upstream caches]
  U -->|3. object| F
  F -->|4. cache and return| D
  D -->|5. if unavailable: build locally| B[Local build]
  B -->|6. post-build hook exports outputs| H[Temporary local binary cache]
  H -->|7. authenticated PUT| F
  F -->|8. store uploaded narinfo / NAR| L[(Ferix disk cache)]
```

## Run

```sh
FERIX_UPSTREAMS=https://cache.nixos.org,https://nix-community.cachix.org \
FERIX_CACHE_DIR=/var/cache/ferix-cache \
FERIX_ADDR=:8080 \
go run .
```

Add `http://<server>:8080` to clients' `substituters` in `nix.conf` or pass it
with `--option substituters http://<server>:8080`.

Configuration uses `FERIX_ADDR` (default `:8080`), `FERIX_CACHE_DIR` (default
`./cache`), and comma-separated `FERIX_UPSTREAMS` (default
`https://cache.nixos.org`). Keep this service
behind TLS and access controls when exposed beyond a trusted network.

## Publishing device builds

Nix can run a `post-build-hook` after a successful local build. The hook in
`hooks/ferix-post-build` exports the build's `OUT_PATHS` to a temporary local
binary cache and uploads its narinfo/NAR objects directly to Ferix over HTTP.
No second server is needed.

Install the hook on a NixOS client and add this to `/etc/nix/nix.conf`:

```ini
post-build-hook = /etc/nix/ferix-post-build
```

For NixOS, import `nixos/module.nix` and configure
`services.ferix-cache-client.enable = true`, `url`, and `uploadTokenFile`.
The module installs the hook and adds it to Nix settings. Store the token in a
root-readable secret file (for example, managed by sops-nix) instead of putting
it in the Nix expression.

Install `hooks/ferix-post-build` at that path, provide `curl`, and make
`FERIX_URL=https://cache.example` and `FERIX_UPLOAD_TOKEN=<shared-secret>`
available to the Nix daemon and hook. Start Ferix with the same token in
`FERIX_UPLOAD_TOKEN`. Uploads are accepted at `PUT /upload/<cache-object>`
and stored in Ferix's cache directory, so its normal GET path serves them.
Configure clients to trust the signing key used by their generated narinfo.

The hook runs synchronously, so an unavailable server can stall or fail builds.
Only grant publish credentials to trusted devices because the hook runs with
elevated daemon privileges. Use TLS and keep the bearer token secret. The local
binary cache must be signed if clients require trusted signatures; configure
Nix's `secret-key-files` for the hook's `nix copy` invocation as appropriate.
The upload API stores bytes and does not validate narinfo signatures or NAR
contents, so only trusted publishers should receive tokens.

## Building on a miss

A cache server cannot infer or safely run a build from an arbitrary missing
store path. Nix builds are driven by derivations and require the right source,
inputs, system, secrets, and trust policy. The normal solution is to run a Nix
builder (for example a dedicated `nix-daemon`/remote builder or CI) that pushes
completed outputs to a signing cache, then list that cache as an upstream.
Ferix can then distribute those outputs to clients and keep local copies.

An optional future integration could enqueue known derivations to a configured
builder on a miss, but it must return a miss to the current client and make the
output available only after the builder publishes and signs it. This server
does not currently implement build scheduling or cache signing.

## Tests

Run the Go HTTP handler tests with `go test ./...`. They cover upstream
write-through and local hits, authenticated uploads and subsequent reads,
upload authorization/path validation, and `/nix-cache-info`.

Run `tests/nix-e2e.sh` for the Nix CLI flow. It builds a derivation with Nix,
exports it to a temporary binary cache, serves that cache as an HTTP upstream,
checks Ferix's narinfo and NAR write-through, runs the post-build hook, and
imports the uploaded path into a separate local Nix store from Ferix. It also
evaluates `nixos/module.nix` with Nix and checks that the hook contains the
configured URL and token-file path. The Nix E2E harness requires Go, Nix,
Python 3, and curl.
