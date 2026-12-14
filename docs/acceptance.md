# QEMU Manager 首版验收清单（可执行）

- 对应设计：`design.md` 1.0
- 对应计划：`task/2026-12-10-立项.md`
- 执行角色：tester（主代理复核）；架构代理不启动/停止 VM
- 原则：**UTM 的停止/启动由验收人员通过 UTM 界面手动完成，qemu-manager 绝不操作 UTM 进程**。每项都必须留命令输出/截图作为证据。

---

## 0. 执行前约定

```bash
PROJ=/Volumes/data/code/ai/qemumanager
BIN=/Users/example/apps/tools/qemu-manager/bin/qemu-manager
STATE="$HOME/Library/Application Support/QemuManager"
BASE=http://127.0.0.1:8787
VMS_DIR=/Volumes/data/qemu-manager/vms
UID_NUM="$(id -u)"
EVID="$PROJ/tmp/acceptance-$(date +%Y%m%d-%H%M%S)"
mkdir -p "$EVID"
set -o pipefail
```

说明：

- 所有命令在 macOS zsh/bash 下执行；`jq`、`curl`、`nc`、`shasum`、`lsof` 为系统自带或已确认存在。
- 以下命令块默认在**同一个 shell** 中连续执行；若逐块新开 shell，先重新执行本节变量与 `set -o pipefail`。
- 每项证据写入 `$EVID`，最终汇总为 `$EVID/summary.md`（tester 写）。
- 失败即停：先修因，再重跑该 Gate；不得跳过失败项。重跑前先清理 `acc-*` 测试 VM（或改名），避免名称冲突。
- 验收结束后必须恢复 UTM 的 2403-5902 运行（Gate Z）。

### 0.1 环境预检

| 检查 | 命令 | 预期 |
|---|---|---|
| Go | `go version` | `go1.27.1 darwin/arm64` |
| QEMU | `/opt/homebrew/bin/qemu-system-aarch64 --version \| head -1` | `QEMU emulator version 11.1.0` |
| qemu-img | `/opt/homebrew/bin/qemu-img --version \| head -1` | `qemu-img version 11.1.0` |
| 固件 | `ls -l /opt/homebrew/share/qemu/edk2-aarch64-code.fd /opt/homebrew/share/qemu/edk2-arm-vars.fd` | 两个文件均 67108864 字节 |
| TigerVNC | `test -x /Applications/TigerVNC.app/Contents/MacOS/vncviewer && echo OK` | `OK` |
| 8787 空闲 | `lsof -nP -iTCP:8787 -sTCP:LISTEN` | 无输出 |
| UTM bundle 数 | `find /Volumes/data/utm -name '*.utm' -type d \| wc -l` | `14` |

证据：`$EVID/00-env.txt`（保存以上输出）。

---

## Gate A：静态检查、构建、依赖

### A1 gofmt

```bash
cd "$PROJ"
gofmt -l . | tee "$EVID/A1-gofmt.txt"
```

预期：文件为空（无输出）。任何 `.go` 文件列出即失败。

### A2 go vet

```bash
cd "$PROJ"
go vet ./... 2>&1 | tee "$EVID/A2-vet.txt"
```

预期：退出码 0，无输出。

### A3 单元测试

```bash
cd "$PROJ"
go test ./... 2>&1 | tee "$EVID/A3-test.txt"
```

预期：所有包 `ok`，无 `FAIL`、无 `SKIP`（E2E 默认跳过除外）。

### A4 构建

```bash
cd "$PROJ"
mkdir -p "$(dirname "$BIN")"
CGO_ENABLED=0 go build -trimpath -o "$BIN" ./cmd/qemu-manager 2>&1 | tee "$EVID/A4-build.txt"
ls -l "$BIN" | tee -a "$EVID/A4-build.txt"
"$BIN" version | tee -a "$EVID/A4-build.txt"
```

预期：退出码 0；二进制存在且可执行；`version` 输出非空。

### A5 依赖清单（标准库 + coder/websocket）

本节的依赖清单取自 macOS 验收环境（仅 macOS）。

```bash
cd "$PROJ"
go list -m all | tee "$EVID/A5-modules.txt"
cat go.mod | tee -a "$EVID/A5-modules.txt"
```

预期：`go list -m all` 只有 `qemu-manager` 与 `github.com/coder/websocket`；`go.mod` 除该 WebSocket 库外无其它第三方 `require`。

---

## Gate B：单元测试覆盖点（必须真实通过）

用以下命令跑出详细结果；测试名允许同义拆分，但下表的**覆盖点**必须全部有对应测试且 PASS。

```bash
cd "$PROJ"
go test -v ./internal/... 2>&1 | tee "$EVID/B-unit-verbose.txt"
```

| 包 | 覆盖点 | 期望证据 |
|---|---|---|
| `internal/utm` | plist JSON 解析、缺失 `ImageName`、Drive 顺序、空 CD 跳过重排、direct kernel、`-append` 单元素/剥引号、`-vnc :N` 剥离、CPUCount=0→4、TCG+cortex-a72、RTCLocalTime、efi_vars qcow2/raw、Shared/Bridged 警告、自动 SSH 转发、同 UUID/同盘扫描去重、Apple/非 aarch64 拒绝 | 对应 `--- PASS` 行 |
| `internal/qemu` | UEFI pflash、direct kernel 无 pflash、VirtIO/NVMe/USB-CD、只读、NAT hostfwd、VNC 显式 loopback、TCG、音频默认关、`-S` 永不出现、ExtraArgs 白名单、端口范围/保留/冲突、QMP 握手/事件/error | 对应 `--- PASS` 行 |
| `internal/store` | 原子写+tmp/rename、`.bak` 恢复、损坏回退、深拷贝、端口聚合、名称/ID 唯一 | 对应 `--- PASS` 行 |
| `internal/api` | health、写 token 缺失/错误、Origin/Host、PATCH running 409、导入 VM 删盘保护、logs tail 上限、import scan 结果 | 对应 `--- PASS` 行 |
| `internal/app` | 新建、导入去重、端口分配持久化、删除新 VM 磁盘、reset UTM 默认、备注 PATCH（设置/清空/超限 400/缺字段不改原值/GET 回显）、启动不自动拉 viewer | 对应 `--- PASS` 行 |

最低要求命令（若测试名与建议一致）：

```bash
cd "$PROJ"
go test -v ./internal/utm -run 'Test(ParseConfigJSON|NormalizeDirectKernelAppend|NormalizeEmptyCDBootIndex|NormalizeCPUCountZero|NormalizeTCG|NormalizeEfiVars|NormalizeSharedNetworkSSH|ScanBundlesDedup|UnsupportedBackend)' | tee "$EVID/B-utm.txt"
go test -v ./internal/qemu -run 'Test(BuildPlanUEFI|BuildPlanDirectKernel|BuildPlanTCG|BuildPlanReadOnly|BuildPlanNoDashS|ArgvAppendSingleElement|PortAllocator|QMPHandshake)' | tee "$EVID/B-qemu.txt"
go test -v ./internal/store -run 'Test(StoreAtomicSave|StoreBackupRecovery|StoreUsedPorts)' | tee "$EVID/B-store.txt"
go test -v ./internal/api -run 'Test(Health|WriteToken|OriginHostCheck|PatchRunningConflict|DeleteImportedDisksProtected|LogsTail|ImportScan)' | tee "$EVID/B-api.txt"
go test -v ./internal/app -run 'Test(CreateVM|ImportDedup|DeleteNewVMDisks)' | tee "$EVID/B-app.txt"
```

预期：每条命令退出码 0；输出无 `FAIL`。

---

## Gate C：服务启动、UI、系统信息

### C1 前台启动

先确保没有旧的 manager 在跑：

```bash
pgrep -fl 'qemu-manager serve' | tee "$EVID/C1-old-serve.txt"
# 若有输出，先由执行人确认后停止旧实例；不要把本命令写成 kill 未知 PID
```

启动：

```bash
"$BIN" serve >"$EVID/serve.log" 2>&1 &
echo $! >"$EVID/serve.pid"
for i in $(seq 1 50); do
  if curl -fsS "$BASE/api/health" >"$EVID/health.json" 2>/dev/null; then break; fi
  sleep 0.2
done
cat "$EVID/health.json" | jq . | tee -a "$EVID/C1-start.txt"
```

预期：

- `health.json` 中 `ok=true`、`version` 非空、`pid` 等于 `cat $EVID/serve.pid`。
- `serve.log` 含监听地址 `127.0.0.1:8787`。
- 退出码 0。

证据：`$EVID/C1-start.txt`、`$EVID/serve.log`、`$EVID/serve.pid`。

### C2 只绑 loopback

```bash
lsof -nP -iTCP:8787 -sTCP:LISTEN | tee "$EVID/C2-listen.txt"
```

预期：只出现 `127.0.0.1:8787`；不得出现 `*:8787`、`0.0.0.0:8787`、`[::]:8787`。

### C3 系统信息

```bash
curl -fsS "$BASE/api/system" | tee "$EVID/C3-system.json" | jq .
```

预期：

- `.qemu.ok == true`，`.qemu.version` 含 `11.1.0`。
- `.qemu_img.ok == true`。
- `.firmware.ok == true`。
- `.vncviewer.ok == true`。
- `.ports.vnc == [5910,5999]`、`.ports.ssh == [2200,2299]`、`.ports.serial == [4400,4499]`。
- `.disk.vms_free_bytes > 0`（`/Volumes/data` 可写）。
- `.paths.state` 等于 `$STATE`。

### C4 UI 可打开且 token 注入

```bash
open -a "Microsoft Edge" "$BASE"
sleep 2
curl -fsS "$BASE/" | grep -o 'name="qm-token" content="[0-9a-f]*"' | tee "$EVID/C4-token-meta.txt"
```

预期：

- Edge 打开中文界面，左侧列表、右侧空态、顶部“已连接”。
- `C4-token-meta.txt` 匹配到 64 位十六进制 token（与 `$STATE/token` 一致）。
- 浏览器控制台无红色报错（截图 `$EVID/C4-ui.png`，`screencapture -x` 或人工截图）。

