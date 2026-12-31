package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"qemu-manager/internal/qemu"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

// Patch applies editable settings. Only stopped/error VMs may be modified;
// changes are persisted immediately and take effect on the next start.
func (s *Service) Patch(ctx context.Context, id string, req PatchRequest) (VMView, error) {
	vm, err := s.get(id)
	if err != nil {
		return VMView{}, err
	}
	if stateBusy(string(s.mgr.Runtime(id).State)) && !portOnlyPatch(req) {
		return VMView{}, qmerr.New("vm_running", 409, "虚拟机运行中，设置只能在停止时修改").
			WithDetail("id", id)
	}
	// The import gate is one-way: a manual re-block request is always
	// rejected; only ClearStartBlock can lift it.
	if req.StartBlock != nil && *req.StartBlock {
		return VMView{}, qmerr.New("invalid_argument", 400,
			"不支持通过 API 设置启动禁用，只能用 clear_start_block 解除").
			WithDetail("field", "start_block")
	}

	s.assignMu.Lock()
	defer s.assignMu.Unlock()

	if req.ResetUTMDefaults {
		if patchHasFields(req) {
			return VMView{}, qmerr.New("invalid_argument", 400,
				"reset_utm_defaults 不能与其它字段同时使用").WithDetail("field", "reset_utm_defaults")
		}
		return s.resetUTM(ctx, vm)
	}

	updated := cloneVM(vm)
	if err := s.applyPatch(ctx, updated, req); err != nil {
		return VMView{}, err
	}
	if _, err := s.store.Update(id, func(c *store.VM) error {
		*c = *updated
		return nil
	}); err != nil {
		return VMView{}, err
	}
	s.log.Info("vm patched", "vm", id)
	latest, err := s.get(id)
	if err != nil {
		return VMView{}, err
	}
	if latest.PortablePath != "" && latest.Source == store.SourceNew {
		if err := writePortableVM(latest); err != nil {
			s.log.Warn("write portable vm.json failed", "vm", id, "error", err)
		}
	}
	return s.view(latest, s.mgr.Runtime(id)), nil
}

// Notes limits for PATCH: at most 20 entries, 200 runes per entry,
// 2000 runes in total; any violation is a 400.
const (
	maxNoteLines      = 20
	maxNoteLineRunes  = 200
	maxNoteTotalRunes = 2000
)

