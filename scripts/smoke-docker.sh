#!/usr/bin/env bash
# Docker 多架构镜像冒烟（验收 A6/A7）：
#   1) 双架构镜像可构建（tag 带 git short sha，sha 变化即重建；arm64 原生 / amd64 模拟）
#   2) 容器起服务：登录页 200、容器内 config.json 生成且全绝对路径、固件文件存在、ping 可用性报告
#   3) arm64 容器固件自愈：挂载带错误架构固件路径的 config.json，验证被改写为 AAVMF 且 JSON 合法
# 用法：bash scripts/smoke-docker.sh
# 标记：docker-build-ok / docker-run-ok / docker-run-amd64-ok / firmware-selfheal-ok / smoke-docker-all-ok
set -euo pipefail
cd "$(dirname "$0")/.."

PORT_ARM=18788
PORT_AMD=18789
PORT_HEAL=18790
SHA="$(git rev-parse --short HEAD 2>/dev/null || echo nogit)"
IMG_ARM="qm-local:smoke-arm64-${SHA}"
IMG_AMD="qm-local:smoke-amd64-${SHA}"
LOG_DIR="tmp/2026-12-31"
BUILD_LOG_ARM="$LOG_DIR/smoke-docker-build-arm64.log"
BUILD_LOG_AMD="$LOG_DIR/smoke-docker-build-amd64.log"
FIXTURE_DIR=""
mkdir -p "$LOG_DIR"

cleanup() {
  docker rm -f qm-smoke-arm qm-smoke-amd qm-smoke-heal >/dev/null 2>&1 || true
  if [ -n "$FIXTURE_DIR" ]; then
    rm -rf "$FIXTURE_DIR"
  fi
}
trap cleanup EXIT

# 先清掉同名旧容器，避免旧容器占用端口把预检误判为外部占用。
docker rm -f qm-smoke-arm qm-smoke-amd qm-smoke-heal >/dev/null 2>&1 || true

# 端口预检：宿主机端口被占用时直接报错退出，避免连到别的进程造成假通过。
for port in "$PORT_ARM" "$PORT_AMD" "$PORT_HEAL"; do
  if command -v lsof >/dev/null 2>&1; then
    holder="$(lsof -nP -i :"$port" 2>/dev/null || true)"
    if [ -n "$holder" ]; then
      echo "端口 $port 已被占用，请先释放后重试：" >&2
      echo "$holder" >&2
      exit 1
    fi
  fi
done

build_image() {
  local image="$1" platform="$2" log="$3"
  if docker image inspect "$image" >/dev/null 2>&1; then
    return 0
  fi
  if ! docker build -t "$image" --platform "$platform" . > "$log" 2>&1; then
    echo "镜像 $image 构建失败，构建日志：$log" >&2
    tail -n 30 "$log" >&2 || true
    return 1
  fi
}
build_image "$IMG_ARM" linux/arm64 "$BUILD_LOG_ARM"
build_image "$IMG_AMD" linux/amd64 "$BUILD_LOG_AMD"
echo "docker-build-ok"

wait_login() {
  local port="$1" name="$2" code=""
  for i in $(seq 1 40); do
    code=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/login" || true)
    [ "$code" = "200" ] && return 0
    if ! docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null | grep -qx true; then
      echo "容器 $name 已退出，日志：" >&2
      docker logs "$name" >&2 || true
      return 1
    fi
    sleep 0.5
  done
  echo "容器 $name 登录页未就绪（端口 $port，最后状态 $code）" >&2
  docker logs "$name" >&2 || true
  return 1
}

# 1) arm64 正常启动：config.json 自动生成且全绝对路径。
docker run -d --rm --name qm-smoke-arm --platform linux/arm64 -p "$PORT_ARM":8787 "$IMG_ARM" > /dev/null
wait_login "$PORT_ARM" qm-smoke-arm
docker exec qm-smoke-arm test -f /data/state/config.json
docker exec qm-smoke-arm sh -c 'grep -q "\"state_dir\": \"/data/state\"" /data/state/config.json'
echo "docker-run-ok"

# 2) arm64 固件自愈：宿主机预置错误架构（OVMF）固件路径的 config.json，
# 以目录卷挂到容器 /data/state（单文件 bind mount 无法原子 mv 替换，故挂目录）。
FIXTURE_DIR="$(mktemp -d "$PWD/$LOG_DIR/qm-firmware-selfheal.XXXXXX")"
chmod 0777 "$FIXTURE_DIR"
cat > "$FIXTURE_DIR/config.json" <<'EOF'
{
  "listen": "0.0.0.0:8787",
  "state_dir": "/data/state",
  "vms_dir": "/data/vms",
  "utm_root": "/data/utm",
  "iso_dirs": ["/data/isos"],
  "auto_install_qemu": false,
  "firmware_code": "/usr/share/OVMF/OVMF_CODE_4M.fd",
  "firmware_vars": "/usr/share/OVMF/OVMF_VARS_4M.fd"
}
EOF
chmod 0666 "$FIXTURE_DIR/config.json"
docker run -d --rm --name qm-smoke-heal --platform linux/arm64 \
  -p "$PORT_HEAL":8787 -v "$FIXTURE_DIR:/data/state" "$IMG_ARM" > /dev/null
wait_login "$PORT_HEAL" qm-smoke-heal
python3 -c 'import json,sys; json.load(open(sys.argv[1]))' "$FIXTURE_DIR/config.json"
grep -q '"firmware_code": "/usr/share/AAVMF/AAVMF_CODE.fd"' "$FIXTURE_DIR/config.json" || {
  echo "固件自愈后 firmware_code 不是 AAVMF 路径：" >&2
  cat "$FIXTURE_DIR/config.json" >&2
  exit 1
}
grep -q '"firmware_vars": "/usr/share/AAVMF/AAVMF_VARS.fd"' "$FIXTURE_DIR/config.json" || {
  echo "固件自愈后 firmware_vars 不是 AAVMF 路径：" >&2
  cat "$FIXTURE_DIR/config.json" >&2
  exit 1
}
grep -q '"state_dir": "/data/state"' "$FIXTURE_DIR/config.json"
docker exec qm-smoke-heal test -f /usr/share/AAVMF/AAVMF_CODE.fd
docker exec qm-smoke-heal test -f /usr/share/AAVMF/AAVMF_VARS.fd
echo "firmware-selfheal-ok"

# 3) amd64 模拟运行：显式 --platform 消除宿主机平台不匹配告警。
docker run -d --rm --name qm-smoke-amd --platform linux/amd64 -p "$PORT_AMD":8787 "$IMG_AMD" > /dev/null
wait_login "$PORT_AMD" qm-smoke-amd
echo "docker-run-amd64-ok"

# 信息性报告：容器内 ping 的 cap_net_raw 能力（局域网扫描依赖；缺 cap 时宿主可 --cap-add NET_RAW）
if docker exec qm-smoke-amd ping -c1 -W1 127.0.0.1 >/dev/null 2>&1; then
  echo "container-ping-ok"
else
  echo "container-ping-weak：容器内 ping 不可用（局域网扫描需 --cap-add NET_RAW 或 host 网络）"
fi

echo "smoke-docker-all-ok"
