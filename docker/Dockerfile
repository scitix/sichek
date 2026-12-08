ARG CUDA_VERSION=12.9.1
FROM nvidia/cuda:${CUDA_VERSION}-base-ubuntu22.04 AS build

ARG GO_VERSION=1.23.3
ARG GORELEASER_VERSION=v2.13.1

RUN mv /etc/apt/sources.list.d/cuda*.list /tmp/disabled-cuda.list 2>/dev/null || true && \
    apt-get update && \
    apt-get install -y --no-install-recommends \
        build-essential gcc g++ curl git wget ca-certificates && \
    rm -rf /var/lib/apt/lists/*

# Install Go
RUN curl -fsSL https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz | \
    tar -C /usr/local -xz && \
    ln -s /usr/local/go/bin/go /usr/local/bin/go

# Install GoReleaser
RUN curl -fsSL https://github.com/goreleaser/goreleaser/releases/download/${GORELEASER_VERSION}/goreleaser_Linux_x86_64.tar.gz | \
    tar -xz -C /usr/local/bin goreleaser && \
    goreleaser --version

ENV GOSUMDB=off
WORKDIR /go/src/sichek

COPY . .

ARG BUILD_TIME
ARG INCLUDE_SICL=false
# Release builds pass these so the version stamp does not depend on whether the git
# tag is visible inside the build context (see scripts/assert-version.sh).
ARG SICHEK_VERSION=
ARG EXPECT_VERSION=
ARG SICL_PKG_VERSION=v0.2.1
ARG SICL_PKG_NAME=sicl-nccl2.29.2-1-cuda12.9-ompi4.1.8-ubuntu22.04-20260128.run

RUN if [ -n "$BUILD_TIME" ]; then \
      BUILD_TIME=$BUILD_TIME \
      INCLUDE_SICL=$INCLUDE_SICL \
      SICL_PKG_VERSION=$SICL_PKG_VERSION \
      SICL_PKG_NAME=$SICL_PKG_NAME \
      SICHEK_VERSION=$SICHEK_VERSION \
      goreleaser release --snapshot --clean ; \
    else \
      INCLUDE_SICL=$INCLUDE_SICL \
      SICL_PKG_VERSION=$SICL_PKG_VERSION \
      SICL_PKG_NAME=$SICL_PKG_NAME \
      SICHEK_VERSION=$SICHEK_VERSION \
      goreleaser release --snapshot --clean ; \
    fi

# Fail here, not on a node: a binary stamped v0.0.0 (or anything other than
# EXPECT_VERSION) means goreleaser could not see the git tag in the build context.
# v0.8.5 shipped that way — see scripts/assert-version.sh.
RUN BIN=$(ls -d dist/sichek_linux_*/sichek 2>/dev/null | head -n1); \
    if [ -z "$BIN" ]; then echo "FATAL: no sichek binary under dist/" >&2; exit 1; fi; \
    bash scripts/assert-version.sh "$BIN" "$EXPECT_VERSION"

FROM nvidia/cuda:${CUDA_VERSION}-base-ubuntu22.04

ENV DEBIAN_FRONTEND=noninteractive
ENV TZ=Asia/Shanghai
ENV NVIDIA_VISIBLE_DEVICES=""

RUN mv /etc/apt/sources.list.d/cuda*.list /tmp/disabled-cuda.list 2>/dev/null || true && \
    apt-get update && \
    apt-get install -y --no-install-recommends \
        vim curl tzdata ca-certificates \
        openssh-server openssh-client \
        iproute2 iputils-ping jq \
        libnuma1 numactl rdmacm-utils perftest xz-utils \
        dmidecode ethtool && \
    ln -fs /usr/share/zoneinfo/${TZ} /etc/localtime && \
    dpkg-reconfigure --frontend noninteractive tzdata && \
    apt-get clean && rm -rf /var/lib/apt/lists/*

# Helm (runtime tool)
RUN curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 | bash

WORKDIR /opt/sichek
COPY --from=build /go/src/sichek/dist ./dist

ARG SICL_PKG_VERSION=v0.2.1
ARG SICL_PKG_NAME=sicl-nccl2.29.2-1-cuda12.9-ompi4.1.8-ubuntu22.04-20260128.run

RUN curl -fsSL -o ./dist/${SICL_PKG_NAME} \
    https://github.com/scitix/nccl-tests/releases/download/${SICL_PKG_VERSION}/${SICL_PKG_NAME} && \
    bash ./dist/${SICL_PKG_NAME} && \
    dpkg -i ./dist/sichek_*_linux_amd64.deb

ENV SIHPC_HOME=/usr/local/sihpc
ENV PATH=${SIHPC_HOME}/bin:$PATH
ENV LD_LIBRARY_PATH=${SIHPC_HOME}/lib:/usr/local/cuda/lib64:$LD_LIBRARY_PATH
ENV OMPI_MCA_opal_prefix=${SIHPC_HOME}
ENV OPAL_PREFIX=${SIHPC_HOME}

# SSH dependencies for MPI
RUN sed -i 's/[ #]\(.*StrictHostKeyChecking \).*/ \1no/g' /etc/ssh/ssh_config && \
    echo "    UserKnownHostsFile /dev/null" >> /etc/ssh/ssh_config && \
    sed -i 's/#\(StrictModes \).*/\1no/g' /etc/ssh/sshd_config && \
    mkdir -p /var/run/sshd /root/.ssh && \
    chmod 700 /root/.ssh
RUN ssh-keygen -t rsa -f /root/.ssh/id_rsa -q -N "" && \
    cat /root/.ssh/id_rsa.pub >> /root/.ssh/authorized_keys && \
    chmod 600 /root/.ssh/authorized_keys

EXPOSE 22
