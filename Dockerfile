# syntax=docker/dockerfile:1.27.1@sha256:7b32114e84ca21aeb2d6f871a0b62b3a0762193f75d9afd048ee4cbe889f3148

# GoBard releases are intentionally linux/amd64 only.  Pin the exact platform
# manifests rather than mutable image tags so a rebuild has a reviewable base.
ARG BUILD_IMAGE=golang:1.27.5-trixie@sha256:6fe2543c0b54c17b8b2f76b53fa15c6b4136bcf5bbb2f3f142546d688ca39ae8
ARG RUNTIME_IMAGE=debian:trixie-slim@sha256:7378260c0a098d27ac206225db5e7d92b8c7c84ea7afccc86eeb513756bbd392

FROM --platform=linux/amd64 ${BUILD_IMAGE} AS ffmpeg-builder

ARG FFMPEG_VERSION=7.1.6
ARG FFMPEG_SHA256=d1406dea139dba8b99409d78222272fe25fe30cc5dad7e11c70874f45e4ed17f
RUN apt-get update && apt-get install -y --no-install-recommends \
	build-essential \
	ca-certificates \
	curl \
	libopus-dev \
	libssl-dev \
	nasm \
	pkg-config \
	xz-utils \
	zlib1g-dev && \
	rm -rf /var/lib/apt/lists/*
RUN set -eux; \
	curl --fail --location --silent --show-error \
		"https://ffmpeg.org/releases/ffmpeg-${FFMPEG_VERSION}.tar.xz" \
		-o /tmp/ffmpeg.tar.xz; \
	echo "${FFMPEG_SHA256}  /tmp/ffmpeg.tar.xz" | sha256sum --check --status; \
	mkdir -p /tmp/ffmpeg-src; \
	tar -xJf /tmp/ffmpeg.tar.xz --strip-components=1 -C /tmp/ffmpeg-src; \
	rm -f /tmp/ffmpeg.tar.xz; \
	cd /tmp/ffmpeg-src; \
	./configure \
		--prefix=/opt/ffmpeg \
		--disable-debug \
		--disable-doc \
		--disable-ffplay \
		--disable-ffprobe \
		--disable-autodetect \
		--disable-hwaccels \
		--disable-everything \
		--enable-small \
		--enable-version3 \
		--enable-openssl \
		--enable-libopus \
		--enable-zlib \
		--enable-protocol=pipe,file,http,https,tls,tcp,crypto,hls \
		--enable-demuxer=matroska,ogg,mov,mp3,wav,flac,aac,mpegts,hls \
		--enable-parser=opus,aac,mpegaudio,vorbis,flac \
		--enable-decoder=opus,libopus,aac,mp3,mp3float,vorbis,flac,pcm_s16le,pcm_s16be,pcm_s24le,pcm_s32le,pcm_f32le,pcm_u8 \
		--enable-encoder=pcm_s16le,libopus,vorbis \
		--enable-muxer=pcm_s16le,wav,ogg,opus,webm,matroska,mpegts \
		--enable-indev=lavfi \
		--enable-filter=sine,aresample,aformat,anull,abuffer,abuffersink,channelmap,pan; \
	make -j"$(nproc)"; \
	install -d /out; \
	install -m 0555 ffmpeg /out/ffmpeg; \
	strip /out/ffmpeg; \
	rm -rf /tmp/ffmpeg-src

FROM --platform=linux/amd64 ${BUILD_IMAGE} AS build-base

RUN apt-get update && apt-get install -y --no-install-recommends \
	build-essential \
	ca-certificates \
	curl \
	libopus-dev \
	libopusfile-dev \
	pkg-config \
	unzip && \
	rm -rf /var/lib/apt/lists/*
COPY --from=ffmpeg-builder --chown=root:root --chmod=0555 /out/ffmpeg /usr/local/bin/ffmpeg

# libdave v1.2.1/cpp, Linux X64 BoringSSL release asset. The checksum is the
# digest published by GitHub for release asset 582439092.
ARG LIBDAVE_VERSION=v1.2.1/cpp
ARG LIBDAVE_SHA256=7fdf10a7df894406291463130a322c04d7de58085b602500866a11874e8907b4
RUN set -eux; \
	curl --fail --location --silent --show-error \
		"https://github.com/discord/libdave/releases/download/${LIBDAVE_VERSION}/libdave-Linux-X64-boringssl.zip" \
		-o /tmp/libdave.zip; \
	echo "${LIBDAVE_SHA256}  /tmp/libdave.zip" | sha256sum --check --status; \
	install -d /opt/libdave/include /opt/libdave/lib/pkgconfig; \
	unzip -j /tmp/libdave.zip include/dave/dave.h -d /opt/libdave/include; \
	unzip -j /tmp/libdave.zip lib/libdave.so -d /opt/libdave/lib; \
	printf '%s\n' \
		'prefix=/opt/libdave' \
		'exec_prefix=${prefix}' \
		'libdir=${exec_prefix}/lib' \
		'includedir=${prefix}/include' \
		'' \
		'Name: dave' \
		'Description: Discord Audio & Video End-to-End Encryption (DAVE) Protocol' \
		'Version: 1.2.1' \
		'Libs: -L${libdir} -ldave -Wl,-rpath,${libdir}' \
		'Cflags: -I${includedir}' \
		> /opt/libdave/lib/pkgconfig/dave.pc; \
	rm -f /tmp/libdave.zip

ENV PKG_CONFIG_PATH=/opt/libdave/lib/pkgconfig
ENV LD_LIBRARY_PATH=/opt/libdave/lib

FROM build-base AS dependencies

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
	go mod download

FROM dependencies AS test

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
	--mount=type=cache,target=/root/.cache/go-build \
	go test -race -count=1 ./... \
		github.com/bwmarrin/discordgo \
		github.com/disgoorg/disgo/voice \
		github.com/disgoorg/godave/libdave \
		github.com/disgoorg/godave/golibdave

FROM dependencies AS bench

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
	--mount=type=cache,target=/root/.cache/go-build \
	go test -run '^$' -bench . -benchmem \
		./internal/cache ./internal/processlimit ./internal/bot ./internal/source \
		./internal/playback ./internal/session ./internal/audio ./internal/discordvoice

FROM dependencies AS capacity-bench-builder

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
	--mount=type=cache,target=/root/.cache/go-build \
	CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -buildvcs=false -trimpath -o /out/gobard-capacity-bench ./cmd/capacitybench

FROM dependencies AS provider-check-builder
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
	--mount=type=cache,target=/root/.cache/go-build \
	go test -c -o /out/provider-check ./internal/source

FROM dependencies AS vulncheck

ARG GOVULNCHECK_VERSION=v1.8.0
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
	--mount=type=cache,target=/root/.cache/go-build \
	go install golang.org/x/vuln/cmd/govulncheck@${GOVULNCHECK_VERSION} && \
	/go/bin/govulncheck ./...

FROM build-base AS lint-tools

ARG GOLANGCI_LINT_VERSION=2.14.0
ARG GOLANGCI_LINT_SHA256=ab90aeb7b066f92a33415b638a50fe5344bbb75a0d32ad30cc248d88f81032ab
RUN set -eux; \
	curl --fail --location --silent --show-error \
		"https://github.com/golangci/golangci-lint/releases/download/v${GOLANGCI_LINT_VERSION}/golangci-lint-${GOLANGCI_LINT_VERSION}-linux-amd64.tar.gz" \
		-o /tmp/golangci-lint.tar.gz; \
	echo "${GOLANGCI_LINT_SHA256}  /tmp/golangci-lint.tar.gz" | sha256sum --check --status; \
	tar -xzf /tmp/golangci-lint.tar.gz -C /tmp; \
	install -m 0555 "/tmp/golangci-lint-${GOLANGCI_LINT_VERSION}-linux-amd64/golangci-lint" /usr/local/bin/golangci-lint; \
	rm -rf /tmp/golangci-lint.tar.gz "/tmp/golangci-lint-${GOLANGCI_LINT_VERSION}-linux-amd64"

# Fetch the portable Python zipapp in a curl-equipped build stage. Do not use
# the PyInstaller yt-dlp_linux asset: it extracts shared libraries to /tmp and
# cannot run with the production noexec tmpfs hardening.
FROM build-base AS ytdlp

ARG YTDLP_VERSION=2026.12.12
ARG YTDLP_SHA256=64dc23fcd1838b1c085d20b4e60c63add7d8847f93348f58f28dc91ddf9a07cf

RUN set -eux; \
	install -d /out; \
	curl --fail --location --silent --show-error \
		"https://github.com/yt-dlp/yt-dlp/releases/download/${YTDLP_VERSION}/yt-dlp" \
		-o /out/yt-dlp; \
	echo "${YTDLP_SHA256}  /out/yt-dlp" | sha256sum --check --status; \
	chmod 0555 /out/yt-dlp

# YouTube's EJS challenges require a JavaScript runtime. The yt-dlp zipapp
# bundles the solver scripts and discovers Deno on PATH without remote downloads.
FROM build-base AS deno

ARG DENO_VERSION=2.9.7
ARG DENO_SHA256=c6527f24f4b16031d3ae4fa9f658d5f11534c8d84ce7dc8502420280919c3490
RUN set -eux; \
	install -d /out; \
	curl --fail --location --silent --show-error \
		"https://github.com/denoland/deno/releases/download/v${DENO_VERSION}/deno-x86_64-unknown-linux-gnu.zip" \
		-o /tmp/deno.zip; \
	echo "${DENO_SHA256}  /tmp/deno.zip" | sha256sum --check --status; \
	unzip -j /tmp/deno.zip deno -d /out; \
	chmod 0555 /out/deno; \
	rm -f /tmp/deno.zip

FROM dependencies AS lint

COPY --from=lint-tools /usr/local/bin/golangci-lint /usr/local/bin/golangci-lint
COPY . .
RUN set -eux; \
	test -z "$(gofmt -l $(find . -name '*.go' -not -path './vendor/*'))"; \
	go vet ./...; \
	golangci-lint run --timeout=5m

FROM dependencies AS builder

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
	--mount=type=cache,target=/root/.cache/go-build \
	CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -buildvcs=false -trimpath -ldflags='-s -w' -o /out/gobard ./cmd/gobard

FROM --platform=linux/amd64 ${RUNTIME_IMAGE} AS runtime

# libc-bin, libc6, login.defs, passwd, zlib1g, and libzstd1 are preinstalled in
# the base image; naming them pulls the trixie-security fixes (CVE-2026-136270,
# CVE-2026-85091, CVE-2026-124851, CVE-2026-150246) until the base image
# includes them. Audio-only ffmpeg is
# built from pinned source with HLS and MPEG-TS support for yt-dlp live streams
# (GoBard's own decoder restricts FFmpeg to -protocol_whitelist pipe), omitting
# ~470 MB of Debian video/X11/GPU packages.
RUN apt-get update && apt-get install -y --no-install-recommends \
	ca-certificates \
	libc-bin \
	libc6 \
	libopus0 \
	libopusfile0 \
	libzstd1 \
	login.defs \
	passwd \
	python3 \
	zlib1g && \
	rm -rf /var/lib/apt/lists/*

RUN groupadd --gid 1000 gobard && \
	useradd --uid 1000 --gid gobard --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin gobard && \
	install -d --owner=gobard --group=gobard --mode=0750 /app/cache && \
	chown root:root /app && chmod 0555 /app

WORKDIR /app
COPY --from=builder --chown=root:root --chmod=0555 /out/gobard /app/gobard
COPY --from=ffmpeg-builder --chown=root:root --chmod=0555 /out/ffmpeg /usr/local/bin/ffmpeg
COPY --from=build-base --chown=root:root --chmod=0555 /opt/libdave/lib/libdave.so /usr/local/lib/libdave.so
COPY --from=ytdlp --chown=root:root --chmod=0555 /out/yt-dlp /usr/local/bin/yt-dlp
COPY --from=deno --chown=root:root --chmod=0555 /out/deno /usr/local/bin/deno

RUN ldconfig

# Keep tool caches and other transient state out of the read-only application
# filesystem. Compose mounts /tmp as a bounded noexec tmpfs.
ENV HOME=/tmp \
	XDG_CACHE_HOME=/tmp \
	DENO_DIR=/tmp/deno-cache \
	DENO_NO_UPDATE_CHECK=1 \
	LD_LIBRARY_PATH=/usr/local/lib \
	HEALTH_LISTEN_ADDR=127.0.0.1:8080

USER 1000:1000

# The healthcheck is implemented by cmd/gobard. It probes /ready without
# requiring curl or pgrep in the production image.
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
	CMD ["/bin/sh", "-ec", "exec /app/gobard healthcheck --url \"http://${HEALTH_LISTEN_ADDR}/ready\""]

ENTRYPOINT ["/app/gobard"]

FROM runtime AS capacity-bench

HEALTHCHECK NONE
COPY --from=ytdlp --chown=root:root --chmod=0555 /out/yt-dlp /usr/local/share/yt-dlp-real
COPY --chown=root:root --chmod=0555 scripts/bench-extractor.sh /usr/local/bin/yt-dlp
COPY --from=capacity-bench-builder --chown=root:root --chmod=0555 /out/gobard-capacity-bench /app/gobard-capacity-bench
ENTRYPOINT ["/app/gobard-capacity-bench"]

# Opt-in external provider tests, separate from the runtime and offline gates.
FROM runtime AS provider-check
HEALTHCHECK NONE
COPY --from=provider-check-builder --chown=root:root --chmod=0555 /out/provider-check /app/provider-check
ENTRYPOINT ["/app/provider-check", "-test.run=^TestProviderNFColdAndWarm$", "-test.v", "-test.timeout=21m"]

# Exercise the operator helper with an isolated fake Docker state machine.
FROM runtime AS local-test-check
COPY --chown=root:root scripts/local-test.py scripts/test_local_test.py /checks/
RUN python3 -B -m unittest discover -s /checks -p 'test_*.py'

# Keep the hardened bot runtime as the default Dockerfile result. The capacity
# runner is build-only and selected explicitly by docker-compose.bench.yml.
FROM runtime AS final
