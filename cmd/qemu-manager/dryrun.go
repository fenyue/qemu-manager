package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qemu"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
	"qemu-manager/internal/utm"
)

type dryRunOptions struct {
	vmID    string
	idAlias string
	utmPath string
	json    bool
}

// dryRunReport is the stable JSON shape used by acceptance scripts. Extra
// fields are additive; argv/qmp_socket/warnings match design.md §11.1.
type dryRunReport struct {
	VMID           string         `json:"vm_id"`
	Name           string         `json:"name"`
	Source         string         `json:"source,omitempty"`
	UTMPath        string         `json:"utm_path,omitempty"`
	Argv           []string       `json:"argv"`
	Ports          dryRunPorts    `json:"ports"`
	QMPSocket      string         `json:"qmp_socket"`
	PIDFile        string         `json:"pid_file"`
	LogPath        string         `json:"log_path"`
	VarsPath       string         `json:"vars_path,omitempty"`
	Warnings       []string       `json:"warnings"`
	Blocked        bool           `json:"blocked"`
	BlockedReasons []string       `json:"blocked_reasons,omitempty"`
	Error          *dryRunFailure `json:"error,omitempty"`
}

type dryRunPorts struct {
	VNC    int   `json:"vnc"`
	SSH    int   `json:"ssh"`
	Serial []int `json:"serial"`
}

type dryRunFailure struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func runDryRun(args []string, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		printDryRunUsage(stdout)
		return exitOK
	}
	var opts dryRunOptions
	rest, err := splitCustomFlags(args,
		map[string]*string{"--vm": &opts.vmID, "--id": &opts.idAlias, "--utm": &opts.utmPath},
		map[string]*bool{"--json": &opts.json},
	)
	if err != nil {
		fmt.Fprintf(stderr, "dry-run: %v\n", err)
		return exitError
	}
	if opts.vmID == "" {
		opts.vmID = opts.idAlias
	}
	selectors := 0
	for _, s := range []string{opts.vmID, opts.utmPath} {
		if strings.TrimSpace(s) != "" {
			selectors++
		}
	}
	if selectors != 1 {
		fmt.Fprintf(stderr, "dry-run: 必须且只能指定 --vm <id>（或 --id <id>）与 --utm <bundle> 之一\n")
		return exitError
	}

	cfg, err := loadConfig(rest)
	if err != nil {
		fmt.Fprintf(stderr, "dry-run: %v\n", err)
		return exitError
	}
	st, err := openStoreReadOnly(cfg.StateDir)
	if err != nil {
		fmt.Fprintf(stderr, "dry-run: %v\n", err)
		return exitError
	}

	report, planErr := buildDryRunReport(context.Background(), cfg, st, opts)
	if err := printDryRunReport(stdout, report, opts.json); err != nil {
		fmt.Fprintf(stderr, "dry-run: %v\n", err)
		return exitError
	}
	if planErr != nil {
		fmt.Fprintf(stderr, "dry-run: %v\n", planErr)
	}
	return dryRunExitCode(planErr)
}

// openStoreReadOnly returns nil when the state directory does not exist yet.
// dry-run must not create state or token files.
func openStoreReadOnly(stateDir string) (*store.Store, error) {
	if _, err := os.Stat(stateDir); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return store.Open(stateDir)
}

