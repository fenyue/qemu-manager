package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"qemu-manager/internal/app"
	"qemu-manager/internal/auth"
	"qemu-manager/internal/qmerr"
)

const maxBodyBytes = 1 << 20

type listCounts struct {
	Total   int `json:"total"`
	Running int `json:"running"`
	Blocked int `json:"blocked"`
}

type listResponse struct {
	VMs    []app.VMView `json:"vms"`
	Counts listCounts   `json:"counts"`
	// LocalAccess tells the UI whether this request passed the loopback check;
	// only then does it render the delete button (which still needs the token).
	LocalAccess bool   `json:"local_access"`
	ServerTime  string `json:"server_time"`
}

type isosResponse struct {
	ISOs []app.ISO `json:"isos"`
}

// remotesResponse wraps the remote host configuration so clients can tell
// "unconfigured" (remote: null) apart from a configured object's fields.
type remotesResponse struct {
	Remote *app.RemoteConfig `json:"remote"`
}

type timeoutRequest struct {
	TimeoutS int `json:"timeout_s"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.backend.Health(r.Context()))
}

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	info, err := s.backend.System(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	vms, err := s.backend.List(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	if vms == nil {
		vms = []app.VMView{}
	}
	counts := listCounts{Total: len(vms)}
	for i := range vms {
		vm := &vms[i]
		if vm.State == "running" {
			counts.Running++
		}
		if vm.Blocked {
			counts.Blocked++
		}
		vm.Connections = s.listConnections(r.Context(), *vm)
	}
	writeJSON(w, http.StatusOK, listResponse{
		VMs:         vms,
		Counts:      counts,
		LocalAccess: s.isLoopbackRequest(r),
		ServerTime:  time.Now().Format(time.RFC3339),
	})
}

// listConnections splits one QMP snapshot into browser consoles and other VNC
// clients. A client is attributed to a web console when both its source address
// (clients[].host) and source port (clients[].service) match an endpoint this
// server dialled from; the rest are remote desktop clients. Both numbers come
// from the same snapshot, so no subtraction against a separately updated
// counter is needed. Only a running managed VM has a QMP channel; stopped VMs
// are known to have zero clients, while externally started ones stay unknown
// instead of pretending nobody is connected.
func (s *Server) listConnections(ctx context.Context, vm app.VMView) *app.ConnectionsInfo {
	info := &app.ConnectionsInfo{Known: true}
	switch vm.State {
	case "running":
		clients, known, err := s.backend.VNCClients(ctx, vm.ID)
		if err != nil || !known {
			// QMP cannot tell us who is connected; the browser consoles proxied
			// by this server are still known exactly.
			info.NoVNC = s.vncConnectionCount(vm.ID)
			info.Known = false
			return info
		}
		registered := s.vncConnectionEndpoints(vm.ID)
		for _, client := range clients {
			if port, err := strconv.Atoi(client.Service); err == nil {
				if _, ok := registered[newVNCEndpoint(client.Host, port)]; ok {
					info.NoVNC++
					continue
				}
			}
			info.VNC++
		}
	case "external":
		// No QMP channel: the total is unknowable, not zero. The manager's own
		// proxied browser consoles are still exact, so report that part instead
		// of throwing it away with the unknown remote-desktop count.
		info.NoVNC = s.vncConnectionCount(vm.ID)
		info.Known = false
	}
	return info
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req app.CreateRequest
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	vm, err := s.backend.Create(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, vm)
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	vm, err := s.backend.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vm)
}

func (s *Server) handlePatch(w http.ResponseWriter, r *http.Request) {
	var req app.PatchRequest
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	vm, err := s.backend.Patch(r.Context(), r.PathValue("id"), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vm)
}

func (s *Server) handleAddDisk(w http.ResponseWriter, r *http.Request) {
	var req app.AddDiskRequest
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	vm, err := s.backend.AddDisk(r.Context(), r.PathValue("id"), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vm)
}

func (s *Server) handleAddNetwork(w http.ResponseWriter, r *http.Request) {
	var req app.AddNetworkRequest
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	vm, err := s.backend.AddNetwork(r.Context(), r.PathValue("id"), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vm)
}

func (s *Server) handleRemoveNetwork(w http.ResponseWriter, r *http.Request) {
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 {
		writeError(w, qmerr.New("invalid_argument", 400, "网卡序号必须是非负整数").
			WithDetail("field", "index"))
		return
	}
	vm, err := s.backend.RemoveNetwork(r.Context(), r.PathValue("id"), index)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vm)
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.authorizeDelete(r); err != nil {
		writeError(w, err)
		return
	}
	deleteDisks, err := parseDeleteDisks(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.backend.Delete(r.Context(), r.PathValue("id"), deleteDisks); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// authorizeDelete is the delete gate: a delete needs both the loopback address
// rule and the host-only management token. The address rule alone is satisfiable
// by any local TCP forwarder (ssh -L, reverse proxy, port forward inside a VM),
// so it is never trusted on its own. Non-loopback callers are rejected before
// the token is compared and learn nothing about whether it was correct.
func (s *Server) authorizeDelete(r *http.Request) error {
	if !s.isLoopbackRequest(r) {
		return qmerr.New(qmerr.CodeDeleteForbidden, http.StatusForbidden, "只有本机可以删除虚拟机")
	}
	if !localTokenMatches(r.Header.Get(LocalTokenHeader), s.localToken) {
		return qmerr.New(qmerr.CodeDeleteForbidden, http.StatusForbidden, "本机管理口令不正确")
	}
	return nil
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	vm, err := s.backend.Start(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vm)
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	timeout, err := parseTimeout(w, r)
	if err != nil {
		writeError(w, err)
		return
	}
	vm, err := s.backend.Stop(r.Context(), r.PathValue("id"), false, timeout)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vm)
}

func (s *Server) handleForceStop(w http.ResponseWriter, r *http.Request) {
	vm, err := s.backend.Stop(r.Context(), r.PathValue("id"), true, 0)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vm)
}

func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	timeout, err := parseTimeout(w, r)
	if err != nil {
		writeError(w, err)
		return
	}
	vm, err := s.backend.Restart(r.Context(), r.PathValue("id"), timeout)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vm)
}

func (s *Server) handleDisplay(w http.ResponseWriter, r *http.Request) {
	result, err := s.backend.Display(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleClipboard(w http.ResponseWriter, r *http.Request) {
	info, err := s.backend.Clipboard(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	tail, err := parseTail(r)
	if err != nil {
		writeError(w, err)
		return
	}
	result, err := s.backend.Logs(r.Context(), r.PathValue("id"), tail)
	if err != nil {
		writeError(w, err)
		return
	}
	if result.Lines == nil {
		result.Lines = []string{}
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Root string `json:"root"`
	}
	if err := decodeJSON(w, r, &req, true); err != nil {
		writeError(w, err)
		return
	}
	result, err := s.backend.Scan(r.Context(), req.Root)
	if err != nil {
		writeError(w, err)
		return
	}
	if result.Candidates == nil {
		result.Candidates = []app.ScanCandidate{}
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Paths []string `json:"paths"`
		UUIDs []string `json:"uuids"`
	}
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	if len(req.Paths) == 0 && len(req.UUIDs) == 0 {
		writeError(w, qmerr.New("invalid_argument", 400, "paths 与 uuids 不能同时为空").
			WithDetail("field", "paths"))
		return
	}

	result := app.ImportResult{Imported: []app.VMView{}, Skipped: []app.ImportSkip{}, Failed: []app.ImportFailure{}}
	if len(req.Paths) > 0 {
		part, err := s.backend.Import(r.Context(), req.Paths)
		if err != nil {
			writeError(w, err)
			return
		}
		mergeImport(&result, part)
	}
	if len(req.UUIDs) > 0 {
		byUUID, ok := s.backend.(uuidImporter)
		if !ok {
			writeError(w, qmerr.New("invalid_argument", 400, "此后端不支持按 UUID 导入").
				WithDetail("field", "uuids"))
			return
		}
		mergeImport(&result, byUUID.ImportUUIDs(r.Context(), req.UUIDs))
	}
	writeJSON(w, http.StatusOK, result)
}

type uuidImporter interface {
	ImportUUIDs(context.Context, []string) app.ImportResult
}

func mergeImport(dst *app.ImportResult, src app.ImportResult) {
	if dst.Imported == nil {
		dst.Imported = []app.VMView{}
	}
	if dst.Skipped == nil {
		dst.Skipped = []app.ImportSkip{}
	}
	if dst.Failed == nil {
		dst.Failed = []app.ImportFailure{}
	}
	dst.Imported = append(dst.Imported, src.Imported...)
	dst.Skipped = append(dst.Skipped, src.Skipped...)
	dst.Failed = append(dst.Failed, src.Failed...)
}

func (s *Server) handleISOs(w http.ResponseWriter, r *http.Request) {
	isos, err := s.backend.ISOs(r.Context(), r.URL.Query().Get("root"))
	if err != nil {
		writeError(w, err)
		return
	}
	if isos == nil {
		isos = []app.ISO{}
	}
	writeJSON(w, http.StatusOK, isosResponse{ISOs: isos})
}

func (s *Server) handleProfiles(w http.ResponseWriter, r *http.Request) {
	profiles, err := s.backend.Profiles(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	if profiles == nil {
		profiles = []app.ProfileInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": profiles})
}

// handleSettingsGet returns the settings view: the SSH host list with only the
// *_set credential booleans (credential values never appear in the payload).
func (s *Server) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	view := s.backend.Settings()
	if view.SSHHosts == nil {
		view.SSHHosts = []app.SSHHostView{}
	}
	writeJSON(w, http.StatusOK, view)
}

// handleSettingsPut validates and applies the full SSH host list. Credential
// field semantics are fixed in the contract: absent = keep, "" = clear,
// non-empty = set.
func (s *Server) handleSettingsPut(w http.ResponseWriter, r *http.Request) {
	// The full-replacement contract must not let a missing or null ssh_hosts
	// wipe every stored host: reject both and require an explicit [] to clear.
	var raw map[string]json.RawMessage
	if err := decodeJSON(w, r, &raw, false); err != nil {
		writeError(w, err)
		return
	}
	hostsRaw, ok := raw["ssh_hosts"]
	if !ok || bytes.Equal(bytes.TrimSpace(hostsRaw), []byte("null")) {
		writeError(w, qmerr.New(qmerr.CodeInvalidArgument, http.StatusBadRequest,
			"缺少 ssh_hosts 字段（清空请显式传 []）"))
		return
	}
	var req app.SettingsRequest
	if err := json.Unmarshal(hostsRaw, &req.SSHHosts); err != nil {
		writeError(w, qmerr.Wrap(qmerr.CodeInvalidArgument, http.StatusBadRequest,
			"ssh_hosts 字段格式不正确（应为数组）", err))
		return
	}
	view, err := s.backend.SetSettings(req)
	if err != nil {
		writeError(w, err)
		return
	}
	if view.SSHHosts == nil {
		view.SSHHosts = []app.SSHHostView{}
	}
	writeJSON(w, http.StatusOK, view)
}

// handleSSHTest tries one SSH login against a guest with a stored host
// (host_id) or temporary credentials.
func (s *Server) handleSSHTest(w http.ResponseWriter, r *http.Request) {
	var req app.SSHTestRequest
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	res, err := s.backend.SSHTest(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleServerInfo returns the read-only server facts for the settings page.
func (s *Server) handleServerInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.backend.ServerInfo(r.Context()))
}

// changePasswordRequest is the POST /api/auth/password body.
type changePasswordRequest struct {
	OldPassword string `json:"old_password"`
	NewPassword string `json:"new_password"`
}

// handlePasswordChange verifies the old password before SetPassword; a wrong
// old password is a 401 with a Chinese message and feeds a dedicated per-IP
// throttle bucket (not the login bucket: the HTTP layer only redirects to the
// login page on auth_required, so invalid_credentials must not trigger that
// redirect, and a password-change lockout must not lock the login form or vice
// versa — behind Docker port mapping every browser shares one source IP).
// SetPassword drops every session, then the caller's own cookie is re-instated
// so the browser that changed the password stays logged in while all other
// sessions die.
func (s *Server) handlePasswordChange(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeError(w, qmerr.New(qmerr.CodeAuthRequired, http.StatusServiceUnavailable, "登录未启用"))
		return
	}
	var req changePasswordRequest
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	ip := clientIP(r)
	// 独立限速桶：与登录失败计数隔离，避免改密失败锁死登录，或攻击者
	// 借登录失败锁住另一端口/共享源 IP 下的改密管理员（Docker 端口映射
	// 下所有访问者同源 IP）。Why: login and password change must not share
	// failure counters.
	lockKey := "pwd|" + ip
	if retry, locked := s.auth.Locked(lockKey); locked {
		seconds := int(retry.Seconds())
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		s.logger.Warn("password change locked", "ip", ip, "retry_after_s", seconds)
		writeError(w, qmerr.New(qmerr.CodeTooManyRequests, http.StatusTooManyRequests,
			"尝试次数过多，请在 "+strconv.Itoa(seconds)+" 秒后重试"))
		return
	}
	// Capture the caller's session state before SetPassword drops every
	// session: only a previously valid cookie may be re-instated afterwards.
	var currentToken string
	if cookie, err := r.Cookie(auth.CookieName); err == nil && s.auth.Valid(cookie.Value) {
		currentToken = cookie.Value
	}
	if !s.auth.Verify(s.auth.Username(), req.OldPassword) {
		s.auth.Failure(lockKey)
		writeError(w, qmerr.New(qmerr.CodeInvalidCredentials, http.StatusUnauthorized, "旧密码不正确"))
		return
	}
	s.auth.Success(lockKey)
	if err := s.auth.SetPassword(req.NewPassword); err != nil {
		writeError(w, qmerr.Wrap(qmerr.CodeInvalidArgument, http.StatusBadRequest, "新密码不符合要求", err))
		return
	}
	if currentToken != "" {
		s.auth.KeepSession(currentToken)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleRemoteGet returns {"remote": <config|null>}; null means the host is
// unset (the frontend keys on the wrapper field, not the bare config).
func (s *Server) handleRemoteGet(w http.ResponseWriter, r *http.Request) {
	cfg := s.backend.RemoteConfig()
	resp := remotesResponse{}
	if strings.TrimSpace(cfg.Host) != "" {
		resp.Remote = &cfg
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleRemotePut validates and persists {host,port,user} to remotes.json.
func (s *Server) handleRemotePut(w http.ResponseWriter, r *http.Request) {
	var req app.RemoteConfigRequest
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	cfg, err := s.backend.RemoteSetConfig(req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

// handleRemoteSetupInfo returns the local public key candidates, helper script
// list and preparation steps for the remote Windows host.
func (s *Server) handleRemoteSetupInfo(w http.ResponseWriter, r *http.Request) {
	info := s.backend.RemoteSetupInfo()
	if info.PublicKeys == nil {
		info.PublicKeys = []app.RemotePublicKey{}
	}
	if info.Scripts == nil {
		info.Scripts = []app.RemoteScriptInfo{}
	}
	if info.Steps == nil {
		info.Steps = []string{}
	}
	writeJSON(w, http.StatusOK, info)
}

// handleRemoteScript serves one whitelisted helper script as a download. The
// backend owns the whitelist so an unknown or traversal name is a plain 404.
func (s *Server) handleRemoteScript(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	data, ok := s.backend.RemoteScript(name)
	if !ok {
		writeError(w, qmerr.New("not_found", 404, "脚本不存在").WithDetail("name", name))
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(data); err != nil {
		s.logger.Warn("write remote script failed", "name", name, "error", err)
	}
}

// handleRemoteSync triggers one remote catalogue sync and returns its counts.
func (s *Server) handleRemoteSync(w http.ResponseWriter, r *http.Request) {
	res, err := s.backend.SyncRemote(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleRemoteRefresh triggers the lightweight refresh used when the page
// opens; the service throttles repeat calls server-side.
func (s *Server) handleRemoteRefresh(w http.ResponseWriter, r *http.Request) {
	res, err := s.backend.RefreshRemote(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func parseTimeout(w http.ResponseWriter, r *http.Request) (time.Duration, error) {
	var req timeoutRequest
	if err := decodeJSON(w, r, &req, true); err != nil {
		return 0, err
	}
	if req.TimeoutS == 0 {
		// Zero means "use the service default" (config.StopGrace); the API layer
		// must not duplicate that value.
		return 0, nil
	}
	if req.TimeoutS < 5 || req.TimeoutS > 120 {
		return 0, qmerr.New("invalid_argument", 400, "timeout_s 必须为 0（默认）或 5-120 秒").
			WithDetail("field", "timeout_s")
	}
	return time.Duration(req.TimeoutS) * time.Second, nil
}

func parseTail(r *http.Request) (int, error) {
	raw := r.URL.Query().Get("tail")
	if raw == "" {
		return 200, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, qmerr.New("invalid_argument", 400, "tail 必须是非负整数").
			WithDetail("field", "tail")
	}
	if n == 0 {
		return 200, nil
	}
	if n > 2000 {
		return 0, qmerr.New("log_tail_too_large", 400, "tail 最大为 2000").
			WithDetail("max", 2000)
	}
	return n, nil
}

func parseDeleteDisks(r *http.Request) (bool, error) {
	raw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("delete_disks")))
	switch raw {
	case "", "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	default:
		return false, qmerr.New("invalid_argument", 400, "delete_disks 只能是 0 或 1").
			WithDetail("field", "delete_disks")
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, optional bool) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		if optional && errors.Is(err, io.EOF) {
			return nil
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return qmerr.New("invalid_json", 400, "请求体超过 1 MiB 上限")
		}
		return qmerr.Wrap("invalid_json", 400, "JSON 解析失败", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return qmerr.New("invalid_json", 400, "JSON 尾部存在多余内容")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	qe := qmerr.From(err)
	if qe == nil {
		qe = qmerr.New("internal", 500, "内部错误")
	}
	writeJSON(w, qe.HTTPStatus, qe)
}

// errorf is a small convenience for middleware; it keeps fmt out of handlers.
func errorf(format string, args ...any) *qmerr.Error {
	return qmerr.New("internal", 500, fmt.Sprintf(format, args...))
}
