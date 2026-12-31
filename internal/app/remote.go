// remote.go drives VMware VMs that live on one remote Windows host over SSH.
// The channel is deliberately dependency-free: os/exec calls the system
// /usr/bin/ssh and /usr/bin/scp (no x/crypto), and every variable argument
// (action, vmx path) travels as a base64(JSON) payload to pre-seeded PowerShell
// scripts, so nothing user controlled is ever interpolated into a remote
// command line. The remote command line is always the fixed shape
//
//	powershell -NoProfile -ExecutionPolicy Bypass -File <script> -Arg <base64>
package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qemu"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

//go:embed remote_scripts/qm_vm_probe.ps1
//go:embed remote_scripts/qm_vm_op.ps1
var remoteScriptFS embed.FS

const (
	sshBinary = "/usr/bin/ssh"
	scpBinary = "/usr/bin/scp"

	// remoteProbeTimeout bounds probe-style SSH round trips (catalogue sync,
	// probe-one); remoteOpTimeout bounds vmrun power operations, which can take
	// a while for a hard stop of a busy guest.
	remoteProbeTimeout = 15 * time.Second
	remoteOpTimeout    = 90 * time.Second
	// remoteDialTimeout is the user-requested TCP reachability precheck.
	remoteDialTimeout = 3 * time.Second
)

// Default remote script locations on the Windows host. They are plain
// configuration (never user data), so their path shape is fixed.
const (
	defaultRemoteProbePath = `C:/Users/example/qm_vm_probe.ps1`
	defaultRemoteOpPath    = `C:/Users/example/qm_vm_op.ps1`
)

// RemoteConfig is the single remote host configuration. It persists in
// StateDir/remotes.json; the first version supports exactly one host.
type RemoteConfig struct {
	Host      string `json:"host"`
	Port      int    `json:"port,omitempty"` // SSH port; 0 means the default 22
	User      string `json:"user"`
	ProbePath string `json:"probe_path,omitempty"` // remote probe script path
	OpPath    string `json:"op_path,omitempty"`    // remote op script path
}

// RemoteConfigRequest is the PUT /api/remotes body.
type RemoteConfigRequest struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	User string `json:"user"`
}

// RemotePublicKey is one existing local SSH public key offered to the user for
// copy-pasting onto the Windows host. Only *.pub files are ever read.
type RemotePublicKey struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// RemoteScriptInfo describes one embedded helper script the manager uploads to
// the Windows host automatically during sync.
type RemoteScriptInfo struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Purpose string `json:"purpose"`
}

// RemoteSetupInfo is the GET /api/remotes/setup-info payload: local public
// key candidates, downloadable scripts and the Windows preparation steps.
type RemoteSetupInfo struct {
	PublicKeys []RemotePublicKey  `json:"public_keys"`
	Scripts    []RemoteScriptInfo `json:"scripts"`
	Steps      []string           `json:"steps"`
}

// RemoteSetupInfo reports everything the UI needs to explain and prepare the
// Windows remote host. It never touches SSH and never reads private keys.
func (s *Service) RemoteSetupInfo() RemoteSetupInfo {
	info := RemoteSetupInfo{
		PublicKeys: []RemotePublicKey{},
		Scripts: []RemoteScriptInfo{
			{
				Name:    "qm_vm_probe.ps1",
				URL:     "/api/remotes/scripts/qm_vm_probe.ps1",
				Purpose: "只读探测远程 Windows 主机上的 VMware 虚拟机列表与运行状态",
			},
			{
				Name:    "qm_vm_op.ps1",
				URL:     "/api/remotes/scripts/qm_vm_op.ps1",
				Purpose: "调用 vmrun 对远程虚拟机执行启动、停止、挂起等电源操作",
			},
		},
		Steps: []string{
			"在 Windows 主机上启用 OpenSSH 服务器，并在防火墙放行 SSH 端口（默认 22）",
			`把本机公钥加入 Windows：管理员账户写入 C:\ProgramData\ssh\administrators_authorized_keys；普通用户写入 C:\Users\<用户名>\.ssh\authorized_keys`,
			"确认 Windows 主机已安装 VMware Workstation，且命令行工具 vmrun 可用",
			"两个脚本无需手动安装：同步时会自动上传到 Windows 用户目录",
			"同步只读取远程虚拟机列表与运行状态，不会复制或修改虚拟机磁盘",
		},
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, name := range []string{"id_ed25519.pub", "id_ecdsa.pub", "id_rsa.pub"} {
			path := filepath.Join(home, ".ssh", name)
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			content := strings.TrimSpace(string(data))
			if content == "" {
				continue
			}
			info.PublicKeys = append(info.PublicKeys, RemotePublicKey{Path: path, Content: content})
		}
	}
	if len(info.PublicKeys) == 0 {
		info.Steps = append([]string{
			"未在本机找到 SSH 公钥：请先在本机终端执行 ssh-keygen -t ed25519 生成密钥，再刷新本页",
		}, info.Steps...)
	}
	return info
}

// RemoteScript returns the raw bytes of one embedded helper script. Only the
// two known script names are allowed; anything else (including path traversal)
// is reported as not found.
func (s *Service) RemoteScript(name string) ([]byte, bool) {
	switch name {
	case "qm_vm_probe.ps1", "qm_vm_op.ps1":
	default:
		return nil, false
	}
	data, err := remoteScriptFS.ReadFile("remote_scripts/" + name)
	if err != nil {
		return nil, false
	}
	return data, true
}

