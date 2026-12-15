# ---- build stage -------------------------------------------------------
# Pinned to an exact Go patch release: no "latest" anywhere in this repo.
FROM golang:1.24.7-alpine AS build

WORKDIR /src

# go.mod is copied on its own so the dependency layer is cached independently
# of the source. This project has no third-party dependencies at all, so the
# download is a no-op - that is deliberate and keeps the image small.
COPY go.mod ./
RUN go mod download

COPY . .

# A static binary, so the runtime stage needs no C library and no toolchain.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/catalog .

# ---- runtime stage -----------------------------------------------------
FROM alpine:3.21

# The application binds 127.0.0.1:8081 only: the sidecar, which shares this
# container's network namespace, is the only way in.

# Run as an unprivileged user rather than root.
RUN addgroup -g 10001 -S app && adduser -u 10001 -S app -G app

COPY --from=build /out/catalog /usr/local/bin/catalog

USER 10001:10001

HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8081/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/catalog"]
