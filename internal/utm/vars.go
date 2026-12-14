package utm

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

// minEFIVarsSize is the smallest plausible edk2 NVRAM image: 528 KiB on x86,
// 64 MiB on aarch64. The template's own size is authoritative.
const minEFIVarsSize int64 = 512 * 1024

// EnsureVars prepares the UEFI vars pflash file. Bundles are never modified:
// a UTM-owned vars file must already exist, while a "fresh" vars file is
// copied from the platform firmware template.
func (n *Normalizer) EnsureVars(vm *store.VM) error {
	template := n.VarsTemplate
	return EnsureVars(template, vm)
}

// EnsureVars is the package-level implementation shared with internal/qemu.
func EnsureVars(templatePath string, vm *store.VM) error {
	if vm == nil || vm.Firmware != store.FirmwareUEFI {
		return nil
	}
	if vm.VarsPath == "" {
		return qmerr.New("vars_missing", 409, "UEFI VM 缺少 vars 路径").WithDetail("id", vm.ID)
	}
	if vm.VarsSource == "utm" {
		if _, err := os.Stat(vm.VarsPath); err != nil {
			return qmerr.Wrap("vars_missing", 409,
				"UTM efi_vars.fd 缺失，拒绝静默替换（可能丢失 UEFI 启动项）", err).
				WithDetail("path", vm.VarsPath)
		}
		return nil
	}

	if st, err := os.Stat(vm.VarsPath); err == nil {
		if st.Mode().IsRegular() && st.Size() >= minEFIVarsSize {
			return nil
		}
		// Never overwrite an existing file: it may be intentional NVRAM with
		// boot entries, and a wrong size means something is already off.
		return qmerr.New("vars_missing", 409,
			fmt.Sprintf("UEFI vars 文件大小异常（%d 字节），拒绝覆盖", st.Size())).
			WithDetail("path", vm.VarsPath)
	} else if !os.IsNotExist(err) {
		return qmerr.Wrap("vars_missing", 409, "无法检查 UEFI vars 文件", err).
			WithDetail("path", vm.VarsPath)
	}
	if templatePath == "" {
		return qmerr.New("firmware_missing", 503, "未配置 UEFI vars 模板")
	}
	tpl, err := os.Stat(templatePath)
	if err != nil {
		return qmerr.Wrap("firmware_missing", 503,
			fmt.Sprintf("UEFI vars 模板不存在：%s", templatePath), err).WithDetail("path", templatePath)
	}
	if tpl.Size() < minEFIVarsSize {
		return qmerr.New("firmware_missing", 503,
			fmt.Sprintf("UEFI vars 模板大小 %d 异常：%s", tpl.Size(), templatePath)).
			WithDetail("path", templatePath)
	}
	if err := os.MkdirAll(filepath.Dir(vm.VarsPath), 0o700); err != nil {
		return fmt.Errorf("create vars dir: %w", err)
	}
	if err := copyFile0600(templatePath, vm.VarsPath, tpl.Size()); err != nil {
		return qmerr.Wrap("vars_missing", 409, "复制 UEFI vars 模板失败", err).
			WithDetail("path", vm.VarsPath)
	}
	return nil
}

func copyFile0600(src, dst string, wantSize int64) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()

	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	if err := out.Chmod(0o600); err != nil {
		out.Close()
		os.Remove(tmp)
		return fmt.Errorf("chmod %s: %w", tmp, err)
	}
	n, copyErr := io.Copy(out, in)
	if copyErr == nil && n != wantSize {
		copyErr = fmt.Errorf("copied %d bytes, want %d", n, wantSize)
	}
	if copyErr != nil {
		out.Close()
		os.Remove(tmp)
		return copyErr
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return fmt.Errorf("sync %s: %w", tmp, err)
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("close %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("rename %s: %w", dst, err)
	}
	return nil
}
