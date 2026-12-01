FROM golang:1.27.4-alpine3.24 AS builder

# The backend and the judge share the gRPC contract module in proto/, so this
# image is built from the repository root; see .dockerignore for the context.
WORKDIR /src/

COPY proto/go.mod proto/go.sum ./proto/
COPY judge/go.mod judge/go.sum ./judge/

WORKDIR /src/judge/

RUN go mod download

COPY proto/ /src/proto/
COPY judge/ /src/judge/

# The podman bindings need these opt-out tags: without them the local storage
# drivers require gpgme/btrfs development headers.
ARG TAGS="remote containers_image_openpgp exclude_graphdriver_btrfs exclude_graphdriver_overlay exclude_graphdriver_devicemapper exclude_graphdriver_zfs btrfs_noversion"

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -tags "$TAGS" -o judge .

FROM scratch AS runner

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /src/judge/judge /app/judge

# The image defaults to a numeric unprivileged user (no /etc/passwd is needed).
# Compose overrides it with the host UID/GID -- or root, by default -- because
# the judge must reach the rootless podman socket and the shared exec directory.
USER 10001:10001

WORKDIR /app/

# The gRPC API and the HTTP health probes share this port (see internal/api).
EXPOSE 9000

ENTRYPOINT ["/app/judge"]
