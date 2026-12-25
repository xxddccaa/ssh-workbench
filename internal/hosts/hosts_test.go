package hosts

import (
	"context"
	"errors"
	"testing"
	"time"

	"sshworkbench/internal/fault"
)

type memoryRepository map[string]Profile

func (repository memoryRepository) ListHosts(context.Context) ([]Profile, error) {
	result := make([]Profile, 0, len(repository))
	for _, profile := range repository {
		result = append(result, profile)
	}
	return result, nil
}
func (repository memoryRepository) GetHost(_ context.Context, identifier string) (Profile, error) {
	profile, ok := repository[identifier]
	if !ok {
		return Profile{}, fault.New(404, "host_not_found", "missing")
	}
	return profile, nil
}
func (repository memoryRepository) PutHost(_ context.Context, profile Profile) error {
	repository[profile.ID] = profile
	return nil
}
func (repository memoryRepository) DeleteHost(_ context.Context, identifier string) error {
	delete(repository, identifier)
	return nil
}

func TestIdentityFileValidation(test *testing.T) {
	for _, value := range []string{"~/.ssh/../.bashrc", "~/.ssh/a/../../b", "~/.ssh/", "~/.ssh/x\x00", "relative/key"} {
		if ValidateIdentityFile(value) == nil {
			test.Errorf("accepted %q", value)
		}
	}
	for _, value := range []string{"~/.ssh/id_ed25519", "~/.ssh/work/中文 key", "~/key", "/etc/ssh/key"} {
		if err := ValidateIdentityFile(value); err != nil {
			test.Errorf("rejected %q: %v", value, err)
		}
	}
}

func TestJumpHostsAllowMultiHopUpToLimitAndPreventCycles(test *testing.T) {
	ctx := context.Background()
	service := New(memoryRepository{})
	base := Profile{Hostname: "example.test", Username: "ops", AuthMode: AuthKeyboardInteractive}
	hop1, err := service.Save(ctx, "", withName(base, "hop1"))
	if err != nil {
		test.Fatal(err)
	}
	hop2 := withName(base, "hop2")
	hop2.JumpHostID = hop1.ID
	saved2, err := service.Save(ctx, "", hop2)
	if err != nil {
		test.Fatal(err)
	}
	hop3 := withName(base, "hop3")
	hop3.JumpHostID = saved2.ID
	saved3, err := service.Save(ctx, "", hop3)
	if err != nil {
		test.Fatal(err)
	}
	hop4 := withName(base, "hop4")
	hop4.JumpHostID = saved3.ID
	saved4, err := service.Save(ctx, "", hop4)
	if err != nil {
		test.Fatal(err)
	}
	target := withName(base, "target")
	target.JumpHostID = saved4.ID
	savedTarget, err := service.Save(ctx, "", target)
	if err != nil {
		test.Fatal(err)
	}
	tooDeep := withName(base, "too-deep")
	tooDeep.JumpHostID = savedTarget.ID
	if _, err := service.Save(ctx, "", tooDeep); fault.As(err).Code != "jump_depth_exceeded" {
		test.Fatalf("expected jump_depth_exceeded for 5 hops, got %v", err)
	}
	// Editing root bastion to point at leaf must fail with cycle.
	hop1.JumpHostID = savedTarget.ID
	if _, err := service.Save(ctx, hop1.ID, hop1); fault.As(err).Code != "jump_cycle" {
		test.Fatalf("expected jump_cycle, got %v", err)
	}
	// Editing root bastion to add an unrelated hop would push target to 5 hops.
	extra, err := service.Save(ctx, "", withName(base, "extra"))
	if err != nil {
		test.Fatal(err)
	}
	hop1.JumpHostID = extra.ID
	if _, err := service.Save(ctx, hop1.ID, hop1); fault.As(err).Code != "jump_depth_exceeded" {
		test.Fatalf("expected jump_depth_exceeded when shifting chain depth, got %v", err)
	}
	self := saved2
	self.JumpHostID = saved2.ID
	if _, err := service.Save(ctx, saved2.ID, self); fault.As(err).Code != "invalid_jump_host" {
		test.Fatal("self jump accepted")
	}
	if err := service.Delete(ctx, hop1.ID); fault.As(err).Code != "host_in_use" {
		test.Fatal("deleted a jump host in use")
	}
	service.MarkUsed(ctx, savedTarget.ID)
	if refreshed, _ := service.Get(ctx, savedTarget.ID); refreshed.LastUsedAt == nil {
		test.Fatal("last use not recorded")
	}
}

func withName(profile Profile, name string) Profile {
	profile.Name = name
	return profile
}

