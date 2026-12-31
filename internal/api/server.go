// Package api exposes the HTTP/JSON contract from design.md §9 and serves the
// embedded single-page UI. It depends only on the Backend interface so handler
// tests never start QEMU.
package api

import (
	"context"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"qemu-manager/internal/app"
	"qemu-manager/internal/auth"
	"qemu-manager/internal/config"
	"qemu-manager/internal/qemu"
	"qemu-manager/web"
)

const defaultAddr = "127.0.0.1:8787"

// Backend is the service surface the HTTP layer is allowed to use.
type Backend interface {
	List(context.Context) ([]app.VMView, error)
	// VNCClients reports QMP's VNC clients with their source address and port.
	// known=false means the list cannot be determined (no QMP channel or query
	// timeout).
	VNCClients(context.Context, string) ([]qemu.VNCClient, bool, error)
	// InvalidateVNCClients drops any cached VNC client snapshot for one VM so
	// the next VNCClients call queries QMP again. The WebSocket proxy calls it
	// when a browser console opens or closes.
	InvalidateVNCClients(string)
	Get(context.Context, string) (app.VMView, error)
	Create(context.Context, app.CreateRequest) (app.VMView, error)
	Patch(context.Context, string, app.PatchRequest) (app.VMView, error)
	AddDisk(context.Context, string, app.AddDiskRequest) (app.VMView, error)
	AddNetwork(context.Context, string, app.AddNetworkRequest) (app.VMView, error)
	RemoveNetwork(context.Context, string, int) (app.VMView, error)
	Delete(context.Context, string, bool) error
	Start(context.Context, string) (app.VMView, error)
	Stop(context.Context, string, bool, time.Duration) (app.VMView, error)
	Restart(context.Context, string, time.Duration) (app.VMView, error)
	Display(context.Context, string) (app.DisplayResult, error)
	Clipboard(context.Context, string) (app.ClipboardInfo, error)
	Logs(context.Context, string, int) (app.LogResult, error)
	Scan(context.Context, string) (app.ScanResult, error)
	Import(context.Context, []string) (app.ImportResult, error)
	ISOs(context.Context, string) ([]app.ISO, error)
	Profiles(context.Context) ([]app.ProfileInfo, error)
	System(context.Context) (app.SystemInfo, error)
	Health(context.Context) app.Health
	// RemoteConfig returns the persisted remote host configuration.
	RemoteConfig() app.RemoteConfig
	// RemoteSetupInfo returns local public keys, helper scripts and preparation
	// steps for the remote Windows host.
	RemoteSetupInfo() app.RemoteSetupInfo
	// RemoteScript returns the raw bytes of one whitelisted helper script.
	RemoteScript(string) ([]byte, bool)
	// RemoteSetConfig validates and persists the remote host configuration.
	RemoteSetConfig(app.RemoteConfigRequest) (app.RemoteConfig, error)
	// SyncRemote probes the remote host's VMware catalogue and upserts it.
	SyncRemote(context.Context) (app.RemoteSyncResult, error)
	// RefreshRemote runs the lightweight refresh used when the management page
	// opens: it reuses already-uploaded scripts and is throttled server-side.
	RefreshRemote(context.Context) (app.RemoteSyncResult, error)
	// RefreshRemoteState re-measures one VM and returns its fresh state
	// string ("running"/"stopped"). Remote records run a probe-one round trip
	// and persist the result; local records re-read the cached view.
	RefreshRemoteState(id string) (string, error)
	// Settings returns the settings-page view: the SSH host list with only the
	// *_set credential booleans (credential values never leave settings.json).
	Settings() app.SettingsView
	// SetSettings validates, persists and immediately applies the full SSH host
	// list (entries absent from the request are deleted).
	SetSettings(app.SettingsRequest) (app.SettingsView, error)
	// SSHTest dials one guest SSH endpoint with stored (host_id) or temporary
	// credentials, password or private key auth (5 s budget).
	SSHTest(context.Context, app.SSHTestRequest) (app.SSHTestResult, error)
	// ServerInfo returns the read-only server facts for the settings page.
	ServerInfo(context.Context) app.ServerInfo
}

// Options configures the HTTP server.
type Options struct {
	Backend Backend
	Token   string
	// LocalToken is the host-only management token from StateDir/local-token.
	// It gates DELETE in addition to the loopback check; empty forbids deletes.
	LocalToken string
	// Addr is the listen address. It decides host/origin policy: loopback keeps
	// the strict local allowlist and login-free requests; anything else accepts
	// any non-empty Host but requires a session and same-origin requests.
	Addr string
	// TLS marks the listener as HTTPS (Secure cookies, HSTS, https origins).
	TLS bool
	// Auth owns passwords and sessions. Nil disables the login gate; serve always
	// supplies a Manager, tests for unrelated handlers may leave it nil.
	Auth    *auth.Manager
	Version string
	Logger  *slog.Logger
}

