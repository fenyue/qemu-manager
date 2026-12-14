package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"qemu-manager/internal/qemudist"
)

type installQEMUOptions struct {
	auto  bool
	from  string
	url   string
	dest  string
	force bool
}

// ghcrTokenURL is the anonymous pull token endpoint for the Homebrew core
// registry; the blob itself needs no credentials, only this short-lived token.
const ghcrTokenURL = "https://ghcr.io/token?service=ghcr.io&scope=repository:homebrew/core/qemu:pull"

// runInstallQEMU copies a local QEMU prefix or downloads a relocatable archive
// into <exe>/qemu. It never touches the system QEMU installation.
func runInstallQEMU(args []string, stdout, stderr io.Writer) int {
	opts := installQEMUOptions{}
	fs := flag.NewFlagSet("install-qemu", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.BoolVar(&opts.auto, "auto", false,
		"download the pinned QEMU "+qemudist.Version+" Homebrew bottle (macOS)")
	fs.StringVar(&opts.from, "from", "", "existing QEMU prefix (contains bin/qemu-system-*)")
	fs.StringVar(&opts.url, "url", "", "zip or tar.gz archive URL")
	fs.StringVar(&opts.dest, "dest", "", "destination directory (default: <exe>/qemu)")
	fs.BoolVar(&opts.force, "force", false, "replace an existing destination")
	if err := fs.Parse(args); err != nil {
		return exitError
	}
	if opts.auto && (opts.from != "" || opts.url != "") {
		fmt.Fprintf(stderr, "--auto 不能与 --from/--url 同时使用\n")
		return exitError
	}
	if opts.dest == "" {
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintf(stderr, "无法定位可执行文件：%v\n", err)
			return exitError
		}
		opts.dest = filepath.Join(filepath.Dir(exe), "qemu")
	}
	abs, err := filepath.Abs(opts.dest)
	if err != nil {
		fmt.Fprintf(stderr, "目标目录非法：%v\n", err)
		return exitError
	}
	opts.dest = abs
	if st, err := os.Stat(opts.dest); err == nil {
		if !opts.force {
			fmt.Fprintf(stderr, "目标目录已存在：%s（加 --force 覆盖）\n", opts.dest)
			return exitError
		}
		if !st.IsDir() {
			fmt.Fprintf(stderr, "目标不是目录：%s\n", opts.dest)
			return exitError
		}
	}

	switch {
	case opts.auto:
		// Manual installs may run on a slow link; keep a generous ceiling but
		// still bound it so a stalled server cannot hang forever.
		err = func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
			defer cancel()
			return installQEMUAuto(ctx, opts.dest, stdout)
		}()
	case opts.url != "":
		err = stageInstall(opts.dest, func(staging string) error {
			if err := installFromArchive(opts.url, staging, stdout); err != nil {
				return err
			}
			_, err := verifyInstalledQEMU(staging)
			return err
		})
	case opts.from != "":
		err = stageInstall(opts.dest, func(staging string) error {
			return installAndVerifyPrefix(opts.from, staging)
		})
	case runtime.GOOS == "darwin":
		prefix, prefixErr := brewPrefix()
		if prefixErr != nil {
			fmt.Fprintf(stderr, "未指定 --from/--url，且找不到 Homebrew QEMU：%v\n", prefixErr)
			return exitError
		}
		err = stageInstall(opts.dest, func(staging string) error {
			return installAndVerifyPrefix(prefix, staging)
		})
	default:
		fmt.Fprintf(stderr, "本平台请用 --from <QEMU 目录> 或 --url <压缩包> 安装 QEMU\n")
		return exitError
	}
	if err != nil {
		fmt.Fprintf(stderr, "安装失败：%v\n", err)
		return exitError
	}

	bin, err := findQEMU(opts.dest)
	if err != nil {
		fmt.Fprintf(stderr, "安装结果不完整：%v\n", err)
		return exitError
	}
	fmt.Fprintf(stdout, "QEMU 已安装到 %s\n", opts.dest)
	fmt.Fprintf(stdout, "  %s\n", bin)
	return exitOK
}

