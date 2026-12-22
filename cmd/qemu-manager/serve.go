package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"qemu-manager/internal/api"
	"qemu-manager/internal/app"
	"qemu-manager/internal/auth"
	"qemu-manager/internal/config"
	"qemu-manager/internal/qemu"
	"qemu-manager/internal/qemudist"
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

	if err := serve(ctx, &cfg, logger, stdout); err != nil {
		fmt.Fprintf(stderr, "serve: %v\n", err)
		return exitError
	}
	return exitOK
}

// serve owns the lifecycle order from design.md §11.2. On return it closes QMP
// connections and stops monitoring but never signals a running QEMU: VMs are
// deliberately left alive across manager restarts.
func serve(ctx context.Context, cfg *config.Config, logger *slog.Logger, stdout io.Writer) error {
	// The managed QEMU is resolved before any state directory work: on a fresh
	// bundle this is the first thing a user sees, and a failure must not abort
	// startup (the system QEMU remains a valid fallback).
	ensureManagedQEMU(ctx, cfg, logger, stdout)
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

	mgr := qemu.NewManager(*cfg, st)
	defer mgr.Shutdown()
	if err := mgr.Reconcile(ctx); err != nil {
		return fmt.Errorf("reconcile running VMs: %w", err)
	}

	service := app.New(*cfg, st, mgr, logger)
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

	handler := httpAPI.Handler()
	var serveLn net.Listener = ln
	httpSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout stays unset: noVNC WebSocket connections are long-lived
		// and a server-wide write deadline would tear them down mid-session.
	}
	if cfg.TLS {
		cert, loadErr := tls.LoadX509KeyPair(certPath, keyPath)
		if loadErr != nil {
			_ = ln.Close()
			return fmt.Errorf("load TLS certificate: %w", loadErr)
		}
		tlsCfg := &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{"h2", "http/1.1"},
		}
		httpSrv.TLSConfig = tlsCfg
		httpSrv.Handler = redirectHTTPToHTTPS(handler)
		serveLn = newSniffListener(ln, tlsCfg.Clone())
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(serveLn)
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

// ensureManagedQEMU points cfg at <exe>/qemu when the manager ships its own
// QEMU. It never fails startup: a download problem only warns and the system
// QEMU stays in use. An explicit qemu_bin/--qemu-bin/QM_QEMU_BIN always wins,
// with one warning so the user knows the bundled QEMU is not in play.
func ensureManagedQEMU(ctx context.Context, cfg *config.Config, logger *slog.Logger, stdout io.Writer) {
	if runtime.GOOS != "darwin" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		logger.Warn("无法定位可执行文件，跳过管理器自带 QEMU", "err", err)
		return
	}
	managed := filepath.Join(filepath.Dir(exe), "qemu")
	if cfg.QEMUBinExplicit {
		if !pathInside(cfg.QEMUBin, managed) {
			logger.Warn("qemu_bin 指向 qemu/ 之外，管理器自带 QEMU 未启用",
				"qemu_bin", cfg.QEMUBin, "managed", managed)
		}
		return
	}
	if !cfg.AutoInstallQEMU {
		logger.Info("自动安装管理器自带 QEMU 已关闭（--no-auto-qemu / QM_AUTO_QEMU=false）")
		return
	}
	bin := filepath.Join(managed, "bin", hostQEMUFileName())
	img := filepath.Join(managed, "bin", "qemu-img")
	installedVersion := ""
	needInstall := !regularFile(bin) || !regularFile(img)
	if !needInstall {
		// A copied release bundle may contain an older/Homebrew QEMU. Trusting
		// it by existence alone is how 11.x (the HVF guard crash) sneaks back
		// in; the managed tree must stay on the pinned version.
		installedVersion = qemuVersionLine(bin)
		if !strings.Contains(installedVersion, qemudist.Version) {
			logger.Warn("管理器自带 QEMU 版本不是固定的 "+qemudist.Version+"，重新安装",
				"bin", bin, "version", installedVersion)
			needInstall = true
		}
	}
	if needInstall {
		fmt.Fprintf(stdout, "首次运行：下载 QEMU %s 到 %s …\n", qemudist.Version, managed)
		// A first run may be on a slow link, but startup must not wait forever:
		// cap the whole download and fall back to the system QEMU on timeout.
		dlCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
		if err := installQEMUAuto(dlCtx, managed, stdout); err != nil {
			logger.Warn("管理器自带 QEMU 自动安装失败，继续使用现有 QEMU", "err", err)
			if installedVersion != "" {
				logger.Warn("现有自带 QEMU 版本与固定版本不符，客户机可能启动即被杀",
					"version", installedVersion)
			}
			return
		}
	}
	cfg.QEMUBin = bin
	// A user who only pinned qemu_img keeps that choice: the managed qemu-bin
	// must not silently override an explicit qemu-img.
	if !cfg.QEMUImgExplicit {
		cfg.QEMUImg = filepath.Join(managed, "bin", "qemu-img")
	}
	version := qemuVersionLine(bin)
	logger.Info("using managed QEMU", "bin", bin, "version", version)
	fmt.Fprintf(stdout, "使用管理器自带 QEMU：%s（%s）\n", bin, version)
}

// pathInside reports whether path is dir or lives under it.
func pathInside(path, dir string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func regularFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// qemuVersionLine is the first line of `qemu-system-<arch> --version`, used for
// the startup log. A broken binary must not stop the manager, so errors become
// a readable placeholder.
func qemuVersionLine(bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return "版本未知"
	}
	return strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
}

func printServeUsage(w io.Writer) {
	fmt.Fprint(w, `用法: qemu-manager serve [flags]

前台运行 Web 服务；收到 SIGINT/SIGTERM 时只关闭 HTTP 与 QMP 连接，
不会停止已由本管理器启动的虚拟机。

flags:
  --listen 0.0.0.0:8787        监听地址（回环为 127.0.0.1:8787）
  --tls                        启用 HTTPS（非回环监听必须启用；同端口也接受明文 HTTP 并 308 跳转到 HTTPS）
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
  --no-auto-qemu               不自动下载管理器自带的 QEMU（改用系统 QEMU）
  --vncviewer <path>           TigerVNC vncviewer
  --stop-grace 60s             优雅关机超时

环境变量: QM_LISTEN、QM_TLS、QM_PASSWORD（首次初始化登录密码）、QM_LAN_IP。
`)
}
