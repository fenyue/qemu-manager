package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

// Profile is a built-in machine recipe (9000c / 9000x). Files live in
// <drivers_dir>/profiles/*.json so a portable bundle can add more without a
// rebuild.
type Profile struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Machine     string `json:"machine"`
	Accel       string `json:"accel"`
	CPUModel    string `json:"cpu_model"`
	MemoryMB    int    `json:"memory_mb"`
	CPUs        int    `json:"cpus"`
	DiskBus     string `json:"disk_bus"`
	DiskGB      int    `json:"disk_gb"`
	Network     string `json:"network_hardware"`
	Serial      bool   `json:"serial"`
	Kernel      string `json:"kernel"`
	Initrd      string `json:"initrd"`
	AppendLive  string `json:"append_live"`
	AppendRun   string `json:"append_run"`
	RequiresISO bool   `json:"requires_iso"`
}

// ProfileInfo is the API view with resolved paths and availability.
type ProfileInfo struct {
	Profile
	Available  bool     `json:"available"`
	KernelPath string   `json:"kernel_path"`
	InitrdPath string   `json:"initrd_path"`
	Missing    []string `json:"missing"`
}

func (s *Service) profileDir() string {
	if s.cfg.DriversDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.DriversDir, "profiles")
}

// Profiles reads every *.json profile. A malformed file is skipped with a log
// line instead of failing the whole list.
func (s *Service) Profiles(ctx context.Context) ([]ProfileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir := s.profileDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []ProfileInfo{}, nil
		}
		return nil, err
	}
	out := make([]ProfileInfo, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			s.log.Warn("read profile failed", "file", entry.Name(), "error", err)
			continue
		}
		var p Profile
		if err := json.Unmarshal(data, &p); err != nil {
			s.log.Warn("parse profile failed", "file", entry.Name(), "error", err)
			continue
		}
		if p.ID == "" {
			p.ID = strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		}
		out = append(out, s.profileInfo(p))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *Service) profileInfo(p Profile) ProfileInfo {
	info := ProfileInfo{Profile: p, Missing: []string{}}
	info.KernelPath = s.profilePath(p.Kernel)
	info.InitrdPath = s.profilePath(p.Initrd)
	if info.KernelPath == "" || !s.fileOK(info.KernelPath) {
		info.Missing = append(info.Missing, "kernel")
	}
	if info.InitrdPath == "" || !s.fileOK(info.InitrdPath) {
		info.Missing = append(info.Missing, "initrd")
	}
	info.Available = len(info.Missing) == 0
	return info
}

func (s *Service) profilePath(rel string) string {
	if strings.TrimSpace(rel) == "" || s.cfg.DriversDir == "" {
		return ""
	}
	if filepath.IsAbs(rel) {
		return rel
	}
	return filepath.Join(s.cfg.DriversDir, rel)
}

// loadProfile finds one profile by ID. Unknown IDs are a 400 so the UI does not
// silently create a plain VM when the user picked a machine type.
func (s *Service) loadProfile(ctx context.Context, id string) (*ProfileInfo, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, nil
	}
	all, err := s.Profiles(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].ID == id {
			return &all[i], nil
		}
	}
	return nil, qmerr.New("unknown_profile", 400, "未知机型："+id).WithDetail("profile", id)
}

// applyProfile fills a VM record from a machine profile. Explicit request
// values win; the profile only supplies defaults and firmware/args that the
// 9000 kernels require.
func (s *Service) applyProfile(vm *store.VM, p *ProfileInfo, isoPath string) error {
	if p == nil {
		return nil
	}
	vm.Profile = p.ID
	vm.Machine = p.Machine
	vm.Firmware = store.FirmwareKernel
	vm.KernelPath = p.KernelPath
	vm.InitrdPath = p.InitrdPath
	vm.KernelCmdline = profileCmdline(p, isoPath != "")
	if p.CPUs > 0 && vm.CPUs == 0 {
		vm.CPUs = p.CPUs
	}
	if p.MemoryMB > 0 && vm.MemoryMB == 0 {
		vm.MemoryMB = p.MemoryMB
	}
	if p.CPUModel != "" {
		vm.CPUModel = p.CPUModel
	}
	if p.Accel != "" {
		vm.Accel = p.Accel
	}
	if vm.Network != nil && p.Network != "" {
		vm.Network.Hardware = p.Network
	}
	if p.Serial {
		vm.Serial = []store.Serial{{Hardware: "pci-serial"}}
	}
	if !s.fileOK(p.KernelPath) {
		return qmerr.New("profile_incomplete", 409, "机型内核文件缺失："+p.KernelPath).WithDetail("path", p.KernelPath)
	}
	if !s.fileOK(p.InitrdPath) {
		return qmerr.New("profile_incomplete", 409, "机型 initrd 文件缺失："+p.InitrdPath).WithDetail("path", p.InitrdPath)
	}
	return nil
}

// profileCmdline picks the installer (live) or installed-system command line.
func profileCmdline(p *ProfileInfo, install bool) string {
	if install && p.AppendLive != "" {
		return p.AppendLive
	}
	return p.AppendRun
}
