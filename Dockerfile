FROM golang:1.26.11-alpine3.23 AS builder

RUN apk add --no-cache \
	gcc \
	musl-dev \
	pkgconf \
	alsa-lib-dev \
	libogg-dev \
	libvorbis-dev \
	flac-dev \
	mpg123-dev \
	opus-dev \
	opusfile-dev

WORKDIR /src

COPY go.mod go.sum* ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/musicbot ./cmd/musicbot

FROM alpine:3.23

RUN apk add --no-cache \
	ca-certificates \
	libgcc \
	gcompat \
	alsa-lib \
	libogg \
	libvorbis \
	flac-libs \
	mpg123-libs \
	opus \
	opusfile \
	&& adduser -D -u 10001 bot \
	&& mkdir -p /data \
	&& chown -R bot:bot /data

COPY --from=builder /out/musicbot /usr/local/bin/musicbot

USER bot
VOLUME ["/data"]

ENTRYPOINT ["/usr/local/bin/musicbot"]
