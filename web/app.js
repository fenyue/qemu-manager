import { api, ApiError } from "./api.js";
import {
  el,
  statusMeta,
  stateSupports,
  formatBytes,
  formatUptime,
  shortID,
  toast,
  clear,
  openDialog,
  closeDialog,
} from "./ui.js";
import { initChart, pushSample, seriesSummary } from "./chart.js";

const $ = (id) => document.getElementById(id);

// 端口段只在这里定义一次：设置弹窗下拉、新建下拉与连接地址行内编辑共用。
const PORT_RANGES = {
  vnc: [5910, 5999],
  ssh: [2200, 2299],
};

const state = {
  vms: [],
  counts: { total: 0, running: 0, blocked: 0 },
  selectedId: null,
  search: "",
  listLoading: false,
  connOk: true,
  busy: new Set(),
  // 已保存但还没被新 QEMU 进程采用的端口：vmID -> Set("ssh"|"vnc")。启动或
  // 重启成功后清除，卡片里的红字提示随之消失。
  portRestart: new Map(),
  logOpen: false,
  logLines: [],
  logLoading: false,
  logTimer: null,
  listTimer: null,
  importCandidates: [],
  importSelected: new Set(),
  settingsDraft: null,
  settingsSaving: false,
  // 设置弹窗打开时的表单快照：提交时与之比对，只把真正变化的字段发出去。
  settingsInitial: null,
  deleteDraft: null,
  unblockDraft: null,
  // Clipboard status is keyed by (vm id, run state) and fetched only when the
  // selection or that state changes, never on the 2 s list poll.
  clipboardKey: "",
  clipboardLoadingKey: "",
  clipboardInfo: null,
  clipboardRequestId: 0,
  // Whether this browser reached the server as loopback. The toolbar delete
  // button is only rendered when true; deletes still need the local token.
  localAccess: false,
  system: null,
  theme: "system",
  isos: [],
  profiles: [],
};

const refs = {
  conn: $("conn-status"),
  theme: $("theme-toggle"),
  search: $("search"),
  list: $("vm-list"),
  listEmpty: $("list-empty"),
  counts: $("sidebar-counts"),
  btnCreate: $("btn-create"),
  btnImport: $("btn-import"),
  detailEmpty: $("detail-empty"),
  // 滚动容器是 <main class="detail">，不是里面的 #detail-content：2 秒轮询
  // 重绘卡片时必须保住它的 scrollTop。
  pane: document.querySelector("main.detail"),
  detail: $("detail-content"),
  name: $("vm-name"),
  subtitle: $("vm-subtitle"),
  status: $("vm-status"),
  statusText: $("vm-status-text"),
  warnings: $("vm-warnings"),
  overview: $("overview"),
  toolbar: document.querySelector(".toolbar"),
  logDialog: $("dlg-logs"),
  logContent: $("log-content"),
  logRaw: $("log-raw"),
  logRefresh: $("log-refresh"),
  logClose: $("log-close"),
  createDialog: $("dlg-create"),
  createForm: $("form-create"),
  createFree: $("create-free"),
  createISO: $("create-iso"),
  createProfile: $("create-profile"),
  createProfileHint: $("create-profile-hint"),
  createISORoot: $("create-iso-root"),
  createDiskBus: $("create-disk-bus"),
  createNetwork: $("create-network"),
  createSSHPort: $("create-ssh-port"),
  createLAN: $("create-lan"),
  createISOScan: $("btn-iso-scan"),
  importDialog: $("dlg-import"),
  importRoot: $("import-root"),
  importScan: $("btn-scan"),
  importSummary: $("import-summary"),
  importWarnings: $("import-warnings"),
  importCandidates: $("import-candidates"),
  importResult: $("import-result"),
  importSelected: $("btn-import-selected"),
  settingsDialog: $("dlg-settings"),
  settingsForm: $("form-settings"),
  settingsTitle: $("settings-title"),
  settingsDisks: $("settings-disks"),
  settingsCD: $("settings-cd"),
  settingsWarnings: $("settings-warnings"),
  resetDefaults: $("btn-reset-defaults"),
  deleteDialog: $("dlg-delete"),
  deleteInfo: $("delete-info"),
  deleteNote: $("delete-note"),
  deleteDisksWrap: $("delete-disks-wrap"),
  deletePaths: $("delete-paths"),
  deleteDisks: $("delete-disks"),
  deleteConfirmWrap: $("delete-confirm-wrap"),
  deleteConfirm: $("delete-confirm"),
  deleteToken: $("delete-local-token"),
  deleteRemember: $("delete-remember-token"),
  deleteButton: $("btn-delete-confirm"),
  unblockDialog: $("dlg-unblock"),
  unblockInfo: $("unblock-info"),
  unblockReasons: $("unblock-reasons"),
  unblockButton: $("btn-unblock-confirm"),
  clipboardDialog: $("dlg-clipboard"),
  clipboardStatus: $("clipboard-status"),
  clipboardCommands: $("clipboard-commands"),
  clipboardConsole: $("btn-clipboard-console"),
  bootWrap: $("settings-boot-wrap"),
  bootMode: $("settings-boot-mode"),
};

function currentVM() {
  return state.vms.find((vm) => vm.id === state.selectedId) ?? null;
}

// 端口冲突的错误里 owner 是虚拟机 ID；界面上换成虚拟机名称，看不懂 ID 的
// 用户也能知道该改哪一台。找不到（例如刚被删除）才保留原文。
function friendlyErrorMessage(err) {
  let message = err?.message ?? String(err);
  const owner = err?.details?.owner;
  if (err?.code === "port_in_use" && owner) {
    const vm = state.vms.find((item) => item.id === owner);
    if (vm) {
      message = message
        .split(`已被 VM ${owner} 占用`)
        .join(`被虚拟机「${vm.name}」占用`);
      if (message.includes(owner)) {
        message = message.split(`VM ${owner}`).join(`虚拟机「${vm.name}」`);
      }
    }
  }
  // 后端的小写类型名在界面里统一成大写缩写。
  return message.replace(/^vnc /, "VNC ").replace(/^ssh /, "SSH ");
}

function showError(err) {
  if (err instanceof ApiError) toast(friendlyErrorMessage(err), "error", err.code);
  else toast(String(err?.message ?? err), "error");
}

function setConn(ok) {
  if (state.connOk === ok) return;
  state.connOk = ok;
  refs.conn.textContent = ok ? "已连接" : "连接断开";
  refs.conn.className = `conn ${ok ? "ok" : "bad"}`;
  if (!ok) toast("与本地服务连接断开，正在重试…", "error");
  else toast("已恢复连接", "success");
}

/* ------------------------------- theme -------------------------------- */

const THEMES = ["system", "light", "dark"];
const THEME_LABEL = { system: "跟随系统", light: "浅色", dark: "深色" };

function applyTheme(theme) {
  state.theme = THEMES.includes(theme) ? theme : "system";
  if (state.theme === "system") document.documentElement.removeAttribute("data-theme");
  else document.documentElement.setAttribute("data-theme", state.theme);
  localStorage.setItem("qm-theme", state.theme);
  refs.theme.title = `主题：${THEME_LABEL[state.theme]}`;
  refs.theme.setAttribute("aria-label", `切换主题（当前${THEME_LABEL[state.theme]}）`);
}

function cycleTheme() {
  const idx = THEMES.indexOf(state.theme);
  applyTheme(THEMES[(idx + 1) % THEMES.length]);
}

/* ----------------------------- VM list -------------------------------- */

function filteredVMs() {
  const q = state.search.trim().toLowerCase();
  if (!q) return state.vms;
  return state.vms.filter(
    (vm) => vm.name.toLowerCase().includes(q) || vm.id.toLowerCase().includes(q),
  );
}

function createListItem(vm) {
  const li = el("li", "vm-item");
  li.tabIndex = 0;
  li.setAttribute("role", "option");
  li.dataset.id = vm.id;
  li.appendChild(el("span", "status-dot"));
  const body = el("div", "vm-body");
  const line = el("div", "vm-line");
  line.appendChild(el("span", "vm-name"));
  line.appendChild(el("span", "vm-flags"));
  body.appendChild(line);
  body.appendChild(el("div", "vm-meta"));
  body.appendChild(el("div", "vm-ip"));
  li.appendChild(body);
  li.addEventListener("click", () => selectVM(vm.id));
  li.addEventListener("keydown", (event) => {
    if (event.key === "Enter" || event.key === " ") {
      event.preventDefault();
      selectVM(vm.id);
    }
  });
  return li;
}

function connectionBadge(vm) {
  const conns = vm.connections;
  if (!conns) return null;
  // External VMs and adopted QEMU processes have no QMP channel, so the
  // remote-desktop side is unknowable. The manager's own browser consoles are
  // still counted exactly; show that known part instead of a blanket "unknown".
  const live = vm.state === "running" || vm.state === "external";
  if (live && !conns.known) {
    const novnc = conns.novnc || 0;
    if (novnc > 0) {
      return { text: `网页控制台 ${novnc} 人 · 远程桌面连接数未知`, kind: "connected" };
    }
    // 没有任何可确定的信息时不挂常驻的「未知」徽标：它既不是 0 人，也不
    // 值得在每台被接管的虚拟机上一直占一行。详情页的通道说明负责解释原因。
    return null;
  }
  const total = (conns.novnc || 0) + (conns.vnc || 0);
  if (total <= 0) return null;
  return { text: `${total} 人连接（网页 ${conns.novnc} · 远程桌面 ${conns.vnc}）`, kind: "connected" };
}

function listBadges(vm) {
  const badges = [];
  if (vm.state === "external") badges.push({ text: "外部占用", kind: "" });
  const connection = connectionBadge(vm);
  if (connection) badges.push(connection);
  return badges;
}

// 列表页 IP 列：ok 或 user_net 态取第一个客户机 IP（完整列表在详情网络卡）；
// 读不到时直接隐藏这行，而不是给 11 台机器各挂一个「IP —」制造噪音。缺 IP
// 的原因由详情网络卡按 ip_state 说明。
function listIpText(vm) {
  const ips = vm.network?.guest_ips ?? [];
  if ((vm.network?.ip_state === "ok" || vm.network?.ip_state === "user_net") && ips.length) {
    return `IP ${ips[0]}`;
  }
  return "";
}

