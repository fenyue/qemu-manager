package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"qemu-manager/internal/api"
	"qemu-manager/internal/app"
	"qemu-manager/internal/auth"
	"qemu-manager/internal/config"
	"qemu-manager/internal/qemu"
	"qemu-manager/internal/store"
	"qemu-manager/internal/tlsutil"
)

func runServe(args []string, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		printServeUsage(stdout)
		return exitOK
	}
	cfg, err := loadConfig(args)
	if err != nil {
		fmt.Fprintf(stderr, "serve: %v\n", err)
		return exitError
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := serve(ctx, cfg, logger, stdout); err != nil {
		fmt.Fprintf(stderr, "serve: %v\n", err)
		return exitError
	}
	return exitOK
}

// serve owns the lifecycle order from design.md §11.2. On return it closes QMP
// connections and stops monitoring but never signals a running QEMU: VMs are
// deliberately left alive across manager restarts.
func serve(ctx context.Context, cfg config.Config, logger *slog.Logger, stdout io.Writer) error {
	if err := cfg.EnsureDirs(); err != nil {
		return fmt.Errorf("prepare state directories: %w", err)
	}
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		return err
	}
	token, err := cfg.EnsureToken()
	if err != nil {
		return err
	}
	// The local management token gates DELETE in addition to the loopback
	// check. A failure here must abort startup: never fall back to
	// "no token required". Only the path is logged, never the token.
	localToken, err := api.EnsureLocalToken(cfg.StateDir)
	if err != nil {
		return fmt.Errorf("prepare local management token: %w", err)
	}
	logger.Info("local management token ready", "path", api.LocalTokenPath(cfg.StateDir))
	authMgr := auth.New(auth.Options{StateDir: cfg.StateDir})
	initRes, err := authMgr.EnsureInitialized(os.Getenv("QM_PASSWORD"))
	if err != nil {
		return fmt.Errorf("initialize login password: %w", err)
	}
	switch {
	case initRes.FromEnv:
		logger.Info("login password initialized from QM_PASSWORD",
			"username", initRes.Username, "auth_file", authMgr.PasswordPath())
		fmt.Fprintf(stdout, "登录账号 %s 的密码已用 QM_PASSWORD 初始化（auth: %s）\n",
			initRes.Username, authMgr.PasswordPath())
	case initRes.InitialPasswordPath != "":
		// Only the path is printed: credentials must never reach launchd logs or
		// the terminal scrollback.
		logger.Info("initial login credentials written",
			"username", initRes.Username, "path", initRes.InitialPasswordPath)
		fmt.Fprintf(stdout, "初始登录凭据已写入：%s（账号 %s；首次登录后请运行 set-password 修改密码）\n",
			initRes.InitialPasswordPath, initRes.Username)
	}

	certPath, keyPath := cfg.TLSCert, cfg.TLSKey
	if cfg.TLS && certPath == "" {
		// The generated certificate must cover the address users type in the
		// browser: every interface IPv4, QM_LAN_IP, and a concrete --listen host.
		hosts := append([]string(nil), cfg.TLSHosts...)
		if cfg.LANIP != "" {
			hosts = append(hosts, cfg.LANIP)
		}
		if host, _, splitErr := net.SplitHostPort(cfg.ListenAddr); splitErr == nil &&
			host != "" && host != "0.0.0.0" && host != "::" {
			hosts = append(hosts, host)
		}
		certPath, keyPath, err = tlsutil.EnsureCert(cfg.StateDir, hosts)
		if err != nil {
			return fmt.Errorf("prepare TLS certificate: %w", err)
		}
		logger.Info("using generated TLS certificate", "cert", certPath, "hosts", hosts)
	}

	mgr := qemu.NewManager(cfg, st)
	defer mgr.Shutdown()
	if err := mgr.Reconcile(ctx); err != nil {
		return fmt.Errorf("reconcile running VMs: %w", err)
	}

	service := app.New(cfg, st, mgr, logger)
	httpAPI := api.New(api.Options{
		Backend:    service,
		Token:      token,
		LocalToken: localToken,
		Addr:       cfg.ListenAddr,
		TLS:        cfg.TLS,
		Auth:       authMgr,
		Version:    version,
		Logger:     logger,
	})

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.ListenAddr, err)
	}

	vms := st.List()
	running, adopted := 0, 0
	for _, vm := range vms {
		view := mgr.Runtime(vm.ID)
		if view.State == qemu.StateRunning {
			running++
		}
		if view.Adopted {
			adopted++
		}
	}
	scheme := "http"
	if cfg.TLS {
		scheme = "https"
	}
	logger.Info("qemu-manager listening",
		"addr", cfg.ListenAddr,
		"scheme", scheme,
		"tls", cfg.TLS,
		"state", cfg.StateDir,
		"vms", len(vms),
		"running", running,
		"adopted", adopted,
	)
	fmt.Fprintf(stdout, "qemu-manager %s listening on %s://%s (state: %s)\n",
		version, scheme, cfg.ListenAddr, cfg.StateDir)

	httpSrv := &http.Server{
		Handler:           httpAPI.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout stays unset: noVNC WebSocket connections are long-lived
		// and a server-wide write deadline would tear them down mid-session.
	}
	errCh := make(chan error, 1)
	go func() {
		if cfg.TLS {
			errCh <- httpSrv.ServeTLS(ln, certPath, keyPath)
			return
		}
		errCh <- httpSrv.Serve(ln)
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		logger.Warn("http shutdown did not finish cleanly", "err", err)
	}
	logger.Info("manager stopped; running VMs are left untouched")
	return nil
}

func printServeUsage(w io.Writer) {
	fmt.Fprint(w, `用法: qemu-manager serve [flags]

前台运行 Web 服务；收到 SIGINT/SIGTERM 时只关闭 HTTP 与 QMP 连接，
不会停止已由本管理器启动的虚拟机。

flags:
  --listen 0.0.0.0:8787        监听地址（回环为 127.0.0.1:8787）
  --tls                        启用 HTTPS（非回环监听必须启用）
  --tls-cert <path>            自定义证书（与 --tls-key 成对；默认自签）
  --tls-key <path>             自定义私钥
  --tls-host <name>            追加证书 DNS SAN，可重复或逗号分隔
  --addr 127.0.0.1:8787        兼容旧参数（等价 --listen）
  --manager-port 8787          监听端口（等价 --listen 127.0.0.1:<port>）
  --data <dir>                 状态目录（别名 --state-dir）
  --vms-dir <dir>              新 VM 磁盘目录
  --utm-root <dir>             UTM bundle 扫描根
  --qemu-bin <path>            qemu-system-aarch64
  --qemu-img <path>            qemu-img
  --vncviewer <path>           TigerVNC vncviewer
  --stop-grace 60s             优雅关机超时

环境变量: QM_LISTEN、QM_TLS、QM_PASSWORD（首次初始化登录密码）、QM_LAN_IP。
`)
}
