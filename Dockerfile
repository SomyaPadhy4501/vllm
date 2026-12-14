# syntax=docker/dockerfile:1
# One Dockerfile for all three Go programs. Pick which one with APP:
#   docker build --build-arg APP=gateway        -t modelfleet/gateway:dev .
#   docker build --build-arg APP=workers/mock   -t modelfleet/mock-worker:dev .
#   docker build --build-arg APP=rollout/worker -t modelfleet/rollout-worker:dev .
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG APP=gateway
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app ./${APP}

# A tiny image with no shell or package manager: just the program.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
# 65532 is distroless's "nonroot" user. Kubernetes' runAsNonRoot check
# needs the number: it can't verify a user given by name.
USER 65532:65532
ENTRYPOINT ["/app"]
