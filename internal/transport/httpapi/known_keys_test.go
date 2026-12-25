package httpapi_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"sshworkbench/internal/connections"
	"sshworkbench/tests/fixtures/sshserver"
)

func TestKnownKeysAuthCSRFValidationAndLifecycle(test *testing.T) {
	fixture := newHarness(test)

	fixture.call("GET", "/api/v1/known-keys", nil, 401)
	fixture.call("DELETE", "/api/v1/known-keys?address=example.test:22", nil, 401)

	fixture.authorize()

	emptyBody, _ := fixture.call("GET", "/api/v1/known-keys", nil, 200)
	if strings.TrimSpace(string(emptyBody)) != "[]" {
		test.Fatalf("expected empty JSON array [], got %s", emptyBody)
	}

	req, err := http.NewRequest("DELETE", fixture.server.URL+"/api/v1/known-keys?address=example.test:22", nil)
	if err != nil {
		test.Fatal(err)
	}
	req.Header.Set("Origin", fixture.server.URL)
	resp, err := fixture.client.Do(req)
	if err != nil {
		test.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		test.Fatalf("expected 403 without CSRF token, got %d", resp.StatusCode)
	}

	missingBody, _ := fixture.call("DELETE", "/api/v1/known-keys", nil, 400)
	if !strings.Contains(string(missingBody), `"invalid_address"`) {
		test.Fatalf("expected invalid_address for missing query param, got %s", missingBody)
	}
	blankBody, _ := fixture.call("DELETE", "/api/v1/known-keys?address=%20%20", nil, 400)
	if !strings.Contains(string(blankBody), `"invalid_address"`) {
		test.Fatalf("expected invalid_address for blank query param, got %s", blankBody)
	}

	notFoundBody, _ := fixture.call("DELETE", "/api/v1/known-keys?address="+url.QueryEscape("missing.example:22"), nil, 404)
	if !strings.Contains(string(notFoundBody), `"known_key_not_found"`) {
		test.Fatalf("expected known_key_not_found, got %s", notFoundBody)
	}

	// Verify IPv6 [host]:port round-trip via query parameter escaping.
	ipv6Addr := "[::1]:2222"
	if err := fixture.services.Trust.Accept(context.Background(), connections.KnownKey{
		Address:     ipv6Addr,
		Algorithm:   "ssh-ed25519",
		Fingerprint: "SHA256:ipv6fixture",
		PublicKey:   []byte{1, 2, 3},
	}); err != nil {
		test.Fatal(err)
	}
	ipv6Listed, _ := fixture.call("GET", "/api/v1/known-keys", nil, 200)
	if !strings.Contains(string(ipv6Listed), `"address":"[::1]:2222"`) {
		test.Fatalf("expected IPv6 known key in list, got %s", ipv6Listed)
	}
	if strings.Contains(string(ipv6Listed), "publicKey") || strings.Contains(string(ipv6Listed), "public_key") {
		test.Fatalf("known key JSON leaked public key bytes: %s", ipv6Listed)
	}
	fixture.call("DELETE", "/api/v1/known-keys?address="+url.QueryEscape(ipv6Addr), nil, 204)

	remote, err := sshserver.Start("")
	if err != nil {
		test.Fatal(err)
	}
	defer remote.Close()
	_, portText, _ := net.SplitHostPort(remote.Address())
	port, _ := strconv.Atoi(portText)
	terminal := fixture.open(map[string]any{
		"purpose":      "terminal",
		"quickConnect": map[string]any{"hostname": "127.0.0.1", "port": port, "username": sshserver.Username, "authMode": "password"},
		"rows":         24,
		"cols":         80,
		"credentials":  connections.Credentials{Password: sshserver.Password},
	}, "target")
	fixture.call("DELETE", "/api/v1/terminals/"+terminal.ID, nil, 204)

	listedBody, _ := fixture.call("GET", "/api/v1/known-keys", nil, 200)
	if strings.Contains(string(listedBody), "publicKey") || strings.Contains(string(listedBody), "public_key") {
		test.Fatalf("known key JSON leaked public key bytes: %s", listedBody)
	}
	var keys []connections.KnownKey
	if err := json.Unmarshal(listedBody, &keys); err != nil {
		test.Fatal(err)
	}
	if len(keys) != 1 || keys[0].Address != remote.Address() || !strings.HasPrefix(keys[0].Fingerprint, "SHA256:") || keys[0].Algorithm == "" || keys[0].TrustedAt.IsZero() {
		test.Fatalf("unexpected known keys: %+v", keys)
	}

	fixture.call("DELETE", "/api/v1/known-keys?address="+url.QueryEscape(remote.Address()), nil, 204)
	afterBody, _ := fixture.call("GET", "/api/v1/known-keys", nil, 200)
	if strings.TrimSpace(string(afterBody)) != "[]" {
		test.Fatalf("expected empty list after delete, got %s", afterBody)
	}
}

