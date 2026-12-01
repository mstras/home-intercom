# syntax=docker/dockerfile:1

# ---------------------------------------------------------------------------
# Server: static Go binary, cross-compiled on the build host (no QEMU).
# ---------------------------------------------------------------------------
FROM --platform=$BUILDPLATFORM golang:1-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ARG VCS_REF=dev
WORKDIR /src
COPY server/ ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VCS_REF}" -o /out/home-intercom .

# ---------------------------------------------------------------------------
# Runtime: ffmpeg (transcoding, chimes) + espeak-ng (built-in text-to-speech)
# ---------------------------------------------------------------------------
FROM alpine:3

ARG VCS_REF
LABEL org.opencontainers.image.title="home-intercom" \
      org.opencontainers.image.description="Whole-home intercom: announcements to Cast/Sonos/DLNA speakers and WebRTC calls between phones and room stations" \
      org.opencontainers.image.source="https://github.com/mstras/home-intercom" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.revision="${VCS_REF}"

# hadolint ignore=DL3018
RUN apk add --no-cache ffmpeg espeak-ng tzdata ca-certificates \
 && mkdir -p /config

COPY --from=build /out/home-intercom /usr/local/bin/home-intercom
COPY LICENSE /usr/share/doc/home-intercom/

ENV CONFIG_DIR=/config \
    INTERCOM_PORT=8090
VOLUME /config

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
  CMD ["home-intercom", "healthcheck"]

ENTRYPOINT ["home-intercom"]
CMD ["serve"]
