package sshtransport

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"sshworkbench/internal/adapters/sqlite"
	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/hosts"
)

type trustEverything struct{ asked chan struct{} }

func (trust trustEverything) ConfirmHostKey(ctx context.Context, _ connections.Prompt) error {
	if trust.asked != nil {
		select {
		case trust.asked <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}
func (trustEverything) Respond(context.Context, connections.Prompt) ([]string, error) {
	return nil, errors.New("unexpected")
}

// rekeyingServer re-keys every 4 KiB and streams payload bytes on any
// session channel, so a client must survive many key exchanges.
func rekeyingServer(test *testing.T, payload int, signers ...ssh.Signer) string {
	test.Helper()
	config := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	config.RekeyThreshold = 4096
	for _, signer := range signers {
		config.AddHostKey(signer)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { listener.Close() })
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_, channels, requests, err := ssh.NewServerConn(connection, config)
				if err != nil {
					connection.Close()
					return
				}
				go ssh.DiscardRequests(requests)
				for incoming := range channels {
					channel, channelRequests, err := incoming.Accept()
					if err != nil {
						continue
					}
					go func() {
						for request := range channelRequests {
							request.Reply(true, nil)
						}
					}()
					go func() {
						defer channel.Close()
						chunk := make([]byte, 1024)
						for written := 0; written < payload; written += len(chunk) {
							if _, err := channel.Write(chunk); err != nil {
								return
							}
						}
					}()
				}
			}()
		}
	}()
	return listener.Addr().String()
}

func newSigner(test *testing.T) ssh.Signer {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		test.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		test.Fatal(err)
	}
	return signer
}

func testConnector(test *testing.T) *Connector {
	store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { store.Close() })
	return New(connections.NewVerifier(store), Options{StrictHostKeyConfirm: true})
}

func targetFor(address string, interaction connections.Interaction) connections.Target {
	host, portText, _ := net.SplitHostPort(address)
	port, _ := strconv.Atoi(portText)
	return connections.Target{Host: hosts.Profile{Hostname: host, Port: port, Username: "user", AuthMode: hosts.AuthPassword}, Credentials: connections.Credentials{Password: "secret"}, Interaction: interaction}
}

func TestConnectionsSurviveRekeysAfterTheDialContextEnds(test *testing.T) {
	const payload = 256 * 1024
	address := rekeyingServer(test, payload, newSigner(test))
	connector := testConnector(test)
	ctx, cancel := context.WithCancel(context.Background())
	transport, err := connector.dial(ctx, targetFor(address, trustEverything{}))
	if err != nil {
		test.Fatal(err)
	}
	defer transport.Close()
	// Attempts, terminals and file operations all cancel the dial context
	// once the connection is up.
	cancel()
	session, err := transport.client.NewSession()
	if err != nil {
		test.Fatal(err)
	}
	output, _ := session.StdoutPipe()
	session.Shell()
	done := make(chan int64, 1)
	go func() {
		count, _ := io.Copy(io.Discard, output)
		done <- count
	}()
	select {
	case count := <-done:
		if count != payload {
			test.Fatalf("connection dropped during re-key: received %d of %d bytes", count, payload)
		}
	case <-time.After(15 * time.Second):
		test.Fatal("stream stalled during re-key")
	}
}

func TestCancellingDuringHostKeyPromptReleasesEverything(test *testing.T) {
	address := rekeyingServer(test, 0, newSigner(test))
	connector := testConnector(test)
	asked := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		transport, err := connector.dial(ctx, targetFor(address, trustEverything{asked: asked}))
		if transport != nil {
			transport.Close()
		}
		result <- err
	}()
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		test.Fatal("host key prompt not raised")
	}
	cancel()
	select {
	case err := <-result:
		if err == nil {
			test.Fatal("cancelled dial succeeded")
		}
	case <-time.After(10 * time.Second):
		test.Fatal("cancelled dial did not return")
	}
}

func TestAutoTrustNewHostAndProxyCommand(test *testing.T) {
	address := rekeyingServer(test, 1024, newSigner(test))
	store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	connector := New(connections.NewVerifier(store), Options{LocalFiles: true, StrictHostKeyConfirm: false})
	host, portText, _ := net.SplitHostPort(address)
	port, _ := strconv.Atoi(portText)
	// Connect via ProxyCommand (nc/sh TCP forwarder using Go's own test server isn't needed if nc isn't present;
	// instead test expandProxyCommand + TOFU auto-trust on direct dial).
	if expanded := expandProxyCommand("cloudflared access ssh --hostname %h --port %p --user %r %%", "host.example", 2222, "alice"); expanded != "cloudflared access ssh --hostname host.example --port 2222 --user alice %" {
		test.Fatalf("unexpected ProxyCommand expansion: %q", expanded)
	}
	target := connections.Target{
		Host:        hosts.Profile{Hostname: host, Port: port, Username: "user", AuthMode: hosts.AuthAuto},
		Credentials: connections.Credentials{Password: "secret"},
		Interaction: trustEverything{asked: make(chan struct{}, 1)},
	}
	transport, err := connector.dial(context.Background(), target)
	if err != nil {
		test.Fatalf("TOFU auto-trust dial failed: %v", err)
	}
	transport.Close()
}

func newRSASigner(test *testing.T) ssh.Signer {
	test.Helper()
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		test.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		test.Fatal(err)
	}
	return signer
}

func writeTestKnownHosts(test *testing.T, address string, keys ...ssh.PublicKey) {
	test.Helper()
	home := test.TempDir()
	test.Setenv("HOME", home)
	test.Setenv("USERPROFILE", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0700); err != nil {
		test.Fatal(err)
	}
	var lines []byte
	for _, key := range keys {
		lines = append(lines, knownhosts.Line([]string{knownhosts.Normalize(address)}, key)...)
		lines = append(lines, '\n')
	}
	if err := os.WriteFile(filepath.Join(sshDir, "known_hosts"), lines, 0600); err != nil {
		test.Fatal(err)
	}
}

func TestOrderHostKeyAlgorithms(test *testing.T) {
	supported := ssh.SupportedAlgorithms().HostKeys
	defaultOrder := orderHostKeyAlgorithms(supported, nil)
	if len(defaultOrder) != len(supported) {
		test.Fatalf("expected %d algorithms, got %d", len(supported), len(defaultOrder))
	}
	if slices.Index(defaultOrder, ssh.KeyAlgoED25519) >= slices.Index(defaultOrder, ssh.KeyAlgoRSASHA256) {
		test.Fatalf("expected ed25519 before rsa-sha2-256 in %v", defaultOrder)
	}
	if slices.Contains(defaultOrder, ssh.KeyAlgoRSA) {
		test.Fatalf("unexpected insecure ssh-rsa in %v", defaultOrder)
	}

	rsaPreferred := orderHostKeyAlgorithms(supported, []string{ssh.KeyAlgoRSA})
	if rsaPreferred[0] != ssh.KeyAlgoRSASHA256 || rsaPreferred[1] != ssh.KeyAlgoRSASHA512 {
		test.Fatalf("expected rsa-sha2 algorithms first, got %v", rsaPreferred[:4])
	}
	if len(rsaPreferred) != len(supported) {
		test.Fatalf("expected %d algorithms, got %d", len(supported), len(rsaPreferred))
	}

	bothPreferred := orderHostKeyAlgorithms(supported, []string{ssh.KeyAlgoRSA, ssh.KeyAlgoED25519})
	if bothPreferred[0] != ssh.KeyAlgoED25519 {
		test.Fatalf("expected ed25519 ahead of rsa when both are pinned, got %v", bothPreferred[:4])
	}
}

