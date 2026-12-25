package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/credentials"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/hosts"
)

func TestProfilesPersistWithoutSecretsAndPinsCannotBeReplaced(test *testing.T) {
	directory := filepath.Join(test.TempDir(), "private")
	store, err := Open(directory)
	if err != nil {
		test.Fatal(err)
	}
	service := hosts.New(store)
	profile, err := service.Save(context.Background(), "", hosts.Profile{Name: "中文主机", Hostname: "example.test", Username: "user"})
	if err != nil {
		test.Fatal(err)
	}
	key := connections.KnownKey{Address: profile.Address(), PublicKey: []byte{1}, Algorithm: "ssh-ed25519", Fingerprint: "first"}
	if err := store.AddKnownKey(context.Background(), key); err != nil {
		test.Fatal(err)
	}
	key.PublicKey = []byte{2}
	if err := store.AddKnownKey(context.Background(), key); err == nil {
		test.Fatal("replaced an existing host key")
	}
	store.Close()
	store, err = Open(directory)
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	loaded, err := store.GetHost(context.Background(), profile.ID)
	if err != nil || loaded.Name != profile.Name || loaded.Port != 22 {
		test.Fatalf("profile did not round-trip: %+v %v", loaded, err)
	}
}

func TestListCredentialRecordsAndAtomicReset(test *testing.T) {
	store, err := Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	sealed := credentials.Sealed{
		Record: credentials.Record{ID: "cred-1", Label: "prod key", Kind: "key", CreatedAt: time.Now().UTC()},
		Secret: []byte("huge-encrypted-blob"),
	}
	if err := store.PutCredential(ctx, sealed); err != nil {
		test.Fatal(err)
	}
	records, err := store.ListCredentialRecords(ctx)
	if err != nil || len(records) != 1 || records[0].ID != "cred-1" || records[0].Label != "prod key" {
		test.Fatalf("unexpected credential records: %+v %v", records, err)
	}
	hostService := hosts.New(store)
	savedHost, err := hostService.Save(ctx, "", hosts.Profile{
		Name:         "prod",
		Hostname:     "prod.internal",
		Username:     "ops",
		AuthMode:     hosts.AuthKey,
		CredentialID: "cred-1",
	})
	if err != nil {
		test.Fatal(err)
	}
	if err := store.ResetCredentialsAndUnlinkHosts(ctx); err != nil {
		test.Fatal(err)
	}
	afterCreds, err := store.ListCredentialRecords(ctx)
	if err != nil || len(afterCreds) != 0 {
		test.Fatalf("expected 0 credentials after reset, got %+v %v", afterCreds, err)
	}
	afterHost, err := store.GetHost(ctx, savedHost.ID)
	if err != nil || afterHost.CredentialID != "" {
		test.Fatalf("expected host credentialId cleared atomically, got %+v %v", afterHost, err)
	}
}

func TestKnownKeysListDeleteAndRetrust(test *testing.T) {
	store, err := Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	empty, err := store.ListKnownKeys(ctx)
	if err != nil || empty == nil || len(empty) != 0 {
		test.Fatalf("expected empty non-nil known keys slice, got %#v %v", empty, err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	inputs := []connections.KnownKey{
		{Address: "z.example:22", Algorithm: "ssh-ed25519", Fingerprint: "SHA256:z", PublicKey: []byte{3}, TrustedAt: now},
		{Address: "[::1]:2222", Algorithm: "ssh-ed25519", Fingerprint: "SHA256:v6", PublicKey: []byte{2}, TrustedAt: now},
		{Address: "a.example:22", Algorithm: "ecdsa-sha2-nistp256", Fingerprint: "SHA256:a", PublicKey: []byte{1}, TrustedAt: now},
	}
	for _, key := range inputs {
		if err := store.AddKnownKey(ctx, key); err != nil {
			test.Fatal(err)
		}
	}

	listed, err := store.ListKnownKeys(ctx)
	if err != nil || len(listed) != 3 {
		test.Fatalf("expected 3 known keys, got %+v %v", listed, err)
	}
	wantOrder := []string{"[::1]:2222", "a.example:22", "z.example:22"}
	for idx, want := range wantOrder {
		if listed[idx].Address != want {
			test.Fatalf("index %d: wanted %q, got %q", idx, want, listed[idx].Address)
		}
		if !listed[idx].TrustedAt.Equal(now) {
			test.Fatalf("index %d: trustedAt mismatch: got %v want %v", idx, listed[idx].TrustedAt, now)
		}
	}

	missing := fault.As(store.DeleteKnownKey(ctx, "missing:22"))
	if missing.Status != 404 || missing.Code != "known_key_not_found" {
		test.Fatalf("expected 404 known_key_not_found, got %+v", missing)
	}

	if err := store.DeleteKnownKey(ctx, "[::1]:2222"); err != nil {
		test.Fatal(err)
	}
	if err := store.DeleteKnownKey(ctx, "a.example:22"); err != nil {
		test.Fatal(err)
	}
	if known, err := store.GetKnownKey(ctx, "a.example:22"); err != nil || known != nil {
		test.Fatalf("expected deleted known key to be gone, got %+v %v", known, err)
	}

	retrusted := connections.KnownKey{Address: "a.example:22", Algorithm: "ssh-ed25519", Fingerprint: "SHA256:a-new", PublicKey: []byte{9}, TrustedAt: now}
	if err := store.AddKnownKey(ctx, retrusted); err != nil {
		test.Fatalf("expected re-trust after delete to succeed: %v", err)
	}
	after, err := store.GetKnownKey(ctx, "a.example:22")
	if err != nil || after == nil || after.Fingerprint != "SHA256:a-new" {
		test.Fatalf("unexpected re-trusted key: %+v %v", after, err)
	}
}
