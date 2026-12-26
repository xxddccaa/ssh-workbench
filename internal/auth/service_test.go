package auth

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"sshworkbench/internal/fault"
)

func TestBootstrapIsSingleUseAndRevokesRequests(test *testing.T) {
	var revoked string
	service := New(false, "", func(owner string) { revoked = owner })
	defer service.Close()
	bootstrap := service.BootstrapToken()
	token, session, err := service.Exchange(bootstrap)
	if err != nil {
		test.Fatal(err)
	}
	if _, _, err := service.Exchange(bootstrap); err == nil {
		test.Fatal("bootstrap replay accepted")
	}
	if _, valid := service.Authenticate(token); !valid {
		test.Fatal("session invalid")
	}
	service.Revoke(token)
	if _, valid := service.Authenticate(token); valid {
		test.Fatal("revoked token still works")
	}
	if revoked != session.ID {
		test.Fatal("resources not revoked")
	}
	select {
	case <-session.Context.Done():
	case <-time.After(time.Second):
		test.Fatal("in-flight request not cancelled")
	}
}

func TestBootstrapExpiryAndRemoteMode(test *testing.T) {
	local := New(false, "", nil)
	defer local.Close()
	for digest := range local.bootstraps {
		local.bootstraps[digest] = time.Now().Add(-time.Second)
	}
	if _, _, err := local.Exchange(local.BootstrapToken()); err == nil {
		test.Fatal("expired bootstrap accepted")
	}
	if _, _, err := local.Exchange(""); err == nil {
		test.Fatal("empty bootstrap accepted")
	}
	reissued, err := local.IssueBootstrap()
	if err != nil {
		test.Fatal(err)
	}
	if _, _, err := local.Exchange(reissued); err != nil {
		test.Fatal("reissued bootstrap rejected", err)
	}
	if _, _, err := local.Exchange(reissued); err == nil {
		test.Fatal("reissued bootstrap replay accepted")
	}
	for range 8 {
		local.IssueBootstrap()
	}
	if _, err := local.IssueBootstrap(); err == nil {
		test.Fatal("unbounded outstanding bootstraps")
	}
	remote := New(true, "", nil)
	defer remote.Close()
	if _, _, err := remote.Exchange(""); err == nil {
		test.Fatal("remote bootstrap accepted")
	}
	if _, err := remote.IssueBootstrap(); err == nil {
		test.Fatal("remote mode issued a bootstrap")
	}
}

func TestPasswordHashAndRateLimit(test *testing.T) {
	password := "正确的密码-very-secret"
	hash, err := HashPassword(password)
	if err != nil {
		test.Fatal(err)
	}
	if !VerifyPassword(hash, password) || VerifyPassword(hash, "wrong") {
		test.Fatal("password verification broken")
	}
	if VerifyPassword("malformed", password) {
		test.Fatal("malformed hash accepted")
	}
	if _, err := HashPassword("short"); err == nil {
		test.Fatal("short password accepted")
	}
	service := New(true, "malformed", nil)
	defer service.Close()
	for attempt := 0; attempt < 6; attempt++ {
		service.Login("127.0.0.1", "wrong")
	}
	if _, _, err := service.Login("127.0.0.1", password); err == nil {
		test.Fatal("rate limit missing")
	}
}

func TestLoginBusyDoesNotConsumeRateLimit(test *testing.T) {
	password := "owner-password-long"
	hash, err := HashPassword(password)
	if err != nil {
		test.Fatal(err)
	}
	service := New(true, hash, nil)
	defer service.Close()
	service.passwordWorkers <- struct{}{}
	service.passwordWorkers <- struct{}{}
	if _, _, err := service.Login("192.0.2.50", password); fault.As(err).Status != 429 || fault.As(err).Code != "login_busy" {
		test.Fatalf("expected 429 login_busy, got %v", err)
	}
	<-service.passwordWorkers
	<-service.passwordWorkers
	service.mu.Lock()
	history, exists := service.attempts["192.0.2.50"]
	service.mu.Unlock()
	if exists && history.count != 0 {
		test.Fatalf("login_busy consumed per-IP quota: %+v", history)
	}
	for attempt := 0; attempt < perIPLimit; attempt++ {
		_, _, err := service.Login("192.0.2.50", "wrong-password")
		if problem := fault.As(err); problem.Status != 401 || problem.Code != "invalid_password" {
			test.Fatalf("attempt %d: expected 401 invalid_password, got %+v", attempt+1, problem)
		}
	}
	if _, _, err := service.Login("192.0.2.50", password); fault.As(err).Status != 429 || fault.As(err).Code != "login_rate_limited" {
		test.Fatalf("expected 429 login_rate_limited after full quota, got %v", err)
	}
}

