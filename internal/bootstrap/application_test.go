package bootstrap

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"sshworkbench/internal/adapters/sqlite"
	"sshworkbench/internal/vault"
)

type memoryKeyring struct {
	mu      sync.Mutex
	secrets map[string]string
}

func (keyring *memoryKeyring) Get(service, account string) (string, error) {
	keyring.mu.Lock()
	defer keyring.mu.Unlock()
	secret, ok := keyring.secrets[service+"/"+account]
	if !ok {
		return "", errors.New("not found")
	}
	return secret, nil
}

func (keyring *memoryKeyring) Set(service, account, secret string) error {
	keyring.mu.Lock()
	defer keyring.mu.Unlock()
	keyring.secrets[service+"/"+account] = secret
	return nil
}

func (keyring *memoryKeyring) Delete(service, account string) error {
	keyring.mu.Lock()
	defer keyring.mu.Unlock()
	delete(keyring.secrets, service+"/"+account)
	return nil
}

func TestConfigurationValidation(test *testing.T) {
	for _, config := range []Config{
		{Listen: "0.0.0.0:8622", DataDir: "private", Remote: true},
		{Listen: "0.0.0.0:8622", DataDir: "private", Remote: true, Origin: "http://example.test", TLSCert: "cert.pem", TLSKey: "key.pem"},
		{Listen: "0.0.0.0:8622", DataDir: "private", Remote: true, Origin: "https://example.test", TLSCert: "cert.pem", TLSKey: "key.pem", DevOrigin: "http://127.0.0.1:5173"},
		{Listen: "0.0.0.0:8622", DataDir: "private"},
		{Listen: "[::]:8622", DataDir: "private"},
		{Listen: ":8622", DataDir: "private"},
		{Listen: "invalid", DataDir: "private"},
		{Listen: "127.0.0.1:8622", DataDir: ""},
	} {
		if err := config.Validate(); err == nil {
			test.Fatalf("accepted invalid config: %+v", config)
		} else if config.Listen == "0.0.0.0:8622" && !config.Remote && !config.Auth {
			if !strings.Contains(err.Error(), "--auth") || !strings.Contains(err.Error(), "--remote") {
				test.Fatalf("non-loopback rejection must mention --auth/--remote: %v", err)
			}
		}
	}
	for _, config := range []Config{
		{Listen: "127.0.0.1:8622", DataDir: "private"},
		{Listen: "[::1]:8622", DataDir: "private"},
		{Listen: "localhost:8622", DataDir: "private"},
		{Listen: "0.0.0.0:8622", DataDir: "private", Auth: true},
		{Listen: "[::]:8622", DataDir: "private", Auth: true},
	} {
		if err := config.Validate(); err != nil {
			test.Fatalf("rejected valid direct-open config %+v: %v", config, err)
		}
	}
}

func TestVaultLocksOnlyWhenLastActiveSessionRevoked(test *testing.T) {
	store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { _ = store.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	services, closeServices := Compose(ctx, store, Options{
		RequireAuth: true,
		Keyring:     &memoryKeyring{secrets: map[string]string{}},
	})
	test.Cleanup(cancel)
	test.Cleanup(closeServices)

	// Use ModePassword so Vault.Status reports the actual in-memory lock state
	// rather than transparently re-unlocking from the keyring.
	const masterPassword = "vault-test-password-123"
	if err := services.Vault.Setup(ctx, vault.ModePassword, masterPassword); err != nil {
		test.Fatal(err)
	}
	status, err := services.Vault.Status(ctx)
	if err != nil || !status.Unlocked {
		test.Fatalf("expected vault unlocked after setup, got %+v err=%v", status, err)
	}

	exchangeNew := func() string {
		test.Helper()
		bootstrap, err := services.Auth.IssueBootstrap()
		if err != nil {
			test.Fatal(err)
		}
		token, _, err := services.Auth.Exchange(bootstrap)
		if err != nil {
			test.Fatal(err)
		}
		return token
	}

	tok1 := exchangeNew()
	tok2 := exchangeNew()
	if services.Auth.ActiveSessionCount() != 2 {
		test.Fatalf("expected 2 active sessions, got %d", services.Auth.ActiveSessionCount())
	}

	services.Auth.Revoke(tok1)
	if services.Auth.ActiveSessionCount() != 1 {
		test.Fatalf("expected 1 active session after revoking tok1, got %d", services.Auth.ActiveSessionCount())
	}
	status, err = services.Vault.Status(ctx)
	if err != nil || !status.Unlocked {
		test.Fatalf("vault should stay unlocked while another session is active, got %+v err=%v", status, err)
	}

	services.Auth.Revoke(tok2)
	if services.Auth.ActiveSessionCount() != 0 {
		test.Fatalf("expected 0 active sessions after revoking tok2, got %d", services.Auth.ActiveSessionCount())
	}
	status, err = services.Vault.Status(ctx)
	if err != nil || status.Unlocked {
		test.Fatalf("vault should lock when last session is revoked, got %+v err=%v", status, err)
	}

	if err := services.Vault.Unlock(ctx, masterPassword); err != nil {
		test.Fatal(err)
	}
	_ = exchangeNew()
	_ = exchangeNew()
	services.Auth.LogoutAll()
	if services.Auth.ActiveSessionCount() != 0 {
		test.Fatalf("expected 0 active sessions after LogoutAll, got %d", services.Auth.ActiveSessionCount())
	}
	status, err = services.Vault.Status(ctx)
	if err != nil || status.Unlocked {
		test.Fatalf("vault should lock after LogoutAll, got %+v err=%v", status, err)
	}
}