// RemoteSyncResult reports the outcome of one catalogue sync. Skipped counts
// probe entries dropped by the per-entry sanity checks; a bad entry never
// aborts the whole batch.
type RemoteSyncResult struct {
	Total    int `json:"total"`
	Imported int `json:"imported"`
	Updated  int `json:"updated"`
	Skipped  int `json:"skipped"`
}

// SSHPort applies the documented 22 default.
func (c RemoteConfig) SSHPort() int {
	if c.Port <= 0 {
		return 22
	}
	return c.Port
}

// withDefaults fills empty script paths. Port stays 0 so the 22 default is
// applied at use time (SSHPort), keeping the stored file minimal.
func (c RemoteConfig) withDefaults() RemoteConfig {
	if c.ProbePath == "" {
		c.ProbePath = defaultRemoteProbePath
	}
	if c.OpPath == "" {
		c.OpPath = defaultRemoteOpPath
	}
	return c
}

// remoteOpRequest is the base64(JSON) payload for qm_vm_op.ps1.
type remoteOpRequest struct {
	Action string `json:"action"`
	VMX    string `json:"vmx"`
}

// remoteOpResult mirrors the op script's JSON output. Running is only set by
// the probe-one action.
type remoteOpResult struct {
	OK      bool   `json:"ok"`
	Error   string `json:"error"`
	Running bool   `json:"running,omitempty"`
}

// remoteProbeVM mirrors one entry of qm_vm_probe.ps1's JSON array.
type remoteProbeVM struct {
	DisplayName string `json:"displayName"`
	GuestOS     string `json:"guestOS"`
	MemMB       int    `json:"memMB"`
	CPUs        int    `json:"cpus"`
	VMXPath     string `json:"vmxPath"`
	Running     bool   `json:"running"`
	VNCEnabled  bool   `json:"vncEnabled"`
	VNCPort     int    `json:"vncPort"`
	DiskCount   int    `json:"diskCount"`
	TotalMB     int    `json:"totalMB"`
	// Disk usage measured by the probe (see qm_vm_probe.ps1).
	DiskUsedBytes  int64 `json:"diskUsedBytes"`
	DiskTotalBytes int64 `json:"diskTotalBytes"`
}

// remoteProbeState is the most recent catalogue probe outcome for one host.
// A failed probe keeps the stored VM fields untouched; remoteView reads this
// state to surface a "state may be stale" warning.
type remoteProbeState struct {
	ok      bool
	errText string
	at      time.Time
}

// RemoteManager owns the SSH channel to the remote VMware host: config
// persistence, script upload, probing and power operations. All remote
// operations for one host serialise behind a per-host mutex, so concurrent
// start/stop calls can never interleave vmrun runs.
type RemoteManager struct {
	stateDir string
	log      *slog.Logger

	mu     sync.Mutex
	hostMu map[string]*sync.Mutex

	// probeMu guards probeStates (last probe outcome per host) and uploaded
	// (host+script paths whose scripts this process has already scp'd).
	probeMu     sync.Mutex
	probeStates map[string]remoteProbeState
	uploaded    map[string]bool

	// Test seams. newRemoteManager installs the real implementations. runSSH
	// returns stdout and stderr separately so JSON parsing never sees ssh's
	// diagnostics (they travel in the error path instead).
	dialTCP func(network, addr string, timeout time.Duration) error
	runSSH  func(ctx context.Context, cfg RemoteConfig, remoteCmd string, timeout time.Duration) ([]byte, []byte, error)
	runSCP  func(ctx context.Context, cfg RemoteConfig, localPath, remotePath string) error
}

// newRemoteManager builds the manager with the real dialer/exec seams.
func newRemoteManager(cfg config.Config, log *slog.Logger) *RemoteManager {
	if log == nil {
		log = slog.Default()
	}
	return &RemoteManager{
		stateDir: cfg.StateDir,
		log:      log,
		dialTCP:  dialTCPTimeout,
		runSSH:   runSSHCommand,
		runSCP:   runSCPCommand,
	}
}

func (m *RemoteManager) configPath() string {
	return filepath.Join(m.stateDir, "remotes.json")
}

// Config returns the persisted remote host configuration with defaults applied.
// A missing or unreadable file yields the empty default (host unset), which
// callers treat as "no remote host configured".
func (m *RemoteManager) Config() RemoteConfig {
	data, err := os.ReadFile(m.configPath())
	if err != nil {
		return RemoteConfig{}.withDefaults()
	}
	var cfg RemoteConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		m.log.Warn("remotes.json unreadable, using defaults", "err", err)
		return RemoteConfig{}.withDefaults()
	}
	return cfg.withDefaults()
}