// stageInstall builds the new tree in a sibling temp directory and swaps it in
// only after build succeeds. A failed download/extract/sign therefore leaves an
// existing qemu/ untouched.
func stageInstall(dest string, build func(staging string) error) error {
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("创建父目录 %s：%w", parent, err)
	}
	staging, err := os.MkdirTemp(parent, ".qemu-install-*")
	if err != nil {
		return err
	}
	if err := os.Chmod(staging, 0o755); err != nil {
		os.RemoveAll(staging)
		return err
	}
	done := false
	defer func() {
		if !done {
			os.RemoveAll(staging)
		}
	}()
	if err := build(staging); err != nil {
		return err
	}
	// Swap with a backup instead of RemoveAll(dest) first: a rename failure
	// (concurrent install, permissions, antivirus) must not leave the machine
	// without a qemu/ tree.
	backup := ""
	if _, err := os.Lstat(dest); err == nil {
		backup = staging + ".old"
		_ = os.RemoveAll(backup)
		if err := os.Rename(dest, backup); err != nil {
			return fmt.Errorf("备份旧目录 %s：%w", dest, err)
		}
	}
	if err := os.Rename(staging, dest); err != nil {
		if backup != "" {
			if restoreErr := os.Rename(backup, dest); restoreErr != nil {
				return fmt.Errorf("安装目录落位失败：%w；旧目录恢复失败：%v（备份在 %s）", err, restoreErr, backup)
			}
		}
		return fmt.Errorf("安装目录落位失败：%w", err)
	}
	if backup != "" {
		// The new tree is already in place; a leftover backup only wastes space
		// and must not turn a successful install into a reported failure.
		_ = os.RemoveAll(backup)
	}
	done = true
	return nil
}

// installQEMUAuto downloads the pinned Homebrew bottle, verifies its SHA256,
// relocates Homebrew placeholders, bundles dylibs and re-signs with the HVF
// entitlement. Nothing is extracted or executed before the digest matches.
func installQEMUAuto(ctx context.Context, dest string, progress io.Writer) error {
	pin, ok := qemudist.PinFor(runtime.GOOS, runtime.GOARCH, darwinMajor())
	if !ok {
		return fmt.Errorf("没有适用于 %s/%s（Darwin %d）的固定 QEMU %s 包；请改用 --from/--url，或从发行包复制 qemu/ 目录",
			runtime.GOOS, runtime.GOARCH, darwinMajor(), qemudist.Version)
	}
	fmt.Fprintf(progress, "下载 QEMU %s（%s）…\n", pin.Version, pin.Tag)
	archive, err := downloadBottle(ctx, pin, progress)
	if err != nil {
		return err
	}
	defer os.Remove(archive)

	extractDir, err := os.MkdirTemp("", "qemu-bottle-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(extractDir)
	if err := untarGz(archive, extractDir); err != nil {
		return fmt.Errorf("解压 bottle：%w", err)
	}
	prefix, err := findQEMUPrefix(extractDir)
	if err != nil {
		return err
	}
	if err := relocateDarwinBinaries(prefix, progress); err != nil {
		return err
	}
	if err := stageInstall(dest, func(staging string) error {
		if err := installFromPrefix(prefix, staging); err != nil {
			return err
		}
		version, err := verifyInstalledQEMU(staging)
		if err != nil {
			return err
		}
		fmt.Fprintf(progress, "自检通过：%s\n", version)
		return nil
	}); err != nil {
		if strings.Contains(err.Error(), "依赖缺失") {
			return fmt.Errorf("%w；目标机器没有 Homebrew 依赖时，请直接复制发行包的 qemu/ 目录", err)
		}
		return err
	}
	fmt.Fprintf(progress, "QEMU %s 已安装到 %s\n", pin.Version, dest)
	return nil
}

// downloadBottle streams the ghcr.io blob to a temp file while hashing it. A
// size or digest mismatch deletes the file: callers never see unverified bytes.
func downloadBottle(ctx context.Context, pin qemudist.Pin, progress io.Writer) (string, error) {
	// The default transport has no response-header timeout: a blackholed
	// connection would otherwise sit in serve's startup path until the client
	// ceiling. Bound connect/handshake/headers separately; the context bounds
	// the whole download.
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}
	client := &http.Client{Timeout: 60 * time.Minute, Transport: transport}
	token, err := ghcrToken(ctx, client)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, qemudist.BottleURL(pin.SHA256), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("下载 %s 失败：HTTP %s", qemudist.BottleName(pin.Version, pin.Tag), resp.Status)
	}
	tmp, err := os.CreateTemp("", "qemu-bottle-*.tar.gz")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmp, hash), resp.Body)
	closeErr := tmp.Close()
	if copyErr != nil {
		os.Remove(tmpPath)
		return "", fmt.Errorf("下载中断：%w", copyErr)
	}
	if closeErr != nil {
		os.Remove(tmpPath)
		return "", closeErr
	}
	if pin.Size > 0 && written != pin.Size {
		os.Remove(tmpPath)
		return "", fmt.Errorf("下载不完整：%d 字节，期望 %d", written, pin.Size)
	}
	got := hex.EncodeToString(hash.Sum(nil))
	if !strings.EqualFold(got, pin.SHA256) {
		os.Remove(tmpPath)
		return "", fmt.Errorf("SHA256 校验失败：得到 %s，期望 %s", got, pin.SHA256)
	}
	fmt.Fprintf(progress, "下载完成：%d 字节，SHA256 校验通过\n", written)
	return tmpPath, nil
}

