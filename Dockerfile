# The builder runs on the build host's platform and cross-compiles, so a
# multi-platform build needs no emulation for the Go toolchain.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG TARGETOS
ARG TARGETARCH

RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/controller ./cmd/controller && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/compose ./cmd/compose

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

# One image carries both halves of the contract in pkg/machineconfig: the
# controller, and /compose, the optional composer that writes the configuration.
COPY --from=builder /out/controller /controller
COPY --from=builder /out/compose /compose

USER 65532:65532

ENTRYPOINT ["/controller"]