// SetConfig validates and persists the remote host configuration.
func (m *RemoteManager) SetConfig(cfg RemoteConfig) (RemoteConfig, error) {
	cfg.Host = strings.TrimSpace(cfg.Host)
	cfg.User = strings.TrimSpace(cfg.User)
	if cfg.Host == "" {
		return RemoteConfig{}, qmerr.New("invalid_argument", 400, "远程主机地址不能为空").
			WithDetail("field", "host")
	}
	if strings.Contains(cfg.Host, ":") {
		return RemoteConfig{}, qmerr.New("invalid_argument", 400,
			"远程主机地址不能包含冒号（scp 以冒号切分目标串，主机地址请勿携带端口）").
			WithDetail("field", "host")
	}
	if strings.ContainsAny(cfg.Host, " \t\"'") {
		return RemoteConfig{}, qmerr.New("invalid_argument", 400, "远程主机地址不能包含空白或引号").
			WithDetail("field", "host")
	}
	if cfg.User == "" {
		return RemoteConfig{}, qmerr.New("invalid_argument", 400, "远程主机登录用户不能为空").
			WithDetail("field", "user")
	}
	if cfg.Port < 0 || cfg.Port > 65535 {
		return RemoteConfig{}, qmerr.New("invalid_argument", 400, "SSH 端口必须在 0-65535（0 表示默认 22）").
			WithDetail("field", "port")
	}
	cfg = cfg.withDefaults()
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return RemoteConfig{}, qmerr.Wrap("internal", 500, "序列化远程主机配置失败", err)
	}
	if err := os.WriteFile(m.configPath(), data, 0o600); err != nil {
		return RemoteConfig{}, qmerr.Wrap("internal", 500, "保存远程主机配置失败", err)
	}
	return cfg, nil
}

// lockHost serialises every remote operation against one host so concurrent
// start/stop/probe calls cannot interleave on the SSH channel or vmrun.
func (m *RemoteManager) lockHost(host string) func() {
	m.mu.Lock()
	if m.hostMu == nil {
		m.hostMu = make(map[string]*sync.Mutex)
	}
	hm, ok := m.hostMu[host]
	if !ok {
		hm = &sync.Mutex{}
		m.hostMu[host] = hm
	}
	m.mu.Unlock()
	hm.Lock()
	return hm.Unlock
}

// remoteHostKey normalises a host string for the probe/upload maps.
func remoteHostKey(host string) string {
	return strings.ToLower(strings.TrimSpace(host))
}

// remoteScriptKey identifies one (host, script path) pair for the uploaded set.
func remoteScriptKey(cfg RemoteConfig) string {
	return remoteHostKey(cfg.Host) + "|" + cfg.ProbePath + "|" + cfg.OpPath
}

// recordProbe stores the latest catalogue probe outcome for host. A nil error
// clears any previous failure; a non-nil error keeps the summary for warnings.
func (m *RemoteManager) recordProbe(host string, err error) {
	key := remoteHostKey(host)
	if key == "" {
		return
	}
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	if m.probeStates == nil {
		m.probeStates = make(map[string]remoteProbeState)
	}
	if err == nil {
		m.probeStates[key] = remoteProbeState{ok: true, at: time.Now()}
		return
	}
	m.probeStates[key] = remoteProbeState{ok: false, errText: summarizeRemoteError(err), at: time.Now()}
}

// clearProbeState drops the recorded probe outcome for host, so a config
// change cannot leave stale failure warnings behind.
func (m *RemoteManager) clearProbeState(host string) {
	key := remoteHostKey(host)
	if key == "" {
		return
	}
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	delete(m.probeStates, key)
}

// probeFailure reports the last probe failure summary for host, if the most
// recent probe failed.
func (m *RemoteManager) probeFailure(host string) (string, bool) {
	key := remoteHostKey(host)
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	st, ok := m.probeStates[key]
	if !ok || st.ok {
		return "", false
	}
	return st.errText, true
}

// summarizeRemoteError keeps a short Chinese (humanized) error summary for the
// "state may be stale" warning, capped at 120 runes.
func summarizeRemoteError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(errorMessage(err))
	if msg == "" {
		msg = strings.TrimSpace(err.Error())
	}
	r := []rune(msg)
	if len(r) > 120 {
		return string(r[:119]) + "…"
	}
	return msg
}

func (m *RemoteManager) scriptsUploaded(cfg RemoteConfig) bool {
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	return m.uploaded[remoteScriptKey(cfg)]
}

func (m *RemoteManager) markScriptsUploaded(cfg RemoteConfig) {
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	if m.uploaded == nil {
		m.uploaded = make(map[string]bool)
	}
	m.uploaded[remoteScriptKey(cfg)] = true
}

// remoteScriptMissing recognises PowerShell's "script file not found" errors
// so the refresh path can re-upload the scripts once and retry.
func remoteScriptMissing(text string) bool {
	t := strings.ToLower(text)
	for _, sig := range []string{
		"does not exist",
		"cannot find",
		"no such file",
		"找不到",
		"无法找到",
	} {
		if strings.Contains(t, sig) {
			return true
		}
	}
	return false
}

// Precheck verifies TCP reachability of the remote SSH port before any power
// operation. Failure yields a readable Chinese error and no ssh process is
// spawned (the power operations call this first and abort on failure).
func (m *RemoteManager) Precheck(vm *store.VM) error {
	if vm.Remote == nil {
		return qmerr.New("invalid_argument", 400, "该虚拟机不是远程 VM")
	}
	addr := fmt.Sprintf("%s:%d", vm.Remote.Host, vm.Remote.SSHPort())
	if err := m.dialTCP("tcp", addr, remoteDialTimeout); err != nil {
		return qmerr.New("remote_unreachable", 502,
			fmt.Sprintf("无法连接远程主机 %s（SSH 端口 %d），操作已取消。请检查 Win 机器是否开机、网络是否可达、SSH 端口是否开放。",
				vm.Remote.Host, vm.Remote.SSHPort()))
	}
	return nil
}