type atomicMemoryRepository struct {
	data      memoryRepository
	putCalls  int
	markCalls int
	markErr   error
}

func (repository *atomicMemoryRepository) ListHosts(ctx context.Context) ([]Profile, error) {
	return repository.data.ListHosts(ctx)
}

func (repository *atomicMemoryRepository) GetHost(ctx context.Context, identifier string) (Profile, error) {
	return repository.data.GetHost(ctx, identifier)
}

func (repository *atomicMemoryRepository) PutHost(ctx context.Context, profile Profile) error {
	repository.putCalls++
	return repository.data.PutHost(ctx, profile)
}

func (repository *atomicMemoryRepository) DeleteHost(ctx context.Context, identifier string) error {
	return repository.data.DeleteHost(ctx, identifier)
}

func (repository *atomicMemoryRepository) MarkHostUsed(_ context.Context, hostID string, usedAt time.Time) error {
	repository.markCalls++
	if repository.markErr != nil {
		return repository.markErr
	}
	profile, ok := repository.data[hostID]
	if !ok {
		return nil
	}
	ts := usedAt.UTC()
	profile.LastUsedAt = &ts
	repository.data[hostID] = profile
	return nil
}

func TestMarkUsedUsesAtomicUpdaterWithoutOverwrite(test *testing.T) {
	ctx := context.Background()
	repo := &atomicMemoryRepository{data: memoryRepository{}}
	service := New(repo)

	saved, err := service.Save(ctx, "", Profile{
		Name:         "v1",
		Hostname:     "v1.internal",
		Port:         22,
		Username:     "ops",
		AuthMode:     AuthKey,
		Group:        "g1",
		Color:        "teal",
		CredentialID: "cred-1",
	})
	if err != nil {
		test.Fatal(err)
	}
	repo.putCalls = 0

	// Simulate another writer modifying profile fields directly before MarkUsed.
	updated := repo.data[saved.ID]
	updated.Name = "v2"
	updated.Hostname = "v2.internal"
	updated.Port = 2222
	updated.Group = "g2"
	updated.Color = "rose"
	updated.CredentialID = "cred-2"
	repo.data[saved.ID] = updated

	service.MarkUsed(ctx, saved.ID)
	if repo.markCalls != 1 || repo.putCalls != 0 {
		test.Fatalf("expected atomic MarkHostUsed without PutHost: markCalls=%d putCalls=%d", repo.markCalls, repo.putCalls)
	}
	refreshed, err := service.Get(ctx, saved.ID)
	if err != nil {
		test.Fatal(err)
	}
	if refreshed.LastUsedAt == nil {
		test.Fatal("expected lastUsedAt to be recorded")
	}
	if refreshed.Name != "v2" || refreshed.Hostname != "v2.internal" || refreshed.Port != 2222 ||
		refreshed.Group != "g2" || refreshed.Color != "rose" || refreshed.CredentialID != "cred-2" {
		test.Fatalf("atomic MarkUsed overwrote concurrent edits: got %+v want %+v", refreshed, updated)
	}

	// Errors from atomic updater must not surface or fall back to PutHost.
	repo.markErr = errors.New("db busy")
	service.MarkUsed(ctx, saved.ID)
	if repo.markCalls != 2 || repo.putCalls != 0 {
		test.Fatalf("expected error swallowed without PutHost fallback: markCalls=%d putCalls=%d", repo.markCalls, repo.putCalls)
	}
}

func TestMarkUsedFallbackUpdatesMemoryRepository(test *testing.T) {
	ctx := context.Background()
	repo := memoryRepository{}
	service := New(repo)

	saved, err := service.Save(ctx, "", Profile{
		Name:     "legacy",
		Hostname: "legacy.internal",
		Username: "ops",
		AuthMode: AuthPassword,
		Group:    "default",
	})
	if err != nil {
		test.Fatal(err)
	}
	if saved.LastUsedAt != nil {
		test.Fatalf("expected nil initial lastUsedAt, got %v", saved.LastUsedAt)
	}
	service.MarkUsed(ctx, saved.ID)
	refreshed, err := service.Get(ctx, saved.ID)
	if err != nil {
		test.Fatal(err)
	}
	if refreshed.LastUsedAt == nil {
		test.Fatal("expected fallback MarkUsed to set lastUsedAt")
	}
	if refreshed.Name != "legacy" || refreshed.Group != "default" {
		test.Fatalf("fallback MarkUsed altered other fields: %+v", refreshed)
	}
	service.MarkUsed(ctx, "missing-host")
	if len(repo) != 1 {
		test.Fatalf("expected missing host MarkUsed to be a no-op, got %d hosts", len(repo))
	}
}