func TestHostKeyNegotiationMatchesKnownHostsAndStoredTrust(test *testing.T) {
	edSigner := newSigner(test)
	rsaSigner := newRSASigner(test)

	test.Run("fresh host prefers ed25519 over rsa", func(test *testing.T) {
		address := rekeyingServer(test, 0, rsaSigner, edSigner)
		store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
		if err != nil {
			test.Fatal(err)
		}
		defer store.Close()
		connector := New(connections.NewVerifier(store), Options{LocalFiles: false, StrictHostKeyConfirm: false})
		transport, err := connector.dial(context.Background(), targetFor(address, trustEverything{}))
		if err != nil {
			test.Fatalf("dial failed: %v", err)
		}
		transport.Close()
		known, err := store.GetKnownKey(context.Background(), address)
		if err != nil || known == nil {
			test.Fatalf("expected trusted key to be recorded, err=%v", err)
		}
		if known.Algorithm != ssh.KeyAlgoED25519 {
			test.Fatalf("expected negotiated algorithm %s, got %s", ssh.KeyAlgoED25519, known.Algorithm)
		}
	})

	test.Run("stored rsa key stays compatible", func(test *testing.T) {
		address := rekeyingServer(test, 0, edSigner, rsaSigner)
		store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
		if err != nil {
			test.Fatal(err)
		}
		defer store.Close()
		rsaPub := rsaSigner.PublicKey()
		if err := store.AddKnownKey(context.Background(), connections.KnownKey{
			Address:     address,
			Algorithm:   rsaPub.Type(),
			Fingerprint: ssh.FingerprintSHA256(rsaPub),
			PublicKey:   rsaPub.Marshal(),
			TrustedAt:   time.Now().UTC(),
		}); err != nil {
			test.Fatal(err)
		}
		connector := New(connections.NewVerifier(store), Options{LocalFiles: false, StrictHostKeyConfirm: true})
		transport, err := connector.dial(context.Background(), targetFor(address, nil))
		if err != nil {
			test.Fatalf("dial with stored rsa host key failed: %v", err)
		}
		transport.Close()
	})

	test.Run("known_hosts ed25519 only auto-matches without mismatch", func(test *testing.T) {
		address := rekeyingServer(test, 0, rsaSigner, edSigner)
		writeTestKnownHosts(test, address, edSigner.PublicKey())
		store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
		if err != nil {
			test.Fatal(err)
		}
		defer store.Close()
		connector := New(connections.NewVerifier(store), Options{LocalFiles: true, StrictHostKeyConfirm: false})
		transport, err := connector.dial(context.Background(), targetFor(address, nil))
		if err != nil {
			test.Fatalf("dial matching known_hosts ed25519 failed: %v", err)
		}
		transport.Close()
		known, err := store.GetKnownKey(context.Background(), address)
		if err != nil || known == nil || known.Algorithm != ssh.KeyAlgoED25519 {
			test.Fatalf("expected stored %s key, got %+v err=%v", ssh.KeyAlgoED25519, known, err)
		}
	})

	test.Run("known_hosts rsa only promotes rsa negotiation", func(test *testing.T) {
		address := rekeyingServer(test, 0, edSigner, rsaSigner)
		writeTestKnownHosts(test, address, rsaSigner.PublicKey())
		store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
		if err != nil {
			test.Fatal(err)
		}
		defer store.Close()
		connector := New(connections.NewVerifier(store), Options{LocalFiles: true, StrictHostKeyConfirm: false})
		transport, err := connector.dial(context.Background(), targetFor(address, nil))
		if err != nil {
			test.Fatalf("dial matching known_hosts rsa failed: %v", err)
		}
		transport.Close()
		known, err := store.GetKnownKey(context.Background(), address)
		if err != nil || known == nil || known.Algorithm != ssh.KeyAlgoRSA {
			test.Fatalf("expected stored %s key, got %+v err=%v", ssh.KeyAlgoRSA, known, err)
		}
	})

	test.Run("different algorithm than known_hosts still fails closed", func(test *testing.T) {
		address := rekeyingServer(test, 0, rsaSigner)
		writeTestKnownHosts(test, address, edSigner.PublicKey())
		store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
		if err != nil {
			test.Fatal(err)
		}
		defer store.Close()
		connector := New(connections.NewVerifier(store), Options{LocalFiles: true, StrictHostKeyConfirm: false})
		transport, err := connector.dial(context.Background(), targetFor(address, nil))
		if transport != nil {
			transport.Close()
		}
		if err == nil {
			test.Fatal("expected mismatch when server only presents an unpinned algorithm")
		}
	})
}

func TestPlainPasswordPromptsOnly(test *testing.T) {
	for _, prompt := range []string{"Password:", "Password: ", "deploy@web's password:", "password"} {
		if !plainPasswordPrompt(prompt) {
			test.Errorf("rejected %q", prompt)
		}
	}
	for _, prompt := range []string{"One-time password (OATH) for `deploy':", "Verification code:", "Enter PIN for token:", "New password:", "OTP password:", "Passcode:"} {
		if plainPasswordPrompt(prompt) {
			test.Errorf("answered %q with the account password", prompt)
		}
	}
}

type closeWriteTracker struct {
	net.Conn
	called atomic.Bool
}

func (c *closeWriteTracker) CloseWrite() error {
	c.called.Store(true)
	return nil
}

func TestActivityConnTracksReadsAndPreservesCloseWrite(test *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	tracked := &closeWriteTracker{Conn: a}
	var lastRead atomic.Int64
	wrapped := newActivityConn(tracked, &lastRead)
	initial := time.Now().Add(-5 * time.Second).UnixNano()
	lastRead.Store(initial)

	go func() {
		_, _ = b.Write([]byte("hello"))
	}()
	buf := make([]byte, 16)
	n, err := wrapped.Read(buf)
	if err != nil || n != 5 {
		test.Fatalf("read failed: n=%d err=%v", n, err)
	}
	if lastRead.Load() <= initial {
		test.Fatalf("expected lastRead to advance past %d, got %d", initial, lastRead.Load())
	}
	if hc, ok := wrapped.(interface{ CloseWrite() error }); !ok {
		test.Fatal("wrapped conn lost CloseWrite interface")
	} else if err := hc.CloseWrite(); err != nil || !tracked.called.Load() {
		test.Fatalf("CloseWrite not delegated: called=%v err=%v", tracked.called.Load(), err)
	}
}