### C5 初始列表/扫描

```bash
curl -fsS "$BASE/api/vms" | tee "$EVID/C5-vms.json" | jq '{counts, n:(.vms|length)}'
```

预期：首次启动 `counts.total` 等于库内已有记录数（全新环境为 0）；UI 不报错。

---

## Gate D：UTM 扫描与 2403-5902 导入

### D1 手动停止 UTM 的 2403-5902（验收人员操作）

操作：打开 UTM 界面 → 选中 2403-5902 → 停止/关机。**不要用 qemu-manager**。若 UTM 提示“恢复/Resume 挂起状态”，选择**丢弃挂起状态/正常启动**，不要加载旧 RAM 快照（manager 期间磁盘已变化，旧快照会不一致）。

```bash
ps aux | grep -F 'D8FF9A09-2247-4EB9-B548-00380CDBB88E' | grep -v grep | tee "$EVID/D1-utm-proc-before.txt"
lsof -nP -- '/Volumes/data/utm/2403-5902.utm/Data/5F461D81-8F7D-4AF3-AAE9-C5D05CF58180.qcow2' | tee "$EVID/D1-utm-disk-lock.txt"
```

预期：两条命令均无输出（或 lsof 仅显示无进程）。若仍有 UTM QEMU，回 UTM 界面正常关机，禁止强杀。

### D2 记录 UTM config hash（基线）

```bash
shasum -a 256 '/Volumes/data/utm/2403-5902.utm/config.plist' > "$EVID/D2-utm-hash-before.txt"
stat -f '%m %z %N' '/Volumes/data/utm/2403-5902.utm/config.plist' > "$EVID/D2-utm-stat-before.txt"
cat "$EVID/D2-utm-hash-before.txt" "$EVID/D2-utm-stat-before.txt" | tee "$EVID/D2-baseline.txt"
```

预期：得到 sha256 与 mtime/size；后续 Gate M 必须完全一致。

### D3 扫描

```bash
TOKEN="$(cat "$STATE/token")"
curl -fsS -X POST "$BASE/api/import/scan" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"root":"/Volumes/data/utm"}' \
  | tee "$EVID/D3-scan.json" | jq '{scanned,unique,n:(.candidates|length)}'
```

预期：

- `.unique == 14`；`.candidates|length == 14`。
- 2403 候选：`name=="2403-5902"`、`uuid=="D8FF9A09-2247-4EB9-B548-00380CDBB88E"`、`network_mode=="Shared"`、`direct_kernel==false`、`has_tpm==false`。
- `kylin-v4_副本` 候选 `duplicate_of` 非空（同 UUID/同盘），`already_imported` 视库状态。
- 9000c-2403 候选 `direct_kernel==true`。
- Windows11 候选 `has_tpm==true`。

### D4 导入 2403-5902

```bash
curl -fsS -X POST "$BASE/api/import" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"paths":["/Volumes/data/utm/2403-5902.utm"]}' \
  | tee "$EVID/D4-import.json" | jq .
VM_ID="$(jq -r '.imported[0].id // empty' "$EVID/D4-import.json")"
if [ -z "$VM_ID" ]; then
  VM_ID="$(curl -fsS "$BASE/api/vms" | jq -r '.vms[]|select(.utm_uuid=="D8FF9A09-2247-4EB9-B548-00380CDBB88E")|.id' | head -1)"
fi
[ -n "$VM_ID" ] && echo "$VM_ID" >"$EVID/vm-2403.id"
```

预期：

- 首次导入 `.imported|length == 1`（重复运行时 `imported=0`、从 `skipped` 取现有记录）；`VM_ID == D8FF9A09-2247-4EB9-B548-00380CDBB88E`。
- `.imported[0].source == "utm"`、`state == "stopped"`、`blocked == false`。
- VNC `display.vnc_port` 在 5910-5999；SSH `network.hostfwd` 有 guest 22，host_port 在 2200-2299；首次单独导入应为 5910/2200。
- `notes` 含 Shared→user NAT 警告；`disks[0].boot_index == 0`；`firmware == "uefi"`。
- 再次导入同路径：`.skipped[0].code` 为 `already_imported` 或 `duplicate_uuid`，且不新增记录（`GET /api/vms` 计数不变）。

证据：`$EVID/D4-import.json`、`$EVID/vm-2403.id`。

### D5 dry-run 检查（不启动）

本节断言的 VNC/SSH 绑定与 `ps` 行为基于 macOS 实现（仅 macOS）。

```bash
"$BIN" dry-run --vm "$VM_ID" --json --data "$STATE" >"$EVID/D5-2403-argv.json"
jq '{name, n:(.argv|length), warnings}' "$EVID/D5-2403-argv.json" | tee -a "$EVID/D5-checks.txt"
jq -e '(.argv | index("-S")) == null' "$EVID/D5-2403-argv.json" | tee -a "$EVID/D5-checks.txt"
jq -e '(.argv | index("-vnc")) as $i | (.argv[$i+1] | startswith("127.0.0.1:"))' "$EVID/D5-2403-argv.json" | tee -a "$EVID/D5-checks.txt"
jq -e '[.argv[] | select(contains("if=pflash,format=qcow2,unit=1"))] | length == 1' "$EVID/D5-2403-argv.json" | tee -a "$EVID/D5-checks.txt"
jq -e '[.argv[] | select(contains("hostfwd=tcp:127.0.0.1:"))] | length == 1' "$EVID/D5-2403-argv.json" | tee -a "$EVID/D5-checks.txt"
```

预期：每个 `jq -e` 退出码 0；无 `-S`；VNC 是 `127.0.0.1:<port>`；UEFI vars 是 qcow2 unit=1；SSH hostfwd 存在。dry-run 后 `ps` 无对应 QEMU 进程。

---

## Gate E：2403-5902 全生命周期（核心 E2E）

### E1 启动

本节的 `ps` 命令行与 QMP unix socket 断言基于 macOS 实现（仅 macOS）。

```bash
curl -fsS -X POST "$BASE/api/vms/$VM_ID/start" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}' \
  | tee "$EVID/E1-start.json" | jq '{id,state,pid,memory_mb,vnc:.display.vnc_port,ssh:.network.hostfwd}'
PID="$(jq -r '.pid' "$EVID/E1-start.json")"
VNC_PORT="$(jq -r '.display.vnc_port' "$EVID/E1-start.json")"
SSH_PORT="$(jq -r '.network.hostfwd[0].host_port' "$EVID/E1-start.json")"
echo "$PID $VNC_PORT $SSH_PORT" >"$EVID/E1-ids.txt"
ps -ww -p "$PID" -o pid=,command= | tee "$EVID/E1-ps.txt"
```

预期：

- `state=="running"`、`pid>0`。
- `ps` 命令行含 `-m 2048`、`-vnc 127.0.0.1:<VNC_PORT-5900>`、`-qmp unix:/tmp/qm-<uid>/`、`-pidfile`、`-drive if=pflash`、`-device virtio-blk-pci`、`hostfwd=tcp:127.0.0.1:<SSH_PORT>-:22`；**不含 `-S`**。
- 启动后不自动弹出控制台：`pgrep -fl vncviewer` 应无输出（历史版本启动后会自动拉起 viewer，该行为已移除；手动“显示”入口由 E2 验证）。
- `server.log` 无 error。

### E2 VNC / SSH 可达

```bash
nc -z -w 3 127.0.0.1 "$VNC_PORT" && echo "VNC_OPEN" | tee "$EVID/E2-vnc.txt"
nc -z -w 3 127.0.0.1 "$SSH_PORT" && echo "SSH_OPEN" | tee -a "$EVID/E2-ssh.txt"
```

预期：两条均输出 `OPEN`。

在 UI 点“显示”：

```bash
# 通过 Edge UI 点击“显示”，或直接调用
curl -fsS -X POST "$BASE/api/vms/$VM_ID/display" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}' \
  | tee "$EVID/E2-display.json" | jq .
pgrep -fl vncviewer | tee -a "$EVID/E2-display.json"
```

预期：

- 响应 `launched=true`、`viewer="tigervnc"`、`vnc_url` 指向 `127.0.0.1:<VNC_PORT>`。
- TigerVNC 窗口打开，能看到 2403 桌面/登录界面（截图 `$EVID/E2-tigervnc.png`）。
- SSH 实际登录（用该虚机已有账号，人工执行）：`ssh -p "$SSH_PORT" <user>@127.0.0.1`；能登录即 PASS。若只验证可达，记录 `SSH_OPEN` + 登录截图/终端输出。

### E3 运行中 PATCH 必须拒绝

```bash
HTTP="$(curl -sS -o "$EVID/E3-patch-running.json" -w '%{http_code}' \
  -X PATCH "$BASE/api/vms/$VM_ID" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"memory_mb":1536}')"
echo "$HTTP" | tee "$EVID/E3-status.txt"
jq . "$EVID/E3-patch-running.json" | tee -a "$EVID/E3-status.txt"
```

预期：HTTP `409`；`code=="vm_running"`；内存仍 2048。

### E4 停止 → 1536 → 启动 → 校验

```bash
curl -fsS -X POST "$BASE/api/vms/$VM_ID/stop" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"timeout_s":60}' | tee "$EVID/E4-stop1.json" | jq '{state,pid}'

curl -fsS -X PATCH "$BASE/api/vms/$VM_ID" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"memory_mb":1536}' | tee "$EVID/E4-patch1536.json" | jq '{state,memory_mb}'

curl -fsS -X POST "$BASE/api/vms/$VM_ID/start" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}' \
  | tee "$EVID/E4-start1536.json" | jq '{state,pid,memory_mb}'
PID2="$(jq -r '.pid' "$EVID/E4-start1536.json")"
ps -ww -p "$PID2" -o pid=,command= | grep -o -- '-m [0-9]*' | tee "$EVID/E4-mem1536.txt"
```

预期：

- 停止后 `state=="stopped"`、`pid==0`。
- PATCH 后 `memory_mb==1536`。
- 启动后 `state=="running"`，`ps` 输出 `-m 1536`。
- 停止前 VM 内看到的内存变化不作为首版验收条件（重启生效即可）。

