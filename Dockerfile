# The builder runs on the build host's platform and cross-compiles, so a
# multi-platform build needs no emulation for the Go toolchain.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG TARGETOS
ARG TARGETARCH

RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/controller ./cmd/controller && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/compose ./cmd/compose && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/approval ./cmd/approval

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

# One image carries both halves of the contract in pkg/machineconfig: the
# controller, and /compose, the optional composer that writes the configuration.
# /approval prints the approval a waiting rollout needs, for a pipeline step.
COPY --from=builder /out/controller /controller
COPY --from=builder /out/compose /compose
COPY --from=builder /out/approval /approval

USER 65532:65532

ENTRYPOINT ["/controller"]
