#!/usr/bin/env bash
# 隔离实例冒烟：设置页后端 v2（SSH 多主机/密钥认证/凭据加密/移除网段配置 +
# auth password / server-info）。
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
SSH_KEY="qm-ssh-key-secret-do-not-leak"
SSH_PASSPHRASE="qm-ssh-passphrase-do-not-leak"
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

case "$(uname -s)" in
  Darwin) mode_of() { stat -f '%Lp' "$1"; } ;;
  Linux) mode_of() { stat -c '%a' "$1"; } ;;
  *) echo "unsupported platform for stat: $(uname -s)" >&2; exit 1 ;;
esac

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

# 1) 初始 GET：ssh_hosts 为空数组，无 scan_* / 旧 ssh 字段 / 凭据原文键。
body="$(curl -s "$BASE/api/settings")"
[[ "$body" == '{"ssh_hosts":[]}' ]] || fail "initial settings must be {\"ssh_hosts\":[]}, got: $body"
if printf '%s' "$body" | grep -q '"scan_enabled"'; then fail "GET /api/settings still has scan_enabled: $body"; fi
if printf '%s' "$body" | grep -q '"scan_cidrs"'; then fail "GET /api/settings still has scan_cidrs: $body"; fi
if printf '%s' "$body" | grep -q '"ssh":'; then fail "GET /api/settings still has legacy ssh field: $body"; fi
if printf '%s' "$body" | grep -q '"password":'; then fail "GET /api/settings leaked password key: $body"; fi
echo no-scan-fields-ok

# 2) 写接口必须带 X-QM-Token（PUT /api/settings 与 POST /api/settings/ssh-test）。
code="$(curl -s -o /dev/null -w '%{http_code}' -X PUT "$BASE/api/settings" \
  -H 'Content-Type: application/json' -d '{"ssh_hosts":[]}')"
[[ "$code" == "401" ]] || fail "PUT without token expected 401, got $code"
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/api/settings/ssh-test" \
  -H 'Content-Type: application/json' -d '{"ip":"127.0.0.1","port":1}')"
[[ "$code" == "401" ]] || fail "ssh-test without token expected 401, got $code"

# 3) PUT 两条 SSH 主机（密码 + 私钥），回读=2 条且三态标记与字段一致、无原文。
put_two='{"ssh_hosts":[
  {"ip":"127.0.0.1","port":65001,"user":"root","auth":"password","password":"'"$SSH_SECRET"'"},
  {"ip":"192.168.1.10","port":22,"user":"admin","auth":"key","private_key":"'"$SSH_KEY"'","passphrase":"'"$SSH_PASSPHRASE"'"}
]}'
resp="$(curl -s -X PUT "$BASE/api/settings" "${auth[@]}" -H 'Content-Type: application/json' -d "$put_two")"
printf '%s' "$resp" | grep -q '"password_set":true' || fail "PUT response missing password_set=true: $resp"
printf '%s' "$resp" | grep -q '"private_key_set":true' || fail "PUT response missing private_key_set=true: $resp"