### E4b 重启端点（restart）校验

```bash
curl -fsS -X POST "$BASE/api/vms/$VM_ID/restart" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"timeout_s":60}' | tee "$EVID/E4b-restart.json" | jq '{state,pid,memory_mb}'
PID_R="$(jq -r '.pid' "$EVID/E4b-restart.json")"
[ "$PID_R" != "$PID2" ] && echo "PID_CHANGED" | tee "$EVID/E4b-pid.txt"
ps -ww -p "$PID_R" -o pid=,command= | grep -o -- '-m [0-9]*' | tee -a "$EVID/E4b-pid.txt"
```

预期：`state=="running"`；PID 与启动前不同（`PID_CHANGED`）；`-m 1536`；旧 PID 已退出。

### E5 恢复 2048 → 停止

```bash
curl -fsS -X POST "$BASE/api/vms/$VM_ID/stop" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{"timeout_s":60}' \
  | jq '{state}' | tee "$EVID/E5-stop2.json"

curl -fsS -X PATCH "$BASE/api/vms/$VM_ID" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"memory_mb":2048}' | jq '{memory_mb}' | tee "$EVID/E5-patch2048.json"

curl -fsS -X POST "$BASE/api/vms/$VM_ID/start" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}' \
  | tee "$EVID/E5-start2048.json" | jq '{state,pid,memory_mb}'
PID3="$(jq -r '.pid' "$EVID/E5-start2048.json")"
ps -ww -p "$PID3" -o pid=,command= | grep -o -- '-m [0-9]*' | tee -a "$EVID/E5-mem2048.txt"

curl -fsS -X POST "$BASE/api/vms/$VM_ID/stop" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{"timeout_s":60}' \
  | tee "$EVID/E5-stop3.json" | jq '{state,pid}'
```

预期：`-m 2048`；最终 `state=="stopped"`、`pid==0`；`kill -0 $PID3` 失败。

证据：`$EVID/E1..E5-*`、TigerVNC 截图、SSH 终端截图/日志。

### E5b 备注（notes）PATCH（运行中）

备注是管理器侧元数据、运行中可改（对齐 PVE）。先把 VM 拉起为 running（E5 结束为 stopped）；notes-only 修改必须成功，notes+memory_mb 混合仍被 409 拒绝。

```bash
curl -fsS -X POST "$BASE/api/vms/$VM_ID/start" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}' \
  | jq '{state}' | tee "$EVID/E5b-start.json"

curl -fsS -X PATCH "$BASE/api/vms/$VM_ID" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"notes":["a","b"]}' | jq '{notes,state}' | tee "$EVID/E5b-notes-set.json"

curl -fsS "$BASE/api/vms/$VM_ID" -H "X-QM-Token: $TOKEN" \
  | jq '{notes}' | tee "$EVID/E5b-notes-get.json"

curl -fsS -X PATCH "$BASE/api/vms/$VM_ID" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"notes":[]}' | jq '{notes}' | tee "$EVID/E5b-notes-clear.json"

LONG="$(printf 'x%.0s' $(seq 1 201))"
HTTP="$(curl -sS -o "$EVID/E5b-notes-limit.json" -w '%{http_code}' \
  -X PATCH "$BASE/api/vms/$VM_ID" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"notes\":[\"$LONG\"]}")"
echo "$HTTP" | tee "$EVID/E5b-notes-limit-status.txt"
jq . "$EVID/E5b-notes-limit.json" | tee -a "$EVID/E5b-notes-limit-status.txt"

HTTP="$(curl -sS -o "$EVID/E5b-notes-mixed.json" -w '%{http_code}' \
  -X PATCH "$BASE/api/vms/$VM_ID" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"notes":["运行中混合"],"memory_mb":4096}')"
echo "$HTTP" | tee "$EVID/E5b-notes-mixed-status.txt"
jq . "$EVID/E5b-notes-mixed.json" | tee -a "$EVID/E5b-notes-mixed-status.txt"

curl -fsS -X POST "$BASE/api/vms/$VM_ID/stop" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{"timeout_s":60}' \
  | jq '{state}' | tee "$EVID/E5b-stop.json"
```

预期：运行中 notes-only PATCH 返回 HTTP `200` 且 `state=="running"`；GET 回显 `notes==["a","b"]`；空数组回显 `[]`；单条 201 字 PATCH 返回 HTTP `400`、`code=="invalid_argument"`、`field=="notes"`；`notes+memory_mb` 混合返回 HTTP `409`、`code=="vm_running"` 且 notes/memory 原值不动；最终 `state=="stopped"`。

---

## Gate F：新建 8 GB 空盘 VM、启动、删除

### F1 创建

```bash
curl -fsS -X POST "$BASE/api/vms" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"acc-8g","memory_mb":2048,"cpus":2,"disk_gb":8,"ssh_forward":true,"vnc_port":0}' \
  | tee "$EVID/F1-create.json" | jq '{id,name,state,memory_mb,cpus,disks,display,network}'
NEW_ID="$(jq -r '.id' "$EVID/F1-create.json")"
echo "$NEW_ID" >"$EVID/vm-8g.id"
```

预期：

- HTTP 201；`source=="new"`、`state=="stopped"`。
- `disks[0].path` 在 `/Volumes/data/qemu-manager/vms/<id>/` 下，`media=="disk"`、`interface=="virtio"`。
- VNC 端口在 5910-5999，且不与 2403 重复；SSH 端口在 2200-2299 且不重复。

### F2 磁盘与 vars 实体

```bash
DISK="$(jq -r '.disks[0].path' "$EVID/F1-create.json")"
qemu-img info -U --output=json "$DISK" | tee "$EVID/F2-disk-info.json" | jq '{format,"virtual-size"}'
stat -f '%z %N' "$(dirname "$DISK")/efi_vars.fd" | tee -a "$EVID/F2-disk-info.txt"
```

预期：

- `format=="qcow2"`、`virtual-size==8589934592`（8 GiB）。
- vars 文件 67108864 字节。

### F3 启动到 UEFI、VNC 可见

```bash
curl -fsS -X POST "$BASE/api/vms/$NEW_ID/start" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}' \
  | tee "$EVID/F3-start.json" | jq '{state,pid,vnc:.display.vnc_port}'
NVNC="$(jq -r '.display.vnc_port' "$EVID/F3-start.json")"
nc -z -w 3 127.0.0.1 "$NVNC" && echo VNC_OPEN | tee "$EVID/F3-vnc.txt"
```

预期：`state=="running"`；VNC 端口可达；UI“显示”打开 TigerVNC 后看到 UEFI 启动画面/启动管理器（截图 `$EVID/F3-uefi.png`）。空盘无 OS，停在 UEFI 属正常。

### F4 运行中删除必须拒绝

```bash
curl -sS -o "$EVID/F4-delete-running.json" -w '%{http_code}\n' \
  -X DELETE "$BASE/api/vms/$NEW_ID?delete_disks=1" \
  -H "X-QM-Token: $TOKEN" | tee "$EVID/F4-status.txt"
cat "$EVID/F4-delete-running.json" | jq . | tee -a "$EVID/F4-status.txt"
```

预期：HTTP `409`，`code=="vm_running"`。

### F5 强制停止并删除（含磁盘）

```bash
curl -fsS -X POST "$BASE/api/vms/$NEW_ID/force-stop" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}' \
  | jq '{state,pid}' | tee "$EVID/F5-stop.json"

curl -sS -o "$EVID/F5-delete.json" -w '%{http_code}\n' \
  -X DELETE "$BASE/api/vms/$NEW_ID?delete_disks=1" \
  -H "X-QM-Token: $TOKEN" | tee "$EVID/F5-delete-status.txt"

test ! -d "$VMS_DIR/$NEW_ID" && echo "VM_DIR_GONE" | tee -a "$EVID/F5-delete-status.txt"
curl -fsS "$BASE/api/vms" | jq --arg id "$NEW_ID" '[.vms[]|select(.id==$id)]|length == 0' | tee -a "$EVID/F5-delete-status.txt"
```

预期：force-stop 后 `state=="stopped"`、`pid==0`；DELETE HTTP `204`；`VM_DIR_GONE`；列表无该 ID；`qemu-img info` 找不到磁盘文件。

---

## Gate G：Windows11 导入后禁止启动

> 执行日（2026-12-10）盘上已无 `Windows11.utm`（现有 11 个 bundle）；本 Gate 标 **SKIP（未验证）**，文件恢复后按本节补跑。

### G1 导入

```bash
curl -fsS -X POST "$BASE/api/import" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"paths":["/Volumes/data/utm/Windows11.utm"]}' \
  | tee "$EVID/G1-import.json" | jq .
WIN_ID="$(jq -r '.imported[0].id // empty' "$EVID/G1-import.json")"
if [ -z "$WIN_ID" ]; then
  WIN_ID="$(curl -fsS "$BASE/api/vms" | jq -r '.vms[]|select(.utm_uuid=="EE7A80C3-7939-4ED0-A759-9E6B49674776")|.id' | head -1)"
fi
curl -fsS "$BASE/api/vms/$WIN_ID" | tee "$EVID/G1-view.json" \
  | jq '{id,name,state,blocked,blocked_reasons,display,notes}'
```

预期：

- `blocked==true`；`blocked_reasons` 同时包含 `TPM`/`swtpm` 和 `GL`/显示相关原因。
- `state=="stopped"`；`display.hardware` 仍记录原 `virtio-ramfb-gl`（或 blocked 原因中体现）。

### G2 启动必须 409

```bash
HTTP="$(curl -sS -o "$EVID/G2-start-blocked.json" -w '%{http_code}' \
  -X POST "$BASE/api/vms/$WIN_ID/start" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}')"
echo "$HTTP" | tee "$EVID/G2-status.txt"
jq . "$EVID/G2-start-blocked.json" | tee -a "$EVID/G2-status.txt"
ps aux | grep -F 'EE7A80C3-7939-4ED0-A759-9E6B49674776' | grep qemu-system | grep -v grep | tee "$EVID/G2-proc.txt"
```

预期：HTTP `409`；`code=="vm_blocked"`；`G2-proc.txt` 为空（没有启动 QEMU）。