function updateListItem(li, vm) {
  const meta = statusMeta(vm);
  li.classList.toggle("selected", vm.id === state.selectedId);
  li.setAttribute("aria-selected", vm.id === state.selectedId ? "true" : "false");
  li.querySelector(".status-dot").className = `status-dot ${meta.dot}`;
  li.querySelector(".vm-name").textContent = vm.name;
  const flags = li.querySelector(".vm-flags");
  clear(flags);
  const badges = listBadges(vm);
  for (const badge of badges) {
    flags.appendChild(el("span", badge.kind ? `vm-flag ${badge.kind}` : "vm-flag", badge.text));
  }
  flags.hidden = badges.length === 0;
  li.querySelector(".vm-meta").textContent =
    `${vm.memory_mb} MiB · ${vm.cpus} vCPU · ${shortID(vm.id)}`;
  const ipText = listIpText(vm);
  const ipEl = li.querySelector(".vm-ip");
  ipEl.textContent = ipText;
  ipEl.hidden = !ipText;
}

function renderList() {
  const visible = filteredVMs();
  const existing = new Map();
  for (const li of Array.from(refs.list.children)) existing.set(li.dataset.id, li);
  const frag = document.createDocumentFragment();
  for (const vm of visible) {
    let li = existing.get(vm.id);
    if (!li) li = createListItem(vm);
    updateListItem(li, vm);
    existing.delete(vm.id);
    frag.appendChild(li);
  }
  for (const stale of existing.values()) stale.remove();
  refs.list.appendChild(frag);
  refs.listEmpty.hidden = state.vms.length > 0;
  refs.listEmpty.textContent = state.vms.length > 0 ? "没有匹配的虚拟机" : "暂无虚拟机";
  refs.counts.textContent =
    `${state.counts.total ?? state.vms.length} 台 · 运行 ${state.counts.running ?? 0} · 禁用 ${state.counts.blocked ?? 0}`;
}

function selectVM(id) {
  if (state.selectedId === id) return;
  state.selectedId = id;
  closeLogs();
  renderList();
  renderDetail();
}

/* ----------------------------- detail --------------------------------- */

// 定义列表行：标签灰、值深色；mono 用于 ID/MAC/IP 等标识符，title 承载
// 被截断信息的全文（磁盘路径）。
function kvRows(card, rows) {
  const list = el("div", "kv");
  for (const row of rows) {
    const rowEl = el("div", "kv-row");
    rowEl.appendChild(el("span", "kv-label", row.label));
    const value = el("span", row.mono ? "kv-value mono" : "kv-value", row.value);
    if (row.title) value.title = row.title;
    rowEl.appendChild(value);
    list.appendChild(rowEl);
  }
  card.appendChild(list);
  return list;
}

function totalDiskBytes(vm) {
  return (vm.disks ?? []).reduce((sum, disk) => sum + (disk.virtual_size_bytes || 0), 0);
}

// 客户机 IP 按后端 ip_state 逐态给文案（ok / unavailable / no_channel /
// channel_down / user_net / probing / unknown）。unknown 在运行中只表示「还没
// 读到」，不能说成没有 IP；user_net 表示地址来自 QEMU 用户网络侧探测而非客户机
// 自报；ok 且有列表时由 renderNetworkCard 画成等宽 IP 值，这里返回空串。
function guestIpLine(vm) {
  const network = vm.network;
  if (!network) return "";
  const ips = network.guest_ips ?? [];
  switch (network.ip_state) {
    case "ok":
      return ips.length ? "" : "客户机未报告有效 IP";
    case "unavailable":
      return "未运行 qemu-guest-agent，读不到 IP";
    case "no_channel":
      return "虚拟机启动时未启用客户机代理通道，重启虚拟机后可读取";
    case "channel_down":
      // 端点存在但连不上：可能是客户机没装 agent，也可能是套接字侧失效。
      // 两种都不该断言死因，给一个可执行的下一步。
      return "读不到（客户机未运行 qemu-guest-agent 或代理通道已断开），重启虚拟机后可重试";
    case "user_net":
      return ips.length ? "" : "QEMU 网络侧没有给出可用的客户机地址";
    case "probing":
      return "正在探测客户机 IP…（虚拟机启动后需要一点时间）";
    case "unknown":
    default:
      // 停止/外部占用时后端不下发 ip_state（omitempty），也归入 unknown。
      return vm.state === "running" ? "正在读取…" : "虚拟机未运行";
  }
}

// 网络与访问卡：模式、IP、MAC、转发、局域网访问、连接地址与端口编辑收进
// 同一张卡（第二排占一半）。user 模式的 NAT 说明压到卡底，端口改动未生效
// 时在连接行下方显示红字，启动/重启成功后消失。
function renderNetworkCard(vm) {
  const card = el("div", "card card-network conn-card");
  card.dataset.vmId = vm.id;
  card.appendChild(el("div", "card-label", "网络与访问"));
  const net = vm.network;
  if (!net) {
    kvRows(card, [{ label: "模式", value: "未配置" }]);
    appendOverview(card);
    return;
  }
  const bridged = net.mode === "bridged";
  const ssh = (net.hostfwd ?? []).find((fwd) => fwd.guest_port === 22);
  const ips = net.ip_state === "ok" || net.ip_state === "user_net" ? net.guest_ips ?? [] : [];
  const sshHost = bridged ? ips[0] || "" : net.ssh_host || "127.0.0.1";
  const lanAllowed = net.lan_access !== false;
  const sshValue = bridged
    ? ips.length
      ? `${ips[0]}:22`
      : "等待客户机 IP"
    : ssh
      ? `${sshHost}:${ssh.host_port} → 22`
      : "未启用";
  kvRows(card, [
    {
      label: "模式",
      value: bridged
        ? `桥接 (${net.bridge || "en0"})`
        : net.mode === "user"
          ? "user (NAT)"
          : net.mode || "—",
    },
    ips.length
      ? { label: "客户机 IP", value: ips.join(" · "), mono: true }
      : { label: "客户机 IP", value: guestIpLine(vm) || "—" },
    { label: "MAC", value: net.mac || "—", mono: true },
    {
      label: "SSH 转发",
      value: sshValue,
      mono: Boolean(ssh) || bridged,
    },
    {
      label: "局域网访问",
      value: lanAllowed ? `已允许${vm.lan_ip ? ` · 本机 ${vm.lan_ip}` : ""}` : "仅回环",
    },
  ]);
  const sshAddr = bridged ? (ips.length ? `${ips[0]}:22` : "") : ssh?.host_port ? `${sshHost}:${ssh.host_port}` : "";
  card.appendChild(
    connectionRow(
      vm,
      "ssh",
      "SSH",
      sshAddr,
      bridged ? "等待客户机上报 IP" : "未启用；输入端口可启用",
    ),
  );
  const vncHost = vm.display?.bind_host || "127.0.0.1";
  const vncAddr = vm.display?.vnc_port ? `${vncHost}:${vm.display.vnc_port}` : "";
  card.appendChild(connectionRow(vm, "vnc", "VNC", vncAddr, "未分配"));
  card.appendChild(
    el("div", "card-detail", "改端口：只改冒号后的数字；留空或 0 表示自动分配，下次启动生效。"),
  );
  const pending = state.portRestart.get(vm.id);
  if (pending?.size) {
    const names = [];
    if (pending.has("ssh")) names.push("SSH");
    if (pending.has("vnc")) names.push("VNC");
    card.appendChild(
      el("div", "conn-warn", `${names.join("、")} 端口已改，重启虚拟机后生效`),
    );
  }
  if (net.ip_state === "user_net") {
    card.appendChild(
      el("div", "card-detail", "IP 由 QEMU 用户网络探测得到，不是客户机代理上报的"),
    );
  }
  if (net.mode === "user") {
    card.appendChild(
      el(
        "div",
        "card-detail",
        "网络模式：QEMU 内网（NAT），局域网无法直连客户机，请使用连接地址中的转发端口",
      ),
    );
  }
  if (bridged) {
    card.appendChild(
      el(
        "div",
        "card-detail",
        "网络模式：桥接，客户机直接获取局域网 IP；需要 socket_vmnet bridged 服务",
      ),
    );
  }
  appendOverview(card);
}

async function copyToClipboard(text, button) {
  let ok = false;
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      ok = true;
    }
  } catch {
    ok = false;
  }
  if (!ok) {
    try {
      const helper = document.createElement("textarea");
      helper.value = text;
      helper.setAttribute("readonly", "");
      helper.className = "copy-helper";
      document.body.appendChild(helper);
      helper.select();
      ok = document.execCommand("copy");
      helper.remove();
    } catch {
      ok = false;
    }
  }
  if (ok) {
    toast(`已复制：${text}`, "success");
    if (button) {
      button.textContent = "已复制";
      setTimeout(() => {
        button.textContent = "复制";
      }, 1200);
    }
  } else {
    toast("复制失败，请手动选择地址", "error");
  }
}

function parsePortInput(raw, start, end) {
  const text = String(raw ?? "").trim();
  if (!text) return { port: 0 };
  // 主机部分保持原样：只取最后一个冒号后的端口；也允许直接输入纯端口。
  const colon = text.lastIndexOf(":");
  const portText = colon >= 0 ? text.slice(colon + 1) : text;
  const port = Number(portText);
  if (!Number.isInteger(port) || port < 0 || (port !== 0 && (port < start || port > end))) {
    return { error: `端口必须是 0（自动）或 ${start}-${end}` };
  }
  return { port };
}

function currentPortState(vm, kind) {
  if (kind === "vnc") {
    return {
      port: vm.display?.vnc_port ?? 0,
      auto: vm.display?.vnc_port_auto !== false,
    };
  }
  const ssh = (vm.network?.hostfwd ?? []).find((fwd) => fwd.guest_port === 22);
  return {
    port: ssh?.host_port ?? 0,
    auto: vm.network?.ssh_port_auto !== false,
  };
}