body="$(curl -s "$BASE/api/settings")"
id_count="$(printf '%s' "$body" | grep -o '"id":"[^"]*"' | wc -l | tr -d ' ')"
[[ "$id_count" == "2" ]] || fail "expected 2 ssh hosts after PUT, got $id_count: $body"
H1_ID="$(printf '%s' "$body" | grep -o '"id":"[^"]*"' | sed -n '1p' | sed 's/^"id":"//; s/"$//')"
H2_ID="$(printf '%s' "$body" | grep -o '"id":"[^"]*"' | sed -n '2p' | sed 's/^"id":"//; s/"$//')"
[[ -n "$H1_ID" && -n "$H2_ID" && "$H1_ID" != "$H2_ID" ]] || fail "host ids missing or duplicate: $body"
expected="{\"ssh_hosts\":[{\"id\":\"$H1_ID\",\"ip\":\"127.0.0.1\",\"port\":65001,\"user\":\"root\",\"auth\":\"password\",\"password_set\":true,\"private_key_set\":false,\"passphrase_set\":false},{\"id\":\"$H2_ID\",\"ip\":\"192.168.1.10\",\"port\":22,\"user\":\"admin\",\"auth\":\"key\",\"password_set\":false,\"private_key_set\":true,\"passphrase_set\":true}]}"
[[ "$body" == "$expected" ]] || fail "ssh hosts readback mismatch: $body"
if printf '%s' "$body" | grep -q '"password":'; then fail "GET leaked password key: $body"; fi
if printf '%s' "$body" | grep -q '"private_key":'; then fail "GET leaked private_key key: $body"; fi
if printf '%s' "$body" | grep -q '"passphrase":'; then fail "GET leaked passphrase key: $body"; fi
for secret in "$SSH_SECRET" "$SSH_KEY" "$SSH_PASSPHRASE"; do
  if printf '%s' "$body" | grep -q "$secret"; then fail "GET leaked credential value: $body"; fi
done
echo ssh-hosts-saved-ok
echo ssh-key-saved-ok

# 4) 落盘加密校验：settings.json 无明文、含 *_enc、version=2；key 文件存在且 600。
state_file="$TMP/state/settings.json"
key_file="$TMP/state/settings.key"
[[ -f "$state_file" ]] || fail "settings.json missing"
[[ -f "$key_file" ]] || fail "settings.key missing"
for secret in "$SSH_SECRET" "$SSH_KEY" "$SSH_PASSPHRASE"; do
  if grep -q "$secret" "$state_file"; then fail "settings.json leaked plaintext credential: $secret"; fi
done
grep -q '"password_enc"' "$state_file" || fail "settings.json missing password_enc"
grep -q '"private_key_enc"' "$state_file" || fail "settings.json missing private_key_enc"
grep -q '"passphrase_enc"' "$state_file" || fail "settings.json missing passphrase_enc"
grep -q '"version": 2' "$state_file" || fail "settings.json version is not 2"
json_mode="$(mode_of "$state_file")"
[[ "$json_mode" == "600" ]] || fail "settings.json mode $json_mode != 600"
key_mode="$(mode_of "$key_file")"
[[ "$key_mode" == "600" ]] || fail "settings.key mode $key_mode != 600"
key_size="$(wc -c < "$key_file" | tr -d ' ')"
[[ "$key_size" == "32" ]] || fail "settings.key size $key_size != 32"
echo settings-encrypted-ok

# 5) 凭据字段缺省 = 保留原密文。
put_keep='{"ssh_hosts":[
  {"id":"'"$H1_ID"'","ip":"127.0.0.1","port":65001,"user":"root","auth":"password"},
  {"id":"'"$H2_ID"'","ip":"192.168.1.10","port":22,"user":"admin","auth":"key"}
]}'
resp="$(curl -s -X PUT "$BASE/api/settings" "${auth[@]}" -H 'Content-Type: application/json' -d "$put_keep")"
body="$(curl -s "$BASE/api/settings")"
expected="{\"ssh_hosts\":[{\"id\":\"$H1_ID\",\"ip\":\"127.0.0.1\",\"port\":65001,\"user\":\"root\",\"auth\":\"password\",\"password_set\":true,\"private_key_set\":false,\"passphrase_set\":false},{\"id\":\"$H2_ID\",\"ip\":\"192.168.1.10\",\"port\":22,\"user\":\"admin\",\"auth\":\"key\",\"password_set\":false,\"private_key_set\":true,\"passphrase_set\":true}]}"
[[ "$body" == "$expected" ]] || fail "absent credential fields must keep stored ones: $body"
echo password-kept-ok

# 6) password = "" 清除已保存凭据。
put_clear='{"ssh_hosts":[
  {"id":"'"$H1_ID"'","ip":"127.0.0.1","port":65001,"user":"root","auth":"password","password":""},
  {"id":"'"$H2_ID"'","ip":"192.168.1.10","port":22,"user":"admin","auth":"key"}
]}'
resp="$(curl -s -X PUT "$BASE/api/settings" "${auth[@]}" -H 'Content-Type: application/json' -d "$put_clear")"
body="$(curl -s "$BASE/api/settings")"
expected="{\"ssh_hosts\":[{\"id\":\"$H1_ID\",\"ip\":\"127.0.0.1\",\"port\":65001,\"user\":\"root\",\"auth\":\"password\",\"password_set\":false,\"private_key_set\":false,\"passphrase_set\":false},{\"id\":\"$H2_ID\",\"ip\":\"192.168.1.10\",\"port\":22,\"user\":\"admin\",\"auth\":\"key\",\"password_set\":false,\"private_key_set\":true,\"passphrase_set\":true}]}"
[[ "$body" == "$expected" ]] || fail "empty password must clear password_set: $body"
echo password-cleared-ok

# 7) ssh-test：空凭据条目（host_id）与临时值都发起连接，失败返回 ok:false + 中文。
resp="$(curl -s -X POST "$BASE/api/settings/ssh-test" "${auth[@]}" \
  -H 'Content-Type: application/json' -d '{"host_id":"'"$H1_ID"'"}')"
printf '%s' "$resp" | grep -q '"ok":false' || fail "empty credential host ssh-test must fail: $resp"
if ! printf '%s' "$resp" | LC_ALL=C grep -q '[^ -~]'; then
  fail "ssh-test failure message must contain Chinese: $resp"
fi
resp="$(curl -s -X POST "$BASE/api/settings/ssh-test" "${auth[@]}" \
  -H 'Content-Type: application/json' \
  -d '{"ip":"127.0.0.1","port":65001,"user":"root","auth":"password","password":"bogus"}')"
printf '%s' "$resp" | grep -q '"ok":false' || fail "temp ssh-test to closed port must fail: $resp"
if ! printf '%s' "$resp" | LC_ALL=C grep -q '[^ -~]'; then
  fail "temp ssh-test failure message must contain Chinese: $resp"
fi
echo ssh-test-fail-ok

# 8) 改密：错旧密码 401，正确旧密码改密成功。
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

# 9) 改密后用登录端点验证：旧密码登录 401；新密码登录 302（登录成功跳转首页）。
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/login" \
  --data-urlencode "username=admin" --data-urlencode "password=$OLD_PASS")"
[[ "$code" == "401" ]] || fail "old password login after change expected 401, got $code"
echo login-old-rejected-ok
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/login" \
  --data-urlencode "username=admin" --data-urlencode "password=$NEW_PASS")"
[[ "$code" == "302" ]] || fail "new password login expected 302 redirect, got $code"
echo login-new-ok

# 10) server-info：九个键全在 + data_dir 值正确。
info="$(curl -s "$BASE/api/server-info")"
for key in version go_version platform data_dir vms_dir qemu_path qemu_version listen uptime_s; do
  printf '%s' "$info" | grep -q "\"$key\":" || fail "server-info missing $key: $info"
done
printf '%s' "$info" | grep -q '"data_dir":"'"$TMP/state"'"' || fail "server-info data_dir mismatch: $info"
echo server-info-ok
echo server-info-9keys-ok

echo smoke-settings-all-ok
