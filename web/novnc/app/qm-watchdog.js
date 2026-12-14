/*
 * QEMU 11.1.x VNC 卡顿 / 残影的客户端侧自愈看门狗。
 *
 * 背景（上游缺陷）：QEMU 11.1.x 的 VNC 在显示切换（pageflip）时会中止在飞的更新
 * job，且没有把被清掉的区域重新置脏——客户端画面会永久残影；若中止瞬间客户端恰好
 * 有新请求在途，job_update 会悬挂，vnc_should_update() 之后拒绝该客户端的一切更新，
 * 表现为画面冻结、只能重连恢复。修复 commit b444a702a8 目前只在 QEMU master，
 * 11.1.0 与 11.1.4 的 ui/vnc.c 同哈希（未修），所以在页面侧做保底自愈。
 *
 * 关键约束（勿改）：
 *  - 探针必须走 noVNC 自己的发送队列（RFB.messages.fbUpdateRequest -> _sock.send），
 *    禁止在 Go 代理层向上游字节流注入 RFB 消息：Websock 会在缓冲区边界把一条 RFB
 *    消息拆成多个 WebSocket 帧，盲注入会撕裂客户机消息。
 *  - 恢复动作是关闭 WebSocket（rfb._sock.close()），交给 ui.js 既有的自动重连
 *    （/console 路由带 reconnect=1，断开 5s 后新建 RFB 实例）；不能调用
 *    rfb.disconnect()，那是用户主动断开语义，不会自动重连。
 *  - 重连会新建 RFB 对象，所以 attachToUI 必须按实例重新绑定，且同一实例只包裹一次
 *    _framebufferUpdate，避免计数错乱。
 *  - 浏览器给后台标签页休眠时（Edge「睡眠标签页」/Chromium 标签冻结）会以 1001 关掉
 *    WebSocket；noVNC 的 5s 重连定时器要等页面恢复可执行后才靠得住。attachToUI 在
 *    恢复可见时把排队中的重连立刻执行；socket 已关闭但关闭事件没送达时，直接把关闭
 *    语义喂给 RFB 状态机，避免看门狗对已关闭的 socket 空转。
 *  - 本模块顶层不访问 window/document：纯状态机可在 Node 里直接 import 做假时钟单测。
 */

const DEFAULT_OPTIONS = Object.freeze({
    tickMs: 5000,           // 看门狗巡检周期
    idleProbeMs: 12000,     // 静默多久后发 1x1 强制刷新探针
    probeTimeoutMs: 6000,   // 探针发出后多久无响应判定连接卡死
    fullRefreshMs: 120000,  // 空闲多久后发一次整屏强制刷新（补残影）
    renderWedgeMs: 10000,   // 渲染队列连续 pending 多久判定渲染卡死
});

// 回调一律吞掉异常：看门狗不能因为页面状态异常打断控制台。
function safeCall(fn) {
    if (typeof fn !== 'function') {
        return { ok: false, value: undefined };
    }
    try {
        return { ok: true, value: fn() };
    } catch (err) {
        return { ok: false, value: undefined };
    }
}

/*
 * 纯状态机。所有时间来自注入的 now()，便于假时钟单测。
 *
 * 两个时间戳刻意分开：
 *  - lastServerUpdateAt：任意服务端更新（含我们自己的探针响应），用于判断连接是否
 *    还活着；探针响应会刷新它，否则空闲画面会被误判为卡死。
 *  - lastUnpromptedUpdateAt：只由非探针响应的更新刷新，代表画面真的有新内容。整屏
 *    刷新用它判断“空闲”：如果探针响应也算内容，空闲桌面每 12s 一次的探针响应会把
 *    静默永远压在 12s，120s 整屏刷新就永远不会发生。
 */
