// In-memory rolling line chart for per-VM resource usage, drawn on a plain
// <canvas> with zero dependencies. No persistence anywhere: buffers live in
// this module only and die with the page (页面刷新即清零). Never add browser
// storage APIs (local/session storage, IndexedDB) or any network sync here.
//
// Data model (per VM):
//   buffers[vmId] = [{at, cpu, read, write, unknown, sampledAt}, ...], appended
//   once per ~2 s poll (duplicates of the same sample are dropped before push).
//   at is the backend sampled_at timestamp in ms; when it cannot be parsed the
//   append time is used so the point still has a place on the time axis.
//   null means "unknown in this sample" and is drawn as a line gap, never as
//   zero — the backend contract says unknown must not fake a value. The caller
//   pushes an all-null sample when stats are missing so the gap is explicit.
//   Only the last 5 minutes are visible; older points stay buffered but are
//   not drawn, so the screen always shows a fixed recent window. The window
//   falls back to the newest sample when every point predates now-5min.
//
// One plot, dual axes: CPU percent on the left, disk read/write rate on the
// right (both disk series share the rate axis). CPU uses a 0-100% scale by
// default (100% = one core). When the visible peak exceeds 90.9% the axis
// expands by 1.1x and a dashed 100% reference line is drawn, because a
// multi-core guest can legitimately exceed one core.
//
// MAX_POINTS only bounds memory on extreme long sessions (~11 h at the 2 s
// cadence); past the cap the OLDEST points are dropped, no reset, no clearing.

const MAX_POINTS = 20000;
const WINDOW_MS = 5 * 60 * 1000;
const WINDOW_SECONDS = WINDOW_MS / 1000;
// 5 分钟 @ 2 秒采样 = 150 点。操作触发的额外渲染可能让窗口内点数变多，
// 再按点数封顶，保证每次绘制的代价恒定。
const WINDOW_POINTS = 150;
// 左右刻度槽：左槽放 CPU 百分比、右槽放磁盘速率；绘图区严格落在两槽之间，
// 刻度文字与网格线都不越界。
const CPU_AXIS_W = 56;
const RATE_AXIS_W = 72;
const PLOT_TOP = 6;
const TIME_AXIS_H = 18;

const buffers = new Map();

// Only the chart card of the currently selected VM is mounted at a time; app.js
// keeps it alive across polls and only rebuilds it when its structure changes.
let active = null; // { host, canvas, ctx, vmId, observer }
let listenersBound = false;

function bindGlobalListeners() {
  if (listenersBound) return;
  listenersBound = true;
  globalThis.addEventListener("resize", draw);
  // While the tab is hidden samples keep being collected into the buffer, but
  // painting pauses; on return we repaint once from the buffer.
  globalThis.document.addEventListener("visibilitychange", () => {
    if (!document.hidden) draw();
  });
}

// Mount a canvas into `host` and bind it to one VM's buffer. Called on the
// first overview render and again only when the chart card is rebuilt; drawing
// is a full repaint from the buffer, so the visible history survives a rebuild.
//
// Why observe the host itself: it can go from 0px (detail pane hidden, split
// view resize, automated viewport) back to a real size without a window resize
// event. Without this the 2 s poll rebuilds the chart at 0 width, draw() bails
// out, and nothing ever repaints once space returns.
export function initChart(host, vmId = null) {
  if (!host) return;
  if (active?.observer) active.observer.disconnect();
  const canvas = document.createElement("canvas");
  host.appendChild(canvas);
  active = { host, canvas, ctx: canvas.getContext("2d"), vmId, observer: null };
  if (typeof globalThis.ResizeObserver === "function") {
    active.observer = new globalThis.ResizeObserver((entries) => {
      const rect = entries[entries.length - 1]?.contentRect;
      if (!rect || rect.width < 40 || rect.height < 40) return;
      draw();
    });
    active.observer.observe(host);
  }
  bindGlobalListeners();
  draw();
}