func TestKeepAliveSparesActiveTransfersAndClosesWhenIdle(test *testing.T) {
	if keepAliveTimeout != 45*time.Second {
		test.Fatalf("expected keepAliveTimeout 45s, got %v", keepAliveTimeout)
	}
	if keepAliveInterval <= 0 || keepAliveInterval >= keepAliveTimeout {
		test.Fatalf("expected 0 < keepAliveInterval (%v) < keepAliveTimeout (%v)", keepAliveInterval, keepAliveTimeout)
	}
	if keepAliveInterval != 15*time.Second {
		test.Fatalf("expected keepAliveInterval 15s, got %v", keepAliveInterval)
	}
	signer := newSigner(test)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	defer listener.Close()
	stalled := make(chan struct{}, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		cfg := &ssh.ServerConfig{NoClientAuth: true}
		cfg.AddHostKey(signer)
		_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
		if err != nil {
			return
		}
		go func() {
			for ch := range chans {
				_ = ch.Reject(ssh.Prohibited, "unused")
			}
		}()
		// Intentionally withhold replies to keepalive@openssh.com to simulate a
		// congested or half-open transport.
		for req := range reqs {
			if req.Type == "keepalive@openssh.com" {
				select {
				case stalled <- struct{}{}:
				default:
				}
			}
		}
	}()

	raw, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		test.Fatal(err)
	}
	var lastRead atomic.Int64
	wrapped := newActivityConn(raw, &lastRead)
	clientConn, chans, reqs, err := ssh.NewClientConn(wrapped, listener.Addr().String(), &ssh.ClientConfig{
		User:            "test",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		_ = raw.Close()
		test.Fatal(err)
	}
	client := ssh.NewClient(clientConn, chans, reqs)
	transport := &lease{closed: make(chan struct{}), client: client, closers: []io.Closer{wrapped, client}}
	defer transport.Close()

	// While lastRead stays fresh across several keepalive cycles, keepAliveWith
	// must neither send a blocking probe nor close the transport.
	const (
		probeInterval  = 120 * time.Millisecond
		probeTimeout   = 240 * time.Millisecond
		refreshPeriod  = 15 * time.Millisecond
		activeDuration = 5 * probeInterval
	)
	transport.keepAliveWith(client, &lastRead, probeInterval, probeTimeout)
	keepFreshCtx, stopKeepFresh := context.WithCancel(context.Background())
	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		tick := time.NewTicker(refreshPeriod)
		defer tick.Stop()
		for {
			select {
			case <-keepFreshCtx.Done():
				return
			case <-tick.C:
				lastRead.Store(time.Now().UnixNano())
			}
		}
	}()
	defer func() {
		stopKeepFresh()
		<-refreshDone
	}()

	activeTimer := time.NewTimer(activeDuration)
	defer activeTimer.Stop()
activeReads:
	for {
		select {
		case <-stalled:
			test.Fatal("keepAlive sent blocking probe during active reads")
		case <-transport.closed:
			test.Fatal("keepAlive closed transport despite active reads")
		case <-activeTimer.C:
			break activeReads
		}
	}
	select {
	case <-stalled:
		test.Fatal("keepAlive sent blocking probe during active reads")
	case <-transport.closed:
		test.Fatal("keepAlive closed transport despite active reads")
	default:
	}
	stopKeepFresh()
	<-refreshDone

	// Once reads stop and keepalive replies stall, transport closes cleanly.
	select {
	case <-transport.closed:
	case <-time.After(3 * time.Second):
		test.Fatal("keepAlive did not close idle unresponsive transport")
	}
}

type recordingHostKeyInteraction struct {
	called atomic.Int32
	prompt atomic.Pointer[connections.Prompt]
	err    error
}

func (r *recordingHostKeyInteraction) ConfirmHostKey(_ context.Context, prompt connections.Prompt) error {
	r.called.Add(1)
	copyPrompt := prompt
	r.prompt.Store(&copyPrompt)
	return r.err
}

func (*recordingHostKeyInteraction) Respond(context.Context, connections.Prompt) ([]string, error) {
	return nil, errors.New("unexpected")
}

func setIsolatedTestHome(test *testing.T) string {
	test.Helper()
	home := test.TempDir()
	test.Setenv("HOME", home)
	test.Setenv("USERPROFILE", home)
	return home
}

func writeRawKnownHosts(test *testing.T, home string, content []byte, mode os.FileMode) string {
	test.Helper()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0700); err != nil {
		test.Fatal(err)
	}
	path := filepath.Join(sshDir, "known_hosts")
	if err := os.WriteFile(path, content, mode); err != nil {
		test.Fatal(err)
	}
	return path
}

func newLocalFilesConnector(test *testing.T, localFiles bool) *Connector {
	test.Helper()
	store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { store.Close() })
	return New(connections.NewVerifier(store), Options{LocalFiles: localFiles, StrictHostKeyConfirm: false})
}

func profileForAddress(test *testing.T, address string) hosts.Profile {
	test.Helper()
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		test.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		test.Fatal(err)
	}
	return hosts.Profile{Hostname: host, Port: port, Username: "user", AuthMode: hosts.AuthPassword}
}