// dialTCPTimeout is the real reachability probe: dial and immediately close.
func dialTCPTimeout(network, addr string, timeout time.Duration) error {
	conn, err := net.DialTimeout(network, addr, timeout)
	if err != nil {
		return err
	}
	return conn.Close()
}

// sshArgs renders the invariant ssh invocation. StrictHostKeyChecking uses
// accept-new so first contact is trusted automatically while later host key
// changes still fail loudly (mapped to a Chinese error by humanizeSSHError).
func sshArgs(cfg RemoteConfig, remoteCmd string) []string {
	return []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=5",
		"-o", "StrictHostKeyChecking=accept-new",
		"-p", strconv.Itoa(cfg.SSHPort()),
		cfg.User + "@" + cfg.Host,
		remoteCmd,
	}
}

// runSSHCommand is the real SSH exec. stdout and stderr are buffered
// separately: stdout carries the scripts' JSON payload, stderr only ever feeds
// error messages. Output is UTF-8 (the scripts set [Console]::OutputEncoding);
// failures map to readable Chinese errors.
func runSSHCommand(ctx context.Context, cfg RemoteConfig, remoteCmd string, timeout time.Duration) ([]byte, []byte, error) {
	if cfg.Host == "" || cfg.User == "" {
		return nil, nil, qmerr.New("invalid_argument", 400, "远程主机未配置，请先设置 host 与 user")
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, sshBinary, sshArgs(cfg, remoteCmd)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		if cctx.Err() == context.DeadlineExceeded {
			return nil, nil, qmerr.New("remote_timeout", 504,
				fmt.Sprintf("远程操作超时（超过 %s），请检查 Win 机器负载与网络", timeout))
		}
		if cctx.Err() == context.Canceled {
			return nil, nil, qmerr.Wrap("internal", 500, "请求已取消", err)
		}
		return nil, nil, humanizeSSHError(stderr.String(), err)
	}
	return stdout.Bytes(), stderr.Bytes(), nil
}

// stderrTail returns the last non-empty stderr line for error context. It is
// diagnostics only and never becomes part of a parsed payload.
func stderrTail(stderr []byte) string {
	lines := strings.Split(strings.TrimSpace(string(stderr)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(lines[i]); s != "" {
			return s
		}
	}
	return "（stderr 无输出）"
}

// runSCPCommand uploads one local file to the remote path. The scp port flag
// is -P (capital), unlike ssh's -p.
func runSCPCommand(ctx context.Context, cfg RemoteConfig, localPath, remotePath string) error {
	if cfg.Host == "" || cfg.User == "" {
		return qmerr.New("invalid_argument", 400, "远程主机未配置，请先设置 host 与 user")
	}
	cctx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
	defer cancel()
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=5",
		"-o", "StrictHostKeyChecking=accept-new",
		"-P", strconv.Itoa(cfg.SSHPort()),
		localPath,
		cfg.User + "@" + cfg.Host + ":" + remotePath,
	}
	cmd := exec.CommandContext(cctx, scpBinary, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if cctx.Err() == context.DeadlineExceeded {
			return qmerr.New("remote_timeout", 504, "远程操作超时：脚本上传未完成")
		}
		return humanizeSSHError(string(out), err)
	}
	return nil
}

// humanizeSSHError maps common OpenSSH failure signatures to readable Chinese
// errors. The signatures come from OpenSSH's fixed output strings; anything
// else falls through to the raw stderr so nothing is swallowed.
func humanizeSSHError(out string, err error) error {
	o := strings.ToLower(out)
	switch {
	case strings.Contains(o, "permission denied"):
		return qmerr.Wrap("remote_auth_failed", 502,
			"远程主机拒绝登录：公钥认证失败。请确认本机私钥已加入 Win 机器的 authorized_keys（公钥免密）", err)
	case strings.Contains(o, "remote host identification has changed"),
		strings.Contains(o, "host key verification failed"):
		return qmerr.Wrap("remote_host_key", 502,
			"远程主机密钥已变更，需在 Win 机器上重新信任主机：删除本机 ~/.ssh/known_hosts 中该主机的旧条目后重试", err)
	case strings.Contains(o, "could not resolve hostname"):
		return qmerr.Wrap("remote_unreachable", 502,
			"无法解析远程主机名，请检查配置的主机地址是否正确", err)
	case strings.Contains(o, "connection refused"),
		strings.Contains(o, "connection timed out"),
		strings.Contains(o, "operation timed out"),
		strings.Contains(o, "timed out"):
		return qmerr.Wrap("remote_unreachable", 502,
			"无法连接远程主机：请检查 Win 机器是否开机、网络是否可达、SSH 端口是否开放", err)
	default:
		detail := strings.TrimSpace(err.Error())
		if o != "" {
			detail = strings.TrimSpace(out)
		}
		return qmerr.Wrap("remote_ssh_failed", 502, "远程 SSH 通道失败："+detail, err)
	}
}