export function createStallWatchdog({ now, sendProbe, sendFullRefresh,
                                      reconnect, isRenderPending,
                                      options } = {}) {
    const clock = (typeof now === 'function') ? now : () => Date.now();
    const opts = Object.assign({}, DEFAULT_OPTIONS, options || {});

    let lastServerUpdateAt = clock();
    let lastUnpromptedUpdateAt = lastServerUpdateAt;
    let lastProbeAt = null;
    let lastFullRefreshAt = lastServerUpdateAt;
    let renderPendingSince = null;

    function reset() {
        const t = clock();
        lastServerUpdateAt = t;
        lastUnpromptedUpdateAt = t;
        lastProbeAt = null;
        lastFullRefreshAt = t;
        renderPendingSince = null;
    }

    // 一条 FramebufferUpdate 完整处理完（_framebufferUpdate 返回 true）时调用。
    // 探针响应同样算“连接活着”。探针响应与真实内容若合并在同一帧里，这里按
    // “完成帧”统一计为探针答复：代价是整屏刷新最多提前约一个探针周期（12s），
    // 而 lastFullRefreshAt 仍把实际发送间隔限制在 fullRefreshMs 以上，不会连续刷屏。
    function onUpdateComplete() {
        const t = clock();
        lastServerUpdateAt = t;
        if (lastProbeAt !== null) {
            // 有未决探针时到达的更新视为探针已答，不当作画面新内容。
            lastProbeAt = null;
            return;
        }
        lastUnpromptedUpdateAt = t;
    }

    function tick() {
        const t = clock();

        // 1) 渲染队列卡死：连续 pending 超过阈值，渲染已停止消费。
        let pending = false;
        try {
            pending = !!(isRenderPending && isRenderPending());
        } catch (err) {
            pending = false;
        }
        if (pending) {
            if (renderPendingSince === null) {
                renderPendingSince = t;
            } else if (t - renderPendingSince >= opts.renderWedgeMs) {
                safeCall(reconnect);
                reset();
                return;
            }
        } else {
            renderPendingSince = null;
        }

        // 2) 探针超时：连接（或 QEMU 的更新 job）卡死，关 socket 触发自动重连。
        if (lastProbeAt !== null && t - lastProbeAt >= opts.probeTimeoutMs) {
            safeCall(reconnect);
            reset();
            return;
        }

        // 3) 静默探针：用一次 1x1 非增量请求探活。
        if (lastProbeAt === null && t - lastServerUpdateAt >= opts.idleProbeMs) {
            const sent = safeCall(sendProbe);
            if (sent.ok && sent.value !== false) {
                lastProbeAt = t;
            }
        }

        // 4) 空闲整屏刷新：只在画面确实没有新内容时做，避免打断活动画面。
        if (t - lastUnpromptedUpdateAt >= opts.fullRefreshMs &&
            t - lastFullRefreshAt >= opts.fullRefreshMs) {
            const sent = safeCall(sendFullRefresh);
            if (sent.ok && sent.value !== false) {
                lastFullRefreshAt = t;
            }
        }
    }

    // onServerUpdate 保留为兼容别名（任务书原接口）；挂接层只用 onUpdateComplete，
    // 避免把 noVNC 处理不完整数据时的重入误当成一次新内容。
    return { tick, onUpdateComplete, onServerUpdate: onUpdateComplete, reset };
}

const ATTACHED_UIS = new WeakSet();

// 恢复可见后的短窗口：noVNC 的 disconnectFinished 用 setTimeout(reconnect, 5s)
// 排队重连，冻结/节流期间这个定时器不可靠；窗口内发现排队重连就立刻执行。
const RESUME_FAST_MS = 3000;

/*
 * 挂到 noVNC 的 UI 单例上。轮询等待 UI.rfb 出现（连接/重连会新建 RFB 实例），
 * 每个实例只绑定一次：包裹 _framebufferUpdate 记录完整处理完的服务端更新，connect
 * 后启动巡检，disconnect 后停止巡检；下一次连接由轮询发现新实例后重新绑定。
 */
