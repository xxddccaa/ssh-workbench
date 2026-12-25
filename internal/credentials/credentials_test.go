package credentials

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/vault"
)

type memoryRepository struct {
	mu           sync.Mutex
	items        map[string]Sealed
	order        []string
	listErr      error
	getErr       error
	putErr       error
	deleteErr    error
	deleteAllErr error
	listCalls    int
	putCalls     int
	deleteAllRan bool
}

func newMemoryRepository() *memoryRepository {
	return &memoryRepository{items: make(map[string]Sealed)}
}

func (r *memoryRepository) ListCredentialRecords(context.Context) ([]Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listCalls++
	if r.listErr != nil {
		return nil, r.listErr
	}
	records := make([]Record, 0, len(r.order))
	for _, id := range r.order {
		if item, ok := r.items[id]; ok {
			records = append(records, item.Record)
		}
	}
	return records, nil
}

func (r *memoryRepository) GetCredential(_ context.Context, id string) (Sealed, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.getErr != nil {
		return Sealed{}, r.getErr
	}
	item, ok := r.items[id]
	if !ok {
		return Sealed{}, fault.New(404, "credential_not_found", "凭据不存在。")
	}
	return Sealed{Record: item.Record, Secret: append([]byte(nil), item.Secret...)}, nil
}

func (r *memoryRepository) PutCredential(_ context.Context, item Sealed) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.putCalls++
	if r.putErr != nil {
		return r.putErr
	}
	if _, exists := r.items[item.ID]; !exists {
		r.order = append(r.order, item.ID)
	}
	r.items[item.ID] = Sealed{Record: item.Record, Secret: append([]byte(nil), item.Secret...)}
	return nil
}

func (r *memoryRepository) DeleteCredential(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deleteErr != nil {
		return r.deleteErr
	}
	if _, ok := r.items[id]; !ok {
		return fault.New(404, "credential_not_found", "凭据不存在。")
	}
	delete(r.items, id)
	return nil
}

func (r *memoryRepository) DeleteAllCredentials(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleteAllRan = true
	if r.deleteAllErr != nil {
		return r.deleteAllErr
	}
	r.items = make(map[string]Sealed)
	r.order = nil
	return nil
}

func (r *memoryRepository) seedCount(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("seed-%03d", i)
		r.items[id] = Sealed{Record: Record{ID: id, Label: id, Kind: "password"}}
		r.order = append(r.order, id)
	}
}

func (r *memoryRepository) swapSecret(targetID, sourceID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	target := r.items[targetID]
	target.Secret = append([]byte(nil), r.items[sourceID].Secret...)
	r.items[targetID] = target
}

type atomicMemoryRepository struct {
	*memoryRepository
	resetErr   error
	resetCalls int
}

func (r *atomicMemoryRepository) ResetCredentialsAndUnlinkHosts(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resetCalls++
	if r.resetErr != nil {
		return r.resetErr
	}
	r.items = make(map[string]Sealed)
	r.order = nil
	return nil
}

type fakeUnlinker struct {
	mu       sync.Mutex
	unlinked []string
	err      error
}

func (u *fakeUnlinker) Unlink(_ context.Context, id string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.unlinked = append(u.unlinked, id)
	return u.err
}

func (u *fakeUnlinker) calls() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.unlinked...)
}

type fakeVault struct {
	mu         sync.Mutex
	sealErr    error
	openErr    error
	resetErr   error
	openOutput []byte
	resetCalls int
	lastAAD    []byte
}

func (v *fakeVault) Seal(_ context.Context, plaintext, aad []byte) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.lastAAD = append([]byte(nil), aad...)
	if v.sealErr != nil {
		return nil, v.sealErr
	}
	out := make([]byte, len(aad)+1+len(plaintext))
	copy(out, aad)
	out[len(aad)] = '|'
	copy(out[len(aad)+1:], plaintext)
	return out, nil
}

func (v *fakeVault) Open(_ context.Context, sealed, aad []byte) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.lastAAD = append([]byte(nil), aad...)
	if v.openErr != nil {
		return nil, v.openErr
	}
	if v.openOutput != nil {
		return append([]byte(nil), v.openOutput...), nil
	}
	prefix := string(aad) + "|"
	if !strings.HasPrefix(string(sealed), prefix) {
		return nil, fault.New(422, "credential_unreadable", "保存的凭据无法解密，可能已损坏。")
	}
	return append([]byte(nil), sealed[len(prefix):]...), nil
}

func (v *fakeVault) Reset(context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.resetCalls++
	return v.resetErr
}