func TestLoginBusyNearLimitKeepsQuota(test *testing.T) {
	password := "owner-password-long"
	hash, err := HashPassword(password)
	if err != nil {
		test.Fatal(err)
	}
	service := New(true, hash, nil)
	defer service.Close()
	address := "192.0.2.52"
	service.mu.Lock()
	service.attempts[address] = attempt{start: time.Now(), count: perIPLimit - 1}
	service.mu.Unlock()
	service.passwordWorkers <- struct{}{}
	service.passwordWorkers <- struct{}{}
	start := make(chan struct{})
	results := make(chan error, 8)
	var wait sync.WaitGroup
	for index := 0; index < 8; index++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			_, _, err := service.Login(address, password)
			results <- err
		}()
	}
	close(start)
	wait.Wait()
	close(results)
	for err := range results {
		if problem := fault.As(err); problem.Status != 429 || problem.Code != "login_busy" {
			test.Fatalf("expected 429 login_busy at limit-1 with busy workers, got %+v", problem)
		}
	}
	service.mu.Lock()
	history := service.attempts[address]
	service.mu.Unlock()
	if history.count != perIPLimit-1 {
		test.Fatalf("busy logins changed quota: %+v", history)
	}
	<-service.passwordWorkers
	<-service.passwordWorkers
	if _, _, err := service.Login(address, password); err != nil {
		test.Fatalf("login at limit-1 should succeed after workers free: %v", err)
	}
	if _, _, err := service.Login(address, password); fault.As(err).Status != 429 || fault.As(err).Code != "login_rate_limited" {
		test.Fatalf("expected 429 login_rate_limited at limit, got %v", err)
	}
}

func TestLoginBusyFullTableDoesNotEvictOtherAddresses(test *testing.T) {
	password := "owner-password-long"
	hash, err := HashPassword(password)
	if err != nil {
		test.Fatal(err)
	}
	service := New(true, hash, nil)
	defer service.Close()
	now := time.Now()
	oldest := "2001:db8::0"
	service.mu.Lock()
	for index := 0; index < maxAttemptEntries; index++ {
		service.attempts[fmt.Sprintf("2001:db8::%x", index)] = attempt{
			start: now.Add(-time.Duration(maxAttemptEntries-index) * time.Millisecond),
			count: 1,
		}
	}
	service.mu.Unlock()
	service.passwordWorkers <- struct{}{}
	service.passwordWorkers <- struct{}{}
	if _, _, err := service.Login("192.0.2.51", password); fault.As(err).Status != 429 || fault.As(err).Code != "login_busy" {
		test.Fatalf("expected 429 login_busy with full table, got %v", err)
	}
	service.mu.Lock()
	_, oldestExists := service.attempts[oldest]
	entryCount := len(service.attempts)
	_, busyInserted := service.attempts["192.0.2.51"]
	service.mu.Unlock()
	if !oldestExists || entryCount != maxAttemptEntries || busyInserted {
		test.Fatalf("busy login mutated full table: oldest=%v count=%d inserted=%v", oldestExists, entryCount, busyInserted)
	}
	<-service.passwordWorkers
	<-service.passwordWorkers
	if _, _, err := service.Login("192.0.2.51", password); err != nil {
		test.Fatalf("login after busy failed: %v", err)
	}
	service.mu.Lock()
	_, oldestExists = service.attempts[oldest]
	_, newExists := service.attempts["192.0.2.51"]
	entryCount = len(service.attempts)
	service.mu.Unlock()
	if oldestExists || !newExists || entryCount != maxAttemptEntries {
		test.Fatalf("successful login did not evict oldest and add new address: oldest=%v new=%v count=%d", oldestExists, newExists, entryCount)
	}
}

func TestManyAddressesCannotLockTheOwnerOut(test *testing.T) {
	password := "owner-password-long"
	hash, err := HashPassword(password)
	if err != nil {
		test.Fatal(err)
	}
	service := New(true, hash, nil)
	defer service.Close()
	for index := 0; index < 1100; index++ {
		service.mu.Lock()
		service.attempts[fmt.Sprintf("2001:db8::%x", index)] = attempt{start: time.Now(), count: 1}
		service.mu.Unlock()
	}
	if _, _, err := service.Login("192.0.2.10", password); err != nil {
		test.Fatalf("owner locked out by address rotation: %v", err)
	}
}