---

## Gate H：9000c-2403 direct-kernel dry-run（不启动）

### H1 导入

```bash
curl -fsS -X POST "$BASE/api/import" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"paths":["/Volumes/data/utm/huawei9000/9000c-2403/9000c-2403.utm"]}' \
  | tee "$EVID/H1-import.json" | jq .
K9_ID="$(jq -r '.imported[0].id // empty' "$EVID/H1-import.json")"
if [ -z "$K9_ID" ]; then
  K9_ID="$(curl -fsS "$BASE/api/vms" | jq -r '.vms[]|select(.utm_uuid=="F2623B06-F1C5-4694-9885-F49063AF88BB")|.id' | head -1)"
fi
[ -n "$K9_ID" ] && echo "$K9_ID" >"$EVID/vm-9000c.id"
```

预期：导入成功或 `already_imported`（若已存在）；ID 为 `F2623B06-F1C5-4694-9885-F49063AF88BB`；`firmware=="kernel"`。

### H2 dry-run 断言

```bash
"$BIN" dry-run --vm "$K9_ID" --json --data "$STATE" >"$EVID/H2-argv.json"
cat "$EVID/H2-argv.json" | jq '{name,n:(.argv|length),warnings}' | tee "$EVID/H2-checks.txt"
jq -e '.argv | index("-kernel")' "$EVID/H2-argv.json" | tee -a "$EVID/H2-checks.txt"
jq -e '.argv | index("-initrd")' "$EVID/H2-argv.json" | tee -a "$EVID/H2-checks.txt"
jq -e '.argv as $a | ($a|index("-append")) as $i | ($a[$i+1] | startswith("selinux=0"))' "$EVID/H2-argv.json" | tee -a "$EVID/H2-checks.txt"
jq -e '.argv as $a | ($a|index("-append")) as $i | ($a[$i+1] | contains(" "))' "$EVID/H2-argv.json" | tee -a "$EVID/H2-checks.txt"
jq -e '(.argv | index("-S")) == null' "$EVID/H2-argv.json" | tee -a "$EVID/H2-checks.txt"
jq -e '[.argv[] | select(contains(":1088"))] | length == 0' "$EVID/H2-argv.json" | tee -a "$EVID/H2-checks.txt"
jq -e '[.argv[] | select(startswith("nvme,"))] | length > 0' "$EVID/H2-argv.json" | tee -a "$EVID/H2-checks.txt"
jq -e '[.argv[] | select(contains("if=pflash"))] | length == 0' "$EVID/H2-argv.json" | tee -a "$EVID/H2-checks.txt"
jq -e '[.argv[] | select(startswith("socket,id=ser0"))] | length > 0' "$EVID/H2-argv.json" | tee -a "$EVID/H2-checks.txt"
jq -e '[.argv[] | select(contains("pci-serial"))] | length > 0' "$EVID/H2-argv.json" | tee -a "$EVID/H2-checks.txt"
ps aux | grep -F 'F2623B06-F1C5-4694-9885-F49063AF88BB' | grep 'qmp unix:/tmp/qm' | grep -v grep | tee "$EVID/H2-proc.txt"
```

预期：

- 所有 `jq -e` 退出码 0；`-append` 的下一个元素是**单元素**完整 cmdline（含空格），不带外层引号。
- 无 `-S`、无 `:1088`、无 pflash。
- 有 `-kernel/-initrd/-device nvme/-chardev socket/-device pci-serial`。
- `H2-proc.txt` 为空（dry-run 不启动；外部 9000c 的 QEMU 是 `-vnc 0.0.0.0:1088`，不会被此 grep 命中）。

---

## Gate M：UTM 配置只读（hash 不变）

**必须在 Gate I 启动 UTM 之前执行**（UTM 自身启停可能写 config，不能拿它当 manager 的写入）。在 Gate D 记录基线后，所有导入/启动/停止/重启/改内存操作完成后执行：

```bash
shasum -a 256 '/Volumes/data/utm/2403-5902.utm/config.plist' > "$EVID/M-utm-hash-after.txt"
diff -u "$EVID/D2-utm-hash-before.txt" "$EVID/M-utm-hash-after.txt" | tee "$EVID/M-hash-diff.txt"
stat -f '%m %z %N' '/Volumes/data/utm/2403-5902.utm/config.plist' > "$EVID/M-utm-stat-after.txt"
diff -u "$EVID/D2-utm-stat-before.txt" "$EVID/M-utm-stat-after.txt" | tee "$EVID/M-stat-diff.txt"
```

预期：两个 `diff` 均无输出；sha256、mtime、size 完全一致。

---

## Gate I：外部占用与并发

### I1 UTM 运行中启动同盘必须拒绝

前置：**由验收人员在 UTM 界面手动启动** 2403-5902（不是 qemu-manager），确认：

```bash
lsof -nP -- '/Volumes/data/utm/2403-5902.utm/Data/5F461D81-8F7D-4AF3-AAE9-C5D05CF58180.qcow2' \
  | tee "$EVID/I1-holder.txt"
```

预期：有 `QEMULauncher`/qemu 进程持有。

```bash
# 等 6 s 让占用缓存刷新
sleep 6
curl -fsS "$BASE/api/vms/$VM_ID" | jq '{state,pid,warnings}' | tee "$EVID/I1-state.json"
HTTP="$(curl -sS -o "$EVID/I1-start.json" -w '%{http_code}' \
  -X POST "$BASE/api/vms/$VM_ID/start" \
  -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}')"
echo "$HTTP" | tee -a "$EVID/I1-state.json"
jq . "$EVID/I1-start.json" | tee -a "$EVID/I1-state.json"
```

预期：

- `GET` 的 `state=="external"`（缓存刷新后）。
- 启动 HTTP `409`、`code=="external_busy"`，`details.holders` 含 UTM 的 PID/命令。
- manager 不应启动第二个 QEMU（检查 `ps` 中 `qmp unix:/tmp/qm` + UUID 无结果）。

### I2 多 VM 并发启动与端口唯一

```bash
# 创建两台 8G 测试机
for n in a b; do
  curl -fsS -X POST "$BASE/api/vms" -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
    -d "{\"name\":\"acc-multi-$n\",\"memory_mb\":1024,\"cpus\":1,\"disk_gb\":8,\"ssh_forward\":true}" \
    >"$EVID/I2-create-$n.json"
done
A_ID="$(jq -r .id "$EVID/I2-create-a.json")"
B_ID="$(jq -r .id "$EVID/I2-create-b.json")"
echo "$A_ID $B_ID" | tee "$EVID/I2-ids.txt"

curl -fsS -X POST "$BASE/api/vms/$A_ID/start" -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}' >"$EVID/I2-start-a.json" &
PA=$!
curl -fsS -X POST "$BASE/api/vms/$B_ID/start" -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}' >"$EVID/I2-start-b.json" &
PB=$!
wait $PA $PB
jq -s '[.[] | {id,state,pid,vnc:.display.vnc_port,ssh:.network.hostfwd[0].host_port}]' \
  "$EVID/I2-start-a.json" "$EVID/I2-start-b.json" | tee "$EVID/I2-both.json"
```

预期：两台均 `state=="running"`；两台的 VNC 端口不同、SSH 端口不同；均落在各自范围。

清理：

```bash
for id in "$A_ID" "$B_ID"; do
  curl -fsS -X POST "$BASE/api/vms/$id/stop" -H "X-QM-Token: $TOKEN" \
    -H 'Content-Type: application/json' -d '{"timeout_s":60}' >/dev/null
  curl -sS -o /dev/null -w '%{http_code}\n' -X DELETE "$BASE/api/vms/$id?delete_disks=1" \
    -H "X-QM-Token: $TOKEN" | tee -a "$EVID/I2-cleanup.txt"
done
```

预期：两次 DELETE `204`；`test ! -d "$VMS_DIR/$A_ID"`、`test ! -d "$VMS_DIR/$B_ID"`。

### I3 同 UUID/同盘重复导入

> 执行日盘上已无 `kylin-v4_副本.utm`；本节标 **SKIP（未验证）**，文件恢复后补跑。

```bash
# 先导入 kylin-v4，再尝试“副本”；第二个必须 skipped/failed
curl -fsS -X POST "$BASE/api/import" -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"paths":["/Volumes/data/utm/kylin-v4.utm"]}' >"$EVID/I3-import-main.json"
curl -fsS -X POST "$BASE/api/import" -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"paths":["/Volumes/data/utm/kylin-v4_副本.utm"]}' >"$EVID/I3-import-copy.json"
jq '{imported:(.imported|length),skipped,failed}' "$EVID/I3-import-copy.json" | tee "$EVID/I3-result.txt"
```

预期：副本 `imported|length==0`，`skipped` 或 `failed` 的 code 为 `duplicate_uuid`/`duplicate_disk`；库内同 UUID 只有一条。

### I3b 导入 VM 删盘保护

```bash
KY_ID="$(jq -r '.imported[0].id // empty' "$EVID/I3-import-main.json")"
if [ -z "$KY_ID" ]; then
  KY_ID="$(curl -fsS "$BASE/api/vms" | jq -r '.vms[]|select(.utm_uuid=="72A51E01-5D44-419A-AFD2-E4CF7B8BDE6F")|.id' | head -1)"
fi
KY_DISK="$(curl -fsS "$BASE/api/vms/$KY_ID" | jq -r '.disks[0].path')"
HTTP="$(curl -sS -o "$EVID/I3b-protect.json" -w '%{http_code}' \
  -X DELETE "$BASE/api/vms/$KY_ID?delete_disks=1" -H "X-QM-Token: $TOKEN")"
echo "$HTTP" | tee "$EVID/I3b-status.txt"
jq . "$EVID/I3b-protect.json" | tee -a "$EVID/I3b-status.txt"
test -f "$KY_DISK" && echo "UTM_DISK_STILL_EXISTS" | tee -a "$EVID/I3b-status.txt"

# 记录可删，但绝不删 UTM 磁盘
curl -sS -o /dev/null -w '%{http_code}\n' -X DELETE "$BASE/api/vms/$KY_ID?delete_disks=0" \
  -H "X-QM-Token: $TOKEN" | tee -a "$EVID/I3b-status.txt"
test -f "$KY_DISK" && echo "UTM_DISK_STILL_EXISTS_AFTER_RECORD_DELETE" | tee -a "$EVID/I3b-status.txt"
```

