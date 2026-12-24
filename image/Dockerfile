# The haliphron agent images.
#
# One image per agent, one target each: claude-code, codex, opencode and
# antigravity. A run is always one agent, so an image carries one CLI; the rest —
# git, the forge CLIs, Node, the entrypoint — is the same base, and nodes that
# run several of them store it once. What differs between the agents is in the
# entrypoint, which is the same binary in all four.
#
#   docker build -f image/Dockerfile --target codex .
#
# Debian slim and not Alpine: Claude Code needs Node, and a glibc curl and GNU
# coreutils are required. The saving from musl is not worth discovering that in
# production.

# --- the entrypoint ----------------------------------------------------------
FROM golang:1.26-bookworm AS build

WORKDIR /src
# The api module is a dependency of the entrypoint, so both go into the build
# context. Copied before the sources so that a change to the entrypoint does not
# re-download the module graph.
COPY api/go.mod api/go.sum ./api/
COPY image/go.mod image/go.sum ./image/
RUN cd image && go mod download

COPY api/ ./api/
COPY image/ ./image/

ARG VERSION=dev
RUN cd image && CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/haliphron-entrypoint ./cmd/haliphron-entrypoint

# --- what every agent has ----------------------------------------------------
FROM debian:bookworm-slim AS base

ARG DEBIAN_FRONTEND=noninteractive
ARG NODE_MAJOR=22
ARG GH_VERSION=2.63.2
ARG GLAB_VERSION=1.51.0
ARG TARGETARCH