// stats: {cpu, read, write, sampled_at} where cpu is percent (100 = one core)
// and read/write are bytes per second. Passing null records an explicit
// unknown sample: the line must break instead of bridging across the gap.
// The public signature stays pushSample(vmId, stats).
// Same-sample dedup: app.js may feed one poll's stats more than once (chart
// mount plus a clipboard-triggered re-render), or keep passing null while the
// VM stays without stats. Repeating the same sampled_at must neither append a
// duplicate point nor redraw. A repeated null adds no point but advances the
// trailing unknown marker to "now" and redraws, so once the VM stops the
// rolling 5-minute window slides the old running data out and the chart shows
// the empty state.
export function pushSample(vmId, stats) {
  if (!vmId) return;
  let buffer = buffers.get(vmId);
  if (!buffer) {
    buffer = [];
    buffers.set(vmId, buffer);
  }
  const last = buffer.length ? buffer[buffer.length - 1] : null;
  const unknownSample = stats === null || stats === undefined;
  const rawAt =
    !unknownSample && typeof stats === "object" ? stats.sampled_at : undefined;
  if (unknownSample) {
    if (last && last.unknown) {
      // Keep the trailing gap marker pinned to the current time without
      // appending a point; this lets the rolling window age out pre-stop
      // samples instead of freezing the chart on the last running data.
      last.at = Date.now();
      draw();
      return;
    }
  } else if (
    last &&
    !last.unknown &&
    rawAt !== undefined &&
    rawAt !== null &&
    last.sampledAt === rawAt
  ) {
    return;
  }
  const sample = stats && typeof stats === "object" ? stats : {};
  const parsedAt = typeof rawAt === "number" ? rawAt : Date.parse(rawAt ?? "");
  buffer.push({
    at: Number.isFinite(parsedAt) && parsedAt > 0 ? parsedAt : Date.now(),
    cpu: Number.isFinite(sample.cpu) ? sample.cpu : null,
    read: Number.isFinite(sample.read) ? sample.read : null,
    write: Number.isFinite(sample.write) ? sample.write : null,
    unknown: unknownSample,
    sampledAt: rawAt ?? null,
  });
  // Cap reached: drop the oldest points. Deliberate loss of history beyond
  // ~11 h so an idle long-lived tab cannot grow without bound.
  if (buffer.length > MAX_POINTS) buffer.splice(0, buffer.length - MAX_POINTS);
  if (active && !active.vmId) active.vmId = vmId;
  draw();
}

// Visible window. Cold start: from the first sample at the left edge, with the
// window growing as data arrives, so the line fills the plot left-to-right
// instead of hugging the right edge. Once the buffer spans 5 minutes, switch to
// the rolling window [now-5min, now] and push old points off the left edge.
// When every sample predates now-5min (browser/server clock skew) the rolling
// window ends at the newest sample so an old-but-valid buffer still renders.
// Points are sorted by time because app.js may push a received-time null
// between server-timed samples.
function visibleWindow(buffer, now = Date.now()) {
  let earliestAt = null;
  let latestAt = null;
  for (const point of buffer) {
    if (latestAt === null || point.at > latestAt) latestAt = point.at;
    if (earliestAt === null || point.at < earliestAt) earliestAt = point.at;
  }
  if (latestAt === null) {
    return { start: now - WINDOW_MS, end: now, points: [] };
  }
  let start;
  let end;
  if (latestAt - earliestAt < WINDOW_MS) {
    start = earliestAt;
    end = Math.max(now, latestAt, earliestAt + 1000);
  } else {
    const hasRecent = latestAt >= now - WINDOW_MS;
    end = hasRecent ? Math.max(now, latestAt) : latestAt;
    start = end - WINDOW_MS;
  }
  const points = [];
  for (const point of buffer) {
    if (point.at >= start && point.at <= end) points.push(point);
  }
  points.sort((a, b) => a.at - b.at);
  return { start, end, points: points.slice(-WINDOW_POINTS) };
}

function readPalette(host) {
  const style = globalThis.getComputedStyle(host);
  const value = (name, fallback) => style.getPropertyValue(name).trim() || fallback;
  return {
    cpu: value("--accent", "#2563eb"),
    read: value("--ok", "#16a34a"),
    write: value("--warn", "#d97706"),
    grid: value("--border", "#d9dee7"),
    text: value("--muted", "#667085"),
  };
}

function percentText(value) {
  return Number.isFinite(value) ? `${value.toFixed(1)}%` : "未知";
}

// Same base-1024 ladder as ui.js formatBytes, with a per-second suffix. Never
// label 1024-based values as "KB" — the app reports KiB/MiB/GiB everywhere.
// The unit is chosen from the ROUNDED value, so 1023.9 B/s becomes
// "1.00 KiB/s" instead of the impossible "1024 B/s". Below 10 B/s keep one
// decimal (0.4 B/s must stay 0.4, not 0); from 10 B/s up use integers; KiB and
// above keep the 2/1/0 decimal ladder.
function rateText(value) {
  if (!Number.isFinite(value) || value < 0) return "未知";
  if (value === 0) return "0 B/s";
  const units = ["B/s", "KiB/s", "MiB/s", "GiB/s"];
  let scaled = value;
  let unit = 0;
  for (;;) {
    let digits =
      unit === 0 ? (scaled < 10 ? 1 : 0) : scaled >= 100 ? 0 : scaled >= 10 ? 1 : 2;
    let rounded = Number(scaled.toFixed(digits));
    // Rounding 9.96 to one decimal yields 10.0: switch to the integer rule so
    // the displayed value still matches ">= 10 uses integers".
    if (unit === 0 && digits === 1 && rounded >= 10) {
      digits = 0;
      rounded = Number(scaled.toFixed(0));
    }
    if (rounded < 1024 || unit === units.length - 1) {
      return `${rounded.toFixed(digits)} ${units[unit]}`;
    }
    scaled = rounded / 1024;
    unit += 1;
  }
}

