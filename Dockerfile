# The Argus server with its dashboard.
#
#   docker build -t argus .
#
# Dependabot keeps the digests up to date. Every stage but the last runs on the
# platform of the builder, so other platforms need no emulation.

FROM --platform=$BUILDPLATFORM node:24-alpine@sha256:deb5d6677935319519001805859a80efb24b45a7e9e291f574809f3b938eba6f AS dashboard
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.26.12-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe AS server
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY gen/ gen/
COPY internal/ internal/
COPY web/embed.go web/
COPY --from=dashboard /src/web/dist/ web/dist/
ARG TARGETOS TARGETARCH
ARG VERSION=dev BUILD_DATE=unknown
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X main.Version=$VERSION -X main.BuildDate=$BUILD_DATE" \
      -o /out/argus ./cmd/argus
RUN mkdir /out/data

# Has CA certificates and time zones, but no shell and no package manager
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=server /out/argus /usr/local/bin/argus
COPY internal/rules/built-in/ /usr/share/argus/rules/
# A new volume gets the owner and mode of this directory
COPY --from=server --chown=65532:65532 --chmod=700 /out/data/ /var/lib/argus/

# The defaults are for a server on a computer of its own. In a container, localhost
# is the container. Metrics stay there: they need no login.
ENV ARGUS_SERVER_HTTP_ADDR=0.0.0.0:8080 \
    ARGUS_SERVER_DATA_DIR=/var/lib/argus \
    ARGUS_DETECTION_RULES_DIR=/usr/share/argus/rules

# "nonroot" in the base image. As a number, so that Kubernetes can tell it is not root
USER 65532:65532
WORKDIR /var/lib/argus
# The keys that the server creates. Without them, users with MFA cannot log in
VOLUME /var/lib/argus
EXPOSE 8080

# A process of its own, which does not see the flags of the server: to listen on
# another address, set ARGUS_SERVER_HTTP_ADDR and not --http-addr
HEALTHCHECK --interval=10s --timeout=6s --start-period=90s --start-interval=2s --retries=3 \
  CMD ["argus", "server", "status"]

ENTRYPOINT ["argus"]
CMD ["api"]