async function saveConnectionPort(vm, kind, input, errorEl, button) {
  // 卡片在编辑期间不重建，闭包里的 vm 会过期；按 id 取最新一份再比较当前端口。
  vm = state.vms.find((candidate) => candidate.id === vm.id) ?? vm;
  const [start, end] = kind === "vnc" ? PORT_RANGES.vnc : PORT_RANGES.ssh;
  const parsed = parsePortInput(input.value, start, end);
  errorEl.hidden = true;
  errorEl.textContent = "";
  if (parsed.error) {
    errorEl.textContent = parsed.error;
    errorEl.hidden = false;
    input.focus();
    return;
  }
  const current = currentPortState(vm, kind);
  // 自动模式下原样保存当前端口不算“手动改”，否则一次无改动保存会把端口钉死。
  if (current.auto && parsed.port === current.port) {
    markConnectionSaved(input);
    toast("端口未修改（保持自动分配）", "info");
    await refreshVMs(true);
    return;
  }
  button.disabled = true;
  input.closest(".conn-card").dataset.saving = "1";
  try {
    // 自动模式下输入 0 或留空 → 继续自动；输入其他端口 → 手动钉死。
    const patch = kind === "vnc" ? { vnc_port: parsed.port } : { ssh_host_port: parsed.port };
    await api.patchVM(vm.id, patch);
    // 端口改动要被新起的 QEMU 进程采用：记下来，卡片里显示红字，启动/重启
    // 成功后清除。
    if (parsed.port !== current.port) {
      let kinds = state.portRestart.get(vm.id);
      if (!kinds) {
        kinds = new Set();
        state.portRestart.set(vm.id, kinds);
      }
      kinds.add(kind);
    }
    markConnectionSaved(input);
    // 先把“保存中”与焦点清掉，让本次刷新真正重建卡片；否则保活逻辑会留着
    // 旧卡片，红字提示要等到下一次刷新才出现。
    delete input.closest(".conn-card").dataset.saving;
    input.blur();
    toast(parsed.port === 0 ? "已改为自动分配端口，下次启动生效" : "端口已保存，重启虚拟机后生效", "success");
    await refreshVMs(true);
  } catch (err) {
    errorEl.textContent = friendlyErrorMessage(err);
    errorEl.hidden = false;
  } finally {
    button.disabled = false;
    delete input.closest(".conn-card").dataset.saving;
  }
}

// markConnectionSaved clears the edited state so the next refresh may rebuild
// the connection card with the server's values.
function markConnectionSaved(input) {
  input.dataset.initial = input.value;
  delete input.dataset.dirty;
}

function connectionRow(vm, kind, label, value, placeholder) {
  const [start, end] = kind === "vnc" ? PORT_RANGES.vnc : PORT_RANGES.ssh;
  const item = el("div", "conn-item");
  const row = el("div", "conn-row");
  row.appendChild(el("span", "conn-label", label));
  const input = document.createElement("input");
  input.type = "text";
  input.className = "conn-value";
  input.value = value || "";
  input.placeholder = placeholder;
  input.spellcheck = false;
  // 记住初始值：内容改过或光标在框里时，2 秒轮询刷新不重建这张卡片，
  // 否则输入框会被换掉、焦点丢失。
  input.dataset.initial = input.value;
  input.addEventListener("input", () => {
    input.dataset.dirty = input.value === input.dataset.initial ? "" : "1";
  });
  input.title = `主机保持不变，只改冒号后的端口；留空或输入 0 改为自动分配（${start}-${end}）`;
  row.appendChild(input);
  const save = document.createElement("button");
  save.type = "button";
  save.className = "subtle";
  save.textContent = "保存";
  const error = el("div", "conn-error");
  error.hidden = true;
  save.addEventListener("click", () => saveConnectionPort(vm, kind, input, error, save));
  input.addEventListener("keydown", (event) => {
    if (event.key === "Enter") {
      event.preventDefault();
      save.click();
    } else if (event.key === "Escape") {
      // 放弃编辑：恢复原值并让下一次刷新按服务器数据重建这张卡片。
      event.preventDefault();
      input.value = input.dataset.initial;
      delete input.dataset.dirty;
      input.blur();
      refreshVMs(true);
    }
  });
  row.appendChild(save);
  const copy = document.createElement("button");
  copy.type = "button";
  copy.className = "subtle";
  copy.textContent = "复制";
  copy.disabled = !value;
  copy.addEventListener("click", () => copyToClipboard(input.value, copy));
  row.appendChild(copy);
  item.appendChild(row);
  item.appendChild(error);
  return item;
}

// connectionCardBusy reports whether the user is mid-edit in the combined
// network card (which carries the connection inputs); such a card must survive
// periodic re-renders untouched.
function connectionCardBusy(card) {
  if (!card) return false;
  if (card.dataset.saving === "1") return true;
  const active = document.activeElement;
  if (active && active.tagName === "INPUT" && card.contains(active)) return true;
  return Array.from(card.querySelectorAll("input.conn-value")).some(
    (input) => input.dataset.dirty === "1",
  );
}

// overviewKeep is the combined network card being edited during a renderOverview
// pass. It must never leave the document: removing a focused element hands
// focus to <body> and re-inserting it does not bring focus back.
let overviewKeep = null;
// 保活的网络卡排在最后；overviewTail 之后的卡目前不存在，保留该分组逻辑以
// 防以后再加排在它后面的卡片时打乱阅读顺序。
let overviewTail = false;
// 常规重绘先把所有卡片建在 DocumentFragment 里，最后一次性换进页面。
// 否则中途清空会让滚动容器的内容瞬间变矮，浏览器把 scrollTop 夹到新上限，
// 用户正往下翻时就会被拉回顶部。批次里图表的初始化要等换入后再做，避免
// 在半空的页面上强制布局。
let overviewBatch = null;
let overviewAfterMount = null;
// 上一次概览渲染的虚拟机；只有同一台虚拟机轮询时才恢复滚动位置，切换选择
// 应该回到顶部。
let overviewVMId = null;

// appendOverview adds a card to the overview; while staging a batch the card
// goes into the fragment and the page is not touched yet. During a kept-conn
// render, cards before the kept card go in front and the tail group after it.
function appendOverview(node) {
  if (overviewBatch) {
    overviewBatch.appendChild(node);
    return;
  }
  if (overviewKeep && overviewKeep.isConnected && !overviewTail) {
    refs.overview.insertBefore(node, overviewKeep);
  } else {
    refs.overview.appendChild(node);
  }
}

function renderOverview(vm) {
  const pane = refs.pane;
  const sameVM = overviewVMId === vm.id;
  const prevTop = sameVM && pane ? pane.scrollTop : 0;
  const editingConn = refs.overview.querySelector(".conn-card");
  const keepConn = editingConn?.dataset.vmId === vm.id && connectionCardBusy(editingConn);
  overviewKeep = keepConn ? editingConn : null;
  overviewTail = false;
  overviewAfterMount = null;
  if (keepConn) {
    for (const node of Array.from(refs.overview.children)) {
      if (node !== editingConn) node.remove();
    }
  } else {
    overviewBatch = document.createDocumentFragment();
  }
  try {
    // 第一排：资源 2/3 + 备注 1/3；第二排：硬件 1/2 + 网络（含连接地址）1/2。
    renderChartCard(vm);
    renderNotesCard(vm);
    renderHardwareCard(vm);
    // 编辑端口期间整张网络卡保活，不能重建。
    if (!keepConn) renderNetworkCard(vm);
    overviewTail = true;
  } finally {
    // 任何一张卡渲染抛错也要把批次状态收干净，否则后续重绘会一直往一个
    // 已经换入页面的 fragment 里追加（页面就不再更新）。
    if (overviewBatch) {
      const fragment = overviewBatch;
      overviewBatch = null;
      refs.overview.replaceChildren(fragment);
    }
    overviewKeep = null;
    overviewTail = false;
  }
  overviewVMId = vm.id;
  // 图表必须在卡片真正进入文档后初始化：canvas 需要量到真实宽高。
  if (overviewAfterMount) {
    const mount = overviewAfterMount;
    overviewAfterMount = null;
    mount();
  }
  // 同一台虚拟机轮询时回到原位置；切换选择则明确回到顶部，不依赖浏览器
  // 在内容重建时的滚动锚定。
  if (pane) pane.scrollTop = sameVM ? prevTop : 0;
}

// 硬件与系统卡：运行状态在页头；这里把规格、每块磁盘、显示设备与剪贴板
// 状态收进同一张定义列表，第二排占一半宽度。
function renderHardwareCard(vm) {
  const card = el("div", "card card-hardware");
  card.appendChild(el("div", "card-label", "硬件与系统"));
  const disks = vm.disks ?? [];
  const rows = [
    { label: "CPU", value: `${vm.cpus} vCPU` },
    { label: "内存", value: `${vm.memory_mb} MiB` },
    { label: "固件", value: firmwareLabel(vm) },
    { label: "容量", value: `${disks.length} 块 · ${formatBytes(totalDiskBytes(vm))}` },
  ];
  disks.forEach((disk, index) => {
    const kind = [disk.media, disk.format].filter(Boolean).join("/") || "—";
    const flags = [kind, disk.read_only ? "只读" : "", disk.missing ? "缺失" : ""].filter(
      Boolean,
    );
    rows.push({
      label: `磁盘 ${index + 1}`,
      value: `${diskBasename(disk.path)} · ${flags.join(" · ")}`,
      mono: true,
      title: disk.path || "",
    });
  });
  const display = vm.display ?? {};
  const vnc = display.vnc_port
    ? `${display.bind_host || "127.0.0.1"}:${display.vnc_port}`
    : "未分配";
  const resolution = `${display.xres || 0}×${display.yres || 0}${
    display.hardware ? ` · ${display.hardware}` : ""
  }`;
  rows.push(
    { label: "VNC 地址", value: vnc, mono: Boolean(display.vnc_port) },
    { label: "分辨率", value: resolution },
    { label: "输入", value: vm.input || "—" },
    { label: "音频", value: vm.audio ? "开启" : "关闭" },
  );
  kvRows(card, rows);
  card.appendChild(el("div", "card-detail", `文本剪贴板：${clipboardStatusText(vm)}`));
  appendOverview(card);
}

function diskBasename(path) {
  const text = String(path ?? "");
  const parts = text.split(/[\\/]/);
  return parts[parts.length - 1] || text;
}

// 备注卡：第一排固定占 1/3；没有备注时给空态与「编辑」，保持两格等高。
function renderNotesCard(vm) {
  const notes = vm.notes ?? [];
  const card = el("div", "card card-notes");
  const head = el("div", "card-head");
  head.appendChild(el("div", "card-label", "备注"));
  const edit = document.createElement("button");
  edit.type = "button";
  edit.className = "subtle";
  edit.textContent = "编辑";
  edit.addEventListener("click", () => {
    openSettings().then(() => $("settings-notes")?.focus());
  });
  head.appendChild(edit);
  card.appendChild(head);
  if (!notes.length) {
    card.appendChild(el("div", "card-detail", "暂无备注"));
  } else {
    for (const line of notes) card.appendChild(el("div", "notes-line", line));
  }
  appendOverview(card);
}

