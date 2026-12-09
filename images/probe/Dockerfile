# The staging probe (arena plan P1.1 D7, T12), built from the repository root:
#   docker build --platform linux/amd64 --build-arg GO_VERSION=<tools/versions.env> -f images/probe/Dockerfile .
# Flux runs enterprise apps only from linux/amd64 images (arena plan P1.1 F46), and the image is one static binary.
ARG GO_VERSION
FROM golang:${GO_VERSION} AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY images/probe/ images/probe/
RUN CGO_ENABLED=0 GOTOOLCHAIN=local go test ./images/probe/ \
 && CGO_ENABLED=0 GOTOOLCHAIN=local go build -trimpath -ldflags=-s -o /probe ./images/probe/

FROM scratch
COPY --from=build /probe /probe
USER 65534:65534
EXPOSE 8080/tcp 8081/udp
ENTRYPOINT ["/probe"]
