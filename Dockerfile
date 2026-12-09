# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Regenerate the templ views so the image never ships stale ones.
RUN go tool templ generate
ARG VERSION=dev
# The repository the image is built from; the footer's source link defaults to it.
ARG SOURCE_URL=
# Pure Go (the SQLite driver included), so the binary is static.
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} ${SOURCE_URL:+-X freestage/internal/config.DefaultSourceURL=${SOURCE_URL}}" \
    -o /out/freestage ./cmd/freestage

FROM alpine:3.24
RUN apk add --no-cache ca-certificates tzdata sqlite \
 && adduser -D -H -u 10001 freestage \
 && mkdir /data && chown freestage /data
COPY --from=build /out/freestage /usr/local/bin/freestage
USER freestage
ENV FREESTAGE_DATA_DIR=/data FREESTAGE_ADDR=:8080
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s CMD wget -qO- http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["freestage"]
