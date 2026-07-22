# Security and ownership audit

This audit covers fire-fuse commit `463d32c` and the trust boundaries relevant
to running the service as root on one Linux host. It reviews API exposure,
configuration and path handling, lifecycle persistence, PID reuse, jail and
network ownership, recovery cleanup, logging, and the packaged systemd unit.

The review was source-based. Unit, race, vet, and Linux cross-build checks had
passed at the audited commit, but the systemd unit and real Firecracker lifecycle
have not yet been exercised on the target Linux/KVM host.

## Result

No critical remote vulnerability was found. The loopback-only API, strict
lifecycle records, pidfd-based recovery, and fail-closed orphan detection form a
sound minimal design.

The audit is not yet clean. Two ownership boundaries need code changes before
Milestone 3 is complete:

1. TAP deletion must verify the interface alias before deleting the derived
   name.
2. Privileged input and state paths must be proven to reside in trusted host
   filesystem hierarchies, rather than merely being absolute and usable.

The target-host systemd/KVM verification is also still required. The remaining
lower-severity items are documented below as hardening work or explicitly
accepted constraints.

## Findings

### FFSA-001: TAP cleanup does not verify positive ownership

**Severity:** medium

`network.TAPManager.Delete` derives a deterministic TAP name from the VM ID and
immediately runs `ip link delete`. It does not read and validate the
`fire-fuse:<vm-id>` interface alias first. Recovery validates the persisted TAP
name, and orphan inventory validates aliases, but normal and recovery cleanup
both eventually call this unchecked delete operation.

If a recorded fire-fuse TAP disappears and another interface later occupies the
same deterministic name, fire-fuse can delete that replacement. Creating such a
replacement normally requires `CAP_NET_ADMIN`, so this is not an unprivileged
remote attack. It is nevertheless a violation of the project's rule that
cleanup only removes positively identified resources.

**Required remediation:** make lifecycle cleanup read and validate the exact
alias immediately before deletion. A missing interface remains an idempotent
success; a missing or mismatched alias must fail closed. Creation rollback needs
a separate internal deletion path because it may run before the alias has been
installed.

### FFSA-002: trusted filesystem hierarchy is assumed, not enforced

**Severity:** high when an unprivileged account can write a configured parent;
otherwise configuration hardening

Configuration validation requires clean absolute paths. Preflight then uses
`os.Stat`, `os.Open`, and a runtime-directory write probe. These checks follow
symlinks and do not verify that configured files and their resolved parent
directories are root-owned and not group/world-writable.

The affected paths include:

- the Firecracker, jailer, `ip`, and `iptables` executables;
- kernel and rootfs source images;
- `runtime_dir` and its derived jail hierarchy;
- the configuration file; and
- the SQLite state database and its parent directory.

This matters because the service runs as root. Asset validation and copying are
separate pathname operations, the SQLite database is reopened by pathname after
its mode is set, and jail cleanup recursively removes a VM directory derived
under `runtime_dir`. A writable or replaceable parent can therefore turn an
otherwise safe derived path into a privileged read, execution, state, or cleanup
target. The SQLite lock file already rejects a final symlink with `O_NOFOLLOW`,
and runtime manifests do the same, but the database and broader hierarchy do
not receive equivalent protection.

The packaged systemd layout substantially mitigates this finding: systemd
creates `/etc/fire-fuse` and `/var/lib/fire-fuse` as root-owned `0750`
directories, applies `UMask=0077`, and makes the rest of the filesystem
read-only to the unit. Custom or manually launched deployments are not
currently rejected when they violate those assumptions.

**Required remediation:** add a shared preflight policy that resolves configured
paths, rejects unsafe final symlinks, and verifies ownership and write bits on
the relevant files and parent directories. The state database must reject a
final symlink and require a trusted parent before SQLite opens it. The policy
should accommodate legitimate root-controlled distribution symlinks by
validating their resolved targets rather than banning all symlink components
indiscriminately.

### FFSA-003: HTTP request bodies have no read deadline

**Severity:** low

The HTTP server sets `ReadHeaderTimeout`, and machine creation limits request
bodies to 1 MiB, but no server or per-body read deadline bounds a client that
sends the body slowly. Because the listener is restricted to numeric loopback
addresses, exploitation requires local host access. Admission limits constrain
VM work but do not constrain idle HTTP connections.

