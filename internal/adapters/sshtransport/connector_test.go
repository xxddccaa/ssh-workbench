package sshtransport

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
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

	// While lastRead stays fresh, keepAliveWith must not probe or close.
	transport.keepAliveWith(client, &lastRead, 40*time.Millisecond, 80*time.Millisecond)
	keepFreshStop := make(chan struct{})
	go func() {
		tick := time.NewTicker(15 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-keepFreshStop:
				return
			case <-tick.C:
				lastRead.Store(time.Now().UnixNano())
			}
		}
	}()
	time.Sleep(160 * time.Millisecond)
	close(keepFreshStop)
	if !transport.Alive() {
		test.Fatal("keepAlive closed transport despite active reads")
	}
	select {
	case <-stalled:
		test.Fatal("keepAlive sent blocking probe during active reads")
	default:
	}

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
