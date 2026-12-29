# Operator runbook

This runbook covers the current Linux deployment. The packaged service is
described in [systemd.md](systemd.md), and API semantics are defined in
[api-lifecycle.md](api-lifecycle.md).

## Security and privilege boundary

fire-fuse exposes an unauthenticated lifecycle API only on a numeric loopback
address. Do not place a TCP proxy in front of it or forward its port to another
host without first adding an authentication and transport-security boundary.

The orchestrator process does not drop its own privileges. It needs to:

- open `/dev/kvm` read-write;
- execute Firecracker's jailer;
- create, configure, and delete TAP interfaces;
- add, inspect, and delete iptables rules;
- create VM jails and change their ownership; and
- signal and inspect supervised processes.

On a conventional Firecracker host, the supported manual baseline is therefore
to run fire-fuse as root. A future service unit must preserve these abilities
explicitly rather than assuming that an arbitrary unprivileged account works.

`jailer_uid` and `jailer_gid` are not the orchestrator's service identity. They
are the required non-root identity passed to jailer and assigned to each TAP and
private jail asset. Use a dedicated numeric system identity rather than a human
login, and never configure either value as zero.

## Host prerequisites

Use a Linux host with hardware virtualization enabled and verify all of the
following before installation:

- `/dev/kvm` exists as a character device and the service identity can open it
  read-write.
- The configured Firecracker, jailer, `ip`, and `iptables` paths are readable,
  executable regular files.
- IPv4 forwarding is already enabled; `/proc/sys/net/ipv4/ip_forward` must
  contain `1`.
- The filter `FORWARD` and NAT `POSTROUTING` iptables chains are available.
- Every configured kernel and rootfs image is a readable, non-empty regular
  file.
- The runtime directory exists on a persistent local filesystem, is writable
  by the orchestrator, and supports directory locks, atomic rename, and fsync.
- The configured private IPv4 pool does not conflict with host, VPN, container,
  or datacenter routing.

fire-fuse checks these conditions where practical but does not enable IPv4
forwarding, install binaries, create boot images, or choose a collision-free
site network on the operator's behalf.

The guest kernel must support Linux `ip=` boot-time autoconfiguration for the
injected static network argument. Guest DNS configuration remains part of the
image and is not managed by fire-fuse.

## Suggested filesystem layout

The example configuration uses this layout:

```text
/usr/local/bin/fire-fuse
/usr/local/bin/firecracker
/usr/local/bin/jailer
/etc/fire-fuse/config.json
/var/lib/fire-fuse/.fire-fuse-state/<vm-id>.json
/var/lib/fire-fuse/images/vmlinux-6.1
/var/lib/fire-fuse/images/ubuntu-24.ext4
/var/lib/fire-fuse/firecracker/<vm-id>/
```

The jail directory uses the basename of `firecracker_bin`, here `firecracker`.
Under `runtime_dir`, fire-fuse creates a private `.fire-fuse-state/` directory
(mode `0700`) and one lifecycle record per VM (mode `0600`). These files
remain on the host after the guest's writable disk and jail are removed.

Each update writes and syncs `.pending`, renames it over the VM record, and
syncs the directory. On startup, fire-fuse discards an interrupted `.pending`
write and loads the committed records into memory. Unexpected files, invalid
records, or a mismatch between the filename and VM ID block startup. Keep
backups outside this directory.

A conservative manual setup is:

```sh
sudo install -d -m 0750 /etc/fire-fuse
sudo install -d -m 0750 /var/lib/fire-fuse
sudo install -d -m 0750 /var/lib/fire-fuse/images
sudo install -m 0755 ./fire-fuse /usr/local/bin/fire-fuse
sudo install -m 0600 config.example.json /etc/fire-fuse/config.json
```

Install Firecracker, jailer, and boot artifacts separately at the absolute
paths selected in configuration. Treat the configured source rootfs as
immutable; fire-fuse makes one private writable copy per VM.

## Configure the host

Start from `config.example.json` and review every field. Configuration decoding
is strict: unknown fields, relative paths, unclean paths, invalid durations, and
missing required values stop startup.

Important checks include:

- The configuration path is clean and absolute. Its configured and resolved
  parents are trusted, and it resolves to a root-owned regular file that is not
  group- or world-writable.
- `jailer_uid` and `jailer_gid` are nonzero and reserved for jailed runtimes.
- `runtime_dir` names the existing runtime hierarchy.
- The state directory and its records must be private to the service UID.
  Symlinks, hard-linked records, and special files are rejected.
- Firecracker, jailer, `ip`, and `iptables` resolve to root-owned regular files
  that are not group- or world-writable; their configured and resolved parent
  hierarchies satisfy the same directory policy.
- Every profile's kernel and rootfs image satisfies the same root-owned regular
  file and trusted-parent policy before it is copied into a VM jail.
- The configured and resolved `runtime_dir` and every ancestor back to `/`
  are owned by root and are not group- or world-writable.
  Root-controlled symlinks are allowed; preflight validates both the path that
  controls each symlink and its resolved directory hierarchy.
- `network.address_pool` is a canonical private IPv4 prefix containing enough
  `/30` subnets for `limits.max_vms`.
- VM, total-vCPU, total-memory, and concurrent-start limits reflect real host
  capacity.
- All timeout values are positive duration strings such as `"5s"`.
- `timeouts.http_request_read` bounds headers and request bodies;
  `timeouts.http_idle` bounds inactive keep-alive connections. HTTP writes are
  intentionally governed by lifecycle deadlines instead of a shorter generic
  server deadline.
- Profile names and boot-artifact paths are operator-controlled.
- Profile `boot_args` do not contain `ip=`; fire-fuse owns that argument.