type memorySettings struct {
	mu   sync.Mutex
	data map[string]string
}

func (s *memorySettings) GetSetting(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data[key], nil
}

func (s *memorySettings) PutSetting(_ context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
	return nil
}

func (s *memorySettings) DeleteSetting(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, key)
	return nil
}

type memoryKeyring struct{}

func (memoryKeyring) Get(string, string) (string, error) { return "", errors.New("unused") }
func (memoryKeyring) Set(string, string, string) error   { return errors.New("unused") }
func (memoryKeyring) Delete(string, string) error        { return nil }

func newPasswordVault(t *testing.T) *vault.Vault {
	t.Helper()
	settings := &memorySettings{data: make(map[string]string)}
	v := vault.New(settings, memoryKeyring{})
	if err := v.Setup(context.Background(), vault.ModePassword, "correct horse battery staple"); err != nil {
		t.Fatalf("vault setup failed: %v", err)
	}
	return v
}

func faultCode(err error) string {
	var problem *fault.Error
	if errors.As(err, &problem) {
		return problem.Code
	}
	return ""
}

func TestCreateValidationTable(t *testing.T) {
	t.Parallel()
	validKey := "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----"
	cases := []struct {
		name     string
		label    string
		secret   connections.Credentials
		wantCode string
		wantKind string
		wantLbl  string
	}{
		{
			name:     "empty label",
			label:    "",
			secret:   connections.Credentials{Password: "pw"},
			wantCode: "invalid_credential_label",
		},
		{
			name:     "whitespace only label",
			label:    "  \t\n ",
			secret:   connections.Credentials{Password: "pw"},
			wantCode: "invalid_credential_label",
		},
		{
			name:     "label exceeds 80 runes",
			label:    strings.Repeat("密", 81),
			secret:   connections.Credentials{Password: "pw"},
			wantCode: "invalid_credential_label",
		},
		{
			name:     "label invalid utf8",
			label:    string([]byte{0xff, 0xfe}),
			secret:   connections.Credentials{Password: "pw"},
			wantCode: "invalid_credential_label",
		},
		{
			name:     "label contains null",
			label:    "prod\x00key",
			secret:   connections.Credentials{Password: "pw"},
			wantCode: "invalid_credential_label",
		},
		{
			name:     "label contains carriage return",
			label:    "prod\rkey",
			secret:   connections.Credentials{Password: "pw"},
			wantCode: "invalid_credential_label",
		},
		{
			name:     "label contains newline",
			label:    "prod\nkey",
			secret:   connections.Credentials{Password: "pw"},
			wantCode: "invalid_credential_label",
		},
		{
			name:     "empty password and private key with passphrase",
			label:    "passphrase-only",
			secret:   connections.Credentials{Passphrase: "secret"},
			wantCode: "empty_credential",
		},
		{
			name:     "password too large",
			label:    "big-pass",
			secret:   connections.Credentials{Password: strings.Repeat("p", 4097)},
			wantCode: "credentials_too_large",
		},
		{
			name:     "passphrase too large",
			label:    "big-phrase",
			secret:   connections.Credentials{PrivateKey: validKey, Passphrase: strings.Repeat("s", 4097)},
			wantCode: "credentials_too_large",
		},
		{
			name:     "private key too large",
			label:    "big-key",
			secret:   connections.Credentials{PrivateKey: "PRIVATE KEY" + strings.Repeat("k", 256*1024)},
			wantCode: "credentials_too_large",
		},
		{
			name:     "invalid private key missing marker",
			label:    "bad-key",
			secret:   connections.Credentials{PrivateKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA user@host"},
			wantCode: "invalid_private_key",
		},
		{
			name:     "valid 80 rune label and max password",
			label:    "  " + strings.Repeat("密", 80) + "  ",
			secret:   connections.Credentials{Password: strings.Repeat("p", 4096)},
			wantKind: "password",
			wantLbl:  strings.Repeat("密", 80),
		},
		{
			name:     "valid private key at exact size limit",
			label:    "exact-key",
			secret:   connections.Credentials{PrivateKey: "PRIVATE KEY" + strings.Repeat("k", 256*1024-len("PRIVATE KEY")), Passphrase: strings.Repeat("s", 4096)},
			wantKind: "key",
			wantLbl:  "exact-key",
		},
		{
			name:     "key kind takes precedence when both provided",
			label:    "both",
			secret:   connections.Credentials{Password: "pw", PrivateKey: validKey},
			wantKind: "key",
			wantLbl:  "both",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := newMemoryRepository()
			svc := New(&fakeVault{}, repo, &fakeUnlinker{})
			rec, err := svc.Create(context.Background(), tc.label, tc.secret)
			if tc.wantCode != "" {
				if err == nil {
					t.Fatalf("expected error %q, got nil", tc.wantCode)
				}
				if got := faultCode(err); got != tc.wantCode {
					t.Fatalf("expected code %q, got %q (%v)", tc.wantCode, got, err)
				}
				if repo.putCalls != 0 {
					t.Fatalf("expected no PutCredential calls on validation failure, got %d", repo.putCalls)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if rec.ID == "" || rec.CreatedAt.IsZero() {
				t.Fatalf("expected populated ID and CreatedAt, got %+v", rec)
			}
			if rec.Kind != tc.wantKind || rec.Label != tc.wantLbl {
				t.Fatalf("got kind=%q label=%q, want kind=%q label=%q", rec.Kind, rec.Label, tc.wantKind, tc.wantLbl)
			}
		})
	}
}

func TestCreateLimitAndErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("199 succeeds and 200 hits credential_limit", func(t *testing.T) {
		t.Parallel()
		repo := newMemoryRepository()
		repo.seedCount(199)
		svc := New(&fakeVault{}, repo, &fakeUnlinker{})

		if _, err := svc.Create(ctx, "item-200", connections.Credentials{Password: "pw"}); err != nil {
			t.Fatalf("expected 200th credential to succeed, got %v", err)
		}
		if _, err := svc.Create(ctx, "item-201", connections.Credentials{Password: "pw"}); faultCode(err) != "credential_limit" {
			t.Fatalf("expected credential_limit, got %v", err)
		}
	})

	t.Run("repository and vault errors propagate", func(t *testing.T) {
		t.Parallel()
		sentinel := errors.New("boom")

		repo := newMemoryRepository()
		repo.listErr = sentinel
		if _, err := New(&fakeVault{}, repo, &fakeUnlinker{}).Create(ctx, "lbl", connections.Credentials{Password: "pw"}); !errors.Is(err, sentinel) {
			t.Fatalf("expected listErr %v, got %v", sentinel, err)
		}

		repo = newMemoryRepository()
		v := &fakeVault{sealErr: sentinel}
		if _, err := New(v, repo, &fakeUnlinker{}).Create(ctx, "lbl", connections.Credentials{Password: "pw"}); !errors.Is(err, sentinel) {
			t.Fatalf("expected sealErr %v, got %v", sentinel, err)
		}
		if repo.putCalls != 0 {
			t.Fatalf("expected no put after seal failure, got %d", repo.putCalls)
		}

		repo = newMemoryRepository()
		repo.putErr = sentinel
		if _, err := New(&fakeVault{}, repo, &fakeUnlinker{}).Create(ctx, "lbl", connections.Credentials{Password: "pw"}); !errors.Is(err, sentinel) {
			t.Fatalf("expected putErr %v, got %v", sentinel, err)
		}
	})
}

func TestVaultRoundTripLockAADRedactionAndUnreadable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realVault := newPasswordVault(t)
	repo := newMemoryRepository()
	unlinker := &fakeUnlinker{}
	svc := New(realVault, repo, unlinker)

	pwSecret := connections.Credentials{Password: "super-secret-password-123"}
	keySecret := connections.Credentials{
		PrivateKey: "-----BEGIN OPENSSH PRIVATE KEY-----\nsuper-secret-key-body\n-----END OPENSSH PRIVATE KEY-----",
		Passphrase: "super-secret-passphrase",
	}

	pwRec, err := svc.Create(ctx, "prod-password", pwSecret)
	if err != nil {
		t.Fatalf("create password credential: %v", err)
	}
	keyID, err := svc.Remember(ctx, "prod-key", keySecret)
	if err != nil {
		t.Fatalf("remember key credential: %v", err)
	}
	if keyID == "" {
		t.Fatal("expected Remember to return non-empty ID")
	}

	// List and JSON serialization must never leak secrets.
	list, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 records, got %d", len(list))
	}
	encoded, err := json.Marshal(list)
	if err != nil {
		t.Fatalf("marshal list: %v", err)
	}
	for _, needle := range []string{pwSecret.Password, keySecret.PrivateKey, keySecret.Passphrase, "super-secret-key-body"} {
		if strings.Contains(string(encoded), needle) {
			t.Fatalf("list JSON leaked secret substring %q: %s", needle, encoded)
		}
	}

	// Resolve round-trips both password and key credentials.
	gotPW, err := svc.Resolve(ctx, pwRec.ID)
	if err != nil || gotPW != pwSecret {
		t.Fatalf("resolve password got %+v err=%v, want %+v", gotPW, err, pwSecret)
	}
	gotKey, err := svc.Resolve(ctx, keyID)
	if err != nil || gotKey != keySecret {
		t.Fatalf("resolve key got %+v err=%v, want %+v", gotKey, err, keySecret)
	}

	// AAD binding prevents cross-ID ciphertext substitution.
	repo.swapSecret(pwRec.ID, keyID)
	if _, err := svc.Resolve(ctx, pwRec.ID); faultCode(err) != "credential_unreadable" {
		t.Fatalf("expected credential_unreadable on cross-ID swap, got %v", err)
	}

	// Locked vault fails closed on both Resolve and Create.
	realVault.Lock()
	if _, err := svc.Resolve(ctx, keyID); faultCode(err) != "vault_locked" {
		t.Fatalf("expected vault_locked on Resolve, got %v", err)
	}
	if _, err := svc.Create(ctx, "while-locked", pwSecret); faultCode(err) != "vault_locked" {
		t.Fatalf("expected vault_locked on Create, got %v", err)
	}

	// Corrupted decrypted JSON returns 422 credential_unreadable.
	badRepo := newMemoryRepository()
	badVault := &fakeVault{}
	badSvc := New(badVault, badRepo, &fakeUnlinker{})
	rec, err := badSvc.Create(ctx, "corrupt", pwSecret)
	if err != nil {
		t.Fatalf("create corrupt: %v", err)
	}
	badVault.openOutput = []byte("{not-json")
	if _, err := badSvc.Resolve(ctx, rec.ID); faultCode(err) != "credential_unreadable" {
		t.Fatalf("expected credential_unreadable for bad JSON, got %v", err)
	}

	// Resolve propagates repository error.
	if _, err := badSvc.Resolve(ctx, "missing"); faultCode(err) != "credential_not_found" {
		t.Fatalf("expected credential_not_found, got %v", err)
	}
}

func TestDeleteUnlinkSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("deletes then unlinks", func(t *testing.T) {
		t.Parallel()
		repo := newMemoryRepository()
		unlinker := &fakeUnlinker{}
		svc := New(&fakeVault{}, repo, unlinker)
		rec, err := svc.Create(ctx, "db", connections.Credentials{Password: "pw"})
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.Delete(ctx, rec.ID); err != nil {
			t.Fatalf("delete failed: %v", err)
		}
		if got := unlinker.calls(); len(got) != 1 || got[0] != rec.ID {
			t.Fatalf("expected unlink(%s), got %v", rec.ID, got)
		}
	})

	t.Run("delete error skips unlink", func(t *testing.T) {
		t.Parallel()
		repo := newMemoryRepository()
		unlinker := &fakeUnlinker{}
		svc := New(&fakeVault{}, repo, unlinker)
		if err := svc.Delete(ctx, "missing"); faultCode(err) != "credential_not_found" {
			t.Fatalf("expected credential_not_found, got %v", err)
		}
		if got := unlinker.calls(); len(got) != 0 {
			t.Fatalf("expected no unlink on delete error, got %v", got)
		}
	})

	t.Run("unlink error propagates", func(t *testing.T) {
		t.Parallel()
		sentinel := errors.New("unlink failed")
		repo := newMemoryRepository()
		unlinker := &fakeUnlinker{err: sentinel}
		svc := New(&fakeVault{}, repo, unlinker)
		rec, err := svc.Create(ctx, "db", connections.Credentials{Password: "pw"})
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.Delete(ctx, rec.ID); !errors.Is(err, sentinel) {
			t.Fatalf("expected unlink error %v, got %v", sentinel, err)
		}
	})
}

