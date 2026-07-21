# fire-fuse

`fire-fuse` is a deliberately small, single-host orchestrator for Firecracker
microVMs. It will expose a narrow HTTP API for starting, inspecting, and
terminating microVMs without introducing a cluster scheduler.

## Initial scope

The first implementation targets one Linux host with KVM and will own:

- Firecracker process supervision;
- per-VM runtime state;
- configuration through Firecracker's Unix socket;
- TAP-device allocation and cleanup; and
- a small, idempotent HTTP API.

## Run locally

```sh
go run ./cmd/fire-fuse
```

The server listens on `127.0.0.1:8080` by default. Its first endpoint reports
whether the HTTP process is alive:

```sh
curl http://127.0.0.1:8080/healthz
```

To record a new microVM request:

```sh
curl --request POST http://127.0.0.1:8080/v1/vms \
  --header 'Content-Type: application/json' \
  --data '{"profile":"ubuntu-24","vcpus":1,"memory_mib":256}'
```

The API returns `202 Accepted` and a record in the `starting` state. At this
stage that record is held only in memory; no Firecracker process is launched.

Inspect all records or one record by ID:

```sh
curl http://127.0.0.1:8080/v1/vms
curl http://127.0.0.1:8080/v1/vms/VM_ID
```

Terminate a record by ID:

```sh
curl --request DELETE http://127.0.0.1:8080/v1/vms/VM_ID
```

Termination is idempotent. Until process supervision is implemented, this only
advances the stored lifecycle through `stopping` to `terminated`.

The lifecycle package now defines an idempotent supervisor boundary for starting
and stopping host runtimes. It is tested with a fake but is not connected to the
HTTP creation path yet, so creating a record still leaves it in `starting`.

## Host configuration

`config.example.json` documents the host-owned Firecracker, jailer, runtime, and
profile paths. Configuration decoding is strict, and all paths must be absolute.
Profile names are the only boot-artifact selector exposed to API callers.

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
launch, API boot, an in-memory process registry, and reverse-order rollback. It
is not wired into the HTTP lifecycle yet.

The configuration loader is not wired into the executable yet. It validates
structure but intentionally does not check host file existence at this stage.

The Firecracker package contains a tested HTTP client pinned to a Unix domain
socket. It handles JSON requests and bounded API error responses, but typed
commands now cover machine resources, boot source, a writable root drive, and
`InstanceStart`. Networking is intentionally not part of the boot sequence yet.

Pass `-listen` to use a different address. Sending `SIGINT` or `SIGTERM` starts a
graceful shutdown with a five-second deadline.

The service does not manage Firecracker or modify host networking yet.
