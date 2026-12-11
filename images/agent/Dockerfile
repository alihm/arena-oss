# The FluxArena agent (Architecture › The agent; arena plan P1.2 T03, T04), built from the repository root:
#   docker build --build-arg GO_VERSION=<tools/versions.env> --build-arg VERSION=<images/agent/VERSION> \
#     -f images/agent/Dockerfile .
# It runs beside every game server on Flux, and, in its driver mode (`agent serve`), on the machine that runs
# `arena contract test --agent-binary /agent`; so it is built for amd64 and arm64, cross-compiled by Go in the build
# stage. It runs as root: it writes the shared volume's .arena/ and gives it to the game's user (plan P1.2 D16, Q7).
ARG GO_VERSION
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
COPY agent/ agent/
COPY contract/agentapi/ contract/agentapi/
COPY contract/controlapi/ contract/controlapi/
COPY contract/testkit/ contract/testkit/
RUN CGO_ENABLED=0 GOTOOLCHAIN=local go test ./agent/jointoken/ \
 && CGO_ENABLED=0 GOTOOLCHAIN=local GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -X main.version=${VERSION}" -o /agent ./agent/cmd/agent

FROM scratch
COPY --from=build /agent /agent
ENTRYPOINT ["/agent"]
