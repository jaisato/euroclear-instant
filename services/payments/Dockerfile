# syntax=docker/dockerfile:1.12
# Builds every binary under cmd/; CMD selects which one the image runs.
#   docker build --build-arg CMD=api -t euroclear/payments-api services/payments
ARG GO_VERSION=1.27.5

FROM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=none
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w \
        -X github.com/jaisato/euroclear-instant/services/payments/internal/version.Version=${VERSION} \
        -X github.com/jaisato/euroclear-instant/services/payments/internal/version.Commit=${COMMIT}" \
      -o /out/ ./cmd/...

FROM gcr.io/distroless/static-debian13:nonroot
ARG CMD=api
LABEL org.opencontainers.image.source="https://github.com/jaisato/euroclear-instant" \
      org.opencontainers.image.description="EuroClear Instant payments service (${CMD})"
COPY --from=build /out/${CMD} /app/service
COPY --from=build /out/healthcheck /app/healthcheck
USER nonroot:nonroot
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=4s --start-period=10s --retries=3 CMD ["/app/healthcheck"]
ENTRYPOINT ["/app/service"]
