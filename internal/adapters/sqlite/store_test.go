package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/credentials"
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