func TestKnownHostsToleratesMalformedLinesAndDetectsHostKeyChange(test *testing.T) {
	goodSigner := newSigner(test)
	changedSigner := newSigner(test)
	revokedSigner := newSigner(test)
	validKeyLine := knownhosts.Line([]string{"example.invalid"}, goodSigner.PublicKey())
	validKeyParts := strings.SplitN(validKeyLine, " ", 2)
	validKeySpec := validKeyParts[1]

	test.Run("plain host entry survives malformed, unsupported, and comment lines", func(test *testing.T) {
		home := setIsolatedTestHome(test)
		address := rekeyingServer(test, 0, changedSigner)
		profile := profileForAddress(test, address)
		content := strings.Join([]string{
			"# comment line",
			"malformed line without key",
			knownhosts.Normalize(address) + " ssh-unsupported-ext AAAA",
			"|1|not-base64|!!! " + validKeySpec,
			knownhosts.Line([]string{knownhosts.Normalize(address)}, goodSigner.PublicKey()),
			"",
		}, "\r\n")
		writeRawKnownHosts(test, home, []byte(content), 0600)

		if got := systemKnownHosts(profile, nil, goodSigner.PublicKey()); got != "match" {
			test.Fatalf("expected match for valid key, got %q", got)
		}
		if got := systemKnownHosts(profile, nil, changedSigner.PublicKey()); got != "mismatch" {
			test.Fatalf("expected mismatch for changed key, got %q", got)
		}

		rejected := fault.New(403, "host_key_rejected", "rejected")
		interaction := &recordingHostKeyInteraction{err: rejected}
		transport, err := newLocalFilesConnector(test, true).dial(context.Background(), targetFor(address, interaction))
		if transport != nil {
			transport.Close()
		}
		if !errors.Is(err, rejected) {
			test.Fatalf("expected prompt rejection error, got %v", err)
		}
		if interaction.called.Load() != 1 || interaction.prompt.Load() == nil || interaction.prompt.Load().KnownHosts != "mismatch" {
			test.Fatalf("expected ConfirmHostKey with knownHosts=mismatch, called=%d prompt=%+v", interaction.called.Load(), interaction.prompt.Load())
		}

		transport, err = newLocalFilesConnector(test, true).dial(context.Background(), targetFor(address, nil))
		if transport != nil {
			transport.Close()
		}
		if problem := fault.As(err); problem == nil || problem.Status != 409 || problem.Code != "host_key_unknown" {
			test.Fatalf("expected 409 host_key_unknown without interaction, got %v", err)
		}
	})

	test.Run("hashed host entry survives malformed lines and detects change", func(test *testing.T) {
		home := setIsolatedTestHome(test)
		address := rekeyingServer(test, 0, changedSigner)
		profile := profileForAddress(test, address)
		hashed := knownhosts.HashHostname(knownhosts.Normalize(address))
		content := strings.Join([]string{
			"# hashed host fixture",
			"broken-entry-only-one-field",
			hashed + " ssh-unsupported-ext AAAA",
			"|2|AAAA|BBBB " + validKeySpec,
			hashed + " " + validKeySpec,
			"",
		}, "\n")
		writeRawKnownHosts(test, home, []byte(content), 0600)

		if got := systemKnownHosts(profile, nil, goodSigner.PublicKey()); got != "match" {
			test.Fatalf("expected match for hashed valid key, got %q", got)
		}
		if got := systemKnownHosts(profile, nil, changedSigner.PublicKey()); got != "mismatch" {
			test.Fatalf("expected mismatch for hashed changed key, got %q", got)
		}

		rejected := fault.New(403, "host_key_rejected", "rejected")
		interaction := &recordingHostKeyInteraction{err: rejected}
		transport, err := newLocalFilesConnector(test, true).dial(context.Background(), targetFor(address, interaction))
		if transport != nil {
			transport.Close()
		}
		if !errors.Is(err, rejected) {
			test.Fatalf("expected prompt rejection error, got %v", err)
		}
		if interaction.called.Load() != 1 || interaction.prompt.Load() == nil || interaction.prompt.Load().KnownHosts != "mismatch" {
			test.Fatalf("expected ConfirmHostKey with knownHosts=mismatch, called=%d prompt=%+v", interaction.called.Load(), interaction.prompt.Load())
		}
	})

	test.Run("lines over 64 KiB trigger slow path while preserving valid and revoked entries", func(test *testing.T) {
		home := setIsolatedTestHome(test)
		address := rekeyingServer(test, 0, changedSigner)
		profile := profileForAddress(test, address)
		content := strings.Join([]string{
			strings.Repeat("x", 70*1024),
			"|1|bad!salt|bad!hash " + validKeySpec,
			"@revoked " + knownhosts.Line([]string{"*"}, revokedSigner.PublicKey()),
			knownhosts.Line([]string{knownhosts.Normalize(address)}, goodSigner.PublicKey()) + " " + strings.Repeat("c", 70*1024),
			"",
		}, "\r\n")
		writeRawKnownHosts(test, home, []byte(content), 0600)

		if got := systemKnownHosts(profile, nil, goodSigner.PublicKey()); got != "match" {
			test.Fatalf("expected match across >64 KiB line slow path, got %q", got)
		}
		if got := systemKnownHosts(profile, nil, changedSigner.PublicKey()); got != "mismatch" {
			test.Fatalf("expected mismatch across >64 KiB line slow path, got %q", got)
		}
		if got := systemKnownHosts(profile, nil, revokedSigner.PublicKey()); got != "mismatch" {
			test.Fatalf("expected mismatch for @revoked key across slow path, got %q", got)
		}
		if formats := systemKnownHostKeyFormats(profile, nil); !slices.Equal(formats, []string{ssh.KeyAlgoED25519}) {
			test.Fatalf("expected [%s] preferred format, got %v", ssh.KeyAlgoED25519, formats)
		}

		rejected := fault.New(403, "host_key_rejected", "rejected")
		interaction := &recordingHostKeyInteraction{err: rejected}
		transport, err := newLocalFilesConnector(test, true).dial(context.Background(), targetFor(address, interaction))
		if transport != nil {
			transport.Close()
		}
		if !errors.Is(err, rejected) {
			test.Fatalf("expected prompt rejection error, got %v", err)
		}
		if interaction.called.Load() != 1 || interaction.prompt.Load() == nil || interaction.prompt.Load().KnownHosts != "mismatch" {
			test.Fatalf("expected ConfirmHostKey with knownHosts=mismatch, called=%d prompt=%+v", interaction.called.Load(), interaction.prompt.Load())
		}
	})
}

func TestKnownHostsFailClosedOnUnreadableOversizedAndAllInvalid(test *testing.T) {
	goodSigner := newSigner(test)

	assertUnreadable := func(test *testing.T, address string) {
		test.Helper()
		profile := profileForAddress(test, address)
		if got := systemKnownHosts(profile, nil, goodSigner.PublicKey()); got != "unreadable" {
			test.Fatalf("expected unreadable, got %q", got)
		}
		if formats := systemKnownHostKeyFormats(profile, nil); formats != nil {
			test.Fatalf("expected nil formats when unreadable, got %v", formats)
		}
		rejected := fault.New(403, "host_key_rejected", "rejected")
		interaction := &recordingHostKeyInteraction{err: rejected}
		transport, err := newLocalFilesConnector(test, true).dial(context.Background(), targetFor(address, interaction))
		if transport != nil {
			transport.Close()
		}
		if !errors.Is(err, rejected) {
			test.Fatalf("expected prompt rejection error, got %v", err)
		}
		if interaction.called.Load() != 1 || interaction.prompt.Load() == nil || interaction.prompt.Load().KnownHosts != "unreadable" {
			test.Fatalf("expected ConfirmHostKey with knownHosts=unreadable, called=%d prompt=%+v", interaction.called.Load(), interaction.prompt.Load())
		}
		transport, err = newLocalFilesConnector(test, true).dial(context.Background(), targetFor(address, nil))
		if transport != nil {
			transport.Close()
		}
		if problem := fault.As(err); problem == nil || problem.Status != 409 || problem.Code != "host_key_unknown" {
			test.Fatalf("expected 409 host_key_unknown without interaction, got %v", err)
		}
	}

	test.Run("exceeds 8 MiB limit", func(test *testing.T) {
		home := setIsolatedTestHome(test)
		address := rekeyingServer(test, 0, goodSigner)
		path := writeRawKnownHosts(test, home, []byte(knownhosts.Line([]string{knownhosts.Normalize(address)}, goodSigner.PublicKey())+"\n"), 0600)
		file, err := os.OpenFile(path, os.O_WRONLY, 0600)
		if err != nil {
			test.Fatal(err)
		}
		if err := file.Truncate(knownHostsLimit + 1); err != nil {
			_ = file.Close()
			test.Fatal(err)
		}
		if err := file.Close(); err != nil {
			test.Fatal(err)
		}
		assertUnreadable(test, address)
	})

	test.Run("non-regular file directory", func(test *testing.T) {
		home := setIsolatedTestHome(test)
		address := rekeyingServer(test, 0, goodSigner)
		if err := os.MkdirAll(filepath.Join(home, ".ssh", "known_hosts"), 0700); err != nil {
			test.Fatal(err)
		}
		assertUnreadable(test, address)
	})

	test.Run("unreadable 0000 permissions", func(test *testing.T) {
		if runtime.GOOS == "windows" {
			test.Skip("chmod 0000 does not prevent reads on Windows")
		}
		if os.Geteuid() == 0 {
			test.Skip("root bypasses file permission checks")
		}
		home := setIsolatedTestHome(test)
		address := rekeyingServer(test, 0, goodSigner)
		path := writeRawKnownHosts(test, home, []byte(knownhosts.Line([]string{knownhosts.Normalize(address)}, goodSigner.PublicKey())+"\n"), 0600)
		if err := os.Chmod(path, 0000); err != nil {
			test.Fatal(err)
		}
		test.Cleanup(func() { _ = os.Chmod(path, 0600) })
		assertUnreadable(test, address)
	})

	test.Run("all non-comment lines invalid", func(test *testing.T) {
		home := setIsolatedTestHome(test)
		address := rekeyingServer(test, 0, goodSigner)
		validKeySpec := strings.SplitN(knownhosts.Line([]string{"example.invalid"}, goodSigner.PublicKey()), " ", 2)[1]
		content := strings.Join([]string{
			"# only invalid entries below",
			"not-even-close",
			knownhosts.Normalize(address) + " ssh-unsupported-ext AAAA",
			"|1|not-base64|!!! " + validKeySpec,
			"",
		}, "\n")
		writeRawKnownHosts(test, home, []byte(content), 0600)
		assertUnreadable(test, address)
	})
}

