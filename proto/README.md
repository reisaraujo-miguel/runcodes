# RunCodes gRPC contract

`judge/v1/judge.proto` is the internal contract between the backend and the
judge. Both services import the generated Go package:

- backend: `github.com/runcodes-icmc/runcodes/proto/judge/v1`
- judge: `github.com/runcodes-icmc/runcodes/proto/judge/v1`

This module is versioned by the repository and consumed through a local
`replace` directive in both services, so there is one definition of the wire
contract instead of a copy per service.

## Regenerating

The generated files (`judge.pb.go`, `judge_grpc.pb.go`) are checked in, so
building either service does not require protoc. Regenerate after editing the
`.proto` with:

```bash
cd proto
make generate
```

The Makefile documents the required versions of `protoc` (33+),
`protoc-gen-go` (v1.36.x) and `protoc-gen-go-grpc` (v1.6.x). Commit the generated
files with the `.proto` change. Regeneration is manual, so a checked-in binding
can lag the `.proto` and still compile: keep them in sync in the same change.
The tests in both services exercise the generated types, so a wire-shape change
that breaks a service fails that service's CI job.

## Compatibility rules

Field numbers are the wire contract. Add fields instead of renumbering, and
never reuse a removed number. The backend treats an event type it does not know
as forward-compatible: it relays the envelope and logs the type for each event,
so a newer judge can add event types without breaking an older backend.

## Layout

```
proto/
├── go.mod
├── judge/v1/
│   ├── judge.proto          # service, RPCs, event messages
│   ├── judge.pb.go          # generated messages
│   ├── judge_grpc.pb.go     # generated service/client stubs
│   └── limits.go            # hand-written shared bounds (message size)
└── Makefile                 # `make generate`
```

`limits.go` is the one hand-written file in the generated package: it carries the
message-size bound both services must agree on, so they cannot drift.
