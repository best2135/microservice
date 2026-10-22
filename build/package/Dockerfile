# One Dockerfile for every service: docker build --build-arg SERVICE=order ...
# Stage 1 compiles a static binary; stage 2 ships it on distroless (no shell,
# no package manager, runs as non-root).

FROM golang:1.26-alpine AS build
ARG SERVICE
ARG VERSION=dev
WORKDIR /src

# Cache modules separately from source for faster rebuilds.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app ./cmd/${SERVICE}

FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
ENV SERVICE_VERSION=${VERSION}
COPY --from=build /out/app /app
USER nonroot:nonroot
ENTRYPOINT ["/app"]
