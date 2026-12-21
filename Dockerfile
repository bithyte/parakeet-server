# whisper.cpp is pinned to v1.9.6. Its include/parakeet.h is byte-identical to
# the v1.9.5 header used for development (checked with diff), so every function
# and struct field internal/parakeet binds is unchanged.
#
# BACKEND=vulkan (default) builds the Vulkan ggml backend; BACKEND=cpu builds
# CPU only and the runtime image drops the Vulkan packages.

ARG BACKEND=vulkan
# The two CMAKE_*RPATH flags make the whisper.cpp libs find each other (the
# backend libs are NEEDED by libggml) from /app/lib instead of the build tree.

FROM ubuntu:24.04@sha256:541f4bc68ba6724c7bbf055e3f8e9fd1be134f690a5521a22e7904249ed82f09 AS build
ARG BACKEND
ARG WHISPER_CPP_TAG=v1.9.6
RUN apt-get update && apt-get install -y --no-install-recommends \
        build-essential ca-certificates cmake git glslc libvulkan-dev spirv-headers \
    && rm -rf /var/lib/apt/lists/*
COPY --from=golang:1.24@sha256:d2d2bc1c84f7e60d7d2438a3836ae7d0c847f4888464e7ec9ba3a1339a1ee804 /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH GOTOOLCHAIN=local
RUN git clone --depth 1 --branch "$WHISPER_CPP_TAG" https://github.com/ggml-org/whisper.cpp /opt/whisper.cpp
WORKDIR /opt/whisper.cpp
RUN cmake -B build \
        -DBUILD_SHARED_LIBS=ON \
        -DGGML_NATIVE=OFF \
        -DGGML_VULKAN=$([ "$BACKEND" = vulkan ] && echo ON || echo OFF) \
        -DWHISPER_BUILD_EXAMPLES=OFF \
        -DWHISPER_BUILD_TESTS=OFF \
        -DCMAKE_BUILD_WITH_INSTALL_RPATH=ON \
        -DCMAKE_INSTALL_RPATH='$ORIGIN' \
    && cmake --build build --config Release -j"$(nproc)" --target parakeet

WORKDIR /src
COPY go.mod Makefile ./
COPY cmd ./cmd
COPY internal ./internal
RUN make build WHISPER_CPP_DIR=/opt/whisper.cpp RPATH='$$ORIGIN/../lib'
RUN mkdir -p /out/bin /out/lib \
    && cp bin/parakeet-server /out/bin/ \
    && find /opt/whisper.cpp/build -name 'lib*.so*' -exec cp -a {} /out/lib/ \;

FROM ubuntu:24.04@sha256:541f4bc68ba6724c7bbf055e3f8e9fd1be134f690a5521a22e7904249ed82f09
ARG BACKEND
RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg libgomp1 \
    && if [ "$BACKEND" = vulkan ]; then apt-get install -y --no-install-recommends libvulkan1 mesa-vulkan-drivers; fi \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/bin /app/bin
COPY --from=build /out/lib /app/lib
# HOME is only where mesa puts its shader cache; /tmp is a tmpfs when run read-only.
ENV HOME=/tmp
USER 65534
ENTRYPOINT ["/app/bin/parakeet-server"]