// 固件启动方式：后端枚举只有 uefi / kernel（store.Firmware）。kernel 是
// direct kernel boot，不是 BIOS，不能混写成 BIOS。
function firmwareLabel(vm) {
  if (vm.firmware === "uefi") return "UEFI";
  if (vm.firmware === "kernel") return "内核直启";
  return vm.firmware || "—";
}

// 卡② 资源占用：单张折线图卡片常驻（不随 VM 停止而消失）。图例 DOM 在
// canvas 之上，承载三条线的最新值与窗口峰值；canvas 内只画左右双轴刻度、
// 三条曲线与同一条时间轴。stats 缺失时 push null（断线语义），绝不拿上一帧
// 或 0 顶替。每次概览重绘（即 2 秒轮询路径）都用 seriesSummary 刷新图例
// 文本。缓冲只存在于 chart.js 的内存中，无任何持久化。
const CHART_SERIES = [
  { key: "cpu", name: "CPU", tone: "cpu" },
  { key: "read", name: "磁盘读", tone: "read" },
  { key: "write", name: "磁盘写", tone: "write" },
];

function chartLegend() {
  const legend = el("div", "chart-legend");
  const values = {};
  for (const series of CHART_SERIES) {
    const item = el("div", "chart-legend-item");
    item.appendChild(el("span", `chart-legend-dot ${series.tone}`));
    item.appendChild(el("span", "chart-legend-name", series.name));
    const latest = el("span", "chart-legend-value", "未知");
    const peak = el("span", "chart-legend-peak", "峰值 —");
    item.appendChild(latest);
    item.appendChild(peak);
    legend.appendChild(item);
    values[series.key] = { latest, peak };
  }
  return { node: legend, values };
}

function updateChartLegend(legend, vmId) {
  const summary = seriesSummary(vmId);
  for (const series of CHART_SERIES) {
    const ref = legend.values[series.key];
    const data = summary[series.key];
    ref.latest.textContent = data.latestText;
    ref.peak.textContent = data.peak === null ? "峰值 —" : `峰值 ${data.peakText}`;
  }
}

function renderChartCard(vm) {
  const card = el("div", "card chart-card");
  card.appendChild(el("div", "card-label", "资源占用"));
  const legend = chartLegend();
  card.appendChild(legend.node);
  const host = el("div", "chart-host");
  card.appendChild(host);
  card.appendChild(
    el("div", "chart-hint", "数据从左侧铺满后滚动，最多 5 分钟 · 每 2 秒采样"),
  );
  if (vm.state === "running" && vm.qmp_ok === false) {
    card.appendChild(
      el(
        "div",
        "chart-hint chart-warn",
        "磁盘读写要通过 QMP 管理通道读取；这台虚拟机在运行，但管理器连不上它的 QMP 通道，所以磁盘读写是未知。由管理器停止再启动一次这台虚拟机即可恢复。",
      ),
    );
  }
  appendOverview(card);
  // 批次重绘时卡片还没进文档，量不到宽高；等整体换入后再挂 canvas。
  const mount = () => {
    initChart(host, vm.id);
    const stats = vm.stats ?? null;
    if (stats) {
      pushSample(vm.id, {
        cpu: typeof stats.cpu_pct === "number" ? stats.cpu_pct : null,
        read: typeof stats.disk_read_bps === "number" ? stats.disk_read_bps : null,
        write: typeof stats.disk_write_bps === "number" ? stats.disk_write_bps : null,
        sampled_at: stats.sampled_at,
      });
    } else {
      // 整块 stats 缺失 = 本次采样未知，显式记一笔断线，避免折线跨缺口连起来。
      pushSample(vm.id, null);
    }
    updateChartLegend(legend, vm.id);
  };
  if (overviewBatch) overviewAfterMount = mount;
  else mount();
}

// 卡⑤ 显示与设备已并入「硬件与系统」卡（renderHardwareCard）。
function renderWarnings(vm) {
  clear(refs.warnings);
  const warnings = vm?.warnings ?? [];
  if (!warnings.length) {
    refs.warnings.hidden = true;
    return;
  }
  refs.warnings.hidden = false;
  for (const warning of warnings) {
    refs.warnings.appendChild(el("div", "warning-item", warning));
  }
}

// 页头工具栏：所有动作直接平铺，运行态/停止态用按钮的显隐与禁用表达。
function setToolbarState(vm) {
  const support = stateSupports(vm);
  const isBusy = vm && state.busy.has(vm.id);
  const allowed = {
    start: support.stopped && !vm?.blocked,
    unblock: support.stopped && !!vm?.blocked,
    stop: support.running || support.external,
    "force-stop": support.running || support.external,
    restart: support.running,
    display: support.running,
    console: support.running,
    clipboard: true,
    settings: support.stopped || support.external,
    logs: true,
    delete: support.stopped,
  };
  for (const button of refs.toolbar.querySelectorAll("button[data-action]")) {
    const action = button.dataset.action;
    // 主操作二选一：运行中只露「停止」，其余状态只露「启动」。
    if (action === "start") button.hidden = support.running;
    else if (action === "stop") button.hidden = !support.running;
    // Non-local visitors never see the delete button at all. Hiding it (rather
    // than only disabling it) keeps the 403 gate out of their way.
    if (action === "delete") button.hidden = !state.localAccess;
    // The unblock button only exists for VMs whose import flagged unsupported
    // devices; a running VM cannot be patched, so hide it there too.
    if (action === "unblock") button.hidden = !(vm?.blocked && support.stopped);
    button.disabled = isBusy || !allowed[action];
    if (action === "start" && vm?.blocked) button.title = "该虚拟机首版禁止启动";
    else if (isBusy) button.title = "操作进行中";
    else button.title = "";
  }
}

function renderDetail() {
  const vm = currentVM();
  if (!vm) {
    refs.detailEmpty.hidden = false;
    refs.detail.hidden = true;
    void refreshClipboardInfo(null);
    return;
  }
  refs.detailEmpty.hidden = true;
  refs.detail.hidden = false;
  const meta = statusMeta(vm);
  refs.name.textContent = vm.name;
  refs.status.className = `status-pill ${meta.dot}`;
  refs.statusText.textContent = meta.label;
  // 副标题只留短 ID、来源和运行时长，状态已由页头的胶囊承担。
  const sourceLabel =
    { utm: "UTM 导入", portable: "便携导入", new: "新建" }[vm.source] ?? vm.source;
  const runText =
    vm.state === "running"
      ? `运行 ${formatUptime(vm.uptime_s)}`
      : vm.state === "external"
        ? "外部占用"
        : "未运行";
  refs.subtitle.textContent = `${shortID(vm.id)} · ${sourceLabel} · ${runText}`;
  renderWarnings(vm);
  renderOverview(vm);
  setToolbarState(vm);
  // A cached key means this is a routine poll render and does not hit the API.
  void refreshClipboardInfo(vm);
}

/* ----------------------------- actions -------------------------------- */

async function refreshVMs(reportError = false) {
  if (state.listLoading) return;
  state.listLoading = true;
  try {
    const data = await api.listVMs();
    applyVMs(data);
    setConn(true);
  } catch (err) {
    setConn(false);
    if (reportError) showError(err);
  } finally {
    state.listLoading = false;
  }
}

function applyVMs(data) {
  state.vms = data.vms ?? [];
  state.counts = data.counts ?? { total: state.vms.length, running: 0, blocked: 0 };
  state.localAccess = data.local_access === true;
  // renderDetail returns early when nothing is selected, so hide the delete
  // button here as well to cover the empty-list case.
  const deleteButton = refs.toolbar.querySelector('button[data-action="delete"]');
  if (deleteButton) deleteButton.hidden = !state.localAccess;
  if (!state.selectedId || !state.vms.some((vm) => vm.id === state.selectedId)) {
    state.selectedId = state.vms.length ? state.vms[0].id : null;
    if (state.logOpen) closeLogs();
  }
  renderList();
  renderDetail();
}

// vmOwnsPort reports whether the VM's configured/running ports include port.
function vmOwnsPort(vm, port) {
  if ((vm.display?.vnc_port ?? 0) === port) return true;
  if ((vm.network?.hostfwd ?? []).some((fwd) => fwd.host_port === port)) return true;
  return (vm.serial ?? []).some((item) => item.port === port);
}

function announcePortChanges(result) {
  const current = currentVM();
  for (const change of result?.port_changes ?? []) {
    // 端口被另一台运行中的虚拟机占着时直接写它的名字；拿不到归属才退回
    // 进程信息，避免只给用户一个 PID。
    const owner = state.vms.find(
      (vm) =>
        vm.id !== current?.id &&
        vm.state === "running" &&
        vmOwnsPort(vm, change.old),
    );
    const holder = owner
      ? `虚拟机「${owner.name}」`
      : change.holder
        ? `其他程序（${change.holder}）`
        : "其他程序";
    toast(`端口 ${change.old} 被${holder}占用，已自动改用 ${change.new}`, "info");
  }
}

async function runAction(action) {
  const vm = currentVM();
  if (!vm || state.busy.has(vm.id)) return;
  if (vm.state === "external" && ["stop", "force-stop", "restart"].includes(action)) {
    toast("该虚拟机被外部进程占用，管理器无法停止它", "info");
    return;
  }
  if (action === "force-stop" && !globalThis.confirm(`确定强制停止「${vm.name}」？可能丢失客户机数据。`)) return;
  if (action === "restart" && !globalThis.confirm(`确定重启「${vm.name}」？`)) return;

  state.busy.add(vm.id);
  renderDetail();
  try {
    if (action === "start") {
      const result = await api.start(vm.id);
      state.portRestart.delete(vm.id);
      toast(`已启动并打开显示 ${vm.name}`, "success");
      announcePortChanges(result);
    } else if (action === "stop") {
      await api.stop(vm.id);
      toast(`已停止 ${vm.name}`, "success");
    } else if (action === "force-stop") {
      await api.forceStop(vm.id);
      toast(`已强制停止 ${vm.name}`, "success");
    } else if (action === "restart") {
      const result = await api.restart(vm.id);
      state.portRestart.delete(vm.id);
      toast(`已重启 ${vm.name}`, "success");
      announcePortChanges(result);
    } else if (action === "display") {
      const result = await api.display(vm.id);
      if (result?.focused) toast(`已切换到已有的 TigerVNC 窗口：${result.vnc_url ?? ""}`, "success");
      else if (result?.viewer === "tigervnc") toast(`已启动 TigerVNC：${result.vnc_url}`, "success");
      else toast(`已用系统默认 VNC 客户端打开：${result?.vnc_url ?? ""}`, "success");
    }
    await refreshVMs(true);
  } catch (err) {
    showError(err);
  } finally {
    state.busy.delete(vm.id);
    renderDetail();
  }
}