# git-lfs and the two forge CLIs are here rather than installed at runtime for
# the reason the contract gives against "upstream image plus an entrypoint from
# a ConfigMap": versions that drift uncontrolled are versions nobody can
# reproduce on the second attempt.
#
# Node is here for every agent, those whose CLI is a single binary included: a
# stdio MCP server is most often started with npx.
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl git git-lfs jq openssh-client ripgrep tini \
 && curl -fsSL https://deb.nodesource.com/setup_${NODE_MAJOR}.x | bash - \
 && apt-get install -y --no-install-recommends nodejs \
 && curl -fsSL "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_${TARGETARCH}.tar.gz" \
    | tar -xz -C /tmp \
 && mv /tmp/gh_${GH_VERSION}_linux_${TARGETARCH}/bin/gh /usr/local/bin/gh \
 && curl -fsSL "https://gitlab.com/gitlab-org/cli/-/releases/v${GLAB_VERSION}/downloads/glab_${GLAB_VERSION}_linux_${TARGETARCH}.tar.gz" \
    | tar -xz -C /tmp \
 && mv /tmp/bin/glab /usr/local/bin/glab \
 && apt-get purge -y --auto-remove \
 && rm -rf /var/lib/apt/lists/* /tmp/*

# Non-root, and the image requires no write outside the four emptyDirs — and
# /repos, the fifth, mounted only for a run with extra repositories. It is
# created and owned here so that a Docker host's named volume, which starts as
# a copy of the image's directory, is writable by uid 1000 too.
RUN useradd --uid 1000 --create-home --home-dir /home/agent --shell /bin/bash agent \
 && mkdir -p /workspace /repos /haliphron/run /haliphron/role /haliphron/secrets \
 && chown -R 1000:1000 /workspace /repos /haliphron/run /home/agent

# Every cache the CLIs would put under a read-only root is redirected into
# $HOME, which is an emptyDir. This is the whole of what makes
# readOnlyRootFilesystem achievable rather than aspirational, and it is verified
# by `docker run --read-only` with tmpfs on the four directories — not by
# argument.
ENV HOME=/home/agent \
    XDG_CACHE_HOME=/home/agent/.cache \
    XDG_CONFIG_HOME=/home/agent/.config \
    XDG_DATA_HOME=/home/agent/.local/share \
    npm_config_cache=/home/agent/.npm \
    GIT_CONFIG_NOSYSTEM=1 \
    GIT_TERMINAL_PROMPT=0

WORKDIR /workspace

# tini reaps what an agent leaves behind. An MCP server started as a child and
# never waited for becomes a zombie, and a pod full of zombies hits the pid
# limit halfway through a long run.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/haliphron-entrypoint"]

# --- the agents ---------------------------------------------------------------
#
# Each CLI is installed globally, so that nothing has to be written under $HOME
# at first run — which is what a read-only root would refuse — and pinned, by the
# same argument as gh and glab above. It matters more here: the entrypoint
# depends on specific subcommands and flags, writes each CLI's configuration and
# reads its output, and all of those have changed between releases.
#
# HALIPHRON_IMAGE_AGENT says which agent the image carries; the entrypoint
# refuses a run of another before it clones anything. The entrypoint is copied
# last, so that a change to it does not install the CLI again.

FROM base AS claude-code
ARG CLAUDE_CODE_VERSION=2.1.332
RUN npm install -g --no-fund --no-audit @anthropic-ai/claude-code@${CLAUDE_CODE_VERSION} \
 && npm cache clean --force \
 && rm -rf /root/.npm
COPY --from=build /out/haliphron-entrypoint /usr/local/bin/haliphron-entrypoint
ARG VERSION=dev
ENV HALIPHRON_IMAGE_VERSION=${VERSION} \
    HALIPHRON_IMAGE_AGENT=claude-code \
    CLAUDE_CONFIG_DIR=/home/agent/.claude
USER 1000:1000

FROM base AS codex
ARG CODEX_VERSION=0.177.1
RUN npm install -g --no-fund --no-audit @openai/codex@${CODEX_VERSION} \
 && npm cache clean --force \
 && rm -rf /root/.npm
COPY --from=build /out/haliphron-entrypoint /usr/local/bin/haliphron-entrypoint
ARG VERSION=dev
ENV HALIPHRON_IMAGE_VERSION=${VERSION} \
    HALIPHRON_IMAGE_AGENT=codex \
    CODEX_HOME=/home/agent/.codex
USER 1000:1000

# OpenCode 2.x. The 1.x line (npm opencode-ai) has a different configuration
# shape and plugin API, and the entrypoint writes the 2.x one. The CLI is a
# single compiled binary; npm is only how its platform build is chosen, and the
# base's ripgrep is what keeps it from downloading its own on first use.
FROM base AS opencode
ARG OPENCODE_VERSION=2.5.1
RUN npm install -g --no-fund --no-audit @opencode/cli@${OPENCODE_VERSION} \
 && npm cache clean --force \
 && rm -rf /root/.npm
COPY --from=build /out/haliphron-entrypoint /usr/local/bin/haliphron-entrypoint
ARG VERSION=dev
ENV HALIPHRON_IMAGE_VERSION=${VERSION} \
    HALIPHRON_IMAGE_AGENT=opencode \
    OPENCODE_CONFIG_DIR=/home/agent/.config/opencode \
    OPENCODE_DISABLE_AUTOUPDATE=1
USER 1000:1000

# Google Antigravity's CLI, agy. A release is one file, published with the
# SHA-512 its own installer checks. Changing the version means changing both
# sums, from the release's manifest.
FROM base AS antigravity
ARG ANTIGRAVITY_VERSION=1.6.4
ARG ANTIGRAVITY_SHA512_AMD64=ec5844c3130cd78b9ccdb10ec9bf6f6ec960933b4cc3efe7c23c6a80b4635591d2a4b3cc9d8e25c5afe0b60adddca3452cbea67112bade42f09240ad5e1d3272
ARG ANTIGRAVITY_SHA512_ARM64=4ccca64dd7eb8aafcc0513350f4d7f3b46c71c2a71751eca329a0c492b4c59fe627d9e741786dcba0fb02c70143747392eb1380573ce0629690868afee409265
ARG TARGETARCH
RUN case "${TARGETARCH}" in \
      amd64) arch=x64 sum="${ANTIGRAVITY_SHA512_AMD64}" ;; \
      arm64) arch=arm64 sum="${ANTIGRAVITY_SHA512_ARM64}" ;; \
      *) echo "no antigravity build for ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && mkdir /tmp/agy && cd /tmp/agy \
 && curl -fsSL -o agy.tar.gz "https://github.com/google-antigravity/antigravity-cli/releases/download/${ANTIGRAVITY_VERSION}/agy_cli_linux_${arch}.tar.gz" \
 && echo "${sum}  agy.tar.gz" | sha512sum -c - \
 && tar -xzf agy.tar.gz antigravity \
 && install -m 0755 antigravity /usr/local/bin/agy \
 && cd / && rm -rf /tmp/agy
COPY --from=build /out/haliphron-entrypoint /usr/local/bin/haliphron-entrypoint
ARG VERSION=dev
ENV HALIPHRON_IMAGE_VERSION=${VERSION} \
    HALIPHRON_IMAGE_AGENT=antigravity \
    AGY_CLI_DISABLE_AUTO_UPDATE=1
USER 1000:1000

# A build without --target ends here rather than with whichever agent is last.
FROM base AS unspecified
RUN echo "choose an agent: --target claude-code, codex, opencode or antigravity" >&2; exit 1