// remotePSCommand renders the invariant remote command line. Everything
// variable (action, vmx path) only ever travels inside the base64 argument;
// the script path is plain configuration, quoted for cmd.exe.
func remotePSCommand(scriptPath, argB64 string) string {
	cmd := "powershell -NoProfile -ExecutionPolicy Bypass -File \"" + scriptPath + "\""
	if argB64 != "" {
		cmd += " -Arg " + argB64
	}
	return cmd
}

// remoteMkdirCmd renders the fixed mkdir command for a script's directory.
// The path is configuration, never user data, so the fixed single-quoted form
// is safe (double quotes guard the pipe from cmd.exe).
func remoteMkdirCmd(scriptPath string) string {
	dir := scriptPath
	if i := strings.LastIndexByte(scriptPath, '/'); i > 0 {
		dir = scriptPath[:i]
	}
	return "powershell -NoProfile -Command \"New-Item -ItemType Directory -Force -Path '" + dir + "' | Out-Null\""
}

// writeEmbeddedScript copies one embedded script into dir and returns its
// local path for scp. The embedded bytes keep the UTF-8 BOM PowerShell needs.
func writeEmbeddedScript(dir, name string) (string, error) {
	data, err := remoteScriptFS.ReadFile("remote_scripts/" + name)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	return path, os.WriteFile(path, data, 0o600)
}

// uploadScripts overwrites both PowerShell scripts on the remote host. The
// scripts are small, so every sync/operation re-uploads them instead of
// diffing hashes (simple and always consistent). The remote directory is
// ensured first with the fixed mkdir command.
func (m *RemoteManager) uploadScripts(ctx context.Context, cfg RemoteConfig) error {
	dir, err := os.MkdirTemp("", "qm-remote-")
	if err != nil {
		return qmerr.Wrap("internal", 500, "创建脚本临时目录失败", err)
	}
	defer os.RemoveAll(dir)
	probePath, err := writeEmbeddedScript(dir, "qm_vm_probe.ps1")
	if err != nil {
		return qmerr.Wrap("internal", 500, "落盘清单探针脚本失败", err)
	}
	opPath, err := writeEmbeddedScript(dir, "qm_vm_op.ps1")
	if err != nil {
		return qmerr.Wrap("internal", 500, "落盘操作脚本失败", err)
	}

	seen := map[string]bool{}
	for _, script := range []string{cfg.ProbePath, cfg.OpPath} {
		if seen[script] {
			continue
		}
		seen[script] = true
		if _, _, err := m.runSSH(ctx, cfg, remoteMkdirCmd(script), remoteProbeTimeout); err != nil {
			return err
		}
	}
	if err := m.runSCP(ctx, cfg, probePath, cfg.ProbePath); err != nil {
		return err
	}
	return m.runSCP(ctx, cfg, opPath, cfg.OpPath)
}

// configFor merges the per-VM remote endpoint with the persisted script paths.
func (m *RemoteManager) configFor(vm *store.VM) RemoteConfig {
	if vm.Remote == nil {
		return m.Config()
	}
	stored := m.Config()
	cfg := RemoteConfig{
		Host:      vm.Remote.Host,
		Port:      vm.Remote.SSHPort(),
		User:      vm.Remote.User,
		ProbePath: stored.ProbePath,
		OpPath:    stored.OpPath,
	}
	if cfg.Host == "" {
		cfg.Host = stored.Host
	}
	if cfg.User == "" {
		cfg.User = stored.User
	}
	return cfg.withDefaults()
}

// runOp uploads the scripts, then runs one op-script action with the base64
// payload. The host mutex serialises it against all other remote operations.
func (m *RemoteManager) runOp(ctx context.Context, vm *store.VM, action string, timeout time.Duration) (remoteOpResult, error) {
	if vm.Remote == nil {
		return remoteOpResult{}, qmerr.New("invalid_argument", 400, "该虚拟机不是远程 VM")
	}
	cfg := m.configFor(vm)
	unlock := m.lockHost(cfg.Host)
	defer unlock()
	if err := m.uploadScripts(ctx, cfg); err != nil {
		return remoteOpResult{}, err
	}
	payload, err := json.Marshal(remoteOpRequest{Action: action, VMX: vm.Remote.VMXPath})
	if err != nil {
		return remoteOpResult{}, qmerr.Wrap("internal", 500, "构造远程操作参数失败", err)
	}
	out, stderr, err := m.runSSH(ctx, cfg, remotePSCommand(cfg.OpPath, base64.StdEncoding.EncodeToString(payload)), timeout)
	if err != nil {
		return remoteOpResult{}, err
	}
	var res remoteOpResult
	if err := json.Unmarshal(out, &res); err != nil {
		return remoteOpResult{}, qmerr.Wrap("remote_op_failed", 502,
			"远程脚本返回无法解析："+stderrTail(stderr), err)
	}
	return res, nil
}

// PowerOp runs one vmrun power action for a remote VM.
func (m *RemoteManager) PowerOp(ctx context.Context, vm *store.VM, action string) error {
	res, err := m.runOp(ctx, vm, action, remoteOpTimeout)
	if err != nil {
		return err
	}
	if !res.OK {
		msg := res.Error
		if msg == "" {
			msg = "未知错误"
		}
		return qmerr.New("remote_op_failed", 502, "远程操作失败："+msg).WithDetail("action", action)
	}
	return nil
}

