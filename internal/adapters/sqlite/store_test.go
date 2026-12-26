package sqlite

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

func TestBuildDSNAndPRAGMAsPersistAcrossReconnect(test *testing.T) {
	ctx := context.Background()

	memDSN := buildDSN(":memory:")
	if !strings.HasPrefix(memDSN, "file::memory:?") {
		test.Fatalf("unexpected memory DSN: %q", memDSN)
	}
	memDB, err := sql.Open("sqlite", memDSN)
	if err != nil {
		test.Fatal(err)
	}
	defer memDB.Close()
	memDB.SetMaxOpenConns(1)
	if err := memDB.PingContext(ctx); err != nil {
		test.Fatal(err)
	}
	memDB.SetMaxIdleConns(0)
	memConn, err := memDB.Conn(ctx)
	if err != nil {
		test.Fatal(err)
	}
	assertConnectionPRAGMAs(test, ctx, memConn, "memory")
	memConn.Close()

	winDSN := buildDSN("C:/data/a #b?c%20d/中文/workbench.db")
	parsedWinDSN, parseErr := url.Parse(winDSN)
	if parseErr != nil {
		test.Fatalf("windows DSN did not parse: %v (dsn %q)", parseErr, winDSN)
	}
	if parsedWinDSN.Scheme != "file" || parsedWinDSN.Path != "/C:/data/a #b?c%20d/中文/workbench.db" || parsedWinDSN.RawQuery != dsnPragmas {
		test.Fatalf("windows DSN did not encode path or query properly: %q (path=%q query=%q)", winDSN, parsedWinDSN.Path, parsedWinDSN.RawQuery)
	}
	if !strings.HasPrefix(winDSN, "file:///C:/") || strings.Contains(winDSN, " ") || strings.Contains(winDSN, "#") || strings.Contains(winDSN, "%20d") {
		test.Fatalf("windows DSN did not encode special characters properly: %q", winDSN)
	}

	directoryName := "sqlite dir #1?q=2%20中文"
	if runtime.GOOS == "windows" {
		// Windows forbids '?' in real directory names; buildDSN coverage above
		// still exercises '?' encoding on every platform.
		directoryName = "sqlite dir #1 %20 中文"
	}
	directory := filepath.Join(test.TempDir(), directoryName)
	store, err := Open(directory)
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()

	hostService := hosts.New(store)
	saved, err := hostService.Save(ctx, "", hosts.Profile{
		Name:     "特殊路径主机",
		Hostname: "special.internal",
		Username: "ops",
	})
	if err != nil {
		test.Fatal(err)
	}
	loaded, err := store.GetHost(ctx, saved.ID)
	if err != nil || loaded.Name != saved.Name {
		test.Fatalf("round-trip failed on special path: %+v %v", loaded, err)
	}

	entries, err := os.ReadDir(directory)
	if err != nil {
		test.Fatal(err)
	}
	var foundDB bool
	for _, entry := range entries {
		name := entry.Name()
		if name == "workbench.db" {
			foundDB = true
			continue
		}
		if name != "workbench.db-wal" && name != "workbench.db-shm" {
			test.Fatalf("unexpected file created in special-path directory: %q", name)
		}
	}
	if !foundDB {
		test.Fatal("expected workbench.db to be created in special-path directory")
	}

	// Force connection pool to close the connection used by migrate(), then
	// verify newly established connections inherit every DSN PRAGMA.
	store.database.SetMaxIdleConns(0)
	for attempt := 1; attempt <= 2; attempt++ {
		conn, err := store.database.Conn(ctx)
		if err != nil {
			test.Fatalf("attempt %d: open fresh conn: %v", attempt, err)
		}
		assertConnectionPRAGMAs(test, ctx, conn, "wal")
		if err := conn.Close(); err != nil {
			test.Fatalf("attempt %d: close fresh conn: %v", attempt, err)
		}
	}
}

func assertConnectionPRAGMAs(test *testing.T, ctx context.Context, conn *sql.Conn, wantJournalMode string) {
	test.Helper()
	var busyTimeout, foreignKeys, synchronous int
	var journalMode string
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		test.Fatalf("query busy_timeout: %v", err)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		test.Fatalf("query foreign_keys: %v", err)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		test.Fatalf("query journal_mode: %v", err)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		test.Fatalf("query synchronous: %v", err)
	}
	if busyTimeout != 5000 || foreignKeys != 1 || journalMode != wantJournalMode || synchronous != 1 {
		test.Fatalf(
			"unexpected PRAGMAs: busy_timeout=%d foreign_keys=%d journal_mode=%q synchronous=%d (want 5000, 1, %q, 1)",
			busyTimeout, foreignKeys, journalMode, synchronous, wantJournalMode,
		)
	}
}