func TestKnownKeyChangedBlocksUntilDeletedThenRecovers(test *testing.T) {
	fixture := newHarness(test)
	fixture.authorize()

	firstServer, err := sshserver.Start("")
	if err != nil {
		test.Fatal(err)
	}
	addr := firstServer.Address()
	_, portText, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portText)
	reqPayload := map[string]any{
		"purpose":      "terminal",
		"quickConnect": map[string]any{"hostname": "127.0.0.1", "port": port, "username": sshserver.Username, "authMode": "password"},
		"rows":         24,
		"cols":         80,
		"credentials":  connections.Credentials{Password: sshserver.Password},
	}

	firstTerminal := fixture.open(reqPayload, "target")
	fixture.call("DELETE", "/api/v1/terminals/"+firstTerminal.ID, nil, 204)
	firstServer.Close()

	listBefore, _ := fixture.call("GET", "/api/v1/known-keys", nil, 200)
	var beforeKeys []connections.KnownKey
	if err := json.Unmarshal(listBefore, &beforeKeys); err != nil || len(beforeKeys) != 1 {
		test.Fatalf("expected 1 trusted key before rebuild, got %s (%v)", listBefore, err)
	}
	oldFingerprint := beforeKeys[0].Fingerprint

	// Simulate a rebuilt server presenting a different host key at the exact same address.
	secondServer, err := sshserver.Start(addr)
	if err != nil {
		test.Fatalf("could not restart fixture on %s: %v", addr, err)
	}
	defer secondServer.Close()

	failed := fixture.run(reqPayload, func(prompt connections.Prompt) (bool, []string) {
		test.Fatalf("changed host key must fail closed without prompting, got %+v", prompt)
		return false, nil
	})
	if failed.State != "failed" || failed.Error == nil || failed.Error.Code != "host_key_changed" {
		test.Fatalf("expected 409 host_key_changed failure, got %+v", failed)
	}
	details, ok := failed.Error.Details.(map[string]any)
	if !ok {
		test.Fatalf("expected structured details map, got %#v", failed.Error.Details)
	}
	newFingerprint, _ := details["fingerprint"].(string)
	previousFingerprint, _ := details["previousFingerprint"].(string)
	detailAddr, _ := details["address"].(string)
	if detailAddr != addr || previousFingerprint != oldFingerprint || !strings.HasPrefix(newFingerprint, "SHA256:") || newFingerprint == oldFingerprint {
		test.Fatalf("unexpected host_key_changed details: %#v (old=%q addr=%q)", details, oldFingerprint, addr)
	}

	// Ensure the old key was NOT silently overwritten.
	listStillOld, _ := fixture.call("GET", "/api/v1/known-keys", nil, 200)
	var stillOldKeys []connections.KnownKey
	if err := json.Unmarshal(listStillOld, &stillOldKeys); err != nil || len(stillOldKeys) != 1 || stillOldKeys[0].Fingerprint != oldFingerprint {
		test.Fatalf("expected old fingerprint preserved after failure, got %s (%v)", listStillOld, err)
	}

	fixture.call("DELETE", "/api/v1/known-keys?address="+url.QueryEscape(addr), nil, 204)

	// Reconnect must go through the normal explicit host-key confirmation prompt.
	recovered := fixture.run(reqPayload, func(prompt connections.Prompt) (bool, []string) {
		if prompt.Kind != connections.PromptHostKey || prompt.Fingerprint != newFingerprint {
			test.Fatalf("expected host-key prompt with new fingerprint %q, got %+v", newFingerprint, prompt)
		}
		return true, nil
	})
	if recovered.State != "connected" || recovered.Result.Terminal == nil {
		test.Fatalf("expected reconnect to succeed after removing old key, got %+v", recovered)
	}
	fixture.call("DELETE", "/api/v1/terminals/"+recovered.Result.Terminal.ID, nil, 204)

	listAfter, _ := fixture.call("GET", "/api/v1/known-keys", nil, 200)
	var afterKeys []connections.KnownKey
	if err := json.Unmarshal(listAfter, &afterKeys); err != nil || len(afterKeys) != 1 || afterKeys[0].Fingerprint != newFingerprint {
		test.Fatalf("expected updated fingerprint after explicit re-trust, got %s (%v)", listAfter, err)
	}
}
