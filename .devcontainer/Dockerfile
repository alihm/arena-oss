# The one toolchain for people, CI and AI agents (plan P1.0 T17, D8). Every version comes from tools/versions.env and
# is installed by tools/bootstrap.sh, the same script `make bootstrap` runs on a bare Linux machine.
FROM mcr.microsoft.com/devcontainers/base:ubuntu-24.04@sha256:d94c97dd9cacf183d0a6fd12a8e87b526e9e928307674ae9c94139139c0c6eae

ENV PATH=/opt/arena-tools/bin:/opt/arena-tools/go/bin:/opt/arena-tools/node/bin:$PATH \
    PLAYWRIGHT_BROWSERS_PATH=/opt/ms-playwright \
    GOTOOLCHAIN=local \
    DOTNET_CLI_TELEMETRY_OPTOUT=1 DOTNET_NOLOGO=1 DOTNET_SKIP_FIRST_TIME_EXPERIENCE=1 KIOTA_TUTORIAL_ENABLED=false

# gcc for the race detector (make test runs -race); Ubuntu's packages, fixed by the pinned base image's release.
RUN apt-get update && apt-get install -y --no-install-recommends gcc libc6-dev && rm -rf /var/lib/apt/lists/*

COPY tools/versions.env tools/bootstrap.sh /tmp/arena-tools/
RUN /tmp/arena-tools/bootstrap.sh /opt/arena-tools \
 && . /tmp/arena-tools/versions.env \
 && npx --yes "playwright-core@${PLAYWRIGHT_CORE_VERSION}" install --with-deps chromium \
 && chmod -R a+rX /opt/ms-playwright \
 && rm -rf /tmp/arena-tools /root/.npm