// buildDryRunReport never creates vars, opens ports or starts a process. Zero
// ports are filled in memory with a no-op probe so the argv matches a real
// launch without touching the store.
func buildDryRunReport(ctx context.Context, cfg config.Config, st *store.Store, opts dryRunOptions) (dryRunReport, error) {
	var vm *store.VM
	if opts.utmPath != "" {
		bundle, err := utm.ParseBundle(ctx, opts.utmPath)
		if err != nil {
			return dryRunReport{}, err
		}
		normalizer := &utm.Normalizer{
			Prober:       utm.NewQemuImgProber(cfg.QEMUImg),
			VarsDir:      cfg.VarsDir(),
			VarsTemplate: cfg.FirmwareVars,
		}
		vm, err = normalizer.Normalize(ctx, bundle)
		if err != nil {
			return dryRunReport{}, err
		}
	} else {
		id := strings.TrimSpace(opts.vmID)
		if st == nil {
			return dryRunReport{}, qmerr.New(qmerr.CodeNotFound, 404,
				fmt.Sprintf("VM 不存在：%s（状态目录尚未创建）", id)).WithDetail("id", id)
		}
		var ok bool
		vm, ok = st.Get(id)
		if !ok {
			vm, ok = st.Get(strings.ToUpper(id))
		}
		if !ok {
			return dryRunReport{}, qmerr.New(qmerr.CodeNotFound, 404,
				fmt.Sprintf("VM 不存在：%s", id)).WithDetail("id", id)
		}
	}

	report := newDryRunReport(cfg, vm)

	used := make(map[int]string)
	if st != nil {
		used = st.UsedPorts()
	}
	for port, owner := range used {
		if owner == vm.ID {
			delete(used, port)
		}
	}
	// The probe is intentionally a no-op: dry-run must not bind sockets.
	alloc := qemu.NewAllocatorWithProbe(cfg, func(int) error { return nil })
	if err := alloc.Assign(vm, used); err != nil {
		report.setFailure(err)
		return report, err
	}
	report.Ports = dryRunPorts{
		VNC:    vm.Display.VNCPort,
		Serial: []int{},
	}
	for _, fwd := range hostForwards(vm) {
		if fwd.GuestPort == 22 {
			report.Ports.SSH = fwd.HostPort
			break
		}
	}
	for _, serial := range vm.Serial {
		report.Ports.Serial = append(report.Ports.Serial, serial.Port)
	}

	plan, err := qemu.BuildPlan(cfg, vm)
	if err != nil {
		report.setFailure(err)
		return report, err
	}
	report.Argv = plan.Argv
	if report.Argv == nil {
		report.Argv = []string{}
	}
	report.QMPSocket = plan.QMPPath
	report.PIDFile = plan.PIDPath
	report.LogPath = plan.LogPath
	report.VarsPath = plan.VarsPath
	report.Ports = dryRunPorts{VNC: plan.VNCPort, SSH: plan.SSHHostPort, Serial: []int{}}
	report.Ports.Serial = append(report.Ports.Serial, plan.SerialPorts...)
	report.Warnings = mergeWarnings(report.Warnings, plan.Warnings)
	return report, nil
}

func newDryRunReport(cfg config.Config, vm *store.VM) dryRunReport {
	report := dryRunReport{
		VMID:           vm.ID,
		Name:           vm.Name,
		Source:         string(vm.Source),
		UTMPath:        vm.UTMPath,
		Argv:           []string{},
		QMPSocket:      cfg.QMPSocket(vm.ID),
		PIDFile:        cfg.PIDFile(vm.ID),
		LogPath:        cfg.LogPath(vm.ID),
		VarsPath:       vm.VarsPath,
		Warnings:       mergeWarnings(vm.Notes),
		Blocked:        vm.StartBlocked,
		BlockedReasons: append([]string{}, vm.StartBlockReasons...),
		Ports: dryRunPorts{
			VNC:    vm.Display.VNCPort,
			Serial: []int{},
		},
	}
	if report.Warnings == nil {
		report.Warnings = []string{}
	}
	return report
}

func (r *dryRunReport) setFailure(err error) {
	qe := qmerr.From(err)
	r.Error = &dryRunFailure{Code: qe.Code, Message: qe.Message, Details: qe.Details}
	if qe.Code == qmerr.CodeVMBlocked || qe.Code == qmerr.CodeVMBroken {
		r.Blocked = true
	}
	if r.Blocked {
		r.BlockedReasons = mergeWarnings(r.BlockedReasons, []string{qe.Message})
	}
}

