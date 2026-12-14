package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

type installQEMUOptions struct {
	from  string
	url   string
	dest  string
	force bool
}

// runInstallQEMU copies a local QEMU prefix or downloads a relocatable archive
// into <exe>/qemu. It never touches the system QEMU installation.
func runInstallQEMU(args []string, stdout, stderr io.Writer) int {
	opts := installQEMUOptions{}
	fs := flag.NewFlagSet("install-qemu", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.from, "from", "", "existing QEMU prefix (contains bin/qemu-system-*)")
	fs.StringVar(&opts.url, "url", "", "zip or tar.gz archive URL")
	fs.StringVar(&opts.dest, "dest", "", "destination directory (default: <exe>/qemu)")
	fs.BoolVar(&opts.force, "force", false, "replace an existing destination")
	if err := fs.Parse(args); err != nil {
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
		if err := os.RemoveAll(opts.dest); err != nil {
			fmt.Fprintf(stderr, "清理旧目录失败：%v\n", err)
			return exitError
		}
	}

	switch {
	case opts.url != "":
		if err := installFromURL(opts.url, opts.dest); err != nil {
			fmt.Fprintf(stderr, "下载安装失败：%v\n", err)
			return exitError
		}
	case opts.from != "":
		if err := installFromPrefix(opts.from, opts.dest); err != nil {
			fmt.Fprintf(stderr, "复制 QEMU 失败：%v\n", err)
			return exitError
		}
	case runtime.GOOS == "darwin":
		prefix, err := brewPrefix()
		if err != nil {
			fmt.Fprintf(stderr, "未指定 --from/--url，且找不到 Homebrew QEMU：%v\n", err)
			return exitError
		}
		if err := installFromPrefix(prefix, opts.dest); err != nil {
			fmt.Fprintf(stderr, "打包 Homebrew QEMU 失败：%v\n", err)
			return exitError
		}
	default:
		fmt.Fprintf(stderr, "本平台请用 --from <QEMU 目录> 或 --url <压缩包> 安装 QEMU\n")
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
	var binaries []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, "qemu-system-") || name == "qemu-img" {
			binaries = append(binaries, name)
		}
	}
	if len(binaries) == 0 {
		return fmt.Errorf("%s 下没有 qemu-system-* / qemu-img", binSrc)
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

func otoolDeps(path string) ([]string, error) {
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
		if strings.HasPrefix(dep, "@") {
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
