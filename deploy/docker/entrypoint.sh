#!/bin/sh
# 容器入口：准备数据目录，首次启动生成 config.json，然后 exec 服务进程。
# QM_PASSWORD 环境变量经 exec 原样透传给 serve，用于首次登录密码初始化；
# 其余附加参数（"$@"）原样追加在 serve 之后。
set -eu

CONFIG=/data/state/config.json

mkdir -p /data/state /data/vms /data/isos /data/utm

# 固件路径按镜像内实际安装的包探测（与 Dockerfile 逐架构安装一一对应，
# 均已在 packages.debian.org/bookworm 核实）：x86 用 OVMF 4M 变体，arm64
# 用 AAVMF，arm 用 AAVMF32。全部未命中则置空，由调用方决定降级方式。
detect_firmware() {
    FW_CODE=""
    FW_VARS=""
    if [ -f /usr/share/OVMF/OVMF_CODE_4M.fd ]; then
        FW_CODE=/usr/share/OVMF/OVMF_CODE_4M.fd
        FW_VARS=/usr/share/OVMF/OVMF_VARS_4M.fd
    elif [ -f /usr/share/AAVMF/AAVMF_CODE.fd ]; then
        FW_CODE=/usr/share/AAVMF/AAVMF_CODE.fd
        FW_VARS=/usr/share/AAVMF/AAVMF_VARS.fd
    elif [ -f /usr/share/AAVMF/AAVMF32_CODE.fd ]; then
        FW_CODE=/usr/share/AAVMF/AAVMF32_CODE.fd
        FW_VARS=/usr/share/AAVMF/AAVMF32_VARS.fd
    fi
}

# 原子写 config.json：临时文件建在目标同目录（同一文件系统），复制原文件
# 权限/属主后 mv 原子替换，避免 `cat > "$CONFIG"` 先截断导致中途失败留下空配置。
write_config_atomic() {
    content="$1"
    dir="$(dirname "$CONFIG")"
    tmp="$(mktemp "${dir}/.config.json.XXXXXX")"
    if [ -f "$CONFIG" ]; then
        # 保留原 mode/属主（无权 chown 时忽略告警，至少保证 mode 不变）。
        cp -p "$CONFIG" "$tmp" 2>/dev/null || true
        chmod --reference="$CONFIG" "$tmp" 2>/dev/null || true
        chown --reference="$CONFIG" "$tmp" 2>/dev/null || true
    else
        chmod 0644 "$tmp"
    fi
    if ! cat "$content" > "$tmp"; then
        rm -f "$tmp"
        return 1
    fi
    if ! mv -f "$tmp" "$CONFIG"; then
        rm -f "$tmp"
        return 1
    fi
}

config_field() {
    sed -n "s/.*\"$1\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$CONFIG" | head -n 1
}

file_field() {
    sed -n "s/.*\"$2\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$1" | head -n 1
}

