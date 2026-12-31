#!/usr/bin/env bash
# 隔离实例冒烟：设置页后端（settings / ssh-test / auth password / server-info）。
# 用法：bash scripts/smoke-settings.sh
# 端口选 18787，避开 5910/5920 相关 VNC/SSH 端口池与默认 8787。
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PORT=18787
BASE="http://127.0.0.1:${PORT}"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/qm-smoke-settings.XXXXXX")"
LOG="$TMP/serve.log"
OLD_PASS="smoke-old-pass-1"
NEW_PASS="smoke-new-pass-2"
SSH_SECRET="qm-ssh-secret-do-not-leak"
SERVE_PID=""

cleanup() {
  if [[ -n "$SERVE_PID" ]] && kill -0 "$SERVE_PID" 2>/dev/null; then
    kill "$SERVE_PID" 2>/dev/null || true
    wait "$SERVE_PID" 2>/dev/null || true
  fi
  rm -rf "$TMP"
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

cd "$ROOT"
go build -o "$TMP/qemu-manager" ./cmd/qemu-manager || fail "go build failed"

# 绝对路径 --data（状态目录）与 --vms-dir；QM_AUTO_QEMU=false 禁止自动下载 QEMU。
QM_AUTO_QEMU=false QM_PASSWORD="$OLD_PASS" "$TMP/qemu-manager" serve \
  --listen "127.0.0.1:${PORT}" \
  --data "$TMP/state" \
  --vms-dir "$TMP/vms" >"$LOG" 2>&1 &
SERVE_PID=$!

code=""
for i in $(seq 1 60); do
  code="$(curl -s -o /dev/null -w '%{http_code}' "$BASE/login" || true)"
  if [[ "$code" == "200" ]]; then break; fi
  if ! kill -0 "$SERVE_PID" 2>/dev/null; then
    cat "$LOG" >&2
    fail "serve exited early"
  fi
  if [[ "$i" == "60" ]]; then fail "login page never became ready (last=$code)"; fi
  sleep 0.5
done
echo login-page-ok

# 写操作令牌从首页 HTML 的 meta qm-token（__QM_TOKEN__ 占位符替换结果）提取。
TOKEN="$(curl -s "$BASE/" | sed -n 's/.*name="qm-token" content="\([^"]*\)".*/\1/p')"
[[ -n "$TOKEN" ]] || fail "no qm-token found in index html"
auth=(-H "X-QM-Token: $TOKEN")

# 1) 初始 GET：扫描默认关、空网段、无密码，且没有 "password": 键（原文永不回显）。
body="$(curl -s "$BASE/api/settings")"
echo "$body" | grep -q '"scan_enabled":false' || fail "initial scan_enabled != false: $body"
echo "$body" | grep -q '"scan_cidrs":\[\]' || fail "initial scan_cidrs not empty: $body"
echo "$body" | grep -q '"password_set":false' || fail "initial password_set != false: $body"
if echo "$body" | grep -q '"password":'; then fail "GET /api/settings leaked a password field: $body"; fi
echo scan_enabled-false-ok

# 2) PUT 必须带 X-QM-Token；配置网段 + SSH 凭据。
code="$(curl -s -o /dev/null -w '%{http_code}' -X PUT "$BASE/api/settings" \
  -H 'Content-Type: application/json' -d '{"scan_enabled":false,"scan_cidrs":[],"ssh":{"port":22,"user":""}}')"
[[ "$code" == "401" ]] || fail "PUT without token expected 401, got $code"
put='{"scan_enabled":true,"scan_cidrs":["192.168.1.0/24"," 10.0.0.0/24 "],"ssh":{"port":2222,"user":"root","password":"'"$SSH_SECRET"'"}}'
resp="$(curl -s -X PUT "$BASE/api/settings" "${auth[@]}" -H 'Content-Type: application/json' -d "$put")"
echo "$resp" | grep -q '"scan_enabled":true' || fail "PUT response scan_enabled: $resp"
echo "$resp" | grep -q '"password_set":true' || fail "PUT response password_set: $resp"

# 3) 回读：网段归一化一致、password_set=true、无密码原文。
body="$(curl -s "$BASE/api/settings")"
echo "$body" | grep -q '"scan_cidrs":\["192.168.1.0/24","10.0.0.0/24"\]' || fail "scan_cidrs mismatch: $body"
echo "$body" | grep -q '"port":2222' || fail "ssh port not persisted: $body"
echo "$body" | grep -q '"password_set":true' || fail "password_set != true after PUT: $body"
if echo "$body" | grep -q "$SSH_SECRET"; then fail "password value leaked via GET: $body"; fi
if echo "$body" | grep -q '"password":'; then fail "GET leaked a password field: $body"; fi
echo scan_cidrs-ok
echo no-password-echo-ok
echo password_set-ok

# settings.json 权限必须 0600（darwin 用 stat -f，linux 用 stat -c）。
mode="$(stat -f '%Lp' "$TMP/state/settings.json" 2>/dev/null || stat -c '%a' "$TMP/state/settings.json")"
[[ "$mode" == "600" ]] || fail "settings.json mode $mode != 600"
echo settings-mode-600-ok

# 4) password 字段缺省 = 保留。
resp="$(curl -s -X PUT "$BASE/api/settings" "${auth[@]}" -H 'Content-Type: application/json' \
  -d '{"scan_enabled":true,"scan_cidrs":["192.168.1.0/24"],"ssh":{"port":2222,"user":"root"}}')"
echo "$resp" | grep -q '"password_set":true' || fail "absent password must keep the stored one: $resp"
echo password-kept-ok

# 5) 超限网段（/19 = 8190 主机）保存被拒 400。
code="$(curl -s -o /dev/null -w '%{http_code}' -X PUT "$BASE/api/settings" "${auth[@]}" \
  -H 'Content-Type: application/json' \
  -d '{"scan_enabled":false,"scan_cidrs":["10.0.0.0/19"],"ssh":{"port":2222,"user":"root"}}')"
[[ "$code" == "400" ]] || fail "oversized CIDR expected 400, got $code"
echo cidr-cap-rejected-ok

# 6) ssh-test：缺 ip 400；打到关闭端口 → ok:false + 中文 message。
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/api/settings/ssh-test" "${auth[@]}" \
  -H 'Content-Type: application/json' -d '{}')"
[[ "$code" == "400" ]] || fail "ssh-test without ip expected 400, got $code"
resp="$(curl -s -X POST "$BASE/api/settings/ssh-test" "${auth[@]}" \
  -H 'Content-Type: application/json' -d '{"ip":"127.0.0.1","port":1}')"
echo "$resp" | grep -q '"ok":false' || fail "ssh-test to a closed port must answer ok:false: $resp"
echo "$resp" | grep -q '"message":"' || fail "ssh-test must return a message: $resp"
echo ssh-test-ok

# 7) 改密：错旧密码 401，正确旧密码改密成功。
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/api/auth/password" "${auth[@]}" \
  -H 'Content-Type: application/json' \
  -d '{"old_password":"totally-wrong-old","new_password":"'"$NEW_PASS"'"}')"
[[ "$code" == "401" ]] || fail "wrong old password expected 401, got $code"
echo wrong-old-rejected-ok
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/api/auth/password" "${auth[@]}" \
  -H 'Content-Type: application/json' \
  -d '{"old_password":"'"$OLD_PASS"'","new_password":"'"$NEW_PASS"'"}')"
[[ "$code" == "200" ]] || fail "password change with correct old password failed: $code"
echo password-changed-ok

# 8) 改密后用登录端点验证：旧密码登录 401；新密码登录 302（登录成功跳转首页）。
# 登录契约（auth_handlers.go handleLoginPost）：POST /login 表单
# username/password，成功 → 302 Redirect，失败 → 401；改密使旧密码立即失效。
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/login" \
  --data-urlencode "username=admin" --data-urlencode "password=$OLD_PASS")"
[[ "$code" == "401" ]] || fail "old password login after change expected 401, got $code"
echo login-old-rejected-ok
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/login" \
  --data-urlencode "username=admin" --data-urlencode "password=$NEW_PASS")"
[[ "$code" == "302" ]] || fail "new password login expected 302 redirect, got $code"
echo login-new-ok

# 9) server-info：九个键全在 + data_dir 值正确。
info="$(curl -s "$BASE/api/server-info")"
for key in version go_version platform data_dir vms_dir qemu_path qemu_version listen uptime_s; do
  echo "$info" | grep -q "\"$key\":" || fail "server-info missing $key: $info"
done
echo "$info" | grep -q '"data_dir":"'"$TMP/state"'"' || fail "server-info data_dir mismatch: $info"
echo server-info-ok
echo server-info-9keys-ok

echo smoke-settings-all-ok
