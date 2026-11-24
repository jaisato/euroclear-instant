#!/usr/bin/env bash
# Runs cargo inside the official Rust image when no local toolchain exists.
# A named volume caches rustup toolchains, the cargo registry and cargo-llvm-cov,
# so only the first run is slow. Usage: scripts/cargo.sh <cargo args...>
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
VOP_DIR="${ROOT}/services/vop"

if command -v cargo >/dev/null 2>&1; then
  cd "${VOP_DIR}"
  exec cargo "$@"
fi

RUST_IMAGE="${RUST_IMAGE:-rust:1.100.0}"
VOLUME="${CARGO_VOLUME:-eci-cargo-home}"
UID_GID="$(id -u):$(id -g)"

docker volume inspect "${VOLUME}" >/dev/null 2>&1 || {
  docker volume create "${VOLUME}" >/dev/null
  docker run --rm -v "${VOLUME}:/cargo" alpine:3 chown -R "${UID_GID}" /cargo
}

TTY_FLAGS=()
[[ -t 0 && -t 1 ]] && TTY_FLAGS=(-it)

exec docker run --rm "${TTY_FLAGS[@]}" \
  -u "${UID_GID}" \
  -e HOME=/tmp -e CARGO_HOME=/cargo -e RUSTUP_HOME=/cargo/rustup -e CARGO_TERM_COLOR=always \
  -v "${VOLUME}:/cargo" -v "${ROOT}:/repo" -w /repo/services/vop \
  "${RUST_IMAGE}" bash -c '
    set -e
    export PATH=/cargo/bin:$PATH
    # The image ships rustup; with RUSTUP_HOME on the volume, rust-toolchain.toml
    # installs the pinned toolchain + components there on first use.
    case "$1" in
      llvm-cov|deny)
        command -v "cargo-$1" >/dev/null || cargo install "cargo-$1" --locked --quiet ;;
    esac
    exec cargo "$@"
  ' cargo "$@"
