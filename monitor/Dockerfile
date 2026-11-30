FROM debian:trixie-slim AS builder

RUN apt-get update &&\
    apt-get install -y --no-install-recommends build-essential cmake libboost-all-dev pkg-config ninja-build &&\
    apt-get clean &&\
    rm -rf /var/lib/apt/lists/*

RUN mkdir /build
WORKDIR /build

COPY ./src/ ./src/

RUN cmake -S ./src -B .
RUN cmake --build .

# The monitor is linked statically (see src/CMakeLists.txt), so the runtime
# image needs nothing but the binary. The runner images copy it out of here and
# run it inside their own distribution, which is why it must not depend on this
# builder's libc.
FROM scratch AS dist

COPY --from=builder /build/monitor /usr/bin/monitor

# The image is a carrier for the binary, not a runtime image: it has no shell,
# entrypoint or libc. It keeps a non-root default for consistency with the
# runner images, and the numeric id needs no /etc/passwd, which scratch lacks.
USER 10001:10001
