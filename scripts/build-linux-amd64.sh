#!/usr/bin/env bash
set -Eeuo pipefail

repo_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
output_dir="${1:-${repo_dir}/dist}"

mkdir -p "${output_dir}"

build_env=(CGO_ENABLED=0 GOOS=linux GOARCH=amd64)

(
  cd "${repo_dir}"
  env "${build_env[@]}" go build \
    -trimpath \
    -ldflags='-s -w' \
    -o "${output_dir}/fire-fuse-linux-amd64" \
    ./cmd/fire-fuse

  env "${build_env[@]}" go test -c \
    -o "${output_dir}/fire-fuse-integration-linux-amd64" \
    ./integration
)

sha256_command=(sha256sum)
if ! command -v "${sha256_command[0]}" >/dev/null 2>&1; then
  sha256_command=(shasum -a 256)
fi

"${sha256_command[@]}" \
  "${output_dir}/fire-fuse-linux-amd64" \
  "${output_dir}/fire-fuse-integration-linux-amd64" \
  > "${output_dir}/SHA256SUMS"

printf 'Linux amd64 staging binaries written to %s\n' "${output_dir}"