// ProbeOne reports the measured running state of one remote VM via the op
// script's probe-one action (lock-directory check, no vmrun text parsing).
func (m *RemoteManager) ProbeOne(ctx context.Context, vm *store.VM) (bool, error) {
	res, err := m.runOp(ctx, vm, "probe-one", remoteProbeTimeout)
	if err != nil {
		return false, err
	}
	if !res.OK {
		msg := res.Error
		if msg == "" {
			msg = "未知错误"
		}
		return false, qmerr.New("remote_op_failed", 502, "远程状态探测失败："+msg)
	}
	return res.Running, nil
}

// RemoteConfig exposes the persisted remote host configuration.
func (s *Service) RemoteConfig() RemoteConfig {
	return s.remote.Config()
}

// RemoteSetConfig validates and persists the remote host configuration. On
// success the old host's probe state and the refresh throttle cache are
// dropped so the new configuration takes effect on the next refresh.
func (s *Service) RemoteSetConfig(req RemoteConfigRequest) (RemoteConfig, error) {
	oldHost := s.remote.Config().Host
	cfg, err := s.remote.SetConfig(RemoteConfig{
		Host: req.Host,
		Port: req.Port,
		User: req.User,
	})
	if err != nil {
		return RemoteConfig{}, err
	}
	s.remote.clearProbeState(oldHost)
	s.remote.clearProbeState(cfg.Host)
	s.remoteRefreshMu.Lock()
	s.lastRemoteRefresh = time.Time{}
	s.lastRemoteRefreshRes = RemoteSyncResult{}
	s.lastRemoteRefreshErr = nil
	s.remoteRefreshMu.Unlock()
	return cfg, nil
}

// remoteVMID derives the stable catalogue ID from the vmx path: "RM-" plus the
// first 12 uppercase hex chars of the SHA-256 over the UTF-8 path bytes. The
// ID is idempotent across syncs and stable as long as the vmx path stands.
func remoteVMID(vmxPath string) string {
	sum := sha256.Sum256([]byte(vmxPath))
	return "RM-" + strings.ToUpper(hex.EncodeToString(sum[:6]))
}

// SyncRemote probes the remote catalogue and upserts one local record per
// remote VM. Records whose remote VM has vanished from the probe list are kept
// untouched (the local catalogue never deletes remote entries on its own).
// It always re-uploads both PowerShell scripts (the manual sync button).
func (s *Service) SyncRemote(ctx context.Context) (RemoteSyncResult, error) {
	return s.syncRemote(ctx, true)
}

// RefreshRemote is the lightweight refresh used by the background ticker and
// the page-open endpoint: scripts are uploaded only once per process (and
// re-uploaded if the probe reports them missing), and repeat calls within the
// throttle window return the previous outcome without touching SSH.
func (s *Service) RefreshRemote(ctx context.Context) (RemoteSyncResult, error) {
	s.remoteRefreshMu.Lock()
	defer s.remoteRefreshMu.Unlock()
	if !s.lastRemoteRefresh.IsZero() && s.refreshThrottle > 0 &&
		time.Since(s.lastRemoteRefresh) < s.refreshThrottle {
		return s.lastRemoteRefreshRes, s.lastRemoteRefreshErr
	}
	res, err := s.syncRemote(ctx, false)
	// 被取消的请求不占用节流窗口：否则用户刚取消就会拿到过期错误。
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil) {
		return res, err
	}
	s.lastRemoteRefresh = time.Now()
	s.lastRemoteRefreshRes = res
	s.lastRemoteRefreshErr = err
	return res, err
}

// probeCatalog runs the remote catalogue probe, optionally uploading the
// scripts first. Callers must hold the per-host lock. A missing-script error
// triggers one re-upload and retry.
func (m *RemoteManager) probeCatalog(ctx context.Context, cfg RemoteConfig, forceUpload bool) ([]remoteProbeVM, error) {
	if forceUpload || !m.scriptsUploaded(cfg) {
		if err := m.uploadScripts(ctx, cfg); err != nil {
			return nil, err
		}
		m.markScriptsUploaded(cfg)
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		out, stderr, err := m.runSSH(ctx, cfg, remotePSCommand(cfg.ProbePath, ""), remoteProbeTimeout)
		if err == nil {
			var probe []remoteProbeVM
			if jerr := json.Unmarshal(out, &probe); jerr != nil {
				lastErr = qmerr.Wrap("remote_probe_failed", 502,
					"远程清单解析失败："+stderrTail(stderr), jerr)
				if attempt == 0 && remoteScriptMissing(string(stderr)) {
					if uerr := m.uploadScripts(ctx, cfg); uerr != nil {
						return nil, uerr
					}
					m.markScriptsUploaded(cfg)
					continue
				}
				return nil, lastErr
			}
			return probe, nil
		}
		lastErr = err
		if attempt == 0 && remoteScriptMissing(err.Error()) {
			if uerr := m.uploadScripts(ctx, cfg); uerr != nil {
				return nil, uerr
			}
			m.markScriptsUploaded(cfg)
			continue
		}
		return nil, err
	}
	return nil, lastErr
}

