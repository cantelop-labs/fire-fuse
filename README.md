```text
███████╗██╗██████╗ ███████╗
██╔════╝██║██╔══██╗██╔════╝
█████╗  ██║██████╔╝█████╗
██╔══╝  ██║██╔══██╗██╔══╝
██║     ██║██║  ██║███████╗
╚═╝     ╚═╝╚═╝  ╚═╝╚══════╝
███████╗██╗   ██╗███████╗███████╗
██╔════╝██║   ██║██╔════╝██╔════╝
█████╗  ██║   ██║███████╗█████╗
██╔══╝  ██║   ██║╚════██║██╔══╝
██║     ╚██████╔╝███████║███████╗
╚═╝      ╚═════╝ ╚══════╝╚══════╝

                  ·       ·
                      ░
                 ░   ▒   ░
                  ▒ ▓█▓ ▒
                   ████▓
               ░  ██████  ░
                ▒████████▒
                 ▀██████▀
              ════╱████╲════
                 ╱      ╲
```

`fire-fuse` is a deliberately small, single-host orchestrator for Firecracker
microVMs. It will expose a narrow HTTP API for starting, inspecting, and
terminating microVMs without introducing a cluster scheduler.

The current endpoint, error, lifecycle-state, durability, restart, and shutdown
contract is documented in [docs/api-lifecycle.md](docs/api-lifecycle.md), with
machine-readable request and response schemas in
[docs/openapi.yaml](docs/openapi.yaml). Manual host setup, startup, monitoring,
shutdown, and recovery procedures are in
[docs/operations.md](docs/operations.md). A hardened service unit and install
instructions are in [docs/systemd.md](docs/systemd.md).

## Initial scope

The first implementation targets one Linux host with KVM and will own:

- Firecracker process supervision;
- per-VM runtime state;
- configuration through Firecracker's Unix socket;
- TAP-device allocation and cleanup; and
- a small, idempotent HTTP API.

## Run locally

```sh
cp config.example.json config.local.json
# Edit config.local.json to point at this host's binaries and boot images.
sudo install -d -m 0750 /etc/fire-fuse
sudo install -m 0600 config.local.json /etc/fire-fuse/config.json
sudo go run ./cmd/fire-fuse -config /etc/fire-fuse/config.json
```

## Real Firecracker integration tests

A reproducible Hetzner dedicated-server staging deployment, including Robot API
helpers, a host installer, systemd configuration, and a guest-reachability
qualification run, is documented in
[deploy/hetzner/README.md](deploy/hetzner/README.md).

The real-host harness is disabled during ordinary `go test ./...` runs because
it requires Linux, `/dev/kvm`, root networking privileges, Firecracker and
jailer binaries, and compatible kernel/rootfs fixtures. A dedicated integration
run enables it explicitly; after that, missing prerequisites fail rather than
skip:

```sh
sudo --preserve-env=PATH env \
  FIRE_FUSE_INTEGRATION=1 \
  FIRE_FUSE_INTEGRATION_CONFIG=/etc/fire-fuse/integration-config.json \
  FIRE_FUSE_INTEGRATION_PROFILE=ubuntu-24 \
  go test -v ./integration
```

Install the integration configuration as a root-owned, non-writable regular
file beneath a trusted hierarchy before running this root-level harness.

The integration configuration uses the normal strict schema to select binaries,
jailer identity, networking, and boot artifacts. The harness replaces its
runtime path with a short isolated directory beneath `/var`, checks
the complete host preflight contract, and removes the directory afterward. Its
lifecycle test starts one 1-vCPU, 128-MiB microVM through the production
supervisor, verifies its durable process, jail, TAP, and firewall ownership,
terminates it, and checks that no owned host resources remain.
The restart test boots the same VM shape in a helper process that exits without
running cleanup, then verifies that a fresh supervisor safely terminates the
recorded PID and releases every persisted resource through startup recovery.
A process-crash test kills Firecracker through a Linux pidfd, verifies that the
background watcher durably records `failed/runtime_exited`, and then checks that
terminating the failed record releases all remaining ownership.
Set `FIRE_FUSE_INTEGRATION_GUEST_TCP_PORT` to make the lifecycle test also wait
for a TCP service started by the guest image. The Hetzner staging runner requires
this probe so `InstanceStart` alone cannot count as a successful guest boot.