**Recommended remediation:** add an idle timeout and a body-read deadline whose
interaction with long, synchronous VM startup requests is covered by tests. Do
not set a generic write deadline shorter than the configured lifecycle timeout.

### FFSA-004: one jail identity is shared by all microVMs

**Severity:** low; accepted minimal-orchestrator constraint

All VMs use the configured `jailer_uid` and `jailer_gid`. The jailer still
provides chroot, namespaces, cgroups, seccomp, and privilege dropping, but a
unique UID/GID per VM would add another host isolation boundary. Allocating and
persisting host identities would materially expand the orchestrator and is not
required for the initial single-host minimal scope.

For now, reserve the configured identity exclusively for Firecracker guests and
do not use it for unrelated host services. Revisit per-VM identities if the
service becomes multi-tenant.

### FFSA-005: packaged hardening is not target-host verified

**Severity:** verification gap

The unit intentionally retains real root, namespace operations, writable cgroup
access, and the capabilities needed by the jailer and network setup. Its device
policy, address-family restriction, filesystem protections, and
`NoNewPrivileges` setting have not yet been validated by booting and terminating
a real guest under systemd, then restarting during partial lifecycle states.

**Required verification:** on the supported Linux distribution, run
`systemd-analyze verify`, inspect `systemd-analyze security`, and exercise real
boot, terminate, forced shutdown, and restart recovery through the installed
unit. Treat a directive that blocks a required jailer operation as a test
failure, not as a reason to weaken unrelated controls.

## Confirmed controls

The following boundaries are implemented correctly in the reviewed code:

- The API accepts only numeric loopback listener addresses and rejects wildcard,
  hostname, non-loopback, and port-zero values.
- API JSON is strict, request bodies are size-limited, VM IDs have a narrow
  grammar, and SQL statements use parameters.
- Admission limits bound VM count, aggregate vCPUs and memory, and concurrent
  starts.
- SQLite uses one process-wide nonblocking file lock, schema versioning, strict
  record decoding, index-to-record consistency checks, delete journaling, and
  full synchronous durability.
- Runtime paths are derived from validated configuration and VM ID rather than
  accepted from persisted records. Runtime manifests are size-limited, strict,
  nonsymlinked, permission-checked, and identity-checked.
- Recovery opens a pidfd before verifying the persisted boot ID and process
  start time. It signals only through that stable handle, preventing numeric PID
  reuse between verification and signaling.
- Runtime ownership is checkpointed after each acquisition and release.
  Recovery stops the verified process before removing forwarding, TAP, address,
  and jail resources.
- Firewall cleanup deletes exact rules derived from the persisted allocation and
  ownership comment. Orphan inspection reports tagged or ambiguous resources
  and blocks startup without deleting them.
- Request logs use matched routes and omit query strings, bodies, authorization
  headers, and internal error text. Documentation treats combined child and
  service output as sensitive.
- The systemd unit uses `KillMode=mixed`, allowing fire-fuse to perform orderly
  cleanup before systemd force-kills remaining child processes at the unit
  deadline.

## Residual operating assumptions

- fire-fuse is a single-host, single-process root service. The API is not safe to
  expose beyond loopback without a separate authenticated transport boundary.
- The host operator owns configuration, boot images, binaries, state, network
  policy, and the jailer UID/GID.
- Firecracker and jailer versions, kernel/rootfs fixtures, and host packages are
  supplied and patched by the operator.
- Guest console and child runtime output can contain workload secrets and must be
  protected as sensitive journal data.

These assumptions align with Firecracker's upstream
[jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md)
and
[production-host](https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md)
guidance: the jailer is a privileged boundary, and the directories containing
its binaries and chroot resources must not be writable by unprivileged users.

## Remediation order

1. Fix FFSA-001 with alias-verified TAP deletion and focused rollback tests.
2. Fix FFSA-002 in small changes: first runtime/state hierarchy protection, then
   executable, image, and configuration trust checks.
3. Address FFSA-003 with HTTP deadline tests.
4. Complete FFSA-005 using the real Linux/KVM integration host.
5. Re-run this audit and decide whether FFSA-004 remains an accepted constraint.