// syncRemote is the shared core of SyncRemote (forceUpload=true) and
// RefreshRemote (forceUpload=false): probe, then upsert every valid entry.
func (s *Service) syncRemote(ctx context.Context, forceUpload bool) (RemoteSyncResult, error) {
	cfg := s.remote.Config()
	if strings.TrimSpace(cfg.Host) == "" {
		return RemoteSyncResult{}, qmerr.New("invalid_argument", 400,
			"尚未配置远程主机，请先设置 host/port/user")
	}
	unlock := s.remote.lockHost(cfg.Host)
	defer unlock()
	probe, err := s.remote.probeCatalog(ctx, cfg, forceUpload)
	if err != nil {
		if ctx.Err() == nil {
			s.remote.recordProbe(cfg.Host, err)
		}
		return RemoteSyncResult{}, err
	}
	if ctx.Err() != nil {
		return RemoteSyncResult{}, qmerr.Wrap("internal", 500, "请求已取消", ctx.Err())
	}
	s.remote.recordProbe(cfg.Host, nil)

	now := time.Now().UTC().Format(time.RFC3339)
	res := RemoteSyncResult{Total: len(probe)}
	for i := range probe {
		p := probe[i]
		if strings.TrimSpace(p.VMXPath) == "" {
			res.Skipped++
			continue
		}
		vm, err := remoteVMFromProbe(cfg, p, now)
		if err != nil {
			// 单条非法（如 displayName 清洗后为空）只跳过这一条，不中断整批。
			res.Skipped++
			s.log.Warn("remote sync skipped entry", "vmx", p.VMXPath, "err", err)
			continue
		}
		if current, ok := s.store.Get(vm.ID); ok {
			// 远端改名后可能撞上本机其他 VM 的名字，与 Create 路径一致重跑
			// 唯一化；排除记录自己的旧名字，避免每次同步都往后缀爬升。唯一
			// 名必须在 Update 之外算好：Update 持写锁，闭包里不能再走
			// store.List（RWMutex 不可重入，实测会死锁）。
			newName := vm.Name
			if current.Name != vm.Name {
				newName = s.uniqueNameExcept(vm.Name, current.Name)
			}
			_, err = s.store.Update(vm.ID, func(u *store.VM) error {
				u.Name = newName
				u.MemoryMB = vm.MemoryMB
				u.CPUs = vm.CPUs
				u.Remote = vm.Remote
				u.Display.VNCPort = vm.Display.VNCPort
				// u.Group is deliberately left untouched: group is user-owned
				// metadata and a remote re-sync must never wipe it.
				return nil
			})
			if err != nil {
				return RemoteSyncResult{}, err
			}
			res.Updated++
			continue
		}
		vm.Name = s.uniqueName(vm.Name)
		if err := s.store.Create(vm); err != nil {
			return RemoteSyncResult{}, err
		}
		res.Imported++
	}
	s.log.Info("remote sync done", "host", cfg.Host,
		"total", res.Total, "imported", res.Imported, "updated", res.Updated,
		"skipped", res.Skipped)
	return res, nil
}

// remoteVMFromProbe maps one probe entry to a catalogue record. Accel/Firmware/
// Input are placeholder values that only satisfy the shared record validation;
// a remote VM never builds a local QEMU argv, so they carry no runtime meaning.
// memMB/cpus fall back to the validation minimums when the vmx omits them.
func remoteVMFromProbe(cfg RemoteConfig, p remoteProbeVM, now string) (*store.VM, error) {
	memMB := p.MemMB
	if memMB < 512 {
		memMB = 512
	}
	if memMB > 65536 {
		memMB = 65536
	}
	cpus := p.CPUs
	if cpus < 1 {
		cpus = 1
	}
	// displayName must satisfy the shared record name invariant (trimmed,
	// <=64 bytes). Trim, then rune-safe truncate to <=60 bytes so no partial
	// UTF-8 sequence survives; an entry that stays empty afterwards is the
	// caller's skip signal, not a name fallback.
	name := strings.TrimSpace(p.DisplayName)
	if len(name) > 64 {
		for len(name) > 60 {
			r := []rune(name)
			name = string(r[:len(r)-1])
		}
	}
	if name == "" {
		return nil, qmerr.New("invalid_argument", 400,
			fmt.Sprintf("远程 VM %s 的 displayName 清洗后为空", p.VMXPath)).
			WithDetail("field", "display_name")
	}
	vncPort := 0
	if p.VNCEnabled && p.VNCPort >= 1024 && p.VNCPort <= 65535 {
		vncPort = p.VNCPort
	}
	return &store.VM{
		ID:       remoteVMID(p.VMXPath),
		Name:     name,
		Source:   store.SourceVMwareRemote,
		MemoryMB: memMB,
		CPUs:     cpus,
		Accel:    "whpx",
		Firmware: store.FirmwareUEFI,
		Input:    store.InputNone,
		Display:  store.Display{VNCPort: vncPort},
		Remote: &store.RemoteInfo{
			Host:           cfg.Host,
			Port:           cfg.SSHPort(),
			User:           cfg.User,
			VMXPath:        p.VMXPath,
			DisplayName:    p.DisplayName,
			GuestOS:        p.GuestOS,
			VNCPort:        p.VNCPort,
			VNCEnabled:     p.VNCEnabled,
			LastRunning:    p.Running,
			LastSyncAt:     now,
			DiskUsedBytes:  p.DiskUsedBytes,
			DiskTotalBytes: p.DiskTotalBytes,
			DiskCount:      p.DiskCount,
		},
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}, nil
}