// ghcrToken fetches an anonymous pull token for homebrew/core/qemu.
func ghcrToken(ctx context.Context, client *http.Client) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ghcrTokenURL, nil)
	if err != nil {
		return "", fmt.Errorf("获取 ghcr token：%w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("获取 ghcr token：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("获取 ghcr token：HTTP %s", resp.Status)
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", fmt.Errorf("解析 ghcr token：%w", err)
	}
	token := body.Token
	if token == "" {
		token = body.AccessToken
	}
	if token == "" {
		return "", fmt.Errorf("ghcr token 为空")
	}
	return token, nil
}

// findQEMUPrefix locates the archive's QEMU prefix: the shallowest directory
// that directly contains qemu-system-* or bin/qemu-system-*. Homebrew bottles
// use qemu/<version>/bin/..., plain archives often keep the binaries at the
// root.
func findQEMUPrefix(root string) (string, error) {
	var found []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if fileAt(filepath.Join(path, "bin", hostQEMUFileName())) || fileAt(filepath.Join(path, hostQEMUFileName())) {
			found = append(found, path)
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		return "", fmt.Errorf("bottle 内没有 %s 或 bin/%s", hostQEMUFileName(), hostQEMUFileName())
	}
	sort.Strings(found)
	return found[0], nil
}

