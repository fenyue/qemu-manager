// QEMU Manager frontend HTTP client.
// Token comes from the injected meta tag; write methods add X-QM-Token.
const token = document.querySelector('meta[name="qm-token"]')?.content ?? "";

export class ApiError extends Error {
  constructor(code, message, status, details) {
    super(message || code || `HTTP ${status}`);
    this.name = "ApiError";
    this.code = code || `http_${status}`;
    this.status = status;
    this.details = details || null;
  }
}

const WRITE_METHODS = new Set(["POST", "PATCH", "PUT", "DELETE"]);

async function request(path, { method = "GET", body, signal, headers: extraHeaders } = {}) {
  const headers = { Accept: "application/json" };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (WRITE_METHODS.has(method)) headers["X-QM-Token"] = token;
  // Caller-supplied headers carry secrets such as the local management token;
  // they travel in headers only, never in the URL.
  if (extraHeaders) Object.assign(headers, extraHeaders);

  const response = await fetch(path, {
    method,
    headers,
    cache: "no-store",
    body: body === undefined ? undefined : JSON.stringify(body),
    signal,
  });

  let data = null;
  if (response.status !== 204) {
    const text = await response.text();
    if (text) {
      try {
        data = JSON.parse(text);
      } catch {
        data = null;
      }
    }
  }
  if (response.status === 401 && data?.code === "auth_required") {
    // External access without a session: send the browser to the login page.
    // The login page never loads this module, so the redirect cannot loop.
    const next = `${globalThis.location.pathname}${globalThis.location.search}`;
    globalThis.location.assign(`/login?next=${encodeURIComponent(next)}`);
  }
  if (!response.ok) {
    throw new ApiError(
      data?.code ?? `http_${response.status}`,
      data?.error ?? `请求失败（HTTP ${response.status}）`,
      response.status,
      data?.details,
    );
  }
  return data;
}

export const api = {
  health: () => request("/api/health"),
  system: () => request("/api/system"),
  listVMs: () => request("/api/vms"),
  getVM: (id) => request(`/api/vms/${encodeURIComponent(id)}`),
  createVM: (body) => request("/api/vms", { method: "POST", body }),
  patchVM: (id, body) => request(`/api/vms/${encodeURIComponent(id)}`, { method: "PATCH", body }),
  deleteVM: (id, deleteDisks, localToken) =>
    request(`/api/vms/${encodeURIComponent(id)}?delete_disks=${deleteDisks ? 1 : 0}`, {
      method: "DELETE",
      headers: localToken ? { "X-QM-Local-Token": localToken } : undefined,
    }),
  start: (id) => request(`/api/vms/${encodeURIComponent(id)}/start`, { method: "POST" }),
  stop: (id, timeoutS) =>
    request(`/api/vms/${encodeURIComponent(id)}/stop`, {
      method: "POST",
      body: timeoutS ? { timeout_s: timeoutS } : undefined,
    }),
  forceStop: (id) => request(`/api/vms/${encodeURIComponent(id)}/force-stop`, { method: "POST" }),
  restart: (id, timeoutS) =>
    request(`/api/vms/${encodeURIComponent(id)}/restart`, {
      method: "POST",
      body: timeoutS ? { timeout_s: timeoutS } : undefined,
    }),
  display: (id) => request(`/api/vms/${encodeURIComponent(id)}/display`, { method: "POST" }),
  logs: (id, tail = 200) => request(`/api/vms/${encodeURIComponent(id)}/logs?tail=${tail}`),
  clipboard: (id) => request(`/api/vms/${encodeURIComponent(id)}/clipboard`),
  scan: (root) => request("/api/import/scan", { method: "POST", body: { root } }),
  importVMs: (paths) => request("/api/import", { method: "POST", body: { paths } }),
  isos: (root = "") =>
    request(`/api/isos${root ? `?root=${encodeURIComponent(root)}` : ""}`),
  profiles: () => request("/api/profiles"),
  // 远程 VMware 主机：GET 返回 {remote: 配置|null}，PUT 保存配置，
  // sync 触发 vmrun 清单同步（出错时后端返回中文 error 字段）。
  remotes: () => request("/api/remotes"),
  saveRemote: (body) => request("/api/remotes", { method: "PUT", body }),
  syncRemote: () => request("/api/remotes/sync", { method: "POST" }),
  // 轻量刷新：只触发后端对远程主机的探针（服务端自带 5 秒节流），不重传脚本。
  refreshRemote: () => request("/api/remotes/refresh", { method: "POST" }),
  // 远程主机准备信息：本机公钥、待上传脚本清单与准备步骤。
  remoteSetupInfo: () => request("/api/remotes/setup-info"),
  // 新增/删除磁盘与额外网卡（均返回更新后的 VMView）。
  addDisk: (id, body) =>
    request(`/api/vms/${encodeURIComponent(id)}/disks`, { method: "POST", body }),
  addNetwork: (id, body) =>
    request(`/api/vms/${encodeURIComponent(id)}/networks`, { method: "POST", body }),
  removeNetwork: (id, index) =>
    request(`/api/vms/${encodeURIComponent(id)}/networks/${index}`, { method: "DELETE" }),
  // 全局设置：GET 返回 {ssh_hosts:[{id,ip,port,user,auth,password_set,private_key_set,passphrase_set}]}，
  // 凭据永不回显；PUT 全量替换 ssh_hosts，凭据字段缺省=保留、空串=清除、非空=设置。
  getSettings: () => request("/api/settings"),
  saveSettings: (sshHosts) =>
    request("/api/settings", { method: "PUT", body: { ssh_hosts: sshHosts } }),
  // 测试客户机 SSH 连接：已保存条目传 {host_id}，未保存新行传临时字段
  // {ip,port,user,auth,password?,private_key?,passphrase?}，返回 {ok,message}（中文）。
  sshTest: (body) => request("/api/settings/ssh-test", { method: "POST", body }),
  // 修改登录密码：先验旧密码，旧密码错误时后端返回 401（中文 error）。
  changePassword: (body) => request("/api/auth/password", { method: "POST", body }),
  // 服务器只读信息：版本/平台/目录/QEMU/监听地址/运行时长。
  serverInfo: () => request("/api/server-info"),
};