func TestKnownHostsAbsentAndMatchBehavior(test *testing.T) {
	signer := newSigner(test)

	assertAllowsTOFU := func(test *testing.T, address string) {
		test.Helper()
		profile := profileForAddress(test, address)
		if got := systemKnownHosts(profile, nil, signer.PublicKey()); got != "absent" {
			test.Fatalf("expected absent, got %q", got)
		}
		interaction := &recordingHostKeyInteraction{err: errors.New("unexpected prompt")}
		transport, err := newLocalFilesConnector(test, true).dial(context.Background(), targetFor(address, interaction))
		if err != nil {
			test.Fatalf("expected TOFU auto-trust to succeed, got %v", err)
		}
		transport.Close()
		if interaction.called.Load() != 0 {
			test.Fatalf("expected no host key prompt on absent known_hosts, got %d", interaction.called.Load())
		}
	}

	test.Run("missing ssh directory allows TOFU", func(test *testing.T) {
		setIsolatedTestHome(test)
		assertAllowsTOFU(test, rekeyingServer(test, 0, signer))
	})

	test.Run("missing known_hosts file allows TOFU", func(test *testing.T) {
		home := setIsolatedTestHome(test)
		if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0700); err != nil {
			test.Fatal(err)
		}
		assertAllowsTOFU(test, rekeyingServer(test, 0, signer))
	})

	test.Run("comment-only known_hosts allows TOFU", func(test *testing.T) {
		home := setIsolatedTestHome(test)
		writeRawKnownHosts(test, home, []byte("# comment only\n   \r\n"), 0600)
		assertAllowsTOFU(test, rekeyingServer(test, 0, signer))
	})

	test.Run("valid known_hosts without current host allows TOFU", func(test *testing.T) {
		home := setIsolatedTestHome(test)
		writeRawKnownHosts(test, home, []byte(knownhosts.Line([]string{"other.example"}, signer.PublicKey())+"\n"), 0600)
		assertAllowsTOFU(test, rekeyingServer(test, 0, signer))
	})

	test.Run("matching known_hosts trusts without interaction", func(test *testing.T) {
		home := setIsolatedTestHome(test)
		address := rekeyingServer(test, 0, signer)
		profile := profileForAddress(test, address)
		writeRawKnownHosts(test, home, []byte(knownhosts.Line([]string{knownhosts.Normalize(address)}, signer.PublicKey())+"\n"), 0600)
		if got := systemKnownHosts(profile, nil, signer.PublicKey()); got != "match" {
			test.Fatalf("expected match, got %q", got)
		}
		transport, err := newLocalFilesConnector(test, true).dial(context.Background(), targetFor(address, nil))
		if err != nil {
			test.Fatalf("expected matching known_hosts to succeed without interaction, got %v", err)
		}
		transport.Close()
	})

	test.Run("LocalFiles disabled fails closed instead of auto-accepting empty hint", func(test *testing.T) {
		setIsolatedTestHome(test)
		address := rekeyingServer(test, 0, signer)
		rejected := fault.New(403, "host_key_rejected", "rejected")
		interaction := &recordingHostKeyInteraction{err: rejected}
		transport, err := newLocalFilesConnector(test, false).dial(context.Background(), targetFor(address, interaction))
		if transport != nil {
			transport.Close()
		}
		if !errors.Is(err, rejected) {
			test.Fatalf("expected prompt rejection error, got %v", err)
		}
		if interaction.called.Load() != 1 || interaction.prompt.Load() == nil || interaction.prompt.Load().KnownHosts != "" {
			test.Fatalf("expected ConfirmHostKey with empty knownHosts, called=%d prompt=%+v", interaction.called.Load(), interaction.prompt.Load())
		}
		transport, err = newLocalFilesConnector(test, false).dial(context.Background(), targetFor(address, nil))
		if transport != nil {
			transport.Close()
		}
		if problem := fault.As(err); problem == nil || problem.Status != 409 || problem.Code != "host_key_unknown" {
			test.Fatalf("expected 409 host_key_unknown without interaction, got %v", err)
		}
	})
}

func TestProxyHelperProcess(test *testing.T) {
	targetAddr := os.Getenv("SSHW_TEST_PROXY_TARGET")
	if targetAddr == "" {
		return
	}
	conn, err := net.Dial("tcp", targetAddr)
	if err != nil {
		os.Exit(2)
	}
	defer conn.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(conn, os.Stdin)
	}()
	_, _ = io.Copy(os.Stdout, conn)
	<-done
	os.Exit(0)
}

