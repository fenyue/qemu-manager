import { api, ApiError } from "./api.js";
import {
  el,
  statusMeta,
  stateSupports,
  formatBytes,
  diskUsageText,
  remoteDiskText,
  createRemoteRefresher,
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

const SIDEBAR_WIDTH_KEY = "qm.sidebarWidth";
const SIDEBAR_DEFAULT_WIDTH = 320;
const SIDEBAR_MIN_WIDTH = 220;
const SIDEBAR_MAX_WIDTH = 560;
const SIDEBAR_MIN_DETAIL_WIDTH = 360;
const SIDEBAR_KEY_STEP = 16;
const GROUPS_COLLAPSED_KEY = "qm.groupsCollapsed";

const state = {
  vms: [],
  counts: { total: 0, running: 0, blocked: 0 },
  selectedId: null,
  search: "",
  // 折叠的分组名集合；null 表示还没从 localStorage 读过。
  collapsedGroups: null,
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
  // 「同步 VMware」进行中标志：防止连点并发触发两次同步。
  remoteSyncing: false,
  // 分组管理弹窗打开时的基线：vmID -> 原分组名；保存时只 PATCH 变化项。
  groupsInitial: null,
  groupsSaving: false,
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
  btnGroups: $("btn-groups"),
  groupsDialog: $("dlg-groups"),
  groupsVMList: $("groups-vm-list"),
  groupsOptions: $("groups-options"),
  groupsSave: $("btn-groups-save"),
  addDiskSize: $("add-disk-size"),
  addDiskInterface: $("add-disk-interface"),
  btnAddDisk: $("btn-add-disk"),
  addDiskHint: $("add-disk-hint"),
  addNetMode: $("add-net-mode"),
  btnAddNetwork: $("btn-add-network"),
  addNetHint: $("add-net-hint"),
  addNetLimit: $("add-net-limit"),
  settingsExtraNets: $("settings-extra-nets"),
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
  remoteSync: $("btn-remote-sync"),
  remoteDialog: $("dlg-remote-config"),
  remoteForm: $("form-remote-config"),
  remoteHost: $("remote-host"),
  remotePort: $("remote-port"),
  remoteUser: $("remote-user"),
  remoteSave: $("btn-remote-save"),
  remoteSetupSteps: $("remote-setup-steps"),
  remoteSetupKeys: $("remote-setup-keys"),
  remoteSetupScripts: $("remote-setup-scripts"),
  btnAppSettings: $("btn-app-settings"),
  appSettingsDialog: $("dlg-app-settings"),
  appSettingsForm: $("form-app-settings"),
  appSettingsSave: $("btn-app-settings-save"),
  appSettingsTabs: $("app-settings-tabs"),
  appSettingsHosts: $("app-ssh-hosts"),
  btnSshHostAdd: $("btn-ssh-host-add"),
  btnAppPwdChange: $("btn-app-pwd-change"),
  appPwdOld: $("app-pwd-old"),
  appPwdNew: $("app-pwd-new"),
  appPwdConfirm: $("app-pwd-confirm"),
  appServerInfo: $("app-server-info"),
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

/* ---------------------------- sidebar resize --------------------------- */

function readStoredSidebarWidth() {
  try {
    const raw = localStorage.getItem(SIDEBAR_WIDTH_KEY);
    if (raw === null) return SIDEBAR_DEFAULT_WIDTH;
    const width = Number.parseFloat(raw);
    return Number.isFinite(width) && width > 0 ? width : SIDEBAR_DEFAULT_WIDTH;
  } catch {
    return SIDEBAR_DEFAULT_WIDTH;
  }
}

function writeStoredSidebarWidth(width) {
  try {
    localStorage.setItem(SIDEBAR_WIDTH_KEY, String(Math.round(width)));
  } catch {
    // 隐私模式等存不下时，本次会话内的宽度仍然有效。
  }
}

// 用户偏好宽度只钳制到 220..560，不按容器宽度降级，避免窄窗口拖一次就把
// 用户原先更大的偏好宽度永久写小。
function clampPreferredSidebarWidth(width) {
  if (!Number.isFinite(width)) return SIDEBAR_DEFAULT_WIDTH;
  return Math.round(Math.min(Math.max(width, SIDEBAR_MIN_WIDTH), SIDEBAR_MAX_WIDTH));
}

// 视觉宽度在偏好基础上再按当前容器上限钳制：不超过 560px，且给右侧详情留
// 至少 360px，避免把详情挤没。容器钳制只影响显示，不改偏好与存储。
function clampSidebarWidth(width) {
  const preferred = clampPreferredSidebarWidth(width);
  const layout = document.querySelector(".layout");
  const layoutWidth = layout ? layout.clientWidth : 0;
  const maxByContainer =
    layoutWidth > 0 ? layoutWidth - SIDEBAR_MIN_DETAIL_WIDTH : SIDEBAR_MAX_WIDTH;
  const upper = Math.max(SIDEBAR_MIN_WIDTH, Math.min(SIDEBAR_MAX_WIDTH, maxByContainer));
  return Math.min(preferred, upper);
}

// 偏好宽度是用户设定/存储的原值；视觉宽度按当前容器钳制。窗口缩小时只钳制
// CSS 变量、不改存储，窗口再拉宽时自动恢复用户原先的宽度。
let sidebarPreferredWidth = SIDEBAR_DEFAULT_WIDTH;

function applySidebarWidth(width) {
  const clamped = clampSidebarWidth(width);
  document.documentElement.style.setProperty("--sidebar-width", `${clamped}px`);
  const splitter = $("sidebar-splitter");
  if (splitter) splitter.setAttribute("aria-valuenow", String(clamped));
  return clamped;
}

function initSidebarResizer() {
  const splitter = $("sidebar-splitter");
  const sidebar = document.querySelector(".sidebar");
  if (!splitter || !sidebar) return;
  sidebarPreferredWidth = clampPreferredSidebarWidth(readStoredSidebarWidth());
  applySidebarWidth(sidebarPreferredWidth);

  let dragging = false;
  let dragPointerId = null;

  splitter.addEventListener("pointerdown", (event) => {
    if (event.button !== 0) return;
    event.preventDefault();
    // preventDefault 会阻止默认聚焦，部分浏览器里点完焦点不在分隔条上，
    // 方向键就不生效；这里显式聚焦。
    splitter.focus();
    dragging = true;
    dragPointerId = event.pointerId;
    // pointer capture 保证指针移出分隔条甚至窗口后仍继续跟随。
    try {
      splitter.setPointerCapture(event.pointerId);
    } catch {
      // 合成事件没有活跃指针时 capture 会抛错，忽略即可。
    }
    document.body.classList.add("sidebar-resizing");
  });
  splitter.addEventListener("pointermove", (event) => {
    if (!dragging || event.pointerId !== dragPointerId) return;
    const width = event.clientX - sidebar.getBoundingClientRect().left;
    sidebarPreferredWidth = clampPreferredSidebarWidth(width);
    applySidebarWidth(sidebarPreferredWidth);
  });
  const finishDrag = (event) => {
    if (!dragging || event.pointerId !== dragPointerId) return;
    dragging = false;
    dragPointerId = null;
    try {
      if (splitter.hasPointerCapture(event.pointerId)) splitter.releasePointerCapture(event.pointerId);
    } catch {
      // 同上，合成事件可能没有可释放的 capture。
    }
    document.body.classList.remove("sidebar-resizing");
    applySidebarWidth(sidebarPreferredWidth);
    writeStoredSidebarWidth(sidebarPreferredWidth);
  };
  splitter.addEventListener("pointerup", finishDrag);
  splitter.addEventListener("pointercancel", finishDrag);
  // capture 被浏览器意外收走（如元素隐藏/系统手势）时也收尾，避免 dragging
  // 与 body.sidebar-resizing 残留；lostpointercapture 的 event.pointerId 仍有效。
  splitter.addEventListener("lostpointercapture", finishDrag);
  splitter.addEventListener("dblclick", () => {
    sidebarPreferredWidth = SIDEBAR_DEFAULT_WIDTH;
    applySidebarWidth(sidebarPreferredWidth);
    writeStoredSidebarWidth(SIDEBAR_DEFAULT_WIDTH);
  });
  splitter.addEventListener("keydown", (event) => {
    if (event.key !== "ArrowLeft" && event.key !== "ArrowRight") return;
    event.preventDefault();
    const delta = event.key === "ArrowLeft" ? -SIDEBAR_KEY_STEP : SIDEBAR_KEY_STEP;
    sidebarPreferredWidth = clampPreferredSidebarWidth(sidebarPreferredWidth + delta);
    applySidebarWidth(sidebarPreferredWidth);
    writeStoredSidebarWidth(sidebarPreferredWidth);
  });
  globalThis.addEventListener("resize", () => {
    applySidebarWidth(sidebarPreferredWidth);
  });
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
  // 远程 VMware 虚拟机永远带主机名徽标，排在最前，一眼分清它不在本机。
  if (vm.remote) badges.push({ text: `远程 · ${vm.remote.host}`, kind: "remote" });
  if (vm.state === "external") badges.push({ text: "外部占用", kind: "" });
  const connection = connectionBadge(vm);
  if (connection) badges.push(connection);
  return badges;
}

// 列表页 IP 列：ok / user_net / arp 态取第一个客户机 IP（完整列表在详情网络卡）；
// 读不到时直接隐藏这行，而不是给 11 台机器各挂一个「IP —」制造噪音。缺 IP
// 的原因由详情网络卡按 ip_state 说明。
function listIpText(vm) {
  const ips = vm.network?.guest_ips ?? [];
  const ipState = vm.network?.ip_state;
  if ((ipState === "ok" || ipState === "user_net" || ipState === "arp") && ips.length) {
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
  // 远程 VM 的内存/CPU 是 vmrun 清单里拿不到的本机 QEMU 语义，改显系统类型。
  li.querySelector(".vm-meta").textContent = vm.remote
    ? `VMware · ${vm.remote.guest_os || "未知系统"} · ${shortID(vm.id)}`
    : `${vm.memory_mb} MiB · ${vm.cpus} vCPU · ${shortID(vm.id)}`;
  const ipText = listIpText(vm);
  const ipEl = li.querySelector(".vm-ip");
  ipEl.textContent = ipText;
  ipEl.hidden = !ipText;
}

function groupNameOf(vm) {
  return String(vm.group ?? "").trim();
}

// 折叠状态存 localStorage（JSON 字符串数组），只在用户点击组头时写回；
// 读失败或值损坏时按全部展开处理。内存里缓存一份，避免 2 秒轮询反复解析。
function loadCollapsedGroups() {
  if (state.collapsedGroups) return state.collapsedGroups;
  const collapsed = new Set();
  try {
    const raw = localStorage.getItem(GROUPS_COLLAPSED_KEY);
    const parsed = raw ? JSON.parse(raw) : [];
    if (Array.isArray(parsed)) {
      for (const name of parsed) {
        if (typeof name === "string") collapsed.add(name);
      }
    }
  } catch {
    // 隐私模式或损坏值：回退为全部展开。
  }
  state.collapsedGroups = collapsed;
  return collapsed;
}

function saveCollapsedGroups(collapsed) {
  try {
    localStorage.setItem(GROUPS_COLLAPSED_KEY, JSON.stringify(Array.from(collapsed)));
  } catch {
    // 存不下只影响刷新后的记忆，当前会话内的折叠仍然有效。
  }
}

// 清理已不存在分组的折叠记录：分组删光后名字不该留在存储里，否则以后新建
// 同名分组会意外处于折叠态。只有真的删掉条目时才写回 localStorage，避免
// 2 秒列表轮询反复写盘。
function pruneCollapsedGroups(collapsed) {
  const known = new Set();
  for (const vm of state.vms) {
    const name = groupNameOf(vm);
    if (name !== "") known.add(name);
  }
  let changed = false;
  for (const name of Array.from(collapsed)) {
    if (!known.has(name)) {
      collapsed.delete(name);
      changed = true;
    }
  }
  if (changed) saveCollapsedGroups(collapsed);
  return collapsed;
}

/* ---------------------------- group dialog ----------------------------- */

const GROUP_MAX_LEN = 40;

// 分组管理弹窗：列出全部虚拟机，保存时只对改动过的 VM 逐台 PATCH {group}。
// 空串表示移出分组；单台失败不阻断其余，失败项保留在弹窗里供重试。
function openGroupsDialog() {
  const vms = state.vms ?? [];
  const list = refs.groupsVMList;
  clear(list);
  const initial = new Map();
  const names = Array.from(
    new Set(vms.map(groupNameOf).filter(Boolean)),
  ).sort((a, b) => a.localeCompare(b, "zh-Hans-CN"));
  clear(refs.groupsOptions);
  for (const name of names) {
    const option = document.createElement("option");
    option.value = name;
    refs.groupsOptions.appendChild(option);
  }
  for (const vm of vms) {
    initial.set(vm.id, groupNameOf(vm));
    const row = el("div", "groups-vm-row");
    row.appendChild(el("div", "groups-vm-name", vm.name));
    const input = document.createElement("input");
    input.type = "text";
    input.maxLength = 80;
    input.dataset.vmId = vm.id;
    input.value = vm.group ?? "";
    input.setAttribute("list", "groups-options");
    input.placeholder = "留空表示未分组";
    input.setAttribute("aria-label", `${vm.name} 的分组`);
    row.appendChild(input);
    list.appendChild(row);
  }
  if (!vms.length) list.appendChild(el("div", "hint", "暂无虚拟机"));
  state.groupsInitial = initial;
  state.groupsSaving = false;
  refs.groupsSave.disabled = false;
  openDialog(refs.groupsDialog);
  const first = list.querySelector("input[data-vm-id]");
  if (first) first.focus();
}

async function saveGroupsDialog() {
  if (state.groupsSaving) return;
  const initial = state.groupsInitial;
  if (!initial) return;
  const changes = [];
  for (const input of refs.groupsVMList.querySelectorAll("input[data-vm-id]")) {
    const id = input.dataset.vmId;
    if (!initial.has(id)) continue;
    const value = input.value.trim();
    // 与后端一致按码点计数；超限直接拦下，不发请求。
    if (Array.from(value).length > GROUP_MAX_LEN) {
      showError(new Error(`分组名不能超过 ${GROUP_MAX_LEN} 字：${value}`));
      input.focus();
      return;
    }
    if (value !== initial.get(id)) changes.push({ id, group: value, input });
  }
  if (!changes.length) {
    toast("没有改动");
    closeDialog(refs.groupsDialog);
    state.groupsInitial = null;
    return;
  }
  state.groupsSaving = true;
  refs.groupsSave.disabled = true;
  const failed = [];
  try {
    for (const change of changes) {
      try {
        await api.patchVM(change.id, { group: change.group });
        initial.set(change.id, change.group);
      } catch (err) {
        const vm = state.vms.find((item) => item.id === change.id);
        failed.push({ name: vm?.name ?? change.id, error: err });
      }
    }
  } finally {
    state.groupsSaving = false;
    refs.groupsSave.disabled = false;
  }
  if (failed.length) {
    const names = failed.map((item) => item.name).join("、");
    toast(`以下虚拟机分组保存失败：${names}`, "error");
    // 成功项已落库：刷新列表让侧栏立即反映，同时保留弹窗供失败项重试。
    await refreshVMs();
  } else {
    toast("分组已保存", "success");
    closeDialog(refs.groupsDialog);
    state.groupsInitial = null;
    await refreshVMs(true);
  }
}

function createGroupHeaderRow(name) {
  const row = el("li", "group-header-row");
  row.dataset.group = name;
  const button = el("button", "group-header");
  button.type = "button";
  // 点击只切换折叠并写回本地存储；渲染阶段绝不写 localStorage。
  button.addEventListener("click", () => {
    const group = row.dataset.group;
    const collapsed = loadCollapsedGroups();
    if (collapsed.has(group)) collapsed.delete(group);
    else collapsed.add(group);
    saveCollapsedGroups(collapsed);
    renderList();
  });
  row.appendChild(button);
  return row;
}

function updateGroupHeaderRow(row, name, count, collapsed) {
  row.classList.toggle("collapsed", collapsed);
  const button = row.firstElementChild;
  clear(button);
  button.appendChild(el("span", "group-arrow", collapsed ? "▸" : "▾"));
  button.appendChild(el("span", "group-name", name === "" ? "未分组" : name));
  button.appendChild(el("span", "group-count", String(count)));
  button.setAttribute("aria-expanded", collapsed ? "false" : "true");
  button.title = `${name === "" ? "未分组" : name}（${count} 台）`;
}

function renderList() {
  const visible = filteredVMs();
  const searching = state.search.trim() !== "";
  const existing = new Map();
  const existingHeaders = new Map();
  for (const node of Array.from(refs.list.children)) {
    if (node.classList.contains("group-header-row")) existingHeaders.set(node.dataset.group, node);
    else if (node.dataset.id) existing.set(node.dataset.id, node);
  }
  const frag = document.createDocumentFragment();
  const appendVM = (vm) => {
    let li = existing.get(vm.id);
    if (!li) li = createListItem(vm);
    updateListItem(li, vm);
    existing.delete(vm.id);
    frag.appendChild(li);
  };
  const hasGroups = state.vms.some((vm) => groupNameOf(vm) !== "");
  // 无论平铺还是分组渲染都先清理失效的折叠记录（只在真有删除时写存储）。
  const collapsed = pruneCollapsedGroups(loadCollapsedGroups());
  // 搜索态下匹配结果全是未分组 VM 时不渲染孤立的「未分组」组头，直接平铺。
  const searchHasGroups = !searching || visible.some((vm) => groupNameOf(vm) !== "");
  if (!hasGroups || !searchHasGroups) {
    // 没有任何分组（或搜索只剩未分组结果）时保持原平铺输出。
    for (const vm of visible) appendVM(vm);
  } else {
    const groups = new Map();
    for (const vm of visible) {
      const name = groupNameOf(vm);
      if (!groups.has(name)) groups.set(name, []);
      groups.get(name).push(vm);
    }
    const ordered = Array.from(groups.keys())
      .filter((name) => name !== "")
      .sort((a, b) => a.localeCompare(b, "zh-Hans-CN"));
    // 未分组固定排最后。
    if (groups.has("")) ordered.push("");
    for (const name of ordered) {
      const vms = groups.get(name);
      // 搜索时强制展开，且不读也不改动保存的折叠状态。
      const isCollapsed = !searching && collapsed.has(name);
      let row = existingHeaders.get(name);
      if (!row) row = createGroupHeaderRow(name);
      existingHeaders.delete(name);
      updateGroupHeaderRow(row, name, vms.length, isCollapsed);
      frag.appendChild(row);
      if (!isCollapsed) for (const vm of vms) appendVM(vm);
    }
  }
  for (const stale of existing.values()) stale.remove();
  for (const stale of existingHeaders.values()) stale.remove();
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
    if (row.cls) value.classList.add(...row.cls.split(" "));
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

// 已用空间只算硬盘（排除 cdrom）；后端定时 stat 刷新 actual_size_bytes。
function totalDiskUsedBytes(vm) {
  return (vm.disks ?? [])
    .filter((disk) => disk.media === "disk")
    .reduce((sum, disk) => sum + (disk.actual_size_bytes || 0), 0);
}

// 客户机 IP 按后端 ip_state 逐态给文案（ok / unavailable / no_channel /
// channel_down / user_net / arp / probing / unknown）。unknown 在运行中只表示
// 「还没读到」，不能说成没有 IP；user_net 表示地址来自 QEMU 用户网络侧探测；
// arp 表示地址由宿主机 ARP 表按 MAC 解析（客户机没跑 qemu-guest-agent）；
// ok 且有列表时由网络与访问卡的客户机 IP 行画成等宽值，这里返回空串。
function guestIpLine(vm) {
  const network = vm.network;
  if (!network) return "";
  const ips = network.guest_ips ?? [];
  // 桥接模式不依赖 qemu-guest-agent：读不到代理时由宿主机 ARP 表按 MAC 解析，
  // 所以代理类状态对桥接 VM 统一解释成「还在等局域网 IP」。
  const bridged = network.mode === "bridged";
  const bridgedWaiting =
    "等待局域网 IP：宿主机 ARP 表暂时没有这台客户机的记录（客户机需已连上局域网）";
  switch (network.ip_state) {
    case "ok":
      return ips.length ? "" : "客户机未报告有效 IP";
    case "unavailable":
      return bridged ? bridgedWaiting : "未运行 qemu-guest-agent，读不到 IP";
    case "no_channel":
      return bridged
        ? bridgedWaiting
        : "虚拟机启动时未启用客户机代理通道，重启虚拟机后可读取";
    case "channel_down":
      if (bridged) return bridgedWaiting;
      // 端点存在但连不上：可能是客户机没装 agent，也可能是套接字侧失效。
      // 两种都不该断言死因，给一个可执行的下一步。
      return "读不到（客户机未运行 qemu-guest-agent 或代理通道已断开），重启虚拟机后可重试";
    case "user_net":
      return ips.length ? "" : "QEMU 网络侧没有给出可用的客户机地址";
    case "arp":
      return ips.length ? "" : "宿主机 ARP 表里还没有这台客户机的记录";
    case "probing":
      return "正在探测客户机 IP…（虚拟机启动后需要一点时间）";
    case "unknown":
    default:
      // 停止/外部占用时后端不下发 ip_state（omitempty），也归入 unknown。
      return vm.state === "running" ? "正在读取…" : "虚拟机未运行";
  }
}

// 额外网卡列表：主网卡未配置时也要渲染，避免只配置了额外网卡的虚拟机
// 在详情页看不到网卡信息。extras 由 networkCardData 预先归一化（含展示
// 文本），网络卡签名直接覆盖它。
function appendExtraNetworks(card, extras) {
  if (!extras.length) return;
  const wrap = el("div", "extra-nets");
  wrap.appendChild(el("div", "extra-nets-title", `额外网卡（${extras.length} 块）`));
  extras.forEach((extra, index) => {
    const row = el("div", "extra-net-row");
    row.appendChild(el("span", "extra-net-index", `网卡 ${index + 2}`));
    row.appendChild(el("span", "extra-net-mode val-net", extra.modeText));
    row.appendChild(el("span", "extra-net-mac mono", extra.mac));
    wrap.appendChild(row);
  });
  card.appendChild(wrap);
}

// 网络与访问卡：模式、IP、MAC、转发、局域网访问、连接地址与端口编辑收进
// 同一张卡（第二排占一半）。user 模式的 NAT 说明压到卡底，端口改动未生效
// 时在连接行下方显示红字，启动/重启成功后消失。
//
// 先归一化展示数据再算签名（稳定字段顺序的 JSON 字符串）；renderOverview
// 同一台 VM 轮询时签名不变就不重建节点，用户在编辑/保存时整张卡跳过
// （connectionCardBusy）。签名覆盖卡片展示的全部文本、显隐与连接输入值。
function networkCardData(vm) {
  const net = vm.network ?? null;
  const extras = (vm.extra_networks ?? []).map((extra) => {
    const modeText =
      extra.mode === "bridged"
        ? `桥接 (${extra.bridge || "en0"})`
        : extra.mode === "user"
          ? "user (NAT)"
          : extra.mode || "—";
    return { modeText, mac: extra.mac || "—" };
  });
  const data = {
    configured: Boolean(net),
    rows: [],
    extras,
    connections: [],
    portHint: "",
    pendingWarning: "",
    notes: [],
    localAccess: state.localAccess,
  };
  if (!net) {
    data.rows = [{ label: "模式", value: "未配置" }];
    return { data, sig: JSON.stringify(data) };
  }
  const bridged = net.mode === "bridged";
  const ssh = (net.hostfwd ?? []).find((fwd) => fwd.guest_port === 22);
  const ips =
    net.ip_state === "ok" || net.ip_state === "user_net" || net.ip_state === "arp"
      ? net.guest_ips ?? []
      : [];
  const sshHost = bridged ? ips[0] || "" : net.ssh_host || "127.0.0.1";
  const lanAllowed = net.lan_access !== false;
  const sshValue = bridged
    ? ips.length
      ? `${ips[0]}:22`
      : "等待客户机 IP"
    : ssh
      ? `${sshHost}:${ssh.host_port} → 22`
      : "未启用";
  data.rows = [
    {
      label: "模式",
      cls: "val-net",
      value: bridged
        ? `桥接 (${net.bridge || "en0"})`
        : net.mode === "user"
          ? "user (NAT)"
          : net.mode || "—",
    },
    ips.length
      ? { label: "客户机 IP", value: ips.join(" · "), mono: true, cls: "val-net" }
      : { label: "客户机 IP", value: guestIpLine(vm) || "—", cls: "val-net" },
    { label: "MAC", value: net.mac || "—", mono: true, cls: "val-net" },
    {
      label: "SSH 转发",
      value: sshValue,
      mono: Boolean(ssh) || bridged,
      cls: "val-port",
    },
    {
      label: "局域网访问",
      value: lanAllowed ? `已允许${vm.lan_ip ? ` · 本机 ${vm.lan_ip}` : ""}` : "仅回环",
      cls: "val-net",
    },
  ];
  const sshAddr = bridged
    ? ips.length
      ? `${ips[0]}:22`
      : ""
    : ssh?.host_port
      ? `${sshHost}:${ssh.host_port}`
      : "";
  const vncHost = vm.display?.bind_host || "127.0.0.1";
  const vncAddr = vm.display?.vnc_port ? `${vncHost}:${vm.display.vnc_port}` : "";
  data.connections = [
    {
      kind: "ssh",
      label: "SSH",
      value: sshAddr,
      placeholder: bridged ? "等待客户机上报 IP" : "未启用；输入端口可启用",
    },
    { kind: "vnc", label: "VNC", value: vncAddr, placeholder: "未分配" },
  ];
  data.portHint =
    "改端口：只改冒号后的数字；端口分配后固定不变，只有手动修改才会变，重启虚拟机后生效。";
  const pending = state.portRestart.get(vm.id);
  if (pending?.size) {
    const names = [];
    if (pending.has("ssh")) names.push("SSH");
    if (pending.has("vnc")) names.push("VNC");
    data.pendingWarning = `${names.join("、")} 端口已改，重启虚拟机后生效`;
  }
  if (net.ip_state === "user_net") {
    data.notes.push("IP 由 QEMU 用户网络探测得到，不是客户机代理上报的");
  }
  if (net.ip_state === "arp") {
    data.notes.push("IP 由宿主机 ARP 表按 MAC 地址解析得到（客户机未上报代理信息）");
  }
  if (net.mode === "user") {
    data.notes.push(
      "网络模式：QEMU 内网（NAT），局域网无法直连客户机，请使用连接地址中的转发端口",
    );
  }
  if (bridged) {
    data.notes.push(
      "网络模式：桥接，客户机从局域网 DHCP 获取自己的 IP，SSH 等客户机内服务直接连该 IP；" +
        "VNC 仍由宿主机端口提供（网页控制台照常使用）；需要 socket_vmnet bridged 服务",
    );
  }
  return { data, sig: JSON.stringify(data) };
}

function buildNetworkCard(vm, data) {
  const card = el("div", "card card-network conn-card");
  card.dataset.vmId = vm.id;
  card.appendChild(el("div", "card-label", "网络与访问"));
  kvRows(card, data.rows);
  appendExtraNetworks(card, data.extras);
  if (data.configured) {
    for (const conn of data.connections) {
      card.appendChild(
        connectionRow(vm, conn.kind, conn.label, conn.value, conn.placeholder),
      );
    }
    card.appendChild(el("div", "card-detail", data.portHint));
    if (data.pendingWarning) {
      card.appendChild(el("div", "conn-warn", data.pendingWarning));
    }
    for (const note of data.notes) card.appendChild(el("div", "card-detail", note));
  }
  return card;
}

// 端口编辑放弃/保存完成后作废网络卡签名，让随后的刷新一定重建这张卡，
// 清掉旧卡片上的校验/保存失败提示，并与服务器返回值重新对齐。
function invalidateNetworkCard() {
  if (detailCards.network) detailCards.network.sig = null;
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
    toast("复制失败，请手动选择并复制", "error");
  }
}

function parsePortInput(raw, start, end) {
  const text = String(raw ?? "").trim();
  if (!text) return { error: `端口必须是 ${start}-${end}` };
  // 主机部分保持原样：只取最后一个冒号后的端口；也允许直接输入纯端口。
  const colon = text.lastIndexOf(":");
  const portText = colon >= 0 ? text.slice(colon + 1) : text;
  const port = Number(portText);
  if (!Number.isInteger(port) || port < start || port > end) {
    return { error: `端口必须是 ${start}-${end}` };
  }
  return { port };
}

function currentPortState(vm, kind) {
  if (kind === "vnc") {
    return { port: vm.display?.vnc_port ?? 0 };
  }
  const ssh = (vm.network?.hostfwd ?? []).find((fwd) => fwd.guest_port === 22);
  return { port: ssh?.host_port ?? 0 };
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
  if (parsed.port === current.port) {
    markConnectionSaved(input);
    toast("端口未修改", "info");
    await refreshVMs(true);
    return;
  }
  button.disabled = true;
  input.closest(".conn-card").dataset.saving = "1";
  try {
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
    // 先把“保存中”与焦点清掉并作废签名，让本次刷新真正重建卡片；否则保活/
    // 增量逻辑会留着旧卡片，红字提示要等到下一次刷新才出现。
    delete input.closest(".conn-card").dataset.saving;
    input.blur();
    invalidateNetworkCard();
    toast("端口已保存，重启虚拟机后生效", "success");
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
  const error = el("div", "conn-error");
  error.hidden = true;
  input.dataset.initial = input.value;
  input.addEventListener("input", () => {
    input.dataset.dirty = input.value === input.dataset.initial ? "" : "1";
    // 重新输入即收起上一次校验/保存失败提示，避免旧提示与新值不一致。
    error.hidden = true;
    error.textContent = "";
  });
  input.title = `主机保持不变，只改冒号后的端口（${start}-${end}）；端口固定不变，改完重启虚拟机生效`;
  row.appendChild(input);
  const save = document.createElement("button");
  save.type = "button";
  save.className = "subtle";
  save.textContent = "保存";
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
      error.hidden = true;
      error.textContent = "";
      invalidateNetworkCard();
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

// 详情页卡片缓存：同一台 VM 的 2 秒轮询按卡片签名增量更新。每张卡保存节点
// 与上次渲染的数据签名（稳定字段顺序的 JSON 字符串）；签名不变就完全不触碰
// DOM，图表卡额外保存 host/legend。切换 VM 或本机/远程布局形态变化时全量重建。
const detailCards = {
  vmId: null,
  chart: null,
  notes: null,
  hardware: null,
  network: null,
  remote: null,
};

// 全量构建：先把所有卡片建进 DocumentFragment，最后一次性换入页面，避免
// 中途清空让滚动容器瞬间变矮、浏览器把 scrollTop 夹回顶部。图表的 canvas
// 初始化留给调用方在换入文档之后执行（需要量到真实宽高）。
function buildOverviewCards(vm) {
  const fragment = document.createDocumentFragment();
  const next = {
    vmId: vm.id,
    chart: null,
    notes: null,
    hardware: null,
    network: null,
    remote: null,
  };
  if (vm.remote) {
    // 远程 VMware 虚拟机：资源占用/硬件/网络都是本机 QEMU 语义，只给信息卡。
    const data = remoteCardData(vm);
    next.remote = { node: buildRemoteCard(data), sig: data.sig };
    fragment.appendChild(next.remote.node);
  } else {
    // 第一排：资源 2/3 + 备注 1/3；第二排：硬件 1/2 + 网络（含连接地址）1/2。
    const chartSig = chartCardSig(vm);
    const notes = notesCardData(vm);
    const hardware = hardwareCardData(vm);
    const network = networkCardData(vm);
    next.chart = { ...buildChartCard(vm), sig: chartSig };
    next.notes = { node: buildNotesCard(notes.notes), sig: notes.sig };
    next.hardware = { node: buildHardwareCard(hardware), sig: hardware.sig };
    next.network = { node: buildNetworkCard(vm, network.data), sig: network.sig };
    fragment.append(
      next.chart.node,
      next.notes.node,
      next.hardware.node,
      next.network.node,
    );
  }
  return { fragment, next };
}

function rebuildOverview(vm) {
  const { fragment, next } = buildOverviewCards(vm);
  refs.overview.replaceChildren(fragment);
  detailCards.vmId = next.vmId;
  detailCards.chart = next.chart;
  detailCards.notes = next.notes;
  detailCards.hardware = next.hardware;
  detailCards.network = next.network;
  detailCards.remote = next.remote;
  // 图表必须在卡片真正进入文档后初始化：canvas 需要量到真实宽高。
  if (next.chart) mountChartCard(next.chart, vm);
}

// 同一台本机 VM 的轮询：逐卡比较签名，只替换变化的那张卡片。
function updateLocalOverview(vm) {
  const chartSig = chartCardSig(vm);
  const chart = detailCards.chart;
  if (chart.sig === chartSig) {
    // 结构没变：保留节点与 canvas，只喂本轮样本（同一样本重复推送由
    // pushSample 内部去重）并刷新图例数值。
    pushSample(vm.id, chartSample(vm));
    updateChartLegend(chart.legend, vm.id);
  } else {
    const next = { ...buildChartCard(vm), sig: chartSig };
    chart.node.replaceWith(next.node);
    detailCards.chart = next;
    mountChartCard(next, vm);
  }
  const notes = notesCardData(vm);
  if (detailCards.notes.sig !== notes.sig) {
    const node = buildNotesCard(notes.notes);
    detailCards.notes.node.replaceWith(node);
    detailCards.notes = { node, sig: notes.sig };
  }
  const hardware = hardwareCardData(vm);
  if (detailCards.hardware.sig !== hardware.sig) {
    const node = buildHardwareCard(hardware);
    detailCards.hardware.node.replaceWith(node);
    detailCards.hardware = { node, sig: hardware.sig };
  }
  const network = detailCards.network;
  if (connectionCardBusy(network.node)) {
    // 用户正在编辑或保存端口：整张网络卡本轮跳过，保留焦点与未保存输入。
    return;
  }
  const networkData = networkCardData(vm);
  if (network.sig !== networkData.sig) {
    const node = buildNetworkCard(vm, networkData.data);
    network.node.replaceWith(node);
    detailCards.network = { node, sig: networkData.sig };
  }
}

function updateRemoteOverview(vm) {
  const data = remoteCardData(vm);
  if (detailCards.remote.sig === data.sig) return;
  const node = buildRemoteCard(data);
  detailCards.remote.node.replaceWith(node);
  detailCards.remote = { node, sig: data.sig };
}

function renderOverview(vm) {
  const pane = refs.pane;
  const sameVM = detailCards.vmId === vm.id;
  const prevTop = sameVM && pane ? pane.scrollTop : 0;
  const remoteMode = Boolean(vm.remote);
  // 同一台 VM 且卡片布局一致才走增量；切换 VM、或本机/远程形态变化时全量重建。
  const sameLayout = remoteMode
    ? detailCards.remote !== null
    : detailCards.chart !== null &&
      detailCards.notes !== null &&
      detailCards.hardware !== null &&
      detailCards.network !== null;
  if (sameVM && sameLayout) {
    if (remoteMode) updateRemoteOverview(vm);
    else updateLocalOverview(vm);
  } else {
    rebuildOverview(vm);
  }
  // 同一台虚拟机轮询时回到原位置；切换选择则明确回到顶部，不依赖浏览器
  // 在内容重建时的滚动锚定。
  if (pane) pane.scrollTop = sameVM ? prevTop : 0;
}

// 远程虚拟机信息卡：vmx 路径等宽展示（悬停看全文），VNC 状态说明控制台
// 可用性。独占整行；远程 VM 的详情页只有这一张卡。签名覆盖 rows 与说明文案。
function remoteCardData(vm) {
  const remote = vm.remote;
  const rows = [
    { label: "远程主机", value: `${remote.host}:${remote.port ?? 22}`, mono: true, cls: "val-net" },
    { label: "SSH 用户", value: remote.user || "—", cls: "val-net" },
    { label: "vmx 路径", value: remote.vmx_path || "—", mono: true, title: remote.vmx_path || "", cls: "val-note" },
    { label: "客户机类型", value: remote.guest_os || "—" },
    {
      label: "VNC",
      value: remote.vnc_enabled ? `已开启 · 端口 ${remote.vnc_port ?? "—"}` : "未开启",
      mono: Boolean(remote.vnc_enabled && remote.vnc_port),
      cls: "val-port",
    },
    {
      label: "磁盘",
      value: remoteDiskText(remote.disk_count, remote.disk_used_bytes, remote.disk_total_bytes),
      cls: "val-disk",
    },
  ];
  const detail = remote.vnc_enabled
    ? "该虚拟机运行在远程主机上，启动/停止通过 SSH 调用 vmrun；网页控制台经服务端转发连接远程 VNC 端口。"
    : "该虚拟机运行在远程主机上，启动/停止通过 SSH 调用 vmrun；vmx 未开启 VNC，无法在网页控制台查看画面。";
  return { rows, detail, sig: JSON.stringify({ rows, detail }) };
}

function buildRemoteCard(data) {
  const card = el("div", "card card-remote");
  card.appendChild(el("div", "card-label", "远程虚拟机信息"));
  kvRows(card, data.rows);
  card.appendChild(el("div", "card-detail", data.detail));
  return card;
}

// 硬件与系统卡：运行状态在页头；这里把规格、每块磁盘、显示设备与剪贴板
// 状态收进同一张定义列表，第二排占一半宽度。签名直接序列化最终 rows 与
// 剪贴板文案，磁盘实际占用、缺失/只读标记等动态值都在 rows 里。
function hardwareCardData(vm) {
  const disks = vm.disks ?? [];
  const capacity = diskUsageText(totalDiskUsedBytes(vm), totalDiskBytes(vm));
  const rows = [
    { label: "CPU", value: `${vm.cpus} vCPU`, cls: "val-cpu" },
    { label: "内存", value: `${vm.memory_mb} MiB`, cls: "val-mem" },
    { label: "固件", value: firmwareLabel(vm) },
    {
      label: "容量",
      value: `${disks.length} 块${capacity ? ` · ${capacity}` : ""}`,
      cls: "val-disk",
    },
  ];
  disks.forEach((disk, index) => {
    const kind = [disk.media, disk.format].filter(Boolean).join("/") || "—";
    const flags = [kind, disk.read_only ? "只读" : "", disk.missing ? "缺失" : ""].filter(
      Boolean,
    );
    // 只给硬盘追加已用/总容量；光驱没有「已用」概念，保持原样。
    const usage =
      disk.media === "disk"
        ? diskUsageText(disk.actual_size_bytes, disk.virtual_size_bytes)
        : "";
    rows.push({
      label: `磁盘 ${index + 1}`,
      value: `${diskBasename(disk.path)} · ${flags.join(" · ")}${usage ? ` · ${usage}` : ""}`,
      mono: true,
      title: disk.path || "",
      cls: "val-disk",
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
    { label: "VNC 地址", value: vnc, mono: Boolean(display.vnc_port), cls: "val-port" },
    { label: "分辨率", value: resolution, cls: "val-port" },
    { label: "输入", value: vm.input || "—" },
    { label: "音频", value: vm.audio ? "开启" : "关闭" },
  );
  const clipboard = clipboardStatusText(vm);
  return { rows, clipboard, sig: JSON.stringify({ rows, clipboard }) };
}

function buildHardwareCard(data) {
  const card = el("div", "card card-hardware");
  card.appendChild(el("div", "card-label", "硬件与系统"));
  kvRows(card, data.rows);
  card.appendChild(el("div", "card-detail", `文本剪贴板：${data.clipboard}`));
  return card;
}

function diskBasename(path) {
  const text = String(path ?? "");
  const parts = text.split(/[\\/]/);
  return parts[parts.length - 1] || text;
}

// 备注卡：第一排固定占 1/3；没有备注时给空态与「编辑」，保持两格等高。
// 签名就是备注数组本身（JSON 字符串），未变不重建节点。
function notesCardData(vm) {
  const notes = vm.notes ?? [];
  return { notes, sig: JSON.stringify(notes) };
}

function buildNotesCard(notes) {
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
    for (const line of notes) card.appendChild(el("div", "notes-line val-note", line));
  }
  return card;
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

// 图表卡的结构签名：只放影响卡片节点结构的字段（VM 身份、状态、QMP 是否
// 可用），不含每 2 秒都变的 stats/sampled_at 与图例数值。
function chartCardSig(vm) {
  return JSON.stringify({ id: vm.id, state: vm.state, qmpOk: vm.qmp_ok ?? null });
}

// 把 vm.stats 转成 chart.js 的采样点；整块 stats 缺失返回 null（显式断线，
// 避免折线跨缺口连起来）。
function chartSample(vm) {
  const stats = vm.stats ?? null;
  if (!stats) return null;
  return {
    cpu: typeof stats.cpu_pct === "number" ? stats.cpu_pct : null,
    read: typeof stats.disk_read_bps === "number" ? stats.disk_read_bps : null,
    write: typeof stats.disk_write_bps === "number" ? stats.disk_write_bps : null,
    sampled_at: stats.sampled_at,
  };
}

function buildChartCard(vm) {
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
  return { node: card, host, legend };
}

// 图表卡节点进入文档后再挂 canvas、喂样本并刷新图例：canvas 需要量到真实
// 宽高；同一样本的重复推送由 pushSample 内部去重。
function mountChartCard(entry, vm) {
  initChart(entry.host, vm.id);
  pushSample(vm.id, chartSample(vm));
  updateChartLegend(entry.legend, vm.id);
}

// 卡⑤ 显示与设备已并入「硬件与系统」卡（hardwareCardData / buildHardwareCard）。
let warningsSig = null;

function renderWarnings(vm) {
  const warnings = vm?.warnings ?? [];
  const sig = JSON.stringify(warnings);
  if (sig === warningsSig) return;
  warningsSig = sig;
  clear(refs.warnings);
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
// 远程 VMware 虚拟机没有本机 QEMU 语义：设置/显示/剪贴板/日志整组隐藏，
// 控制台只在 vmx 开了 VNC 时可用。
const HIDDEN_FOR_REMOTE = new Set(["settings", "display", "clipboard", "logs"]);

function setToolbarState(vm) {
  const support = stateSupports(vm);
  const isBusy = vm && state.busy.has(vm.id);
  const remote = vm?.remote ?? null;
  const allowed = {
    start: support.stopped && !vm?.blocked,
    unblock: support.stopped && !!vm?.blocked,
    stop: support.running || support.external,
    "force-stop": support.running || support.external,
    restart: support.running,
    display: support.running && !remote,
    console: support.running && (!remote || (remote.vnc_enabled === true && remote.vnc_port > 0)),
    clipboard: !remote,
    settings: (support.stopped || support.external) && !remote,
    logs: !remote,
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
    // 远程 VM 隐藏整组本机专属按钮；控制台对未开 VNC 或端口非法/缺失的远程 VM 也直接隐藏。
    if (HIDDEN_FOR_REMOTE.has(action)) button.hidden = Boolean(remote);
    if (action === "console")
      button.hidden = Boolean(remote && (remote.vnc_enabled !== true || !(remote.vnc_port > 0)));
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
    { utm: "UTM 导入", portable: "便携导入", new: "新建", "vmware-remote": "VMware 远程" }[
      vm.source
    ] ?? vm.source;
  // 远程 VM 的 uptime_s 恒为 0，时长无意义；运行中只显示「运行」不带时长，本机 VM 逻辑不变。
  const runText =
    vm.state === "running"
      ? vm.remote
        ? "运行"
        : `运行 ${formatUptime(vm.uptime_s)}`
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

// 动作确认文案：本地虚拟机沿用原文案（启动本机虚拟机不弹确认）；远程虚拟机
// 的启动/停止/重启/强制停止全部弹确认，并带上主机名，避免误动另一台机器上
// 正在服役的虚拟机。
function actionConfirmText(vm, action) {
  const host = vm.remote?.host;
  if (host) {
    switch (action) {
      case "start":
        return `确认在远程主机 ${host} 上启动远程虚拟机「${vm.name}」？`;
      case "stop":
        return `确认在远程主机 ${host} 上停止远程虚拟机「${vm.name}」？客户机里正在运行的任务会被中断。`;
      case "force-stop":
        return `确认在远程主机 ${host} 上强制停止远程虚拟机「${vm.name}」？可能丢失客户机数据。`;
      case "restart":
        return `确认在远程主机 ${host} 上重启远程虚拟机「${vm.name}」？`;
    }
    return null;
  }
  switch (action) {
    case "stop":
      return `确定停止「${vm.name}」？客户机里正在运行的任务会被中断。`;
    case "force-stop":
      return `确定强制停止「${vm.name}」？可能丢失客户机数据。`;
    case "restart":
      return `确定重启「${vm.name}」？`;
  }
  return null;
}

// 动作完成 toast：远程 VM 带主机名，让用户确认操作确实发生在远端。
function actionDoneText(vm, action) {
  const verb = { start: "启动", stop: "停止", "force-stop": "强制停止", restart: "重启" }[
    action
  ] ?? action;
  if (vm.remote) return `已在 ${vm.remote.host} 上${verb} ${vm.name}`;
  return `已${verb}${action === "start" ? "并打开显示 " : " "}${vm.name}`;
}

async function runAction(action) {
  const vm = currentVM();
  if (!vm || state.busy.has(vm.id)) return;
  if (vm.state === "external" && ["stop", "force-stop", "restart"].includes(action)) {
    toast("该虚拟机被外部进程占用，管理器无法停止它", "info");
    return;
  }
  const confirmText = actionConfirmText(vm, action);
  if (confirmText && !globalThis.confirm(confirmText)) return;

  state.busy.add(vm.id);
  renderDetail();
  try {
    if (action === "start") {
      const result = await api.start(vm.id);
      state.portRestart.delete(vm.id);
      toast(actionDoneText(vm, action), "success");
      announcePortChanges(result);
    } else if (action === "stop") {
      await api.stop(vm.id);
      toast(actionDoneText(vm, action), "success");
    } else if (action === "force-stop") {
      await api.forceStop(vm.id);
      toast(actionDoneText(vm, action), "success");
    } else if (action === "restart") {
      const result = await api.restart(vm.id);
      state.portRestart.delete(vm.id);
      toast(actionDoneText(vm, action), "success");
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

// fillPortSelect 填充端口下拉：已有端口直接选中（固定不变，只有手动改才变）；
// 只有尚未分配（current <= 0）时才提供 0 = 自动分配（首次启动时选一个）。
function fillPortSelect(select, start, end, current, autoLabel) {
  clear(select);
  const value = Number(current) || 0;
  if (value <= 0) select.appendChild(option("0", autoLabel ?? "自动分配"));
  for (let port = start; port <= end; port += 1) {
    select.appendChild(option(String(port), String(port)));
  }
  if (value > 0 && (value < start || value > end)) {
    select.appendChild(option(String(value), String(value)));
  }
  select.value = String(value);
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
  fillPortSelect($("create-vnc"), ...PORT_RANGES.vnc, 0, "自动分配（创建时选定，之后固定）");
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

/* ------------------------ settings: disk / network ---------------------- */

// 新增硬盘/网卡只允许停止（含错误）状态，与后端 409 判定一致。
function settingsVmStopped(vm) {
  return stateSupports(vm).stopped;
}

function syncAddDiskState(vm) {
  const stopped = settingsVmStopped(vm);
  refs.btnAddDisk.disabled = !stopped;
  refs.addDiskSize.disabled = !stopped;
  refs.addDiskInterface.disabled = !stopped;
  refs.addDiskHint.hidden = stopped;
}

function hasBridgedNetwork(vm) {
  if (vm.network?.mode === "bridged") return true;
  return (vm.extra_networks ?? []).some((net) => net.mode === "bridged");
}

function syncAddNetworkState(vm) {
  const stopped = settingsVmStopped(vm);
  const bridged = hasBridgedNetwork(vm);
  const select = refs.addNetMode;
  const bridgedOption = select.querySelector('option[value="bridged"]');
  if (bridgedOption) bridgedOption.disabled = bridged;
  // 已有桥接网卡时默认（并只能）新增 user 网卡，否则默认 bridged。
  select.value = bridged ? "user" : "bridged";
  select.disabled = !stopped;
  refs.btnAddNetwork.disabled = !stopped;
  refs.addNetHint.hidden = stopped;
  refs.addNetLimit.hidden = !bridged;
}

function extraNetModeText(net) {
  if (net.mode === "bridged") return `桥接 (${net.bridge || "en0"})`;
  if (net.mode === "user") return "user (NAT)";
  return net.mode || "—";
}

function renderExtraNets(vm) {
  const container = refs.settingsExtraNets;
  clear(container);
  const extras = vm.extra_networks ?? [];
  if (!extras.length) {
    container.appendChild(el("div", "hint", "暂无额外网卡"));
    return;
  }
  const stopped = settingsVmStopped(vm);
  extras.forEach((net, index) => {
    const row = el("div", "net-row");
    const info = el("div", "net-info");
    info.appendChild(el("span", "net-mode", `网卡 ${index + 2} · ${extraNetModeText(net)}`));
    info.appendChild(el("span", "net-mac mono", net.mac || "—"));
    row.appendChild(info);
    const remove = document.createElement("button");
    remove.type = "button";
    remove.className = "subtle";
    remove.dataset.removeNet = String(index);
    remove.textContent = "删除";
    remove.disabled = !stopped;
    remove.title = stopped ? "删除这块额外网卡" : "虚拟机运行中，停止后才能删除";
    remove.addEventListener("click", () => removeExtraNetwork(vm.id, index));
    row.appendChild(remove);
    container.appendChild(row);
  });
}

// 新增/删除硬盘或网卡成功后保持设置窗口打开：用接口返回的最新视图刷新
// 磁盘/网卡区域，保留用户在同一窗口里尚未保存的其他字段。提示「下次启动
// 生效」是因为新增项只在下次启动时挂入。
async function afterSettingsMutation(updated, message) {
  const draft = state.settingsDraft;
  if (draft && updated) {
    draft.disks = updated.disks ?? [];
    draft.extra_networks = updated.extra_networks ?? [];
    draft.network = updated.network ?? draft.network;
    renderDiskList(draft);
    renderExtraNets(draft);
    syncAddDiskState(draft);
    syncAddNetworkState(draft);
  }
  toast(message, "success");
  await refreshVMs(true);
}

async function addDiskClick() {
  const vm = state.settingsDraft ?? currentVM();
  if (!vm) return;
  const size = Number(refs.addDiskSize.value);
  if (!Number.isInteger(size) || size < 1 || size > 2048) {
    showError(new Error("硬盘容量需为 1-2048 之间的整数（GiB）"));
    refs.addDiskSize.focus();
    return;
  }
  const iface = refs.addDiskInterface.value || "virtio";
  refs.btnAddDisk.disabled = true;
  try {
    const updated = await api.addDisk(vm.id, { size_gb: size, interface: iface });
    await afterSettingsMutation(updated, "已新增硬盘，下次启动生效");
  } catch (err) {
    showError(err);
    refs.btnAddDisk.disabled = !settingsVmStopped(vm);
  }
}

async function addNetworkClick() {
  const vm = state.settingsDraft ?? currentVM();
  if (!vm) return;
  const mode = refs.addNetMode.value;
  if (mode !== "bridged" && mode !== "user") {
    showError(new Error("请选择网卡模式"));
    return;
  }
  refs.btnAddNetwork.disabled = true;
  try {
    const updated = await api.addNetwork(vm.id, { mode });
    await afterSettingsMutation(updated, "已新增网卡，下次启动生效");
  } catch (err) {
    showError(err);
    refs.btnAddNetwork.disabled = !settingsVmStopped(vm);
  }
}

async function removeExtraNetwork(vmId, index) {
  const vm = state.settingsDraft ?? currentVM();
  if (!vm) return;
  const button = refs.settingsExtraNets.querySelector(`button[data-remove-net="${index}"]`);
  if (button) button.disabled = true;
  try {
    const updated = await api.removeNetwork(vmId, index);
    await afterSettingsMutation(updated, "已删除网卡，下次启动生效");
  } catch (err) {
    showError(err);
    if (button) button.disabled = !settingsVmStopped(vm);
  }
}

// 分组输入框的候选列表：当前列表里所有非空分组，去重后按中文排序。
function fillGroupOptions() {
  const datalist = $("settings-group-options");
  if (!datalist) return;
  const names = Array.from(new Set(state.vms.map(groupNameOf).filter(Boolean))).sort((a, b) =>
    a.localeCompare(b, "zh-Hans-CN"),
  );
  clear(datalist);
  for (const name of names) {
    const option = document.createElement("option");
    option.value = name;
    datalist.appendChild(option);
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
  $("settings-group").value = vm.group ?? "";
  fillGroupOptions();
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
  fillPortSelect(
    $("settings-vnc"),
    ...PORT_RANGES.vnc,
    vncPort,
    "未分配（首次启动时自动选择）",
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
  fillPortSelect(
    $("settings-ssh-port"),
    ...PORT_RANGES.ssh,
    sshPort,
    "未分配（首次启动时自动选择）",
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
  // 新增硬盘表单：每次打开重置为默认值；运行中禁用并给出提示。
  refs.addDiskSize.value = "20";
  refs.addDiskInterface.value = "virtio";
  syncAddDiskState(vm);
  // 额外网卡列表与新增表单；已有桥接网卡时默认选 user 并禁用 bridged 选项。
  renderExtraNets(vm);
  syncAddNetworkState(vm);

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
  // 远程 VMware 虚拟机没有 spice 剪贴板通道，按空键处理，不发查询请求。
  const key = vm && !vm.remote ? clipboardKey(vm) : "";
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
    group: $("settings-group").value.trim(),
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
    // 已分配的端口固定不变，前端不会发 0；只有尚未分配时才保留 0（首次启动时选端口）。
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
  // 分组按字符数（码点）计，与后端 rune 计数一致。
  if (Array.from(current.group).length > 40) {
    showError(new Error("分组不能超过 40 字"));
    return;
  }

  // 差量 PATCH：只发与打开弹窗时基线不同的字段。这样运行中的虚拟机只改
  // 备注/分组时 body 只含热字段，不会携带停机字段而被后端 409。
  const patch = {};
  for (const key of [
    "name",
    "group",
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
    // 备注与分组即时生效；只改了这两类字段时按实际生效时机提示，其余仍需下次启动。
    const patchKeys = Object.keys(patch);
    const hotOnly = patchKeys.every((key) => key === "notes" || key === "group");
    toast(hotOnly ? "已保存" : "设置已保存，下次启动生效", "success");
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
  // 先展示弹窗再补系统信息，避免 /api/system 慢时点击后界面无反馈。
  openDialog(refs.importDialog);
  if (!state.system) {
    try {
      await ensureSystem();
    } catch {
      // 读不到系统信息时保持空值继续扫描，不阻塞导入扫描。
    }
  }
  const root = state.system?.paths?.utm_root;
  if (root) refs.importRoot.value = root;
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
  const remote = vm.remote ?? null;
  state.deleteDraft = vm;
  // 远程虚拟机的「删除」只是移出列表：标题与按钮换文案，磁盘勾选区整块隐藏。
  refs.deleteDialog.querySelector("h2").textContent = remote ? "移出列表" : "删除虚拟机";
  refs.deleteButton.textContent = remote ? "移出列表" : "删除";
  refs.deleteDisksWrap.hidden = Boolean(remote);
  clear(refs.deleteInfo);
  refs.deleteInfo.appendChild(el("div", "delete-name", vm.name));
  refs.deleteInfo.appendChild(el("div", "muted", vm.id));
  refs.deleteInfo.appendChild(
    el(
      "div",
      "muted",
      `来源：${
        {
          utm: "UTM 导入",
          portable: "便携目录导入",
          new: "管理器新建",
          "vmware-remote": "VMware 远程",
        }[vm.source] ?? vm.source
      }${remote ? `（${remote.host}）` : ""}`,
    ),
  );
  refs.deleteNote.textContent = remote
    ? "仅从本列表移除，不影响 Win 机器上的虚拟机文件。"
    : vm.source === "utm"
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
    toast(vm.remote ? `已从列表移除 ${vm.name}` : `已删除 ${vm.name}`, "success");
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

/* -------------------------- VMware 远程同步 ---------------------------- */

// 同步入口：总是先弹出配置与说明弹窗。已配置过的主机预填原值，首次使用
// 端口 22、用户留空；保存成功后自动触发第一次同步。
async function onRemoteSyncClick() {
  let remote = null;
  try {
    remote = (await api.remotes())?.remote ?? null;
  } catch (err) {
    showError(err);
    return;
  }
  fillRemoteForm(remote ?? { host: "", port: 22, user: "" });
  // 准备信息失败不影响填写配置，但要在提示区给出原因。
  try {
    await loadRemoteSetupInfo();
  } catch (err) {
    clear(refs.remoteSetupSteps);
    refs.remoteSetupSteps.appendChild(
      el("p", "hint", `读取远程主机准备信息失败：${friendlyErrorMessage(err)}`),
    );
    // 清掉上次打开残留的公钥与脚本清单，避免误导用户下载旧内容。
    clear(refs.remoteSetupKeys);
    clear(refs.remoteSetupScripts);
  }
  openDialog(refs.remoteDialog);
  refs.remoteHost.focus();
}

function fillRemoteForm(remote) {
  refs.remoteHost.value = remote.host ?? "";
  refs.remotePort.value = String(remote.port ?? 22);
  refs.remoteUser.value = remote.user ?? "";
  refs.remoteSave.disabled = false;
}

// 准备信息：步骤、本机公钥（带复制）、脚本清单（带下载链接）。全部用
// textContent 写入，公钥内容与步骤里可能含任意字符，绝不拼 innerHTML。
async function loadRemoteSetupInfo() {
  const info = await api.remoteSetupInfo();
  renderRemoteSetup(info);
  return info;
}

function renderRemoteSetup(info) {
  const steps = refs.remoteSetupSteps;
  clear(steps);
  const stepList = info?.steps ?? [];
  if (stepList.length) {
    const ol = document.createElement("ol");
    ol.className = "setup-step-list";
    for (const step of stepList) ol.appendChild(el("li", "", step));
    steps.appendChild(ol);
  } else {
    steps.appendChild(el("p", "hint", "暂无准备步骤。"));
  }

  const keys = refs.remoteSetupKeys;
  clear(keys);
  const publicKeys = info?.public_keys ?? [];
  if (!publicKeys.length) {
    keys.appendChild(
      el(
        "p",
        "hint",
        "本机没有找到 SSH 公钥（~/.ssh/id_ed25519.pub、id_ecdsa.pub、id_rsa.pub）。请先在本机终端执行 ssh-keygen -t ed25519 生成密钥，再把公钥内容配置到 Windows 主机。",
      ),
    );
  } else {
    for (const key of publicKeys) {
      const item = el("div", "setup-key");
      const head = el("div", "setup-key-head");
      head.appendChild(el("span", "setup-key-path mono", key.path || ""));
      const copy = document.createElement("button");
      copy.type = "button";
      copy.className = "subtle";
      copy.textContent = "复制";
      copy.addEventListener("click", () => copyToClipboard(key.content || "", copy));
      head.appendChild(copy);
      item.appendChild(head);
      item.appendChild(el("pre", "setup-key-content", key.content || ""));
      keys.appendChild(item);
    }
  }

  const scripts = refs.remoteSetupScripts;
  clear(scripts);
  const scriptList = info?.scripts ?? [];
  if (!scriptList.length) {
    scripts.appendChild(el("p", "hint", "暂无脚本清单。"));
  } else {
    for (const script of scriptList) {
      const item = el("div", "setup-script");
      const head = el("div", "setup-script-head");
      head.appendChild(el("span", "setup-script-name mono", script.name || ""));
      const link = document.createElement("a");
      link.href = script.url || "#";
      link.download = script.name || "";
      link.textContent = "下载";
      head.appendChild(link);
      item.appendChild(head);
      item.appendChild(el("div", "setup-script-purpose", script.purpose || ""));
      scripts.appendChild(item);
    }
  }
}

async function submitRemoteConfig(event) {
  event.preventDefault();
  const host = refs.remoteHost.value.trim();
  const user = refs.remoteUser.value.trim();
  const port = Number.parseInt(refs.remotePort.value, 10);
  if (!host) {
    toast("请填写远程主机地址", "error");
    refs.remoteHost.focus();
    return;
  }
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    toast("SSH 端口需为 1-65535 的整数", "error");
    refs.remotePort.focus();
    return;
  }
  if (!user) {
    toast("请填写 SSH 用户名", "error");
    refs.remoteUser.focus();
    return;
  }
  refs.remoteSave.disabled = true;
  try {
    await api.saveRemote({ host, port, user });
    closeDialog(refs.remoteDialog);
    await runRemoteSync();
  } catch (err) {
    showError(err);
    refs.remoteSave.disabled = false;
  }
}

// 同步期间按钮进入忙碌态；后端出错时返回中文 error 字段，直接展示原文。
async function runRemoteSync() {
  if (state.remoteSyncing) return;
  state.remoteSyncing = true;
  const original = refs.remoteSync.textContent;
  refs.remoteSync.disabled = true;
  refs.remoteSync.textContent = "同步中…";
  try {
    const result = await api.syncRemote();
    if (result?.error) {
      toast(result.error, "error");
      return;
    }
    const total = result?.total ?? 0;
    const imported = result?.imported ?? 0;
    const updated = result?.updated ?? 0;
    toast(`同步完成：共 ${total} 台，新增 ${imported} 台，更新 ${updated} 台`, "success");
    await refreshVMs(true);
  } catch (err) {
    showError(err);
  } finally {
    state.remoteSyncing = false;
    refs.remoteSync.disabled = false;
    refs.remoteSync.textContent = original;
  }
}

/* ------------------------------ 全局设置 ------------------------------ */

const APP_SETTINGS_TABS = new Set(["ssh", "password", "server"]);

function switchAppSettingsTab(name) {
  const target = APP_SETTINGS_TABS.has(name) ? name : "ssh";
  for (const tab of refs.appSettingsTabs.querySelectorAll(".app-settings-tab")) {
    const active = tab.dataset.appTab === target;
    tab.classList.toggle("active", active);
    tab.setAttribute("aria-selected", active ? "true" : "false");
  }
  for (const panel of refs.appSettingsForm.querySelectorAll(".app-settings-panel")) {
    panel.hidden = panel.dataset.appPanel !== target;
  }
}

// 全局设置弹窗：打开时并行拉取设置与服务器信息；凭据永不回显，
// 只按后端的 *_set 布尔切换徽标与占位文案。
async function openAppSettings() {
  resetPasswordForm();
  switchAppSettingsTab("ssh");
  openDialog(refs.appSettingsDialog);
  // 主机列表读取完成前禁用保存：全量 PUT 语义下避免用空列表覆盖已存配置。
  refs.appSettingsSave.disabled = true;
  void loadAppSettings();
  void loadServerInfo();
}

function resetPasswordForm() {
  refs.appPwdOld.value = "";
  refs.appPwdNew.value = "";
  refs.appPwdConfirm.value = "";
}

async function loadAppSettings() {
  clear(refs.appSettingsHosts);
  refs.appSettingsHosts.appendChild(el("p", "hint", "读取中…"));
  try {
    const settings = await api.getSettings();
    renderSshHosts(Array.isArray(settings?.ssh_hosts) ? settings.ssh_hosts : []);
    refs.appSettingsSave.disabled = false;
  } catch (err) {
    showError(err);
    // 读取失败时保持保存禁用，防止误操作把已有配置清空。
    clear(refs.appSettingsHosts);
    refs.appSettingsHosts.appendChild(
      el("p", "hint", "SSH 主机配置读取失败，请关闭后重新打开设置。"),
    );
  }
}

// 服务器信息只读渲染：后端字段逐一映射中文标签，全部走 textContent。
async function loadServerInfo() {
  clear(refs.appServerInfo);
  refs.appServerInfo.appendChild(el("p", "hint", "读取中…"));
  try {
    const info = await api.serverInfo();
    const rows = [
      ["版本", info?.version],
      ["Go 版本", info?.go_version],
      ["平台", info?.platform],
      ["数据目录", info?.data_dir],
      ["虚拟机目录", info?.vms_dir],
      ["QEMU 路径", info?.qemu_path],
      ["QEMU 版本", info?.qemu_version],
      ["监听地址", info?.listen],
      ["运行时长", formatUptime(info?.uptime_s)],
    ];
    clear(refs.appServerInfo);
    for (const [label, value] of rows) {
      const row = el("div", "server-info-row");
      row.appendChild(el("span", "server-info-label", label));
      row.appendChild(el("span", "server-info-value mono", value || "—"));
      refs.appServerInfo.appendChild(row);
    }
  } catch {
    clear(refs.appServerInfo);
    refs.appServerInfo.appendChild(
      el("p", "hint", "服务器信息读取失败，请关闭后重新打开设置。"),
    );
  }
}

function sshField(labelText, control) {
  const field = el("label", "field", labelText);
  field.appendChild(control);
  return field;
}

function renderSshHosts(hosts) {
  clear(refs.appSettingsHosts);
  for (const host of hosts) {
    if (host && typeof host === "object") {
      refs.appSettingsHosts.appendChild(createSshHostRow(host));
    }
  }
  if (!refs.appSettingsHosts.querySelector(".ssh-host-row")) {
    refs.appSettingsHosts.appendChild(
      el("p", "hint ssh-hosts-empty", "尚未添加 SSH 主机，点击「新增主机」添加。"),
    );
  }
  renumberSshHostRows();
}

function renumberSshHostRows() {
  refs.appSettingsHosts.querySelectorAll(".ssh-host-row").forEach((row, index) => {
    const title = row.querySelector(".ssh-host-title");
    if (title) title.textContent = `主机 ${index + 1}`;
  });
}

// 单条 SSH 主机行：含连接字段、认证方式切换（密码 / 私钥）与凭据三态输入。
// 已保存条目的凭据输入框始终为空，placeholder 按 *_set 显示已配置与否。
function createSshHostRow(host = {}) {
  const id = typeof host.id === "string" && host.id ? host.id : "";
  const auth = host.auth === "key" ? "key" : "password";
  const passwordSet = Boolean(host.password_set);
  const privateKeySet = Boolean(host.private_key_set);
  const passphraseSet = Boolean(host.passphrase_set);

  const row = el("div", "ssh-host-row");
  if (id) row.dataset.hostId = id;
  // 记住已保存的凭据标记，保存时据此清除切换认证方式后的对侧旧密文。
  if (passwordSet) row.dataset.origPasswordSet = "1";
  if (privateKeySet) row.dataset.origPrivateKeySet = "1";
  if (passphraseSet) row.dataset.origPassphraseSet = "1";

  const head = el("div", "ssh-host-head");
  head.appendChild(el("span", "ssh-host-title", "主机"));
  const badges = el("div", "ssh-host-badges");
  const addBadge = (text, isSet) => {
    badges.appendChild(el("span", `ssh-host-badge${isSet ? " set" : ""}`, text));
  };
  addBadge(passwordSet ? "密码已保存" : "密码未设置", passwordSet);
  addBadge(privateKeySet ? "私钥已保存" : "私钥未设置", privateKeySet);
  if (passphraseSet) addBadge("口令已保存", true);
  if (!id) addBadge("未保存", false);
  head.appendChild(badges);
  const actions = el("div", "ssh-host-actions");
  const testButton = el("button", "ssh-host-test", "测试连接");
  testButton.type = "button";
  const removeButton = el("button", "ssh-host-remove danger", "删除");
  removeButton.type = "button";
  actions.append(testButton, removeButton);
  head.appendChild(actions);
  row.appendChild(head);

  const grid = el("div", "grid2");
  const ipInput = el("input", "ssh-host-ip");
  ipInput.type = "text";
  ipInput.maxLength = 64;
  ipInput.autocomplete = "off";
  ipInput.spellcheck = false;
  ipInput.placeholder = "例如 192.168.1.69";
  ipInput.value = host.ip ?? "";
  grid.appendChild(sshField("IP 地址", ipInput));

  const portInput = el("input", "ssh-host-port");
  portInput.type = "number";
  portInput.min = "1";
  portInput.max = "65535";
  portInput.step = "1";
  portInput.placeholder = "22";
  portInput.value = Number.isInteger(host.port) && host.port > 0 ? String(host.port) : "";
  grid.appendChild(sshField("端口", portInput));

  const userInput = el("input", "ssh-host-user");
  userInput.type = "text";
  userInput.maxLength = 64;
  userInput.autocomplete = "off";
  userInput.spellcheck = false;
  userInput.placeholder = "例如 root";
  userInput.value = host.user ?? "";
  grid.appendChild(sshField("用户名", userInput));

  const authSelect = el("select", "ssh-host-auth");
  for (const [value, label] of [["password", "账号密码"], ["key", "私钥"]]) {
    const option = el("option", "", label);
    option.value = value;
    authSelect.appendChild(option);
  }
  authSelect.value = auth;
  grid.appendChild(sshField("认证方式", authSelect));
  row.appendChild(grid);

  const passwordSection = el("div", "ssh-host-auth-section");
  const passwordInput = el("input", "ssh-host-password");
  passwordInput.type = "password";
  passwordInput.autocomplete = "new-password";
  passwordInput.spellcheck = false;
  passwordInput.placeholder = passwordSet ? "已配置——留空保持不变" : "未设置";
  passwordSection.appendChild(sshField("密码", passwordInput));
  const passwordClear = el("input", "ssh-host-password-clear");
  passwordClear.type = "checkbox";
  const passwordClearLabel = el("label", "check");
  passwordClearLabel.append(passwordClear, el("span", "", "清除已保存凭据"));
  passwordSection.appendChild(passwordClearLabel);
  row.appendChild(passwordSection);

  const keySection = el("div", "ssh-host-auth-section");
  const keyInput = el("textarea", "ssh-host-private-key");
  keyInput.rows = 4;
  keyInput.spellcheck = false;
  keyInput.placeholder = privateKeySet
    ? "已配置——留空保持不变（可粘贴新私钥或选择文件覆盖）"
    : "粘贴私钥内容，或选择私钥文件";
  keySection.appendChild(sshField("私钥内容", keyInput));

  const fileInput = el("input", "ssh-host-key-file");
  fileInput.type = "file";
  keySection.appendChild(sshField("选择私钥文件", fileInput));
  const fileHint = el("p", "hint ssh-host-key-file-hint", "");
  fileHint.hidden = true;
  keySection.appendChild(fileHint);

  const passphraseInput = el("input", "ssh-host-passphrase");
  passphraseInput.type = "password";
  passphraseInput.autocomplete = "new-password";
  passphraseInput.spellcheck = false;
  passphraseInput.placeholder = passphraseSet ? "已配置——留空保持不变" : "未设置";
  keySection.appendChild(sshField("私钥口令（可选）", passphraseInput));

  const keyClear = el("input", "ssh-host-key-clear");
  keyClear.type = "checkbox";
  const keyClearLabel = el("label", "check");
  keyClearLabel.append(keyClear, el("span", "", "清除已保存凭据（私钥与口令）"));
  keySection.appendChild(keyClearLabel);
  row.appendChild(keySection);

  const syncAuth = () => {
    const isKey = authSelect.value === "key";
    passwordSection.hidden = isKey;
    keySection.hidden = !isKey;
  };
  authSelect.addEventListener("change", syncAuth);
  syncAuth();

  // 私钥文件只在浏览器本地读成文本填入 textarea，不在保存前上传。
  fileInput.addEventListener("change", () => {
    const file = fileInput.files && fileInput.files[0];
    if (!file) {
      fileHint.hidden = true;
      fileHint.textContent = "";
      return;
    }
    const reader = new FileReader();
    reader.onload = () => {
      keyInput.value = typeof reader.result === "string" ? reader.result : "";
      fileHint.hidden = false;
      fileHint.textContent = `已读取私钥文件：${file.name}`;
    };
    reader.onerror = () => {
      toast(`读取私钥文件失败：${file.name}`, "error");
    };
    reader.readAsText(file);
  });

  testButton.addEventListener("click", () => submitSshTest(row, testButton));
  removeButton.addEventListener("click", () => {
    row.remove();
    if (!refs.appSettingsHosts.querySelector(".ssh-host-row")) {
      refs.appSettingsHosts.appendChild(
        el("p", "hint ssh-hosts-empty", "尚未添加 SSH 主机，点击「新增主机」添加。"),
      );
    }
    renumberSshHostRows();
  });

  return row;
}

function addSshHostRow() {
  const empty = refs.appSettingsHosts.querySelector(".ssh-hosts-empty");
  if (empty) empty.remove();
  const row = createSshHostRow({});
  refs.appSettingsHosts.appendChild(row);
  renumberSshHostRows();
  row.querySelector(".ssh-host-ip")?.focus();
  row.scrollIntoView?.({ block: "nearest" });
}

function readSshHostRow(row) {
  return {
    id: row.dataset.hostId || "",
    ip: row.querySelector(".ssh-host-ip").value.trim(),
    portText: row.querySelector(".ssh-host-port").value.trim(),
    user: row.querySelector(".ssh-host-user").value.trim(),
    auth: row.querySelector(".ssh-host-auth").value === "key" ? "key" : "password",
    password: row.querySelector(".ssh-host-password").value,
    passwordClear: row.querySelector(".ssh-host-password-clear").checked,
    privateKey: row.querySelector(".ssh-host-private-key").value,
    passphrase: row.querySelector(".ssh-host-passphrase").value,
    keyClear: row.querySelector(".ssh-host-key-clear").checked,
  };
}

// 私钥文本保留结尾换行，避免去掉 END 行后的换行导致 PEM 解析失败。
function privateKeyFromTextarea(text) {
  const trimmed = String(text ?? "").trim();
  return trimmed ? `${trimmed}\n` : "";
}

// 空端口返回 null（后端按默认 22 处理）；非法输入返回 { ok: false }。
function parseSshPortText(text) {
  if (!text) return { ok: true, port: null };
  if (!/^\d+$/.test(text)) return { ok: false, port: null };
  const port = Number(text);
  if (port < 1 || port > 65535) return { ok: false, port: null };
  return { ok: true, port };
}

// 收集所有主机行并转成 PUT /api/settings 的 ssh_hosts 数组；
// 校验失败返回 null 并已提示、切回 SSH 主机页签。
function collectSshHosts() {
  const rows = refs.appSettingsHosts.querySelectorAll(".ssh-host-row");
  const hosts = [];
  for (const row of rows) {
    const data = readSshHostRow(row);
    if (!data.ip) {
      switchAppSettingsTab("ssh");
      toast("请填写 SSH 主机的 IP 地址", "error");
      row.querySelector(".ssh-host-ip").focus();
      return null;
    }
    const parsedPort = parseSshPortText(data.portText);
    if (!parsedPort.ok) {
      switchAppSettingsTab("ssh");
      toast("SSH 端口需为 1-65535 的整数", "error");
      row.querySelector(".ssh-host-port").focus();
      return null;
    }
    const payload = { ip: data.ip, user: data.user, auth: data.auth };
    if (data.id) payload.id = data.id;
    if (parsedPort.port !== null) payload.port = parsedPort.port;
    // 凭据三态：勾选清除传 ""，输入非空传新值，否则不传=保留原凭据。
    // 切换认证方式后显式清除对侧旧密文（password 模式清私钥/口令，key
    // 模式清密码），避免保存后磁盘上仍残留另一种认证方式的旧凭据。
    if (data.auth === "password") {
      if (row.dataset.origPrivateKeySet === "1" || row.dataset.origPassphraseSet === "1") {
        payload.private_key = "";
        payload.passphrase = "";
      }
      if (data.passwordClear) payload.password = "";
      else if (data.password) payload.password = data.password;
    } else {
      if (row.dataset.origPasswordSet === "1") payload.password = "";
      if (data.keyClear) {
        payload.private_key = "";
        payload.passphrase = "";
      } else {
        const privateKey = privateKeyFromTextarea(data.privateKey);
        if (privateKey) payload.private_key = privateKey;
        if (data.passphrase) payload.passphrase = data.passphrase;
      }
    }
    hosts.push(payload);
  }
  return hosts;
}

async function submitAppSettings(event) {
  event.preventDefault();
  // 「登录密码」页签内按回车也会触发本表单 submit；此时不能保存 SSH 主机，
  // 提示使用「修改密码」按钮，避免误触全量保存。
  const activeTab = refs.appSettingsTabs.querySelector(".app-settings-tab.active")?.dataset.appTab;
  if (activeTab === "password") {
    toast("请在「登录密码」页签点击「修改密码」按钮", "error");
    return;
  }
  // 初始读取未完成或读取失败时保存保持禁用，避免用空列表覆盖已存主机。
  if (refs.appSettingsSave.disabled) return;
  const hosts = collectSshHosts();
  if (!hosts) return;
  refs.appSettingsSave.disabled = true;
  try {
    const saved = await api.saveSettings(hosts);
    toast("设置已保存", "success");
    if (Array.isArray(saved?.ssh_hosts)) renderSshHosts(saved.ssh_hosts);
    else void loadAppSettings();
  } catch (err) {
    showError(err);
  } finally {
    refs.appSettingsSave.disabled = false;
  }
}

// 登录密码页签的「修改密码」：校验三项后调 /api/auth/password。
async function submitPasswordChange() {
  const oldPwd = refs.appPwdOld.value;
  const newPwd = refs.appPwdNew.value;
  const confirmPwd = refs.appPwdConfirm.value;
  if (!oldPwd) {
    toast("修改登录密码需要先输入当前密码", "error");
    refs.appPwdOld.focus();
    return;
  }
  if (!newPwd) {
    toast("请输入新密码", "error");
    refs.appPwdNew.focus();
    return;
  }
  if (newPwd !== confirmPwd) {
    toast("两次输入的新密码不一致", "error");
    refs.appPwdConfirm.focus();
    return;
  }
  refs.btnAppPwdChange.disabled = true;
  try {
    await api.changePassword({ old_password: oldPwd, new_password: newPwd });
    toast("密码已修改", "success");
    resetPasswordForm();
  } catch (err) {
    showError(err);
  } finally {
    refs.btnAppPwdChange.disabled = false;
  }
}

// 测试客户机 SSH 连接：已保存条目带 host_id（未重新输入的凭据由后端回落
// 已保存值），未保存新行用临时字段；勾选清除时明确按无凭据测试。
async function submitSshTest(row, button) {
  const data = readSshHostRow(row);
  if (!data.ip) {
    switchAppSettingsTab("ssh");
    toast("请填写要测试的客户机 IP", "error");
    row.querySelector(".ssh-host-ip").focus();
    return;
  }
  const parsedPort = parseSshPortText(data.portText);
  if (!parsedPort.ok) {
    switchAppSettingsTab("ssh");
    toast("SSH 端口需为 1-65535 的整数", "error");
    row.querySelector(".ssh-host-port").focus();
    return;
  }
  const body = { ip: data.ip, user: data.user, auth: data.auth };
  if (parsedPort.port !== null) body.port = parsedPort.port;
  const clearing = data.auth === "password" ? data.passwordClear : data.keyClear;
  if (data.id && !clearing) body.host_id = data.id;
  if (data.auth === "password") {
    if (data.passwordClear) body.password = "";
    else if (data.password) body.password = data.password;
  } else if (data.keyClear) {
    body.private_key = "";
    body.passphrase = "";
  } else {
    const privateKey = privateKeyFromTextarea(data.privateKey);
    if (privateKey) body.private_key = privateKey;
    if (data.passphrase) body.passphrase = data.passphrase;
  }
  const original = button.textContent;
  button.disabled = true;
  button.textContent = "测试中…";
  try {
    const result = await api.sshTest(body);
    if (result?.ok) toast(result.message || "SSH 连接成功", "success");
    else toast(result?.message || "SSH 连接失败", "error");
  } catch (err) {
    showError(err);
  } finally {
    button.disabled = false;
    button.textContent = original;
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
  refs.btnGroups.addEventListener("click", openGroupsDialog);
  refs.groupsSave.addEventListener("click", saveGroupsDialog);
  refs.btnAddDisk.addEventListener("click", addDiskClick);
  refs.btnAddNetwork.addEventListener("click", addNetworkClick);
  refs.createForm.addEventListener("submit", submitCreate);
  refs.createProfile.addEventListener("change", applyProfileSelection);
  refs.createISOScan.addEventListener("click", scanCreateISOs);
  refs.importScan.addEventListener("click", scanImport);
  refs.importSelected.addEventListener("click", submitImport);
  refs.remoteSync.addEventListener("click", onRemoteSyncClick);
  refs.remoteForm.addEventListener("submit", submitRemoteConfig);
  refs.btnAppSettings.addEventListener("click", openAppSettings);
  refs.appSettingsForm.addEventListener("submit", submitAppSettings);
  refs.appSettingsTabs.addEventListener("click", (event) => {
    const tab = event.target.closest("[data-app-tab]");
    if (tab) switchAppSettingsTab(tab.dataset.appTab);
  });
  refs.btnSshHostAdd.addEventListener("click", addSshHostRow);
  refs.btnAppPwdChange.addEventListener("click", submitPasswordChange);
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

// 页面打开/回到前台时静默触发一次远程探针刷新；未配置远程主机时后端返回
// 400，按失败静默处理，不弹错。服务端另有 30 秒后台刷新兜底。
const refreshRemoteQuiet = createRemoteRefresher(
  () => api.refreshRemote(),
  () => refreshVMs(),
);

// 系统信息（默认路径、剩余空间等）只在真正需要时获取并缓存；首屏不再
// 请求 /api/system，避免启动时的版本探测拖慢列表首屏。失败向上抛出，由调用
// 方决定是否降级。
async function ensureSystem() {
  if (state.system) return state.system;
  state.system = await api.system();
  return state.system;
}

async function init() {
  applyTheme(localStorage.getItem("qm-theme") || "system");
  initSidebarResizer();
  bindEvents();
  const [health, vms] = await Promise.allSettled([api.health(), api.listVMs()]);
  if (health.status === "rejected") setConn(false);
  if (vms.status === "fulfilled") applyVMs(vms.value);
  else setConn(false);

  state.listTimer = setInterval(() => {
    if (!document.hidden) refreshVMs();
  }, 2000);

  void refreshRemoteQuiet();
  // 切回标签页时也刷新一次；10 秒节流避免反复切换时频繁请求。
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) void refreshRemoteQuiet(10000);
  });
}

init();