# 镜像内已知 UEFI 固件路径样式（Debian ovmf / qemu-efi-aarch64 / qemu-efi-arm）。
# 只有这类路径或缺失/半配置才自愈；用户自定义未知路径一律告警保留。
is_known_firmware_path() {
    case "$1" in
        /usr/share/OVMF/*|/usr/share/AAVMF/*) return 0 ;;
        *) return 1 ;;
    esac
}

replace_existing_firmware() {
    sed -e "s|\"firmware_code\"[[:space:]]*:[[:space:]]*\"[^\"]*\"|\"firmware_code\": \"${FW_CODE}\"|" \
        -e "s|\"firmware_vars\"[[:space:]]*:[[:space:]]*\"[^\"]*\"|\"firmware_vars\": \"${FW_VARS}\"|" \
        "$1" > "$2"
}

# insert_missing_firmware <src> <add_code:0|1> <add_vars:0|1> <dst>
# 仅在顶层 } 独占一行且已有 firmware 字段独占一行的多行 JSON 上补全缺失字段；
# 无法安全插入时返回非 0，由调用方告警并保留原配置。
insert_missing_firmware() {
    awk -v code="$FW_CODE" -v vars="$FW_VARS" -v add_code="$2" -v add_vars="$3" '
        { lines[NR] = $0 }
        END {
            last = 0
            for (i = NR; i >= 1; i--) {
                if (lines[i] ~ /^[[:space:]]*}[[:space:]]*$/) { last = i; break }
            }
            if (last == 0) exit 2
            prev = last - 1
            while (prev >= 1 && lines[prev] ~ /^[[:space:]]*$/) prev--
            need_comma = 0
            if (prev >= 1 && lines[prev] !~ /,[[:space:]]*$/ && lines[prev] !~ /^[[:space:]]*\{[[:space:]]*$/) {
                need_comma = 1
            }
            for (i = 1; i < last; i++) {
                if (i == prev && need_comma) print lines[i] ","
                else print lines[i]
            }
            n = 0
            if (add_code == "1") { extra[++n] = "  \"firmware_code\": \"" code "\"" }
            if (add_vars == "1") { extra[++n] = "  \"firmware_vars\": \"" vars "\"" }
            for (j = 1; j <= n; j++) {
                if (j < n) print extra[j] ","
                else print extra[j]
            }
            for (i = last; i <= NR; i++) print lines[i]
        }' "$1" > "$4"
}

if [ ! -f "$CONFIG" ]; then
    detect_firmware

    FW_JSON=""
    if [ -n "$FW_CODE" ]; then
        FW_JSON=",
  \"firmware_code\": \"${FW_CODE}\",
  \"firmware_vars\": \"${FW_VARS}\""
    fi

    # state_dir/vms_dir/utm_root 必须是容器内绝对路径（internal/config
    # config.go Validate 强制非空绝对路径，drivers_dir 可为空故不写）。
    # auto_install_qemu=false：容器内 QEMU 由发行版包提供，禁止运行时下载。
    NEW_CONFIG="$(mktemp "${CONFIG}.new.XXXXXX")"
    cat > "$NEW_CONFIG" <<EOF
{
  "listen": "0.0.0.0:8787",
  "state_dir": "/data/state",
  "vms_dir": "/data/vms",
  "utm_root": "/data/utm",
  "iso_dirs": ["/data/isos"],
  "auto_install_qemu": false${FW_JSON}
}
EOF
    if ! write_config_atomic "$NEW_CONFIG"; then
        rm -f "$NEW_CONFIG"
        echo "entrypoint: 错误：写入 $CONFIG 失败" >&2
        exit 1
    fi
    rm -f "$NEW_CONFIG"
    echo "entrypoint: 已生成 $CONFIG"
else
    CUR_CODE="$(config_field firmware_code)"
    CUR_VARS="$(config_field firmware_vars)"
    HEAL="none"

    if [ -z "$CUR_CODE" ] && [ -z "$CUR_VARS" ]; then
        HEAL="fill"
    elif [ -f "$CUR_CODE" ] && [ -f "$CUR_VARS" ]; then
        # 本镜像内两文件都在：无论是否已知样式都保持原样。
        HEAL="none"
    elif [ -z "$CUR_CODE" ] || [ -z "$CUR_VARS" ]; then
        # 半配置：已配置的一项若属镜像已知样式则按本镜像固件补齐两字段；
        # 若是自定义未知路径则告警并原样保留（不能只改一项）。
        PRESENT="$CUR_CODE"
        if [ -z "$PRESENT" ]; then
            PRESENT="$CUR_VARS"
        fi
        if is_known_firmware_path "$PRESENT"; then
            HEAL="fill"
        else
            echo "entrypoint: 警告：config.json 的固件字段不完整且已配置路径不是镜像已知样式，保留原配置不改写（code=${CUR_CODE:-<未配置>} vars=${CUR_VARS:-<未配置>}）" >&2
        fi
    elif is_known_firmware_path "$CUR_CODE" && is_known_firmware_path "$CUR_VARS"; then
        # 换架构复用数据卷：已知样式路径在本镜像不存在，按本镜像固件改写两字段。
        HEAL="rewrite"
    else
        echo "entrypoint: 警告：config.json 的自定义固件路径在本镜像不存在，保留原配置不改写（code=${CUR_CODE} vars=${CUR_VARS}）" >&2
    fi

    if [ "$HEAL" != "none" ]; then
        if [ ! -w "$CONFIG" ] || [ ! -w "$(dirname "$CONFIG")" ]; then
            echo "entrypoint: 警告：$CONFIG 不可写，跳过固件路径自愈，保留原配置" >&2
        else
            detect_firmware
            if [ -z "$FW_CODE" ]; then
                echo "entrypoint: 警告：config.json 固件字段缺失或不完整，但本镜像没有 UEFI 固件包，保留原配置（BIOS 客户机不受影响）" >&2
            else
                RENDER_A="$(mktemp "${CONFIG}.render.XXXXXX")"
                RENDER_B="$(mktemp "${CONFIG}.rendered.XXXXXX")"
                replace_existing_firmware "$CONFIG" "$RENDER_A"
                ADD_CODE=0
                ADD_VARS=0
                if [ -z "$CUR_CODE" ]; then ADD_CODE=1; fi
                if [ -z "$CUR_VARS" ]; then ADD_VARS=1; fi
                RENDERED="$RENDER_A"
                INSERT_FAILED=0
                if [ "$ADD_CODE" = "1" ] || [ "$ADD_VARS" = "1" ]; then
                    if insert_missing_firmware "$RENDER_A" "$ADD_CODE" "$ADD_VARS" "$RENDER_B"; then
                        RENDERED="$RENDER_B"
                    else
                        INSERT_FAILED=1
                    fi
                fi
                if [ "$INSERT_FAILED" = "1" ]; then
                    rm -f "$RENDER_A" "$RENDER_B"
                    echo "entrypoint: 警告：无法在 config.json 中补全缺失的固件字段（非多行 JSON 格式），保留原配置" >&2
                else
                    NEW_CODE="$(file_field "$RENDERED" firmware_code)"
                    NEW_VARS="$(file_field "$RENDERED" firmware_vars)"
                    if [ "$NEW_CODE" != "$FW_CODE" ] || [ "$NEW_VARS" != "$FW_VARS" ]; then
                        rm -f "$RENDER_A" "$RENDER_B"
                        echo "entrypoint: 警告：固件路径改写预检失败，保留原配置（期望 ${FW_CODE} / ${FW_VARS}）" >&2
                    else
                        if ! write_config_atomic "$RENDERED"; then
                            rm -f "$RENDER_A" "$RENDER_B"
                            echo "entrypoint: 错误：写入 $CONFIG 失败" >&2
                            exit 1
                        fi
                        rm -f "$RENDER_A" "$RENDER_B"
                        READ_CODE="$(config_field firmware_code)"
                        READ_VARS="$(config_field firmware_vars)"
                        if [ "$READ_CODE" != "$FW_CODE" ] || [ "$READ_VARS" != "$FW_VARS" ]; then
                            echo "entrypoint: 错误：config.json 固件路径回读校验失败：期望 ${FW_CODE} / ${FW_VARS}，实际 ${READ_CODE:-<空>} / ${READ_VARS:-<空>}" >&2
                            exit 1
                        fi
                        echo "entrypoint: config.json 固件路径已自愈为 ${FW_CODE} / ${FW_VARS}（原 ${CUR_CODE:-<未配置>} / ${CUR_VARS:-<未配置>}）"
                    fi
                fi
            fi
        fi
    fi
fi

exec /app/qemu-manager serve --config "$CONFIG" "$@"
