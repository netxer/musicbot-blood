# syntax=docker/dockerfile:1
FROM golang:1.26-bookworm AS builder

ARG TARGETARCH

RUN --mount=type=cache,id=apt-cache-builder-${TARGETARCH},target=/var/cache/apt,sharing=locked \
	--mount=type=cache,id=apt-lib-builder-${TARGETARCH},target=/var/lib/apt,sharing=locked \
	apt-get update && apt-get install -y --no-install-recommends \
	gcc \
	pkg-config \
	libopus-dev \
	libopusfile-dev

WORKDIR /src

COPY go.mod go.sum* ./
RUN go mod download && \
	CGO_ENABLED=1 go build -trimpath \
		modernc.org/sqlite \
		github.com/disgoorg/disgo \
		github.com/disgoorg/disgo/bot \
		github.com/disgoorg/disgo/cache \
		github.com/disgoorg/disgo/discord \
		github.com/disgoorg/disgo/events \
		github.com/disgoorg/disgo/gateway \
		github.com/disgoorg/disgo/voice \
		github.com/disgoorg/snowflake/v2 \
		github.com/thomas-vilte/dave-go/session \
		github.com/coder/websocket

COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/musicbot ./cmd/musicbot

FROM debian:bookworm-slim

ARG TARGETARCH
ENV DEBIAN_FRONTEND=noninteractive

COPY --from=denoland/deno:bin /deno /usr/local/bin/deno

RUN --mount=type=cache,id=apt-cache-runtime-${TARGETARCH},target=/var/cache/apt,sharing=locked \
	--mount=type=cache,id=apt-lib-runtime-${TARGETARCH},target=/var/lib/apt,sharing=locked \
	set -eu; \
	case "$TARGETARCH" in \
		amd64) \
			YTDLP_ASSET="yt-dlp_linux"; \
			CHROME_DEB="google-chrome-stable_current_amd64.deb"; \
			WIDEVINE_ARCH="linux_x64"; \
			;; \
		arm64) \
			YTDLP_ASSET="yt-dlp_linux_aarch64"; \
			CHROME_DEB="google-chrome-stable_current_arm64.deb"; \
			WIDEVINE_ARCH="linux_arm64"; \
			;; \
		*) \
			echo "Unsupported TARGETARCH: $TARGETARCH" >&2; \
			exit 1; \
			;; \
	esac; \
	apt-get update && apt-get install -y --no-install-recommends \
	ca-certificates \
	curl \
	gnupg \
	xvfb \
	pulseaudio \
	pulseaudio-utils \
	ffmpeg \
	libopus0 \
	libopusfile0 \
	fonts-liberation \
	libnss3 \
	libgbm1 \
	libasound2 \
	dbus \
	&& curl -fsSL "https://github.com/yt-dlp/yt-dlp/releases/latest/download/${YTDLP_ASSET}" -o /usr/local/bin/yt-dlp \
	&& chmod 755 /usr/local/bin/yt-dlp \
	&& curl -fsSL "https://dl.google.com/linux/direct/${CHROME_DEB}" -o /tmp/google-chrome.deb \
	&& apt-get install -y --no-install-recommends /tmp/google-chrome.deb \
	&& rm -f /tmp/google-chrome.deb \
	&& test -f "/opt/google/chrome/WidevineCdm/_platform_specific/${WIDEVINE_ARCH}/libwidevinecdm.so"

RUN useradd -m -u 10001 -s /bin/bash bot \
	&& mkdir -p /data /tmp/.X11-unix \
	&& chmod 1777 /tmp/.X11-unix \
	&& chown -R bot:bot /data

COPY scripts/entrypoint.sh /usr/local/bin/entrypoint.sh
RUN sed -i 's/\r$//' /usr/local/bin/entrypoint.sh && chmod 755 /usr/local/bin/entrypoint.sh

COPY --from=builder /out/musicbot /usr/local/bin/musicbot

ENV XDG_RUNTIME_DIR=/tmp/runtime-bot \
	PULSE_SERVER=unix:/tmp/runtime-bot/pulse/native \
	CHROME_DISPLAY=:99

USER bot
VOLUME ["/data"]
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
