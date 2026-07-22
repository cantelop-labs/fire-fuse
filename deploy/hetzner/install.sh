#!/usr/bin/env bash
set -Eeuo pipefail

usage() {
  printf '%s\n' \
    'Usage: sudo install.sh --fire-fuse PATH --integration-test PATH \' \
    '  --firecracker PATH --jailer PATH --kernel PATH --rootfs PATH' \
    '' \
    'Optional environment:' \
    '  FIRE_FUSE_ADDRESS_POOL  Private CIDR for guest /30 networks (default: 172.31.0.0/16)' \
    '  FIRE_FUSE_INSTALL_PACKAGES=0  Skip apt package installation'
}

fail() {
  printf 'install: %s\n' "$*" >&2
  exit 1
}

require_source() {
  local name="$1"
  local path="$2"
  [[ -n "${path}" ]] || fail "missing ${name} source"
  [[ -f "${path}" && -s "${path}" ]] || fail "${name} source is not a non-empty regular file: ${path}"
}

fire_fuse_source=''
integration_source=''
firecracker_source=''
jailer_source=''
kernel_source=''
rootfs_source=''

while (($# > 0)); do
  case "$1" in
    --fire-fuse) fire_fuse_source="${2:-}"; shift 2 ;;
    --integration-test) integration_source="${2:-}"; shift 2 ;;
    --firecracker) firecracker_source="${2:-}"; shift 2 ;;
    --jailer) jailer_source="${2:-}"; shift 2 ;;
    --kernel) kernel_source="${2:-}"; shift 2 ;;
    --rootfs) rootfs_source="${2:-}"; shift 2 ;;
    --help|-h) usage; exit 0 ;;
    *) fail "unknown argument: $1" ;;
  esac
done

[[ "${EUID}" -eq 0 ]] || fail 'must run as root'
[[ "$(uname -s)" == 'Linux' ]] || fail 'requires Linux'
[[ "$(uname -m)" == 'x86_64' ]] || fail 'the staging bundle requires an x86_64 host'

require_source fire-fuse "${fire_fuse_source}"
require_source integration-test "${integration_source}"
require_source firecracker "${firecracker_source}"
require_source jailer "${jailer_source}"
require_source kernel "${kernel_source}"
require_source rootfs "${rootfs_source}"

address_pool="${FIRE_FUSE_ADDRESS_POOL:-172.31.0.0/16}"
[[ "${address_pool}" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}/[0-9]{1,2}$ ]] || \
  fail "invalid FIRE_FUSE_ADDRESS_POOL syntax: ${address_pool}"

if [[ "${FIRE_FUSE_INSTALL_PACKAGES:-1}" == '1' ]]; then
  apt-get update
  DEBIAN_FRONTEND=noninteractive apt-get install -y \
    ca-certificates curl iproute2 iptables jq kmod procps
elif [[ "${FIRE_FUSE_INSTALL_PACKAGES}" != '0' ]]; then
  fail 'FIRE_FUSE_INSTALL_PACKAGES must be 0 or 1'
fi

for command in curl getent groupadd id install ip iptables jq journalctl modprobe sed seq sysctl systemctl useradd; do
  command -v "${command}" >/dev/null 2>&1 || fail "required command is unavailable: ${command}"
done

if ! getent group fire-fuse-jailer >/dev/null; then
  groupadd --system fire-fuse-jailer
fi
if ! getent passwd fire-fuse-jailer >/dev/null; then
  useradd \
    --system \
    --gid fire-fuse-jailer \
    --no-create-home \
    --home-dir /nonexistent \
    --shell /usr/sbin/nologin \
    fire-fuse-jailer
fi

jailer_uid="$(id -u fire-fuse-jailer)"
jailer_gid="$(id -g fire-fuse-jailer)"
[[ "${jailer_uid}" -gt 0 && "${jailer_gid}" -gt 0 ]] || fail 'jailer identity must be non-root'

install -d -m 0750 /etc/fire-fuse
install -d -m 0750 /usr/local/lib/fire-fuse
install -d -m 0750 /var/lib/fire-fuse/images
install -d -m 0750 /var/lib/fire-fuse/runtime
install -d -m 0750 /var/lib/fire-fuse/state

install -m 0755 "${fire_fuse_source}" /usr/local/bin/fire-fuse
install -m 0755 "${integration_source}" /usr/local/bin/fire-fuse-integration
install -m 0755 "${firecracker_source}" /usr/local/lib/fire-fuse/firecracker
install -m 0755 "${jailer_source}" /usr/local/lib/fire-fuse/jailer
install -m 0644 "${kernel_source}" /var/lib/fire-fuse/images/vmlinux
install -m 0644 "${rootfs_source}" /var/lib/fire-fuse/images/ubuntu-24.ext4

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_dir="$(cd "${script_dir}/../.." && pwd)"
rendered_config="$(mktemp)"
trap 'rm -f "${rendered_config}"' EXIT
sed \
  -e "s|@@JAILER_UID@@|${jailer_uid}|g" \
  -e "s|@@JAILER_GID@@|${jailer_gid}|g" \
  -e "s|@@ADDRESS_POOL@@|${address_pool}|g" \
  "${script_dir}/config.staging.json.tmpl" > "${rendered_config}"
install -m 0640 "${rendered_config}" /etc/fire-fuse/config.json

install -m 0644 "${script_dir}/99-fire-fuse.conf" /etc/sysctl.d/99-fire-fuse.conf
install -d -m 0755 /usr/local/share/doc/fire-fuse
install -m 0644 \
  "${repo_dir}/docs/api-lifecycle.md" \
  "${repo_dir}/docs/openapi.yaml" \
  "${repo_dir}/docs/operations.md" \
  "${repo_dir}/docs/systemd.md" \
  /usr/local/share/doc/fire-fuse/
install -m 0644 "${repo_dir}/packaging/systemd/fire-fuse.service" /etc/systemd/system/fire-fuse.service
install -m 0755 "${script_dir}/run-staging-tests.sh" /usr/local/sbin/fire-fuse-staging-test

/usr/local/lib/fire-fuse/firecracker --version >/dev/null
/usr/local/lib/fire-fuse/jailer --version >/dev/null

modprobe kvm
[[ -c /dev/kvm ]] || fail '/dev/kvm is not available after loading KVM'
sysctl --system >/dev/null

systemctl daemon-reload
systemctl enable --now fire-fuse.service

ready=''
for _ in $(seq 1 30); do
  if curl --fail --silent --show-error http://127.0.0.1:8080/readyz >/dev/null; then
    ready=1
    break
  fi
  sleep 1
done
if [[ -z "${ready}" ]]; then
  systemctl status --no-pager fire-fuse.service >&2 || true
  journalctl --no-pager -u fire-fuse.service -n 100 >&2 || true
  fail 'fire-fuse did not become ready'
fi

printf '%s\n' \
  'fire-fuse staging service is ready on 127.0.0.1:8080.' \
  'Run sudo fire-fuse-staging-test after configuring a guest TCP service.'
