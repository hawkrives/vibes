# Builds the custom BuildKit frontend image.
#
# The published image is what you reference in a "#syntax=" directive. It must
# contain a single binary at /bin/build that speaks the BuildKit gateway
# protocol over the environment BuildKit sets up (handled by grpcclient).
#
#   docker buildx build -t ghcr.io/hawkrives/mise-oci-frontend:latest --push .
#
# syntax=docker/dockerfile:1

FROM golang:1.22-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0
# Cache modules separately from source for faster rebuilds.
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/build .

# A frontend image just needs the binary as its entrypoint. BuildKit execs it
# and communicates over stdio/grpc; no shell or base OS is required.
FROM scratch
LABEL org.opencontainers.image.title="mise-oci-frontend"
LABEL org.opencontainers.image.description="BuildKit #syntax frontend that turns a mise config into a layered OCI image"
LABEL org.opencontainers.image.source="https://github.com/hawkrives/vibes"
COPY --from=build /out/build /bin/build
ENTRYPOINT ["/bin/build"]