预期（2026-12-12 行为变更，旧断言作废）：`delete_disks=1` 对 UTM 不再返回 `400 imported_disks_protected`。本节脚本未带 `X-QM-Local-Token` 头，请求先落在本机口令门禁上：返回 HTTP `403`、`code=="delete_forbidden"`，记录与 bundle 磁盘均保留；随后 `delete_disks=0` 返回 `204`（只删记录），bundle 原地保留。现行完整契约：带正确本机口令且全部磁盘都在 bundle 内时 `delete_disks=1` 返回 `204` 并删除整个 bundle 目录；记录含 bundle 之外的磁盘路径时返回 `400 disk_path_guard`（一个都不删）。历史行为（≤2026-12-11）：一律 `400 imported_disks_protected`。教训 #a468 同型必败测试警示：重跑本节前必须先按新契约更新断言。

---

## Gate J：LaunchAgent 服务化、重启接管

### J1 停止前台 serve

```bash
# 由执行人停止 C1 启动的前台进程（kill $(cat $EVID/serve.pid) 或 Ctrl-C）
# 确认 8787 释放
lsof -nP -iTCP:8787 -sTCP:LISTEN | tee "$EVID/J1-before-install.txt"
```

预期：无输出。

### J2 安装

```bash
"$BIN" install-service 2>&1 | tee "$EVID/J2-install.txt"
sleep 2
launchctl print "gui/$UID_NUM/com.qemumanager.app" 2>&1 | tee "$EVID/J2-launchctl-print.txt" | head -40
plutil -p "$HOME/Library/LaunchAgents/com.qemumanager.app.plist" | tee "$EVID/J2-plist.txt"
curl -fsS "$BASE/api/health" | tee "$EVID/J2-health.json" | jq .
```

预期：

- `launchctl print` 退出码 0，输出含 `com.qemumanager.app`、`state = running` 或等价运行状态。
- plist 中：`AbandonProcessGroup => 1`、`KeepAlive => 1`、`RunAtLoad => 1`、`ThrottleInterval => 10`、`PATH` 含 `/opt/homebrew/bin`、`StandardOutPath`/`StandardErrorPath` 在 `~/Library/Logs`。
- health 200；8787 监听。
- `~/Library/Logs/qemu-manager.log`、`.err` 存在。

### J3 重启接管（不杀 VM）

```bash
# 新建并启动一台测试 VM
curl -fsS -X POST "$BASE/api/vms" -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"acc-adopt","memory_mb":1024,"cpus":1,"disk_gb":8,"ssh_forward":true}' >"$EVID/J3-create.json"
AD_ID="$(jq -r .id "$EVID/J3-create.json")"
curl -fsS -X POST "$BASE/api/vms/$AD_ID/start" -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}' \
  >"$EVID/J3-start.json"
OLD_PID="$(jq -r .pid "$EVID/J3-start.json")"
echo "$AD_ID $OLD_PID" | tee "$EVID/J3-ids.txt"

launchctl kickstart -k "gui/$UID_NUM/com.qemumanager.app"
for i in $(seq 1 50); do
  if curl -fsS "$BASE/api/health" >/dev/null 2>&1; then break; fi
  sleep 0.2
done
sleep 3
curl -fsS "$BASE/api/vms/$AD_ID" | jq '{state,pid,adopted:.qmp_ok}' | tee "$EVID/J3-after.json"
NEW_PID="$(jq -r .pid "$EVID/J3-after.json")"
echo "old=$OLD_PID new=$NEW_PID" | tee -a "$EVID/J3-after.json"
kill -0 "$OLD_PID" && echo "VM_STILL_ALIVE" | tee -a "$EVID/J3-after.json"
```

预期：

- restart 后 health 正常。
- VM `state=="running"`，`pid==OLD_PID`，旧 PID 仍存活（`VM_STILL_ALIVE`）。
- `serve` 日志出现 `adopt`/`reconcile` 记录。
- 再 stop/delete 该 VM，清理：

```bash
curl -fsS -X POST "$BASE/api/vms/$AD_ID/stop" -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{"timeout_s":60}' >/dev/null
curl -sS -o /dev/null -w '%{http_code}\n' -X DELETE "$BASE/api/vms/$AD_ID?delete_disks=1" -H "X-QM-Token: $TOKEN" | tee -a "$EVID/J3-cleanup.txt"
```

### J4 卸载

```bash
"$BIN" uninstall-service 2>&1 | tee "$EVID/J4-uninstall.txt"
test ! -f "$HOME/Library/LaunchAgents/com.qemumanager.app.plist" && echo PLIST_GONE | tee -a "$EVID/J4-uninstall.txt"
launchctl print "gui/$UID_NUM/com.qemumanager.app" >/dev/null 2>&1; echo "print_exit=$?" | tee -a "$EVID/J4-uninstall.txt"
lsof -nP -iTCP:8787 -sTCP:LISTEN | tee -a "$EVID/J4-uninstall.txt"

# K/L/M 仍需服务在线：卸载验证后重新安装
"$BIN" install-service 2>&1 | tee -a "$EVID/J4-uninstall.txt"
for i in $(seq 1 50); do
  if curl -fsS "$BASE/api/health" >/dev/null 2>&1; then break; fi
  sleep 0.2
done
curl -fsS "$BASE/api/health" | jq . | tee -a "$EVID/J4-uninstall.txt"
lsof -nP -iTCP:8787 -sTCP:LISTEN | tee -a "$EVID/J4-uninstall.txt"
```

预期：第一次卸载后 `PLIST_GONE`、`print_exit` 非 0、8787 无监听；重新安装后 health 200、8787 恢复监听。记录最终为“已安装”。

---

## Gate K：安全与权限

### K1 写 token

```bash
curl -sS -o "$EVID/K1-no-token.json" -w '%{http_code}\n' \
  -X POST "$BASE/api/vms/$VM_ID/start" -H 'Content-Type: application/json' -d '{}' \
  | tee "$EVID/K1-status.txt"
cat "$EVID/K1-no-token.json" | jq . | tee -a "$EVID/K1-status.txt"

curl -sS -o "$EVID/K1-bad-token.json" -w '%{http_code}\n' \
  -X POST "$BASE/api/vms/$VM_ID/start" \
  -H 'X-QM-Token: deadbeef' -H 'Content-Type: application/json' -d '{}' \
  | tee -a "$EVID/K1-status.txt"
cat "$EVID/K1-bad-token.json" | jq . | tee -a "$EVID/K1-status.txt"
```

预期：均 HTTP `401`；code 分别为 `token_missing`/`token_invalid`；VM 未启动。

### K2 Origin/Host

```bash
curl -sS -o /dev/null -w 'origin=%{http_code}\n' -X POST "$BASE/api/vms/$VM_ID/start" \
  -H "X-QM-Token: $TOKEN" -H 'Origin: http://evil.example' \
  -H 'Content-Type: application/json' -d '{}' | tee "$EVID/K2-origin.txt"

curl -sS -o /dev/null -w 'host=%{http_code}\n' \
  -H 'Host: evil.example:8787' "$BASE/api/health" | tee "$EVID/K2-host.txt"
```

预期：`origin=403`、`host=403`；VM 未启动。

### K3 文件权限

```bash
stat -f '%Lp %N' "$STATE" "$STATE/token" "$STATE/vms.json" | tee "$EVID/K3-perms.txt"

# 临时启一台 VM，检查 QMP 短路径目录/socket 权限后清理
curl -fsS -X POST "$BASE/api/vms" -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"acc-sec","memory_mb":1024,"cpus":1,"disk_gb":8,"ssh_forward":false}' >"$EVID/K3-create.json"
SEC_ID="$(jq -r .id "$EVID/K3-create.json")"
curl -fsS -X POST "$BASE/api/vms/$SEC_ID/start" -H "X-QM-Token: $TOKEN" \
  -H 'Content-Type: application/json' -d '{}' >"$EVID/K3-start.json"
stat -f '%Lp %N' "/tmp/qm-$UID_NUM" "/tmp/qm-$UID_NUM/$SEC_ID.sock" | tee -a "$EVID/K3-perms.txt"
curl -fsS -X POST "$BASE/api/vms/$SEC_ID/stop" -H "X-QM-Token: $TOKEN" \
  -H 'Content-Type: application/json' -d '{"timeout_s":60}' >/dev/null
curl -sS -o /dev/null -w '%{http_code}\n' -X DELETE "$BASE/api/vms/$SEC_ID?delete_disks=1" \
  -H "X-QM-Token: $TOKEN" | tee -a "$EVID/K3-perms.txt"
```

预期：state 目录 `700`；token/vms.json `600`；`/tmp/qm-<uid>` `700`；qmp socket `600`；最后 DELETE 为 `204`。

### K4 token 不落服务日志

```bash
{
  if [ -f "$EVID/serve.log" ]; then grep -F "$TOKEN" "$EVID/serve.log" && echo "TOKEN_LEAK_FOREGROUND"; fi
  if [ -f "$HOME/Library/Logs/qemu-manager.err" ]; then grep -F "$TOKEN" "$HOME/Library/Logs/qemu-manager.err" && echo "TOKEN_LEAK_SERVICE"; fi
  echo "TOKEN_LOG_CHECK_DONE"
} | tee "$EVID/K4-token-log.txt"
```

预期：无 `TOKEN_LEAK_*`；有 `TOKEN_LOG_CHECK_DONE`。

### K5 只能 loopback

```bash
lsof -nP -iTCP:8787 -sTCP:LISTEN | tee "$EVID/K5-listen.txt"
```

预期：只有 `127.0.0.1:8787`。

### K6 删除保护（仅本机 + 本机管理口令）

> 本计划起所有 `DELETE /api/vms/{id}` 都必须额外带 `X-QM-Local-Token`；早期 Gate F/I/J 里的 DELETE 示例同样适用。

