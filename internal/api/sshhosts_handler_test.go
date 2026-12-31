package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"qemu-manager/internal/app"
	"qemu-manager/internal/qmerr"
)

// GET /api/settings on a fresh install must return an empty ssh_hosts array
// and none of the removed scan/legacy-ssh fields.
func TestSettingsGetEmptySSHHosts(t *testing.T) {
	handler := newTestHandler(t, &fakeBackend{})
	rec := doRequest(t, handler, http.MethodGet, "/api/settings", nil, requestOptions{})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"ssh_hosts":[]`) {
		t.Fatalf("empty settings must carry ssh_hosts:[], got %s", body)
	}
	for _, forbidden := range []string{`"scan_enabled"`, `"scan_cidrs"`, `"ssh":`, `"password":`, `"private_key":`, `"passphrase":`} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("GET /api/settings must not contain %s: %s", forbidden, body)
		}
	}
	var raw map[string]json.RawMessage
	decodeBody(t, rec, &raw)
	if len(raw) != 1 {
		t.Fatalf("settings view must contain only ssh_hosts, got keys %v", raw)
	}
	if _, ok := raw["ssh_hosts"]; !ok {
		t.Fatalf("ssh_hosts key missing: %v", raw)
	}
}

// PUT two hosts then GET must round-trip the view with two entries, generated
// ids, *_set booleans, and no credential plaintext or raw credential keys.
func TestSettingsPutTwoHostsRoundTrip(t *testing.T) {
	var stored app.SettingsView
	backend := &fakeBackend{
		settingsFn: func() app.SettingsView { return stored },
		setSettingsFn: func(req app.SettingsRequest) (app.SettingsView, error) {
			hosts := make([]app.SSHHostView, 0, len(req.SSHHosts))
			for i, h := range req.SSHHosts {
				id := h.ID
				if id == "" {
					id = "gen-" + strconv.Itoa(i+1)
				}
				port := h.Port
				if port <= 0 {
					port = 22
				}
				hosts = append(hosts, app.SSHHostView{
					ID:            id,
					IP:            h.IP,
					Port:          port,
					User:          h.User,
					Auth:          h.Auth,
					PasswordSet:   h.Password != nil && *h.Password != "",
					PrivateKeySet: h.PrivateKey != nil && *h.PrivateKey != "",
					PassphraseSet: h.Passphrase != nil && *h.Passphrase != "",
				})
			}
			stored = app.SettingsView{SSHHosts: hosts}
			return stored, nil
		},
	}
	handler := newTestHandler(t, backend)

	body := []byte(`{"ssh_hosts":[
		{"ip":"192.168.1.9","port":2222,"user":"root","auth":"password","password":"pw-secret-value"},
		{"id":"keep-id","ip":"192.168.1.10","user":"admin","auth":"key","private_key":"KEY-SECRET-VALUE","passphrase":"pp-secret"}
	]}`)
	rec := doRequest(t, handler, http.MethodPut, "/api/settings", body, requestOptions{token: testToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings status = %d body=%s", rec.Code, rec.Body.String())
	}
	putBody := rec.Body.String()
	for _, leaked := range []string{"pw-secret-value", "KEY-SECRET-VALUE", "pp-secret", `"password":`, `"private_key":`, `"passphrase":`} {
		if strings.Contains(putBody, leaked) {
			t.Fatalf("PUT response leaked %q: %s", leaked, putBody)
		}
	}

	rec = doRequest(t, handler, http.MethodGet, "/api/settings", nil, requestOptions{})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings status = %d body=%s", rec.Code, rec.Body.String())
	}
	var view app.SettingsView
	decodeBody(t, rec, &view)
	if len(view.SSHHosts) != 2 {
		t.Fatalf("round-trip host count = %d, want 2: %s", len(view.SSHHosts), rec.Body.String())
	}
	first, second := view.SSHHosts[0], view.SSHHosts[1]
	if first.ID != "gen-1" || first.IP != "192.168.1.9" || first.Port != 2222 || first.User != "root" || first.Auth != "password" {
		t.Fatalf("first host mismatch: %+v", first)
	}
	if !first.PasswordSet || first.PrivateKeySet || first.PassphraseSet {
		t.Fatalf("first host credential flags wrong: %+v", first)
	}
	if second.ID != "keep-id" || second.IP != "192.168.1.10" || second.Port != 22 || second.User != "admin" || second.Auth != "key" {
		t.Fatalf("second host mismatch: %+v", second)
	}
	if second.PasswordSet || !second.PrivateKeySet || !second.PassphraseSet {
		t.Fatalf("second host credential flags wrong: %+v", second)
	}
}

// Credential fields on PUT keep the three-state contract through JSON: absent
// decodes to nil (keep), "" decodes to a non-nil empty string (clear), and a
// value decodes to that string (set).
func TestSettingsPutPasswordThreeStates(t *testing.T) {
	var got app.SettingsRequest
	backend := &fakeBackend{
		setSettingsFn: func(req app.SettingsRequest) (app.SettingsView, error) {
			got = req
			return app.SettingsView{SSHHosts: []app.SSHHostView{}}, nil
		},
	}
	handler := newTestHandler(t, backend)
	base := `{"ssh_hosts":[{"id":"h1","ip":"192.168.1.9","port":2222,"user":"root","auth":"password"%s}]}`

	cases := []struct {
		name    string
		extra   string
		wantNil bool
		wantVal string
	}{
		{"absent-keeps", ``, true, ""},
		{"empty-clears", `,"password":""`, false, ""},
		{"value-sets", `,"password":"new-secret"`, false, "new-secret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(strings.Replace(base, "%s", tc.extra, 1))
			rec := doRequest(t, handler, http.MethodPut, "/api/settings", body, requestOptions{token: testToken})
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			if len(got.SSHHosts) != 1 {
				t.Fatalf("decoded hosts = %d, want 1", len(got.SSHHosts))
			}
			h := got.SSHHosts[0]
			if tc.wantNil {
				if h.Password != nil {
					t.Fatalf("absent password must decode to nil, got %q", *h.Password)
				}
			} else if h.Password == nil || *h.Password != tc.wantVal {
				t.Fatalf("password decode = %v, want %q", h.Password, tc.wantVal)
			}
			if h.PrivateKey != nil || h.Passphrase != nil {
				t.Fatalf("untouched credential fields must stay nil: %+v", h)
			}
		})
	}
}

// ssh-test accepts either {"host_id"} (stored host) or temporary field values.
func TestSSHTestHostIDAndTemporaryValues(t *testing.T) {
	var got app.SSHTestRequest
	backend := &fakeBackend{
		sshTestFn: func(_ context.Context, req app.SSHTestRequest) (app.SSHTestResult, error) {
			got = req
			if req.HostID != "" {
				return app.SSHTestResult{OK: false, Message: "连接被拒绝：SSH 服务未运行或端口不正确"}, nil
			}
			return app.SSHTestResult{OK: true, Message: "连接成功：admin@10.0.0.2:2200"}, nil
		},
	}
	handler := newTestHandler(t, backend)

	rec := doRequest(t, handler, http.MethodPost, "/api/settings/ssh-test",
		[]byte(`{"host_id":"h1"}`), requestOptions{token: testToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("ssh-test host_id status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got.HostID != "h1" || got.IP != "" || got.Port != 0 || got.User != "" || got.Auth != "" {
		t.Fatalf("host_id request decoded wrong: %+v", got)
	}
	var hostResult app.SSHTestResult
	decodeBody(t, rec, &hostResult)
	if hostResult.OK || !strings.Contains(hostResult.Message, "连接被拒绝") {
		t.Fatalf("host_id result wrong: %+v", hostResult)
	}

	rec = doRequest(t, handler, http.MethodPost, "/api/settings/ssh-test",
		[]byte(`{"ip":"10.0.0.2","port":2200,"user":"admin","auth":"key","password":"pw","private_key":"PEM","passphrase":"pp"}`),
		requestOptions{token: testToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("ssh-test temp status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got.HostID != "" || got.IP != "10.0.0.2" || got.Port != 2200 || got.User != "admin" ||
		got.Auth != "key" || got.Password != "pw" || got.PrivateKey != "PEM" || got.Passphrase != "pp" {
		t.Fatalf("temporary request decoded wrong: %+v", got)
	}
	var tempResult app.SSHTestResult
	decodeBody(t, rec, &tempResult)
	if !tempResult.OK || !strings.Contains(tempResult.Message, "连接成功") {
		t.Fatalf("temp result wrong: %+v", tempResult)
	}
}

// Validation failures from the backend map to 400 invalid_argument with a
// Chinese message and field detail.
func TestSettingsValidation400(t *testing.T) {
	backend := &fakeBackend{
		setSettingsFn: func(app.SettingsRequest) (app.SettingsView, error) {
			return app.SettingsView{}, qmerr.New(qmerr.CodeInvalidArgument, 400, "请填写 SSH 主机 IP 地址").
				WithDetail("field", "ssh_hosts[0].ip")
		},
		sshTestFn: func(context.Context, app.SSHTestRequest) (app.SSHTestResult, error) {
			return app.SSHTestResult{}, qmerr.New(qmerr.CodeInvalidArgument, 400, "请填写要测试的 IP 地址").
				WithDetail("field", "ip")
		},
	}
	handler := newTestHandler(t, backend)

	rec := doRequest(t, handler, http.MethodPut, "/api/settings",
		[]byte(`{"ssh_hosts":[{"ip":"","auth":"password"}]}`), requestOptions{token: testToken})
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != qmerr.CodeInvalidArgument {
		t.Fatalf("PUT validation: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "请填写 SSH 主机 IP 地址") || !strings.Contains(rec.Body.String(), "ssh_hosts[0].ip") {
		t.Fatalf("PUT validation body missing Chinese message/detail: %s", rec.Body.String())
	}

	rec = doRequest(t, handler, http.MethodPost, "/api/settings/ssh-test",
		[]byte(`{}`), requestOptions{token: testToken})
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != qmerr.CodeInvalidArgument {
		t.Fatalf("ssh-test validation: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "请填写要测试的 IP 地址") {
		t.Fatalf("ssh-test validation body missing Chinese message: %s", rec.Body.String())
	}
}

// PUT /api/settings and POST /api/settings/ssh-test stay behind the write
// token middleware; GET /api/settings remains readable without one.
func TestSettingsWriteEndpointsRequireToken(t *testing.T) {
	setCalls := 0
	testCalls := 0
	backend := &fakeBackend{
		setSettingsFn: func(app.SettingsRequest) (app.SettingsView, error) {
			setCalls++
			return app.SettingsView{SSHHosts: []app.SSHHostView{}}, nil
		},
		sshTestFn: func(context.Context, app.SSHTestRequest) (app.SSHTestResult, error) {
			testCalls++
			return app.SSHTestResult{OK: true, Message: "连接成功"}, nil
		},
	}
	handler := newTestHandler(t, backend)

	rec := doRequest(t, handler, http.MethodPut, "/api/settings",
		[]byte(`{"ssh_hosts":[]}`), requestOptions{})
	if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "token_missing" {
		t.Fatalf("PUT without token: %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodPost, "/api/settings/ssh-test",
		[]byte(`{"ip":"1.2.3.4"}`), requestOptions{})
	if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "token_missing" {
		t.Fatalf("ssh-test without token: %d %s", rec.Code, rec.Body.String())
	}
	wrong := strings.Repeat("b", 64)
	rec = doRequest(t, handler, http.MethodPut, "/api/settings",
		[]byte(`{"ssh_hosts":[]}`), requestOptions{token: wrong})
	if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "token_invalid" {
		t.Fatalf("PUT wrong token: %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodPost, "/api/settings/ssh-test",
		[]byte(`{"ip":"1.2.3.4"}`), requestOptions{token: wrong})
	if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "token_invalid" {
		t.Fatalf("ssh-test wrong token: %d %s", rec.Code, rec.Body.String())
	}
	if setCalls != 0 || testCalls != 0 {
		t.Fatalf("backend must not be called without valid token: set=%d test=%d", setCalls, testCalls)
	}
	rec = doRequest(t, handler, http.MethodGet, "/api/settings", nil, requestOptions{})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET without token must stay allowed: %d %s", rec.Code, rec.Body.String())
	}
}

// A full-replacement PUT that omits ssh_hosts (or sends null) must be rejected
// with a Chinese 400 instead of silently wiping the stored hosts; an explicit
// empty array is the only way to clear the list.
func TestSettingsPutRequiresSSHHostsField(t *testing.T) {
	calls := 0
	backend := &fakeBackend{
		setSettingsFn: func(req app.SettingsRequest) (app.SettingsView, error) {
			calls++
			if len(req.SSHHosts) != 0 {
				t.Fatalf("unexpected hosts passed to backend: %+v", req.SSHHosts)
			}
			return app.SettingsView{SSHHosts: []app.SSHHostView{}}, nil
		},
	}
	handler := newTestHandler(t, backend)

	for _, tc := range []struct {
		name string
		body string
	}{
		{"missing-field", `{}`},
		{"null-field", `{"ssh_hosts":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, handler, http.MethodPut, "/api/settings", []byte(tc.body), requestOptions{token: testToken})
			if rec.Code != http.StatusBadRequest || errorCode(t, rec) != qmerr.CodeInvalidArgument {
				t.Fatalf("PUT %s status = %d body=%s, want 400 invalid_argument", tc.body, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "缺少 ssh_hosts 字段") {
				t.Fatalf("PUT %s error body missing Chinese hint: %s", tc.body, rec.Body.String())
			}
		})
	}
	if calls != 0 {
		t.Fatalf("backend must not be called for missing/null ssh_hosts, calls=%d", calls)
	}

	rec := doRequest(t, handler, http.MethodPut, "/api/settings", []byte(`{"ssh_hosts":[]}`), requestOptions{token: testToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("explicit [] status = %d body=%s", rec.Code, rec.Body.String())
	}
	if calls != 1 {
		t.Fatalf("explicit [] must reach backend once, calls=%d", calls)
	}
	if !strings.Contains(rec.Body.String(), `"ssh_hosts":[]`) {
		t.Fatalf("explicit [] response missing empty list: %s", rec.Body.String())
	}
}
