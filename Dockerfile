# syntax=docker/dockerfile:1

# Build on the runner's own architecture and cross-compile for the target:
# the SQLite driver is pure Go, so no emulation is needed for arm64.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY *.go ./
COPY web ./web
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/todo . \
 && mkdir /out/data

# distroless/static: CA certificates and a nonroot user, no shell.
FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/todo /todo
# The image has no mkdir, so the data directory is created in the build
# stage and handed to the nonroot user (UID 65532) here.
COPY --from=build --chown=65532:65532 /out/data /data
ENV DB_PATH=/data/todo.db
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/todo"]
