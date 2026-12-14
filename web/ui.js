// Pure rendering helpers shared by app.js. No user data ever goes through
// innerHTML; callers pass text to textContent or attributes only.

export function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined && text !== null) node.textContent = String(text);
  return node;
}

export function statusMeta(vm) {
  if (!vm) return { label: "未知", dot: "unknown" };
  if (vm.blocked) return { label: "已禁用", dot: "blocked" };
  switch (vm.state) {
    case "running":
      return { label: "运行中", dot: "running" };
    case "starting":
      return { label: "启动中", dot: "starting" };
    case "stopping":
      return { label: "停止中", dot: "stopping" };
    case "error":
      return { label: "错误", dot: "error" };
    case "external":
      return { label: "外部占用", dot: "external" };
    default:
      return { label: "已停止", dot: "stopped" };
  }
}

export function stateSupports(vm) {
  const stopped = !vm || vm.state === "stopped" || vm.state === "error";
  const running = vm && vm.state === "running";
  return {
    stopped,
    running,
    external: vm && vm.state === "external",
    busy: vm && (vm.state === "starting" || vm.state === "stopping"),
  };
}

export function formatBytes(n) {
  if (!Number.isFinite(n) || n <= 0) return "0 B";
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let value = n;
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit += 1;
  }
  const digits = value >= 100 || unit === 0 ? 0 : value >= 10 ? 1 : 2;
  return `${value.toFixed(digits)} ${units[unit]}`;
}

export function formatUptime(seconds) {
  if (!Number.isFinite(seconds) || seconds <= 0) return "—";
  const total = Math.floor(seconds);
  const days = Math.floor(total / 86400);
  const hours = Math.floor((total % 86400) / 3600);
  const minutes = Math.floor((total % 3600) / 60);
  const secs = total % 60;
  if (days > 0) return `${days} 天 ${hours} 小时`;
  if (hours > 0) return `${hours} 小时 ${minutes} 分`;
  if (minutes > 0) return `${minutes} 分 ${secs} 秒`;
  return `${secs} 秒`;
}

export function shortID(id) {
  return id ? id.slice(0, 8) : "";
}

export function toast(message, kind = "info", code = "") {
  const container = document.getElementById("toasts");
  if (!container) return;
  const box = el("div", `toast ${kind}`);
  if (kind === "error" && code) {
    const codeEl = el("span", "toast-code", code);
    box.appendChild(codeEl);
  }
  box.appendChild(el("span", "toast-text", message));
  container.appendChild(box);
  while (container.children.length > 5) container.firstElementChild.remove();
  const ttl = kind === "error" ? 8000 : kind === "success" ? 5000 : 4000;
  globalThis.setTimeout(() => box.remove(), ttl);
}

export function clear(node) {
  while (node && node.firstChild) node.removeChild(node.firstChild);
}

export function openDialog(dialog) {
  if (!dialog) return;
  if (typeof dialog.showModal === "function") {
    if (!dialog.open) dialog.showModal();
  } else {
    dialog.setAttribute("open", "");
  }
}

export function closeDialog(dialog) {
  if (!dialog) return;
  if (typeof dialog.close === "function" && dialog.open) dialog.close();
  else dialog.removeAttribute("open");
}
