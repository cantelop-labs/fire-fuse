# API and lifecycle contract

This document describes the behavior currently implemented by fire-fuse. It is
an operational contract, not a proposal for future endpoints.
The same contract is available as a machine-readable
[OpenAPI 3.1 specification](openapi.yaml).

## Transport and common behavior

The API is HTTP over a numeric loopback TCP address. The executable rejects
hostnames, wildcard addresses, non-loopback addresses, and port zero. There is
currently no remote TCP or Unix-socket listener and no authentication layer.

Every response includes `X-Request-ID`. A supplied value is preserved only if
it is 1–64 ASCII letters, digits, dots, underscores, or hyphens and begins with
a letter or digit; otherwise fire-fuse generates a new value. Request IDs
correlate API responses with the JSON completion log. They are not idempotency
keys.

API handlers return JSON followed by a newline and set
`Content-Type: application/json`. Router-generated responses, such as an
unmatched path or unsupported method, use Go's standard HTTP response format
and may be plain text.

## Resource representation

A microVM response has this shape:

```json
{
  "id": "vm-0123456789abcdef0123456789abcdef",
  "profile": "ubuntu-24",
  "vcpus": 1,
  "memory_mib": 256,
  "state": "running",
  "network": {
    "guest_ip": "172.16.0.2",
    "gateway_ip": "172.16.0.1",
    "subnet": "172.16.0.0/30",
    "guest_mac": "02:fc:ac:10:00:02"
  },
  "created_at": "2026-07-22T12:00:00Z",
  "updated_at": "2026-07-22T12:00:01Z"
}
```

The `network` field is omitted until boot has completed. It records the
guest-visible assignment and may remain in historical `failed` or `terminated`
records; its presence alone does not mean that a TAP device or runtime is
currently active.

Failed records include a stable, non-sensitive failure category:

```json
{
  "failure": {
    "reason": "runtime_exited",
    "runtime_exit": {
      "pid": 1234,
      "exit_code": 1
    }
  }
}
```

`failure.reason` is either `runtime_start_failed` or `runtime_exited`.
`runtime_exit` is present only when process-exit information is known. It
contains either `exit_code` or `signal`, never raw stderr or an internal error.

Host ownership data—including the live process's boot ID and start time, TAP
name, firewall ownership, jail identity, and cleanup checkpoints—is never
returned by the API. A sanitized numeric PID may appear only in historical
`runtime_exit` information.

## Endpoints

### Liveness

`GET /healthz` reports whether the HTTP process can serve a request.

| Status | Body |
| --- | --- |
| `200 OK` | `{"status":"ok"}` |

Liveness does not rerun host checks and does not guarantee that a microVM can
be started.

### Readiness

`GET /readyz` reruns host preflight and checks for a fatal lifecycle store
error. If a directory sync fails after a record replacement, the service
reports itself unavailable until restart.

| Status | Meaning |
| --- | --- |
| `200 OK` | Host prerequisites are currently available. |
| `503 Service Unavailable` | A prerequisite is unavailable; error code `not_ready`. |

Internal preflight details are logged by startup paths but are not exposed in
the readiness response.

### Create and start

`POST /v1/vms` accepts exactly one JSON object:

```json
{
  "profile": "ubuntu-24",
  "vcpus": 1,
  "memory_mib": 256
}
```

Unknown fields, malformed JSON, multiple JSON values, and bodies over 1 MiB are
rejected. `profile` must be nonblank; `vcpus` and `memory_mib` must each be at
least one. The named profile must exist in host configuration.

The operation reserves admission capacity, creates a durable `starting`
record, acquires and checkpoints host resources, boots Firecracker, and
durably transitions the record to `running`. It returns `202 Accepted` only
after all of those steps succeed. Although the status is 202, there is no
background start job for the caller to poll.

| Status | Error code | Meaning |
| --- | --- | --- |
| `202 Accepted` | — | Runtime booted and record is `running`. |
| `400 Bad Request` | `invalid_request` | JSON or requested VM shape is invalid. |
| `400 Bad Request` | `unknown_profile` | Profile is not configured. |
| `429 Too Many Requests` | `admission_limit` | A VM, total-vCPU, or total-memory limit prevents admission. |
| `503 Service Unavailable` | `runtime_unavailable` | Runtime validation, startup, or cleanup failed. |
| `500 Internal Server Error` | `internal_error` | Durable state could not be safely recorded or another internal failure occurred. |

The concurrent-start limit is different from the resource limits: an admitted
request waits for a start slot and remains bounded by its request/startup
context rather than immediately receiving `429`.

`POST /v1/vms` is not idempotent. Repeating a successful request creates
another VM with a new ID. A runtime failure after the `starting` record exists
normally leaves a durable `failed` record discoverable through the list
endpoint. If the failure is the state store itself, the last successful
checkpoint is retained and startup recovery resolves the interrupted record.