// noteRemoteState persists the measured running flag so list views stay honest
// until the next sync. A persist failure is logged, not fatal: the operation
// itself already succeeded on the remote host.
func (s *Service) noteRemoteState(vm *store.VM, running bool) {
	_, err := s.store.Update(vm.ID, func(u *store.VM) error {
		if u.Remote == nil {
			// 本地记录误入此路径时显式报错，而不是解引用 panic。
			return qmerr.New("invalid_argument", 400, "该虚拟机不是远程 VM，无法记录远程运行状态")
		}
		u.Remote.LastRunning = running
		u.Remote.LastSyncAt = time.Now().UTC().Format(time.RFC3339)
		return nil
	})
	if err != nil {
		s.log.Warn("remote state persist failed", "vm", vm.ID, "err", err)
	}
}

// startRemote is the remote branch of Start: precheck, locked vmrun start,
// persist the measured running flag.
func (s *Service) startRemote(ctx context.Context, vm *store.VM) (VMView, error) {
	if err := s.remote.Precheck(vm); err != nil {
		return VMView{}, err
	}
	if err := s.remote.PowerOp(ctx, vm, "start"); err != nil {
		return VMView{}, err
	}
	s.noteRemoteState(vm, true)
	s.log.Info("remote vm start", "vm", vm.ID, "host", vm.Remote.Host)
	return s.view(vm, qemu.RuntimeView{}), nil
}

// stopRemote is the remote branch of Stop; force maps to vmrun stop hard.
func (s *Service) stopRemote(ctx context.Context, vm *store.VM, force bool) (VMView, error) {
	action := "stop-soft"
	if force {
		action = "stop-hard"
	}
	if err := s.remote.Precheck(vm); err != nil {
		return VMView{}, err
	}
	if err := s.remote.PowerOp(ctx, vm, action); err != nil {
		return VMView{}, err
	}
	s.noteRemoteState(vm, false)
	s.log.Info("remote vm stop", "vm", vm.ID, "host", vm.Remote.Host, "force", force)
	return s.view(vm, qemu.RuntimeView{}), nil
}

// restartRemote is the remote branch of Restart, mapped to vmrun reset soft.
func (s *Service) restartRemote(ctx context.Context, vm *store.VM) (VMView, error) {
	if err := s.remote.Precheck(vm); err != nil {
		return VMView{}, err
	}
	if err := s.remote.PowerOp(ctx, vm, "reset-soft"); err != nil {
		return VMView{}, err
	}
	s.noteRemoteState(vm, true)
	s.log.Info("remote vm restart", "vm", vm.ID, "host", vm.Remote.Host)
	return s.view(vm, qemu.RuntimeView{}), nil
}

// RunState refreshes one remote VM's measured running state via the op
// script's probe-one action and persists it. Local VMs delegate to Get.
func (s *Service) RunState(ctx context.Context, id string) (VMView, error) {
	vm, err := s.get(id)
	if err != nil {
		return VMView{}, err
	}
	if vm.Remote == nil {
		return s.Get(ctx, id)
	}
	running, err := s.remote.ProbeOne(ctx, vm)
	if err != nil {
		return VMView{}, err
	}
	s.noteRemoteState(vm, running)
	return s.view(vm, qemu.RuntimeView{}), nil
}

// RefreshRemoteState is the api.Backend seam the console gate uses: it
// re-probes one VM and returns only the fresh state string. Remote records
// run the probe-one round trip and persist the result; local records just
// re-read the cached view.
func (s *Service) RefreshRemoteState(id string) (string, error) {
	v, err := s.RunState(context.Background(), id)
	if err != nil {
		return "", err
	}
	return v.State, nil
}

// remoteView assembles the API view of a remote VM. There is no local QEMU
// process: state comes from the last measured running flag (sync or power op),
// PID/QMP/stats stay zero, and no local ports are assigned.
func (s *Service) remoteView(vm *store.VM) VMView {
	state := "stopped"
	if vm.Remote.LastRunning {
		state = "running"
	}
	warnings := []string{}
	// 只对当前配置主机展示探测失败警告：改配置后旧主机记录不应永久带警告。
	if remoteHostKey(vm.Remote.Host) == remoteHostKey(s.remote.Config().Host) {
		if msg, failed := s.remote.probeFailure(vm.Remote.Host); failed {
			warnings = append(warnings, "远程主机刷新失败，状态可能过期："+msg)
		}
	}
	out := VMView{
		ID:       vm.ID,
		Name:     vm.Name,
		Source:   vm.Source,
		State:    state,
		Remote:   vm.Remote,
		MemoryMB: vm.MemoryMB,
		CPUs:     vm.CPUs,
		Accel:    vm.Accel,
		Firmware: vm.Firmware,
		Input:    vm.Input,
		Audio:    vm.Audio,
		RNG:      vm.RNG,
		Balloon:  vm.Balloon,
		Display: DisplayView{
			VNCPort:  vm.Display.VNCPort,
			Hardware: vm.Display.Hardware,
			BindHost: vm.Remote.Host,
		},
		Disks:          []DiskView{},
		ExtraArgs:      []string{},
		Notes:          []string{},
		Group:          vm.Group,
		Warnings:       warnings,
		BlockedReasons: []string{},
		CreatedAt:      vm.CreatedAt,
		UpdatedAt:      vm.UpdatedAt,
	}
	return out
}
