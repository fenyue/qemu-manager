package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// fileConfig is the optional config.json next to the executable. Every field is
// optional; empty strings and nil slices keep the built-in default. Paths are
// resolved relative to the config file so a copied bundle stays self-contained.
type fileConfig struct {
	Listen          string   `json:"listen"`
	Addr            string   `json:"addr"`
	TLS             *bool    `json:"tls"`
	TLSCert         string   `json:"tls_cert"`
	TLSKey          string   `json:"tls_key"`
	TLSHosts        []string `json:"tls_hosts"`
	StateDir        string   `json:"state_dir"`
	VMsDir          string   `json:"vms_dir"`
	UTMRoot         string   `json:"utm_root"`
	QEMUBin         string   `json:"qemu_bin"`
	QEMUImg         string   `json:"qemu_img"`
	AutoInstallQEMU *bool    `json:"auto_install_qemu"`
	BridgeInterface string   `json:"bridge_if"`
	SocketVMNet     string   `json:"socket_vmnet_client"`
	SocketVMNetSock string   `json:"socket_vmnet_socket"`
	FirmwareCode    string   `json:"firmware_code"`
	FirmwareVars    string   `json:"firmware_vars"`
	VNCViewer       string   `json:"vnc_viewer"`
	Lsof            string   `json:"lsof"`
	Ps              string   `json:"ps"`
	Plutil          string   `json:"plutil"`
	ISODirs         []string `json:"iso_dirs"`
	DriversDir      string   `json:"drivers_dir"`
	LANIP           string   `json:"lan_ip"`
	StopGrace       string   `json:"stop_grace"`
	StartupTimeout  string   `json:"startup_timeout"`
	LogTailDefault  *int     `json:"log_tail_default"`
	LogTailMax      *int     `json:"log_tail_max"`
}

// configPathFromArgs finds --config without parsing the full flag set, so the
// file can be loaded before environment variables and flags are applied.
func configPathFromArgs(args []string) (string, bool, error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--config" || arg == "-config":
			if i+1 >= len(args) {
				return "", true, fmt.Errorf("--config 缺少路径")
			}
			return args[i+1], true, nil
		case strings.HasPrefix(arg, "--config=") || strings.HasPrefix(arg, "-config="):
			return strings.SplitN(arg, "=", 2)[1], true, nil
		}
	}
	return "", false, nil
}

// resolveConfigPath implements: explicit flag > QM_CONFIG > executable dir >
// state dir. Missing implicit files are not an error.
func resolveConfigPath(args []string, cfg Config) (string, bool, error) {
	path, explicit, err := configPathFromArgs(args)
	if err != nil {
		return "", true, err
	}
	if !explicit {
		path = strings.TrimSpace(os.Getenv("QM_CONFIG"))
		explicit = path != ""
	}
	if path != "" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", explicit, fmt.Errorf("config path %q: %w", path, err)
		}
		if !isRegular(abs) {
			return "", explicit, fmt.Errorf("配置文件不存在：%s", abs)
		}
		return abs, explicit, nil
	}
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "config.json")
		if isRegular(candidate) {
			return candidate, false, nil
		}
	}
	candidate := filepath.Join(cfg.StateDir, "config.json")
	if isRegular(candidate) {
		return candidate, false, nil
	}
	return "", false, nil
}

func readConfigFile(path string) (fileConfig, error) {
	var fc fileConfig
	data, err := os.ReadFile(path)
	if err != nil {
		return fc, fmt.Errorf("读取配置文件 %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &fc); err != nil {
		return fc, fmt.Errorf("解析配置文件 %s: %w", path, err)
	}
	base := filepath.Dir(path)
	for _, p := range []*string{
		&fc.TLSCert, &fc.TLSKey, &fc.StateDir, &fc.VMsDir, &fc.UTMRoot,
		&fc.QEMUBin, &fc.QEMUImg, &fc.FirmwareCode, &fc.FirmwareVars,
		&fc.VNCViewer, &fc.Lsof, &fc.Ps, &fc.Plutil, &fc.DriversDir,
	} {
		if *p == "" {
			continue
		}
		*p = expandTildePath(*p)
		if !filepath.IsAbs(*p) {
			*p = filepath.Join(base, *p)
		}
	}
	for i, dir := range fc.ISODirs {
		if dir == "" {
			continue
		}
		dir = expandTildePath(dir)
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(base, dir)
		}
		fc.ISODirs[i] = dir
	}
	return fc, nil
}

