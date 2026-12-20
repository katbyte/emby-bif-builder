# Builds ebb from source onto alpine, with Jellyfin's own ffmpeg so the thumbnails it makes are Jellyfin's byte for byte. make docker passes
# VERSION and COMMIT from git; a bare `docker build .` says "dev". Dockerfile.goreleaser is the released image: keep the stages after the build
# the same in both.
#
# REGISTRY is where golang and alpine come from: Google's mirror of Docker Hub, unless a build says otherwise, as Docker Hub limits how much an
# address may pull. Jellyfin's image comes from ghcr.io, which has no such limit.
ARG GO_VERSION=1.27
ARG ALPINE_VERSION=3.24
ARG REGISTRY=mirror.gcr.io/library
ARG JELLYFIN_IMAGE=ghcr.io/jellyfin/jellyfin:12.3

FROM ${REGISTRY}/golang:${GO_VERSION}-alpine AS build
ARG VERSION=dev
ARG COMMIT=unknown
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -mod=vendor \
      -ldflags "-s -w \
        -X github.com/katbyte/go-kt/version.Version=${VERSION} \
        -X github.com/katbyte/go-kt/version.GitCommit=${COMMIT}" \
      -o /ebb .

# Jellyfin's ffmpeg and ffprobe, with every library they load and the loader that runs them, so they run on alpine as they do in Jellyfin's image
FROM ${JELLYFIN_IMAGE} AS jellyfin
RUN set -eu; \
    mkdir -p /out/bin /out/lib; \
    cd /usr/lib/jellyfin-ffmpeg; \
    cp -L ffmpeg ffprobe /out/bin/; \
    for p in ffmpeg ffprobe; do LD_TRACE_LOADED_OBJECTS=1 ./$p; done > /tmp/loads; \
    cp -L "$(sed -n 's/^\s*\(\/[^ ]*ld-linux[^ ]*\) (.*/\1/p' /tmp/loads | head -1)" /out/lib/ld.so; \
    sed -n 's/.*=> \(\/[^ ]*\) .*/\1/p' /tmp/loads | sort -u | xargs -I{} cp -L {} /out/lib/; \
    ./ffmpeg -hide_banner -version | head -1 | cut -d' ' -f3 > /out/version

FROM ${REGISTRY}/alpine:${ALPINE_VERSION}
# djpeg and cjpeg lay the thumbnails on their sheets as Jellyfin does
RUN apk add --no-cache ca-certificates tzdata libjpeg-turbo-utils \
    && adduser -D -H -u 65532 ebb \
    && mkdir /data && chown ebb /data
COPY --from=jellyfin /out /usr/lib/jellyfin-ffmpeg
RUN for p in ffmpeg ffprobe; do \
      printf '#!/bin/sh\n# Jellyfin'"'"'s own %s, %s\nexec /usr/lib/jellyfin-ffmpeg/lib/ld.so --library-path /usr/lib/jellyfin-ffmpeg/lib /usr/lib/jellyfin-ffmpeg/bin/%s "$@"\n' "$p" "$(cat /usr/lib/jellyfin-ffmpeg/version)" "$p" > /usr/local/bin/$p; \
      chmod +x /usr/local/bin/$p; \
    done \
    && ffmpeg -hide_banner -version | head -1
COPY --from=build /ebb /usr/local/bin/ebb
USER ebb
# the databases, media and trickplay folder are set at runtime (see docs/container.md); the page, its counts and the record live in /data.
# the healthcheck assumes the default port
ENV EMBY_BIF_BUILDER_LISTEN=:9097 \
    EMBY_BIF_BUILDER_STATE=/data/serve.json \
    EMBY_BIF_BUILDER_RECORD=/data/changes.tsv
EXPOSE 9097
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
  CMD wget -q --spider http://127.0.0.1:9097/healthz || exit 1
# ffmpeg runs below everything else, as Jellyfin runs its own, so the servers' own work comes first
ENTRYPOINT ["nice", "-n", "10", "ebb"]
CMD ["serve"]