func TestResetAtomicAndFallbackPaths(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sentinel := errors.New("reset failure")

	t.Run("atomic resetter happy path", func(t *testing.T) {
		t.Parallel()
		base := newMemoryRepository()
		repo := &atomicMemoryRepository{memoryRepository: base}
		v := &fakeVault{}
		unlinker := &fakeUnlinker{}
		svc := New(v, repo, unlinker)
		if _, err := svc.Create(ctx, "a", connections.Credentials{Password: "pw"}); err != nil {
			t.Fatal(err)
		}
		base.listCalls = 0
		if err := svc.Reset(ctx); err != nil {
			t.Fatalf("atomic reset failed: %v", err)
		}
		if v.resetCalls != 1 || repo.resetCalls != 1 {
			t.Fatalf("expected vault.Reset=1 atomicReset=1, got %d %d", v.resetCalls, repo.resetCalls)
		}
		if base.listCalls != 0 || base.deleteAllRan || len(unlinker.calls()) != 0 {
			t.Fatalf("atomic reset should not invoke fallback steps: list=%d deleteAll=%v unlinks=%v", base.listCalls, base.deleteAllRan, unlinker.calls())
		}
	})

	t.Run("atomic resetter stops when vault reset fails", func(t *testing.T) {
		t.Parallel()
		repo := &atomicMemoryRepository{memoryRepository: newMemoryRepository()}
		v := &fakeVault{resetErr: sentinel}
		if err := New(v, repo, &fakeUnlinker{}).Reset(ctx); !errors.Is(err, sentinel) {
			t.Fatalf("expected vault reset error, got %v", err)
		}
		if repo.resetCalls != 0 {
			t.Fatalf("expected atomic reset skipped when vault reset fails")
		}
	})

	t.Run("atomic resetter propagates repo error", func(t *testing.T) {
		t.Parallel()
		repo := &atomicMemoryRepository{memoryRepository: newMemoryRepository(), resetErr: sentinel}
		if err := New(&fakeVault{}, repo, &fakeUnlinker{}).Reset(ctx); !errors.Is(err, sentinel) {
			t.Fatalf("expected atomic reset error, got %v", err)
		}
	})

	t.Run("fallback reset unlinks every stored credential", func(t *testing.T) {
		t.Parallel()
		repo := newMemoryRepository()
		v := &fakeVault{}
		unlinker := &fakeUnlinker{}
		svc := New(v, repo, unlinker)
		r1, err := svc.Create(ctx, "one", connections.Credentials{Password: "1"})
		if err != nil {
			t.Fatal(err)
		}
		r2, err := svc.Create(ctx, "two", connections.Credentials{Password: "2"})
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.Reset(ctx); err != nil {
			t.Fatalf("fallback reset failed: %v", err)
		}
		if v.resetCalls != 1 || !repo.deleteAllRan {
			t.Fatalf("expected vault reset and DeleteAllCredentials")
		}
		got := unlinker.calls()
		if len(got) != 2 || got[0] != r1.ID || got[1] != r2.ID {
			t.Fatalf("expected unlinked [%s %s], got %v", r1.ID, r2.ID, got)
		}
	})

	t.Run("fallback reset error propagation", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name  string
			setup func(*memoryRepository, *fakeVault, *fakeUnlinker)
		}{
			{
				name:  "list error",
				setup: func(r *memoryRepository, _ *fakeVault, _ *fakeUnlinker) { r.listErr = sentinel },
			},
			{
				name:  "vault reset error",
				setup: func(_ *memoryRepository, v *fakeVault, _ *fakeUnlinker) { v.resetErr = sentinel },
			},
			{
				name:  "delete all error",
				setup: func(r *memoryRepository, _ *fakeVault, _ *fakeUnlinker) { r.deleteAllErr = sentinel },
			},
			{
				name:  "unlink error",
				setup: func(_ *memoryRepository, _ *fakeVault, u *fakeUnlinker) { u.err = sentinel },
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				repo := newMemoryRepository()
				repo.seedCount(1)
				v := &fakeVault{}
				u := &fakeUnlinker{}
				tc.setup(repo, v, u)
				if err := New(v, repo, u).Reset(ctx); !errors.Is(err, sentinel) {
					t.Fatalf("expected %v, got %v", sentinel, err)
				}
			})
		}
	})
}

func TestConcurrentAccessRaceFree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newMemoryRepository()
	unlinker := &fakeUnlinker{}
	svc := New(&fakeVault{}, repo, unlinker)

	const workers = 12
	const perWorker = 5
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				label := fmt.Sprintf("w%d-c%d", worker, i)
				secret := connections.Credentials{Password: fmt.Sprintf("pw-%d-%d", worker, i)}
				rec, err := svc.Create(ctx, label, secret)
				if err != nil {
					errCh <- err
					return
				}
				if _, err := svc.List(ctx); err != nil {
					errCh <- err
					return
				}
				got, err := svc.Resolve(ctx, rec.ID)
				if err != nil || got != secret {
					errCh <- fmt.Errorf("resolve mismatch: %+v %v", got, err)
					return
				}
				if err := svc.Delete(ctx, rec.ID); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent error: %v", err)
	}
	remaining, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("list after concurrency: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("expected 0 remaining credentials, got %d", len(remaining))
	}
	if got := len(unlinker.calls()); got != workers*perWorker {
		t.Fatalf("expected %d unlink calls, got %d", workers*perWorker, got)
	}
}