/* ------------------------------- logs --------------------------------- */

// 默认展示通俗版：QEMU 的原始日志只有启动命令行和一串信号信息，普通用户读
// 不懂。这里把启动块、停止信号翻成中文；需要排查时点「原始日志」看原文。
let logsRaw = false;

// shortLogTime turns RFC3339 into "12-13 14:12:38"; keeps the text on failure.
function shortLogTime(value) {
  const at = Date.parse(value);
  if (!Number.isFinite(at)) return value;
  const date = new Date(at);
  const pad = (part) => String(part).padStart(2, "0");
  return `${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(
    date.getHours(),
  )}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
}

// qemuSMPCount reads QEMU's -smp value ("2" or "1,sockets=1,cores=2,threads=1").
function qemuSMPCount(spec) {
  if (!spec) return 0;
  const parts = spec.split(",");
  if (parts.length === 1 && !parts[0].includes("=")) {
    return Number(parts[0]) || 0;
  }
  const nums = { cpus: 0, sockets: 1, cores: 1, threads: 1 };
  for (const part of parts) {
    const [key, value] = part.split("=");
    if (value === undefined) {
      if (/^\d+$/.test(key)) nums.cpus = Number(key);
      continue;
    }
    if (key in nums && Number(value) > 0) nums[key] = Number(value);
  }
  if (nums.cpus > 0) return nums.cpus;
  return nums.sockets * nums.cores * nums.threads;
}

function qemuArgValue(argv, flag) {
  const index = argv.indexOf(flag);
  return index >= 0 && index + 1 < argv.length ? argv[index + 1] : "";
}

// qemuCommandSummary turns the giant argv line into the few facts a user cares
// about. Returns "" when nothing recognizable was found.
function qemuCommandSummary(line) {
  const argv = line.trim().split(/\s+/);
  const facts = [];
  const cpus = qemuSMPCount(qemuArgValue(argv, "-smp"));
  if (cpus > 0) facts.push(`${cpus} 核 CPU`);
  const memory = qemuArgValue(argv, "-m");
  if (memory) {
    facts.push(/^\d+$/.test(memory) ? `内存 ${memory} MiB` : `内存 ${memory}`);
  }
  let disks = 0;
  for (let i = 0; i < argv.length; i += 1) {
    if (argv[i] !== "-drive") continue;
    const spec = argv[i + 1] ?? "";
    if (spec.includes("file=") && !spec.includes("if=pflash")) disks += 1;
  }
  if (disks > 0) facts.push(`${disks} 块磁盘`);
  const vnc = /^([^:]*):(\d+)/.exec(qemuArgValue(argv, "-vnc"));
  if (vnc) {
    const host = vnc[1] || "127.0.0.1";
    facts.push(`VNC ${host}:${5900 + Number(vnc[2])}`);
  }
  return facts.join(" · ");
}

function logSignalText(signal) {
  switch (signal) {
    case 15:
      return "【停止】虚拟机已停止（收到正常停止信号）";
    case 9:
      return "【停止】虚拟机被强制结束";
    case 2:
      return "【停止】虚拟机被中断";
    default:
      return `【停止】虚拟机进程退出（信号 ${signal}）`;
  }
}

// readableLogLines converts the raw qemu.log lines into a small timeline:
// start banner + human summary, stop signals, and labelled warnings/errors.
function readableLogLines(lines) {
  const out = [];
  for (const raw of lines) {
    const line = String(raw ?? "").trimEnd();
    if (!line.trim()) continue;
    const start = /^===\s*qemu-manager start (\S+)\s+vm=\S+\s*===$/.exec(line);
    if (start) {
      out.push(`【启动】${shortLogTime(start[1])}`);
      continue;
    }
    if (line.startsWith("/") && line.includes("qemu-system")) {
      const summary = qemuCommandSummary(line);
      out.push(
        summary ? `启动参数：${summary}` : "启动参数（原始命令见「原始日志」）",
      );
      continue;
    }
    const qemu = /^qemu-system-[\w-]+:\s*(.*)$/.exec(line);
    if (qemu) {
      const message = qemu[1];
      const signal = /^terminating on signal (\d+)/.exec(message);
      if (signal) {
        out.push(logSignalText(Number(signal[1])));
      } else if (/error|could not|failed|denied|invalid/i.test(message)) {
        out.push(`【错误】${message}`);
      } else {
        out.push(`【提示】${message}`);
      }
      continue;
    }
    out.push(line);
  }
  return out;
}

function syncLogRawButton() {
  if (!refs.logRaw) return;
  refs.logRaw.textContent = logsRaw ? "简明日志" : "原始日志";
  refs.logRaw.setAttribute("aria-pressed", logsRaw ? "true" : "false");
}

function renderLogs() {
  // 日志还在加载时不要用旧的缓存覆盖「加载中…」。
  if (state.logLoading && !state.logLines.length) return;
  const content = refs.logContent;
  const prevTop = content.scrollTop;
  const nearBottom = content.scrollHeight - prevTop - content.clientHeight < 24;
  const shown = logsRaw ? state.logLines : readableLogLines(state.logLines);
  content.textContent = shown.length ? shown.join("\n") : "（暂无 QEMU 日志）";
  // 整段替换会把 scrollTop 打回 0：停在底部就继续跟最新行，否则恢复用户
  // 原来的位置，避免每 2 秒刷新把向上翻看的人弹回顶部。
  content.scrollTop = nearBottom ? content.scrollHeight : prevTop;
}

async function fetchLogs() {
  const vm = currentVM();
  if (!vm || state.logLoading || !state.logOpen) return;
  state.logLoading = true;
  try {
    const data = await api.logs(vm.id, 200);
    state.logLines = data.lines ?? [];
    renderLogs();
  } catch (err) {
    showError(err);
  } finally {
    state.logLoading = false;
  }
}

function stopLogPolling() {
  if (state.logTimer) {
    clearInterval(state.logTimer);
    state.logTimer = null;
  }
}

function setLogsButton(open) {
  const button = refs.toolbar.querySelector('button[data-action="logs"]');
  if (!button) return;
  button.textContent = open ? "关闭日志" : "日志";
  button.setAttribute("aria-pressed", open ? "true" : "false");
}

// 日志用居中浮动窗口展示；Escape、关闭按钮或再次点工具栏按钮都会收起。窗
// 口关闭时统一在 close 事件里停轮询、恢复按钮文案。
function openLogs() {
  const vm = currentVM();
  if (!vm) return;
  state.logOpen = true;
  state.logLines = [];
  setLogsButton(true);
  syncLogRawButton();
  refs.logContent.textContent = "加载中…";
  if (!refs.logDialog.open) refs.logDialog.showModal();
  fetchLogs();
  stopLogPolling();
  state.logTimer = setInterval(() => {
    if (!document.hidden) fetchLogs();
  }, 2000);
}

function closeLogs() {
  state.logOpen = false;
  setLogsButton(false);
  stopLogPolling();
  if (refs.logDialog.open) refs.logDialog.close();
}

/* ----------------------------- settings ------------------------------- */

function option(value, label) {
  const node = document.createElement("option");
  node.value = value;
  node.textContent = label;
  return node;
}

function ensureSelectValue(select, value, label) {
  const text = String(value);
  if (![...select.options].some((opt) => opt.value === text)) {
    select.appendChild(option(text, label ?? text));
  }
  select.value = text;
}

// fillPortSelect keeps "自动分配" first and adds every port in the range.
function fillPortSelect(select, start, end, current, autoLabel) {
  clear(select);
  select.appendChild(option("0", autoLabel ?? "自动分配"));
  for (let port = start; port <= end; port += 1) {
    select.appendChild(option(String(port), String(port)));
  }
  if (current && (!Number(current) || Number(current) < start || Number(current) > end)) {
    select.appendChild(option(String(current), String(current)));
  }
  select.value = String(current || 0);
}

async function loadProfiles() {
  try {
    const data = await api.profiles();
    state.profiles = data.profiles ?? [];
  } catch {
    state.profiles = [];
  }
}

function applyProfileSelection() {
  const profile = state.profiles.find((item) => item.id === refs.createProfile.value);
  if (!profile) {
    refs.createProfileHint.textContent = "不选机型则创建通用 UEFI 虚拟机。";
    refs.createProfileHint.classList.remove("danger-text");
    return;
  }
  ensureSelectValue($("create-memory"), profile.memory_mb, `${profile.memory_mb / 1024} GiB`);
  ensureSelectValue($("create-cpus"), profile.cpus);
  ensureSelectValue($("create-disk"), profile.disk_gb, `${profile.disk_gb} GiB`);
  ensureSelectValue(refs.createDiskBus, profile.disk_bus);
  refs.createProfileHint.textContent = profile.available
    ? `${profile.description}（驱动已就绪）`
    : `${profile.description}（驱动缺失：${(profile.missing ?? []).join("、")}，请先运行 scripts/fetch-9000-drivers.sh）`;
  refs.createProfileHint.classList.toggle("danger-text", !profile.available);
}

function fillISOSelect(select, current, mode) {
  clear(select);
  if (mode === "settings") {
    select.appendChild(option("__keep__", "保持当前"));
    select.appendChild(option("__clear__", "不使用 CD/ISO"));
  } else {
    select.appendChild(option("", "不使用 ISO"));
  }
  for (const iso of state.isos) {
    select.appendChild(option(iso.path, `${iso.name}（${formatBytes(iso.size_bytes)}）`));
  }
  if (current && !state.isos.some((iso) => iso.path === current)) {
    select.appendChild(option(current, `当前：${current}`));
  }
  select.value = mode === "settings" ? "__keep__" : current || "";
}

async function loadISOs(root = "") {
  try {
    const data = await api.isos(root);
    state.isos = data.isos ?? [];
  } catch {
    state.isos = [];
  }
}

async function openCreate() {
  state.isos = [];
  state.profiles = [];
  refs.createFree.textContent = "读取中…";
  refs.createForm.reset();
  fillPortSelect($("create-vnc"), ...PORT_RANGES.vnc, 0);
  clear(refs.createISO);
  refs.createISO.appendChild(option("", "不使用 ISO"));
  clear(refs.createProfile);
  refs.createProfile.appendChild(option("", "通用 UEFI 虚拟机"));
  refs.createProfileHint.textContent = "不选机型则创建通用 UEFI 虚拟机。";
  refs.createProfileHint.classList.remove("danger-text");
  openDialog(refs.createDialog);
  const [, , systemResult] = await Promise.allSettled([
    loadProfiles(),
    loadISOs(),
    api.system(),
  ]);
  for (const profile of state.profiles) {
    refs.createProfile.appendChild(
      option(profile.id, `${profile.name}${profile.available ? "" : "（驱动缺失）"}`),
    );
  }
  fillISOSelect(refs.createISO, "", "create");
  if (systemResult.status === "fulfilled") {
    state.system = systemResult.value;
    const free = systemResult.value?.disk?.vms_free_bytes ?? 0;
    refs.createFree.textContent = formatBytes(free);
  } else {
    refs.createFree.textContent = "无法读取";
  }
}

async function scanCreateISOs() {
  const root = refs.createISORoot.value.trim();
  refs.createISOScan.disabled = true;
  try {
    await loadISOs(root);
    fillISOSelect(refs.createISO, refs.createISO.value, "create");
    toast(root ? `已扫描 ${root}` : "已扫描默认 ISO 目录", "success");
  } catch (err) {
    showError(err);
  } finally {
    refs.createISOScan.disabled = false;
  }
}

async function submitCreate(event) {
  event.preventDefault();
  const manualISO = $("create-iso-manual").value.trim();
  const profile = state.profiles.find((item) => item.id === refs.createProfile.value);
  const isoPath = manualISO || refs.createISO.value || "";
  if (profile?.requires_iso && !isoPath) {
    toast("该机型安装需要选择 ISO 镜像", "error");
    return;
  }
  const body = {
    name: $("create-name").value.trim(),
    memory_mb: Number($("create-memory").value) || 0,
    cpus: Number($("create-cpus").value) || 0,
    disk_gb: Number($("create-disk").value) || 0,
    disk_bus: refs.createDiskBus.value,
    iso_path: isoPath,
    uefi: true,
    network_mode: refs.createNetwork.value,
    ssh_forward: $("create-ssh").checked,
    ssh_port: Number(refs.createSSHPort.value) || 0,
    lan_access: refs.createLAN.checked,
    vnc_port: Number($("create-vnc").value) || 0,
    profile: refs.createProfile.value,
  };
  try {
    const vm = await api.createVM(body);
    toast(`已创建 ${vm.name}`, "success");
    closeDialog(refs.createDialog);
    state.selectedId = vm.id;
    await refreshVMs(true);
  } catch (err) {
    showError(err);
  }
}

function renderDiskList(vm) {
  clear(refs.settingsDisks);
  for (const disk of vm.disks ?? []) {
    const row = el("div", "disk-row");
    row.appendChild(el("div", "disk-path", disk.path));
    row.appendChild(
      el(
        "div",
        "disk-meta",
        `${disk.media}/${disk.format} · ${formatBytes(disk.virtual_size_bytes)} 虚拟 · ` +
          `${formatBytes(disk.actual_size_bytes)} 实际 · boot ${disk.boot_index}` +
          `${disk.read_only ? " · 只读" : ""}${disk.missing ? " · 缺失" : ""}`,
      ),
    );
    refs.settingsDisks.appendChild(row);
  }
}

async function openSettings() {
  const vm = currentVM();
  if (!vm) return;
  state.settingsDraft = vm;
  state.isos = [];
  await loadISOs();

  refs.settingsTitle.textContent = vm.name;
  $("settings-name").value = vm.name;
  ensureSelectValue($("settings-memory"), vm.memory_mb, `${Math.round(vm.memory_mb / 1024)} GiB`);
  ensureSelectValue($("settings-cpus"), vm.cpus);
  ensureSelectValue($("settings-cpu-model"), vm.cpu_model || "host");
  $("settings-accel").value = vm.accel || "hvf";
  $("settings-rtc").checked = Boolean(vm.rtc_local_time);
  ensureSelectValue(
    $("settings-resolution"),
    `${vm.display?.xres ?? 1280}x${vm.display?.yres ?? 800}`,
    `${vm.display?.xres ?? 1280} × ${vm.display?.yres ?? 800}`,
  );
  const vncPort = vm.display?.vnc_port ?? 0;
  const vncAuto = vm.display?.vnc_port_auto !== false;
  fillPortSelect(
    $("settings-vnc"),
    ...PORT_RANGES.vnc,
    vncAuto ? 0 : vncPort,
    vncAuto && vncPort ? `自动分配（当前 ${vncPort}）` : "自动分配",
  );
  $("settings-input").value = vm.input || "usb";
  $("settings-audio").checked = Boolean(vm.audio);
  $("settings-net-mode").value = vm.network?.mode === "bridged" ? "bridged" : "user";
  $("settings-net-mode").disabled = !vm.network;
  $("settings-net-original").value = vm.network?.original_mode || "—";
  $("settings-net-mac").value = vm.network?.mac || "";
  const bridged = vm.network?.mode === "bridged";
  const ssh = (vm.network?.hostfwd ?? []).find((fwd) => fwd.guest_port === 22);
  $("settings-ssh").checked = Boolean(ssh);
  $("settings-ssh").disabled = bridged || !vm.network;
  const sshPort = ssh?.host_port ?? 0;
  const sshAuto = vm.network?.ssh_port_auto !== false;
  fillPortSelect(
    $("settings-ssh-port"),
    ...PORT_RANGES.ssh,
    sshAuto ? 0 : sshPort,
    sshAuto && sshPort ? `自动分配（当前 ${sshPort}）` : "自动分配",
  );
  $("settings-ssh-port").disabled = bridged || !$("settings-ssh").checked;
  syncSettingsNetworkMode();
  $("settings-lan-access").checked = vm.network ? vm.network.lan_access !== false : true;
  $("settings-lan-access").disabled = !vm.network;
  $("settings-extra").value = (vm.extra_args ?? []).join("\n");
  $("settings-notes").value = (vm.notes ?? []).join("\n");
  refs.bootWrap.hidden = !vm.profile;
  refs.bootMode.value = (vm.disks ?? []).some((disk) => disk.media === "cdrom") ? "install" : "run";
  renderDiskList(vm);

  const currentCD = (vm.disks ?? []).find((disk) => disk.media === "cdrom")?.path || "";
  fillISOSelect(refs.settingsCD, currentCD, "settings");

  refs.resetDefaults.hidden = vm.source !== "utm";
  clear(refs.settingsWarnings);
  for (const warning of vm.warnings ?? []) {
    refs.settingsWarnings.appendChild(el("div", "warning-item", warning));
  }
  switchSettingsTab("basic");
  // 基线：表单全部填充完成后的快照；提交时与之比对生成差量 PATCH。
  state.settingsInitial = readSettingsForm(vm);
  openDialog(refs.settingsDialog);
}

function clipboardKey(vm) {
  return vm ? `${vm.id}|${vm.state}` : "";
}

function clipboardStatusText(vm) {
  const key = clipboardKey(vm);
  if (!key) return "状态未知";
  if (state.clipboardKey !== key) {
    return state.clipboardLoadingKey === key ? "正在查询…" : "状态未知";
  }
  switch (state.clipboardInfo?.status) {
    case "open":
      return "客户机已打开剪贴板端口（通常是代理程序在运行）；固件也可能打开该端口，能否真的复制粘贴请在控制台试一次";
    case "agent_missing":
      return "客户机没有运行剪贴板代理程序（安装并启动 spice-vdagent 后生效）";
    case "stopped":
      return "虚拟机未运行";
    case "unknown":
    default:
      return "状态未知：无法通过 QEMU 监控确认";
  }
}

// refreshClipboardInfo fetches the clipboard status only when the selection or
// the selected VM's run state changed; the (id, state) key makes repeated
// renders from the 2 s list poll a no-op.
async function refreshClipboardInfo(vm) {
  const key = clipboardKey(vm);
  if (!key) {
    state.clipboardKey = "";
    state.clipboardLoadingKey = "";
    state.clipboardInfo = null;
    state.clipboardRequestId += 1;
    return;
  }
  if (state.clipboardKey === key || state.clipboardLoadingKey === key) return;
  state.clipboardLoadingKey = key;
  const requestId = ++state.clipboardRequestId;
  try {
    const info = await api.clipboard(vm.id);
    if (requestId !== state.clipboardRequestId) return;
    state.clipboardKey = key;
    state.clipboardInfo = info;
  } catch {
    if (requestId !== state.clipboardRequestId) return;
    // A failed fetch is still resolved for this key; otherwise the poll would
    // retry it forever. The UI shows "状态未知".
    state.clipboardKey = key;
    state.clipboardInfo = null;
  } finally {
    if (requestId === state.clipboardRequestId) state.clipboardLoadingKey = "";
  }
  if (requestId !== state.clipboardRequestId) return;
  const current = currentVM();
  if (!current || current.id !== vm.id) return;
  renderOverview(current);
  if (refs.clipboardDialog.open) renderClipboardDialog(current);
}

function renderClipboardDialog(vm) {
  refs.clipboardStatus.textContent = `剪贴板状态：${clipboardStatusText(vm)}`;
  const info = state.clipboardKey === clipboardKey(vm) ? state.clipboardInfo : null;
  refs.clipboardCommands.textContent = (info?.commands ?? []).join("\n");
  refs.clipboardConsole.onclick = () => {
    globalThis.open(`/console/${encodeURIComponent(vm.id)}`, "_blank", "noopener");
  };
}

async function openClipboard() {
  const vm = currentVM();
  if (!vm) return;
  await refreshClipboardInfo(vm);
  renderClipboardDialog(vm);
  openDialog(refs.clipboardDialog);
}

function switchSettingsTab(name) {  for (const tab of document.querySelectorAll(".tabs .tab")) {
    tab.classList.toggle("active", tab.dataset.tab === name);
  }
  for (const panel of document.querySelectorAll(".tab-panel")) {
    panel.hidden = panel.dataset.panel !== name;
  }
}

// 桥接模式没有宿主机端口转发：SSH 直接访问客户机 IP:22，设置里禁用转发项。
function syncSettingsNetworkMode() {
  const noNet = $("settings-net-mode").disabled;
  const bridged = $("settings-net-mode").value === "bridged";
  $("settings-ssh").disabled = noNet || bridged;
  $("settings-ssh-port").disabled = noNet || bridged || !$("settings-ssh").checked;
}

// 读取设置弹窗表单的当前值。取值与基线比对共用这一份字段清单：数值字段
// 一律 Number 化（"4" 与 4 不会误判为变化），条件字段在不可用/未勾选时记
// null，保证 openSettings 存下的基线与提交时的取值形态完全同形可比。
function readSettingsForm(vm) {
  const [xres, yres] = String($("settings-resolution").value)
    .split("x")
    .map((value) => Number(value));
  const sshChecked = $("settings-ssh").checked;
  const cdValue = refs.settingsCD.value;
  return {
    name: $("settings-name").value.trim(),
    memory_mb: Number($("settings-memory").value),
    cpus: Number($("settings-cpus").value),
    cpu_model: $("settings-cpu-model").value.trim(),
    accel: $("settings-accel").value,
    vnc_port: Number($("settings-vnc").value),
    xres,
    yres,
    input: $("settings-input").value,
    audio: $("settings-audio").checked,
    ssh_forward: sshChecked,
    // 0 表示“改回自动分配”：后端清掉手动标记但保留当前端口号。
    ssh_host_port: sshChecked ? Number($("settings-ssh-port").value) : null,
    boot_mode: refs.bootWrap.hidden ? null : refs.bootMode.value,
    lan_access: vm.network ? $("settings-lan-access").checked : null,
    network_mode: vm.network ? $("settings-net-mode").value : null,
    // "__keep__" 是“不改 CD”的哨兵，不进入 PATCH。
    cd_iso: cdValue === "__clear__" || (cdValue && cdValue !== "__keep__") ? cdValue : "__keep__",
    extra_args: $("settings-extra")
      .value.split("\n")
      .map((line) => line.trim())
      .filter(Boolean),
    notes: $("settings-notes")
      .value.split("\n")
      .map((line) => line.trim())
      .filter(Boolean),
  };
}

// 数组字段（extra_args/notes）整体深比；其余字段用 Object.is 判同（数值已
// 在读取时统一 Number 化，字符串两侧同形）。Object.is 让 NaN 与 NaN 视为
// 相同：防未来下拉混入非数字 value 时 NaN !== NaN 恒真、破坏「没有改动」
// 的空差异短路。
function settingsValueChanged(a, b) {
  if (Array.isArray(a) || Array.isArray(b)) {
    return JSON.stringify(a) !== JSON.stringify(b);
  }
  return !Object.is(a, b);
}

async function submitSettings(event) {
  event.preventDefault();
  const vm = state.settingsDraft;
  if (!vm || state.settingsSaving) return;
  const initial = state.settingsInitial;
  if (!initial) return;

  const current = readSettingsForm(vm);
  // 备注前端先拦一道（≤20 行、每行 ≤200 字、合计 ≤2000 字），超限不发请求，
  // 与后端同规则；后端按 rune 计数，前端按码元计数对扩展区字符更严，方向
  // 安全。取消弹窗不经过这里，即不保存。
  if (current.notes.length > 20) {
    showError(new Error("备注最多 20 行"));
    return;
  }
  if (current.notes.some((line) => line.length > 200)) {
    showError(new Error("备注每行不能超过 200 字"));
    return;
  }
  if (current.notes.reduce((sum, line) => sum + line.length, 0) > 2000) {
    showError(new Error("备注合计不能超过 2000 字"));
    return;
  }

  // 差量 PATCH：只发与打开弹窗时基线不同的字段。这样运行中的虚拟机只改
  // 备注时 body 恰为 {"notes":[...]}，不会携带停机字段而被后端 409。
  const patch = {};
  for (const key of [
    "name",
    "memory_mb",
    "cpus",
    "cpu_model",
    "accel",
    "vnc_port",
    "xres",
    "yres",
    "input",
    "audio",
    "ssh_forward",
    "ssh_host_port",
    "boot_mode",
    "lan_access",
    "network_mode",
    "extra_args",
    "notes",
  ]) {
    if (settingsValueChanged(current[key], initial[key])) patch[key] = current[key];
  }
  if (initial.cd_iso !== current.cd_iso && current.cd_iso !== "__keep__") {
    patch.cd_iso = current.cd_iso === "__clear__" ? "" : current.cd_iso;
  }

  if (Object.keys(patch).length === 0) {
    toast("没有改动");
    closeDialog(refs.settingsDialog);
    state.settingsDraft = null;
    state.settingsInitial = null;
    return;
  }

  state.settingsSaving = true;
  try {
    await api.patchVM(vm.id, patch);
    // 备注即时生效，notes-only 的差量按实际生效时机提示，其余仍需下次启动。
    toast(
      "notes" in patch && Object.keys(patch).length === 1
        ? "备注已保存"
        : "设置已保存，下次启动生效",
      "success",
    );
    closeDialog(refs.settingsDialog);
    state.settingsDraft = null;
    state.settingsInitial = null;
    await refreshVMs(true);
  } catch (err) {
    showError(err);
  } finally {
    state.settingsSaving = false;
  }
}

async function resetUTMDefaults() {
  const vm = state.settingsDraft;
  if (!vm) return;
  if (!globalThis.confirm(`恢复「${vm.name}」的 UTM 原始设置？当前修改将被丢弃。`)) return;
  try {
    await api.patchVM(vm.id, { reset_utm_defaults: true });
    toast("已恢复 UTM 默认设置", "success");
    closeDialog(refs.settingsDialog);
    state.settingsDraft = null;
    state.settingsInitial = null;
    await refreshVMs(true);
  } catch (err) {
    showError(err);
  }
}

/* ------------------------------- import ------------------------------- */

async function openImport() {
  state.importCandidates = [];
  state.importSelected = new Set();
  clear(refs.importCandidates);
  refs.importWarnings.hidden = true;
  clear(refs.importWarnings);
  refs.importSummary.textContent = "";
  refs.importResult.hidden = true;
  clear(refs.importResult);
  const root = state.system?.paths?.utm_root;
  if (root) refs.importRoot.value = root;
  openDialog(refs.importDialog);
  await scanImport();
}

function importStatus(candidate) {
  if (candidate.error) return { label: "错误", cls: "bad" };
  if (candidate.already_imported) return { label: "已导入", cls: "muted" };
  if (candidate.duplicate_of) return { label: "重复", cls: "warn" };
  return { label: "可导入", cls: "ok" };
}

function renderImportTable() {
  clear(refs.importCandidates);
  for (const candidate of state.importCandidates) {
    const row = document.createElement("tr");
    const checkCell = document.createElement("td");
    const checkbox = document.createElement("input");
    checkbox.type = "checkbox";
    checkbox.disabled = Boolean(candidate.error || candidate.already_imported || candidate.duplicate_of);
    checkbox.checked = state.importSelected.has(candidate.path);
    checkbox.addEventListener("change", () => {
      if (checkbox.checked) state.importSelected.add(candidate.path);
      else state.importSelected.delete(candidate.path);
    });
    checkCell.appendChild(checkbox);
    row.appendChild(checkCell);
    row.appendChild(el("td", "", candidate.name || "—"));
    row.appendChild(el("td", "", candidate.kind === "portable" ? "便携" : "UTM"));
    const uuidCell = el("td", "mono", shortID(candidate.uuid));
    uuidCell.title = candidate.uuid || "";
    row.appendChild(uuidCell);
    row.appendChild(el("td", "", `${candidate.memory_mb} MiB`));
    row.appendChild(el("td", "", String(candidate.cpus)));
    row.appendChild(el("td", "", candidate.network_mode || "—"));
    row.appendChild(
      el("td", "", `${candidate.disk_count} 块 · ${formatBytes(candidate.disk_bytes)}`),
    );
    const status = importStatus(candidate);
    const statusCell = el("td");
    statusCell.appendChild(el("span", `tag ${status.cls}`, status.label));
    row.appendChild(statusCell);
    const note = [candidate.error, ...(candidate.warnings ?? [])].filter(Boolean).join("；");
    row.appendChild(el("td", "note-cell", note || "—"));
    refs.importCandidates.appendChild(row);
  }
}

async function scanImport() {
  refs.importScan.disabled = true;
  refs.importSummary.textContent = "扫描中…";
  refs.importWarnings.hidden = true;
  clear(refs.importWarnings);
  try {
    const data = await api.scan(refs.importRoot.value.trim());
    state.importCandidates = data.candidates ?? [];
    state.importSelected = new Set(
      state.importCandidates
        .filter((c) => !c.error && !c.already_imported && !c.duplicate_of)
        .map((c) => c.path),
    );
    const warnings = data.warnings ?? [];
    if (warnings.length) {
      refs.importWarnings.hidden = false;
      for (const warning of warnings) {
        refs.importWarnings.appendChild(el("div", "warn-text", warning));
      }
    }
    refs.importSummary.textContent =
      `扫描 ${data.scanned} 个目标，${data.unique} 个唯一，耗时 ${data.duration_ms} ms`;
    renderImportTable();
  } catch (err) {
    refs.importSummary.textContent = "扫描失败";
    showError(err);
  } finally {
    refs.importScan.disabled = false;
  }
}

function renderImportResult(result) {
  refs.importResult.hidden = false;
  clear(refs.importResult);
  const imported = result.imported ?? [];
  const skipped = result.skipped ?? [];
  const failed = result.failed ?? [];
  refs.importResult.appendChild(
    el("div", "import-summary", `成功 ${imported.length} · 跳过 ${skipped.length} · 失败 ${failed.length}`),
  );
  for (const vm of imported) refs.importResult.appendChild(el("div", "ok-text", `✓ ${vm.name}（${vm.id}）`));
  for (const item of skipped) {
    refs.importResult.appendChild(el("div", "warn-text", `跳过 ${item.path || item.uuid}：${item.reason}`));
  }
  for (const item of failed) {
    refs.importResult.appendChild(el("div", "bad-text", `失败 ${item.path || "—"}：${item.reason}`));
  }
}

async function submitImport() {
  const paths = Array.from(state.importSelected);
  if (!paths.length) {
    toast("请先选择要导入的虚拟机", "info");
    return;
  }
  refs.importSelected.disabled = true;
  try {
    const result = await api.importVMs(paths);
    renderImportResult(result);
    const imported = result.imported ?? [];
    if (imported.length) state.selectedId = imported[0].id;
    toast(`导入完成：成功 ${imported.length} 台`, "success");
    await refreshVMs(true);
  } catch (err) {
    showError(err);
  } finally {
    refs.importSelected.disabled = false;
  }
}

/* ------------------------------- delete ------------------------------- */

// The local management token is read from StateDir/local-token on the host
// (`qemu-manager local-token`). It is kept in localStorage only when the user
// asks to remember it; it never enters the URL or console output.
const LOCAL_TOKEN_KEY = "qm-local-token";

// deleteDiskTargets lists what "同时删除虚拟机磁盘" would remove for this VM:
// the whole UTM bundle directory (utm), the whole per-VM directory including
// efi_vars.fd (new), or the referenced disk files only (portable). Shown
// inside the dialog so the user sees the exact list before confirming an
// irreversible delete.
function deleteDiskTargets(vm) {
  const paths = [];
  if (vm.source === "utm" && vm.utm_path) {
    paths.push(`${vm.utm_path}（整个 UTM bundle 目录）`);
  }
  if (vm.source === "new") {
    // The backend removes the whole VM directory (disks and efi_vars.fd
    // together); its path is derived from any recorded disk path.
    const first = (vm.disks ?? []).find((disk) => disk.path);
    if (first) paths.push(`${parentDir(first.path)}（整个虚拟机目录）`);
    return paths;
  }
  for (const disk of vm.disks ?? []) {
    if (disk.path) paths.push(disk.path);
  }
  return paths;
}

// parentDir strips the last path segment; both separators are accepted since
// recorded paths may use Windows-style separators.
function parentDir(path) {
  const idx = Math.max(path.lastIndexOf("/"), path.lastIndexOf("\\"));
  return idx > 0 ? path.slice(0, idx) : path;
}

function fillDeletePaths(vm) {
  clear(refs.deletePaths);
  const paths = deleteDiskTargets(vm);
  if (!paths.length) {
    refs.deletePaths.appendChild(
      el("div", "muted", "没有记录在案的磁盘文件；勾选后仅移除管理器记录。"),
    );
    return;
  }
  refs.deletePaths.appendChild(el("div", "muted", "勾选后将删除以下内容："));
  for (const path of paths) {
    refs.deletePaths.appendChild(el("div", "delete-path muted", path));
  }
}

function openDelete() {
  const vm = currentVM();
  if (!vm) return;
  state.deleteDraft = vm;
  clear(refs.deleteInfo);
  refs.deleteInfo.appendChild(el("div", "delete-name", vm.name));
  refs.deleteInfo.appendChild(el("div", "muted", vm.id));
  refs.deleteInfo.appendChild(
    el(
      "div",
      "muted",
      `来源：${{ utm: "UTM 导入", portable: "便携目录导入", new: "管理器新建" }[vm.source] ?? vm.source}`,
    ),
  );
  refs.deleteNote.textContent =
    vm.source === "utm"
      ? "默认只移除管理器记录；勾选后删除整个 UTM bundle 目录（含其中的磁盘文件），不可恢复。"
      : vm.source === "portable"
        ? "默认只移除管理器记录；勾选后逐个删除引用的磁盘文件（目录保留），不可恢复。"
        : "默认只移除管理器记录；勾选后同时删除管理器创建的磁盘目录。";
  refs.deleteDisks.checked = false;
  refs.deleteConfirm.value = "";
  const saved = localStorage.getItem(LOCAL_TOKEN_KEY) ?? "";
  refs.deleteToken.value = saved;
  refs.deleteRemember.checked = saved !== "";
  // The disks checkbox applies to every source now; its effect differs
  // (bundle dir vs referenced files) and is spelled out in the path list.
  fillDeletePaths(vm);
  refs.deletePaths.hidden = true;
  refs.deleteConfirmWrap.hidden = true;
  refs.deleteButton.disabled = false;
  openDialog(refs.deleteDialog);
}

function updateDeleteState() {
  const vm = state.deleteDraft;
  if (!vm) return;
  const deleteDisks = refs.deleteDisks.checked;
  refs.deletePaths.hidden = !deleteDisks;
  refs.deleteConfirmWrap.hidden = !deleteDisks;
  refs.deleteButton.disabled = deleteDisks && refs.deleteConfirm.value !== vm.name;
}

async function submitDelete() {
  const vm = state.deleteDraft;
  if (!vm) return;
  const deleteDisks = refs.deleteDisks.checked;
  if (deleteDisks && refs.deleteConfirm.value !== vm.name) {
    toast("输入的虚拟机名称不匹配", "error");
    return;
  }
  const localToken = refs.deleteToken.value.trim();
  if (!localToken) {
    toast("请输入本机管理口令（在本机终端执行 qemu-manager local-token 获取）", "error");
    refs.deleteToken.focus();
    return;
  }
  refs.deleteButton.disabled = true;
  try {
    await api.deleteVM(vm.id, deleteDisks, localToken);
    if (refs.deleteRemember.checked) localStorage.setItem(LOCAL_TOKEN_KEY, localToken);
    else localStorage.removeItem(LOCAL_TOKEN_KEY);
    toast(`已删除 ${vm.name}`, "success");
    closeDialog(refs.deleteDialog);
    state.deleteDraft = null;
    if (state.selectedId === vm.id) state.selectedId = null;
    closeLogs();
    await refreshVMs(true);
  } catch (err) {
    // The backend distinguishes "not local" from "wrong token"; show its
    // message as-is and keep the dialog open so the user can retry.
    showError(err);
    refs.deleteButton.disabled = false;
    if (err instanceof ApiError && err.code === "delete_forbidden") refs.deleteToken.focus();
  }
}

/* ------------------------------ unblock ------------------------------- */

// openUnblock shows the one-way "allow start" confirmation for a VM whose
// import flagged unsupported devices (start_blocked). The dialog lists the
// recorded reasons so the user knows exactly what they are overriding.
function openUnblock() {
  const vm = currentVM();
  if (!vm?.blocked) return;
  state.unblockDraft = vm;
  clear(refs.unblockInfo);
  refs.unblockInfo.appendChild(el("div", "delete-name", vm.name));
  refs.unblockInfo.appendChild(el("div", "muted", vm.id));
  clear(refs.unblockReasons);
  const reasons = vm.blocked_reasons ?? [];
  if (reasons.length) {
    for (const reason of reasons) {
      refs.unblockReasons.appendChild(el("div", "delete-path muted", reason));
    }
  } else {
    refs.unblockReasons.appendChild(el("div", "muted", "导入记录未写明具体原因。"));
  }
  refs.unblockButton.disabled = false;
  openDialog(refs.unblockDialog);
}

async function submitUnblock() {
  const vm = state.unblockDraft;
  if (!vm) return;
  refs.unblockButton.disabled = true;
  try {
    await api.patchVM(vm.id, { clear_start_block: true });
    toast(`已解除「${vm.name}」的启动禁用`, "success");
    closeDialog(refs.unblockDialog);
    state.unblockDraft = null;
    // applyVMs re-renders the list and the detail pane, which also re-enables
    // the start button now that blocked is false.
    await refreshVMs(true);
  } catch (err) {
    showError(err);
    refs.unblockButton.disabled = false;
  }
}

/* ------------------------------- events ------------------------------- */

function bindEvents() {
  refs.theme.addEventListener("click", cycleTheme);
  refs.search.addEventListener("input", () => {
    state.search = refs.search.value;
    renderList();
  });
  refs.btnCreate.addEventListener("click", openCreate);
  refs.btnImport.addEventListener("click", openImport);
  refs.createForm.addEventListener("submit", submitCreate);
  refs.createProfile.addEventListener("change", applyProfileSelection);
  refs.createISOScan.addEventListener("click", scanCreateISOs);
  refs.importScan.addEventListener("click", scanImport);
  refs.importSelected.addEventListener("click", submitImport);
  refs.settingsForm.addEventListener("submit", submitSettings);
  $("settings-net-mode").addEventListener("change", syncSettingsNetworkMode);
  $("settings-ssh").addEventListener("change", syncSettingsNetworkMode);
  refs.resetDefaults.addEventListener("click", resetUTMDefaults);
  refs.deleteButton.addEventListener("click", submitDelete);
  refs.deleteDisks.addEventListener("change", updateDeleteState);
  refs.deleteConfirm.addEventListener("input", updateDeleteState);
  refs.unblockButton.addEventListener("click", submitUnblock);
  refs.logClose.addEventListener("click", closeLogs);
  refs.logRefresh.addEventListener("click", fetchLogs);
  refs.logRaw.addEventListener("click", () => {
    logsRaw = !logsRaw;
    syncLogRawButton();
    renderLogs();
  });
  // Escape / 浏览器原生关闭不会走 closeLogs，这里统一收尾，避免轮询在后台
  // 继续跑、工具栏按钮停留在「关闭日志」。
  refs.logDialog.addEventListener("close", () => {
    state.logOpen = false;
    stopLogPolling();
    setLogsButton(false);
  });

  refs.toolbar.addEventListener("click", (event) => {
    const button = event.target.closest("button[data-action]");
    if (!button || button.disabled) return;
    const action = button.dataset.action;
    if (action === "settings") openSettings();
    else if (action === "console") {
      const vm = currentVM();
      if (vm) globalThis.open(`/console/${encodeURIComponent(vm.id)}`, "_blank", "noopener");
    } else if (action === "logs") {
      if (state.logOpen) closeLogs();
      else openLogs();
    } else if (action === "clipboard") openClipboard();
    else if (action === "delete") openDelete();
    else if (action === "unblock") openUnblock();
    else runAction(action);
  });

  for (const button of document.querySelectorAll(".tabs .tab")) {
    button.addEventListener("click", () => switchSettingsTab(button.dataset.tab));
  }
  for (const closer of document.querySelectorAll("[data-close]")) {
    closer.addEventListener("click", () => closeDialog(closer.closest("dialog")));
  }
}

async function init() {
  applyTheme(localStorage.getItem("qm-theme") || "system");
  bindEvents();
  const [health, system, vms] = await Promise.allSettled([
    api.health(),
    api.system(),
    api.listVMs(),
  ]);
  if (health.status === "rejected") setConn(false);
  if (system.status === "fulfilled") state.system = system.value;
  if (vms.status === "fulfilled") applyVMs(vms.value);
  else setConn(false);

  state.listTimer = setInterval(() => {
    if (!document.hidden) refreshVMs();
  }, 2000);
}

init();