func TestMarkHostUsedAtomicAndDoesNotOverwriteConcurrentEdits(test *testing.T) {
	store, err := Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	hostService := hosts.New(store)

	saved, err := hostService.Save(ctx, "", hosts.Profile{
		Name:         "initial",
		Hostname:     "initial.internal",
		Port:         22,
		Username:     "ops",
		AuthMode:     hosts.AuthKey,
		Group:        "alpha",
		Color:        "teal",
		CredentialID: "cred-1",
	})
	if err != nil {
		test.Fatal(err)
	}

	// Missing host ID must be a silent no-op.
	if err := store.MarkHostUsed(ctx, "missing-host", time.Now().UTC()); err != nil {
		test.Fatalf("expected missing host MarkHostUsed to be nil, got %v", err)
	}

	// Deterministic check: explicit edit followed by MarkHostUsed must keep
	// every edited field and store the exact RFC3339Nano UTC timestamp.
	edited := saved
	edited.Name = "edited"
	edited.Hostname = "edited.internal"
	edited.Port = 2222
	edited.Group = "beta"
	edited.Color = "amber"
	edited.CredentialID = "cred-2"
	if err := store.PutHost(ctx, edited); err != nil {
		test.Fatal(err)
	}
	usedAt := time.Date(2026, 12, 26, 1, 2, 3, 123456789, time.FixedZone("CST", 8*3600))
	if err := store.MarkHostUsed(ctx, saved.ID, usedAt); err != nil {
		test.Fatal(err)
	}
	after, err := store.GetHost(ctx, saved.ID)
	if err != nil {
		test.Fatal(err)
	}
	if after.LastUsedAt == nil || !after.LastUsedAt.Equal(usedAt) {
		test.Fatalf("expected lastUsedAt=%v, got %v", usedAt.UTC(), after.LastUsedAt)
	}
	if after.Name != edited.Name || after.Hostname != edited.Hostname || after.Port != edited.Port ||
		after.Group != edited.Group || after.Color != edited.Color || after.CredentialID != edited.CredentialID {
		test.Fatalf("MarkHostUsed overwrote host fields: got %+v want %+v", after, edited)
	}

	// Concurrent stress: MarkUsed continuously races against PutHost updates.
	const iterations = 60
	var waitGroup sync.WaitGroup
	waitGroup.Add(2)
	doneEditing := make(chan struct{})
	go func() {
		defer waitGroup.Done()
		for i := 0; i < iterations; i++ {
			hostService.MarkUsed(ctx, saved.ID)
		}
		<-doneEditing
		hostService.MarkUsed(ctx, saved.ID)
	}()
	final := edited
	final.Name = "final-name"
	final.Hostname = "final.internal"
	final.Port = 22022
	final.Group = "prod"
	final.Color = "rose"
	final.CredentialID = "cred-final"
	go func() {
		defer waitGroup.Done()
		for i := 0; i < iterations; i++ {
			step := edited
			step.Port = 2300 + i
			step.Group = "rolling"
			if err := store.PutHost(ctx, step); err != nil {
				test.Errorf("concurrent PutHost step %d failed: %v", i, err)
			}
		}
		if err := store.PutHost(ctx, final); err != nil {
			test.Errorf("final PutHost failed: %v", err)
		}
		close(doneEditing)
	}()
	waitGroup.Wait()

	refreshed, err := store.GetHost(ctx, saved.ID)
	if err != nil {
		test.Fatal(err)
	}
	if refreshed.LastUsedAt == nil {
		test.Fatal("expected lastUsedAt to be set after concurrent MarkUsed")
	}
	if refreshed.Name != final.Name || refreshed.Hostname != final.Hostname || refreshed.Port != final.Port ||
		refreshed.Group != final.Group || refreshed.Color != final.Color || refreshed.CredentialID != final.CredentialID {
		test.Fatalf("concurrent MarkUsed overwrote final host fields: got %+v want %+v", refreshed, final)
	}
}

type noopVault struct{}

func (noopVault) Seal(_ context.Context, plaintext, _ []byte) ([]byte, error) { return plaintext, nil }
func (noopVault) Open(_ context.Context, sealed, _ []byte) ([]byte, error)    { return sealed, nil }
func (noopVault) Reset(context.Context) error                                 { return nil }

type failUnlinker struct{ test *testing.T }

func (u failUnlinker) Unlink(_ context.Context, identifier string) error {
	u.test.Fatalf("expected atomic delete path without fallback Unlink(%q)", identifier)
	return nil
}