// fileAt reports whether path is a regular file.
func fileAt(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// installFromArchive gives --url the same treatment as --from: unpack to a temp
// dir, resolve Homebrew placeholders and run installFromPrefix so the result
// gets dylib bundling plus the hypervisor-entitlement signature. An archive
// that is not a QEMU prefix is rejected instead of being copied blindly.
func installFromArchive(rawURL, dest string, progress io.Writer) error {
	tmp, err := os.MkdirTemp("", "qemu-archive-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := installFromURL(rawURL, tmp); err != nil {
		return err
	}
	prefix, err := findQEMUPrefix(tmp)
	if err != nil {
		return fmt.Errorf("压缩包内没有 QEMU 前缀：%w", err)
	}
	if err := relocateDarwinBinaries(prefix, progress); err != nil {
		return err
	}
	return installFromPrefix(prefix, dest)
}

// relocateDarwinBinaries rewrites @@HOMEBREW_PREFIX@@ (and @@HOMEBREW_CELLAR@@)
// install names to the real Homebrew root. bundleDarwinDeps then follows those
// absolute paths to copy the dylibs, so this must run before installFromPrefix.
// A self-contained archive has no placeholders and needs no Homebrew at all.
func relocateDarwinBinaries(prefix string, progress io.Writer) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	binDir := filepath.Join(prefix, "bin")
	if st, statErr := os.Stat(binDir); statErr != nil || !st.IsDir() {
		// Plain archives keep the binaries at the prefix root.
		binDir = prefix
	}
	entries, err := os.ReadDir(binDir)
	if err != nil {
		return fmt.Errorf("读取 %s：%w", binDir, err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	type pendingChange struct{ path, dep string }
	var pending []pendingChange
	for _, name := range selectHostBinaries(names) {
		path := filepath.Join(binDir, name)
		deps, err := otoolRawDeps(path)
		if err != nil {
			return err
		}
		for _, dep := range deps {
			if isHomebrewPlaceholder(dep) {
				pending = append(pending, pendingChange{path: path, dep: dep})
			}
		}
	}
	if len(pending) == 0 {
		return nil
	}
	root, err := homebrewRoot()
	if err != nil {
		return err
	}
	for _, change := range pending {
		target, ok := relocateHomebrewPath(change.dep, root)
		if !ok {
			continue
		}
		if err := runQuiet("install_name_tool", "-change", change.dep, target, change.path); err != nil {
			return err
		}
	}
	fmt.Fprintf(progress, "已按 Homebrew 前缀 %s 重定位\n", root)
	return nil
}

// isHomebrewPlaceholder reports whether dep is a bottle placeholder that only
// Homebrew can resolve. A plain @loader_path dependency is already relocatable.
func isHomebrewPlaceholder(dep string) bool {
	return strings.HasPrefix(dep, "@@HOMEBREW_PREFIX@@") ||
		strings.HasPrefix(dep, "@@HOMEBREW_CELLAR@@")
}

// relocateHomebrewPath resolves a bottle placeholder to a real path.
func relocateHomebrewPath(dep, brewRoot string) (string, bool) {
	switch {
	case strings.HasPrefix(dep, "@@HOMEBREW_PREFIX@@"):
		return brewRoot + strings.TrimPrefix(dep, "@@HOMEBREW_PREFIX@@"), true
	case strings.HasPrefix(dep, "@@HOMEBREW_CELLAR@@"):
		return filepath.Join(brewRoot, "Cellar") + strings.TrimPrefix(dep, "@@HOMEBREW_CELLAR@@"), true
	default:
		return "", false
	}
}

// homebrewRoot returns the Homebrew prefix used to resolve bottle placeholders.
func homebrewRoot() (string, error) {
	if out, err := exec.Command("brew", "--prefix").Output(); err == nil {
		if prefix := strings.TrimSpace(string(out)); prefix != "" {
			return prefix, nil
		}
	}
	for _, candidate := range []string{"/opt/homebrew", "/usr/local"} {
		if st, err := os.Stat(candidate); err == nil && st.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("找不到 Homebrew 前缀（brew --prefix 失败，/opt/homebrew 与 /usr/local 都不存在）；" +
		"没有 Homebrew 的机器请从发行包复制 qemu/ 目录，或用 --from/--url 安装")
}

// hostQEMUSystemName is the emulator the manager runs on this host. Only this
// one is copied, so qemu/ stays a few hundred MB instead of a full multi-arch
// QEMU tree.
func hostQEMUSystemName() string {
	switch runtime.GOARCH {
	case "arm64":
		return "qemu-system-aarch64"
	case "amd64":
		return "qemu-system-x86_64"
	case "386":
		return "qemu-system-i386"
	default:
		return "qemu-system-" + runtime.GOARCH
	}
}

// hostQEMUFileName adds the Windows .exe suffix for filesystem lookups.
func hostQEMUFileName() string {
	name := hostQEMUSystemName()
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// selectHostBinaries keeps the host-architecture emulator plus qemu-img and
// drops every other qemu-system-* from the source prefix.
func selectHostBinaries(names []string) []string {
	wantSystem := hostQEMUSystemName()
	var out []string
	for _, name := range names {
		base := strings.TrimSuffix(name, ".exe")
		if base == wantSystem || base == "qemu-img" {
			out = append(out, name)
		}
	}
	return out
}

// verifyInstalledQEMU runs the freshly installed emulator. A binary that cannot
// even print its version would fail every VM start, so the install is aborted.
func verifyInstalledQEMU(dir string) (string, error) {
	bin := filepath.Join(dir, "bin", hostQEMUFileName())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("安装后自检失败（%s --version）：%v %s", bin, err, strings.TrimSpace(string(out)))
	}
	line := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	if line == "" {
		return "", fmt.Errorf("安装后自检失败（%s --version 无输出）", bin)
	}
	return line, nil
}

func brewPrefix() (string, error) {
	out, err := exec.Command("brew", "--prefix", "qemu").Output()
	if err != nil {
		return "", err
	}
	prefix := strings.TrimSpace(string(out))
	if prefix == "" {
		return "", fmt.Errorf("brew --prefix qemu 无输出")
	}
	return prefix, nil
}

// installAndVerifyPrefix installs one prefix and proves the host emulator runs
// before stageInstall swaps it in. A --from tree with only qemu-img, or one
// carrying another architecture's binary, must fail while the old qemu/ is
// still intact; the post-swap findQEMU check is too late for that promise.
func installAndVerifyPrefix(prefix, dest string) error {
	if err := installFromPrefix(prefix, dest); err != nil {
		return err
	}
	_, err := verifyInstalledQEMU(dest)
	return err
}

func installFromPrefix(prefix, dest string) error {
	src, err := filepath.Abs(prefix)
	if err != nil {
		return err
	}
	binSrc := filepath.Join(src, "bin")
	if _, err := os.Stat(binSrc); err != nil {
		binSrc = src
	}
	entries, err := os.ReadDir(binSrc)
	if err != nil {
		return fmt.Errorf("读取 %s：%w", binSrc, err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	// Only the host-arch emulator is installed: shipping every qemu-system-*
	// turns qemu/ into >1 GB for no benefit.
	binaries := selectHostBinaries(names)
	if len(binaries) == 0 {
		return fmt.Errorf("%s 下没有 %s / qemu-img", binSrc, hostQEMUFileName())
	}
	// A raw bottle extraction keeps @@HOMEBREW_*@@ install names. otoolDeps
	// hides @-prefixed deps from the bundler, so without this check the copy
	// would "succeed" and only fail later in dyld. --from must use an installed
	// prefix (absolute deps) or a self-contained archive; --url relocates.
	selfContained := false
	if runtime.GOOS == "darwin" {
		for _, name := range binaries {
			deps, err := otoolRawDeps(filepath.Join(binSrc, name))
			if err != nil {
				return err
			}
			for _, dep := range deps {
				if isHomebrewPlaceholder(dep) {
					return fmt.Errorf("源前缀 %s 的 %s 仍含 Homebrew 占位符 %s；请用 --url 安装 bottle，或改用已安装的 Homebrew 前缀", src, name, dep)
				}
				if strings.HasPrefix(dep, "@loader_path/") {
					selfContained = true
				}
			}
		}
	}
	binDst := filepath.Join(dest, "bin")
	if err := os.MkdirAll(binDst, 0o755); err != nil {
		return err
	}
	libDst := filepath.Join(dest, "lib")
	if err := os.MkdirAll(libDst, 0o755); err != nil {
		return err
	}
	copied := make(map[string]bool)
	for _, name := range binaries {
		srcPath := filepath.Join(binSrc, name)
		dstPath := filepath.Join(binDst, name)
		if err := copyFileMode(srcPath, dstPath, 0o755); err != nil {
			return err
		}
		if runtime.GOOS == "darwin" {
			if err := bundleDarwinDeps(dstPath, libDst, copied); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			// bundleDarwinDeps ends with a plain ad-hoc signature, which drops
			// com.apple.security.hypervisor. Re-sign with the entitlement or HVF
			// fails with HV_DENIED even on a working QEMU build.
			if err := signDarwinBinary(dstPath); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	if selfContained {
		// bundleDarwinDeps skips @loader_path deps: a self-contained prefix
		// already ships its dylibs under lib/, so copy that directory as-is.
		if st, err := os.Stat(filepath.Join(src, "lib")); err == nil && st.IsDir() {
			if err := copyDir(filepath.Join(src, "lib"), libDst); err != nil {
				return err
			}
		}
	}
	for _, share := range []string{filepath.Join(src, "share", "qemu"), filepath.Join(src, "share", "qemu", "edk2")} {
		if st, err := os.Stat(share); err == nil && st.IsDir() {
			rel, err := filepath.Rel(filepath.Join(src, "share"), share)
			if err != nil {
				continue
			}
			if err := copyDir(share, filepath.Join(dest, "share", rel)); err != nil {
				return err
			}
			break
		}
	}
	// Windows installers keep DLLs and firmware next to the exe.
	if runtime.GOOS == "windows" {
		if err := copyDir(binSrc, binDst); err != nil {
			return err
		}
	}
	return nil
}

// bundleDarwinDeps copies every non-system dylib into lib and rewrites the
// install names to @loader_path-relative paths. Recursion covers Homebrew's
// transitive dependencies.
func bundleDarwinDeps(binary, libDst string, copied map[string]bool) error {
	queue := []string{binary}
	for len(queue) > 0 {
		target := queue[0]
		queue = queue[1:]
		deps, err := otoolDeps(target)
		if err != nil {
			return err
		}
		for _, dep := range deps {
			if isSystemLib(dep) {
				continue
			}
			base := filepath.Base(dep)
			dst := filepath.Join(libDst, base)
			if !copied[base] {
				if _, err := os.Stat(dep); err != nil {
					return fmt.Errorf("依赖缺失 %s（来自 %s）", dep, target)
				}
				if err := copyFileMode(dep, dst, 0o644); err != nil {
					return err
				}
				copied[base] = true
				queue = append(queue, dst)
				if err := runQuiet("install_name_tool", "-id", "@loader_path/"+base, dst); err != nil {
					return err
				}
				if err := runQuiet("codesign", "--force", "--sign", "-", dst); err != nil {
					return err
				}
			}
			loader := "@loader_path/../lib/"
			if filepath.Dir(target) == libDst {
				loader = "@loader_path/"
			}
			if err := runQuiet("install_name_tool", "-change", dep, loader+base, target); err != nil {
				return err
			}
			if err := runQuiet("codesign", "--force", "--sign", "-", target); err != nil {
				return err
			}
		}
	}
	return runQuiet("codesign", "--force", "--sign", "-", binary)
}

// hypervisorEntitlements is the plist that keeps HVF usable after re-signing.
// A plain `codesign --force --sign -` produces an empty entitlement set and
// QEMU then fails hv_vm_create with HV_DENIED.
const hypervisorEntitlements = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>com.apple.security.hypervisor</key>
	<true/>
</dict>
</plist>
`

// signDarwinBinary ad-hoc signs one executable while preserving the
// hypervisor entitlement. Dylibs keep the plain signature bundleDarwinDeps
// applied; only the main emulator needs the entitlement.
func signDarwinBinary(binary string) error {
	plist, err := os.CreateTemp("", "qemu-entitlements-*.plist")
	if err != nil {
		return err
	}
	path := plist.Name()
	defer os.Remove(path)
	if _, err := plist.WriteString(hypervisorEntitlements); err != nil {
		plist.Close()
		return err
	}
	if err := plist.Close(); err != nil {
		return err
	}
	return runQuiet("codesign", "--force", "--sign", "-", "--entitlements", path, binary)
}

func otoolDeps(path string) ([]string, error) {
	return otoolDepsFiltered(path, true)
}

// otoolRawDeps keeps every install name, including @loader_path/@rpath entries
// and @@HOMEBREW_*@@ placeholders. Relocation needs the placeholders, which
// otoolDeps deliberately hides from the dylib bundler.
func otoolRawDeps(path string) ([]string, error) {
	return otoolDepsFiltered(path, false)
}

func otoolDepsFiltered(path string, skipLoaderPaths bool) ([]string, error) {
	out, err := exec.Command("otool", "-L", path).Output()
	if err != nil {
		return nil, fmt.Errorf("otool -L 失败：%w", err)
	}
	var deps []string
	for i, line := range strings.Split(string(out), "\n") {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		dep := fields[0]
		if skipLoaderPaths && strings.HasPrefix(dep, "@") {
			continue
		}
		deps = append(deps, dep)
	}
	return deps, nil
}

func isSystemLib(path string) bool {
	return strings.HasPrefix(path, "/usr/lib/") || strings.HasPrefix(path, "/System/")
}

func runQuiet(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s：%v %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func findQEMU(root string) (string, error) {
	var found []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name := d.Name()
		if strings.HasPrefix(name, "qemu-system-") {
			found = append(found, path)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		return "", fmt.Errorf("没有找到 qemu-system-*")
	}
	sort.Strings(found)
	return found[0], nil
}

func installFromURL(rawURL, dest string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	client := &http.Client{Timeout: 30 * time.Minute}
	resp, err := client.Get(rawURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	tmp, err := os.CreateTemp("", "qemu-archive-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	switch {
	case strings.HasSuffix(strings.ToLower(rawURL), ".zip") || strings.Contains(strings.ToLower(rawURL), ".zip?"):
		return unzip(tmpPath, dest)
	case strings.HasSuffix(strings.ToLower(rawURL), ".tar.gz") || strings.HasSuffix(strings.ToLower(rawURL), ".tgz"):
		return untarGz(tmpPath, dest)
	default:
		return fmt.Errorf("只支持 .zip / .tar.gz 压缩包")
	}
}

func unzip(archive, dest string) error {
	reader, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer reader.Close()
	for _, file := range reader.File {
		target, err := safeJoin(dest, file.Name)
		if err != nil {
			return err
		}
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := file.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, file.Mode().Perm())
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, rc)
		rc.Close()
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

func untarGz(archive, dest string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target, err := safeJoin(dest, header.Name)
		if err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, os.FileMode(header.Mode)&0o777)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		}
	}
}

func safeJoin(root, name string) (string, error) {
	clean := filepath.Clean(name)
	if clean == "." {
		return root, nil
	}
	if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return "", fmt.Errorf("压缩包包含非法路径：%s", name)
	}
	target := filepath.Join(root, clean)
	rel, err := filepath.Rel(root, target)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("压缩包包含越界路径：%s", name)
	}
	return target, nil
}

func copyFileMode(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if d.Type()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		mode := os.FileMode(0o644)
		if info, err := d.Info(); err == nil {
			mode = info.Mode().Perm()
		}
		return copyFileMode(path, target, mode)
	})
}