func TestGlobalFailureRateLimitAndLoopbackExemption(test *testing.T) {
	password := "owner-password-long"
	hash, err := HashPassword(password)
	if err != nil {
		test.Fatal(err)
	}
	service := New(true, hash, nil)
	defer service.Close()

	// A couple of failures from one remote IP must not block another remote IP.
	for i := 0; i < 2; i++ {
		_, _, err := service.Login("198.51.100.1", "wrong-password")
		if problem := fault.As(err); problem.Status != 401 || problem.Code != "invalid_password" {
			test.Fatalf("expected 401 invalid_password, got %+v", problem)
		}
	}
	if _, _, err := service.Login("198.51.100.2", password); err != nil {
		test.Fatalf("normal remote IP blocked after two failures elsewhere: %v", err)
	}

	// Rotating distinct non-loopback IPs hits the global failure window.
	for i := 2; i < globalFailureLimit; i++ {
		_, _, err := service.Login(fmt.Sprintf("2001:db8::%x", i+1), "wrong-password")
		if problem := fault.As(err); problem.Status != 401 || problem.Code != "invalid_password" {
			test.Fatalf("attempt %d: expected 401 invalid_password, got %+v", i+1, problem)
		}
	}
	if _, _, err := service.Login("2001:db8::ffff", password); fault.As(err).Status != 429 || fault.As(err).Code != "login_rate_limited" {
		test.Fatalf("expected 429 login_rate_limited after global failures, got %v", err)
	}

	// Loopback admin addresses stay exempt from the global window.
	for _, loopback := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1"} {
		if _, _, err := service.Login(loopback, password); err != nil {
			test.Fatalf("loopback %s locked out by external global failures: %v", loopback, err)
		}
	}

	// Backdating expired failures re-opens remote logins and prunes history.
	service.mu.Lock()
	expired := time.Now().Add(-loginWindow - time.Second)
	for i := range service.globalFailures {
		service.globalFailures[i] = expired
	}
	service.mu.Unlock()
	if _, _, err := service.Login("2001:db8::ffff", password); err != nil {
		test.Fatalf("remote login did not recover after window expiry: %v", err)
	}
	service.mu.Lock()
	remaining := len(service.globalFailures)
	service.mu.Unlock()
	if remaining != 0 {
		test.Fatalf("expected expired globalFailures pruned, got %d", remaining)
	}
}

func TestActiveSessionCountAndLogoutAll(test *testing.T) {
	var revoked []string
	service := New(false, "", func(owner string) { revoked = append(revoked, owner) })
	defer service.Close()

	if count := service.ActiveSessionCount(); count != 0 {
		test.Fatalf("expected 0 initial sessions, got %d", count)
	}
	b1, err := service.IssueBootstrap()
	if err != nil {
		test.Fatal(err)
	}
	b2, err := service.IssueBootstrap()
	if err != nil {
		test.Fatal(err)
	}
	tok1, s1, err := service.Exchange(b1)
	if err != nil {
		test.Fatal(err)
	}
	tok2, s2, err := service.Exchange(b2)
	if err != nil {
		test.Fatal(err)
	}
	if count := service.ActiveSessionCount(); count != 2 {
		test.Fatalf("expected 2 active sessions, got %d", count)
	}

	// Simulate an expired session whose timer has not fired yet.
	service.mu.Lock()
	for digest, session := range service.sessions {
		if session.ID == s1.ID {
			session.ExpiresAt = time.Now().Add(-time.Second)
			service.sessions[digest] = session
		}
	}
	service.mu.Unlock()
	if count := service.ActiveSessionCount(); count != 1 {
		test.Fatalf("expected 1 unexpired session, got %d", count)
	}

	service.LogoutAll()
	if count := service.ActiveSessionCount(); count != 0 {
		test.Fatalf("expected 0 sessions after LogoutAll, got %d", count)
	}
	if _, valid := service.Authenticate(tok1); valid {
		test.Fatal("tok1 still valid after LogoutAll")
	}
	if _, valid := service.Authenticate(tok2); valid {
		test.Fatal("tok2 still valid after LogoutAll")
	}
	if len(revoked) != 2 {
		test.Fatalf("expected 2 revoke callbacks (for %s, %s), got %v", s1.ID, s2.ID, revoked)
	}

	// LogoutAll must leave the service open for subsequent logins.
	b3, err := service.IssueBootstrap()
	if err != nil {
		test.Fatalf("IssueBootstrap failed after LogoutAll: %v", err)
	}
	if _, _, err := service.Exchange(b3); err != nil {
		test.Fatalf("Exchange failed after LogoutAll: %v", err)
	}
	if count := service.ActiveSessionCount(); count != 1 {
		test.Fatalf("expected 1 active session after re-login, got %d", count)
	}

	// Open-workspace mode session is counted and cleared cleanly by LogoutAll.
	open := NewWithMode(false, false, "", func(owner string) { revoked = append(revoked, owner) })
	defer open.Close()
	_ = open.OpenSession()
	if count := open.ActiveSessionCount(); count != 1 {
		test.Fatalf("expected 1 open session, got %d", count)
	}
	open.LogoutAll()
	if count := open.ActiveSessionCount(); count != 0 {
		test.Fatalf("expected 0 open sessions after LogoutAll, got %d", count)
	}
	_ = open.OpenSession()
	if count := open.ActiveSessionCount(); count != 1 {
		test.Fatalf("expected OpenSession to succeed after LogoutAll, got %d", count)
	}
}
