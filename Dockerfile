# Builds run on the server that hosts the app, whose disks may be slow and busy.
# There every step costs a flush to disk, so there are few steps, and nothing is
# copied or flushed that need not be.
FROM golang:1.26-alpine AS build
ARG VERSION=dev
# The source is mounted, not copied. Modules and compiled packages are kept
# between builds, so a code change compiles only what changed.
RUN --mount=type=bind,target=/src \
    --mount=type=cache,id=vidhikosh-gomod,target=/go/pkg/mod \
    --mount=type=cache,id=vidhikosh-gobuild,target=/root/.cache/go-build \
    cd /src && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /vidhikosh ./cmd/vidhikosh

FROM debian:bookworm-slim
# Poppler reads PDFs, Tesseract reads scans, antiword reads old Word files,
# util-linux gives prlimit, which bounds all three.
# dpkg flushes to disk thousands of times, which took half an hour on a busy
# disk. libeatmydata makes those flushes do nothing. It is unpacked to /tmp for
# this step only, and Docker still writes the finished layer out safely.
RUN set -e; apt-get update; \
    mkdir /tmp/emd; cd /tmp/emd; apt-get download libeatmydata1; dpkg-deb -x libeatmydata1_*.deb .; \
    export LD_PRELOAD="$(find /tmp/emd -name libeatmydata.so)"; test -n "$LD_PRELOAD"; \
    apt-get install -y --no-install-recommends ca-certificates tzdata poppler-utils poppler-data tesseract-ocr tesseract-ocr-eng tesseract-ocr-hin antiword fonts-noto-core fonts-liberation util-linux; \
    useradd --system --uid 10001 --home-dir /cache vidhikosh; \
    install -d -o vidhikosh -g vidhikosh /cache; \
    unset LD_PRELOAD; cd /; rm -rf /tmp/emd /var/lib/apt/lists/*
COPY --from=build /vidhikosh /usr/local/bin/vidhikosh
USER vidhikosh
ENV CACHE_DIR=/cache LISTEN_ADDR=:8080
EXPOSE 8080
# The last sync to the bucket happens on SIGTERM.
STOPSIGNAL SIGTERM
HEALTHCHECK --interval=15s --timeout=5s --start-period=120s --retries=4 CMD ["vidhikosh", "healthcheck"]
ENTRYPOINT ["vidhikosh"]
CMD ["serve"]