```bash
LOCAL_TOKEN="$("$BIN" local-token --data "$STATE")"
stat -f '%Lp %N' "$STATE/local-token" | tee "$EVID/K6-perms.txt"

# 1) 本机、无口令
curl -sS -o "$EVID/K6-no-token.json" -w 'no_token=%{http_code}\n' \
  -X DELETE "$BASE/api/vms/$VM_ID?delete_disks=0" -H "X-QM-Token: $TOKEN" \
  | tee "$EVID/K6-status.txt"

# 2) 本机、错口令
curl -sS -o "$EVID/K6-bad-token.json" -w 'bad_token=%{http_code}\n' \
  -X DELETE "$BASE/api/vms/$VM_ID?delete_disks=0" -H "X-QM-Token: $TOKEN" \
  -H 'X-QM-Local-Token: deadbeef' | tee -a "$EVID/K6-status.txt"

# 3) 非本机来源（用 127.0.0.1 之外的网卡地址访问，模拟本机转发；或经隧道从另一台机器发起）、对口令
curl -sS -o "$EVID/K6-remote.json" -w 'remote=%{http_code}\n' \
  -X DELETE "$BASE/api/vms/$VM_ID?delete_disks=0" -H "X-QM-Token: $TOKEN" \
  -H "X-QM-Local-Token: $LOCAL_TOKEN" | tee -a "$EVID/K6-status.txt"

# 4) 口令是否泄漏：响应体与服务日志
{
  grep -F "$LOCAL_TOKEN" "$EVID"/K6-*.json && echo "LOCAL_TOKEN_LEAK_RESPONSE"
  grep -F "$LOCAL_TOKEN" "$EVID/serve.log" 2>/dev/null && echo "LOCAL_TOKEN_LEAK_LOG"
  echo "LOCAL_TOKEN_LEAK_CHECK_DONE"
} | tee "$EVID/K6-token-leak.txt"
```

预期：

- `no_token=403`、`bad_token=403`、`remote=403`，错误码均为 `delete_forbidden`；VM 记录仍在（`GET /api/vms` 仍能查到）。
- 本机 + 对口令：`DELETE` 返回 `204`（或运行中返回 `409 vm_running`，说明已通过门禁）。
- `local-token` 权限 `600`；无 `LOCAL_TOKEN_LEAK_*`。
- 页面：非本机打开时工具栏没有删除按钮；本机删除弹窗能带出/记住口令，403 后弹窗保持打开。
- `GET /api/vms` 的 `local_access`：本机为 `true`，LAN/转发来源为 `false`。

---

## Gate L：日志

### L1 QEMU 日志 tail

```bash
curl -fsS "$BASE/api/vms/$VM_ID/logs?tail=200" >"$EVID/L1-logs.json"
jq '{path, n:(.lines|length), truncated, size_bytes}' "$EVID/L1-logs.json" | tee "$EVID/L1-summary.txt"
test -f "$(jq -r .path "$EVID/L1-logs.json")" && echo LOG_EXISTS | tee -a "$EVID/L1-summary.txt"
```

预期：`n <= 200`；`LOG_EXISTS`；`path` 在 `$STATE/run/<id>/qemu.log`。

### L2 tail 上限

```bash
curl -sS -o "$EVID/L2-too-large.json" -w '%{http_code}\n' \
  "$BASE/api/vms/$VM_ID/logs?tail=5000" | tee "$EVID/L2-status.txt"
cat "$EVID/L2-too-large.json" | jq . | tee -a "$EVID/L2-status.txt"
```

预期：HTTP `400`，`code=="log_tail_too_large"`。

### L3 服务日志

```bash
ls -l "$HOME/Library/Logs/qemu-manager.log" "$HOME/Library/Logs/qemu-manager.err" | tee "$EVID/L3-service-logs.txt"
tail -50 "$HOME/Library/Logs/qemu-manager.err" | tee -a "$EVID/L3-service-logs.txt"
```

预期：文件存在；无 token；有启动/监听/adopt 日志。

---

## Gate Z：收尾与恢复 UTM

### Z1 停止 manager 中所有运行 VM

```bash
curl -fsS "$BASE/api/vms" | jq -r '.vms[]|select(.state=="running")|.id' | while read -r id; do
  [ -n "$id" ] || continue
  curl -fsS -X POST "$BASE/api/vms/$id/stop" -H "X-QM-Token: $TOKEN" \
    -H 'Content-Type: application/json' -d '{"timeout_s":60}' >/dev/null
done
curl -fsS "$BASE/api/vms" | jq '[.vms[]|select(.state=="running")]|length' | tee "$EVID/Z1-running.txt"
```

预期：输出 `0`。

### Z2 恢复 UTM 的 2403-5902（验收人员手动）

操作：打开 UTM → 启动 2403-5902（选 **Start/正常启动**，不要 Resume；若提示恢复挂起状态，丢弃旧挂起状态）。不要通过 qemu-manager 启动。

```bash
sleep 3
ps aux | grep -F 'D8FF9A09-2247-4EB9-B548-00380CDBB88E' | grep -v grep | tee "$EVID/Z2-utm-running.txt"
nc -z -w 3 127.0.0.1 5902 && echo UTM_VNC_5902_OPEN | tee -a "$EVID/Z2-utm-running.txt"
```

预期：UTM QEMU 进程存在；5902 VNC 可达（或 UTM 界面显示运行中）。UTM config hash 仍与 D2 一致。

### Z3 清理测试记录/磁盘

- 删除 Gate F/I/J 创建的 `acc-*` 记录与磁盘（脚本已删）；确认 `GET /api/vms` 无 `acc-` 前缀。
- 导入的 2403/Windows11/9000c/kylin 记录可保留（磁盘指向 UTM，不复制）。
- `find "$VMS_DIR" -maxdepth 1 -type d` 只应剩测试需要保留的目录；记录到 `$EVID/Z3-vmsdir.txt`。

### Z4 最终状态记录

```bash
{
  echo "date=$(date -Iseconds)"
  echo "binary=$("$BIN" version)"
  echo "launchagent=$(launchctl print "gui/$UID_NUM/com.qemumanager.app" >/dev/null 2>&1 && echo installed || echo uninstalled)"
  echo "utm_2403=$(ps aux | grep -F 'D8FF9A09-2247-4EB9-B548-00380CDBB88E' | grep qemu | grep -v grep | wc -l | tr -d ' ')"
  echo "manager_vms_total=$(curl -fsS "$BASE/api/vms" 2>/dev/null | jq -r '.counts.total' 2>/dev/null || echo NA)"
} | tee "$EVID/Z4-final.txt"
```

预期：UTM 2403 运行中；manager 无运行 VM；LaunchAgent 状态明确；无残留测试 VM。

## Gate V：六项体验改进（2026-12-12，隔离实例，实测记录）

> 对应 `task/2026-12-12-六项改进与控制技能.md` 验收标准第 4-9 条（第 1-3 条静态检查见下方「静态检查」小节）。全程隔离实例，**未触碰正式服务 8787 与真实 VM 数据**。本节为实际执行记录，证据路径均为仓库 `tmp/` 下真实存在的文件（本轮执行未使用文档起草时的 `$EVID/V*` 命名）。Windows 的 QGA 回环 TCP 通道只做编译与交叉 vet 断言，运行时未实测，如实记入残留风险。

### 执行环境与执行失误（如实记录）

- 隔离实例实际地址 `127.0.0.1:18790`（起草时写的 18787 未被采用），状态目录 `tmp/e2e12-state`。证据：`tmp/e2e12-serve.log` 中 `listening addr=127.0.0.1:18790 … state=…/tmp/e2e12-state`。
- **失误一（--vms-dir 漏设）**：首轮起服未带 `--vms-dir`，new VM 创建接口连续 `400`（`tmp/e2e12-serve.log` 13:10:50 两条 `POST /api/vms status=400`；`tmp/e2e12-v4-attempt1.log` 两条 create FAIL），V4 首跑失败。整改：重启实例显式加 `--vms-dir tmp/e2e12-state/vms` 后创建 `201`（`tmp/e2e12-serve.log` 13:11:47）。**约定：后续隔离实例必须显式 `--vms-dir tmp/<状态目录>/vms`。**
- **失误二（chart.js 未入 embed）**：V6/V8 首次浏览器验证时 `/chart.js` 返回 404、页面 JS 整体加载失败、VM 列表渲染超时（`tmp/e2e12-defect-probe.json`、`tmp/e2e12-defect-console.json`、`tmp/e2e12-v6v8-run.log`）。修复 `web/embed.go` 的 go:embed 清单后复验通过（见 V6/V8）。**约定：web 新增静态文件必须同步更新 embed 清单。**

### 静态检查（对应计划验收第 1-3 条）

- `gofmt -l` 无输出（`tmp/e2e12-gofmt.log`）；`go test ./... -count=1` 全部 ok、`TEST_EXIT=0`（`tmp/e2e12-test.log`）；`node --check` 对 app.js/chart.js/api.js/ui.js 全部 exit=0（`tmp/e2e12-nodecheck.log`）。

### V0 隔离实例 — PASS

`QM_PASSWORD` 初始化登录口令后 `serve --listen 127.0.0.1:18790 --data tmp/e2e12-state`（整改后补 `--vms-dir tmp/e2e12-state/vms`）：health `ok=true`，`token` 与 `local-token` 各 64 hex 可读。期间为越界反例/V7 注入/V9 同名歧义三次重启隔离实例。证据：`tmp/e2e12-serve.log`、`tmp/e2e12-serve2.log`、`tmp/e2e12-serve3.log`、`tmp/e2e12-serve4.log`、`tmp/e2e12-state/token`、`tmp/e2e12-state/local-token`、`tmp/e2e12-token.txt`。

### V4 删除磁盘按来源生效 — PASS（整改失误一后）