export function attachToUI(UI, userOptions = {}) {
    if (!UI || typeof UI !== 'object' || ATTACHED_UIS.has(UI)) {
        return null;
    }
    ATTACHED_UIS.add(UI);

    const opts = Object.assign({}, DEFAULT_OPTIONS, userOptions || {});
    let boundRfb = null;
    let watchdog = null;
    let tickTimer = null;
    let lastTickAt = 0;
    let visibilityHandler = null;
    let resumeFastUntil = 0;

    // 后台标签页的定时器可能被浏览器冻结或节流：不可见期间不做巡检，恢复可见时由
    // visibilitychange 重置状态，丢弃隐藏前未决的探针/renderPendingSince，避免恢复
    // 瞬间被误判成“探针超时”而重连。
    function pageHidden() {
        try {
            return (typeof document !== 'undefined') &&
                   document.visibilityState === 'hidden';
        } catch (err) {
            return false;
        }
    }

    function resetForVisibility() {
        if (watchdog) {
            watchdog.reset();
        }
    }

    // 把 noVNC 排队中的重连立刻执行。UI.rfb 还在时 UI.connect() 会被它的
    // “rfb 已存在”守卫直接忽略，所以必须等 disconnectFinished 清掉 UI.rfb
    // 之后再调，否则只会白白清掉定时器。
    function firePendingReconnect() {
        if (typeof UI.reconnect !== 'function') {
            return false;
        }
        if (UI.reconnectCallback === null || UI.reconnectCallback === undefined) {
            return false;
        }
        if (UI.rfb) {
            return false;
        }
        clearTimeout(UI.reconnectCallback);
        UI.reconnectCallback = null;
        UI.reconnect();
        return true;
    }

    // 浏览器冻结标签页时已经关掉 WebSocket，但关闭事件可能没有送达页面：RFB 仍
    // 停在 connected，而 WebSock.close() 对已关闭的 socket 是空操作，谁都不会再
    // 触发 disconnect。这里直接把关闭语义喂给状态机，走 ui.js 既有断线流程。
    function recoverClosedSocket(rfb) {
        if (!rfb || rfb._rfbConnectionState !== 'connected' || !rfb._sock) {
            return false;
        }
        if (rfb._sock.readyState !== 'closed' ||
            typeof rfb._socketClose !== 'function') {
            return false;
        }
        try {
            rfb._socketClose({ code: 1006,
                               reason: 'socket closed while page was hidden',
                               wasClean: false });
            return true;
        } catch (err) {
            return false;
        }
    }

    function resumeNow() {
        if (pageHidden()) {
            return;
        }
        // 恢复可见后：关闭事件常在此刻才送达，noVNC 排的 5s 定时器也还没到点。
        // 记一个短窗口，下一次 200ms 轮询（或本次）就把重连接上。
        resumeFastUntil = Date.now() + RESUME_FAST_MS;
        try {
            const rfb = UI.rfb;
            if (rfb) {
                recoverClosedSocket(rfb);
            }
            firePendingReconnect();
        } catch (err) {
            // 静默：页面状态异常不影响控制台
        }
    }

    function onVisibilityChange() {
        resetForVisibility();
        resumeNow();
    }

    // 前进/后退命中往返缓存时页面不会重新加载，WebSocket 却已经断了；与恢复可见
    // 共用同一套收口。
    function onPageShow() {
        resumeNow();
    }

    try {
        if (typeof document !== 'undefined' && document &&
            typeof document.addEventListener === 'function') {
            visibilityHandler = onVisibilityChange;
            document.addEventListener('visibilitychange', visibilityHandler);
            document.addEventListener('pageshow', onPageShow);
        }
    } catch (err) {
        visibilityHandler = null;
    }

    function stopTicking() {
        if (tickTimer !== null) {
            clearInterval(tickTimer);
            tickTimer = null;
        }
    }

    function startTicking() {
        stopTicking();
        const wd = watchdog;
        if (!wd) {
            return;
        }
        wd.reset();
        lastTickAt = 0;
        tickTimer = setInterval(() => {
            // 实例已被替换时不再驱动旧状态机。
            if (watchdog !== wd) {
                return;
            }
            try {
                const nowMs = Date.now();
                // 定时器被冻结/节流后恢复：先丢掉隐藏前状态，避免首个 tick
                // 立刻把旧探针判成超时而误重连。
                if (lastTickAt !== 0 && nowMs - lastTickAt > opts.tickMs * 2) {
                    wd.reset();
                }
                lastTickAt = nowMs;
                if (pageHidden()) {
                    // 不可见时不巡检；恢复可见由 visibilitychange 再重置一次。
                    wd.reset();
                    return;
                }
                wd.tick();
            } catch (err) {
                // 静默：看门狗异常不影响控制台
            }
        }, opts.tickMs);
    }

    function makeCallbacks(rfb) {
        return {
            now: () => Date.now(),

            // 1x1 非增量请求：走 noVNC 自己的发送队列，安全。
            sendProbe: () => {
                if (rfb._rfbConnectionState !== 'connected' || !rfb._sock) {
                    return false;
                }
                const RFB = rfb.constructor;
                RFB.messages.fbUpdateRequest(rfb._sock, false, 0, 0, 1, 1);
                return true;
            },

            // 整屏非增量请求：把 QEMU 丢掉的脏区域全部补回来。尺寸未知时跳过。
            sendFullRefresh: () => {
                if (rfb._rfbConnectionState !== 'connected' || !rfb._sock) {
                    return false;
                }
                const width = rfb._fbWidth || 0;
                const height = rfb._fbHeight || 0;
                if (!width || !height) {
                    return false;
                }
                const RFB = rfb.constructor;
                RFB.messages.fbUpdateRequest(rfb._sock, false, 0, 0, width, height);
                return true;
            },

            // 关 socket，交给 ui.js 的 reconnect=1 自动重连；不能调 disconnect()。
            reconnect: () => {
                if (rfb._sock && typeof rfb._sock.close === 'function') {
                    rfb._sock.close();
                }
                // close() 只对 connecting/open 生效；socket 已经关闭时它是空操作，
                // 也不会再有 close 事件。不补这一步，看门狗会每轮“重连”却永远
                // 停在原状态。
                recoverClosedSocket(rfb);
            },

            isRenderPending: () => !!(rfb._display &&
                                      typeof rfb._display.pending === 'function' &&
                                      rfb._display.pending()),
        };
    }

    function bind(rfb) {
        boundRfb = rfb;
        watchdog = createStallWatchdog(Object.assign(makeCallbacks(rfb), { options: opts }));

        // 包裹当前实例的 _framebufferUpdate；保留原实现。只有返回 true（一帧完整
        // 处理完）才算一次更新：数据不齐/渲染队列忙时 noVNC 返回 false 并稍后重入，
        // 重入不能当成新内容，否则探针响应被拆开时会不断推迟整屏刷新。闭包固定 wd，
        // 实例替换后旧实例的更新不会驱动新状态机。
        const wd = watchdog;
        if (typeof rfb._framebufferUpdate === 'function') {
            const original = rfb._framebufferUpdate;
            rfb._framebufferUpdate = function (...args) {
                const done = original.apply(this, args);
                if (done) {
                    try {
                        wd.onUpdateComplete();
                    } catch (err) {
                        // 静默
                    }
                }
                return done;
            };
        }

        const onConnect = () => {
            if (boundRfb === rfb) {
                startTicking();
            }
        };
        const onDisconnect = () => {
            // 旧实例迟到的 disconnect 不得停掉新实例的巡检。
            if (boundRfb !== rfb) {
                return;
            }
            stopTicking();
            wd.reset();
        };

        if (typeof rfb.addEventListener === 'function') {
            rfb.addEventListener('connect', onConnect);
            rfb.addEventListener('disconnect', onDisconnect);
        }

        // attachToUI 若在连接完成后才被调用，立即开始巡检。
        if (rfb._rfbConnectionState === 'connected') {
            onConnect();
        }
    }

    function poll() {
        try {
            const rfb = UI.rfb;
            if (resumeFastUntil !== 0 && Date.now() < resumeFastUntil) {
                // 恢复可见后的短窗口：关闭事件可能晚于 visibilitychange 才送达，
                // noVNC 随即排一个 5s 重连；这里提前收口，也顺带发现僵尸 socket。
                if (rfb) {
                    recoverClosedSocket(rfb);
                }
                firePendingReconnect();
            }
            if (!rfb) {
                if (boundRfb !== null) {
                    stopTicking();
                    boundRfb = null;
                    watchdog = null;
                }
                return;
            }
            if (rfb === boundRfb) {
                return;
            }
            stopTicking();
            boundRfb = null;
            watchdog = null;
            bind(rfb);
        } catch (err) {
            // 静默：页面状态异常时不影响控制台
        }
    }

    // 200ms 轮询等待 UI.rfb 出现 / 重连产生的新实例。
    const pollTimer = setInterval(poll, 200);
    poll();

    return {
        stop() {
            clearInterval(pollTimer);
            stopTicking();
            if (visibilityHandler) {
                try {
                    if (typeof document !== 'undefined' && document &&
                        typeof document.removeEventListener === 'function') {
                        document.removeEventListener('visibilitychange', visibilityHandler);
                        document.removeEventListener('pageshow', onPageShow);
                    }
                } catch (err) {
                    // 静默
                }
                visibilityHandler = null;
            }
            boundRfb = null;
            watchdog = null;
        },
    };
}
