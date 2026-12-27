#!/usr/bin/env bash
set -euo pipefail

# End-to-end exercise with real Nix client commands. Requires Go, Nix, curl,
# and a writable Nix store.
repo="$(cd "$(dirname "$0")/.." && pwd)"
tmp="$(mktemp -d)"
export XDG_CACHE_HOME="$tmp/xdg-cache"
mkdir -p "$XDG_CACHE_HOME"
port=$((20000 + RANDOM % 20000))
upstream_port=$((40000 + RANDOM % 20000))
test_store="$tmp/device-store"
token="ferix-e2e-$RANDOM-$RANDOM"
server_pid=
upstream_pid=
cleanup() {
  [ -z "$server_pid" ] || kill "$server_pid" 2>/dev/null || true
  [ -z "$upstream_pid" ] || kill "$upstream_pid" 2>/dev/null || true
  rm -rf "$tmp"
}
trap cleanup EXIT

mkdir -p "$tmp/upstream" "$tmp/cache"
go build -buildvcs=false -o "$tmp/ferix" "$repo"

# Build a deterministic local derivation with real Nix, then publish via the
# same standard binary-cache export and authenticated PUT flow as the hook.
mkdir -p "$tmp/project"
cat >"$tmp/project/build.nix" <<'NIX'
derivation {
  name = "ferix-e2e-output";
  system = builtins.currentSystem;
  builder = "/bin/sh";
  args = [ "-c" "echo ferix-e2e > $out" ];
}
NIX
drv="$(nix-instantiate "$tmp/project/build.nix")"
out="$(nix-store -q --outputs "$drv")"
nix-store -r "$drv" >/dev/null

# Exercise actual Nix substituter behavior with a temporary binary cache.
nix copy --to "file://$tmp/upstream" "$out"
python3 -m http.server "$upstream_port" --bind 127.0.0.1 --directory "$tmp/upstream" >"$tmp/upstream.log" 2>&1 &
upstream_pid=$!
for _ in $(seq 1 100); do
  if curl -fsS "http://127.0.0.1:$upstream_port/" >/dev/null; then break; fi
  sleep .1
done
FERIX_ADDR="127.0.0.1:$port" FERIX_CACHE_DIR="$tmp/cache" FERIX_UPSTREAMS="http://127.0.0.1:$upstream_port" FERIX_UPLOAD_TOKEN="$token" "$tmp/ferix" >"$tmp/server.log" 2>&1 &
server_pid=$!
base="http://127.0.0.1:$port"
for _ in $(seq 1 100); do curl -fsS "$base/nix-cache-info" >/dev/null && break; sleep .1; done
# Explicit cache-object fetch proves upstream fallback and write-through.
narinfo="$(basename "$out" | cut -d- -f1).narinfo"
if [ ! -f "$tmp/upstream/$narinfo" ]; then
  # Nix cache filenames use the store path hash, directly from the path basename.
  narinfo="$(basename "$out" | sed 's/-.*//').narinfo"
fi
curl -fsS "$base/$narinfo" -o "$tmp/fetched.narinfo"
grep -q 'StorePath:' "$tmp/fetched.narinfo"
test -f "$tmp/cache/$narinfo"
nar_name="$(awk '$1 == "URL:" { print $2 }' "$tmp/fetched.narinfo")"
curl -fsS "$base/$nar_name" -o "$tmp/fetched.nar"
test -s "$tmp/fetched.nar"
test -f "$tmp/cache/$nar_name"

# Run the post-build hook with actual OUT_PATHS; then ask a separate Nix store
# to realize the path using Ferix as its binary cache substituter.
FERIX_URL="$base" FERIX_UPLOAD_TOKEN="$token" OUT_PATHS="$out" "$repo/hooks/ferix-post-build"
# A fresh local Nix store imports the published path from Ferix as a binary
# cache. This is a real Nix binary-cache read, not a direct curl of the object.
mkdir -p "$test_store/store" "$test_store/var/nix/db"
nix copy --from "$base" --to "local?root=$test_store" "$out" --option require-sigs false
test -f "$test_store/nix/store/$(basename "$out")"

# Confirm a repeated realization in the second store is already present and
# does not need a build or another cache upload.
nix path-info --store "local?root=$test_store" "$out" >/dev/null

# Evaluate the NixOS module itself with Nix, asserting it enables the hook and
# embeds the configured Ferix URL and secret-file path.
nix-instantiate --eval --strict "$repo/tests/nixos-module-eval.nix" | grep -qx true

echo "Nix E2E passed: build, upstream cache, Ferix write-through, post-build upload"
