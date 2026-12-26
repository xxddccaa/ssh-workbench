package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func seedVersionOneDatabase(test *testing.T, directory string) string {
	test.Helper()
	if err := os.MkdirAll(directory, 0700); err != nil {
		test.Fatal(err)
	}
	filename := filepath.Join(directory, "workbench.db")
	database, err := sql.Open("sqlite", buildDSN(filename))
	if err != nil {
		test.Fatal(err)
	}
	database.SetMaxOpenConns(1)
	if _, err := database.Exec(migrations[1]); err != nil {
		_ = database.Close()
		test.Fatalf("seed v1 schema: %v", err)
	}
	if _, err := database.Exec(`PRAGMA user_version=1`); err != nil {
		_ = database.Close()
		test.Fatalf("set v1 user_version: %v", err)
	}
	if _, err := database.Exec(
		`INSERT INTO hosts (id, name, document) VALUES (?, ?, ?)`,
		"host-legacy",
		"legacy",
		`{"id":"host-legacy","name":"legacy","hostname":"legacy.internal","port":22}`,
	); err != nil {
		_ = database.Close()
		test.Fatalf("seed legacy host: %v", err)
	}
	if err := database.Close(); err != nil {
		test.Fatal(err)
	}
	return filename
}

func TestMigrateCreatesPrivateBackupBeforeUpgrade(test *testing.T) {
	directory := filepath.Join(test.TempDir(), "private")
	filename := seedVersionOneDatabase(test, directory)
	store, err := Open(directory)
	if err != nil {
		test.Fatalf("Open upgrade failed: %v", err)
	}
	defer store.Close()

	backup := filename + fmt.Sprintf(".before-v%d.bak", schemaVersion)
	info, err := os.Stat(backup)
	if err != nil {
		test.Fatalf("expected migration backup: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		test.Fatalf("backup permissions = %04o, want 0600", info.Mode().Perm())
	}
	legacy, err := store.GetHost(context.Background(), "host-legacy")
	if err != nil || legacy.Name != "legacy" {
		test.Fatalf("migrated database lost legacy host: %+v %v", legacy, err)
	}
	var credentialsCount int
	if err := store.database.QueryRow(`SELECT COUNT(*) FROM credentials`).Scan(&credentialsCount); err != nil {
		test.Fatalf("v2 schema was not applied: %v", err)
	}

	backupDB, err := sql.Open("sqlite", buildDSN(backup))
	if err != nil {
		test.Fatal(err)
	}
	defer backupDB.Close()
	backupDB.SetMaxOpenConns(1)
	var version int
	if err := backupDB.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		test.Fatal(err)
	}
	if version != 1 {
		test.Fatalf("backup user_version = %d, want 1", version)
	}
	var hostsCount int
	if err := backupDB.QueryRow("SELECT COUNT(*) FROM hosts").Scan(&hostsCount); err != nil {
		test.Fatal(err)
	}
	if hostsCount != 1 {
		test.Fatalf("backup hosts count = %d, want 1", hostsCount)
	}
	var credentialsTable string
	err = backupDB.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='credentials'`).Scan(&credentialsTable)
	if !errors.Is(err, sql.ErrNoRows) {
		test.Fatalf("backup unexpectedly contains v2 schema: %v %q", err, credentialsTable)
	}
}

func TestMigrateChmodFailureRemovesBackupAndAbortsUpgrade(test *testing.T) {
	directory := filepath.Join(test.TempDir(), "private")
	filename := seedVersionOneDatabase(test, directory)
	database, err := sql.Open("sqlite", buildDSN(filename))
	if err != nil {
		test.Fatal(err)
	}
	database.SetMaxOpenConns(1)
	defer database.Close()

	chmodError := errors.New("simulated chmod failure")
	store := &Store{
		database: database,
		filename: filename,
		chmod: func(name string, mode os.FileMode) error {
			if mode != 0600 {
				test.Fatalf("unexpected backup chmod mode %04o", mode)
			}
			return chmodError
		},
	}
	err = store.migrate()
	if !errors.Is(err, chmodError) {
		test.Fatalf("expected chmod failure to surface, got %v", err)
	}
	backup := filename + fmt.Sprintf(".before-v%d.bak", schemaVersion)
	if _, statErr := os.Stat(backup); !errors.Is(statErr, os.ErrNotExist) {
		test.Fatalf("temporary backup should be removed after chmod failure, stat err=%v", statErr)
	}
	var version int
	if err := database.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		test.Fatal(err)
	}
	if version != 1 {
		test.Fatalf("schema version changed to %d despite failed backup securing", version)
	}
	var credentialsCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM credentials`).Scan(&credentialsCount); err == nil {
		test.Fatal("v2 schema applied despite failed backup securing")
	}
}
