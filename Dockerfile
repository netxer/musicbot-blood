# syntax=docker/dockerfile:1
FROM --platform=linux/amd64 golang:1.26-bookworm AS builder

RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
	--mount=type=cache,target=/var/lib/apt,sharing=locked \
	apt-get update && apt-get install -y --no-install-recommends \
	gcc \
	pkg-config \
	libopus-dev \
	libopusfile-dev

WORKDIR /src

COPY go.mod go.sum* ./
RUN --mount=type=cache,target=/go/pkg/mod \
	go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
	--mount=type=cache,target=/root/.cache/go-build \
	CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/musicbot ./cmd/musicbot

FROM --platform=linux/amd64 debian:bookworm-slim

ENV DEBIAN_FRONTEND=noninteractive

COPY --from=denoland/deno:bin /deno /usr/local/bin/deno

RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
	--mount=type=cache,target=/var/lib/apt,sharing=locked \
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
	&& curl -fsSL https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp_linux -o /usr/local/bin/yt-dlp \
	&& chmod 755 /usr/local/bin/yt-dlp \
	&& curl -fsSL https://dl.google.com/linux/direct/google-chrome-stable_current_amd64.deb -o /tmp/google-chrome.deb \
	&& apt-get install -y --no-install-recommends /tmp/google-chrome.deb \
	&& rm -f /tmp/google-chrome.deb \
	&& test -f /opt/google/chrome/WidevineCdm/_platform_specific/linux_x64/libwidevinecdm.so

RUN useradd -m -u 10001 -s /bin/bash bot \
	&& mkdir -p /data /tmp/.X11-unix \
	&& chmod 1777 /tmp/.X11-unix \
	&& chown -R bot:bot /data

COPY --from=builder /out/musicbot /usr/local/bin/musicbot
COPY scripts/entrypoint.sh /usr/local/bin/entrypoint.sh
RUN sed -i 's/\r$//' /usr/local/bin/entrypoint.sh && chmod 755 /usr/local/bin/entrypoint.sh

ENV XDG_RUNTIME_DIR=/tmp/runtime-bot \
	PULSE_SERVER=unix:/tmp/runtime-bot/pulse/native \
	CHROME_DISPLAY=:99

USER bot
VOLUME ["/data"]
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
