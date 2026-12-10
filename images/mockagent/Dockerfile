# The conformance suite's mock agent (arena plan P1.2 T02, D11), built from the repository root:
#   docker build --build-arg GO_VERSION=<tools/versions.env> -f images/mockagent/Dockerfile .
# It runs on the machine that runs `arena contract test`, not on Flux, so it is built for amd64 and arm64: Go
# cross-compiles in the build stage, so no emulator is needed. It runs as root, since it writes the shared volume's
# .arena/ (plan P1.2 Q7).
ARG GO_VERSION
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY contract/agentapi/ contract/agentapi/
COPY contract/controlapi/ contract/controlapi/
COPY contract/testkit/ contract/testkit/
RUN CGO_ENABLED=0 GOTOOLCHAIN=local go test ./contract/testkit/... \
 && CGO_ENABLED=0 GOTOOLCHAIN=local GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags=-s -o /mockagent ./contract/testkit/cmd/mockagent

FROM scratch
COPY --from=build /mockagent /mockagent
ENTRYPOINT ["/mockagent"]
