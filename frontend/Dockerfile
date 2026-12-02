FROM oven/bun:1.4.5-alpine AS builder

WORKDIR /app

# Caddy serves the API same-origin, so the SPA calls the relative /api path by
# default. Set VITE_API_ENDPOINT to an absolute URL only for split deployments.
ARG VITE_API_ENDPOINT=""
ARG VITE_CONTACT_DISCLAIMER_HTML=""
ARG VITE_CONTACT_EMAIL=""
# Browser telemetry is opt-in at build time. The Compose observability overlay
# sets these args; a plain `docker compose up` leaves tracing disabled.
ARG VITE_OTEL_ENABLED="false"
ARG VITE_OTEL_EXPORTER_OTLP_ENDPOINT=""
ARG VITE_OTEL_SERVICE_NAME="runcodes-frontend"
ARG VITE_OTEL_SERVICE_VERSION="dev"
ARG VITE_DEPLOYMENT_ENVIRONMENT="development"
ARG VITE_OTEL_TRACES_SAMPLER_ARG="0.1"
ENV VITE_API_ENDPOINT=$VITE_API_ENDPOINT
ENV VITE_CONTACT_DISCLAIMER_HTML=$VITE_CONTACT_DISCLAIMER_HTML
ENV VITE_CONTACT_EMAIL=$VITE_CONTACT_EMAIL
ENV VITE_OTEL_ENABLED=$VITE_OTEL_ENABLED
ENV VITE_OTEL_EXPORTER_OTLP_ENDPOINT=$VITE_OTEL_EXPORTER_OTLP_ENDPOINT
ENV VITE_OTEL_SERVICE_NAME=$VITE_OTEL_SERVICE_NAME
ENV VITE_OTEL_SERVICE_VERSION=$VITE_OTEL_SERVICE_VERSION
ENV VITE_DEPLOYMENT_ENVIRONMENT=$VITE_DEPLOYMENT_ENVIRONMENT
ENV VITE_OTEL_TRACES_SAMPLER_ARG=$VITE_OTEL_TRACES_SAMPLER_ARG

COPY bun.lock package.json ./
RUN bun install --frozen-lockfile

COPY . .
RUN bun -b run build

# The published caddy:2.11.9-alpine binary was compiled with an older Go
# toolchain and an x/net version with a known HTTP/2 DoS. Rebuild the same
# Caddy release with the current Go toolchain, the fixed x/net and the fixed
# go-jose v4. Caddy still links go-jose v3 through its internal PKI/ACME server;
# upstream has no fixed v3 release, so that finding is scoped in .trivyignore.yaml.
#
# x/crypto is pinned to a commit that carries the fix for the advisory Trivy
# reports on the released versions; replace the pseudo-version with the first
# release that includes it and drop this line.
FROM caddy:2.11.9-builder-alpine AS caddy-builder

RUN CGO_ENABLED=0 xcaddy build v2.11.9 \
    --replace golang.org/x/net=golang.org/x/net@v0.62.0 \
    --replace github.com/go-jose/go-jose/v4=github.com/go-jose/go-jose/v4@v4.1.9 \
    --replace golang.org/x/crypto=golang.org/x/crypto@v0.58.1-0.20261009181718-2f1f834330b2 \
    --output /usr/bin/caddy

# The runtime image is scratch, so the capability must be set here, where a
# shell and setcap still exist. The official builder image installs libcap and
# normally has xcaddy set the capability on its output; apply it explicitly so
# a change in that default cannot silently leave the non-root Caddy unable to
# bind 80/443 (TCP) and 443/udp (HTTP/3).
RUN setcap cap_net_bind_service=+ep /usr/bin/caddy && \
    getcap /usr/bin/caddy | grep -q cap_net_bind_service

# The capability is an extended attribute, and a builder that does not preserve
# it across COPY --from would silently publish an image whose non-root Caddy
# cannot bind 80/443 or 443/udp. Copy the binary into a fresh stage and check it
# there.
# BuildKit and Buildah preserve the attribute; the legacy Docker builder does
# not.
FROM caddy-builder AS caddy-runtime

COPY --from=caddy-builder /usr/bin/caddy /tmp/caddy
RUN getcap /tmp/caddy | grep -q cap_net_bind_service || { \
        echo "error: COPY --from dropped cap_net_bind_service; build with BuildKit or Buildah" >&2; \
        exit 1; \
    }

# A scratch image cannot create these paths at build time. Caddy stores
# certificates under /data and its autosave file under /config; a named volume
# inherits the ownership of its image path when it is first created, and a
# relocated bind mount is chowned by Compose's :U suffix. The predecessor
# Alpine image created the caddy system user as UID 100, GID 101 (the first free
# system ids after the base image's GID 100 `users` group), so keeping that
# identity lets existing volumes and mounts keep working. /tmp is here because
# scratch has no temporary directory; /tmp/.keep makes the empty directory
# copyable.
FROM alpine:3.24 AS dirs

RUN mkdir -p /data/caddy /config/caddy /tmp && \
    touch /tmp/.keep && \
    chown -R 100:101 /data /config /tmp && \
    chmod 0700 /data /data/caddy /config /config/caddy && \
    chmod 1777 /tmp

FROM scratch AS dist

COPY --from=caddy-builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=caddy-runtime /tmp/caddy /usr/bin/caddy

COPY --from=dirs --chown=100:101 /data /data
COPY --from=dirs --chown=100:101 /config /config
COPY --from=dirs --chown=100:101 /tmp /tmp

COPY --from=builder /app/dist /usr/share/caddy

COPY Caddyfile /etc/caddy/Caddyfile

# Caddy runs unprivileged; cap_net_bind_service on the binary lets it bind the
# privileged HTTP/HTTPS ports without a shell or a setuid helper. HOME is not
# needed because all three XDG directories are set, and the Go binary embeds
# timezone data (cmd/caddy imports time/tzdata), so neither /etc/passwd nor
# /usr/share/zoneinfo is required.
USER 100:101

ENV CADDY_VERSION=v2.11.9 \
    XDG_CONFIG_HOME=/config \
    XDG_DATA_HOME=/data \
    XDG_CACHE_HOME=/tmp/caddy

EXPOSE 80
EXPOSE 443
# HTTP/3 is QUIC over UDP, on the same port as HTTPS. Deployments must publish
# this port for browsers to use it; see the Compose files and deploy/ansible.
EXPOSE 443/udp
EXPOSE 2019

ENTRYPOINT ["/usr/bin/caddy"]
CMD ["run", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"]
