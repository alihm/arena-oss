# The example game (examples/echo-game) as FluxArena's sample server, and its test client (arena plan P1.2 T07, T08,
# D18), built from the repository root, one target each:
#   docker build --build-arg GO_VERSION=<tools/versions.env> --target game   -f images/sample/Dockerfile .
#   docker build --build-arg GO_VERSION=<tools/versions.env> --target client -f images/sample/Dockerfile .
# They share images/sample/VERSION, since the client speaks the game's own protocol (wire/). Studios run them on
# Flux and on their own machines, so both are built for amd64 and arm64, cross-compiled by Go in the build stage.
# Both run as user 65532 (D18); the game listens on UDP 7001-7005.
ARG GO_VERSION
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY contract/agentapi/ contract/agentapi/
COPY contract/controlapi/ contract/controlapi/
COPY contract/testkit/ contract/testkit/
COPY contract/conformance/ contract/conformance/
COPY examples/echo-game/ examples/echo-game/
# TestPassesConformance needs Docker; the game's other tests run here, against the in-process mock agent.
RUN CGO_ENABLED=0 GOTOOLCHAIN=local go test -skip TestPassesConformance ./examples/echo-game/... \
 && CGO_ENABLED=0 GOTOOLCHAIN=local GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags=-s -o /out/echo-game ./examples/echo-game \
 && CGO_ENABLED=0 GOTOOLCHAIN=local GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags=-s -o /out/echo-client ./examples/echo-game/client

FROM scratch AS client
COPY --from=build /out/echo-client /echo-client
USER 65532:65532
ENTRYPOINT ["/echo-client"]

FROM scratch AS game
COPY --from=build /out/echo-game /echo-game
USER 65532:65532
EXPOSE 7001/udp 7002/udp 7003/udp 7004/udp 7005/udp
ENTRYPOINT ["/echo-game"]