func (s *Service) applyPatch(ctx context.Context, vm *store.VM, req PatchRequest) error {
	if err := ctx.Err(); err != nil {
		return qmerr.Wrap("internal", 500, "请求已取消", err)
	}
	if req.Name != nil {
		vm.Name = *req.Name
		if vm.Source == store.SourceUTM {
			vm.Overrides.Name = stringPtr(*req.Name)
		}
	}
	if req.MemoryMB != nil {
		vm.MemoryMB = *req.MemoryMB
		if vm.Source == store.SourceUTM {
			vm.Overrides.MemoryMB = intPtr(*req.MemoryMB)
		}
	}
	if req.CPUs != nil {
		vm.CPUs = *req.CPUs
		if vm.Source == store.SourceUTM {
			vm.Overrides.CPUs = intPtr(*req.CPUs)
		}
	}
	if req.CPUModel != nil {
		vm.CPUModel = *req.CPUModel
		if vm.Source == store.SourceUTM {
			vm.Overrides.CPUModel = stringPtr(*req.CPUModel)
		}
	}
	if req.Accel != nil {
		vm.Accel = *req.Accel
		if vm.Source == store.SourceUTM {
			vm.Overrides.Accel = stringPtr(*req.Accel)
		}
	}
	if req.XRes != nil {
		vm.Display.XRes = *req.XRes
		if vm.Source == store.SourceUTM {
			vm.Overrides.XRes = intPtr(*req.XRes)
		}
	}
	if req.YRes != nil {
		vm.Display.YRes = *req.YRes
		if vm.Source == store.SourceUTM {
			vm.Overrides.YRes = intPtr(*req.YRes)
		}
	}
	if req.Input != nil {
		mode := store.InputMode(*req.Input)
		switch mode {
		case store.InputNone, store.InputVirtIO, store.InputUSB:
			vm.Input = mode
			if vm.Source == store.SourceUTM {
				m := mode
				vm.Overrides.Input = &m
			}
		default:
			return qmerr.New("invalid_argument", 400, "input 必须是 none/virtio/usb").
				WithDetail("field", "input")
		}
	}
	if req.Audio != nil {
		vm.Audio = *req.Audio
		if vm.Source == store.SourceUTM {
			vm.Overrides.Audio = boolPtr(*req.Audio)
		}
	}
	if req.ExtraArgs != nil {
		if err := store.ValidateExtraArgs(*req.ExtraArgs); err != nil {
			return err
		}
		vm.ExtraArgs = append([]string(nil), (*req.ExtraArgs)...)
		if vm.Source == store.SourceUTM {
			args := append([]string(nil), (*req.ExtraArgs)...)
			vm.Overrides.ExtraArgs = &args
		}
	}
	if req.Notes != nil {
		// Notes share the store field with import-time migration notes; an
		// empty array clears them. Manager-owned, so never mirrored into
		// Overrides and never written back to the UTM config.
		notes := make([]string, 0, len(*req.Notes))
		total := 0
		for _, line := range *req.Notes {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			n := utf8.RuneCountInString(line)
			if n > maxNoteLineRunes {
				return qmerr.New("invalid_argument", 400, fmt.Sprintf("单条备注不能超过 %d 字", maxNoteLineRunes)).
					WithDetail("field", "notes")
			}
			total += n
			notes = append(notes, line)
		}
		if len(notes) > maxNoteLines {
			return qmerr.New("invalid_argument", 400, fmt.Sprintf("备注最多 %d 条", maxNoteLines)).
				WithDetail("field", "notes")
		}
		if total > maxNoteTotalRunes {
			return qmerr.New("invalid_argument", 400, fmt.Sprintf("备注合计不能超过 %d 字", maxNoteTotalRunes)).
				WithDetail("field", "notes")
		}
		vm.Notes = notes
	}
	if req.Group != nil {
		// Group is pure manager-side metadata: trimmed before persisting, so
		// the stored value matches what the sidebar renders. Empty clears it.
		group := strings.TrimSpace(*req.Group)
		if err := store.ValidateGroup(group); err != nil {
			return err
		}
		vm.Group = group
	}
	if req.LANAccess != nil {
		if vm.Network == nil {
			return qmerr.New("invalid_argument", 400, "该虚拟机没有网卡，无法设置局域网访问").
				WithDetail("field", "lan_access")
		}
		vm.Network.LANAccess = boolPtr(*req.LANAccess)
		if vm.Source == store.SourceUTM {
			vm.Overrides.LANAccess = boolPtr(*req.LANAccess)
		}
	}
	if req.NetworkMode != nil {
		mode := strings.ToLower(strings.TrimSpace(*req.NetworkMode))
		switch mode {
		case "user", "bridged":
		default:
			return qmerr.New("invalid_argument", 400, "网络模式必须是 user 或 bridged").
				WithDetail("field", "network_mode")
		}
		if mode == "bridged" && runtime.GOOS != "darwin" {
			return qmerr.New("invalid_argument", 400, "桥接模式仅支持 macOS（socket_vmnet）").
				WithDetail("field", "network_mode")
		}
		if vm.Network == nil {
			return qmerr.New("invalid_argument", 400, "该虚拟机没有网卡，无法切换网络模式").
				WithDetail("field", "network_mode")
		}
		vm.Network.Mode = mode
		if mode == "bridged" && strings.TrimSpace(vm.Network.Bridge) == "" {
			vm.Network.Bridge = strings.TrimSpace(s.cfg.BridgedInterface)
		}
	}
	if req.CDISO != nil {
		isoPath := strings.TrimSpace(*req.CDISO)
		if isoPath == "" {
			vm.Disks = removeCDs(vm.Disks)
		} else {
			st, err := os.Stat(isoPath)
			if err != nil || !st.Mode().IsRegular() {
				return qmerr.New("invalid_argument", 400, "ISO 文件不存在或不是普通文件").
					WithDetail("field", "cd_iso").WithDetail("path", isoPath)
			}
			vm.Disks = replaceOrInsertCD(vm.Disks, isoPath)
			for i := range vm.Disks {
				if vm.Disks[i].Media == "cdrom" && vm.Disks[i].Path == isoPath {
					vm.Disks[i].ActualSizeBytes = st.Size()
				}
			}
		}
		if vm.Source == store.SourceUTM {
			vm.Overrides.CDISO = stringPtr(isoPath)
		}
		if vm.Profile != "" && req.BootMode == nil {
			p, err := s.loadProfile(ctx, vm.Profile)
			if err != nil {
				return err
			}
			if p != nil {
				vm.KernelCmdline = profileCmdline(p, isoPath != "")
			}
		}
	}

	used := s.usedExcluding(vm.ID)
	if req.VNCPort != nil {
		switch {
		case *req.VNCPort == 0:
			// Back to automatic: clear the manual pin and keep the current
			// number as the current value. A missing/invalid value is
			// materialised so the record stays startable.
			vm.Overrides.VNCPort = nil
			if vm.Display.VNCPort <= 0 || s.alloc.Validate(qemu.PortVNC, vm.Display.VNCPort, used) != nil {
				vm.Display.VNCPort = 0
				if err := s.alloc.Assign(vm, used); err != nil {
					return err
				}
			}
		case *req.VNCPort < 0:
			return qmerr.New("invalid_argument", 400, "VNC 端口必须为 0（自动）或 5910-5999").
				WithDetail("field", "vnc_port")
		default:
			if err := s.alloc.Validate(qemu.PortVNC, *req.VNCPort, used); err != nil {
				return err
			}
			vm.Display.VNCPort = *req.VNCPort
			// An explicit pick is a manual pin: start/restart must never move
			// it automatically. Overrides records it for UTM records too.
			p := *req.VNCPort
			vm.Overrides.VNCPort = &p
		}
	}

	if req.SSHForward != nil || req.SSHHostPort != nil {
		// The VNC allocation above added this VM's new port to used; refresh so
		// the second Assign does not flag the VM's own port as foreign.
		used = s.usedExcluding(vm.ID)
		enabled := sshHostPort(vm) > 0 || (vm.Network != nil && hasGuestSSH(vm.Network))
		if req.SSHForward != nil {
			enabled = *req.SSHForward
		}
		hostPort := 0
		if req.SSHHostPort != nil {
			switch {
			case *req.SSHHostPort < 0:
				return qmerr.New("invalid_argument", 400, "SSH 主机端口不能为负数").
					WithDetail("field", "ssh_host_port")
			case *req.SSHHostPort == 0:
				// Back to automatic: keep the current port and drop the pin.
				hostPort = sshHostPort(vm)
				if req.SSHForward == nil {
					enabled = true
				}
				vm.Overrides.SSHHostPort = nil
			default:
				hostPort = *req.SSHHostPort
				enabled = true
				p := hostPort
				vm.Overrides.SSHHostPort = &p
			}
		}
		setSSHForward(vm, enabled, hostPort)
		if err := s.alloc.Assign(vm, used); err != nil {
			return err
		}
		if sshHostPort(vm) == 0 {
			// A disabled forward has no port to pin.
			vm.Overrides.SSHHostPort = nil
		}
		if vm.Source == store.SourceUTM {
			b := enabled
			vm.Overrides.SSHForward = &b
		}
	}

	if req.BootMode != nil {
		if vm.Profile == "" {
			return qmerr.New("invalid_argument", 400, "只有机型虚拟机支持切换安装/运行启动模式").
				WithDetail("field", "boot_mode")
		}
		p, err := s.loadProfile(ctx, vm.Profile)
		if err != nil {
			return err
		}
		switch strings.ToLower(strings.TrimSpace(*req.BootMode)) {
		case "install", "live":
			if p == nil || p.AppendLive == "" {
				return qmerr.New("invalid_argument", 400, "该机型没有安装模式命令行").
					WithDetail("field", "boot_mode")
			}
			vm.KernelCmdline = p.AppendLive
		case "run", "installed":
			if p == nil || p.AppendRun == "" {
				return qmerr.New("invalid_argument", 400, "该机型没有运行模式命令行").
					WithDetail("field", "boot_mode")
			}
			vm.KernelCmdline = p.AppendRun
		default:
			return qmerr.New("invalid_argument", 400, "boot_mode 必须是 install 或 run").
				WithDetail("field", "boot_mode")
		}
	}

	if req.ClearStartBlock {
		// One-way release: the import normalizer is the only writer that
		// sets these fields, so PATCH can never re-block from here.
		vm.StartBlocked = false
		vm.StartBlockReasons = nil
	}

	if err := store.ValidateVM(vm); err != nil {
		return err
	}
	return nil
}

