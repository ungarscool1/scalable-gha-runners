FROM ubuntu:24.04 AS base
ARG TARGETARCH=arm64
ARG NODE_VERSION=24.15.0

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl git gosu jq openssh-client unzip xz-utils zip \
      postgresql-client mysql-client sqlite3 build-essential pkg-config make \
      python3-pip python3-venv netcat-openbsd dnsutils rsync wget tree shellcheck acl \
    && install -d -m 0755 /etc/apt/keyrings \
    && curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc \
    && chmod a+r /etc/apt/keyrings/docker.asc \
    && echo "deb [arch=${TARGETARCH} signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable" > /etc/apt/sources.list.d/docker.list \
    && apt-get update && apt-get install -y --no-install-recommends \
      docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin \
    && rm -rf /var/lib/apt/lists/*

RUN case "${TARGETARCH}" in amd64) arch=x64 ;; arm64) arch=arm64 ;; *) exit 1 ;; esac \
    && archive="node-v${NODE_VERSION}-linux-${arch}.tar.xz" \
    && cd /tmp \
    && curl -fsSLO "https://nodejs.org/dist/v${NODE_VERSION}/${archive}" \
    && curl -fsSLO "https://nodejs.org/dist/v${NODE_VERSION}/SHASUMS256.txt" \
    && grep "  ${archive}$" SHASUMS256.txt | sha256sum -c - \
    && tar -xJf "${archive}" -C /usr/local --strip-components=1 \
    && rm "${archive}" SHASUMS256.txt \
    && groupadd --system runner \
    && useradd --system --gid runner --groups docker --create-home --shell /bin/bash runner

COPY entrypoint.sh job-started.sh /usr/local/bin/
WORKDIR /home/runner
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]

FROM base AS github
ARG TARGETARCH=arm64
ARG GITHUB_RUNNER_VERSION=2.339.1
ARG GITHUB_RUNNER_AMD64_SHA256=54f810059f43463d2caf9d57fec2fc04fab8f57fd207c6d77be57ff7f07ba11f
ARG GITHUB_RUNNER_ARM64_SHA256=e281e58381a03c67a5f4387b0323ac57c879e24872a46e14570b1ef0690f49d0

RUN case "${TARGETARCH}" in \
      amd64) arch=x64; checksum="${GITHUB_RUNNER_AMD64_SHA256}" ;; \
      arm64) arch=arm64; checksum="${GITHUB_RUNNER_ARM64_SHA256}" ;; \
      *) exit 1 ;; \
    esac \
    && archive="actions-runner-linux-${arch}-${GITHUB_RUNNER_VERSION}.tar.gz" \
    && curl -fsSL "https://github.com/actions/runner/releases/download/v${GITHUB_RUNNER_VERSION}/${archive}" -o "/tmp/${archive}" \
    && echo "${checksum}  /tmp/${archive}" | sha256sum -c - \
    && tar -xzf "/tmp/${archive}" \
    && rm "/tmp/${archive}" \
    && ./bin/installdependencies.sh \
    && rm -rf /var/lib/apt/lists/* \
    && chown -R runner:runner /home/runner

FROM base AS gitea
ARG TARGETARCH=arm64
ARG GITEA_RUNNER_VERSION=6.2.1
ARG GITEA_RUNNER_AMD64_SHA256=33bc8cbfa9ae8f509f82c9a998000d041bb6e6d735dc444955739321957e297a
ARG GITEA_RUNNER_ARM64_SHA256=fa221a0a64e56acabec12f6c1037509e9b4501f5d2709a4cf5cb882005e4a0ce

RUN case "${TARGETARCH}" in \
      amd64) checksum="${GITEA_RUNNER_AMD64_SHA256}" ;; \
      arm64) checksum="${GITEA_RUNNER_ARM64_SHA256}" ;; \
      *) exit 1 ;; \
    esac \
    && archive="gitea-runner-${GITEA_RUNNER_VERSION}-linux-${TARGETARCH}.xz" \
    && curl -fsSL "https://gitea.com/gitea/runner/releases/download/v${GITEA_RUNNER_VERSION}/${archive}" -o "/tmp/${archive}" \
    && echo "${checksum}  /tmp/${archive}" | sha256sum -c - \
    && xz -dc "/tmp/${archive}" > /usr/local/bin/gitea-runner \
    && rm "/tmp/${archive}" \
    && chmod 0755 /usr/local/bin/gitea-runner