Enabling IPv4 forwarding is a host-wide policy decision. Configure it through
the operating system's persistent sysctl mechanism and confirm it before
starting fire-fuse:

```sh
sysctl net.ipv4.ip_forward
```

The reported value must be `1`.

## Start and verify

Run the current manual deployment with:

```sh
sudo /usr/local/bin/fire-fuse \
  -config /etc/fire-fuse/config.json \
  -listen 127.0.0.1:8080
```

Startup is deliberately fail-closed and proceeds in this order:

1. Validate the loopback listen address and trusted configuration file, then
   strictly decode its contents.
2. Run host preflight checks.
3. Construct the supervisor, lock the state directory, and load the VM records.
4. Reconcile all interrupted durable runtime ownership.
5. Inventory jails, TAPs, and tagged firewall rules for orphans.
6. Open the HTTP listener.

The listener is unavailable during recovery. A recovery, inventory, state
loading, or preflight failure stops the process.

After startup, check both endpoints:

```sh
curl --fail http://127.0.0.1:8080/healthz
curl --fail http://127.0.0.1:8080/readyz
```

`healthz` only proves that the HTTP process is responding. `readyz` reruns host
preflight, including a create/chown/remove probe in `runtime_dir`, and checks
for a fatal state error. If a directory sync fails after a record replacement,
correct the storage problem and restart to reload the committed records.

## Logs

fire-fuse writes its own structured JSON events to stdout. Request-completion
events contain `request_id`, `method`, matched `route`, `status`, `duration`, an
optional `vm_id`, and an error class for 4xx/5xx responses. Query strings,
request bodies, authorization headers, and unmatched raw paths are excluded.

The jailer and Firecracker stdout/stderr streams are also forwarded to the
service stdout. Those child-process lines are not guaranteed to be JSON. A log
collector must therefore tolerate both fire-fuse JSON events and raw runtime
output.

Use the response's `X-Request-ID` to correlate a client operation with its
completion event. Request completion events intentionally omit internal error
text; clients receive stable safe error codes and messages. Service-startup and
shutdown failure events include their internal error, while child runtime
diagnostics remain in the forwarded process output. Treat the combined log as
sensitive because guest console or runtime output may contain workload data.

## Stop and restart

Send SIGTERM or SIGINT for an orderly stop:

```sh
sudo kill -TERM <fire-fuse-pid>
```

fire-fuse first drains HTTP requests using `timeouts.server_shutdown`. If that
deadline expires, remaining HTTP connections are force-closed. It then uses a
separate budget derived from the graceful process, forced process, and cleanup
timeouts to terminate all non-terminated VM records concurrently.

Avoid SIGKILL during normal operation. If the process crashes or is killed,
durable ownership checkpoints allow the next startup to recover, but fire-fuse
will terminate surviving VMs rather than reattach to them. Guest continuity
across an orchestrator restart is not guaranteed.

For a routine binary or configuration upgrade:

1. Send SIGTERM and require a successful zero exit.
2. Back up `<runtime_dir>/.fire-fuse-state/`, the configuration, and required
   boot images while fire-fuse is stopped.
3. Replace the binary or configuration.
4. Start fire-fuse and require readiness before issuing lifecycle requests.

Only one fire-fuse process may manage a host. A second instance using the
same runtime directory fails to acquire the exclusive directory lock. Never
rename or replace the state directory while the service is running.

### Upgrading from the previous store

Before replacing a release that uses SQLite, drain all VMs and stop that
release cleanly. If cleanup fails, use the old binary and configuration to
complete recovery first. The two releases use different locks and must never
run concurrently.

Back up the old database and configuration, then remove `state_db` from the
configuration. The strict decoder rejects that field. The new release starts
with an empty history on first use and leaves the old database untouched.
It cannot recover live resources from the old records.

## Recovery and orphan troubleshooting

Recovery errors are intentionally fatal. Each cleanup release is checkpointed,
so correcting the host problem and restarting retries from the last durable
ownership state.

When startup reports a recovery failure:

1. Preserve the complete error event and the full `.fire-fuse-state/` directory.
2. Correct the reported permission, process, network, firewall, or filesystem
   problem.
3. Restart fire-fuse and let recovery retry.
4. Preserve the state and VM directories until ownership is resolved.

Orphan inventory is read-only. It reports reserved jail paths, deterministic
TAP names, or `fire-fuse:`-tagged firewall rules that do not match durable
ownership. Inspect the host without mutating it:

```sh
sudo ip -details link show
sudo iptables -S FORWARD
sudo iptables -t nat -S POSTROUTING
sudo find /var/lib/fire-fuse/firecracker \
  -name fire-fuse-runtime.json -print
```

Adjust the final path when `runtime_dir` or the Firecracker executable basename
differs from the example. A TAP is positively owned only when its
`fire-fuse:<vm-id>` alias derives that exact deterministic TAP name. A jail is
positively owned only when its strict, nonsymlinked runtime manifest matches the
derived VM ID. Firewall ownership requires the exact `fire-fuse:<tap-name>`
comment.

Do not delete an ambiguous resource based only on a familiar prefix. Resolve
ownership during a maintenance window, retain the lifecycle records for evidence,
and remove host resources only after independently confirming they are stale.

## Current operational limits

- One fire-fuse process manages one Linux host.
- The API is loopback-only and unauthenticated.
- There is no cluster scheduling, migration, HA, or live reattachment.
- Terminated lifecycle records are retained; there is no history-deletion API.
- Guest DNS and inbound service publication are outside current scope.
- Metrics are not exposed; use readiness, JSON completion logs, and lifecycle
  inspection until a concrete metrics requirement exists.
