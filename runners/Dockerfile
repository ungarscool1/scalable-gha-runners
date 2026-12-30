# The CI builds this file for Ubuntu 24.04 and 26.04.
ARG UBUNTU_VERSION=26.04
FROM ubuntu:${UBUNTU_VERSION}
ARG NODE_VERSION=26.15.1

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl git gosu jq openssh-client unzip xz-utils zip \
    && install -d -m 0755 /etc/apt/keyrings \
    && curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc \
    && chmod a+r /etc/apt/keyrings/docker.asc \
    && . /etc/os-release \
    && echo "deb [signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu ${VERSION_CODENAME} stable" > /etc/apt/sources.list.d/docker.list \
    && apt-get update && apt-get install -y --no-install-recommends \
      docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin \
    && rm -rf /var/lib/apt/lists/*

RUN case "$(dpkg --print-architecture)" in amd64) arch=x64 ;; arm64) arch=arm64 ;; *) exit 1 ;; esac \
    && archive="node-v${NODE_VERSION}-linux-${arch}.tar.xz" \
    && cd /tmp \
    && curl -fsSLO "https://nodejs.org/dist/v${NODE_VERSION}/${archive}" \
    && curl -fsSLO "https://nodejs.org/dist/v${NODE_VERSION}/SHASUMS256.txt" \
    && grep "  ${archive}$" SHASUMS256.txt | sha256sum -c - \
    && tar -xJf "${archive}" -C /usr/local --strip-components=1 \
    && rm "${archive}" SHASUMS256.txt \
    && groupadd --system runner \
    && useradd --system --gid runner --groups docker --create-home --shell /bin/bash runner

# Heavy and rarely used packages are left out to keep the image quick to pull:
# the MySQL and PostgreSQL servers (use service containers), the JDK and Maven,
# LLVM and clang, xvfb and Mercurial.
ARG GO_VERSION=1.27.5
# Node.js no longer includes Corepack since version 25.
ARG COREPACK_VERSION=0.37.0
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
      apt-transport-https gpg gnupg2 tar gzip \
      cmake make gcc g++ pkg-config python3-venv python3-dev python3-pip \
      yq postgresql-client mysql-client \
      acl aria2 autoconf automake binutils bison brotli bzip2 coreutils dbus bind9-dnsutils dpkg dpkg-dev \
      fakeroot file findutils flex ftp haveged iproute2 iputils-ping \
      libnss3-tools libsqlite3-dev libssl-dev libtool libyaml-dev locales lz4 m4 \
      net-tools netcat-openbsd 7zip parallel patchelf pigz python-is-python3 rpm \
      rsync shellcheck sqlite3 ssh sshpass swig telnet time \
      tree tzdata wget zsync \
    && apt-get clean && rm -rf /var/lib/apt/lists/*

RUN deb_arch="$(dpkg --print-architecture)" \
    && case "${deb_arch}" in \
      amd64) aws_arch=x86_64 ;; \
      arm64) aws_arch=aarch64 ;; \
      *) exit 1 ;; \
    esac \
    && cd /tmp \
    && curl -fsSL "https://awscli.amazonaws.com/awscli-exe-linux-${aws_arch}.zip" -o awscliv2.zip \
    && unzip -q awscliv2.zip && ./aws/install \
    && rm -rf aws awscliv2.zip \
    && curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${deb_arch}.tar.gz" | tar -C /usr/local -xz \
    && ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/ \
    && version="$(curl -fsSL https://dl.k8s.io/release/stable.txt)" \
    && curl -fsSLO "https://dl.k8s.io/release/${version}/bin/linux/${deb_arch}/kubectl" \
    && curl -fsSLO "https://dl.k8s.io/release/${version}/bin/linux/${deb_arch}/kubectl.sha256" \
    && echo "$(cat kubectl.sha256)  kubectl" | sha256sum --check \
    && install -o root -g root -m 0755 kubectl /usr/local/bin/kubectl \
    && rm -f kubectl kubectl.sha256 \
    && curl -fsSL https://packages.buildkite.com/helm-linux/helm-debian/gpgkey | gpg --dearmor -o /usr/share/keyrings/helm.gpg \
    && echo "deb [signed-by=/usr/share/keyrings/helm.gpg] https://packages.buildkite.com/helm-linux/helm-debian/any/ any main" > /etc/apt/sources.list.d/helm-stable-debian.list \
    && curl -fsSL https://apt.releases.hashicorp.com/gpg | gpg --dearmor -o /usr/share/keyrings/hashicorp.gpg \
    && . /etc/os-release \
    && echo "deb [signed-by=/usr/share/keyrings/hashicorp.gpg] https://apt.releases.hashicorp.com ${VERSION_CODENAME} main" > /etc/apt/sources.list.d/hashicorp.list \
    && apt-get update && apt-get install -y --no-install-recommends helm terraform \
    && rm -rf /var/lib/apt/lists/* \
    && npm install --global "corepack@${COREPACK_VERSION}" \
    && corepack enable pnpm yarn \
    && npm cache clean --force

WORKDIR /home/runner
ARG GITHUB_RUNNER_VERSION=2.339.1
ARG GITHUB_RUNNER_AMD64_SHA256=54f810059f43463d2caf9d57fec2fc04fab8f57fd207c6d77be57ff7f07ba11f
ARG GITHUB_RUNNER_ARM64_SHA256=e281e58381a03c67a5f4387b0323ac57c879e24872a46e14570b1ef0690f49d0

RUN case "$(dpkg --print-architecture)" in \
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

COPY entrypoint.sh job-started.sh sudo /usr/local/bin/
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