func (s *Service) resetUTM(ctx context.Context, vm *store.VM) (VMView, error) {
	if vm.Source != store.SourceUTM {
		return VMView{}, qmerr.New("invalid_argument", 400,
			"只有导入的 UTM 虚拟机可以恢复默认设置").WithDetail("field", "reset_utm_defaults")
	}
	if vm.UTMPath == "" {
		return VMView{}, qmerr.New("utm_missing", 409, "该虚拟机没有 UTM 路径").
			WithDetail("id", vm.ID)
	}
	if st, err := os.Stat(vm.UTMPath); err != nil || !st.IsDir() {
		return VMView{}, qmerr.New("utm_missing", 409, "UTM bundle 不存在，无法恢复默认").
			WithDetail("path", vm.UTMPath)
	}
	bundle, err := s.parseBundle(ctx, vm.UTMPath)
	if err != nil {
		return VMView{}, err
	}
	fresh, err := s.newNormalizer().Normalize(ctx, bundle)
	if err != nil {
		return VMView{}, err
	}

	fresh.ID = vm.ID
	fresh.UTMUUID = vm.UTMUUID
	fresh.UTMPath = vm.UTMPath
	fresh.ImportedAt = vm.ImportedAt
	fresh.CreatedAt = vm.CreatedAt
	fresh.Overrides = store.Overrides{}
	// Group is user-owned manager metadata, not a UTM value; a reset must not
	// wipe it.
	fresh.Group = vm.Group
	fresh.Display.VNCPort = vm.Display.VNCPort
	// LAN access is a manager-only decision, not a UTM value; keep it across
	// resets and remember it in Overrides for later resets.
	if fresh.Network != nil {
		flag := true
		if vm.Network != nil {
			flag = vm.Network.LANAccessEnabled()
		}
		fresh.Network.LANAccess = boolPtr(flag)
		if vm.Overrides.LANAccess != nil {
			flag = *vm.Overrides.LANAccess
			fresh.Network.LANAccess = boolPtr(flag)
			fresh.Overrides.LANAccess = boolPtr(flag)
		}
	}
	if old := sshHostPort(vm); old > 0 && fresh.Network != nil {
		for i := range fresh.Network.HostFwd {
			if fresh.Network.HostFwd[i].GuestPort == 22 {
				fresh.Network.HostFwd[i].HostPort = old
				break
			}
		}
	}
	for i := range fresh.Serial {
		if i < len(vm.Serial) && vm.Serial[i].Port > 0 {
			fresh.Serial[i].Port = vm.Serial[i].Port
		}
	}
	// A vars file created by the manager is kept; UTM-owned NVRAM follows the
	// re-parsed bundle so a repaired bundle can be picked up.
	if vm.VarsSource == "fresh" {
		fresh.VarsPath = vm.VarsPath
		if fresh.VarsPath == "" {
			fresh.VarsPath = filepath.Join(s.cfg.VarsDir(), vm.ID+".fd")
		}
		fresh.VarsFormat = vm.VarsFormat
		fresh.VarsSource = vm.VarsSource
	}

	if err := s.alloc.Assign(fresh, s.usedExcluding(vm.ID)); err != nil {
		return VMView{}, err
	}
	if _, err := s.store.Update(vm.ID, func(c *store.VM) error {
		*c = *fresh
		return nil
	}); err != nil {
		return VMView{}, err
	}
	s.clearDriftCache(vm.ID)
	s.log.Info("utm defaults restored", "vm", vm.ID, "utm_path", vm.UTMPath)
	latest, err := s.get(vm.ID)
	if err != nil {
		return VMView{}, err
	}
	return s.view(latest, s.mgr.Runtime(vm.ID)), nil
}

