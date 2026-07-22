#!/usr/bin/env bash
set -Eeuo pipefail

fail() {
  printf 'staging-test: %s\n' "$*" >&2
  exit 1
}

[[ "${EUID}" -eq 0 ]] || fail 'must run as root'

config_path="${FIRE_FUSE_INTEGRATION_CONFIG:-/etc/fire-fuse/config.json}"
profile="${FIRE_FUSE_INTEGRATION_PROFILE:-ubuntu-24}"
guest_tcp_port="${FIRE_FUSE_INTEGRATION_GUEST_TCP_PORT:-}"

[[ -f "${config_path}" ]] || fail "configuration does not exist: ${config_path}"
[[ "${guest_tcp_port}" =~ ^[0-9]+$ ]] || \
  fail 'set FIRE_FUSE_INTEGRATION_GUEST_TCP_PORT to a service started by the guest image'
((guest_tcp_port >= 1 && guest_tcp_port <= 65535)) || fail 'guest TCP port must be between 1 and 65535'

curl --fail --silent --show-error http://127.0.0.1:8080/readyz >/dev/null || \
  fail 'installed fire-fuse service is not ready before testing'

restart_service_after_failure() {
  status=$?
  trap - EXIT
  systemctl start fire-fuse.service || true
  exit "${status}"
}
trap restart_service_after_failure EXIT

# The integration binary owns the same reserved TAP, firewall, and jail
# namespaces as the service, so never run both supervisors concurrently.
systemctl stop fire-fuse.service

FIRE_FUSE_INTEGRATION=1 \
FIRE_FUSE_INTEGRATION_CONFIG="${config_path}" \
FIRE_FUSE_INTEGRATION_PROFILE="${profile}" \
FIRE_FUSE_INTEGRATION_GUEST_TCP_PORT="${guest_tcp_port}" \
  /usr/local/bin/fire-fuse-integration -test.v

systemctl start fire-fuse.service
trap - EXIT

for _ in $(seq 1 30); do
  if curl --fail --silent --show-error http://127.0.0.1:8080/readyz >/dev/null; then
    printf 'Staging integration suite passed and fire-fuse is ready.\n'
    exit 0
  fi
  sleep 1
done

fail 'integration suite passed but the installed service did not return to ready'
