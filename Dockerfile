# syntax=docker/dockerfile:1

# 多阶段交叉编译：build 段固定在构建机原生架构（$BUILDPLATFORM）跑 Go，
# 由 TARGETOS/TARGETARCH 决定产物；runtime 段按目标架构拉对应 debian 镜像。
# 这样 arm64/arm/v7 的 Go 编译无需模拟，只有 runtime 层的 apt 安装走目标架构。
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build

ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
ARG VERSION=dev
ARG COMMIT=dev
ARG BUILD_DATE=unknown

WORKDIR /src

# 先拷依赖清单并单独 download：源码变动不重拉模块（配合下面的缓存挂载）。
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

# CGO_ENABLED=0 纯静态交叉编译。linux/arm 时 buildx 以 TARGETVARIANT 传
# v7/v6 等，按 GOARM 约定去掉 v 前缀；变体为空时清空导出，交给 Go 默认值。
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    set -eux; \
    export GOOS="$TARGETOS" GOARCH="$TARGETARCH"; \
    case "$TARGETARCH" in \
      arm) export GOARM="${TARGETVARIANT#v}";; \
    esac; \
    if [ -z "${GOARM:-}" ]; then unset GOARM; fi; \
    go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildDate=${BUILD_DATE}" \
      -o /out/qemu-manager ./cmd/qemu-manager

FROM debian:bookworm-slim

ARG TARGETARCH

# QEMU 用发行版包（官方多架构维护，bookworm 对全部目标架构有构建）：
# qemu-system-x86 提供 x86_64/i386 模拟器，qemu-system-arm 提供
# aarch64/arm 模拟器，qemu-utils 提供 qemu-img，iputils-ping 供 ARP 探测与
# 连通性检查（无权限时相关网络发现会降级，不影响启动 VM），
# ca-certificates 供 HTTPS 外联。EDK2 UEFI 固件按目标架构装对应包（均为
# arch:all）：amd64 → ovmf（OVMF_CODE_4M/VARS_4M），arm64 → qemu-efi-aarch64
# （AAVMF_CODE/VARS），arm/v7 → qemu-efi-arm（AAVMF32_CODE/VARS）。每个镜像
# 只带本架构客户机固件以控制体积。
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
         ca-certificates \
         iputils-ping \
         qemu-system-arm \
         qemu-system-x86 \
         qemu-utils \
    && case "$TARGETARCH" in \
         amd64) apt-get install -y --no-install-recommends ovmf ;; \
         arm64) apt-get install -y --no-install-recommends qemu-efi-aarch64 ;; \
         arm)   apt-get install -y --no-install-recommends qemu-efi-arm ;; \
         *)     echo "unsupported TARGETARCH: $TARGETARCH" >&2; exit 1 ;; \
       esac \
    && rm -rf /var/lib/apt/lists/*

# 非 root 运行（uid/gid 1000）。/data 布局与 entrypoint 生成的 config.json
# 一致；bind 挂载时宿主目录需可被 uid 1000 写入。
RUN groupadd --gid 1000 qm \
    && useradd --uid 1000 --gid 1000 --create-home --shell /usr/sbin/nologin qm \
    && mkdir -p /data/state /data/vms /data/isos /data/utm /app \
    && chown -R 1000:1000 /data

COPY --from=build /out/qemu-manager /app/qemu-manager
COPY deploy/docker/entrypoint.sh /app/entrypoint.sh
RUN chmod 0755 /app/qemu-manager /app/entrypoint.sh

USER 1000:1000
WORKDIR /data

VOLUME ["/data/state", "/data/vms", "/data/isos", "/data/utm"]

# 管理面端口：UI/API/noVNC WebSocket 同端口，纯 HTTP。VM 的 VNC(5910-5999)/
# SSH(2200-2299) 端口留在容器网络内，经 8787 的 noVNC 访问，不应对外映射。
EXPOSE 8787

ENTRYPOINT ["/app/entrypoint.sh"]