三来源矩阵（new 两台含不删对照、utm 真实 bundle 拷贝样本、portable 手写 vm.json 样本）+ 门禁反例，隔离实例直接扫 `tmp/e2e12-fixtures/`。实测：scan 找到 utm + portable 两个候选、导入 2 条 imported；错口令 DELETE → `403 delete_forbidden`、文件仍在；越界反例（停实例手改 store 给 utm 记录注入 bundle 外磁盘路径后重启）→ `400 disk_path_guard`、bundle 目录未动；三来源正删全 `204`——new 目录消失、utm bundle 整目录消失、portable 引用文件消失而目录保留。首跑因失误一（--vms-dir 漏设）两条 create FAIL（`tmp/e2e12-v4-attempt1.log`），整改后全 PASS。证据：`tmp/e2e12-v4.json`（逐断言 expect/actual）、`tmp/e2e12-v4.log`、`tmp/e2e12-v4-attempt1.json`、`tmp/e2e12-v4-attempt1.log`、样本 `tmp/e2e12-fixtures/`。

### V5 QGA 通道与客户机 IP 三态 — PASS（正例未验证）

实测（样本机 e2e12-qga，`EA7B3F88-931B-42B7-A506-6F5EDD7E44FC`）：启动头 argv 含 `-chardev socket,id=qga,…,server=on,wait=off` 与 `virtserialport,chardev=qga,name=org.qemu.guest_agent.0`；QGA unix socket 与 QMP socket 同目录、存在且类型为 socket（`exists=True issock=True`）。运行中（客户机未装 agent）：**start 后约 5s 内列表查询的 `ip_state` 按 unknown 语义缺省**（服务端首个刷新周期尚未产出缓存答案，字段不下发），跨一个 ~5s 周期后 `ip_state=="unavailable"`、`guest_ips` 不下发；停止后 `ip_state`/`guest_ips` 两字段均缺省。装有 qemu-guest-agent 的客户机无真实样本，**正例未验证**（不得造假）；Windows 侧仅编译与交叉 vet 断言，运行时未实测（残留风险）。证据：`tmp/e2e12-v5.json`（逐断言含 first/final 对照）、`tmp/e2e12-v5.log`、`tmp/e2e12-v5-qemu-argv.log`、`tmp/e2e12-v5-rawprobe.log`。

### V6 资源占用折线图 — PASS（修复失误二后复验）

`grep localStorage|sessionStorage|indexedDB web/chart.js` 无命中；`node --check` 四个 JS 通过。浏览器 CDP（隔离实例详情页）：30 秒内 canvas 持续重绘（首尾像素数不同）、每 2 秒采样一次（`pollsIn30s: 15`），注入已知样本可驱动绘制（对照排除断言失明），刷新页面计数归零重采、7 秒后恢复追加；采样数据 6/6 全带 `cpu_pct/disk_read_bps/disk_write_bps/sampled_at`。首跑因失误二 chart.js 404 页面整体加载失败（`tmp/e2e12-v6v8-run.log` 的渲染超时），修复 embed 清单后复验通过。证据：`tmp/e2e12-v6-stats.json`、复验 `tmp/e2e12-reverify-run.log`（v6 段含 `canvasChangedOver30s: true` 与注入对照）、`tmp/e2e12-reverify-static.log`（`/chart.js = 200`）、CDP 脚本 `tmp/e2e12-ui.ts`、`tmp/e2e12-ui-reverify.ts`、`tmp/e2e12-ui-start.json`、`tmp/e2e12-edge.log`、`tmp/e2e12-edge-reverify.log`、`tmp/e2e12-index-served.html`。

### V7 解除禁用（单向 PATCH）— PASS

停隔离实例 → 手改 store 注入 `start_blocked=true` 与原因 → 重启（隔离实例允许手改）。实测逐断言全 PASS：重启后 `blocked=true`；`PATCH start_block:true` → 4xx 拒绝且仍未解禁；`PATCH clear_start_block:true` → `200`，随后 `blocked==false`、原因列表为空；`POST start` 放行（`2xx`，虚拟机走到 running，随后 force-stop 清理）。证据：`tmp/e2e12-v7.json`（逐断言 expect/actual）、`tmp/e2e12-v7.log`、注入用重启实例记录 `tmp/e2e12-v7-serve-pid.txt`。

### V8 详情页卡片合并与状态配色 — PASS（复验）

浏览器 CDP：右侧状态 pill 元素不存在（`vmStatusAbsent: true`）；概览 6 卡齐全，标题依次为「状态与硬件」「资源占用」「磁盘」「网络」「显示与设备」「连接地址」；副标题状态段带状态色且与左侧列表同色板（`vm-state-text running` 对照列表 `status-dot running`，`tmp/e2e12-reverify-statetext.json`）。证据：`tmp/e2e12-reverify-run.log`（v8 段）、`tmp/e2e12-reverify-statetext.json`、截图 `tmp/e2e12-reverify-detail.png`、`tmp/e2e12-reverify-style.css`。

### V9 用户级技能 qm.py 全命令 — PASS（含一次断言时序重试；delete/歧义在本轮未留档）

隔离实例 `--base http://127.0.0.1:18790` 实测：`list`（表格含 ID/名称/状态/IP 列，停止态 IP 列显示 `-`）、`start --wait`（轮询到 running）、`status --json`、`ip`（unavailable 输出 `-`）、`console`（输出 `http://127.0.0.1:18790/console/<id>`）、`stop --wait`（轮询到 stopped）全部退出码 0；断言「base 钉死 18790、未触 8787」PASS。**重试说明**：首次 `status json network.ip_state` 断言 FAIL 属断言时序问题——`start --wait` 返回后立即查询，服务端 QGA 首个 ~5s 刷新周期尚未产出缓存答案，`ip_state` 按 unknown 语义缺省（与 V5 行为一致，qm.py 只是原样转发 API JSON）；跨周期后（start+7s）实测 `ip_state=="unavailable"`，复验 PASS（`tmp/e2e12-v9-skill-status-retry.json` 的 `ip_state_after_7s`）。delete（错口令 403 / 对口令删除）与同名歧义解析在本轮 e2e12 留档中**无对应证据**；同一技能脚本在 T6 控制技能自验轮（独立隔离实例 `127.0.0.1:18787` + `tmp/skill-e2e-state`）已覆盖并全 PASS：`tmp/skill-e2e-evidence.log` 的 `[15-delete-wrong-token]`、`[16-delete-missing-token]`、`[17-delete-by-id-ok]`、`[18-delete-by-name-ok]`、`[19-ambiguous]`、`[20-amb-delete-wrong-token]`。证据：`tmp/e2e12-v9-skill.json`、`tmp/e2e12-v9-skill.log`（含 RETRY PASS 与 NOTE）、`tmp/e2e12-v9-skill-status-retry.json`、`tmp/skill-e2e-evidence.log`。



| Gate | 判定 | 实测证据 |
|---|---|---|
| A | PASS | `gofmt -l` 空；`go vet ./...` 通过；`go test ./...` 9 个包全绿；`go build` 成功（安装版约 10 MB）。 |
| B | PASS | 同 A 的仓库单测（utm/store/qemu/api/app/launchd/config）。 |
| C | PASS | LaunchAgent 监听 `127.0.0.1:8787`，`/api/health` 200；Edge 打开页面正常渲染，列表显示 2403-5902。 |
| D | PASS | 按 UUID `D8FF9A09-2247-4EB9-B548-00380CDBB88E` 导入 2403-5902，source=utm，磁盘原地引用。 |
| E | PASS | 运行中 PATCH → 409 `vm_running`；停→1536→启动，`ps` 含 `-m 1536`；restart PID 14703→15874；停→2048→启动，`ps` 含 `-m 2048`；最终停止。TigerVNC 实测显示麒麟桌面（1280×800），SSH `127.0.0.1:2200` 可登录；开机约 31.6 s。 |
| F | PASS | 新建 8 GiB qcow2 → 启动到 UEFI Interactive Shell（VNC 5911 可见）→ force-stop → `DELETE ?delete_disks=1` 204，磁盘目录已不存在。 |
| G | SKIP | 盘上无 `Windows11.utm`，未验证。 |
| H | PASS | `dry-run --utm .../9000c-2403.utm --json` 含 `-kernel/-initrd/-append`、`-device nvme`、`-chardev socket`，`blocked=false`；未启动。 |
| M | PASS | 2403 `config.plist` sha256 = `ea316707…aec49`，与基线一致；size 3220、mtime `1795874797` 未变。 |
| I | 部分 | 外部占用/并发/重复导入未跑（缺 Windows11 与 kylin-v4_副本），不判 PASS。 |
| J | 部分 | LaunchAgent 已安装，`launchctl print` 为 running；`kickstart -k` 重启管理器本身成功。接管运行中 VM 的测试被 macOS TCC 弹窗阻塞（见下），未完成。 |
| K | 部分 | token/Origin/Host 逻辑有单测；未逐条手工发越权请求。 |
| L | PASS | `run/<id>/qemu.log` 有启动头与完整 argv；`~/Library/Logs/qemu-manager.log/.err` 正常。 |
| Z | 部分 | 测试 VM 已删除；2403 已停止；LaunchAgent 保留运行；UTM 侧全部停止。 |

**执行日新增阻塞（已复现并定位）**：LaunchAgent 首次访问 `/Volumes/data` 时，macOS 弹出“qemu-manager 想访问可移除宗卷上的文件”。未点“允许”时 QEMU 子进程卡在 `open()`，`sample` 栈为 `qemu_init → drive_init_func → bdrv_open → raw_open_common → open`，10 秒后管理器报 `qemu_start_failed / QMP 未就绪`，而 QEMU 日志无报错。手动从终端启动同一 argv 0.11 秒即 QMP 就绪，确认不是磁盘/QEMU 参数问题。处理：点“允许”，或把 `/Users/example/apps/tools/qemu-manager/bin/qemu-manager` 加入“系统设置 → 隐私与安全性 → 完全磁盘访问”。授权后需重跑 E 的启动步骤与 J 的接管步骤。

## 2026-12-10 第二轮实测（交互、局域网、鼠标、剪贴板）