func hostForwards(vm *store.VM) []store.HostFwd {
	if vm == nil || vm.Network == nil {
		return nil
	}
	return vm.Network.HostFwd
}

func mergeWarnings(groups ...[]string) []string {
	out := make([]string, 0)
	seen := make(map[string]struct{})
	for _, group := range groups {
		for _, warning := range group {
			if warning == "" {
				continue
			}
			if _, exists := seen[warning]; exists {
				continue
			}
			seen[warning] = struct{}{}
			out = append(out, warning)
		}
	}
	return out
}

func dryRunExitCode(err error) int {
	if err == nil {
		return exitOK
	}
	qe := qmerr.From(err)
	switch qe.Code {
	case qmerr.CodeNotFound:
		return exitMissing
	case qmerr.CodeVMBlocked,
		qmerr.CodeVMBroken,
		qmerr.CodeVarsMissing,
		qmerr.CodeKernelMissing,
		qmerr.CodeDiskMissing,
		qmerr.CodeFirmwareMissing,
		qmerr.CodeQEMUNotFound:
		return exitBlocked
	default:
		return exitError
	}
}

func printDryRunReport(w io.Writer, report dryRunReport, asJSON bool) error {
	if asJSON {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return fmt.Errorf("encode dry-run JSON: %w", err)
		}
		if _, err := w.Write(append(data, '\n')); err != nil {
			return err
		}
		return nil
	}
	fmt.Fprintf(w, "vm: %s (%s)\n", report.Name, report.VMID)
	if report.Source != "" {
		fmt.Fprintf(w, "source: %s\n", report.Source)
	}
	if report.UTMPath != "" {
		fmt.Fprintf(w, "utm: %s\n", report.UTMPath)
	}
	fmt.Fprintf(w, "blocked: %t\n", report.Blocked)
	for _, reason := range report.BlockedReasons {
		fmt.Fprintf(w, "  reason: %s\n", reason)
	}
	if len(report.Warnings) > 0 {
		fmt.Fprintln(w, "warnings:")
		for _, warning := range report.Warnings {
			fmt.Fprintf(w, "  - %s\n", warning)
		}
	}
	fmt.Fprintf(w, "ports: vnc=%d ssh=%d serial=%v\n",
		report.Ports.VNC, report.Ports.SSH, report.Ports.Serial)
	fmt.Fprintf(w, "qmp_socket: %s\n", report.QMPSocket)
	fmt.Fprintf(w, "pid_file: %s\n", report.PIDFile)
	if report.VarsPath != "" {
		fmt.Fprintf(w, "vars_path: %s\n", report.VarsPath)
	}
	if len(report.Argv) > 0 {
		fmt.Fprintf(w, "command: %s\n", strings.Join(report.Argv, " "))
	}
	fmt.Fprintln(w, "argv:")
	for _, arg := range report.Argv {
		fmt.Fprintf(w, "  %s\n", arg)
	}
	if report.Error != nil {
		fmt.Fprintf(w, "error: %s: %s\n", report.Error.Code, report.Error.Message)
	}
	return nil
}

func printDryRunUsage(w io.Writer) {
	fmt.Fprint(w, `用法: qemu-manager dry-run (--vm <id> | --utm <bundle>) [--json] [flags]

只做 UTM 解析/端口填充/argv 构建，输出后退出；不会创建 vars、探测端口或启动 QEMU。

  --vm <id>      已导入的 VM ID（--id 是别名）
  --utm <path>   .utm bundle 路径（只读解析，不导入、不写 UTM）
  --json         输出机器可读 JSON
  --data <dir>   状态目录（别名 --state-dir）
  --qemu-bin / --qemu-img / --utm-root 等同 serve

退出码: 0 成功; 1 参数/IO; 2 VM 不存在; 3 blocked/broken。
`)
}
