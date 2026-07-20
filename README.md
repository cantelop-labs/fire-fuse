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

The project is being built in small, reviewable commits. The current commit only
establishes the Go module and repository conventions; it does not run a service
or modify host networking.