func forwardingJumpServer(test *testing.T, hostSigner ssh.Signer, forwardCount *atomic.Int32) string {
	test.Helper()
	config := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	config.AddHostKey(hostSigner)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { listener.Close() })
	go func() {
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer raw.Close()
				_, channels, requests, err := ssh.NewServerConn(raw, config)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(requests)
				for incoming := range channels {
					if incoming.ChannelType() != "direct-tcpip" {
						_ = incoming.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					if forwardCount != nil {
						forwardCount.Add(1)
					}
					var req struct {
						DestAddr string
						DestPort uint32
						OrigAddr string
						OrigPort uint32
					}
					if err := ssh.Unmarshal(incoming.ExtraData(), &req); err != nil {
						_ = incoming.Reject(ssh.ConnectionFailed, "bad payload")
						continue
					}
					dest := net.JoinHostPort(req.DestAddr, strconv.Itoa(int(req.DestPort)))
					upstream, err := net.DialTimeout("tcp", dest, 3*time.Second)
					if err != nil {
						_ = incoming.Reject(ssh.ConnectionFailed, err.Error())
						continue
					}
					channel, channelReqs, err := incoming.Accept()
					if err != nil {
						upstream.Close()
						continue
					}
					go ssh.DiscardRequests(channelReqs)
					go func() {
						defer upstream.Close()
						defer channel.Close()
						done := make(chan struct{})
						go func() {
							defer close(done)
							_, _ = io.Copy(upstream, channel)
						}()
						_, _ = io.Copy(channel, upstream)
						<-done
					}()
				}
			}()
		}
	}()
	return listener.Addr().String()
}

func TestMultiHopProxyCommand(test *testing.T) {
	jumpHostKey := newSigner(test)
	targetHostKey := newSigner(test)
	targetAddr := rekeyingServer(test, 0, targetHostKey)

	test.Run("non-first hop target with ProxyCommand fails explicitly without forwarding", func(test *testing.T) {
		var forwardCount atomic.Int32
		jumpAddr := forwardingJumpServer(test, jumpHostKey, &forwardCount)
		connector := newLocalFilesConnector(test, true)
		jumpProfile := profileForAddress(test, jumpAddr)
		targetProfile := profileForAddress(test, targetAddr)
		targetProfile.ProxyCommand = "  nc %h %p  "
		target := connections.Target{
			Host:        targetProfile,
			Credentials: connections.Credentials{Password: "secret"},
			Jump:        &connections.Hop{Host: jumpProfile, Credentials: connections.Credentials{Password: "secret"}},
			Interaction: trustEverything{},
		}
		transport, err := connector.dial(context.Background(), target)
		if transport != nil {
			transport.Close()
		}
		problem := fault.As(err)
		if problem == nil || problem.Status != 400 || problem.Code != "proxy_command_unsupported_on_hop" {
			test.Fatalf("expected 400 proxy_command_unsupported_on_hop, got %v", err)
		}
		if strings.HasPrefix(problem.Message, "跳板机：") {
			test.Fatalf("target hop error should not have jump prefix: %q", problem.Message)
		}
		if forwardCount.Load() != 0 {
			test.Fatalf("expected jump not to attempt direct-tcpip forwarding, got %d", forwardCount.Load())
		}
	})

	test.Run("middle jump hop with ProxyCommand fails with jump prefix", func(test *testing.T) {
		var forwardCount atomic.Int32
		jump1Addr := forwardingJumpServer(test, jumpHostKey, &forwardCount)
		jump2Profile := profileForAddress(test, targetAddr)
		jump2Profile.ProxyCommand = "nc %h %p"
		targetProfile := profileForAddress(test, targetAddr)
		connector := newLocalFilesConnector(test, true)
		target := connections.Target{
			Host:        targetProfile,
			Credentials: connections.Credentials{Password: "secret"},
			Jumps: []connections.Hop{
				{Host: profileForAddress(test, jump1Addr), Credentials: connections.Credentials{Password: "secret"}},
				{Host: jump2Profile, Credentials: connections.Credentials{Password: "secret"}},
			},
			Interaction: trustEverything{},
		}
		transport, err := connector.dial(context.Background(), target)
		if transport != nil {
			transport.Close()
		}
		problem := fault.As(err)
		if problem == nil || problem.Status != 400 || problem.Code != "proxy_command_unsupported_on_hop" {
			test.Fatalf("expected 400 proxy_command_unsupported_on_hop, got %v", err)
		}
		if !strings.HasPrefix(problem.Message, "跳板机：") {
			test.Fatalf("expected jump prefix on middle hop error, got %q", problem.Message)
		}
		if forwardCount.Load() != 0 {
			test.Fatalf("expected first jump not to attempt forwarding, got %d", forwardCount.Load())
		}
	})

	test.Run("two-hop without ProxyCommand on non-first hop succeeds", func(test *testing.T) {
		var forwardCount atomic.Int32
		jumpAddr := forwardingJumpServer(test, jumpHostKey, &forwardCount)
		connector := newLocalFilesConnector(test, true)
		target := connections.Target{
			Host:        profileForAddress(test, targetAddr),
			Credentials: connections.Credentials{Password: "secret"},
			Jump:        &connections.Hop{Host: profileForAddress(test, jumpAddr), Credentials: connections.Credentials{Password: "secret"}},
			Interaction: trustEverything{},
		}
		transport, err := connector.dial(context.Background(), target)
		if err != nil {
			test.Fatalf("two-hop dial failed: %v", err)
		}
		transport.Close()
		if forwardCount.Load() != 1 {
			test.Fatalf("expected 1 direct-tcpip forward, got %d", forwardCount.Load())
		}
	})

	test.Run("first hop ProxyCommand with LocalFiles disabled stays 403", func(test *testing.T) {
		connector := newLocalFilesConnector(test, false)
		profile := profileForAddress(test, targetAddr)
		profile.ProxyCommand = "nc %h %p"
		target := connections.Target{
			Host:        profile,
			Credentials: connections.Credentials{Password: "secret"},
			Interaction: trustEverything{},
		}
		transport, err := connector.dial(context.Background(), target)
		if transport != nil {
			transport.Close()
		}
		if problem := fault.As(err); problem == nil || problem.Status != 403 || problem.Code != "proxy_command_disabled" {
			test.Fatalf("expected 403 proxy_command_disabled, got %v", err)
		}
	})

	test.Run("first hop ProxyCommand succeeds while second hop has none", func(test *testing.T) {
		if runtime.GOOS == "windows" {
			test.Skip("sh proxy helper test runs on Unix")
		}
		var forwardCount atomic.Int32
		jumpAddr := forwardingJumpServer(test, jumpHostKey, &forwardCount)
		testBin, err := os.Executable()
		if err != nil {
			test.Fatal(err)
		}
		quotedBin, err := shellQuoteForOS(testBin, runtime.GOOS)
		if err != nil {
			test.Fatal(err)
		}
		jumpProfile := profileForAddress(test, jumpAddr)
		jumpProfile.ProxyCommand = "SSHW_TEST_PROXY_TARGET=%h:%p " + quotedBin + " -test.run=^TestProxyHelperProcess$"
		connector := newLocalFilesConnector(test, true)
		target := connections.Target{
			Host:        profileForAddress(test, targetAddr),
			Credentials: connections.Credentials{Password: "secret"},
			Jump:        &connections.Hop{Host: jumpProfile, Credentials: connections.Credentials{Password: "secret"}},
			Interaction: trustEverything{},
		}
		transport, err := connector.dial(context.Background(), target)
		if err != nil {
			test.Fatalf("first-hop ProxyCommand two-hop dial failed: %v", err)
		}
		transport.Close()
		if forwardCount.Load() != 1 {
			test.Fatalf("expected 1 direct-tcpip forward, got %d", forwardCount.Load())
		}
	})
}

