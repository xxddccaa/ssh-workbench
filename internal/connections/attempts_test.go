package connections

import (
	"context"
	"testing"
	"time"

	"sshworkbench/internal/fault"
)

func TestAttemptsCapsFinishedRecordsAndStopsExpiredTimers(test *testing.T) {
	registry := NewAttempts(context.Background())
	ids := make([]string, 0, finishedLimit+6)
	startFinished := func(test *testing.T) string {
		test.Helper()
		view, err := registry.Start("owner", "terminal", func(context.Context, Interaction) (any, error) {
			return "ok", nil
		})
		if err != nil {
			test.Fatalf("start attempt: %v", err)
		}
		waitFor(test, registry, "owner", view.ID, 0, AttemptConnected)
		return view.ID
	}
	for i := 0; i < finishedLimit; i++ {
		ids = append(ids, startFinished(test))
	}
	registry.mu.Lock()
	if got := len(registry.attempts); got != finishedLimit {
		registry.mu.Unlock()
		test.Fatalf("expected %d finished records, got %d", finishedLimit, got)
	}
	oldestID := ids[0]
	oldest := registry.attempts[oldestID]
	registry.mu.Unlock()
	if oldest == nil || oldest.expiry == nil {
		test.Fatal("expected finished attempt to retain its retention timer")
	}

	const extra = 6
	for i := 0; i < extra; i++ {
		ids = append(ids, startFinished(test))
	}
	registry.mu.Lock()
	count := len(registry.attempts)
	_, oldestPresent := registry.attempts[oldestID]
	registry.mu.Unlock()
	if count != finishedLimit {
		test.Fatalf("expected finished record cap %d, got %d", finishedLimit, count)
	}
	if oldestPresent {
		test.Fatal("oldest finished record was not evicted")
	}
	if oldest.expiry.Stop() {
		test.Fatal("evicted attempt's retention timer was not stopped")
	}
	for i := 0; i < extra; i++ {
		_, err := registry.Wait(context.Background(), "owner", ids[i], 0)
		problem := fault.As(err)
		if problem == nil || problem.Code != "attempt_not_found" {
			test.Fatalf("evicted attempt %s still observable: %v", ids[i], err)
		}
	}
	latest := ids[len(ids)-1]
	if view, err := registry.Wait(context.Background(), "owner", latest, 0); err != nil || view.State != AttemptConnected || view.Result != "ok" {
		test.Fatalf("latest finished record was not retained: %+v %v", view, err)
	}
	registry.mu.Lock()
	for _, item := range registry.attempts {
		if item.expiry != nil {
			item.expiry.Stop()
		}
	}
	registry.mu.Unlock()
}

func TestAttemptsBurstStartCancelStaysBounded(test *testing.T) {
	registry := NewAttempts(context.Background())
	total := finishedLimit + attemptLimit + 16
	firstID := ""
	lastID := ""
	for i := 0; i < total; i++ {
		view, err := registry.Start("owner", "terminal", func(ctx context.Context, _ Interaction) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		if err != nil {
			test.Fatalf("start %d: %v", i, err)
		}
		if i == 0 {
			firstID = view.ID
		}
		lastID = view.ID
		if err := registry.Cancel("owner", view.ID); err != nil {
			test.Fatalf("cancel %d: %v", i, err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		registry.mu.Lock()
		size := len(registry.attempts)
		untimed := 0
		pending := 0
		for _, item := range registry.attempts {
			if item.view.State == AttemptConnecting || item.view.State == AttemptPrompt {
				pending++
			}
			if item.finishedSeq == 0 || item.expiry == nil {
				untimed++
			}
		}
		registry.mu.Unlock()
		if size <= finishedLimit && pending == 0 && untimed == 0 {
			break
		}
		if time.Now().After(deadline) {
			test.Fatalf("burst left map size=%d pending=%d untimed=%d", size, pending, untimed)
		}
		time.Sleep(time.Millisecond)
	}
	registry.mu.Lock()
	size := len(registry.attempts)
	registry.mu.Unlock()
	if size > finishedLimit {
		test.Fatalf("burst retained %d finished records, want <= %d", size, finishedLimit)
	}
	_, err := registry.Wait(context.Background(), "owner", firstID, 0)
	problem := fault.As(err)
	if problem == nil || problem.Code != "attempt_not_found" {
		test.Fatalf("oldest burst attempt was not evicted: %v", err)
	}
	latest, err := registry.Wait(context.Background(), "owner", lastID, 0)
	if err != nil || latest.State != AttemptCancelled {
		test.Fatalf("newest burst attempt not retained as cancelled: %+v %v", latest, err)
	}
	registry.mu.Lock()
	for _, item := range registry.attempts {
		if item.expiry != nil {
			item.expiry.Stop()
		}
	}
	registry.mu.Unlock()
}