func TestDeleteCredentialAndUnlinkHostsAtomically(test *testing.T) {
	store, err := Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, item := range []credentials.Sealed{
		{Record: credentials.Record{ID: "cred-1", Label: "primary", Kind: "key", CreatedAt: now}, Secret: []byte("secret-1")},
		{Record: credentials.Record{ID: "cred-2", Label: "secondary", Kind: "password", CreatedAt: now}, Secret: []byte("secret-2")},
	} {
		if err := store.PutCredential(ctx, item); err != nil {
			test.Fatal(err)
		}
	}

	hostService := hosts.New(store)
	hostA, err := hostService.Save(ctx, "", hosts.Profile{
		Name: "host-a", Hostname: "a.internal", Port: 2222, Username: "ops",
		AuthMode: hosts.AuthKey, Group: "prod", Color: "amber", CredentialID: "cred-1",
	})
	if err != nil {
		test.Fatal(err)
	}
	if err := store.MarkHostUsed(ctx, hostA.ID, now); err != nil {
		test.Fatal(err)
	}
	hostB, err := hostService.Save(ctx, "", hosts.Profile{
		Name: "host-b", Hostname: "b.internal", Username: "ops",
		AuthMode: hosts.AuthKey, CredentialID: "cred-1",
	})
	if err != nil {
		test.Fatal(err)
	}
	hostC, err := hostService.Save(ctx, "", hosts.Profile{
		Name: "host-c", Hostname: "c.internal", Username: "ops",
		AuthMode: hosts.AuthPassword, CredentialID: "cred-2",
	})
	if err != nil {
		test.Fatal(err)
	}

	missing := fault.As(store.DeleteCredentialAndUnlinkHosts(ctx, "missing-cred"))
	if missing.Status != 404 || missing.Code != "credential_not_found" {
		test.Fatalf("expected 404 credential_not_found, got %+v", missing)
	}

	// Simulate an unlink failure mid-transaction and assert both credential and
	// host links roll back cleanly.
	if _, err := store.database.ExecContext(ctx, `
		CREATE TRIGGER fail_host_unlink BEFORE UPDATE ON hosts
		BEGIN
			SELECT RAISE(ABORT, 'simulated unlink failure');
		END;
	`); err != nil {
		test.Fatal(err)
	}
	if err := store.DeleteCredentialAndUnlinkHosts(ctx, "cred-1"); err == nil {
		test.Fatal("expected DeleteCredentialAndUnlinkHosts to fail when unlink trigger aborts")
	}
	if _, err := store.GetCredential(ctx, "cred-1"); err != nil {
		test.Fatalf("credential was deleted despite rolled-back unlink: %v", err)
	}
	for _, hostID := range []string{hostA.ID, hostB.ID} {
		reloaded, err := store.GetHost(ctx, hostID)
		if err != nil || reloaded.CredentialID != "cred-1" {
			test.Fatalf("host %s link lost despite rollback: %+v %v", hostID, reloaded, err)
		}
	}
	if _, err := store.database.ExecContext(ctx, "DROP TRIGGER fail_host_unlink"); err != nil {
		test.Fatal(err)
	}

	// Exercise credentials.Service.Delete and prove it selects atomicDeleter.
	credService := credentials.New(noopVault{}, store, failUnlinker{test: test})
	if err := credService.Delete(ctx, "cred-1"); err != nil {
		test.Fatalf("atomic Delete failed: %v", err)
	}
	deleted := fault.As(store.DeleteCredentialAndUnlinkHosts(ctx, "cred-1"))
	if deleted.Status != 404 || deleted.Code != "credential_not_found" {
		test.Fatalf("expected cred-1 gone with 404 credential_not_found, got %+v", deleted)
	}
	if _, err := store.GetCredential(ctx, "cred-2"); err != nil {
		test.Fatalf("unrelated credential cred-2 affected: %v", err)
	}

	afterA, err := store.GetHost(ctx, hostA.ID)
	if err != nil {
		test.Fatal(err)
	}
	if afterA.CredentialID != "" || afterA.Name != hostA.Name || afterA.Port != hostA.Port ||
		afterA.Group != hostA.Group || afterA.Color != hostA.Color ||
		afterA.LastUsedAt == nil || !afterA.LastUsedAt.Equal(now) {
		test.Fatalf("host-a fields altered unexpectedly after unlink: %+v", afterA)
	}
	var rawCredentialID sql.NullString
	if err := store.database.QueryRowContext(ctx, "SELECT json_extract(document, '$.credentialId') FROM hosts WHERE id = ?", hostA.ID).Scan(&rawCredentialID); err != nil {
		test.Fatal(err)
	}
	if rawCredentialID.Valid {
		test.Fatalf("expected $.credentialId removed from JSON document, got %q", rawCredentialID.String)
	}

	afterB, err := store.GetHost(ctx, hostB.ID)
	if err != nil || afterB.CredentialID != "" {
		test.Fatalf("expected host-b unlinked, got %+v %v", afterB, err)
	}
	afterC, err := store.GetHost(ctx, hostC.ID)
	if err != nil || afterC.CredentialID != "cred-2" {
		test.Fatalf("expected host-c untouched, got %+v %v", afterC, err)
	}
}