The server listens on `127.0.0.1:8080` by default. Because the API does not have
authentication, `-listen` accepts only a numeric IPv4 or IPv6 loopback address
with a nonzero port. Hostnames, wildcard addresses, and non-loopback interfaces
are rejected before fire-fuse acquires host resources. Its first endpoint
reports whether the HTTP process is alive:

```sh
curl http://127.0.0.1:8080/healthz
```

Every API response includes `X-Request-ID`. A caller-supplied identifier is
preserved only when it is 1–64 ASCII letters, digits, dots, underscores, or
hyphens and begins with a letter or digit; otherwise fire-fuse generates one.
The executable emits JSON logs and records one completion event per request
with its request ID, method, matched route, status, duration, optional VM ID,
and a client/server error class for 4xx/5xx responses. Raw URLs, query strings,
request bodies, and request headers are not logged.

`/healthz` only reports that the HTTP process is alive. `/readyz` reruns host
preflight checks and returns `200 OK` only while the host can accept lifecycle
work:

```sh
curl http://127.0.0.1:8080/readyz
```

To start a new microVM:

```sh
curl --request POST http://127.0.0.1:8080/v1/vms \
  --header 'Content-Type: application/json' \
  --data '{"profile":"ubuntu-24","vcpus":1,"memory_mib":256}'
```

The request waits for Firecracker's API socket, configures the guest, and issues
`InstanceStart`. On success, the API returns `202 Accepted` with a record in the
`running` state. The record includes the guest-visible assignment as a `network`
object with `guest_ip`, `gateway_ip`, `subnet`, and `guest_mac` fields. Records
without an assignment omit that object. The host keeps lifecycle records in
`<runtime_dir>/.fire-fuse-state/` across fire-fuse process restarts.

Creation errors use stable categories: malformed specifications return
`invalid_request`, missing profiles return `unknown_profile`, and Firecracker
startup failures return `runtime_unavailable` with HTTP 503. Internal state-store
details are never exposed to clients.

Inspect all records or one record by ID:

```sh
curl http://127.0.0.1:8080/v1/vms
curl http://127.0.0.1:8080/v1/vms/VM_ID
```

The lifecycle service watches each tracked Firecracker process and changes its
stored state from `running` to `failed` as soon as it exits. Inspection also
rechecks liveness as a safety net. The jail remains owned by that record until
DELETE or service shutdown cleans it up.

Failed records include a stable `failure.reason`. Startup failures use
`runtime_start_failed`; unexpected exits use `runtime_exited` and include the
runtime PID plus either its exit code or terminating signal. Raw process errors
are not exposed.

Terminate a record by ID:

```sh
curl --request DELETE http://127.0.0.1:8080/v1/vms/VM_ID
```

Termination is idempotent. It records `stopping`, stops the supervised process,
removes the VM-specific jail, and then records `terminated`. A cleanup failure
returns `runtime_unavailable` with HTTP 503 and leaves the record in `stopping`
so another DELETE can retry it.

## Host configuration

`config.example.json` documents the Firecracker, jailer, runtime, and profile
paths, plus the `ip` and `iptables` binaries and private IPv4 pool used for
networking.
Configuration decoding is strict, and all paths must be absolute. Profile names
are the only boot-artifact selector exposed to API callers.

