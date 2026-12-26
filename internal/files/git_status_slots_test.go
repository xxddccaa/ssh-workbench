package files

import (
	"context"
	"errors"
	"io/fs"
	"sync/atomic"
	"testing"
	"time"

	"sshworkbench/internal/connections"
)

type slotBlockingGitProber struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (p *slotBlockingGitProber) ProbeGitStatus(ctx context.Context, _ connections.Target, _ string) (GitProbeResult, error) {
	p.calls.Add(1)
	select {
	case p.entered <- struct{}{}:
	case <-ctx.Done():
		return GitProbeResult{}, ctx.Err()
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return GitProbeResult{}, ctx.Err()
	}
	return GitProbeResult{IsRepo: true, RepoRoot: "/workspace", Porcelain: []byte("## main\x00 M note.txt\x00")}, nil
}

type immediateGitProber struct{}

func (immediateGitProber) ProbeGitStatus(context.Context, connections.Target, string) (GitProbeResult, error) {
	return GitProbeResult{IsRepo: true, RepoRoot: "/workspace", Porcelain: []byte("## main\x00")}, nil
}

func newGitStatusSlotTestService(prober GitProber) *Service {
	connector := &mockConnector{
		factory: func() *mockRemote {
			return &mockRemote{
				dirItems: map[string][]fs.FileInfo{
					"/workspace": {fakeFileInfo{name: "note.txt", size: 5, mode: 0644}},
				},
				openFiles: map[string][]byte{"/workspace/note.txt": []byte("hello")},
			}
		},
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	return NewWithGitProber(connector, prober, targets)
}

func TestGitStatusSlotsAreIsolatedFromControlSlots(test *testing.T) {
	prober := &slotBlockingGitProber{
		entered: make(chan struct{}, gitStatusSlotLimit),
		release: make(chan struct{}),
	}
	service := newGitStatusSlotTestService(prober)
	defer service.Close()

	if got := cap(service.gitStatusSlots); got != gitStatusSlotLimit {
		test.Fatalf("expected gitStatusSlots capacity %d, got %d", gitStatusSlotLimit, got)
	}

	statusErrs := make([]chan error, gitStatusSlotLimit)
	for i := range statusErrs {
		statusErrs[i] = make(chan error, 1)
		go func(index int) {
			_, err := service.GitStatus(context.Background(), "owner", "term-1", "/workspace", false)
			statusErrs[index] <- err
		}(i)
	}
	for i := 0; i < gitStatusSlotLimit; i++ {
		select {
		case <-prober.entered:
		case <-time.After(5 * time.Second):
			test.Fatal("timed out waiting for GitStatus to fill its slots")
		}
	}
	assertChannelLen(test, "gitStatusSlots", service.gitStatusSlots, gitStatusSlotLimit)
	assertChannelLen(test, "controlSlots", service.controlSlots, 0)

	// Control-plane operations must stay responsive while every GitStatus slot
	// is occupied by a slow repo scan.
	ctrlCtx, ctrlCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer ctrlCancel()
	listing, err := service.List(ctrlCtx, "owner", "term-1", "/workspace")
	if err != nil {
		test.Fatalf("List blocked while gitStatusSlots saturated: %v", err)
	}
	if len(listing.Entries) != 1 || listing.Entries[0].Name != "note.txt" {
		test.Fatalf("unexpected listing while gitStatusSlots saturated: %+v", listing.Entries)
	}
	document, err := service.ReadDocument(ctrlCtx, "owner", "term-1", "/workspace/note.txt")
	if err != nil {
		test.Fatalf("ReadDocument blocked while gitStatusSlots saturated: %v", err)
	}
	if document.Content != "hello" {
		test.Fatalf("unexpected document content: %q", document.Content)
	}
	assertChannelLen(test, "controlSlots", service.controlSlots, 0)

	// A further GitStatus must queue behind the dedicated slots and honor
	// cancellation rather than touching controlSlots.
	queuedCtx, queuedCancel := context.WithCancel(context.Background())
	queuedDone := make(chan error, 1)
	go func() {
		_, err := service.GitStatus(queuedCtx, "owner", "term-1", "/workspace", false)
		queuedDone <- err
	}()
	select {
	case err := <-queuedDone:
		test.Fatalf("extra GitStatus did not wait for a gitStatusSlot: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if got := prober.calls.Load(); got != int32(gitStatusSlotLimit) {
		test.Fatalf("expected %d prober calls while slots saturated, got %d", gitStatusSlotLimit, got)
	}
	queuedCancel()
	select {
	case err := <-queuedDone:
		if !errors.Is(err, context.Canceled) {
			test.Fatalf("expected context.Canceled for queued GitStatus, got %v", err)
		}
	case <-time.After(2 * time.Second):
		test.Fatal("queued GitStatus did not return promptly after cancel")
	}

	close(prober.release)
	for i, ch := range statusErrs {
		select {
		case err := <-ch:
			if err != nil {
				test.Fatalf("GitStatus %d failed: %v", i, err)
			}
		case <-time.After(5 * time.Second):
			test.Fatalf("GitStatus %d did not complete", i)
		}
	}
	assertChannelLen(test, "gitStatusSlots", service.gitStatusSlots, 0)
	assertChannelLen(test, "controlSlots", service.controlSlots, 0)
}

func TestGitStatusSlotsNilFallbackUsesControlSlots(test *testing.T) {
	service := newGitStatusSlotTestService(immediateGitProber{})
	defer service.Close()
	service.gitStatusSlots = nil

	for i := 0; i < cap(service.controlSlots); i++ {
		service.controlSlots <- struct{}{}
	}
	blockedCtx, blockedCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer blockedCancel()
	if _, err := service.GitStatus(blockedCtx, "owner", "term-1", "/workspace", false); !errors.Is(err, context.DeadlineExceeded) {
		test.Fatalf("expected nil gitStatusSlots to fall back to saturated controlSlots, got %v", err)
	}
	for i := 0; i < cap(service.controlSlots); i++ {
		<-service.controlSlots
	}

	status, err := service.GitStatus(context.Background(), "owner", "term-1", "/workspace", false)
	if err != nil {
		test.Fatalf("GitStatus with nil gitStatusSlots and free controlSlots failed: %v", err)
	}
	if !status.IsRepo {
		test.Fatalf("expected repository status from immediate prober, got %+v", status)
	}
	assertChannelLen(test, "controlSlots", service.controlSlots, 0)
}