| 验收项 | 判定 | 实测证据 |
|---|---|---|
| 启动自动开 VNC | PASS | `POST /start` 0.43–0.50 s，自动出现 `vncviewer 192.168.1.51:5910`；窗口显示麒麟桌面。 |
| 显示复用窗口 | PASS | 再次 `POST /display` 返回 `{"launched":false,"focused":true}`，viewer PID 不变；System Events 显示 `vncviewer` 在最前。 |
| 僵尸/断线窗口 | PASS（修复后） | 杀掉 viewer 后进程被 `Wait` 回收；再次显示返回 `launched=true` 并新开窗口，不再误判旧僵尸。 |
| 停止 15 秒 | PASS | 默认 `StopGrace=15s`：实测 15.45–15.65 s 返回 `stopped`（此前 60.4 s）；仍先发 `system_powerdown`。 |
| 鼠标坐标 | PASS | 客户机只剩 `QEMU USB Tablet` + `USB Keyboard`；RFB 绝对坐标 (100,100)/(640,400)/(1000,700) → `xdotool` 得到 (99,99)/(639,399)/(999,699)。 |
| LAN VNC | PASS | QEMU 监听 `192.168.1.51:5910`；`nc -z 192.168.1.51 5910` 成功。 |
| LAN SSH | PASS | `ssh -p 2200 user@192.168.1.51` 返回 `LAN_SSH_OK`；同一端口同时监听 `127.0.0.1:2200` 与 `192.168.1.51:2200`。 |
| 页面可复制地址 | PASS | Edge CDP 读取连接卡：`192.168.1.51:2200`、`192.168.1.51:5910`；两个“复制”按钮点击后剪贴板分别为这两个值（`navigator.clipboard.readText` 实测）。 |
| 文本剪贴板 | 部分 | QEMU argv 已含 `qemu-vdagent,clipboard=on` + `virtio-serial-pci` + `virtserialport`；客户机出现 `/dev/virtio-ports/com.redhat.spice.0`。但 2403 客户机 `spice-vdagentd` 为 inactive、包未安装，无法在客户机内验证双向复制；需在客户机执行 `sudo apt install spice-vdagent` 并重启一次。 |
| 构建/单测 | PASS | `gofmt -l` 空、`go vet ./...`、`go test ./...`、`go build` 全绿；新增 args/config/store/app/UI 测试。 |

**第二轮部署注意**：替换 `/Users/example/apps/tools/qemu-manager/bin/qemu-manager` 后，macOS 会再次弹“可移除宗卷”授权；本轮的启动/鼠标/LAN/UI 验收是在继承终端权限的前台服务上完成的。生产 LaunchAgent 已装回，但首次启动 VM 仍需在弹窗点一次“允许”。

---

## 2026-12-12 第三轮：启动时端口动态重选

隔离实例（不得连正式 8787）：

```bash
BIN=/Volumes/data/code/ai/qemumanager/bin/qemu-manager
BASE=http://127.0.0.1:18792
STATE=/Volumes/data/code/ai/qemumanager/tmp/e2e13-state
VMDIR=/Volumes/data/code/ai/qemumanager/tmp/e2e13-vms
QM_PASSWORD=test-e2e "$BIN" serve --listen 127.0.0.1:18792 --data "$STATE" --vms-dir "$VMDIR" &
TOKEN="$(cat "$STATE/token")"
```

1. `POST /api/vms` 新建 8G 测试机（`ssh_forward=true`），记录返回的 `display.vnc_port`（记作 `OLD`）。
2. 用占位进程绑住 `127.0.0.1:$OLD`（保留 PID）。
3. `POST /api/vms/{id}/start`：预期 HTTP 200；响应 `port_changes` 含 `{kind:"vnc", old:OLD, new:NEW, holder:"PID …"}`；`GET /api/vms/{id}` 的 `display.vnc_port==NEW`；`lsof -nP -iTCP:$NEW -sTCP:LISTEN` 能看到 QEMU。
4. 端口空闲的测试机 `POST /start`：预期 200 且无 `port_changes`，记录端口不变。
5. 手动钉死端口后在启动前占用它：预期 409 `port_in_use`，details 含 `holder`、`pinned:true`，记录不变；`PATCH {"vnc_port":0}` 后 `display.vnc_port_auto==true` 且端口号保留。
6. 页面触发一次重选后应出现“端口 OLD 被 … 占用，已自动改用 NEW”的提示；连接地址卡 VNC 行显示新端口，行内改端口可保存。
7. 收尾：按 PID 停掉测试 VM、serve 及 QEMU 子进程；`lsof -nP -iTCP -sTCP:LISTEN` 核对 2200-2299、4400-4499、5910-5999 无测试进程残留。

---

## 2026-12-12 第四轮：noVNC 自愈与图表标注

隔离实例（不得连正式 8787）：

```bash
BIN=/Volumes/data/code/ai/qemumanager/tmp/qm-vnc/qemu-manager
BASE=http://127.0.0.1:18788
STATE=/Volumes/data/code/ai/qemumanager/tmp/qm-vnc/data
VMDIR=/Volumes/data/code/ai/qemumanager/tmp/qm-vnc/vms
CGO_ENABLED=0 go build -o "$BIN" ./cmd/qemu-manager
"$BIN" serve --listen 127.0.0.1:18788 --data "$STATE" --vms-dir "$VMDIR" &
# 等端口就绪再取 token：全新数据目录下 token 是 serve 启动后才生成的。
for i in $(seq 1 50); do curl -fsS "$BASE/api/health" >/dev/null 2>&1 && break; sleep 0.2; done
TOKEN="$(cat "$STATE/token")"
ID=$(curl -fsS -X POST "$BASE/api/vms" -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"vnc-e2e","memory_mb":1024,"cpus":2,"disk_gb":8,"vnc_port":5970}' | jq -r .id)
curl -fsS -X POST "$BASE/api/vms/$ID/start" -H "X-QM-Token: $TOKEN" -H 'Content-Type: application/json' -d '{}'
```

1. 浏览器打开 `/console/$ID`，等状态显示「已连接」；静置 90 秒不应出现重连（日志无新增 `vnc websocket closed`）——看门狗的 1 像素探针有回包。
2. 冻结 QEMU 模拟上游卡死：`kill -STOP $(cat "$STATE/run/$ID/qemu.pid")`，保持 35 秒后 `kill -CONT`。预期日志出现
   `vnc websocket closed ... trigger=browser`（看门狗探针超时后关 socket），随后 noVNC 按 `reconnect=1` 在 5 秒后自动重连，页面状态回到「已连接」且画布有内容。
   2026-12-12 实测（证据 `tmp/qm-vnc/serve-e2e.log`）：首条连接 `21:59:12.57 → 22:00:07.76`，日志原文
   `duration=55.188518708s bytes_browser_to_qemu=270 bytes_qemu_to_browser=2734 trigger=browser`；关闭后
   5.01 秒（22:00:12.77）建立第二条连接（当时 QEMU 仍被冻结），SIGCONT 后完成握手并出画；第二条的
   `status=101` 在其会话结束（22:01:04.69）时才写入访问日志，属于收尾记录，不是重连时刻。
   注意：`trigger=browser` 同时覆盖「看门狗自动重连」与「用户手动关页/点断开」，区分要看 `reason`
   （看门狗关闭无状态码 → `StatusNoStatusRcvd`；关标签页 → `StatusGoingAway`）。
   2026-12-12 23:09 在最终构建上复测（证据 `tmp/qm-vnc/watchdog-freeze-evidence.json`）：23:09:26 冻结、
   23:09:51 恢复，代理在 23:09:48（冻结后 22 秒）记录
   `reason="failed to get reader: received close frame: status = StatusNoStatusRcvd and reason = \"\"" trigger=browser duration=2m41.012257625s`；
   恢复后页面自行重连，读到的**新** RFB 实例 `state=connected`、1280×800、`_framebufferUpdate` 已重新被看门狗包裹
   （证明重连后按实例重绑生效），代理侧仅有一条到 QEMU VNC 的 ESTABLISHED 连接。
   自愈时延：判定在 5s tick 上进行，最坏约 30s（≤15s 静默判定 + 探针等待按 tick 实际约 10s + 5s 重连延迟）。
3. 主页面图表卡：`.chart-legend` 三项分别显示「CPU / 磁盘读 / 磁盘写」的名称、当前值、峰值与单位；`.chart-hint` 为「显示最近 5 分钟 · 每 2 秒采样 · 仅内存保存」；canvas 内每块面板左侧刻度带单位（0 刻度显示 `0 B/s`）、底部有 3 个时间标签、最新点有圆点；空闲时磁盘面板的三个刻度互不相同。
4. 等待 2 分钟后停止 VM，再观察：图表在缺失样本处断线，不跨越缺口连线；超过 5 分钟无数据时显示“最近 5 分钟无采样数据”。
5. 收尾：按 PID 停掉测试 VM、serve 与 QEMU 子进程；`lsof -nP -iTCP -sTCP:LISTEN` 核对 5910-5999 无测试残留。

---

## 验收汇总表（tester 填写）

| Gate | 项目 | 判定（PASS/FAIL） | 证据 |
|---|---|---|---|
| A | gofmt/vet/test/build/依赖清单 | | `$EVID/A*` |
| B | 单测覆盖点 | | `$EVID/B*` |
| C | 服务/UI/system/loopback | | `$EVID/C*` |
| D | 扫描/导入 2403 | | `$EVID/D*` |
| E | 2403 启动/SSH/VNC/改内存/重启/停止 | | `$EVID/E*` |
| F | 新建 8G/启动/删除 | | `$EVID/F*` |
| G | Windows11 禁止启动 | | `$EVID/G*` |
| H | 9000c dry-run | | `$EVID/H*` |
| M | UTM config sha256 不变（I 之前） | | `$EVID/M*` |
| I | 外部占用/并发/重复导入 | | `$EVID/I*` |
| J | LaunchAgent 安装/接管/卸载 | | `$EVID/J*` |
| K | token/Origin/Host/权限/loopback | | `$EVID/K*` |
| L | 日志 tail/服务日志 | | `$EVID/L*` |
| Z | 清场/恢复 UTM | | `$EVID/Z*` |
| V | 六项改进：删盘三来源/QGA IP 三态/折线图/解除禁用/6 卡 DOM/技能 | | `$EVID/V*` |

**通过条件：A-M、V 全部 PASS，Z 完成；任何 FAIL 必须修复后重跑并保留两次证据。**