func patchHasFields(req PatchRequest) bool {
	return req.Name != nil || req.MemoryMB != nil || req.CPUs != nil ||
		req.CPUModel != nil || req.Accel != nil || req.VNCPort != nil ||
		req.SSHForward != nil || req.SSHHostPort != nil || req.XRes != nil ||
		req.YRes != nil || req.Input != nil || req.Audio != nil ||
		req.CDISO != nil || req.ExtraArgs != nil || req.Notes != nil ||
		req.Group != nil ||
		req.LANAccess != nil || req.NetworkMode != nil || req.ClearStartBlock
}

// portOnlyPatch allows the connection-card port editors, the notes editor and
// the group editor to work while a VM is running: only recorded values change,
// the running QEMU keeps its current argv. Ports apply on the next start;
// notes and group are pure manager-side metadata and never reach the QEMU
// command line. Every other field keeps the stopped-only rule.
func portOnlyPatch(req PatchRequest) bool {
	if req.VNCPort == nil && req.SSHHostPort == nil && req.Notes == nil && req.Group == nil {
		return false
	}
	return req.Name == nil && req.MemoryMB == nil && req.CPUs == nil &&
		req.CPUModel == nil && req.Accel == nil && req.SSHForward == nil &&
		req.XRes == nil && req.YRes == nil && req.Input == nil &&
		req.Audio == nil && req.CDISO == nil && req.ExtraArgs == nil &&
		req.LANAccess == nil && req.NetworkMode == nil && req.BootMode == nil &&
		!req.ClearStartBlock && req.StartBlock == nil && !req.ResetUTMDefaults
}

func hasGuestSSH(n *store.Network) bool {
	if n == nil {
		return false
	}
	for _, fwd := range n.HostFwd {
		if fwd.GuestPort == 22 && fwd.Protocol == "tcp" {
			return true
		}
	}
	return false
}

func stringPtr(v string) *string { return &v }
func intPtr(v int) *int          { return &v }
func boolPtr(v bool) *bool       { return &v }
