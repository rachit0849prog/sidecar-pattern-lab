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
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/loadgen .

# ---- runtime stage -----------------------------------------------------
FROM alpine:3.21

# Demo traffic generator. Listens on nothing.

# Run as an unprivileged user rather than root.
RUN addgroup -g 10001 -S app && adduser -u 10001 -S app -G app

COPY --from=build /out/loadgen /usr/local/bin/loadgen

USER 10001:10001

ENTRYPOINT ["/usr/local/bin/loadgen"]
