# syntax=docker/dockerfile:1
# ffmpeg worker image for remote encode on OCI (E6 amd64 / A4 arm64)
# Build: docker buildx build --platform linux/amd64,linux/arm64 -t <registry>/ffmpeg-worker:<tag> --push .

FROM debian:bookworm-slim AS fetch
ARG TARGETARCH
RUN apt-get update && apt-get install -y --no-install-recommends curl xz-utils unzip ca-certificates \
    && rm -rf /var/lib/apt/lists/*
# BtbN static ffmpeg (GPL, libx265 included). Pin a release tag at build time and record `ffmpeg -version`.
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) FF_ARCH=linux64 ;; \
      arm64) FF_ARCH=linuxarm64 ;; \
      *) echo "unsupported arch: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://github.com/BtbN/FFmpeg-Builds/releases/download/latest/ffmpeg-master-latest-${FF_ARCH}-gpl.tar.xz" -o /tmp/ffmpeg.tar.xz; \
    mkdir -p /opt/ffmpeg; \
    tar -xJf /tmp/ffmpeg.tar.xz -C /opt/ffmpeg --strip-components=1; \
    /opt/ffmpeg/bin/ffmpeg -version | head -1
# rclone (native OCI Object Storage backend, instance principal auth)
ARG RCLONE_VERSION=v1.71.0
RUN set -eu; \
    curl -fsSL "https://downloads.rclone.org/${RCLONE_VERSION}/rclone-${RCLONE_VERSION}-linux-${TARGETARCH}.zip" -o /tmp/rclone.zip; \
    unzip -q /tmp/rclone.zip -d /tmp; \
    cp /tmp/rclone-${RCLONE_VERSION}-linux-${TARGETARCH}/rclone /usr/local/bin/rclone; \
    rclone version | head -1

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates jq \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /work
# ffprobe is not needed in the worker (duration is computed on the home side by enc.js); dropping it saves ~180MB.
COPY --from=fetch /opt/ffmpeg/bin/ffmpeg /usr/local/bin/
COPY --from=fetch /usr/local/bin/rclone /usr/local/bin/rclone
COPY runner.sh /usr/local/bin/runner.sh
RUN chmod +x /usr/local/bin/runner.sh && ffmpeg -version | head -1 && rclone version | head -1
WORKDIR /work
ENTRYPOINT ["/usr/local/bin/runner.sh"]
