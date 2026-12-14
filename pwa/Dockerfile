# The web app and its gateway, myllra-web. Build it from the root of the repo, as it uses the module
# there: docker build -f pwa/Dockerfile -t myllra-web .
# Images are pinned as in the Dockerfile at the root.
FROM node:22-trixie-slim@sha256:8aab0e10f343ab58893adc2250a47ec2bd1d3bf0d255e2d971a3045abbaea4e1 AS app
WORKDIR /src
COPY pwa/web/package.json pwa/web/package-lock.json ./
# Exactly what the lock file names, and no package's install script runs.
RUN npm ci --ignore-scripts --no-audit --no-fund
COPY pwa/web/ ./
# A build over its budgets makes no image.
RUN npm run build && npm run size

FROM golang:1.26-trixie@sha256:9d04cecbc3a5e9781700b86e19d52cb120f13a4bd201f5efb35de29e4c25ba1d AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY internal/ internal/
COPY pwa/ pwa/
COPY --from=app /src/dist/app/ pwa/web/dist/app/
WORKDIR /src/pwa
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /myllra-web ./cmd/myllra-web

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /myllra-web /usr/local/bin/myllra-web
USER 65532:65532
EXPOSE 8788
ENTRYPOINT ["/usr/local/bin/myllra-web"]
CMD ["serve"]
