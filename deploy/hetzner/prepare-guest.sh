#!/usr/bin/env bash
set -Eeuo pipefail

fail() {
  printf 'prepare-guest: %s\n' "$*" >&2
  exit 1
}

[[ "${EUID}" -eq 0 ]] || fail 'must run as root'
[[ "$(uname -s)" == 'Linux' ]] || fail 'requires Linux'
[[ $# -eq 2 ]] || fail 'usage: prepare-guest.sh PUBLIC_KEY_PATH OUTPUT_DIRECTORY'

public_key_path="$1"
output_directory="$2"
[[ -f "${public_key_path}" && -s "${public_key_path}" ]] || \
  fail "public key is not a non-empty regular file: ${public_key_path}"
[[ ! -e "${output_directory}/vmlinux" ]] || fail "output already exists: ${output_directory}/vmlinux"
[[ ! -e "${output_directory}/ubuntu-24.ext4" ]] || \
  fail "output already exists: ${output_directory}/ubuntu-24.ext4"

for command in curl install mkfs.ext4 sha256sum systemctl truncate unsquashfs; do
  command -v "${command}" >/dev/null 2>&1 || fail "required command is unavailable: ${command}"
done

kernel_url='https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.15/x86_64/vmlinux-6.1.155'
kernel_sha256='e20e46d0c36c55c0d1014eb20576171b3f3d922260d9f792017aeff53af3d4f2'
rootfs_url='https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.15/x86_64/ubuntu-24.04.squashfs'
rootfs_sha256='68321e0482baeb3844dafe8a6b08a6902401a7afc41fbfd8c3d9ea08aadd244f'

work_directory="$(mktemp -d)"
cleanup() {
  [[ -n "${work_directory:-}" && "${work_directory}" == /tmp/* ]] || return
  rm -rf -- "${work_directory}"
}
trap cleanup EXIT

curl --fail --location --silent --show-error \
  --output "${work_directory}/vmlinux" "${kernel_url}"
curl --fail --location --silent --show-error \
  --output "${work_directory}/ubuntu.squashfs" "${rootfs_url}"

verify_sha256() {
  local path="$1"
  local expected="$2"
  local actual
  actual="$(sha256sum "${path}")"
  actual="${actual%% *}"
  [[ "${actual}" == "${expected}" ]] || fail "SHA-256 mismatch for ${path}"
}
verify_sha256 "${work_directory}/vmlinux" "${kernel_sha256}"
verify_sha256 "${work_directory}/ubuntu.squashfs" "${rootfs_sha256}"

unsquashfs -no-progress -d "${work_directory}/rootfs" "${work_directory}/ubuntu.squashfs" >/dev/null
install -d -m 0700 "${work_directory}/rootfs/root/.ssh"
install -m 0600 "${public_key_path}" "${work_directory}/rootfs/root/.ssh/authorized_keys"

rm -f "${work_directory}/rootfs/etc/resolv.conf"
printf 'nameserver 1.1.1.1\nnameserver 8.8.8.8\n' > "${work_directory}/rootfs/etc/resolv.conf"
chmod 0644 "${work_directory}/rootfs/etc/resolv.conf"
systemctl --root="${work_directory}/rootfs" enable ssh.service >/dev/null

truncate -s 1G "${work_directory}/ubuntu-24.ext4"
mkfs.ext4 -q -F -d "${work_directory}/rootfs" "${work_directory}/ubuntu-24.ext4"

install -d -m 0750 "${output_directory}"
install -m 0644 "${work_directory}/vmlinux" "${output_directory}/vmlinux"
install -m 0644 "${work_directory}/ubuntu-24.ext4" "${output_directory}/ubuntu-24.ext4"

printf 'Prepared pinned Firecracker guest artifacts in %s\n' "${output_directory}"