// Server owns the routes and middleware.
type Server struct {
	backend    Backend
	token      string
	localToken string
	addr       string
	tlsMode    bool
	external   bool
	auth       *auth.Manager
	version    string
	logger     *slog.Logger
	novnc      http.Handler
	handler    http.Handler

	// assetVersion is the content hash shared by the embedded static bundle;
	// assets holds the per-file precomputed ETag, gzip payload and Content-Type.
	assetVersion string
	assets       map[string]assetEntry

	// vncMu guards vncConns, the local endpoints (address and source port) this
	// server used for its browser console TCP connections to QEMU, keyed by VM.
	// Updated by the WebSocket handler only; read by the list handler.
	vncMu    sync.Mutex
	vncConns map[string]map[vncEndpoint]vncPortState
}

// New builds a handler tree. Addr defaults to 127.0.0.1:8787 when empty.
func New(opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Addr == "" {
		opts.Addr = defaultAddr
	}
	listenHost := ""
	if host, _, err := net.SplitHostPort(opts.Addr); err == nil {
		listenHost = host
	}
	s := &Server{
		backend:    opts.Backend,
		token:      opts.Token,
		localToken: opts.LocalToken,
		addr:       opts.Addr,
		tlsMode:    opts.TLS,
		external:   !config.IsLoopbackHost(listenHost),
		auth:       opts.Auth,
		version:    opts.Version,
		logger:     opts.Logger,
		vncConns:   make(map[string]map[vncEndpoint]vncPortState),
	}
	s.assetVersion, s.assets = buildStaticAssets()
	// The embedded noVNC tree is compiled into the binary; fs.Sub cannot fail
	// for a directory that go:embed just produced.
	novncFS, err := fs.Sub(web.FS, "novnc")
	if err != nil {
		panic("api: embedded novnc directory is missing: " + err.Error())
	}
	s.novnc = http.StripPrefix("/novnc/", http.FileServer(http.FS(novncFS)))
	if s.external && s.auth == nil {
		s.logger.Warn("external listener has no auth manager; login gate disabled")
	}
	mux := http.NewServeMux()
	s.routes(mux)

	var h http.Handler = mux
	h = s.tokenMiddleware(h)
	h = s.authMiddleware(h)
	h = s.originMiddleware(h)
	h = s.hostMiddleware(h)
	h = s.securityHeaders(h)
	h = s.recoverMiddleware(h)
	h = s.accessLog(h)
	s.handler = h
	return s
}

// Handler returns the composed HTTP handler.
func (s *Server) Handler() http.Handler { return s.handler }

// External reports whether the server is listening outside loopback.
func (s *Server) External() bool { return s.external }

func (s *Server) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/system", s.handleSystem)
	mux.HandleFunc("GET /api/vms", s.handleList)
	mux.HandleFunc("POST /api/vms", s.handleCreate)
	mux.HandleFunc("GET /api/vms/{id}", s.handleGet)
	mux.HandleFunc("PATCH /api/vms/{id}", s.handlePatch)
	mux.HandleFunc("POST /api/vms/{id}/disks", s.handleAddDisk)
	mux.HandleFunc("POST /api/vms/{id}/networks", s.handleAddNetwork)
	mux.HandleFunc("DELETE /api/vms/{id}/networks/{index}", s.handleRemoveNetwork)
	mux.HandleFunc("DELETE /api/vms/{id}", s.handleDelete)
	mux.HandleFunc("POST /api/vms/{id}/start", s.handleStart)
	mux.HandleFunc("POST /api/vms/{id}/stop", s.handleStop)
	mux.HandleFunc("POST /api/vms/{id}/force-stop", s.handleForceStop)
	mux.HandleFunc("POST /api/vms/{id}/restart", s.handleRestart)
	mux.HandleFunc("POST /api/vms/{id}/display", s.handleDisplay)
	mux.HandleFunc("GET /api/vms/{id}/clipboard", s.handleClipboard)
	mux.HandleFunc("GET /api/vms/{id}/logs", s.handleLogs)
	mux.HandleFunc("POST /api/import/scan", s.handleScan)
	mux.HandleFunc("POST /api/import", s.handleImport)
	mux.HandleFunc("GET /api/remotes", s.handleRemoteGet)
	mux.HandleFunc("PUT /api/remotes", s.handleRemotePut)
	mux.HandleFunc("GET /api/remotes/setup-info", s.handleRemoteSetupInfo)
	mux.HandleFunc("GET /api/remotes/scripts/{name}", s.handleRemoteScript)
	mux.HandleFunc("POST /api/remotes/sync", s.handleRemoteSync)
	mux.HandleFunc("POST /api/remotes/refresh", s.handleRemoteRefresh)
	mux.HandleFunc("GET /api/isos", s.handleISOs)
	mux.HandleFunc("GET /api/profiles", s.handleProfiles)
	mux.HandleFunc("GET /api/settings", s.handleSettingsGet)
	mux.HandleFunc("PUT /api/settings", s.handleSettingsPut)
	mux.HandleFunc("POST /api/settings/ssh-test", s.handleSSHTest)
	mux.HandleFunc("POST /api/auth/password", s.handlePasswordChange)
	mux.HandleFunc("GET /api/server-info", s.handleServerInfo)

	mux.HandleFunc("GET /login", s.handleLoginGet)
	mux.HandleFunc("POST /login", s.handleLoginPost)
	mux.HandleFunc("GET /logout", s.handleLogout)

	mux.HandleFunc("GET /console/{id}", s.handleConsole)
	mux.HandleFunc("GET /novnc/{path...}", s.handleNovNC)
	mux.HandleFunc("GET /ws/vnc/{id}", s.handleVNCWebSocket)

	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /v/{ver}/{file}", s.handleVersionedAsset)
	mux.HandleFunc("GET /app.js", s.handleStatic("app.js"))
	mux.HandleFunc("GET /chart.js", s.handleStatic("chart.js"))
	mux.HandleFunc("GET /api.js", s.handleStatic("api.js"))
	mux.HandleFunc("GET /ui.js", s.handleStatic("ui.js"))
	mux.HandleFunc("GET /style.css", s.handleStatic("style.css"))
}

