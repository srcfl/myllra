# Pinned by digest: Docker uses the digest, the tag is for people and Dependabot, which updates both.
# rust-toolchain.toml picks the compiler here too. Keep this image's Rust equal to it; if they
# differ, rustup fetches the file's version during the build.
FROM rust:1.95-slim-bookworm@sha256:d7482085ff5b415f84dba5647ae71606650bdef00db7aeb69f4b3d170c3e4082 AS build
# cmake is needed to compile aws-lc-rs (post-quantum X25519MLKEM768 TLS + AES-256-GCM).
RUN apt-get update && apt-get install -y --no-install-recommends cmake && rm -rf /var/lib/apt/lists/*
WORKDIR /src
# Its own layer, so what the toolchain file adds (rustfmt, clippy) is fetched once, not per change.
COPY rust-toolchain.toml ./
RUN rustup toolchain install
COPY Cargo.toml Cargo.lock ./
# migrations/ is embedded in the binary at compile time, so the build needs it.
COPY migrations/ migrations/
COPY src/ src/
# The cache mounts keep crates and compiled dependencies between builds; only the binary leaves the
# stage. --locked: if Cargo.lock is out of step with Cargo.toml, the build fails.
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    --mount=type=cache,target=/src/target \
    cargo build --release --locked \
    && cp target/release/myllra /myllra

# glibc and libgcc for the binary, CA certificates, no shell or package manager. TLS is rustls, so no
# OpenSSL.
FROM gcr.io/distroless/cc-debian12:nonroot@sha256:9dac0a79194e45a7da0158a9c6da57b217585af0786db3845d1f0ec1a0dd182f
COPY --from=build /myllra /usr/local/bin/myllra
# Numeric, so Kubernetes can check runAsNonRoot without reading /etc/passwd.
USER 65532:65532
EXPOSE 8787
ENTRYPOINT ["/usr/local/bin/myllra"]
CMD ["serve"]