// expandTildePath expands "~" and "~/" before relative-path resolution.
// Without this, "~/VMs" in config.json becomes <configdir>/~/VMs, which never
// exists; the import dialog already accepts ~ and config must behave the same.
func expandTildePath(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, path[2:])
}

func applyFile(cfg *Config, fc fileConfig) error {
	switch {
	case fc.Listen != "" && fc.Addr != "":
		return fmt.Errorf("config.json 中 listen 与 addr 不能同时设置")
	case fc.Listen != "":
		cfg.ListenAddr = fc.Listen
	case fc.Addr != "":
		cfg.ListenAddr = fc.Addr
	}
	cfg.Addr = cfg.ListenAddr
	if fc.TLS != nil {
		cfg.TLS = *fc.TLS
	}
	setString(&cfg.TLSCert, fc.TLSCert)
	setString(&cfg.TLSKey, fc.TLSKey)
	if fc.TLSHosts != nil {
		cfg.TLSHosts = append([]string(nil), fc.TLSHosts...)
	}
	setString(&cfg.StateDir, fc.StateDir)
	setString(&cfg.VMsDir, fc.VMsDir)
	setString(&cfg.UTMRoot, fc.UTMRoot)
	if strings.TrimSpace(fc.QEMUBin) != "" {
		cfg.QEMUBinExplicit = true
	}
	if strings.TrimSpace(fc.QEMUImg) != "" {
		cfg.QEMUImgExplicit = true
	}
	setString(&cfg.QEMUBin, fc.QEMUBin)
	setString(&cfg.QEMUImg, fc.QEMUImg)
	if fc.AutoInstallQEMU != nil {
		cfg.AutoInstallQEMU = *fc.AutoInstallQEMU
	}
	setString(&cfg.BridgedInterface, fc.BridgeInterface)
	setString(&cfg.SocketVMNetClient, fc.SocketVMNet)
	setString(&cfg.SocketVMNetSocket, fc.SocketVMNetSock)
	setString(&cfg.FirmwareCode, fc.FirmwareCode)
	setString(&cfg.FirmwareVars, fc.FirmwareVars)
	setString(&cfg.VNCViewer, fc.VNCViewer)
	setString(&cfg.Lsof, fc.Lsof)
	setString(&cfg.Ps, fc.Ps)
	setString(&cfg.Plutil, fc.Plutil)
	setString(&cfg.DriversDir, fc.DriversDir)
	setString(&cfg.LANIP, fc.LANIP)
	if fc.ISODirs != nil {
		cfg.ISODirs = append([]string(nil), fc.ISODirs...)
	}
	if err := applyDuration(&cfg.StopGrace, fc.StopGrace, "stop_grace"); err != nil {
		return err
	}
	if err := applyDuration(&cfg.StartupTimeout, fc.StartupTimeout, "startup_timeout"); err != nil {
		return err
	}
	if fc.LogTailDefault != nil {
		cfg.LogTailDefault = *fc.LogTailDefault
	}
	if fc.LogTailMax != nil {
		cfg.LogTailMax = *fc.LogTailMax
	}
	return nil
}

func setString(dst *string, v string) {
	if strings.TrimSpace(v) != "" {
		*dst = v
	}
}

func applyDuration(dst *time.Duration, raw, name string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("config.json 的 %s 非法：%q", name, raw)
	}
	*dst = d
	return nil
}