// vncConnectionTTL is how long the endpoint of a closed browser console stays
// matchable. QEMU removes a closed client from query-vnc after roughly 0.4 s
// (measured on this host), and closing a console now invalidates the QMP cache
// immediately, so the tombstone only has to cover QEMU's own bookkeeping delay.
// The earlier 3 s window kept a closed source port matchable long after QEMU had
// forgotten it, which misattributed a different client reusing that port number
// to the web console (measured E2 defect).
const vncConnectionTTL = time.Second

// vncEndpoint identifies one manager->QEMU TCP connection by the local address
// and source port that QEMU reports as clients[].host and clients[].service.
// Matching the port alone treated a client from another address that reused the
// console's port number as a web console (measured E1 defect).
type vncEndpoint struct {
	host string // canonical form; see canonicalVNCHost
	port int
}

// canonicalVNCHost makes the two sides of the comparison uniform: parse the
// host as an IP and drop the IPv4-mapped IPv6 prefix so "::ffff:127.0.0.1" and
// "127.0.0.1" compare equal. Hosts that are not IP literals fall back to exact
// string comparison.
func canonicalVNCHost(host string) string {
	host = strings.TrimSpace(host)
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap().String()
	}
	return host
}

// newVNCEndpoint normalises the host once so registry writes and lookups share
// the same representation.
func newVNCEndpoint(host string, port int) vncEndpoint {
	return vncEndpoint{host: canonicalVNCHost(host), port: port}
}

// vncPortState tracks one endpoint. active counts live consoles; when the
// last one exits closedAt marks the start of the tombstone window.
type vncPortState struct {
	active   int
	closedAt time.Time
}

// addVNCConnection records one accepted browser console for vmID together with
// the local address and source port of its TCP connection to QEMU. QEMU's
// query-vnc lists that endpoint as clients[].host and clients[].service.
func (s *Server) addVNCConnection(vmID string, endpoint vncEndpoint) {
	s.vncMu.Lock()
	defer s.vncMu.Unlock()
	conns := s.vncConns[vmID]
	if conns == nil {
		conns = make(map[vncEndpoint]vncPortState)
		s.vncConns[vmID] = conns
	}
	state := conns[endpoint]
	state.active++
	state.closedAt = time.Time{}
	conns[endpoint] = state
}

// removeVNCConnection closes one console. The entry becomes a tombstone until
// vncConnectionTTL expires; a fresh console reusing the same endpoint revives it.
func (s *Server) removeVNCConnection(vmID string, endpoint vncEndpoint) {
	now := time.Now()
	s.vncMu.Lock()
	defer s.vncMu.Unlock()
	conns := s.vncConns[vmID]
	state, ok := conns[endpoint]
	if !ok {
		return
	}
	if state.active > 1 {
		state.active--
		conns[endpoint] = state
		return
	}
	state.active = 0
	state.closedAt = now
	conns[endpoint] = state
}

// vncConnectionEndpoints returns the endpoints that may still appear in a QMP
// snapshot: live ones plus recently closed ones inside the cache window.
func (s *Server) vncConnectionEndpoints(vmID string) map[vncEndpoint]struct{} {
	now := time.Now()
	s.vncMu.Lock()
	defer s.vncMu.Unlock()
	conns := s.vncConns[vmID]
	out := make(map[vncEndpoint]struct{}, len(conns))
	for endpoint, state := range conns {
		if state.active > 0 || now.Sub(state.closedAt) < vncConnectionTTL {
			out[endpoint] = struct{}{}
			continue
		}
		delete(conns, endpoint)
	}
	if len(conns) == 0 {
		delete(s.vncConns, vmID)
	}
	return out
}

// vncConnectionCount returns the number of live browser consoles for vmID.
// Expired tombstones are purged on the way.
func (s *Server) vncConnectionCount(vmID string) int {
	now := time.Now()
	s.vncMu.Lock()
	defer s.vncMu.Unlock()
	conns := s.vncConns[vmID]
	n := 0
	for endpoint, state := range conns {
		if state.active > 0 {
			n += state.active
			continue
		}
		if now.Sub(state.closedAt) >= vncConnectionTTL {
			delete(conns, endpoint)
		}
	}
	if len(conns) == 0 {
		delete(s.vncConns, vmID)
	}
	return n
}