Use a persistent local filesystem for `runtime_dir`. The service locks its
private state directory for its lifetime and loads one JSON record per VM at
startup. A second process using the same runtime directory fails before
recovery. For older configurations, follow the
[upgrade instructions](docs/operations.md#upgrading-from-the-previous-store).

The required `limits` object declares host-wide ceilings for active VMs, total
vCPUs, total memory, and concurrent starts. Values are validated at startup and
enforced before a lifecycle record reserves capacity. Concurrent starts wait on
a context-aware gate. The VM ceiling cannot exceed the number of /30 guest
networks in the configured address pool.

The required `timeouts` object uses duration strings such as `"5s"` and
declares bounds for the full startup operation, API socket readiness, graceful
and forced process shutdown, cleanup/rollback work, HTTP request reads,
keep-alive idleness, and HTTP server shutdown. All durations must be positive.
`http_request_read` bounds reading a request, including its body, while
`http_idle` bounds an inactive keep-alive connection. No HTTP write deadline is
set because a synchronous create response can legitimately take the configured
startup duration. HTTP draining uses `server_shutdown` independently from VM
termination, whose outer budget is the sum of the graceful, forced, and cleanup
windows. If graceful HTTP draining reaches its deadline, fire-fuse force-closes
the remaining server connections before runtime cleanup.

The jailer identity must use a non-root UID and GID. Per-VM jail paths follow
`RUNTIME_DIR/FIRECRACKER_NAME/VM_ID/root`, with only that VM-specific directory
eligible for eventual cleanup.

Jail preparation copies the kernel read-only and creates a private writable
rootfs copy, so guest writes cannot alter the configured profile image. Partial
preparation is rolled back, while an existing VM directory is never overwritten.

The process launcher now constructs the jailer command, supervises the resulting
process without daemonizing it, and waits for a real Unix API socket. Early exit,
startup timeout, cancellation, and non-socket paths are reported distinctly.

The concrete supervisor composes profile resolution, jail preparation, process
launch, API boot, an in-memory process registry, and reverse-order rollback.
The executable loads this supervisor from `-config`; configuration validation
first checks structure, then verifies `/dev/kvm` access; enabled IPv4 forwarding;
executable Firecracker, jailer, `ip`, and `iptables` binaries; readable non-empty
boot images; a writable runtime directory; and permission to assign jail
ownership to the configured UID/GID before opening the HTTP listener.

The Firecracker package contains a tested HTTP client pinned to a Unix domain
socket. It handles JSON requests and bounded API error responses, but typed
commands now cover machine resources, boot source, a writable root drive, an
optional network interface, and `InstanceStart`. When supplied, the interface is
attached to an existing host TAP device immediately before the VM is started.

Pass `-listen` to use a different loopback address or port. Sending `SIGINT` or
`SIGTERM` stops accepting HTTP work, then concurrently terminates every tracked
microVM. HTTP draining and runtime cleanup use independently configured
deadlines.

The networking package now defines a tested TAP lifecycle boundary. It derives
15-byte-safe interface names from VM IDs, assigns the configured jail identity,
marks each link with a `fire-fuse:<vm-id>` alias, assigns the host-side /30
address, brings links up, rolls back partial creation, and treats missing-device
deletion as success. It also reserves collision-free
/30 subnets from a private IPv4 pool, giving each active VM stable host, guest,
and locally administered MAC addresses.

The supervisor now reserves an address, creates the TAP, and attaches it to
Firecracker before boot. It also installs outbound, established-return, and
masquerade rules for that guest. Termination and failed starts remove firewall
rules before deleting the TAP, releasing its address, and deleting its jail. It
tags every rule with a deterministic `fire-fuse:<tap-name>` iptables comment so
ownership can be inventoried without matching unrelated firewall policy. It
appends a static Linux `ip=` argument so a kernel built with IP autoconfiguration
support assigns the guest address and uses the host TAP address as its gateway.
Startup verifies that `/proc/sys/net/ipv4/ip_forward` is `1`; fire-fuse does not
mutate this host-wide kernel setting.

## Restart recovery policy

Startup cleans up interrupted runtimes before accepting new lifecycle requests;
it does not reattach to microVMs that survived a fire-fuse process crash. A live
recorded process is verified by PID, Linux boot ID, and process start time, then
terminated and observed through a Linux pidfd so PID reuse cannot redirect a
signal. Stale process identities are never signaled. Cleanup checkpoints each
released firewall, TAP, address, and jail resource in the VM's host record.
Incomplete recovery prevents the HTTP listener from opening. The service
derives jail and socket paths from trusted host configuration. Startup also
inventories the reserved jail directory and deterministic TAP namespace,
plus tagged rules in the `FORWARD` and `POSTROUTING` chains.
Unowned resources are reported and block startup, but are not automatically
deleted.
Candidate TAPs must have an alias whose VM ID derives that exact deterministic
interface name. Missing or mismatched aliases are reported as ambiguous, while
valid aliases without a durable record are reported as owned orphans.
Each VM directory contains a strict, versioned `fire-fuse-runtime.json`
manifest binding it to its derived VM ID. Missing, malformed, mismatched, and
symlinked manifests are treated as ambiguous rather than trusted as ownership.
An interrupted `starting` record with no recorded host-resource ownership is
marked `failed` with the stable `runtime_start_failed` reason, so it cannot
remain permanently queued or consume admission capacity after restart.

DNS configuration is intentionally outside the orchestrator's minimal scope.
Guest images may provide their own resolver configuration.