func TestProxyCommandRemoteAddrIPv6AndKnownHosts(test *testing.T) {
	if runtime.GOOS == "windows" {
		test.Skip("sh proxy helper test runs on Unix")
	}
	hostSigner := newSigner(test)

	test.Run("RemoteAddr formats IPv6, IPv4, and hostname for SplitHostPort and knownhosts", func(test *testing.T) {
		cases := []struct {
			host     string
			port     int
			wantAddr string
			wantNorm string
		}{
			{host: "::1", port: 22, wantAddr: "[::1]:22", wantNorm: "::1"},
			{host: "2001:db8::1", port: 2222, wantAddr: "[2001:db8::1]:2222", wantNorm: "[2001:db8::1]:2222"},
			{host: "127.0.0.1", port: 22, wantAddr: "127.0.0.1:22", wantNorm: "127.0.0.1"},
			{host: "example.com", port: 22, wantAddr: "example.com:22", wantNorm: "example.com"},
		}
		for _, tc := range cases {
			conn, err := dialProxyCommand(context.Background(), "cat", tc.host, tc.port, "user")
			if err != nil {
				test.Fatalf("dialProxyCommand(%q, %d) failed: %v", tc.host, tc.port, err)
			}
			gotAddr := conn.RemoteAddr().String()
			_ = conn.Close()
			if gotAddr != tc.wantAddr {
				test.Fatalf("RemoteAddr() for (%q, %d) = %q, want %q", tc.host, tc.port, gotAddr, tc.wantAddr)
			}
			gotHost, gotPort, err := net.SplitHostPort(gotAddr)
			if err != nil {
				test.Fatalf("SplitHostPort(%q) failed: %v", gotAddr, err)
			}
			if gotHost != tc.host || gotPort != strconv.Itoa(tc.port) {
				test.Fatalf("SplitHostPort(%q) = (%q, %q), want (%q, %d)", gotAddr, gotHost, gotPort, tc.host, tc.port)
			}
			norm := knownhosts.Normalize(gotAddr)
			if norm != tc.wantNorm {
				test.Fatalf("knownhosts.Normalize(%q) = %q, want %q", gotAddr, norm, tc.wantNorm)
			}
			line := knownhosts.Line([]string{norm}, hostSigner.PublicKey())
			if line == "" {
				test.Fatalf("knownhosts.Line returned empty string for %q", norm)
			}
			khPath := filepath.Join(test.TempDir(), "known_hosts")
			if err := os.WriteFile(khPath, []byte(line+"\n"), 0600); err != nil {
				test.Fatal(err)
			}
			cb, err := knownhosts.New(khPath)
			if err != nil {
				test.Fatalf("knownhosts.New failed for line %q: %v", line, err)
			}
			if err := cb(gotAddr, proxyAddr(gotAddr), hostSigner.PublicKey()); err != nil {
				test.Fatalf("knownhosts callback rejected valid key for %q: %v", gotAddr, err)
			}
		}
	})

	targetAddr := rekeyingServer(test, 0, hostSigner)
	testBin, err := os.Executable()
	if err != nil {
		test.Fatal(err)
	}
	quotedBin, err := shellQuoteForOS(testBin, runtime.GOOS)
	if err != nil {
		test.Fatal(err)
	}
	quotedTarget, err := shellQuoteForOS(targetAddr, runtime.GOOS)
	if err != nil {
		test.Fatal(err)
	}
	proxyCmd := "SSHW_TEST_PROXY_TARGET=" + quotedTarget + " " + quotedBin + " -test.run=^TestProxyHelperProcess$"

	for _, tc := range []struct {
		name        string
		port        int
		writeKH     bool
		interaction connections.Interaction
	}{
		{name: "known_hosts match on IPv6 port 22", port: 22, writeKH: true, interaction: nil},
		{name: "known_hosts match on IPv6 port 2222", port: 2222, writeKH: true, interaction: nil},
		{name: "TOFU handshake on IPv6 port 2222", port: 2222, writeKH: false, interaction: trustEverything{}},
	} {
		test.Run(tc.name, func(test *testing.T) {
			home := setIsolatedTestHome(test)
			profile := hosts.Profile{
				Hostname:     "::1",
				Port:         tc.port,
				Username:     "user",
				AuthMode:     hosts.AuthPassword,
				ProxyCommand: proxyCmd,
			}
			if tc.writeKH {
				line := knownhosts.Line([]string{knownhosts.Normalize(profile.Address())}, hostSigner.PublicKey())
				writeRawKnownHosts(test, home, []byte(line+"\n"), 0600)
			}
			connector := newLocalFilesConnector(test, true)
			transport, err := connector.dial(context.Background(), connections.Target{
				Host:        profile,
				Credentials: connections.Credentials{Password: "secret"},
				Interaction: tc.interaction,
			})
			if err != nil {
				test.Fatalf("IPv6 ProxyCommand dial (%s) failed: %v", profile.Address(), err)
			}
			transport.Close()
		})
	}
}

func generateTestKeyPair(test *testing.T, passphrase string) (ssh.Signer, []byte) {
	test.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		test.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		test.Fatal(err)
	}
	var block *pem.Block
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(private, "")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte(passphrase))
	}
	if err != nil {
		test.Fatal(err)
	}
	return signer, pem.EncodeToMemory(block)
}

func publicKeySSHServer(test *testing.T, hostSigner ssh.Signer, acceptedKeys ...ssh.PublicKey) string {
	test.Helper()
	allowed := make(map[string]bool, len(acceptedKeys))
	for _, key := range acceptedKeys {
		allowed[string(key.Marshal())] = true
	}
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if allowed[string(key.Marshal())] {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("key rejected")
		},
	}
	config.AddHostKey(hostSigner)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, chans, reqs, err := ssh.NewServerConn(conn, config)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					_ = ch.Reject(ssh.Prohibited, "unused")
				}
			}()
		}
	}()
	return listener.Addr().String()
}

func writeKeyFile(test *testing.T, dir, name string, data []byte) string {
	test.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		test.Fatal(err)
	}
	return path
}