### List records

`GET /v1/vms` returns all durable records in stable ID order:

```json
{
  "items": []
}
```

Before returning a record believed to be `running`, the lifecycle service
rechecks runtime liveness. A process that exited is durably changed to `failed`
with reason `runtime_exited`.

| Status | Error code | Meaning |
| --- | --- | --- |
| `200 OK` | — | Records returned, including an empty list. |
| `500 Internal Server Error` | `internal_error` | Records could not be read or reconciled. |

### Inspect one record

`GET /v1/vms/{id}` returns one durable record and performs the same runtime
liveness reconciliation as the list endpoint.

| Status | Error code | Meaning |
| --- | --- | --- |
| `200 OK` | — | Record returned. |
| `404 Not Found` | `not_found` | No durable record has that ID. |
| `500 Internal Server Error` | `internal_error` | The record could not be read or reconciled. |

### Terminate runtime

`DELETE /v1/vms/{id}` moves a record through `stopping`, stops its supervised
process, releases firewall/TAP/address/jail ownership, and durably records
`terminated`. The historical record is retained.

Termination is idempotent: deleting an already `terminated` record returns the
same record with `200 OK`. A cleanup failure leaves the record in `stopping` so
a later DELETE or restart recovery can retry it.

| Status | Error code | Meaning |
| --- | --- | --- |
| `200 OK` | — | Runtime resources are released and state is `terminated`. |
| `404 Not Found` | `not_found` | No durable record has that ID. |
| `409 Conflict` | `invalid_state` | The record cannot be terminated from its stored state. |
| `503 Service Unavailable` | `runtime_unavailable` | Runtime shutdown or cleanup did not complete. |
| `500 Internal Server Error` | `internal_error` | A durable lifecycle update failed. |

## Error representation

Errors produced by API handlers use a stable code and a safe message:

```json
{
  "error": {
    "code": "not_found",
    "message": "microVM not found"
  }
}
```

Clients should branch on the HTTP status and `error.code`, not the human-facing
message. Internal errors, host paths, raw process errors, and preflight details
are deliberately excluded.

## Lifecycle states

| State | Meaning | Reserves admission capacity |
| --- | --- | --- |
| `starting` | Durable record exists and runtime acquisition or boot is in progress. | Yes |
| `running` | Firecracker boot completed and all runtime ownership is checkpointed. | Yes |
| `stopping` | Termination is in progress or cleanup needs retrying. | Yes |
| `failed` | Startup failed or a running Firecracker process exited. | Only while host resources remain owned |
| `terminated` | Runtime ownership was released; the historical record remains. | No |

Normal API-driven transitions are:

| From | To | Cause |
| --- | --- | --- |
| `starting` | `running` | Firecracker boot and durable activation succeed. |
| `starting` | `failed` | Startup or startup admission waiting fails. |
| `starting` | `stopping` | Termination begins. |
| `running` | `failed` | The supervised Firecracker process exits. |
| `running` | `stopping` | Termination begins. |
| `failed` | `stopping` | Remaining ownership is being cleaned. |
| `stopping` | `terminated` | Process shutdown and resource cleanup succeed. |

`terminated` is terminal. There is no API to restart an existing record or to
delete lifecycle history.

## Durability and restart guarantees

- The host atomically replaces `<runtime_dir>/.fire-fuse-state/<vm-id>.json`
  on each lifecycle change or runtime ownership checkpoint. These records
  survive jail removal and contain no guest disk data.
- Each host resource acquisition and release is checkpointed, so cleanup can
  resume after interruption.
- Startup recovery runs before the HTTP listener opens. It cleans surviving or
  stale runtimes rather than reattaching to them.
- A recorded process is signaled only after PID, Linux boot ID, and process
  start time match. PID reuse therefore does not redirect termination.
- A `starting` record without resource ownership becomes `failed` with
  `runtime_start_failed`. A `stopping` record without ownership becomes
  `terminated`.
- A record with remaining ownership is moved to `stopping`, cleaned, and then
  moved to `terminated`.
- Incomplete recovery or positively identified/ambiguous orphan resources block
  service startup. Orphan inventory is read-only; discovered resources are
  reported, not automatically deleted.
- fire-fuse does not guarantee guest continuity across an orchestrator restart.

## Service shutdown guarantees

On SIGINT or SIGTERM, fire-fuse first drains the HTTP server using the configured
server-shutdown deadline. If draining times out, remaining connections are
force-closed. It then uses a separate runtime budget and concurrently terminates
all non-terminated records.

A termination or state-store failure causes a nonzero service exit. Durable
checkpoints remain available for cleanup-on-restart; shutdown does not claim
success merely because its deadline elapsed.