// Auto scale for the rate axis: smallest 1/2/5*10^k ceiling above the data.
function niceCeiling(value) {
  if (!Number.isFinite(value) || value <= 0) return 1;
  const base = 10 ** Math.floor(Math.log10(value));
  for (const factor of [1, 2, 5, 10]) {
    if (factor * base >= value) return factor * base;
  }
  return 10 * base;
}

function clockText(ms) {
  const date = new Date(ms);
  const pad = (part) => String(part).padStart(2, "0");
  return `${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
}

// Per-series latest/peak over the same visible window the canvas draws, for
// the DOM legend. latest follows the newest sample (null when that sample is a
// disconnect gap); peak is the largest finite value in the window.
function seriesValues(points, key, format) {
  let latest = null;
  if (points.length) {
    const value = points[points.length - 1][key];
    latest = Number.isFinite(value) ? value : null;
  }
  let peak = null;
  for (const point of points) {
    const value = point[key];
    if (Number.isFinite(value) && (peak === null || value > peak)) peak = value;
  }
  return { latest, peak, latestText: format(latest), peakText: format(peak) };
}

export function seriesSummary(vmId) {
  const buffer = (vmId && buffers.get(vmId)) || [];
  const { points } = visibleWindow(buffer);
  return {
    cpu: seriesValues(points, "cpu", percentText),
    read: seriesValues(points, "read", rateText),
    write: seriesValues(points, "write", rateText),
    samples: points.length,
    windowSeconds: WINDOW_SECONDS,
  };
}

// One plot area for all three series. The left gutter carries CPU percent
// ticks, the right gutter the shared disk-rate ticks; both sit outside the
// plot so no line or grid stroke can cover a tick. CPU range grows past 100%
// when the host process uses more than one core, with a dashed 100% line.
function draw() {
  if (!active || document.hidden) return;
  const { host, canvas, ctx } = active;
  const width = host.clientWidth;
  const height = host.clientHeight;
  if (width < 40 || height < 40) return;

  // Backing store follows devicePixelRatio; the CSS box stays at 100%.
  const dpr = globalThis.devicePixelRatio || 1;
  const pixelWidth = Math.round(width * dpr);
  const pixelHeight = Math.round(height * dpr);
  if (canvas.width !== pixelWidth || canvas.height !== pixelHeight) {
    canvas.width = pixelWidth;
    canvas.height = pixelHeight;
  }
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  ctx.clearRect(0, 0, width, height);

  const palette = readPalette(host);
  const buffer = active.vmId ? buffers.get(active.vmId) ?? [] : [];
  const view = visibleWindow(buffer);
  const points = view.points;

  const hasData = points.some(
    (point) => point.cpu !== null || point.read !== null || point.write !== null,
  );
  if (!hasData) {
    ctx.fillStyle = palette.text;
    ctx.font = "12px system-ui, sans-serif";
    ctx.textAlign = "center";
    ctx.textBaseline = "middle";
    ctx.fillText("最近 5 分钟无采样数据 · 运行后随轮询开始采集", width / 2, height / 2);
    return;
  }

  const peakOf = (key) => {
    let peak = null;
    for (const point of points) {
      const value = point[key];
      if (Number.isFinite(value) && (peak === null || value > peak)) peak = value;
    }
    return peak;
  };

  // CPU can exceed 100% on multi-core hosts (one core = 100%); round the scale
  // up to whole hundreds so ticks read 0/50/100 or 0/100/200 instead of odd
  // values like 132%.
  const cpuPeak = peakOf("cpu") ?? 0;
  const cpuMax = Math.max(100, Math.ceil((cpuPeak * 1.1) / 100) * 100);

  // Disk read and write share one rate axis; the 1 KiB/s floor keeps the three
  // ticks distinct and unit-bearing even when both series are quiet.
  const rateMax = niceCeiling(
    Math.max(peakOf("read") ?? 0, peakOf("write") ?? 0, 1024),
  );

  // Gutters are reserved on both sides; the plot never extends under them.
  const plotLeft = CPU_AXIS_W;
  const plotRight = width - RATE_AXIS_W;
  const plotTop = PLOT_TOP;
  const plotBottom = height - TIME_AXIS_H;
  const plotW = plotRight - plotLeft;
  const plotH = plotBottom - plotTop;
  if (plotW < 24 || plotH < 24) return;

  // Inset the time mapping by 2px on both sides so the newest dot is not cut
  // in half by the clip rectangle. The span is view.end-view.start, not a
  // fixed 5 minutes: during cold start the window is shorter.
  const span = Math.max(view.end - view.start, 1);
  const xAt = (at) => {
    const ratio = (Math.min(Math.max(at, view.start), view.end) - view.start) / span;
    return plotLeft + 2 + ratio * Math.max(plotW - 4, 1);
  };
  const cpuY = (value) => plotTop + (1 - value / cpuMax) * plotH;
  const rateY = (value) =>
    plotTop + (1 - Math.min(Math.max(value, 0), rateMax) / rateMax) * plotH;

  const cpuTicks = [
    [cpuMax, `${Math.round(cpuMax)}%`],
    [cpuMax / 2, `${Math.round(cpuMax / 2)}%`],
    [0, "0%"],
  ];
  const rateTicks = [
    [rateMax, rateText(rateMax)],
    [rateMax / 2, rateText(rateMax / 2)],
    [0, rateText(0)],
  ];

  // Horizontal grid at the shared 0/50/100 fractions; drawn once for both axes.
  ctx.lineWidth = 1;
  ctx.strokeStyle = palette.grid;
  for (const [value] of cpuTicks) {
    const y = cpuY(value);
    ctx.beginPath();
    ctx.moveTo(plotLeft, y);
    ctx.lineTo(plotRight, y);
    ctx.stroke();
  }

  // Left ticks carry CPU percent in the CPU line color. The right axis serves
  // both disk series equally, so it stays neutral instead of borrowing the read
  // green (which would imply it belongs to that line only).
  ctx.font = "10px ui-monospace, monospace";
  ctx.textBaseline = "middle";
  ctx.textAlign = "right";
  ctx.fillStyle = palette.cpu;
  for (const [value, label] of cpuTicks) {
    ctx.fillText(label, plotLeft - 8, cpuY(value));
  }
  ctx.textAlign = "left";
  ctx.fillStyle = palette.text;
  for (const [value, label] of rateTicks) {
    ctx.fillText(label, plotRight + 8, rateY(value));
  }

  // Single clip for all three series: no line or marker may spill over either
  // axis gutter or the time axis.
  ctx.save();
  ctx.beginPath();
  ctx.rect(plotLeft, plotTop, plotW, plotH);
  ctx.clip();

  if (cpuMax > 100) {
    const y = cpuY(100);
    ctx.save();
    ctx.strokeStyle = palette.text;
    ctx.lineWidth = 1;
    ctx.setLineDash([4, 3]);
    ctx.beginPath();
    ctx.moveTo(plotLeft, y);
    ctx.lineTo(plotRight, y);
    ctx.stroke();
    ctx.restore();
    ctx.fillStyle = palette.text;
    ctx.font = "10px ui-monospace, monospace";
    ctx.textAlign = "left";
    if (y - plotTop < 14) {
      ctx.textBaseline = "top";
      ctx.fillText("100%（1 vCPU）", plotLeft + 6, y + 3);
    } else {
      ctx.textBaseline = "bottom";
      ctx.fillText("100%（1 vCPU）", plotLeft + 6, y - 3);
    }
  }

  const series = [
    { key: "cpu", color: palette.cpu, yAt: cpuY },
    { key: "read", color: palette.read, yAt: rateY },
    { key: "write", color: palette.write, yAt: rateY },
  ];
  for (const line of series) {
    // The line itself; null values lift the pen instead of dropping to zero.
    ctx.strokeStyle = line.color;
    ctx.lineWidth = 1.5;
    ctx.beginPath();
    let pen = false;
    let lastX = null;
    let lastY = null;
    for (const point of points) {
      const value = point[line.key];
      if (value === null) {
        pen = false;
        continue;
      }
      const x = xAt(point.at);
      const y = line.yAt(value);
      if (pen) ctx.lineTo(x, y);
      else {
        ctx.moveTo(x, y);
        pen = true;
      }
      lastX = x;
      lastY = y;
    }
    ctx.stroke();

    // Solid dot on the newest known value: a single visible sample still has
    // a click target, and a series ending in a gap shows where it broke.
    if (lastX !== null && lastY !== null) {
      ctx.fillStyle = line.color;
      ctx.beginPath();
      ctx.arc(lastX, lastY, 2.5, 0, Math.PI * 2);
      ctx.fill();
    }
  }
  ctx.restore();

  // Shared time axis under the plot: window start / middle / end.
  const axisMid = plotLeft + plotW / 2;
  const axisY = height - 5;
  ctx.font = "10px ui-monospace, monospace";
  ctx.fillStyle = palette.text;
  ctx.textBaseline = "alphabetic";
  ctx.textAlign = "left";
  ctx.fillText(clockText(view.start), plotLeft, axisY);
  ctx.textAlign = "center";
  ctx.fillText(clockText(view.start + span / 2), axisMid, axisY);
  ctx.textAlign = "right";
  ctx.fillText(clockText(view.end), plotRight, axisY);
}
