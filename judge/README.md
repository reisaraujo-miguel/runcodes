# Judge

The compute-only execution engine for RunCodes submissions. The judge claims
queued commits from PostgreSQL, reads source and test cases from SeaweedFS, runs
the matching language image with **rootless Podman**, grades the output, and
streams typed events to the backend over gRPC. It never writes results or
artifacts.

**Full documentation:** [Judge](https://reisaraujo-miguel.github.io/runcodes/services/judge.html)
· [Judge gRPC contract](https://reisaraujo-miguel.github.io/runcodes/api/judge.html)

## Build and run

```bash
cd judge
make build        # bin/judge
make test
make run
```

The build requires the Podman remote/storage opt-out tags handled by the
`Makefile`. The judge needs a rootless Podman socket and a writable shared
execution directory:

```bash
systemctl --user start podman.socket
mkdir -p ../exec && chmod 0777 ../exec
```

The backend ↔ judge contract lives in the shared `proto/` module at the
repository root (`proto/judge/v1/judge.proto`). The generated Go bindings are
checked in, so a normal build does not need `protoc`. After editing the
contract, regenerate them from the repository root:

```bash
make proto        # or: cd proto && make generate
```

Commit the regenerated bindings with the `.proto` change.

In Compose, the `judge-exec-init` service prepares `./exec` and the socket is
mounted automatically. Read the `/readyz` HTTP infrastructure probe (the gRPC
API is authenticated and meant for the backend) to confirm both dependencies:

```bash
curl -s http://localhost:9000/readyz
```

## Configuration

All configuration is environment-based; see [`judge/.env.example`](.env.example)
and the [configuration reference](https://reisaraujo-miguel.github.io/runcodes/reference/configuration.html#judge).
`JUDGE_AUTH_TOKEN` (or `RUNCODES_JUDGE_TOKEN`) is required for every
`JudgeService` gRPC call; the judge fails closed when it is unset. The standard
health service and the HTTP probes stay public.

Runner images default to
`ghcr.io/runcodes-icmc/runcodes-runner-<language>:latest`. Set
`JUDGE_IMAGE_REGISTRY`, `JUDGE_RUNNER_IMAGE_PREFIX` and
`JUDGE_RUNNER_IMAGE_TAG` to pull the same images from another namespace, or
`JUDGE_IMAGE_FORMAT` for a full template.

## Integration test

```bash
make integration
```

Starts ephemeral PostgreSQL and SeaweedFS containers and runs the real engine
against a real language image through rootless Podman. See the
[integration notes](integration/README.md).

## Layout

`internal/worker` claims and processes commits; `internal/api` serves the gRPC
`JudgeService` and the HTTP probes; `internal/podman` builds the container spec;
`internal/engine` runs and grades; `internal/events` is the replayable event hub;
`internal/language` maps file extensions to images.

## Related

- [Runner images & monitor](https://reisaraujo-miguel.github.io/runcodes/services/runners-and-monitor.html)
- [Architecture](https://reisaraujo-miguel.github.io/runcodes/guide/architecture.html)
- [Observability](https://reisaraujo-miguel.github.io/runcodes/observability/)
