# syntax=docker/dockerfile:1.12
ARG RUST_VERSION=1.100.0

FROM rust:${RUST_VERSION}-slim-trixie AS build
# Use the toolchain baked into the image instead of letting rust-toolchain.toml
# download extra components (llvm-tools) that the release build does not need.
ARG RUST_VERSION
ENV RUSTUP_TOOLCHAIN=${RUST_VERSION}
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    --mount=type=cache,target=/src/target \
    cargo build --release --locked --bin vop-service --bin sanctions-screener \
    && install -D target/release/vop-service /out/vop-service \
    && install -D target/release/sanctions-screener /out/sanctions-screener

FROM gcr.io/distroless/cc-debian13:nonroot
LABEL org.opencontainers.image.source="https://github.com/jaisato/euroclear-instant" \
      org.opencontainers.image.description="EuroClear Instant Verification of Payee and Sanctions Pre-Screening service"
COPY --from=build /out/vop-service /app/vop-service
COPY --from=build /out/sanctions-screener /app/sanctions-screener
USER nonroot:nonroot
ENV HTTP_ADDR=:8081
EXPOSE 8081
HEALTHCHECK --interval=10s --timeout=4s --start-period=10s --retries=3 CMD ["/app/vop-service", "healthcheck"]
ENTRYPOINT ["/app/vop-service"]
