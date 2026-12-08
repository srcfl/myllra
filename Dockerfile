# Pinned by digest: Docker uses the digest, the tag is for people and Dependabot, which updates both.
# Keep this image's Go on the minor version of the go line in go.mod, which CI and releases build
# with. The image sets GOTOOLCHAIN=local, so the build fails rather than fetch a newer Go.
FROM golang:1.26-trixie@sha256:9d04cecbc3a5e9781700b86e19d52cb120f13a4bd201f5efb35de29e4c25ba1d AS build
WORKDIR /src
# Its own layer, so modules are fetched again only when go.mod or go.sum change. go.sum pins every
# one, and the build fails on a module that does not match it.
COPY go.mod go.sum ./
RUN go mod download
# Only what the binary is built from. internal/version/VERSION, migrations/ and the page assets in
# internal/web/ are embedded in it.
COPY cmd/ cmd/
COPY internal/ internal/
COPY migrations/ migrations/
# CGO_ENABLED=0: a static binary with no libc to link, so it runs on distroless static. -trimpath
# keeps the build machine's paths out of it; -s -w leaves out the symbol table and debug info. The
# version is compiled in from internal/version/VERSION, so the image says what a release says. The
# cache mount keeps compiled packages between builds; only the binary leaves the stage.
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /myllra ./cmd/myllra

# CA certificates, time zones and the nonroot user: no libc, shell or package manager. TLS is Go's
# own, so no OpenSSL.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /myllra /usr/local/bin/myllra
# Numeric, so Kubernetes can check runAsNonRoot without reading /etc/passwd.
USER 65532:65532
EXPOSE 8787
ENTRYPOINT ["/usr/local/bin/myllra"]
CMD ["serve"]
