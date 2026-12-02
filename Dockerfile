# syntax=docker/dockerfile:1
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /vidhikosh ./cmd/vidhikosh

FROM debian:bookworm-slim
# Poppler reads PDFs, Tesseract reads scans, antiword reads old Word files,
# util-linux gives prlimit, which bounds all three.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates tzdata poppler-utils poppler-data tesseract-ocr tesseract-ocr-eng tesseract-ocr-hin antiword fonts-noto-core fonts-liberation util-linux \
 && useradd --system --uid 10001 --home-dir /cache vidhikosh \
 && install -d -o vidhikosh -g vidhikosh /cache
COPY --from=build /vidhikosh /usr/local/bin/vidhikosh
USER vidhikosh
ENV CACHE_DIR=/cache LISTEN_ADDR=:8080
EXPOSE 8080
# The last sync to the bucket happens on SIGTERM.
STOPSIGNAL SIGTERM
HEALTHCHECK --interval=15s --timeout=5s --start-period=120s --retries=4 CMD ["vidhikosh", "healthcheck"]
ENTRYPOINT ["vidhikosh"]
CMD ["serve"]
