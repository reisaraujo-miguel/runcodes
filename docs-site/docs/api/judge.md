---
title: Judge API
description: Internal gRPC contract between the backend and the judge — readiness, wake, typed event stream and HTTP probes.
---

# Judge API

The judge exposes one internal service, `runcodes.judge.v1.JudgeService`, over
gRPC. It is not part of the public product API: the backend proxies what users
need and the judge port is never public. The backend still serves the browser
SSE stream; only the backend ↔ judge hop is gRPC.

The contract lives in [`proto/judge/v1/judge.proto`](https://github.com/reisaraujo-miguel/runcodes/blob/main/proto/judge/v1/judge.proto)
(proto package `runcodes.judge.v1`). It is a shared Go module,
`github.com/runcodes-icmc/runcodes/proto`, that both services import through a
local `replace` directive. The generated Go bindings are checked in; after
editing the `.proto`, regenerate them with `make proto` (or `cd proto && make
generate`) and commit the result.

## Transport and target

gRPC runs plaintext over HTTP/2 on the judge's existing port. In Compose that is
`judge:9000`; the four-machine deployment uses `<compute private ip>:9000`. The
backend configures the target with `RUNCODES_JUDGE_ADDR`, which is a gRPC target
(`host:port`, or any target the resolver understands, such as
`dns:///judge:9000`). The legacy `RUNCODES_JUDGE_URL` is accepted as a fallback
and its `http(s)` scheme and trailing slash are stripped. The port never
changes, and there is no TLS: the shared token authenticates callers on a
loopback or private network, exactly as it did when the API was HTTP.

The same port also serves the HTTP liveness and readiness probes through a
protocol multiplexer (cmux): HTTP/2 requests with `content-type: application/grpc`
go to the gRPC server and HTTP/1.1 requests go to the probe handler.

| RPC | Request | Response | Purpose |
| --- | --- | --- | --- |
| `runcodes.judge.v1.JudgeService/Ready` | `ReadyRequest{}` | `ReadyResponse{status}` | PostgreSQL and Podman are reachable |
| `runcodes.judge.v1.JudgeService/Wake` | `WakeRequest{commit_id}` | `WakeResponse{commit_id, accepted}` | nudge the durable queue |
| `runcodes.judge.v1.JudgeService/Events` | `EventsRequest{commit_id, from_seq}` | stream of `Event` | replayable per-commit event log |
| `grpc.health.v1.Health/Check` | `HealthCheckRequest` | `HealthCheckResponse` | standard gRPC health, public |

Both peers raise gRPC's 4 MiB default message size to 16 MiB, because a
`case_result` carries the student's own output and can be large.

## Authentication

Every `JudgeService` RPC requires gRPC metadata:

```text
authorization: Bearer <JUDGE_AUTH_TOKEN>
```

The token is shared with the backend (`RUNCODES_JUDGE_TOKEN`). The judge compares
it in constant time. The standard `grpc.health.v1.Health` service and the HTTP
probes are deliberately public: they report process-level status and reveal
nothing about submissions.

If no token is configured, the judge **fails closed**: every `JudgeService` RPC
returns `Unavailable` with a message naming the missing configuration. A
local-only instance can opt out with `JUDGE_ALLOW_INSECURE=true`, which logs a
warning at startup. A missing or wrong token returns `Unauthenticated`.

| gRPC status | Meaning |
| --- | --- |
| `OK` | success |
| `InvalidArgument` | `commit_id` is not a positive integer (`Wake`, `Events`) |
| `Unauthenticated` | missing or invalid bearer token |
| `Unavailable` | no token configured (fail closed), a readiness dependency failed (`Ready`), or the judge cannot be reached |

`Ready` names the failed dependency in the status message: `database unavailable`
or `podman unavailable`.

## `Ready`

Checks the two dependencies a submission needs — **PostgreSQL** and **Podman** —
with a 3-second deadline. Success returns `status: "ok"`; a failure is the
`Unavailable` status described above, not a field in the response.

The backend calls `Ready` before registering a submission, so a judge that
cannot run anything never receives a queued commit. Both legs are deliberately
cheap: PostgreSQL is a `Ping`, and Podman is the API handshake, not `podman
info`. Readiness runs every few seconds and also gates every submission, so it
must not exec conmon or the OCI runtime. `system.Version` reads like a ping in
the client bindings, but the podman server implements that endpoint as the full
info path; it cost ~700ms per probe in production and was the slowest route on
both services.

## `Wake`

Idempotent wake-up. `WakeRequest` carries the commit id; the response echoes it
with `accepted: true`.

```proto
message WakeRequest {
  int64 commit_id = 1;
}

message WakeResponse {
  int64 commit_id = 1;
  bool accepted = 2;
}
```

The call only nudges the poll loop; the durable PostgreSQL queue does the real
work, so a lost wake-up merely delays the run until the next poll. The commit id
must be positive (`InvalidArgument` otherwise), and the RPC does not verify that
the commit exists.

## `Events`

A server stream of typed `Event` messages for one commit, consumed by the
backend and rendered into the browser's SSE frames.

```proto
message EventsRequest {
  int64 commit_id = 1;
  int64 from_seq = 2;
}
```

The judge replays the events it still retains after `from_seq`, then streams
live events as they are published. `from_seq` is the resume cursor: `0` replays
the whole retained log. The stream ends after the terminal `finished` event (or
cleanly when the commit has no further events to report).

### Resumption and retention

`Event.seq` is a per-commit, monotonically increasing sequence number. The
backend persists each event and reconnects with the last sequence it stored, so
a dropped connection neither loses nor duplicates an event; it also drops a
replayed frame whose `seq` it has already persisted.

The judge keeps a bounded in-memory log per commit: at most 1024 frames and
16 MiB of encoded events. Older frames are evicted first. A finished commit is
reclaimed after `JUDGE_EVENT_RETENTION` (default 10m), and a commit whose run
crashed before `finished` is reclaimed after the same period. A subscription
that arrives after the log was evicted gets no replay; the backend then relies
on its own persisted state.

Only `finished` is terminal. `error` is a diagnostic, not an end marker: the
judge always follows it with `finished`, which carries the real status. `alert`
is likewise not terminal.

## Event messages

Every event is one `Event` envelope with a `oneof` payload. `type` carries the
event name and determines which payload is set.

| `type` | Payload | Purpose |
| --- | --- | --- |
| `status` | `StatusEvent` | commit status transition |
| `compilation` | `CompilationEvent` | compilation finished |
| `case_result` | `CaseResultEvent` | verdict for one test case |
| `timings` | `TimingsEvent` | phase timings for the run |
| `artifact` | `ArtifactEvent` | generated-file upload state |
| `finished` | `FinishedEvent` | terminal, authoritative result |
| `error` | `ErrorEvent` | diagnostic; not terminal |
| `alert` | `AlertEvent` | operational condition; not terminal |

```proto
message Event {
  string type = 1;
  int64 commit_id = 2;
  int64 seq = 3;

  oneof payload {
    StatusEvent status = 4;
    CompilationEvent compilation = 5;
    CaseResultEvent case_result = 6;
    TimingsEvent timings = 7;
    ArtifactEvent artifact = 8;
    FinishedEvent finished = 9;
    ErrorEvent error = 10;
    AlertEvent alert = 11;
  }
}
```

A backend that does not know an event type relays the envelope and logs the
type, so a newer judge can add types without breaking an older backend.

### `StatusEvent`

| Field | Type | Meaning |
| --- | --- | --- |
| `status` | string | `compiling` or `running` |
| `at` | `google.protobuf.Timestamp` | when the transition happened |

### `CompilationEvent`

| Field | Type | Meaning |
| --- | --- | --- |
| `compiled` | bool | whether the submission compiled |
| `message` | string | compiler output summary |
| `error` | string | compiler error, empty on success |
| `at` | `google.protobuf.Timestamp` | when compilation ended |

### `CaseResultEvent`

| Field | Type | Meaning |
| --- | --- | --- |
| `test_case_id` | int64 | database id of the test case |
| `cpu_time` | double | measured CPU time in seconds |
| `wall_time` | double | monitored command's wall clock in seconds |
| `mem_usage` | int64 | sampled peak memory in bytes, or `-1` when unavailable |
| `status` | string | `correct`, `bad_formatted_output` or `killed_with_signal` |
| `reason` | string | why an interrupted case produced no verdict (`timeout`, `cpu_limit`, `memory_limit`, `stack_limit`, `file_size_limit`, `signal`, `monitor_error`, `output_error`, `server_error`) |
| `status_message` | string | human-readable explanation of the verdict |
| `user_output` | string | the student's output, when the case is not hidden |
| `user_output_type` | string | rendering hint for `user_output` |
| `error_message` | string | runtime or harness diagnostic |

`cpu_time` is measured CPU time (container cgroup, with a direct-child rusage
fallback); `wall_time` is the monitored command's wall clock. The exercise's
`cpu_time_limit_seconds` remains a wall-clock timeout. `mem_usage` is the
sampled peak memory in bytes, or `-1` when the host does not expose a readable
memory controller. The monitor samples the container cgroup `memory.current`
every 10 ms; it is a comparison signal, not pure RSS.

### `TimingsEvent` and `PhaseTiming`

```proto
message TimingsEvent {
  repeated PhaseTiming phases = 1;
}
```

| `PhaseTiming` field | Type | Meaning |
| --- | --- | --- |
| `phase` | string | phase name |
| `duration_ms` | int64 | wall time |
| `cpu_ms` | optional int64 | measured CPU time, for the compile phase |
| `mem_peak_bytes` | optional int64 | measured peak memory, for the compile phase |
| `started_at` | `google.protobuf.Timestamp` | phase start |
| `finished_at` | `google.protobuf.Timestamp` | phase end |
| `source` | string | `judge`, `monitor` or `harness` |
| `detail` | `google.protobuf.Struct` | optional phase metadata |

`phase` is one of the `commit_phase_t` values (`queue`, `workspace_prepare`,
`source_download`, `source_resolve`, `compilation_files`, `test_cases`,
`test_case_files`, `container_config`, `image_ensure`, `container_create`,
`container_start`, `startup`, `compile`, `run`, `grade`, `artifact`).
`cpu_ms` and `mem_peak_bytes` are present for the compile phase, from the compile
monitor; case-level memory arrives in `case_result` instead. The image phase
carries `pulled` in `detail`, so product statistics can separate cold pulls from
warm starts. `timings` is sent immediately before the terminal `finished`, so
the timings stay durable even when grading later fails. A judge that crashes
before publishing timings leaves the run without them, which the statistics
report shows as missing coverage.

### `ArtifactEvent`

| Field | Type | Meaning |
| --- | --- | --- |
| `kind` | string | artifact kind; `output` today |
| `url` | string | backend endpoint that lists the files |
| `test_case_id` | int64 | test case that generated them; absent on the run-level event |
| `state` | string | upload state; absent on the run-level event |
| `reason` | string | stable failure reason |
| `limit_bytes` | int64 | the limit involved, when the failure is about a size cap |

The event announces generated files. Per-case events carry `test_case_id` and a
`state`:

| State | Meaning | Client |
| --- | --- | --- |
| `pending` | the case generated files and they are being uploaded | show a placeholder where the download link will appear |
| `ready` | the upload finished and the listing grew | re-read the listing at `url` |
| `failed` | the upload was refused or failed | show the reason; there will be no link |

A `failed` event also carries a stable `reason` and, when the reason is about a
limit, `limit_bytes`. Current reasons are `commit_artifact_budget_exceeded`,
`file_too_large`, `upload_failed`, `storage_unavailable`, `upload_interrupted`
and `nothing_to_publish`.

The judge does not serve the files. It uploads them to the
`<prefix>-outputfiles` bucket as the run advances, and the backend lists and
streams them for the author:

| Event | Stored key |
| --- | --- |
| a case reports `case.done` | `<commit>/test_v2_<case number>/<relative path>` |
| the run ends | `<commit>/outputfiles/<relative path>` |

Files are moved out of the workspace, so only the current case's files are on
disk at any moment. Each file is bounded by the case's own file-size limit, which
the monitor already turns into a kernel limit (`RLIMIT_FSIZE`): the harness
collects whatever the program wrote, with no fixed cutoff of its own. The bound
is per case, never shared by the run, so one case writing a large file does not
stop the following cases' files from being published. A case configured without
a limit falls back to `JUDGE_MAX_ARTIFACT_BYTES`, which is also the bound for
files written outside any case's directory. The runner's internal reports
(`compilation.*`, per-case `.output`, `.error`, `.monitor_out`, `.monitor_err`)
are excluded, and only regular files are read: a symlink planted in the
workspace is never followed.

Files are stored under `test_<number>/`, where `<number>` is the case's 1-based
position in the exercise (not its database id). The terminal `finished` event is
sent after the publisher drains, so every `ready` and `failed` event is delivered
before the stream closes; clients do not poll for late uploads. The run-level
event (files written outside a case's directory) has no `test_case_id` and no
`state`.

### `FinishedEvent`

| Field | Type | Meaning |
| --- | --- | --- |
| `status` | string | `completed`, `uncompleted`, `compilation_error`, `server_error` or `timeout` |
| `num_correct_cases` | int64 | number of exactly correct cases |
| `score` | double | percentage in `[0, 100]` |
| `compilation_message` | string | compiler summary |
| `compilation_error` | string | compiler error |
| `started_at` | `google.protobuf.Timestamp` | run start |
| `finished_at` | `google.protobuf.Timestamp` | run end |

`finished` is the terminal, authoritative result and ends the stream.

### `ErrorEvent`

| Field | Type | Meaning |
| --- | --- | --- |
| `message` | string | diagnostic for a failed run |

`error` is a diagnostic, not terminal: the judge always follows it with
`finished`, which carries the real status (for example `timeout`).

### `AlertEvent`

| Field | Type | Meaning |
| --- | --- | --- |
| `severity` | string | `warning` or `critical` |
| `code` | string | stable identifier a dashboard can group by |
| `message` | string | operator-facing explanation |
| `details` | `google.protobuf.Struct` | structured context |

An `alert` is an operational condition the administrators have to see; it is not
terminal, and the run still ends with `finished`. The backend records it in
`system_alerts` — once per `(commit_id, code)`, so a replayed event is harmless —
shows it in the admin panel and emails every confirmed administrator. The judge
sends one code today, `startup_timeout`, when the container does not print its
first milestone (`compilation.start`, or `run.start` for an interpreted language)
within `JUDGE_STARTUP_WAIT`; that run ends as `server_error`.

## HTTP health probes

Two HTTP/1.1 endpoints share the gRPC port. They are public **infrastructure
probes** used by orchestrators, the Prometheus blackbox exporter and the Ansible
deployment; they are not part of the application contract.

| Method | Path | Response |
| --- | --- | --- |
| `GET` | `/healthz` | `200` with `text/plain` body `ok`; checks nothing else |
| `GET` | `/readyz` | `200` with `{"status":"ok"}`, or `503` with `{"status":"database unavailable"}` / `{"status":"podman unavailable"}` |

`/readyz` performs the same PostgreSQL and Podman check as the `Ready` RPC with
the same 3-second budget. The judge image is `scratch` and does not implement a
Docker `HEALTHCHECK`; Compose reports the container as running, not as healthy.
The Ansible deployment does not declare success until `/readyz` returns `200`.

## Contract with the backend

| Direction | Mechanism | Durability |
| --- | --- | --- |
| backend → judge | `Ready` unary RPC before a submission | required |
| backend → judge | `Wake` unary RPC | best effort; the queue is durable |
| judge → backend | `Events` server stream (backend subscribes) | replayable in memory for `JUDGE_EVENT_RETENTION` |
| both | PostgreSQL `commits` row | durable |

The browser contract is unchanged: the backend's
`GET /api/v1/submissions/{id}/events` still emits SSE with the same JSON frame
shape, and the generated-file listing is still pushed over the output WebSocket.
The backend re-renders each typed protobuf event into those frames; the browser
never talks to the judge.

The judge writes **only the claim** to `commits`. Every other write is the
backend's. This split is what lets the judge be replaced or scaled without
inventing a second source of truth.

## Related pages

- [Judge service](../services/judge.md)
- [Submissions & events API](./submissions.md)
- [Architecture](../guide/architecture.md)