func TestAuthKeySignersAndIdentityFiles(test *testing.T) {
	dir := test.TempDir()
	key1Signer, key1PEM := generateTestKeyPair(test, "")
	key2Signer, key2PEM := generateTestKeyPair(test, "")
	_, encryptedPEM := generateTestKeyPair(test, "secret-pass")

	key1Path := writeKeyFile(test, dir, "id_one", key1PEM)
	key1CopyPath := writeKeyFile(test, dir, "id_one_copy", key1PEM)
	key2Path := writeKeyFile(test, dir, "id_two", key2PEM)
	encryptedPath := writeKeyFile(test, dir, "id_enc", encryptedPEM)
	invalidPath := writeKeyFile(test, dir, "id_invalid", []byte("not-a-private-key"))
	missingPath := filepath.Join(dir, "id_missing")

	hostSigner := newSigner(test)
	key2OnlyAddr := publicKeySSHServer(test, hostSigner, key2Signer.PublicKey())

	test.Run("merges IdentityFile and IdentityFiles with order and public key dedup", func(test *testing.T) {
		connector := newLocalFilesConnector(test, true)
		hop := connections.Hop{
			Host: hosts.Profile{
				AuthMode:      hosts.AuthKey,
				IdentityFile:  key1Path,
				IdentityFiles: []string{key1Path, key1CopyPath, "", key2Path, key2Path},
			},
		}
		got, err := connector.signers(hop)
		if err != nil {
			test.Fatalf("signers failed: %v", err)
		}
		if len(got) != 2 {
			test.Fatalf("expected 2 deduplicated signers, got %d", len(got))
		}
		if !bytes.Equal(got[0].PublicKey().Marshal(), key1Signer.PublicKey().Marshal()) ||
			!bytes.Equal(got[1].PublicKey().Marshal(), key2Signer.PublicKey().Marshal()) {
			test.Fatal("signers did not preserve key order [key1, key2]")
		}
	})

	test.Run("skips missing, invalid, and mismatched leading keys to authenticate with later key", func(test *testing.T) {
		connector := newLocalFilesConnector(test, true)
		profile := profileForAddress(test, key2OnlyAddr)
		profile.AuthMode = hosts.AuthKey
		profile.IdentityFiles = []string{missingPath, invalidPath, key1Path, key2Path}
		transport, err := connector.dial(context.Background(), connections.Target{
			Host:        profile,
			Interaction: trustEverything{},
		})
		if err != nil {
			test.Fatalf("AuthKey multi-IdentityFiles dial failed: %v", err)
		}
		transport.Close()
	})

	test.Run("only IdentityFiles without IdentityFile succeeds", func(test *testing.T) {
		connector := newLocalFilesConnector(test, true)
		profile := profileForAddress(test, key2OnlyAddr)
		profile.AuthMode = hosts.AuthKey
		profile.IdentityFiles = []string{key2Path}
		transport, err := connector.dial(context.Background(), connections.Target{
			Host:        profile,
			Interaction: trustEverything{},
		})
		if err != nil {
			test.Fatalf("AuthKey with IdentityFiles only failed: %v", err)
		}
		transport.Close()
	})

	test.Run("inline PrivateKey takes priority and invalid inline key fails immediately", func(test *testing.T) {
		connector := newLocalFilesConnector(test, true)
		hop := connections.Hop{
			Host: hosts.Profile{
				AuthMode:      hosts.AuthKey,
				IdentityFiles: []string{key1Path, key2Path},
			},
			Credentials: connections.Credentials{PrivateKey: string(key2PEM)},
		}
		got, err := connector.signers(hop)
		if err != nil {
			test.Fatalf("expected inline + local signers, got %v", err)
		}
		if len(got) != 2 || !bytes.Equal(got[0].PublicKey().Marshal(), key2Signer.PublicKey().Marshal()) {
			test.Fatalf("expected inline key2 first with dedup, got len=%d", len(got))
		}

		remoteConnector := newLocalFilesConnector(test, false)
		gotRemote, err := remoteConnector.signers(connections.Hop{
			Host:        hosts.Profile{AuthMode: hosts.AuthKey, IdentityFiles: []string{missingPath}},
			Credentials: connections.Credentials{PrivateKey: string(key2PEM)},
		})
		if err != nil || len(gotRemote) != 1 {
			test.Fatalf("expected inline key to succeed when LocalFiles=false, got len=%d err=%v", len(gotRemote), err)
		}

		if _, err := connector.signers(connections.Hop{
			Host:        hosts.Profile{AuthMode: hosts.AuthKey, IdentityFiles: []string{key2Path}},
			Credentials: connections.Credentials{PrivateKey: "corrupt-key"},
		}); fault.As(err) == nil || fault.As(err).Code != "invalid_private_key" {
			test.Fatalf("expected immediate invalid_private_key for corrupt inline key, got %v", err)
		}

		if _, err := connector.signers(connections.Hop{
			Host:        hosts.Profile{AuthMode: hosts.AuthKey, IdentityFiles: []string{key2Path}},
			Credentials: connections.Credentials{PrivateKey: string(encryptedPEM)},
		}); fault.As(err) == nil || fault.As(err).Code != "passphrase_required" {
			test.Fatalf("expected immediate passphrase_required for encrypted inline key, got %v", err)
		}
	})

	test.Run("LocalFiles disabled rejects local IdentityFile and IdentityFiles", func(test *testing.T) {
		connector := newLocalFilesConnector(test, false)
		for _, host := range []hosts.Profile{
			{AuthMode: hosts.AuthKey, IdentityFile: key2Path},
			{AuthMode: hosts.AuthKey, IdentityFiles: []string{key2Path}},
		} {
			if _, err := connector.signers(connections.Hop{Host: host}); fault.As(err) == nil || fault.As(err).Status != 403 || fault.As(err).Code != "identity_file_disabled" {
				test.Fatalf("expected 403 identity_file_disabled for %+v, got %v", host, err)
			}
		}
	})

	test.Run("error semantics when no valid signer can be loaded", func(test *testing.T) {
		connector := newLocalFilesConnector(test, true)
		if _, err := connector.signers(connections.Hop{
			Host: hosts.Profile{AuthMode: hosts.AuthKey, IdentityFiles: []string{"", ""}},
		}); fault.As(err) == nil || fault.As(err).Status != 400 || fault.As(err).Code != "private_key_required" {
			test.Fatalf("expected 400 private_key_required, got %v", err)
		}

		if _, err := connector.signers(connections.Hop{
			Host: hosts.Profile{AuthMode: hosts.AuthKey, IdentityFiles: []string{missingPath, invalidPath, encryptedPath}},
		}); fault.As(err) == nil || fault.As(err).Status != 400 || fault.As(err).Code != "passphrase_required" {
			test.Fatalf("expected 400 passphrase_required prioritized over missing/invalid, got %v", err)
		}

		if _, err := connector.signers(connections.Hop{
			Host: hosts.Profile{AuthMode: hosts.AuthKey, IdentityFiles: []string{missingPath, invalidPath}},
		}); fault.As(err) == nil || fault.As(err).Status != 400 || fault.As(err).Code != "identity_file_unavailable" {
			test.Fatalf("expected first error 400 identity_file_unavailable, got %v", err)
		}

		if _, err := connector.signers(connections.Hop{
			Host: hosts.Profile{AuthMode: hosts.AuthKey, IdentityFile: invalidPath},
		}); fault.As(err) == nil || fault.As(err).Status != 400 || fault.As(err).Code != "invalid_private_key" {
			test.Fatalf("expected 400 invalid_private_key for invalid single key, got %v", err)
		}

		got, err := connector.signers(connections.Hop{
			Host:        hosts.Profile{AuthMode: hosts.AuthKey, IdentityFiles: []string{encryptedPath}},
			Credentials: connections.Credentials{Passphrase: "secret-pass"},
		})
		if err != nil || len(got) != 1 {
			test.Fatalf("expected encrypted key to load with passphrase, got len=%d err=%v", len(got), err)
		}
	})
}
