package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"sshworkbench/internal/adapters/sqlite"
	"sshworkbench/internal/auth"
	"sshworkbench/internal/bootstrap"
	"sshworkbench/internal/transport/httpapi"
)

func closedLoopbackPort(test *testing.T) int {
	test.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func assertImportAndQuickConnectProxyBlocked(test *testing.T, fixture *harness) {
	test.Helper()
	cfg := `
Host proxy-host
    HostName proxy.internal
    User ops
    ProxyCommand ssh -W %h:%p bastion

Host clean-host
    HostName clean.internal
    User ops

Host bastion-proxy
    HostName bastion.internal
    User jump
    ProxyCommand nc %h %p

Host jump-via-proxy
    HostName behind.internal
    User app
    ProxyJump bastion-proxy
`
	previewBody, _ := fixture.call("POST", "/api/v1/imports/ssh-config/preview", map[string]string{"source": "text", "content": cfg}, 200)
	var preview struct {
		Candidates []struct {
			Alias        string `json:"alias"`
			ProxyCommand string `json:"proxyCommand"`
			Importable   bool   `json:"importable"`
			Diagnostics  []struct {
				Level     string `json:"level"`
				Directive string `json:"directive"`
				Message   string `json:"message"`
			} `json:"diagnostics"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(previewBody, &preview); err != nil {
		test.Fatalf("decode preview: %v (%s)", err, previewBody)
	}
	byAlias := make(map[string]int, len(preview.Candidates))
	for i, c := range preview.Candidates {
		byAlias[c.Alias] = i
	}
	for _, alias := range []string{"proxy-host", "bastion-proxy"} {
		idx, ok := byAlias[alias]
		if !ok {
			test.Fatalf("missing candidate %s in %s", alias, previewBody)
		}
		c := preview.Candidates[idx]
		if c.ProxyCommand != "" || c.Importable {
			test.Fatalf("expected %s stripped & non-importable, got %+v", alias, c)
		}
		hasBlocked := false
		for _, d := range c.Diagnostics {
			if d.Level == "blocked" && d.Directive == "ProxyCommand" {
				hasBlocked = true
			}
		}
		if !hasBlocked {
			test.Fatalf("expected blocked ProxyCommand diagnostic for %s, got %+v", alias, c.Diagnostics)
		}
	}
	cleanIdx, ok := byAlias["clean-host"]
	if !ok || !preview.Candidates[cleanIdx].Importable {
		test.Fatalf("expected clean-host importable in preview: %s", previewBody)
	}

	applyBody, _ := fixture.call("POST", "/api/v1/imports/ssh-config/apply", map[string]any{
		"source":  "text",
		"content": cfg,
		"aliases": []string{"proxy-host", "bastion-proxy", "jump-via-proxy", "clean-host"},
	}, 200)
	var applied struct {
		Created []struct {
			Name         string `json:"name"`
			ProxyCommand string `json:"proxyCommand"`
		} `json:"created"`
		Skipped []struct {
			Alias  string `json:"alias"`
			Reason string `json:"reason"`
		} `json:"skipped"`
	}
	if err := json.Unmarshal(applyBody, &applied); err != nil {
		test.Fatalf("decode apply: %v (%s)", err, applyBody)
	}
	if len(applied.Created) != 1 || applied.Created[0].Name != "clean-host" || applied.Created[0].ProxyCommand != "" {
		test.Fatalf("expected only clean-host created, got %+v", applied)
	}
	skipped := make(map[string]string, len(applied.Skipped))
	for _, s := range applied.Skipped {
		skipped[s.Alias] = s.Reason
	}
	for _, alias := range []string{"proxy-host", "bastion-proxy"} {
		if skipped[alias] != "远程模式或禁用本机 SSH 时禁止导入 ProxyCommand。" {
			test.Fatalf("expected %s skipped with ProxyCommand reason, got %+v", alias, applied.Skipped)
		}
	}
	if skipped["jump-via-proxy"] == "" {
		test.Fatalf("expected jump-via-proxy skipped with reason, got %+v", applied.Skipped)
	}
	hostsBody, _ := fixture.call("GET", "/api/v1/hosts", nil, 200)
	if bytes.Contains(hostsBody, []byte(`"proxy-host"`)) || bytes.Contains(hostsBody, []byte(`"bastion-proxy"`)) || bytes.Contains(hostsBody, []byte(`"jump-via-proxy"`)) {
		test.Fatalf("ProxyCommand host persisted unexpectedly: %s", hostsBody)
	}

	attemptErrBody, _ := fixture.call("POST", "/api/v1/attempts", map[string]any{
		"purpose": "terminal",
		"quickConnect": map[string]any{
			"hostname":     "127.0.0.1",
			"port":         22,
			"username":     "u",
			"authMode":     "password",
			"proxyCommand": "ssh -W %h:%p bastion",
		},
		"rows":        24,
		"cols":        80,
		"credentials": map[string]string{},
	}, 403)
	var attemptErr struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(attemptErrBody, &attemptErr); err != nil || attemptErr.Error.Code != "proxy_command_disabled" {
		test.Fatalf("expected proxy_command_disabled on quickConnect attempt, got %s err=%v", attemptErrBody, err)
	}

	identityErrBody, _ := fixture.call("POST", "/api/v1/attempts", map[string]any{
		"purpose": "terminal",
		"quickConnect": map[string]any{
			"hostname":     "127.0.0.1",
			"port":         22,
			"username":     "u",
			"authMode":     "key",
			"identityFile": "~/.ssh/id_ed25519",
		},
		"rows":        24,
		"cols":        80,
		"credentials": map[string]string{},
	}, 403)
	var identityErr struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(identityErrBody, &identityErr); err != nil || identityErr.Error.Code != "identity_file_disabled" {
		test.Fatalf("expected identity_file_disabled on quickConnect attempt, got %s err=%v", identityErrBody, err)
	}

	// Whitespace-only proxyCommand must not be rejected with proxy_command_disabled.
	closedPort := closedLoopbackPort(test)
	blankBody, _ := fixture.call("POST", "/api/v1/attempts", map[string]any{
		"purpose": "terminal",
		"quickConnect": map[string]any{
			"hostname":     "127.0.0.1",
			"port":         closedPort,
			"username":     "u",
			"authMode":     "password",
			"proxyCommand": "   ",
		},
		"rows":        24,
		"cols":        80,
		"credentials": map[string]string{},
	}, 202)
	var started struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(blankBody, &started); err == nil && started.ID != "" {
		req, _ := http.NewRequest(http.MethodDelete, fixture.server.URL+"/api/v1/attempts/"+started.ID, nil)
		req.Header.Set("X-CSRF-Token", fixture.csrf)
		if resp, err := fixture.client.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}
}

func TestRemoteTLSRequiresLoginAndDisablesLocalCapabilities(test *testing.T) {
	home := test.TempDir()
	test.Setenv("HOME", home)
	test.Setenv("USERPROFILE", home)
	store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	password := "owner-test-password"
	hash, err := auth.HashPassword(password)
	if err != nil {
		test.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	services, closeServices := bootstrap.Compose(ctx, store, bootstrap.Options{Remote: true, PasswordHash: hash, Keyring: &memoryKeyring{secrets: map[string]string{}}})
	defer closeServices()
	server := httptest.NewUnstartedServer(nil)
	origin := "https://" + server.Listener.Addr().String()
	handler, err := httpapi.New(httpapi.Config{Origin: origin, Remote: true, Version: "test"}, services, fstest.MapFS{})
	if err != nil {
		test.Fatal(err)
	}
	server.Config.Handler = handler
	server.StartTLS()
	defer server.Close()
	client := server.Client()
	client.Jar, _ = cookiejar.New(nil)
	fixture := &harness{test: test, server: server, client: client, auth: services.Auth, terminals: services.Terminals, services: services}
	fixture.call("GET", "/api/v1/hosts", nil, 401)
	fixture.call("POST", "/api/v1/auth/bootstrap", map[string]string{"token": "wrong"}, 401)
	fixture.call("POST", "/api/v1/auth/login", map[string]string{"password": "wrong"}, 401)
	body, headers := fixture.call("POST", "/api/v1/auth/login", map[string]string{"password": password}, 200)
	if got := headers.Get("Strict-Transport-Security"); got != "max-age=31536000; includeSubDomains" {
		test.Fatalf("remote HSTS mismatch: %q", got)
	}
	if csp := headers.Get("Content-Security-Policy"); !strings.Contains(csp, "connect-src 'self' wss://"+server.Listener.Addr().String()+";") {
		test.Fatalf("remote CSP connect-src not narrowed to origin host: %q", csp)
	}
	cookie := headers.Get("Set-Cookie")
	for _, required := range []string{"__Host-sshwb_session=", "Secure", "HttpOnly", "SameSite=Strict", "Path=/"} {
		if !strings.Contains(cookie, required) {
			test.Errorf("cookie lacks %s: %s", required, cookie)
		}
	}
	if !bytes.Contains(body, []byte(`"localFiles":false`)) || !bytes.Contains(body, []byte(`"agent":false`)) || !bytes.Contains(body, []byte(`"localTerminal":false`)) {
		test.Fatalf("remote capabilities not restricted: %s", body)
	}
	fixture.csrf = string(bytes.Split(bytes.Split(body, []byte(`"csrfToken":"`))[1], []byte(`"`))[0])
	fixture.call(http.MethodGet, "/api/v1/hosts", nil, 200)
	fixture.call("POST", "/api/v1/hosts", hostRequest("key", "127.0.0.1:22", "u", "key", map[string]any{"identityFile": "~/.ssh/id_ed25519"}), 403)
	proxyBody, _ := fixture.call("POST", "/api/v1/hosts", hostRequest("proxy", "127.0.0.1:22", "u", "password", map[string]any{"proxyCommand": "ssh -W %h:%p bastion"}), 403)
	var proxyErr struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(proxyBody, &proxyErr); err != nil || proxyErr.Error.Code != "proxy_command_disabled" {
		test.Fatalf("expected proxy_command_disabled on POST, got %s err=%v", proxyBody, err)
	}
	createdBody, _ := fixture.call("POST", "/api/v1/hosts", hostRequest("blank-proxy", "127.0.0.1:22", "u", "password", map[string]any{"proxyCommand": "   "}), 201)
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createdBody, &created); err != nil || created.ID == "" {
		test.Fatalf("expected created host id, got %s err=%v", createdBody, err)
	}
	fixture.call("POST", "/api/v1/hosts", hostRequest("no-proxy", "127.0.0.1:22", "u", "password", nil), 201)
	putProxyBody, _ := fixture.call("PUT", "/api/v1/hosts/"+created.ID, hostRequest("blank-proxy", "127.0.0.1:22", "u", "password", map[string]any{"proxyCommand": "nc %h %p"}), 403)
	proxyErr.Error.Code = ""
	if err := json.Unmarshal(putProxyBody, &proxyErr); err != nil || proxyErr.Error.Code != "proxy_command_disabled" {
		test.Fatalf("expected proxy_command_disabled on PUT, got %s err=%v", putProxyBody, err)
	}
	fixture.call("PUT", "/api/v1/hosts/"+created.ID, hostRequest("blank-proxy", "127.0.0.1:22", "u", "password", map[string]any{"proxyCommand": ""}), 200)
	fixture.call("POST", "/api/v1/imports/ssh-config/preview", map[string]string{"source": "local"}, 403)
	fixture.call("GET", "/api/v1/local-documents/anything", nil, 403)
	fixture.call("POST", "/api/v1/attempts", map[string]any{"purpose": "terminal", "hostId": "local:shell", "rows": 24, "cols": 80, "credentials": map[string]string{}}, 403)
	assertImportAndQuickConnectProxyBlocked(test, fixture)
}

func TestDirectOpenRejectsNonLoopbackHostAndKeepsCSPCompatible(test *testing.T) {
	origin := "http://127.0.0.1:8622"
	handler, err := httpapi.New(httpapi.Config{Origin: origin, RequireAuth: false, Version: "test"}, httpapi.Services{}, fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>Direct</title>")},
	})
	if err != nil {
		test.Fatal(err)
	}
	request := func(host, requestOrigin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, origin+"/", nil)
		req.Host = host
		if requestOrigin != "" {
			req.Header.Set("Origin", requestOrigin)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		return recorder
	}
	for _, host := range []string{"127.0.0.1:8622", "127.0.0.1", "localhost:8622", "localhost", "[::1]:8622"} {
		if recorder := request(host, ""); recorder.Code != http.StatusOK {
			test.Fatalf("loopback Host %q rejected: %d %s", host, recorder.Code, recorder.Body.String())
		}
	}
	for _, host := range []string{"evil.example", "evil.example:8622", "localhost.evil.example", "127.0.0.1.evil.example", "0.0.0.0:8622", ""} {
		recorder := request(host, "")
		if recorder.Code != http.StatusForbidden {
			test.Fatalf("non-loopback Host %q was not rejected: %d %s", host, recorder.Code, recorder.Body.String())
		}
		var problem struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &problem); err != nil || problem.Error.Code != "invalid_host_header" {
			test.Fatalf("unexpected rejection for Host %q: %s err=%v", host, recorder.Body.String(), err)
		}
	}
	if recorder := request("127.0.0.1:8622", "https://evil.example"); recorder.Code != http.StatusForbidden {
		test.Fatalf("cross-origin direct-open request not rejected: %d", recorder.Code)
	}
	if recorder := request("127.0.0.1:8622", origin); recorder.Code != http.StatusOK {
		test.Fatalf("same-origin direct-open request rejected: %d %s", recorder.Code, recorder.Body.String())
	}
	recorder := request("127.0.0.1:8622", "")
	if got := recorder.Header().Get("Strict-Transport-Security"); got != "" {
		test.Fatalf("non-remote response must not set HSTS: %q", got)
	}
	if csp := recorder.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "connect-src 'self' ws: wss:;") {
		test.Fatalf("non-remote CSP connect-src changed: %q", csp)
	}

	configured, err := httpapi.New(httpapi.Config{Origin: "http://workbench.internal:8622", DevOrigin: "http://127.0.0.1:5173", RequireAuth: false, Version: "test"}, httpapi.Services{}, fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>Configured</title>")},
	})
	if err != nil {
		test.Fatal(err)
	}
	for _, tc := range []struct {
		host   string
		origin string
		status int
	}{
		{host: "workbench.internal:8622", status: http.StatusOK},
		{host: "127.0.0.1:5173", origin: "http://127.0.0.1:5173", status: http.StatusOK},
		{host: "unconfigured.internal:8622", status: http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodGet, "http://workbench.internal:8622/", nil)
		req.Host = tc.host
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		configured.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			test.Fatalf("configured origin host=%q origin=%q: wanted %d, got %d %s", tc.host, tc.origin, tc.status, rec.Code, rec.Body.String())
		}
	}
}

func TestDisableLocalSSHBlocksImportAndQuickConnectProxyCommand(test *testing.T) {
	home := test.TempDir()
	test.Setenv("HOME", home)
	test.Setenv("USERPROFILE", home)
	store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	services, closeServices := bootstrap.Compose(ctx, store, bootstrap.Options{
		RequireAuth:     true,
		DisableLocalSSH: true,
		Keyring:         &memoryKeyring{secrets: map[string]string{}},
	})
	defer closeServices()
	server := httptest.NewUnstartedServer(nil)
	origin := "http://" + server.Listener.Addr().String()
	handler, err := httpapi.New(httpapi.Config{
		Origin:        origin,
		RequireAuth:   true,
		LocalFiles:    false,
		Agent:         false,
		LocalTerminal: false,
		Version:       "test",
	}, services, fstest.MapFS{})
	if err != nil {
		test.Fatal(err)
	}
	server.Config.Handler = handler
	server.Start()
	defer server.Close()
	client := server.Client()
	client.Jar, _ = cookiejar.New(nil)
	fixture := &harness{test: test, server: server, client: client, auth: services.Auth, terminals: services.Terminals, services: services}
	fixture.authorize()
	assertImportAndQuickConnectProxyBlocked(test, fixture)
}

func TestLocalModeAllowsSavingProxyCommand(test *testing.T) {
	fixture := newHarness(test)
	fixture.authorize()
	fixture.call("POST", "/api/v1/hosts", hostRequest("proxy", "127.0.0.1:22", "u", "password", map[string]any{"proxyCommand": "ssh -W %h:%p bastion"}), 201)
	cfg := "Host local-proxy\n    HostName 127.0.0.1\n    User u\n    ProxyCommand ssh -W %h:%p bastion\n"
	previewBody, _ := fixture.call("POST", "/api/v1/imports/ssh-config/preview", map[string]string{"source": "text", "content": cfg}, 200)
	if !bytes.Contains(previewBody, []byte(`"proxyCommand":"ssh -W %h:%p bastion"`)) || !bytes.Contains(previewBody, []byte(`"importable":true`)) {
		test.Fatalf("expected local mode preview to allow ProxyCommand, got %s", previewBody)
	}
	closedPort := closedLoopbackPort(test)
	attemptBody, _ := fixture.call("POST", "/api/v1/attempts", map[string]any{
		"purpose": "terminal",
		"quickConnect": map[string]any{
			"hostname":     "127.0.0.1",
			"port":         closedPort,
			"username":     "u",
			"authMode":     "password",
			"proxyCommand": "ssh -W %h:%p bastion",
		},
		"rows":        24,
		"cols":        80,
		"credentials": map[string]string{},
	}, 202)
	var started struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(attemptBody, &started); err == nil && started.ID != "" {
		req, _ := http.NewRequest(http.MethodDelete, fixture.server.URL+"/api/v1/attempts/"+started.ID, nil)
		req.Header.Set("X-CSRF-Token", fixture.csrf)
		if resp, err := fixture.client.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}
}
